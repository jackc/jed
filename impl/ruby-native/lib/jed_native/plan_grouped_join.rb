# frozen_string_literal: true

module JedNative
  # Groups the join of one table to whole integer primary keys while the join
  # runs (memory.md §6.6 "Streaming grouped hash joins"). Rows of the driving
  # table with equal keys share one probe, which then counts for all of them.
  module PlanGroupedJoin
    # A step of the join: the relation built, its ON clause and its one key.
    GroupedProbe = Struct.new(:index, :on, :key, :table)

    # SUM(CASE WHEN flag = match THEN amount ELSE 0 or NULL END) over one flag
    # and one amount column of the driving table. `arms` hold the aggregate's
    # position, the match and whether a row that fails it adds zero.
    ConditionalSums = Struct.new(:flag, :amount, :arms, :cost)
    SumArm = Struct.new(:position, :match, :zero)

    PARTIAL_BYTES = 256
    PARTIAL_SUM_BYTES = 32
    PARTIAL_ROWS = 32_768
    CONDITIONAL_ROWS = 4096
    CONDITIONAL_SUMS = 8
    # Any prefix of this many i32 inputs still sums within an i64.
    NARROW_SUM_ROWS = (1 << 32) - 1

    # The grouped rows, or nil when the plan has another shape. Without scratch
    # only conditional sums run here.
    def grouped_join(plan)
      return unless plan.relations.length.between?(2, 3)
      probes = grouped_probes(plan) or return
      sums = conditional_sums(plan, probes)
      return unless sums || @spilling
      grouped_join_rows(plan, probes, sums)
    end

    def grouped_probes(plan)
      return unless plan.group_sets.length == 1 && !plan.group_sets.first.empty? && plan.group_expressions.empty? && plan.filter.nil?
      return if plan.aggregates.empty? || !plan.aggregates.all? { |call| joined_fold?(call) }
      plain = plan.relations.each_with_index.all? do |relation, index|
        relation.base? && !relation.lateral && !plan.relation_filter(index) && !plan.physical.probes[index] && (plan.physical.accesses[index] || PlanAccess::FULL).full?
      end
      return unless plain
      order = join_order(plan)
      driver = plan.relations[order.first].range
      probes = order.drop(1).each_with_index.map { |index, step| grouped_probe(plan, index, step, driver) }
      probes unless probes.include?(nil)
    end

    def join_order(plan) = plan.physical.relation_order || plan.relations.each_index.to_a

    def grouped_probe(plan, index, step, driver)
      on, keys = 0, plan.physical.hash_keys
      if plan.relations.length > 2
        planned = plan.physical.steps[step] or return
        return unless planned.on.length == 1
        on, keys = planned.on.first, planned.hash_keys
      end
      condition = plan.join_on(on)
      return unless plan.joins[on].kind == :inner && keys&.length == 1 && condition&.kind == :binary && condition.value == '='
      key = keys.first
      relation = plan.relations[index]
      primary = relation.stored.dig(:native_primary_metadata, :columns)
      return unless Types::INTEGER_BITS.key?(key.type) && driver.cover?(key.left) && primary&.length == 1 && primary.first + relation.offset == key.right
      GroupedProbe.new(index, on, key)
    end

    # Whether one matched row can fold into the aggregate for several.
    def joined_fold?(call)
      extra = call.extra
      return false if extra[:host_aggregate] || extra[:distinct] || extra[:filter_expr] || extra[:within_group] || !(extra[:aggregate_order] || []).empty?
      argument = call.args.first
      return true if call.value == 'count' && argument.kind == :star
      return false unless call.value == 'count' || call.value == 'sum' && %w[i64 decimal].include?(call.type)
      joined_operand?(argument)
    end

    def joined_operand?(expression)
      case expression.kind
      when :column then true
      when :literal then expression.value.nil? || expression.value.is_a?(Integer)
      when :binary then PlanShape::COMPARISONS.key?(expression.value) && expression.args.all? { |argument| joined_operand?(argument) }
      when :case
        operand, branches, other = expression.args
        operand.nil? && [*branches.sum([]), other].compact.all? { |argument| joined_operand?(argument) }
      else false
      end
    end

    def conditional_sums(plan, probes)
      return if plan.aggregates.length > CONDITIONAL_SUMS
      relation = plan.relations[join_order(plan).first]
      # Rows that share a probe must share a group.
      return if plan.group_keys.any? { |slot| relation.range.cover?(slot) && probes.none? { |probe| probe.key.left == slot } }
      sums = ConditionalSums.new(nil, nil, [], 0)
      plan.aggregates.each_with_index do |call, position|
        next if call.args.first.kind == :star
        return unless call.value == 'sum' && (call.type == 'decimal' || relation.stored[:rows].length <= NARROW_SUM_ROWS)
        arm = conditional_sum(call.args.first, position, relation, sums) or return
        sums.arms << arm
      end
      return if sums.arms.empty?
      sums.cost = sums.arms.length * (2 * CostSchedule::OPERATOR_EVAL + CostSchedule::AGGREGATE_ACCUMULATE)
      sums
    end

    def conditional_sum(argument, position, relation, sums)
      return unless argument.kind == :case && Types::INTEGER_BITS.key?(argument.type)
      operand, branches, other = argument.args
      return unless operand.nil? && branches.length == 1
      condition, amount = branches.first
      return unless condition.kind == :binary && condition.value == '=' && condition.args.map(&:kind) == %i[column literal] && condition.args.last.value.is_a?(Integer)
      return unless amount.kind == :column && (other.nil? || other.kind == :literal && [nil, 0].include?(other.value))
      flag = condition.args.first
      return unless [flag, amount].all? { |column| relation.range.cover?(column.value) && Types::INTEGER_BITS.key?(column.type) }
      sums.flag ||= flag.value
      sums.amount ||= amount.value
      SumArm.new(position, condition.args.last.value, !other&.value.nil?) if [flag.value, amount.value] == [sums.flag, sums.amount]
    end

    # Runs the join. Counts of equal driver keys gather in `partials` before
    # each probes once; without room for one, every row probes by itself.
    def grouped_join_rows(plan, probes, sums)
      profile = @plan_run.profile
      build_grouped_tables(plan, probes)
      driver = join_order(plan).first
      relation = plan.relations[driver]
      capacity, held = partial_capacity(plan, relation, probes, sums)
      state = GroupedJoinRun.new(scratch(SpilledGroups, plan.aggregates), probes, sums, Array.new(plan.input_width), Array.new(probes.length, 0))
      state.lookups = JoinLookups.new(self, probes.length) if capacity.zero?
      partials = {}
      flush = lambda do
        partials.each do |keys, partial|
          probes.each_with_index { |probe, index| state.row[probe.key.left] = keys[index] }
          probe_grouped_row(plan, state, partial.first, partial.last)
        end
        partials.clear
      end
      slots = probes.map { |probe| probe.key.left - relation.offset }
      range = ScanBounds::KeyBound.new
      read = pending = 0
      profile&.at(:scan, driver)
      columns = touched_ordinals(plan, driver)
      charge_primary_range(relation.stored, range, columns)
      each_primary_row(relation.stored, range, false, path: 'scan/stream') do |source|
        charge
        read += 1
        if sums
          profile&.at(:aggregate)
          debit(sums.cost)
          profile&.at(:scan, driver)
        end
        if capacity.zero?
          place_row(state.row, relation.offset, source, columns)
          probe_grouped_row(plan, state, 1, sums && add_conditional(sums, relation, source, {}))
          profile&.at(:scan, driver)
          next
        end
        partial = (partials[source.values_at(*slots)] ||= [0, sums && {}])
        partial[0] += 1
        add_conditional(sums, relation, source, partial.last) if sums
        pending += 1
        next unless partials.length == capacity || sums && pending == CONDITIONAL_ROWS
        pending = 0
        flush.call
        profile&.at(:scan, driver)
      end
      flush.call
      guard
      @paths&.add('join/aggregate', read)
      query_memory_release(held) if held
      state.lookups&.close
      if profile
        profile.scan(driver, read, read)
        state.joined.each_with_index { |rows, step| profile.output(:join, rows, step) }
        profile.at(:aggregate)
      end
      probes.each { |probe| discard(probe.table) }
      output = stage_rows
      groups = state.groups
      finish_spilled_groups(plan, plan.group_sets.first, groups, output, unpaid: true)
    end

    GroupedJoinRun = Struct.new(:groups, :probes, :sums, :row, :joined, :lookups)

    # The matches of keys already probed, each with what its probe and join
    # condition cost, which a repeated key pays again (memory.md §6.6).
    class JoinLookups
      ENTRY = 128
      LIMIT = 1 << 20

      def initialize(engine, steps)
        @engine = engine
        @entries = Array.new(steps) { {} }
        @free = [LIMIT, engine.work_mem].min
        @owner = engine.query_memory_owner if engine.accounts_memory?
      end

      def [](step, key) = @entries[step][key]

      def keep(step, key, right, cost)
        bytes = ENTRY + LogicalMemory.row_bytes(right)
        return if @free < ENTRY || bytes > @free || !@engine.query_memory_try(@owner, bytes)
        @entries[step][key] = [right, cost]
        @free -= bytes
      end

      def close
        @engine.query_memory_release(@owner) if @owner
      end
    end

    def build_grouped_tables(plan, probes)
      profile = @plan_run.profile
      probes.each_with_index do |probe, step|
        profile&.at(:scan, probe.index)
        input = relation_rows(plan, probe.index)
        profile&.at(:join, step)
        rows = input.rows
        unless @spilling
          # A row in memory still has the columns nothing reads, which the table does not hold.
          columns = touched_ordinals(plan, probe.index)
          rows = rows.lazy.map { |row| place_row(Array.new(row.length), 0, row, columns) }
        end
        probe.table = scratch(PlanRelations::SpilledJoinTable, [probe.key], plan.relations[probe.index].offset).build(rows)
        input.close
      end
    end

    # How many distinct driver keys wait for a probe, and their reservation.
    def partial_capacity(plan, relation, probes, sums)
      bytes = PARTIAL_BYTES
      if sums
        bytes += PARTIAL_SUM_BYTES * plan.aggregates.length
        capacity = [relation.stored[:rows].length, CONDITIONAL_ROWS, work_mem / bytes].min
      else capacity = waiting_keys(plan, relation, probes)
      end
      return [capacity, nil] if @query_memory.nil? || capacity.zero?
      capacity /= 2 until capacity.zero? || @query_memory.reserve(capacity * bytes)
      held = query_memory_owner
      held.bytes += capacity * bytes
      [capacity, held]
    end

    # The same where no sums are gathered. Rows wait only if nothing but their keys is read.
    def waiting_keys(plan, relation, probes)
      slots = probes.map { |probe| probe.key.left - relation.offset }
      read = plan.touched[plan.relations.index(relation)]
      return 0 if read.each_with_index.any? { |touched, column| touched && !slots.include?(column) }
      return 0 unless plan.aggregates.all? { |call| call.args.first.kind == :star }
      [relation.stored[:rows].length, PARTIAL_ROWS, work_mem / PARTIAL_BYTES].min
    end

    # Adds a driver row to the sums its flag selects. A sum no row selects and
    # none adds zero to has no entry, and stays NULL.
    def add_conditional(sums, relation, source, totals)
      flag, amount = source[sums.flag - relation.offset], source[sums.amount - relation.offset]
      sums.arms.each do |arm|
        if flag != arm.match
          totals[arm.position] ||= 0 if arm.zero
        elsif amount
          totals[arm.position] = (totals[arm.position] || 0) + amount
        end
      end
      totals
    end

    # Joins the row's keys and folds what it finds as `weight` equal rows, each
    # of which pays for the whole probe.
    def probe_grouped_row(plan, state, weight, totals)
      guard
      profile = @plan_run.profile
      state.probes.each_with_index do |probe, step|
        profile&.at(:join, step)
        before = @cost
        relation = plan.relations[probe.index]
        value = state.row[probe.key.left]
        if value && (known = state.lookups && state.lookups[step, value])
          place_row(state.row, relation.offset, known.first)
          debit(known.last)
          state.joined[step] += weight
          next
        end
        found = probe.table.probe(state.row)
        hit = false
        found.each do |right|
          place_row(state.row, relation.offset, right)
          hit = evaluate(plan.join_on(probe.on), state.row) == true
        end
        found.close if found.is_a?(RowSpool)
        state.lookups.keep(step, value, state.row[relation.range], @cost - before) if hit && state.lookups
        debit((@cost - before) * (weight - 1))
        return unless hit
        state.joined[step] += weight
      end
      profile&.at(:aggregate)
      before = @cost
      key = plan.group_sets.first.map { |slot| state.row[slot] }
      charge_hash_keys(key)
      state.groups.update(key) do |group, _|
        plan.aggregates.each_with_index { |call, index| fold_joined(state, call, index, group, weight, totals) }
        debit((@cost - before) * (weight - 1))
      end
    end

    def fold_joined(state, call, index, group, weight, totals)
      if call.args.first.kind == :star
        debit(CostSchedule::AGGREGATE_ACCUMULATE)
        state.groups.store(index, [group[index + 1].first + weight])
      elsif totals.nil?
        state.groups.accumulate(index, state.row)
      elsif totals.key?(index)
        # The driver rows have paid for these sums.
        total = group[index + 1].first || cast_value(0, call.type)
        added = totals[index]
        state.groups.store(index, [total.is_a?(Decimal) ? total.accumulate(Decimal.new(added)) : total + added, true])
      end
    end
  end
  Engine.include(PlanGroupedJoin)
end
