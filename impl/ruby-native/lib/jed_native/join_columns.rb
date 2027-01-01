# frozen_string_literal: true

module JedNative
  # The join lane over typed columns: a complete join whose rows then fold, are projected or go to a later
  # stage. It takes the plan's order, keys and probes as they are and settles to the charges of the row
  # lanes (plan_relations.rb), which run the join instead wherever this lane declines.
  module JoinColumns
    # Fewer rows than this among the inputs are not worth compiling for.
    MIN_ROWS = 64
    # After so many runs that came to nothing the row lanes have the join from the start.
    MAX_DECLINES = 2
    # The most conditions of a join, each of which has programs of its own.
    MAX_CONDITIONS = 16

    # What a join compiles to, kept with its plan: the first conditions of each scan, the ON clauses, the
    # WHERE that is left, and what the block does with a joined row.
    class JoinPlan < PlanColumns::ColumnPlan
      include ColumnSort::SortKeys

      attr_reader :role, :scans, :tests, :loops, :filter_test, :definitions
      # How many runs in a row left the join to the row lanes.
      attr_accessor :declined
      # The accounts to begin from (join_footprint.rb), in a statement that may spill and in another.
      attr_reader :footprints

      # `role` is :fold, :project, :sort, :rows, :untested for rows that leave before the WHERE, or :measured
      # for a fold that gets only the rows that pass it, which are accounted for.
      def initialize(engine, plan, role)
        @role, @declined, @footprints = role, 0, {}
        @definitions = JoinPlan.definitions(plan)
        @block = JoinPlan.block(engine, plan, role)
        @scans = plan.relations.each_index.map do |index|
          filter = engine.block_facts(plan).filters[index]
          ColumnScans::ScanPlan.new(engine, plan.relations[index].stored[:columns], filter) if filter && (plan.physical.probes[index] || engine.scans_columns?(plan, index))
        end
        @probed = plan.relations.each_index.select { |index| plan.physical.probes[index] }
        @tests = plan.joins.each_index.map { |index| condition(engine, plan.join_on(index)) }
        @loops = plan.joins.each_index.map { |step| describe_loop(engine, plan, step) }
        # A fold tests the WHERE in its own loop.
        filter = plan.residual_filter
        @untested = role == :untested
        @filter_test = condition(engine, filter) if filter && role != :fold && !@untested
        prepare(engine, @definitions, role == :fold ? filter : nil, scales: true)
        describe(engine, plan)
      end

      # The columns of the input row.
      def self.definitions(plan) = plan.relations.flat_map { |relation| relation.base? ? relation.stored[:columns] : relation.columns }

      # The ON clauses that a step tests.
      def self.clauses(plan, step) = plan.physical.relation_order && plan.relations.length > 2 ? plan.physical.steps[step].on : [step]

      # Whether a step pairs all rows, so that a loop evaluates the keys of its first clause.
      def self.pairs_all?(engine, plan, step)
        index = engine.join_order(plan)[step + 1]
        clause = clauses(plan, step).first
        !clause.nil? && !plan.join_on(clause).nil? && plan.physical.probes[index].nil? && engine.join_shape(plan, step, index).hash_keys.nil?
      end

      # How each step finds its rows, and which relations are read by column.
      def self.steps(engine, plan)
        [engine.join_order(plan), plan.joins.each_index.map { |step| [clauses(plan, step), pairs_all?(engine, plan, step)] },
         plan.relations.each_index.map { |index| [!plan.physical.probes[index].nil?, engine.scans_columns?(plan, index)] }]
      end

      # Everything of the plan that a program was made from.
      def self.block(engine, plan, role)
        sort = [plan.order.map { |order| [order.slot, order.descending, order.nulls_first] }, plan.order_expressions, plan.physical.top_k.nil?] if role == :sort
        [plan.relations.map { |relation| relation.base? && relation.stored[:columns] }, plan.joins.each_index.map { |index| plan.join_on(index) },
         engine.block_facts(plan).filters, *PlanColumns::ColumnPlan.parts(plan), sort, steps(engine, plan)]
      end

      def self.priced?(engine, plan) = !plan.projections.all? { |expression| engine.uncollated(expression).kind == :column }

      def runs?(*) = false

      def serves?(engine, plan, role)
        return false unless role == @role
        block = JoinPlan.block(engine, plan, role)
        block[0].length == @block[0].length && block[0].zip(@block[0]).all? { |left, right| left.equal?(right) } &&
          PlanColumns::ColumnPlan.same?(block.drop(1), @block.drop(1))
      end

      def ready?(engine)
        @uses += 1 if @uses < 2
        (@uses > 1 || engine.compiles_at_once? || yield) && complete?
      end

      def unsupported? = @complete == false

      # Whether the joined rows leave before the WHERE that is left, for which there is no program.
      def untested? = @untested

      # The conditions that ON clauses test pair by pair. The keys of a loop are evaluated before all pairs.
      def on_steps(plan)
        plan.joins.each_index.flat_map { |step| JoinPlan.clauses(plan, step).each_with_index.flat_map { |clause, place| place.zero? && @loops[step] ? @loops[step].rest.grep(Expression) : [plan.join_on(clause)] } }
      end

      # The rows of a projection are paid for one by one as they leave.
      def priced? = @priced

      def layout(dense) = (super unless rows?)

      private

      def rows? = %i[rows untested].include?(@role)

      def describe(engine, plan)
        @openings = []
        case @role
        when :fold, :measured then describe_folds(engine, plan)
        when :sort then describe_sort(engine, plan, plan.physical.top_k)
        when :project
          @outputs = plan.projections
          @priced = JoinPlan.priced?(engine, plan)
        end
      end

      # Every condition of a join runs in a program: a row lane tests them in between its charges.
      def complete?
        return @complete unless @complete.nil?
        if @role == :rows && @filter_test && !(@filter_test.layout(false) && @filter_test.rest.empty?)
          @untested, @filter_test = true, nil
        end
        conditions = [*@scans, *@tests, @filter_test].compact
        # Only the scan of a whole relation has an evaluator for the conditions that no program tests.
        framed = [*@scans.values_at(*@probed), *@tests, @filter_test].compact
        @complete = conditions.length <= MAX_CONDITIONS && conditions.all? { |scan| !scan.layout(false).nil? } &&
                    framed.all? { |test| test.rest.empty? } && (rows? || !layout(false).nil?)
      end

      def condition(engine, expression) = expression && ColumnScans::ScanPlan.new(engine, @definitions, expression)

      # The keys of a step that pairs all rows, whose first test then takes up after them.
      def describe_loop(engine, plan, step)
        index = engine.join_order(plan)[step + 1]
        clause = JoinPlan.clauses(plan, step).first
        return unless JoinPlan.pairs_all?(engine, plan, step)
        keys = LoopKeys.open(engine, plan.join_on(clause), plan.relations[index].range) or return
        @tests[clause] = keys.rest.empty? ? nil : ColumnScans::ScanPlan.new(engine, @definitions, nil, steps: keys.rest)
        keys
      end
    end

    # The fold of a join. A joined row owes no read of its own, and what a frame folds is paid at once.
    class JoinRun < PlanColumns::ColumnRun
      def owed = 0

      private

      def exhausted? = @limited && @engine.cost_headroom <= 0

      # Every frame before this one is paid for.
      def overdrawn?(_count) = @engine.cost_headroom <= 0

      def pay(output)
        @state[ColumnProgram::FOLDING] += (folded - @paid.to_i) * @width
        @paid = folded
        super
      end

      def bulk(batch, first, last)
        super.tap { |done| @engine.debit((last - first) * @width) if done }
      end
    end

    # The frames of a finished join as a source of batches.
    JoinSource = Struct.new(:frames, :footprint) do
      def each
        frames.call do |frame|
          footprint&.leave(frame)
          yield frame, 0, frame.length
        end
      end
    end

    # Lanes -------------------------------------------------------------------------

    # The groups of a join whose aggregates fold by column, or nil. Under a query-memory limit that is asked
    # only when the block would otherwise hold its joined rows, which are then accounted for (`measured`).
    def joined_groups(plan, measured: false)
      return if measured != !@query_memory.nil? || measured && !measured_fold?(plan)
      return unless plan.relations.length > 1 && plan.group_sets == [plan.group_keys] && plan.groupings.empty?
      return if plan.aggregates.empty? || !plan.aggregates.all? { |call| lane_aggregate?(call) }
      # Conditional sums over one probe for equal keys have a price of their own.
      probes = grouped_probes(plan)
      return if probes && conditional_sums(plan, probes)
      join_attempt(plan, plan.residual_filter && (measured || filter_waits?(plan)) ? :measured : :fold) do |join, frames, footprint|
        state = join.state
        groups = PlanColumns::ColumnGroups.new(join.keys.length) if join.grouped?
        join = join.variant(tracked: :rows) || JoinFrames.decline if footprint && @spilling && (footprint.lookups? || join.shrinks?)
        inputs = join.bulk? ? [] : column_inputs(join) || JoinFrames.decline
        run = JoinRun.new(self, join, JoinSource.new(frames, footprint), inputs, state: state, units: 0, width: fold_width(plan.aggregates), groups: groups)
        case run.call(fits: groups && group_allowance(join, groups))
        when :trap, :full then JoinFrames.decline
        when :ceiling then guard
        end
        JoinFrames.decline if unbounded_sum?(join, run.state)
        charge_state_entry(groups.length) if groups
        @paths&.filter(run.visited) if plan.residual_filter && !join.filter_test
        @paths&.aggregate(plan, run.folded)
        next measured_groups(plan, join, run, groups, footprint) if footprint
        next finish_column_groups(plan, join, run, groups) if groups
        RowBuffer.new(self).push(join.folds.map { |fold| fold_result(fold, run.state) })
      end
    end

    # Whether the size of what a fold holds follows from its joined rows and its groups.
    def measured_fold?(plan)
      plan.group_expressions.all? { |key| JoinFootprint::SIZELESS.include?(key.type) }
    end

    # The rows of the groups, once the account has held what the row lanes would: the joined rows with their
    # computed keys, then the entry of each group, and the row that takes its place.
    def measured_groups(plan, join, run, groups, footprint)
      rows = if groups then [*group_key_columns(join, groups), *join.folds.map { |fold| fold_results(fold, run.state) }].transpose
             else [join.folds.map { |fold| fold_result(fold, run.state) }]
             end
      if @spilling
        shrunk = run.shrunk
        states = MemorySchedule::ENTRY + group_state_bytes(join, run) unless groups
        states ||= groups.bytes(join.keys.map(&:type)) + Array.new(groups.length) { |group| group_state_bytes(join, run, group) }.sum
        keys = rows.sum { |row| LogicalMemory.row_bytes(row.first(join.keys.to_a.length)) }
      end
      owner = query_memory_owner
      query_memory_add(owner, footprint.fold_peak(rows, plan.group_expressions.length, states, keys, shrunk))
      query_memory_release(owner)
      footprint.close
      rows.each_with_object(stage_rows) { |row, output| output << row }
    end

    # What the values that a projection builds may take up for each joined row, about as much as the row itself.
    BUILT_BYTES = 64

    # Projects a join whose rows leave as they are joined. True when it did.
    def project_join(plan, output)
      return unless plan.relations.length > 1 && !plan.aggregate && plan.windows.empty? && !plan.distinct && !plan.distinct_on
      return sort_join(plan, output) if plan.sorted?
      skip = plan.offset || 0
      stop = skip + plan.limit if plan.limit
      projected = join_attempt(plan, :project) do |join, frames, footprint, purse|
        inputs = column_inputs(join) or JoinFrames.decline
        absent = inputs.include?(nil)
        rows = @spilling && !footprint ? scratch(HeldProjection) : ResidentProjection.new
        seen = owed = built = 0
        JoinSource.new(frames, footprint).each do |frame|
          # The whole join runs, but only the rows that LIMIT and OFFSET leave are projected.
          first, last = [skip - seen, 0].max, [stop ? stop - seen : frame.length, frame.length].min
          seen += frame.length
          next unless first < last
          spent, size = project_frame(join, frame, first, last, inputs, absent, rows)
          # Untrusted statements may project far more than their ceiling allows, so each frame looks at it.
          purse.test(owed += spent)
          # The row lanes build the values of one row at a time.
          JoinFrames.decline if (built += size) > PlanColumns::RUN_VALUES + seen * BUILT_BYTES && rows.is_a?(ResidentProjection)
        end
        # The rows pay as they leave. A ceiling between two of them is left to the row lanes.
        purse.test(owed)
        # The joined rows stay beside those that leave.
        account_joined(footprint) if footprint
        rows
      end
      return unless projected
      projected.each_part { |rows, prices| prices ? output.stream(rows, prices) : output.pass_all(rows) }
      true
    end

    # Sorts the rows of a join. With a LIMIT it holds only those that may still be among the first. True
    # when it did.
    def sort_join(plan, output)
      keep = plan.physical.top_k
      # Without a LIMIT the rows may have to go to scratch, which only their account tells.
      return if !typed_operators? || plan.order.any?(&:collation) || @spilling && !keep && !@query_memory
      return if @query_memory && !measured_sort?(plan)
      rows = projected = nil
      done = join_attempt(plan, :sort) do |join, frames, footprint|
        reader = JoinedRowReader.new(self, plan, join.definitions)
        sizes = RowSizes.new(footprint) if footprint && keep && !@spilling && !reader.late?
        taken = ColumnSort::HeldRows.new(join, plan.order, keep, sizes)
        seen = keys = 0
        order = catch(:wide) do
          source = JoinSource.new(frames, footprint)
          seen, keys = sort_frames(join, source, taken, order_units(keep) * CostSchedule::ORDER_WORK) do |frame, slots|
            next reader.point(frame, slots, taken.rows) if reader.late?
            reader.read(frame, slots).tap { throw(:wide, :full) if @spilling && (taken.rows.length + slots.length) * reader.widest > work_mem }
          end
          @paths&.sort(keep, seen)
          taken.sorted
        end
        JoinFrames.decline if order == :full
        if footprint
          if keep && !@spilling
            kept = sizes ? sizes.sum(order) : reader.reserved(KeyOrder.gather(taken.rows, order), footprint)
            kept += computed_key_bytes(plan, order.length) { taken.key_payload(order) }
          end
          account_sort(plan, footprint, seen, keys, kept)
        end
        projected = reader.projected?
        rows = reader.finished(KeyOrder.gather(taken.rows, row_window(plan, order)))
        true
      end
      return unless done
      if projected then output.pass_all(rows)
      else project_rows(plan, rows, output)
      end
      true
    end

    # Whether the bytes of the computed keys of a sort follow from what all keys hold.
    def measured_sort?(plan)
      plan.order_expressions.length == plan.order.length || plan.order_expressions.all? { |key| JoinFootprint::SIZELESS.include?(key.type) }
    end

    # What the computed keys of `count` rows take up beside them. The block tells the payload of all their keys.
    def computed_key_bytes(plan, count)
      return 0 if plan.order_expressions.empty?
      count * plan.order_expressions.length * MemorySchedule::VALUE + (plan.order_expressions.length == plan.order.length ? yield : 0)
    end

    # Holds what the row lanes would for a sort after the join of `seen` rows, whose computed keys follow
    # their values and whose keys have a `payload`: `kept` for the rows that it leaves, or all rows without a
    # LIMIT. A statement that may spill copies them with all keys, once for the sort and once as they come
    # from it (`sort_spooled`).
    def account_sort(plan, footprint, seen, payload, kept)
      rows = footprint.kept + computed_key_bytes(plan, seen) { payload }
      most, keyed = [footprint.peak, rows].max, rows + seen * plan.order.length * MemorySchedule::VALUE + payload
      JoinFrames.decline if !query_memory_room?(most) || @spilling && (keyed > work_mem || !query_memory_room?(2 * keyed))
      owner = query_memory_owner
      query_memory_add(owner, most)
      query_memory_release(owner, @spilling ? most : most - (kept || rows))
      footprint.close
      return unless @spilling
      query_memory_add(owner, 2 * keyed)
      query_memory_release(owner)
      input_buffer(plan).hold([], keyed)
    end

    # What each of the rows that a sort holds takes up as a joined row.
    class RowSizes
      def initialize(footprint)
        @footprint, @sizes = footprint, []
      end

      def ranks? = false

      def take(frame, slots) = @sizes.concat(@footprint.sizes(frame, slots))

      def keep(numbers) = @sizes = KeyOrder.gather(@sizes, numbers)
      def sum(numbers) = KeyOrder.gather(@sizes, numbers).sum
    end

    # Hands the rows of a join to a sort, and pays `width` for each and for its keys. Answers how many came,
    # and what the values of their keys hold.
    def sort_frames(join, source, taken, width)
      inputs = column_inputs(join) or JoinFrames.decline
      state, room = join.state, values_room(false)
      seen = 0
      source.each do |frame|
        JoinFrames.decline if cost_limited? && seen * width + state[ColumnProgram::FOLDING] + taken.units >= cost_headroom
        columns = join.layout(false).ordinals.map { |slot| frame.column(slot) }
        dense = !inputs.include?(nil) && columns.all?(&:dense)
        values = join.layout(dense).ordinals.map { |slot| frame.column(slot).values }
        0.step(frame.length - 1, JoinSteps::FRAME_ROWS) do |first|
          last = [first + JoinSteps::FRAME_ROWS, frame.length].min
          join.kernel(dense).call(values, first, last, inputs, state, taken.cutoff, taken.output) or JoinFrames.decline
          JoinFrames.decline if room && state[ColumnProgram::HELD] > room
          taken.take(frame) { |slots| yield frame, slots }
        end
        seen += frame.length
      end
      owed = seen * width + state[ColumnProgram::FOLDING] + taken.units
      JoinFrames.decline if cost_limited? && owed >= cost_headroom
      debit(owed)
      [seen, state[ColumnProgram::SLOTS] + taken.units]
    end

    # The rows of a frame as a sort holds them: finished ones where every projection names a column.
    class JoinedRowReader
      # The most bytes a row of the frames read so far takes.
      attr_reader :widest

      def initialize(engine, plan, definitions)
        @projected = plan.projections.map(&:value) if engine.bare_projections?(plan)
        @slots = @projected || engine.flagged_columns(plan.touched.flatten(1))
        @width = plan.input_width
        keep = plan.physical.top_k
        @frames, @taken = {}, 0 if keep && keep <= LATE_ROWS
        forms = @slots.uniq.to_h { |slot| [slot, ColumnForms.of(definitions[slot])] }
        @texts = forms.filter_map { |slot, form| slot if form == :text }
        @free, others = forms.filter_map { |slot, form| slot if form.nil? }.partition { |slot| ColumnForms.engine_values?(definitions[slot]) }
        @widest = @fixed = others.any? ? Float::INFINITY : PlanStreams::HEAP_ROW + (PlanStreams::HEAP_VALUE + JoinedRowSize::DECIMAL) * forms.length
      end

      def projected? = !@projected.nil?

      # Whether the sort keeps so few rows that they are made only when it is over. Till then a number
      # stands for each: that of its frame, and its place there.
      def late? = !@frames.nil?
      LATE_ROWS = 64
      # The most frames that may be held for them.
      FRAMES = 3 * LATE_ROWS
      PLACE_BITS = 32

      # The numbers of rows, where the sort has those of `held`.
      def point(frame, slots, held)
        if @frames.length >= FRAMES
          live = held.to_h { |number| [number >> PLACE_BITS, true] }
          @frames.keep_if { |number, _| live.key?(number) }
        end
        @taken += 1
        @frames[@taken] = frame
        first = @taken << PLACE_BITS
        slots.map { |slot| first + slot }
      end

      def finished(rows)
        return rows unless late?
        rows.flat_map { |number| read(*place(number)) }
      end

      # What those rows take up as joined rows.
      def reserved(rows, footprint) = rows.sum { |number| footprint.sizes(*place(number)).sum }

      # The frame of a row, and its position there.
      def place(number) = [@frames.fetch(number >> PLACE_BITS), [number & (1 << PLACE_BITS) - 1]]

      def read(frame, slots)
        @widest = [@widest, @fixed + @texts.sum { |slot| frame.column(slot).widest } + @free.sum { |slot| JoinedRowSize.payloads(frame, slot).max }].max
        return @slots.map { |slot| frame.values(slot, slots) }.transpose if @projected
        columns = Array.new(@width, Array.new(slots.length))
        @slots.each { |slot| columns[slot] = frame.values(slot, slots) }
        columns.transpose
      end
    end

    # The projected rows of a join, which leave when it is complete, and what each of them owes if that is
    # not one unit.
    class ResidentProjection
      def initialize
        @rows, @prices = [], []
      end

      def add(rows, prices)
        @rows.concat(rows)
        @prices.concat(prices) if prices
      end

      def each_part = (yield @rows, (@prices unless @prices.empty?) unless @rows.empty?)
    end

    # The same in a file database, where rows past work_mem move to scratch.
    class HeldProjection
      def initialize(engine)
        @spool = RowSpool.new(engine)
      end

      def add(rows, prices)
        @priced = !prices.nil?
        rows.each_with_index { |row, index| @spool.push(prices ? [prices[index], *row] : row) }
      end

      def each_part
        @spool.each_slice(JoinSteps::FRAME_ROWS) do |rows|
          next yield(rows, nil) unless @priced
          yield rows.map { |row| row.drop(1) }, rows.map(&:first)
        end
      end

      def close = @spool.close
    end

    # The joined rows of a block for a stage that needs them as rows, or nil. They hold only the values
    # the block reads.
    def column_joined_rows(plan)
      untested = nil
      rows = join_attempt(plan, filter_waits?(plan) && !tests_whole_join?(plan) ? :untested : :rows) do |join, frames, footprint|
        untested = join.untested?
        touched = flagged_columns(plan.touched.flatten(1))
        width = plan.input_width
        fits = JoinedRowSize.new(join.definitions, touched, work_mem) if @spilling && !footprint
        rows = @spilling && !fits && !footprint ? input_buffer(plan) : []
        frames.call do |frame|
          footprint&.leave(frame)
          if fits && !fits.take(frame)
            fits = nil
            rows = rows.each_with_object(input_buffer(plan)) { |row, spool| spool << row }
          end
          absent = Array.new(frame.length)
          columns = Array.new(width, absent)
          touched.each { |slot| columns[slot] = frame.values(slot) }
          joined = columns.transpose
          rows.is_a?(Array) ? rows.concat(joined) : joined.each { |row| rows << row }
        end
        next accounted_rows(plan, rows, footprint) if footprint
        next rows if rows.is_a?(SpooledRows)
        # DISTINCT and grouping may move their own state to scratch, and take their input from there.
        next input_buffer(plan).hold(rows, fits.taken) if fits && (plan.distinct || plan.aggregate)
        RowBuffer.adopt(self, rows, nil, mask: block_facts(plan).mask)
      end
      rows && untested ? tested_input(plan, rows) : rows
    end

    # The rows of a finished join, once the account has held the most that the join would have.
    def accounted_rows(plan, rows, footprint)
      return RowBuffer.adopt(self, rows, account_joined(footprint), mask: block_facts(plan).mask) unless @spilling
      query_memory_release(account_joined(footprint))
      input_buffer(plan).hold(rows, footprint.kept)
    end

    # Holds what the join would have, and then the rows that it leaves.
    def account_joined(footprint)
      most = footprint.peak
      owner = query_memory_owner
      query_memory_add(owner, most)
      query_memory_release(owner, most - footprint.kept)
      footprint.close
      owner
    end

    # The most that joined rows take up as scratch measures them. Rows within `limit` would not leave memory,
    # so the next stage can have them without measuring each.
    class JoinedRowSize
      DECIMAL = MemorySchedule::DECIMAL_GROUP * (ColumnProgram::MAX_DIGITS / ColumnProgram::GROUP_DIGITS + 1)

      attr_reader :taken

      def initialize(definitions, touched, limit)
        @limit, @taken = limit, 0
        forms = touched.to_h { |slot| [slot, ColumnForms.of(definitions[slot])] }
        @texts = touched.select { |slot| forms[slot] == :text }
        @row = MemorySchedule::ROW + definitions.length * MemorySchedule::VALUE + DECIMAL * forms.count { |_, form| form == :decimal }
        @free, others = touched.select { |slot| forms[slot].nil? }.partition { |slot| ColumnForms.engine_values?(definitions[slot]) }
        @limit = -1 if others.any?
      end

      def take(frame)
        @taken += frame.length * (@row + @texts.sum { |slot| frame.column(slot).widest }) + @free.sum { |slot| JoinedRowSize.payloads(frame, slot).sum } unless @limit.negative?
        @taken <= @limit
      end

      # What the values of a column without a typed form hold beside their slots.
      def self.payloads(frame, slot) = frame.values(slot).map { |value| value.nil? ? 0 : LogicalMemory.payload(value) }
    end

    # One run of a join: its plan, what that compiles to, the rows of the relations that no scan by column
    # reads, what it pays with, what an earlier run of the statement kept for it, if there was one, and what
    # it would hold as rows, if that is accounted for.
    JoinAttempt = Struct.new(:plan, :join, :inputs, :purse, :kept, :footprint)

    # The subqueries that the WHERE over joined rows has yet to run, under a limit. What they may spend and hold
    # is known only once the join is complete.
    def waiting_join_subqueries(plan)
      return [] unless (cost_limited? || @query_memory) && plan.residual_filter
      expression_nodes(plan.residual_filter).select { |node| %i[initplan query_membership].include?(node.kind) && !subquery_ran?(node) }
    end

    def filter_waits?(plan) = !waiting_join_subqueries(plan).empty?

    # Whether such a WHERE can test the frames of the finished join. Inputs that the row lanes read are held
    # till the end, which is too long for that.
    def tests_whole_join?(plan)
      known = plan.instance_variable_get(:@native_join_plans)&.[](:rows)
      known != false && (known.nil? || known.declined < MAX_DECLINES) && trap_free?(plan.residual_filter, subqueries: true) &&
        plan.relations.each_index.none? { |index| computed_input?(plan, index) }
    end

    # Whether a scan of a base relation, all of it or by primary key, reads its columns.
    def reads_columns?(plan, index)
      plan.relations[index].base? && plan.physical.probes[index].nil? && %i[full primary].include?((plan.physical.accesses[index] || PlanAccess::FULL).kind)
    end

    # Whether a base relation is read by its columns: whole, by primary key or through an index.
    def scans_columns?(plan, index) = reads_columns?(plan, index) || indexed_input?(plan, index)

    # Whether an index finds the rows of a base relation, all at once.
    def indexed_input?(plan, index)
      access = plan.physical.accesses[index]
      !@paths && plan.relations[index].base? && plan.physical.probes[index].nil? && !access.nil? && IndexReader.reads?(plan.relations[index].stored, access)
    end

    # The inputs a declined attempt had computed, for the row lanes to read.
    def held_inputs(plan) = @underway.held_inputs&.[](plan)
    def forget_inputs(plan) = @underway.held_inputs&.delete(plan)

    private

    # Whether a ceiling stops a join alike in whichever order its rows are made. A condition that can fail may
    # do so before the ceiling or after it. So may a key, since the row lanes compute those of every row before
    # they fold the first.
    def join_order_hidden?(plan, join)
      [*block_facts(plan).filters, *join.on_steps(plan), (plan.residual_filter unless join.untested?), *plan.group_expressions].compact
        .all? { |expression| trap_free?(expression, subqueries: true) }
    end

    # Runs a block over the frames of a join, or answers nil with nothing charged.
    def join_attempt(plan, role)
      return if @underway.held_inputs&.key?(plan)
      join = join_plan(plan, role) or return
      return if role != :untested && filter_waits?(plan) && !tests_whole_join?(plan)
      return if join.declined >= MAX_DECLINES || @query_memory && !measured_join?(plan)
      footprint = join_footprint(plan, join) if @query_memory
      inputs = computed_inputs(plan, join, footprint)
      return hold_inputs(plan, inputs) if inputs.value?(nil)
      footprint&.begin(inputs)
      attempt = meter_mark
      run = JoinAttempt.new(plan, join, inputs, JoinSteps::Purse.new(self), kept_join(plan), footprint)
      opened = @scratch&.keys
      done = begin
        catch(JoinFrames::DECLINED) do
          steps = join_steps(run)
          yield join, ->(&block) { each_frame(run, steps, &block) }, run.footprint, run.purse
        end
      rescue Error => error
        stopped = FoldLane::ENDING_STATES.include?(error.sqlstate)
        # The row lanes tell which limit or error comes first.
        raise if stopped && !@query_memory && join_order_hidden?(plan, join)
      end
      # A ceiling says nothing about the next run.
      if done then join.declined = 0
      elsif !stopped && !run.purse.short? then join.declined += 1
      end
      if done
        inputs.each_value(&:close)
        return done
      end
      (@scratch.keys - opened).each { |owner| discard(owner) } if opened
      meter_rewind(attempt)
      hold_inputs(plan, inputs)
    end

    # Leaves a join to the row lanes, with the computed inputs that are read already. They scan the others again.
    def hold_inputs(plan, inputs)
      scans, computed = inputs.partition { |_, rows| rows.is_a?(ReadInput) }
      scans.each { |_, scan| forget_values(scan.values) }
      (@underway.held_inputs ||= {}.compare_by_identity)[plan] = computed.to_h.compact
      nil
    end

    # Whether what a join holds is known from its frames alone. In a statement that may spill, a chain of
    # lookups keeps only complete rows.
    def measured_join?(plan) = !(@spilling && indexed_chain?(plan, join_order(plan)))

    def join_footprint(plan, join)
      if @spilling && (probes = grouped_probes(plan))
        relation = plan.relations[join_order(plan).first]
        return GroupedJoinFootprint.new(self, plan, join.definitions, @query_memory, work_mem, probes, waiting_keys(plan, relation, probes))
      end
      budget = work_mem if @spilling
      known = join.footprints[budget.nil?]
      return known.again(@query_memory, budget) if known&.plan.equal?(plan)
      steps = join_order(plan).drop(1).each_with_index.map { |index, step| [join_shape(plan, step, index), plan.physical.probes[index]] }
      hashed = steps.map { |shape, probe| !shape.hash_keys.nil? && probe.nil? }
      keeps_right = steps.map { |shape, probe| %i[right full].include?(shape.kind) && probe.nil? }
      made = JoinFootprint.new(self, plan, join.definitions, hashed, keeps_right, nil, budget, untested: join.untested?)
      join.footprints[budget.nil?] = made
      made.again(@query_memory, budget)
    end

    def join_plan(plan, role)
      return if @native_compilation_disabled || @native_columns_disabled || @plan_run.profile || @host_batch_source_charges || labeled_collations?
      plans = plan.instance_variable_get(:@native_join_plans) || plan.instance_variable_set(:@native_join_plans, {})
      known = plans[role]
      return if known == false
      unless known
        return plans[role] = false || nil unless joins_columns?(plan)
        return unless join_input_rows(plan) >= MIN_ROWS
        # A statement planned anew for other parameters mostly has the same block again.
        known = plan.programs&.find { |kept| kept.is_a?(JoinPlan) && kept.serves?(self, plan, role) }
        unless known
          known = JoinPlan.new(self, plan, role)
          plan.programs&.reject! { |kept| !kept.is_a?(JoinPlan) || kept.role == role }
          plan.programs&.push(known)
        end
        plans[role] = known
      end
      return known if known.ready?(self) { join_input_rows(plan) >= PlanColumns::FIRST_RUN_ROWS }
      plans[role] = false if known.unsupported?
      nil
    end

    # Whether every relation is read once or looked up by row.
    def joins_columns?(plan) = !plan.contradiction? && plan.relations.length > 1 && plan.relations.none?(&:lateral)

    # How many rows the scans of a join may read. The few that points find are not worth a program.
    def join_input_rows(plan)
      plan.relations.each_with_index.sum do |relation, index|
        next MIN_ROWS unless relation.base?
        plan.physical.probes[index] || plan.physical.accesses[index]&.point? ? 0 : relation.stored[:rows].length
      end
    end

    # Inputs ------------------------------------------------------------------------

    # Whether the rows of a relation come from the row lanes, before the join begins.
    def computed_input?(plan, index)
      !(read_per_row?(plan, index) || indexed_input?(plan, index) || reads_columns?(plan, index) && column_input(plan, index))
    end

    # The rows of the relations that no scan of a table's columns reads. They are read once, also when the
    # row lanes have to join them. Under a limit the scans before the last of them are read in their turn too,
    # since they are paid for and their rows are held while it runs. One that meets a limit answers nil, and
    # the row lanes go on from there.
    def computed_inputs(plan, join, footprint)
      computed = plan.relations.each_index.select { |index| computed_input?(plan, index) }
      return limited_inputs(plan, join, footprint, computed) if footprint || cost_limited?
      inputs = {}
      computed.each do |index|
        inputs[index] = begin
          relation_rows(plan, index)
        rescue Error => error
          # The relations before it have been read by then.
          (0...index).each { |earlier| relation_rows(plan, earlier) unless inputs.key?(earlier) || read_per_row?(plan, earlier) } unless FoldLane::ENDING_STATES.include?(error.sqlstate)
          raise
        end
      end
      inputs
    end

    # The scan of a base table that is read before the join begins, what it owes when the join gets to it, and
    # what else it changed (`values_since`).
    ReadInput = Struct.new(:parts, :units, :values) do
      def pay(purse) = purse.pay(units)

      def close = nil
    end

    def limited_inputs(plan, join, footprint, computed)
      inputs, owners = {}, []
      (0..computed.last.to_i).each do |index|
        next if computed.empty? || read_per_row?(plan, index)
        next inputs[index] = relation_rows(plan, index) if computed.include?(index)
        owners << query_memory_owner if footprint
        inputs[index] = read_input(plan, join, footprint, index, owners.last) or break
      end
      # What the join itself owes and holds begins with its first scan.
      owners.each { |owner| query_memory_release(owner) }
      debit(-inputs.each_value.grep(ReadInput).sum(&:units))
      inputs
    end

    # Reads the scan of a relation, whose rows `owner` holds for the `footprint`, or answers nil with nothing
    # charged.
    def read_input(plan, join, footprint, index, owner)
      attempt, spent = meter_mark, @cost
      run = JoinAttempt.new(plan, join, {}, JoinSteps::Purse.new(self))
      parts, offset = [], plan.relations[index].offset
      catch(JoinFrames::DECLINED) do
        each_input(run, index) do |*part|
          query_memory_add(owner, footprint.scanned_bytes(index, JoinFrames::ScanFrame.new(*part, offset), offset)) if owner
          # The row lanes would hold no more of it than this.
          JoinFrames.decline if owner && @spilling && owner.bytes > work_mem
          parts << part
        end
        run.purse.settle
        return ReadInput.new(parts, @cost - spent, values_since(attempt.values))
      end
      discard_column_run(attempt)
    rescue Error
      discard_column_run(attempt)
    end

    def column_input(plan, index)
      stored = plan.relations[index].stored
      ColumnSource.open(stored, primary_ranges(stored, plan.physical.accesses[index] || PlanAccess::FULL))
    end

    # Yields the batches of a relation as [batch, first, count, slots], where `slots` are those of its rows
    # that pass its conditions, or nil for all of them.
    def each_input(run, index, &block)
      plan, scan = run.plan, run.join.scans[index]
      case (input = run.inputs[index])
      when nil then nil
      when ReadInput
        input.pay(run.purse)
        return input.parts.each(&block)
      else return each_computed_input(plan, index, input, &block)
      end
      return each_indexed_part(plan, index, scan, run.purse, &block) if indexed_input?(plan, index)
      stored = plan.relations[index].stored
      ranges = primary_ranges(stored, plan.physical.accesses[index] || PlanAccess::FULL)
      each_scanned_part(stored, ranges, touched_ordinals(plan, index), scan, run.purse, &block)
    end

    # What was kept of a relation that holds the same rows in each run of the statement, or nil.
    def kept_input(run, index)
      return if run.kept.nil? || run.inputs.key?(index) || !run.kept.fixed?(self, index)
      run.kept.input(self, index, run.purse, run.footprint) { |take| each_input(run, index, &take) }
    end

    # The same for the rows that an index finds.
    def each_indexed_part(plan, index, scan, purse)
      reader = IndexReader.open(self, plan.relations[index].stored, plan.physical.accesses[index], plan.touched[index])
      test = ScanTest.new(self, scan, purse) if scan
      hand_on = lambda do |found|
        next found if found.length.zero?
        slots = test&.call(found, 0, found.length)
        yield found, 0, found.length, slots unless slots&.empty?
        reader.found
      end
      rest = reader.found
      reader.find(self, IndexReader::EMPTY, rest) do |found, owed|
        purse.pay(owed)
        rest = found.length < JoinSteps::FRAME_ROWS ? found : hand_on.call(found)
      end
      hand_on.call(rest)
    end

    # The same for the ranges of a table, whose conditions `scan` has.
    def each_scanned_part(stored, ranges, ordinals, scan, purse)
      source = ColumnSource.open(stored, ranges) or JoinFrames.decline
      purse.pay(ranges.sum { |range| primary_range_units(stored, range, ordinals) })
      test = ScanTest.new(self, scan, purse) if scan
      source.each do |batch, first, last|
        while first < last
          count = [last - first, JoinSteps::FRAME_ROWS].min
          purse.pay(count)
          slots = test&.call(batch, first, count)
          yield batch, first, count, slots unless slots&.empty?
          first += count
        end
      end
      trace_input(source, stored, scan)
    end

    def each_computed_input(plan, index, input)
      relation = plan.relations[index]
      batch = RowBatch.new(relation.base? ? relation.stored[:columns] : relation.columns, resident_input(input))
      0.step(batch.length - 1, JoinSteps::FRAME_ROWS) { |first| yield batch, first, [batch.length - first, JoinSteps::FRAME_ROWS].min, nil }
    end

    def resident_input(input)
      return input.rows unless input.is_a?(SpooledRows)
      JoinFrames.decline if input.spilled?
      input.to_a
    end

    # The rows of a relation that a step looks up again and again. In a file database they take up at most
    # work_mem, as the row lanes measure them.
    def input_side(run, index)
      kept = kept_input(run, index)
      unless kept
        side = gathered_input(run, index) { |&take| each_input(run, index, &take) }
        run.footprint&.scan(index, side, 0) if side.length.positive?
        return side
      end
      run.footprint&.scanned(index, kept.rows, kept.payload)
      kept.side ||= gathered_input(run, index) { |&take| kept.parts.each(&take) }
    end

    def gathered_input(run, index, &scan)
      gathered_side(touched_ordinals(run.plan, index), run.join.definitions[run.plan.relations[index].range], &scan)
    end

    # The rows that a scan of the columns `ordinals` yields.
    def gathered_side(ordinals, definitions, &scan)
      side = JoinFrames::Side.new
      row = MemorySchedule::ROW + ordinals.length * MemorySchedule::VALUE
      texts = ordinals.select { |ordinal| ColumnForms.of(definitions[ordinal]) == :text }
      others = ordinals.select { |ordinal| ColumnForms.engine_values?(definitions[ordinal]) }
      held = 0
      scan.call do |batch, first, count, slots|
        rows = slots ? slots.length : count
        side.add(batch, first, count, slots)
        next unless spill_available?
        held += rows * (row + texts.sum { |ordinal| JoinFrames.typed(batch, ordinal).widest })
        held += others.sum { |ordinal| batch.values(ordinal, slots || (first...first + count).to_a).sum { |value| LogicalMemory.payload(value) } }
        JoinFrames.decline if held > work_mem
      end
      side
    end

    # The conditions of a scan over the slots of a batch.
    class ScanTest
      def initialize(engine, scan, purse)
        @engine, @scan, @purse = engine, scan, purse
        @inputs = engine.column_inputs(scan) or JoinFrames.decline
        @absent = @inputs.include?(nil)
      end

      def call(batch, first, count)
        unless @batch.equal?(batch)
          @batch = batch
          columns = @scan.layout(false).ordinals.map { |ordinal| JoinFrames.typed(batch, ordinal) }
          dense = !@absent && columns.all?(&:dense)
          @kernel = @scan.kernel(dense)
          @values = @scan.layout(dense).ordinals.map { |ordinal| batch.column(ordinal).values }
        end
        state, slots = [0, 0, 0, 0], []
        @kernel.call(@values, first, first + count, @inputs, state, nil, slots) or JoinFrames.decline
        @purse.pay(state[ColumnProgram::FILTERING])
        slots.select! { |slot| @engine.passes?(@scan.rest, batch.row(slot)) } unless @scan.rest.empty?
        slots
      end
    end

    def trace_input(source, stored, scan)
      return unless @paths
      source.each_range { |range, length| @paths.add(range.low || range.high ? 'scan/range' : 'scan/row', length, PathCapture.built(stored)) }
      @paths.filter(source.length) if scan
    end

    # Steps -------------------------------------------------------------------------

    def join_steps(run)
      plan, join, purse = run.plan, run.join, run.purse
      join_order(plan).drop(1).each_with_index.map do |index, step|
        shape = join_shape(plan, step, index)
        found = join_step_for(run, step, index, shape)
        found.footprint = run.footprint&.stages&.at(step)
        found.tests = JoinPlan.clauses(plan, step).filter_map do |clause|
          condition = join.tests[clause] or next
          units = found.proves? ? proved_units(plan.join_on(clause), join.definitions, step_pairs(plan, index, shape)) : nil
          units ? JoinSteps::ProvedTest.new(units, purse) : JoinSteps::FrameTest.new(self, condition, purse)
        end
        found
      end
    end

    def join_step_for(run, step, index, shape)
      relation = run.plan.relations[index]
      return probe_step(run.plan, run.join, index, shape, run.purse) if run.plan.physical.probes[index]
      keys = shape.hash_keys&.map { |key| JoinSteps::KeyColumn.of(key, run.join.definitions) || JoinFrames.decline }
      side = input_side(run, index)
      unless keys
        loop_keys = run.join.loops[step]
        # Its table is an extra that the account does not have (memory.md §5.4).
        JoinFrames.decline if loop_keys && @query_memory && !query_memory_room?(side.length * LoopKeys::ENTRY)
        return JoinSteps::KeyedLoopStep.new(self, shape.kind, relation.range, run.purse, side, loop_keys) if loop_keys
        return JoinSteps::LoopStep.new(shape.kind, relation.range, run.purse, side)
      end
      kept = run.kept&.known(index)
      table = kept&.table || JoinSteps::KeyTable.new(side, keys, keys.map { |key| key.right - relation.offset })
      kept.table = table if kept
      run.footprint&.table(join_order(run.plan).index(index) - 1, table)
      JoinSteps::HashStep.new(shape.kind, relation.range, run.purse, table)
    end

    def probe_step(plan, join, index, shape, purse)
      relation, access = plan.relations[index], plan.physical.probes[index]
      stored = relation.stored
      filter = JoinSteps::FrameTest.new(self, join.scans[index], purse) if join.scans[index]
      if (slot = point_probe(stored, access, join.definitions))
        return JoinSteps::PointStep.new(self, shape.kind, relation.range, purse, stored, slot, touched_ordinals(plan, index), filter)
      end
      slots = probe_siblings(access)
      if access.kind == :primary && (stored[:rows].is_a?(ResidentRows) || stored[:rows].is_a?(PagedRows))
        ordinals = touched_ordinals(plan, index)
        return JoinSteps::RangeStep.new(shape.kind, relation.range, purse, stored, slots, filter) do |left|
          ranges = primary_ranges(stored, access, left)
          [ranges.sum { |range| primary_range_units(stored, range, ordinals) }, ranges]
        end
      end
      touched = plan.touched[index]
      if !@paths && (reader = IndexReader.open(self, stored, access, touched))
        return JoinSteps::IndexStep.new(self, shape.kind, relation.range, purse, reader, slots, filter)
      end
      JoinSteps::ProbeStep.new(self, shape.kind, relation.range, purse, stored[:columns], slots, filter) do |left, &block|
        each_access_row(stored, access, touched, left: left, filtered: !filter.nil?, eager: true, &block)
      end
    end

    # The slot whose value is the whole primary key a probe asks for, or nil.
    def point_probe(stored, access, definitions)
      return unless JoinSteps::PointReader.finds?(stored, access)
      equality = access.equalities.first
      source = equality.sources.first.expression
      return unless sibling_column?(source)
      slot = source.value[1]
      slot if JoinSteps::PointReader.comparable?(definitions[slot][:type], equality.type)
    end

    # The slots of the rows on the left that an access reads.
    def probe_siblings(access)
      access_expressions(access).flat_map { |source| expression_nodes(source).filter_map { |node| node.value[1] if sibling_column?(node) } }.uniq
    end

    # The expressions that the bounds of an access depend on.
    def access_expressions(access)
      pending = access.bound ? access.bound[:arms].map(&:last) : [access.terms, access.equalities.map { |equality| equality.sources.map(&:expression) }]
      pending += access.members.map { |member| [member.source, member.clip.map(&:source), member.intervals.to_a.map { |interval| [interval.terms.map(&:source), interval.array] }] } if access.members
      pending << access.range.terms.map(&:source) if access.range
      pending.flatten.compact
    end

    # The pairs of slots a lookup has compared.
    def step_pairs(plan, index, shape)
      probe = plan.physical.probes[index]
      return shape.hash_keys.map { |key| [key.left, key.right] } unless probe
      equality = probe.equalities.first
      [[equality.sources.first.expression.value[1], plan.relations[index].offset + equality.column]]
    end

    # What an ON clause made only of equalities between integers that `pairs` holds costs for a row that it
    # accepts, or nil.
    def proved_units(clause, definitions, pairs)
      units = 0
      ColumnScans::ScanPlan.steps(clause).each do |step|
        next units += step if step.is_a?(Integer)
        return unless step.kind == :binary && step.value == '=' && step.args.all? { |argument| argument.kind == :column }
        slots = step.args.map(&:value)
        return unless pairs.any? { |pair| pair == slots || pair == slots.reverse } && slots.all? { |slot| ColumnForms.of(definitions[slot]) == :integer }
        units += CostSchedule::OPERATOR_EVAL
      end
      units
    end

    # Yields the joined rows, a frame at a time and each run through every step before the next begins.
    def each_frame(run, steps, &block)
      plan, join, purse = run.plan, run.join, run.purse
      waiting = join.filter_test ? waiting_join_subqueries(plan) : []
      return each_tested_frame(run, steps, waiting, &block) unless waiting.empty?
      test = JoinSteps::FrameTest.new(self, join.filter_test, purse) if join.filter_test
      walk_join(run, steps, test, &block)
    end

    # Yields the rows of the finished join that pass its WHERE, whose subqueries first run for its first row.
    # The frames wait for that by position, where the row lanes hold the rows.
    def each_tested_frame(run, steps, waiting)
      plan, frames, held = run.plan, [], 0
      row = MemorySchedule::ROW + plan.input_width * MemorySchedule::VALUE
      walk_join(run, steps, nil) do |frame|
        frames << frame
        JoinFrames.decline if @spilling && (held += frame.length * row) > work_mem
      end
      return if frames.empty?
      first = Array.new(plan.input_width)
      flagged_columns(plan.touched.flatten(1)).each { |slot| first[slot] = frames[0].values(slot, [0])[0] }
      owner = run.footprint&.finish_join(self)
      run_first_subqueries(plan.residual_filter, waiting, [first], 0, 0) or JoinFrames.decline
      query_memory_release(owner) if owner
      run.footprint&.refresh
      test = JoinSteps::FrameTest.new(self, run.join.filter_test, run.purse)
      count = 0
      while (frame = frames.shift)
        count += frame.length
        slots = test.call(frame)
        frame = JoinFrames::JoinedFrame.new(frame, slots, nil, slots, 0...0) if slots
        yield frame unless frame.length.zero?
      end
      run.purse.settle
      @paths&.filter(count)
    end

    def walk_join(run, steps, test, &block)
      plan, join, purse = run.plan, run.join, run.purse
      joined = 0
      walk = lambda do |depth, frame|
        next steps[depth].join(frame) { |found| walk.call(depth + 1, found) } if depth < steps.length
        joined += frame.length
        slots = test&.call(frame)
        frame = JoinFrames::JoinedFrame.new(frame, slots, nil, slots, 0...0) if slots
        block.call(frame) unless frame.length.zero?
      end
      driver = join_order(plan).first
      offset = plan.relations[driver].offset
      if (kept = kept_input(run, driver))
        run.footprint&.scanned(driver, kept.rows, kept.payload)
        whole = kept_driver(run, kept, driver, steps[0]) if kept.lasting? && steps[0].is_a?(JoinSteps::HashStep) && steps[0].few?(kept.rows)
        if whole then steps[0].join_whole(kept.whole, whole) { |found| walk.call(1, found) }
        else (kept.frames ||= kept.parts.map { |part| JoinFrames::ScanFrame.new(*part, offset) }).each { |frame| walk.call(0, frame) }
        end
      else
        each_input(run, driver) do |batch, first, count, slots|
          frame = JoinFrames::ScanFrame.new(batch, first, count, slots, offset)
          run.footprint&.scan(driver, frame, offset)
          walk.call(0, frame)
        end
      end
      steps.each_with_index do |step, depth|
        step.unmatched(join.definitions) do |frame|
          step.footprint&.add(frame)
          walk.call(depth + 1, frame)
        end
      end
      purse.settle
      return unless @paths
      steps.each_with_index { |step, depth| trace_step(plan, join_order(plan)[depth + 1], step) }
      @paths.filter(joined) if test
    end

    # The rows of a kept first relation by the keys that its first step looks up, or nil when they do not fit.
    def kept_driver(run, kept, index, step)
      return kept.table unless kept.table.nil?
      offset = run.plan.relations[index].offset
      side = catch(JoinFrames::DECLINED) { gathered_input(run, index) { |&take| kept.parts.each(&take) } }
      return kept.table = false unless side
      kept.whole = JoinFrames::ScanFrame.new(side, 0, side.length, nil, offset)
      kept.table = JoinSteps::KeyTable.new(side, step.keys, step.keys.map { |key| key.left - offset })
    end

    def trace_step(plan, index, step)
      label = step.is_a?(JoinSteps::HashStep) ? 'join/hash' : plan.physical.probes[index] ? 'join/index' : 'join/nested'
      @paths.add(label, step.probes)
    end

    # Projections ---------------------------------------------------------------------

    # Answers what the computed values of the rows owe beside the one unit of each, and the bytes they take up.
    def project_frame(join, frame, from, to, inputs, absent, projected)
      columns = join.layout(false).ordinals.map { |slot| frame.column(slot) }
      dense = !absent && columns.all?(&:dense)
      values = join.layout(dense).ordinals.map { |slot| frame.column(slot).values }
      total = built = 0
      from.step(to - 1, JoinSteps::FRAME_ROWS) do |first|
        last = [first + JoinSteps::FRAME_ROWS, to].min
        rows, spent, state = [], ([] if join.priced?), [0, 0, 0, 0]
        join.kernel(dense).call(values, first, last, inputs, state, spent, rows) or JoinFrames.decline
        built += state[ColumnProgram::HELD]
        next projected.add(rows, nil) unless spent
        before = 0
        prices = spent.each_slice(2).map do |owed, _|
          price = owed - before + CostSchedule::ROW_PRODUCED
          before = owed
          price
        end
        total += before + rows.length
        projected.add(rows, prices)
      end
      [total, built]
    end
  end
  Engine.include(JoinColumns)
end
