# frozen_string_literal: true

module JedNative
  # The order in which a grouped query's rows and aggregates meet. A fold that
  # can fail, or that calls a volatile function, folds each row into every
  # aggregate before it reads the next row: which error wins and what a sequence
  # returns depend on it (determinism.md). Folds that cannot tell the difference
  # keep the aggregate-at-a-time kernels.
  module FoldOrder
    LIMIT_STATES = %w[54P01 54P02 54P05 54P04 57014].freeze
    CHECKPOINT_ROWS = 256
    TRAP_FREE_BINARY = ['and', 'or', '=', '<>', '!=', '<', '<=', '>', '>=', 'is distinct from', 'is not distinct from'].freeze
    SETTLED_KINDS = %i[literal param binary unary].freeze
    TRAP_FREE_UNARY = ['not', 'is null', 'is not null'].freeze

    # One aggregate over one group. +take+ receives each row of the group.
    AggregateRun = Struct.new(:take, :finish)

    def cost_limited? = @max_cost.positive? || @lifetime_max_cost.positive?

    # Whether no value makes the expression fail. With `subqueries` those that do not depend on the row are
    # known by then.
    def trap_free?(expression, subqueries: false)
      pending = [expression]
      until pending.empty?
        node = pending.pop
        case node.kind
        when :column, :literal, :param, :star, :outer then next
        when :initplan then subqueries ? next : (return false)
        when :query_membership then return false unless subqueries && ColumnLookups.membership?(node)
        when :unary then return false unless TRAP_FREE_UNARY.include?(node.value) || settled?(node)
        when :binary
          next if !TRAP_FREE_BINARY.include?(node.value) && settled?(node)
          return false if !TRAP_FREE_BINARY.include?(node.value) || node.args.any? { |arg| host_involved?(arg.type.to_s) }
        else return false
        end
        pending.concat(node.args)
      end
      true
    end

    # Whether a computation over literals and parameters alone has a value: it then fails for no row.
    def settled?(node)
      return false unless expression_nodes(node).all? { |part| SETTLED_KINDS.include?(part.kind) && !host_involved?(part.type.to_s) }
      spent = [@cost, @session_cost.total, values_mark]
      evaluate(node, [])
      true
    rescue Error
      false
    ensure
      if spent
        @cost, @session_cost.total = spent
        rewind_values(spent.last)
      end
    end

    # Whether an aggregate can fail on a value it takes.
    def refuses_values?(aggregate)
      return true if aggregate.extra[:host_aggregate] || AggregateExecution::PAIRS.include?(aggregate.value)
      # The float transition overflows on the value that takes it past the range.
      return %w[f32 f64].include?(aggregate.args.first.type) if AggregateExecution::MOMENTS.include?(aggregate.value)
      aggregate.value == 'array_agg' ? aggregate.args.first.type.end_with?('[]') : aggregate.value.include?('_object_agg')
    end

    # The expressions a fold evaluates per row.
    def fold_inputs(aggregates)
      aggregates.flat_map do |aggregate|
        extra = aggregate.extra
        aggregate.args + [extra[:filter_expr]].compact + (extra[:aggregate_order] || []).map(&:first)
      end
    end

    def volatile_expression?(expression)
      expression_nodes(expression).any? do |node|
        case node.kind
        when :call then PreparedSelect::STATEFUL_FUNCTIONS.include?(node.value)
        when :host_call then node.value.volatility == :volatile
        when :subquery, :exists, :array_query, :query_value, :query_membership, :initplan then true
        else false
        end
      end
    end

    # Folds +rows+ into their groups. Answers the rows of each group and, when
    # the fold ran in row order, each group's runs.
    def fold_groups(rows, keys, aggregates, whole:, owners:)
      inputs = fold_inputs(aggregates)
      # Groups hold what their aggregates retain at the same time.
      ordered = !inputs.all? { |input| trap_free?(input) } || aggregates.any? { |aggregate| refuses_values?(aggregate) } ||
                @query_memory && aggregates.any? { |aggregate| holds_inputs?(aggregate) }
      return [collect_groups(rows, keys, whole: whole, owners: owners) { |groups| charge_folds(groups, aggregates) }, nil] unless ordered
      if cost_limited? || @query_memory || inputs.any? { |input| volatile_expression?(input) }
        return fold_groups_in_order(rows, keys, aggregates, whole: whole, owners: owners)
      end
      attempt = meter_mark
      begin
        groups = collect_groups(rows, keys, whole: whole, owners: owners)
        results = groups.transform_values { |group| aggregates.map { |aggregate| aggregate(aggregate, group) } }
        [groups, results.transform_values { |values| values.map { |value| AggregateRun.new(nil, -> { value }) } }]
      rescue Error => error
        raise if LIMIT_STATES.include?(error.sqlstate) || aggregates.length == 1 && whole
        meter_rewind(attempt)
        fold_groups_in_order(rows, keys, aggregates, whole: whole, owners: owners)
      end
    end

    # Yields the groups admitted so far when the memory budget refuses the next one.
    def collect_groups(rows, keys, whole:, owners:)
      groups = {}
      rows.each_with_index do |row, index|
        key = keys.call(row, index)
        charge_hash_keys(key)
        key = grouping_key(key)
        open_fold_entry(key, owners) if owners && !groups.key?(key)
        (groups[key] ||= []) << row
      end
      charge_state_entry(groups.length) unless whole
      if whole && groups.empty?
        open_fold_entry([], owners) if owners
        groups[[]] = []
      end
      groups
    rescue Error => error
      raise unless error.sqlstate == '54P05' && block_given?
      charge_state_entry(groups.length) unless whole
      yield groups
      raise
    end

    # A row is folded before the next one is read (cost.md §6.2), so a statement that fails
    # owes the folds of every row it had reached, less the +settled+ aggregates it has computed.
    def charge_folds(groups, aggregates, settled: 0, charged: true)
      groups.each_value do |group|
        aggregates.each do |aggregate|
          next settled -= 1 if settled.positive?
          run = aggregate_run(aggregate, group, charged: charged)
          group.each { |row| run.take.call(row) }
        end
      end
    end

    def fold_groups_in_order(rows, keys, aggregates, whole:, owners:)
      enclosing = @query_memory_aggregate_owner
      groups, runs = {}, {}
      open = lambda do |key|
        open_fold_entry(key, owners) if owners
        charge_state_entry unless whole
        groups[key] = []
        runs[key] = with_fold_owner(owners && owners[key]) { aggregates.map { |aggregate| aggregate_run(aggregate, groups[key]) } }
      end
      open.call([]) if whole
      rows.each_with_index do |row, index|
        guard
        key = keys.call(row, index)
        charge_hash_keys(key)
        key = grouping_key(key)
        takes = runs[key] || open.call(key)
        groups[key] << row
        @query_memory_aggregate_owner = owners[key] if owners
        takes.each { |run| run.take.call(row) }
      end
      [groups, runs]
    ensure
      @query_memory_aggregate_owner = enclosing
    end

    # How many rows the aggregates with a FILTER have taken that a lane has still to pay for.
    FoldTally = Struct.new(:taken)

    # The groups of a fold that never holds its input rows, all in memory.
    class LaneGroups
      attr_reader :runs, :owners, :tally

      def initialize(engine, aggregates, whole:, charged:, tally: nil)
        @engine, @aggregates, @whole, @charged, @tally = engine, aggregates, whole, charged, tally
        @owners = {} if engine.accounts_memory?
        @holding = @owners && aggregates.any? { |aggregate| engine.holds_inputs?(aggregate) }
        @runs = {}
        open([]) if whole
      end

      def length = @runs.length

      # Takes over a group from its aggregates' packed values.
      def adopt(key, packed)
        @engine.open_fold_entry(key, @owners) if @owners
        @runs[key] = @engine.with_fold_owner(@owners && @owners[key]) do
          @aggregates.each_with_index.map do |aggregate, index|
            state = @engine.aggregate_state(aggregate)
            state.load.call(packed[index])
            AggregateRun.new(@engine.aggregate_intake(aggregate, state.add, charged: @charged, tally: @tally), state.result)
          end
        end
      end

      def fold(key, row)
        key = @engine.grouping_key(key)
        runs = @runs[key] || open(key)
        return runs.each { |run| run.take.call(row) } unless @holding
        @engine.with_fold_owner(@owners[key]) { runs.each { |run| run.take.call(row) } }
      end

      private

      def open(key)
        @engine.open_fold_entry(key, @owners) if @owners
        @runs[key] = @engine.with_fold_owner(@owners && @owners[key]) do
          @aggregates.map { |aggregate| @engine.aggregate_run(aggregate, [], charged: @charged, tally: @tally) }
        end
      end
    end

    # Where a fold of a scan or of an inline relation keeps its groups. Those of
    # a file database may move to scratch (memory.md §6.6.1). The groups are paid for when the fold ends (cost.md §3).
    def lane_groups(plan, charged:)
      whole = plan.group_keys.empty?
      tally = FoldTally.new(0) unless charged
      return scratch(HandoverGroups, plan.aggregates, charged: charged, opened: false, tally: tally) if @spilling && !whole
      LaneGroups.new(self, plan.aggregates, whole: whole, charged: charged, tally: tally)
    end

    def finish_lane_groups(plan, groups)
      return finish_spilled_groups(plan, plan.group_keys, groups, stage_rows) if groups.is_a?(HandoverGroups)
      folded_groups(plan, groups.runs, groups.owners)
    end

    # The columnar aggregate lane, one row at a time (cost.md §6.1). What a scan and
    # its folds owe by the row is settled at the end, and tested before every 256th
    # row: a reached ceiling ends the statement there, and a refused reservation
    # leaves only what was charged live. Answers how many rows it read and folded.
    # `resumed` is a fold whose first rows the column lane took.
    def fold_lane(rows, test, keys, groups, width:, scan_units:, resumed: nil)
      profile = @plan_run&.profile
      profile&.at(:aggregate)
      visited = folded = live = 0
      visited, folded, live = resumed.visited, resumed.folded, resumed.folding if resumed
      failure = nil
      rows.each do |row|
        if (visited % CHECKPOINT_ROWS).zero?
          guard
          owed = scan_units + visited + folded * width + groups.tally.taken
          charge_checked(owed) if owed >= cost_headroom
        end
        visited += 1
        next if failure
        if test
          profile&.at(:filter)
          begin
            kept = test.call(self, row, @params) == true
          rescue Error => error
            raise if cost_limited?
            next failure = scan_failure(error)
          ensure
            profile&.at(:aggregate)
          end
          next unless kept
        end
        folded += 1
        paid = @cost
        key = keys.call(row, nil)
        charge_hash_keys(key)
        groups.fold(key, row)
        live += @cost - paid
      end
      profile&.at(:scan)
      debit(scan_units + visited)
      profile&.at(:aggregate)
      if failure
        # Nothing is folded until every row has passed the filter (cost.md §6.2).
        debit(-live)
        raise failure
      end
      debit(folded * width + groups.tally.taken)
      if profile
        profile.scan(0, visited, visited)
        profile.output(:filter, folded) if test
      end
      [visited, folded]
    end

    def open_fold_entry(key, owners)
      owners[key] = query_memory_owner
      query_memory_add(owners[key], MemorySchedule::ENTRY + query_memory_key_bytes(key))
    end

    def with_fold_owner(owner)
      previous, @query_memory_aggregate_owner = @query_memory_aggregate_owner, owner
      yield
    ensure
      @query_memory_aggregate_owner = previous
    end

    # An aggregate folds its rows as they arrive, unless its own ORDER BY or
    # WITHIN GROUP must see all of them first.
    def aggregate_run(expression, group, charged: true, tally: nil)
      extra = expression.extra
      return deferred_run(expression, group, charged) if extra[:within_group] || !(extra[:aggregate_order] || []).empty?
      state = aggregate_state(expression, group)
      AggregateRun.new(aggregate_intake(expression, state.add, charged: charged, tally: tally), state.result)
    end

    def holds_inputs?(expression)
      extra = expression.extra
      extra[:distinct] || extra[:within_group] || !(extra[:aggregate_order] || []).empty? || !aggregate_retention(expression).nil?
    end

    def deferred_run(expression, group, charged)
      inputs = []
      own_order = expression.extra[:within_group] && !expression.extra[:host_aggregate]
      take = own_order ? within_group_intake(expression, inputs.method(:<<)) : aggregate_intake(expression, inputs.method(:<<), charged: charged)
      finish = lambda do
        @underway.taken_aggregate_inputs = inputs
        begin
          compute_aggregate(expression, group)
        ensure
          @underway.taken_aggregate_inputs = nil
        end
      end
      AggregateRun.new(take, finish)
    end

    MeterMark = Struct.new(:cost, :session, :owners, :retained, :peak, :initplans, :hoists, :probes, :values)

    def meter_mark
      MeterMark.new(@cost, @session_cost.total, @query_memory_contexts&.last&.dig(:owners)&.length,
                    @underway.query_memory_retained&.length, @query_memory&.peak,
                    copy_query_results(@initplan_values), copy_query_results(@subquery_hoists), built_probes, values_mark)
    end

    def copy_query_results(results)
      results&.each_with_object({}.compare_by_identity) { |(query, entries), copy| copy[query] = entries.dup }
    end

    def built_probes = @plan_run&.existence&.each_value&.select(&:built?)

    # Forgets an attempt that a SQL error discarded, with the subqueries it ran.
    def meter_rewind(mark)
      @cost, @session_cost.total = mark.cost, mark.session
      rewind_values(mark.values)
      @initplan_values, @subquery_hoists = mark.initplans, mark.hoists
      (built_probes || []).each { |probe| probe.forget unless mark.probes&.include?(probe) }
      return unless mark.owners
      [*@query_memory_contexts.last[:owners].slice!(mark.owners..), *@underway.query_memory_retained.slice!(mark.retained..)].each { |owner| query_memory_release(owner) }
      @query_memory.peak = mark.peak
    end
  end
  Engine.include(FoldOrder)
end
