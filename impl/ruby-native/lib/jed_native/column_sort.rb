# frozen_string_literal: true

module JedNative
  # A sort over one base table, by column. A program tests the filter, pays for the keys and hands over
  # the slots and keys of the rows that may still matter; with a LIMIT that is only those before the last
  # row the sort would keep so far. The rows stay as their projection makes them, and the keys of all
  # sort as one Integer each (key_order.rb). It pays what stream_sort and sort_rows pay for the same rows.
  module ColumnSort
    # How many rows a sort with a LIMIT holds, for each it keeps, before it drops the others.
    SLACK = 2
    LEAST_HELD = 64

    # The part of a program that hands rows to a sort.
    module SortKeys
      # `late` are the keys no program has a form for, by their place in the order: decimals of any scale,
      # whose values are taken from the rows the program lets through. Every row pays for them.
      attr_reader :key_forms, :late

      def cutoff? = @sort.cutoff

      private

      def describe_sort(engine, plan, keep)
        @openings, @folds, @bulk = [], [], false
        keys = engine.sort_key_expressions(plan)
        @key_forms = keys.map { |key| ColumnForms.of_type(key.type) }
        @late = keys.each_with_index.filter_map { |key, index| [index, key.value] if key.kind == :column && ColumnForms.free_decimal?(@definitions[key.value]) }.to_h
        first = plan.order.first
        @sort = ColumnProgram::Sort.new(keys: keys.reject.with_index { |_, index| @late.key?(index) }, holds: true,
                                        cutoff: !keep.nil? && @late.empty? && %i[integer decimal text float].include?(@key_forms.first),
                                        descending: first.descending, equal: keys.length > 1)
      end
    end

    # What the scan of a sort compiles to.
    class SortPlan < PlanColumns::ColumnPlan
      include SortKeys

      def initialize(engine, plan, keep)
        prepare(engine, plan.relations.first.stored[:columns], plan.residual_filter, existence: ColumnLookups.existence(plan))
        describe_sort(engine, plan, keep)
      end
    end

    # The rows a sort holds, and their keys: in the order they came until `sorted` answers.
    class HeldRows
      # `units` are what the keys owe that the program does not pay for.
      attr_reader :rows, :output, :cutoff, :units

      def initialize(columnar, order, keep)
        @columnar, @order, @keep = columnar, order, keep
        @rows, @slots = [], []
        @keys = order.map { [] }
        @output = [@slots, *@keys.reject.with_index { |_, index| columnar.late.key?(index) }]
        @units = 0
        # Every row goes on: whether NULL does, whether the other values do, and the bound.
        @cutoff = [true, true, nil]
      end

      # Takes the rows of `batch` whose slots the program has put out, as the block makes them.
      def take(batch)
        return if @slots.empty?
        @rows.concat(yield(@slots))
        @columnar.late.each do |index, ordinal|
          values = batch.values(ordinal, @slots)
          @units += KeyOrder.key_units(values)
          @keys[index].concat(values)
        end
        @slots.clear
        narrow if @keep && @rows.length >= SLACK * @keep && @rows.length >= LEAST_HELD
      end

      # The numbers of the rows in the order of the sort, or of the first the sort keeps.
      def sorted
        keys = @order.each_with_index.map { |slot, index| KeyOrder::Key.new(codes(index), slot.descending, slot.nulls_first) }
        order = KeyOrder.permutation(keys, @keep)
        # The rows held are the first to come until one after them takes a place.
        @replaced ||= !@keep.nil? && order.any? { |number| number >= @keep }
        order
      end

      # The first of each run of rows in `order` that agree on the leading `count` keys.
      def leaders(order, count)
        leading = Array.new(count) { |index| codes(index) }
        previous = nil
        order.select do |number|
          leader = previous.nil? || leading.any? { |values| values[number] != values[previous] }
          previous = number
          leader
        end
      end

      # Whether a row ever took the place of another.
      def replaced? = @replaced

      private

      # The scales of decimals may lie too far apart for Integers.
      def codes(index)
        return KeyOrder.raw_codes(@columnar.key_forms[index], @keys[index]) unless @columnar.late.key?(index)
        KeyOrder.codes(@keys[index]) || throw(:wide, :full)
      end

      # Drops the rows the sort no longer keeps. Those left stay in the order they came, which decides ties.
      def narrow
        order = @keep.zero? ? [] : sorted
        last = @keys.first[order.last] if @keep.positive?
        order.sort!
        [@rows, *@keys].each { |values| values.replace(KeyOrder.gather(values, order)) }
        return @cutoff.replace([false, false, nil]) if @keep.zero?
        return unless @columnar.cutoff?
        ties = @order.length > 1
        first = @order.first.nulls_first
        # No value comes after NaN, and nothing compares with it.
        last = nil if (endless = last.is_a?(Float) && last.nan?)
        @cutoff.replace(endless ? [first, true, nil] : last.nil? ? [ties, !first, nil] : [first, nil, last])
      end
    end

    def sorts_scan?(plan)
      return false unless plan.sorted? && plan.relations.length == 1 && plan.relations.first.base?
      return false if plan.aggregate || !plan.windows.empty? || plan.distinct || plan.distinct_on && plan.physical.top_k
      %i[full primary].include?((plan.physical.accesses.first || PlanAccess::FULL).kind)
    end

    # Runs the whole block. nil when the row operators have to: a part of it has no program, or a limit
    # would be reached, which they then report where it is.
    def column_sort(plan, output)
      columnar = sort_plan(plan) or return
      keep = plan.physical.top_k
      held = sort_reservation(plan)
      return if held == :unknown
      attempt = meter_mark
      run, = column_run(plan, columnar, width: order_units(keep) * CostSchedule::ORDER_WORK)
      return unless run
      taken = HeldRows.new(columnar, plan.order, keep)
      run.groups = taken.cutoff
      reader = SortedRowReader.new(self, plan)
      outcome = catch(:wide) do
        run.call(output: taken.output) do |batch|
          taken.take(batch) { |slots| reader.read(batch, slots) }
          throw(:wide, :full) if spill_available? && taken.rows.length * reader.widest > work_mem
        end
      end
      if outcome == :ceiling && streaming_sort?(plan)
        # Rows are left, so the scan cannot end within the ceiling. A sort that starts after its scan is
        # tested only where a row leaves it.
        debit(run.owed)
        guard
      end
      order = catch(:wide) { taken.sorted } if outcome == :done
      return discard_column_run(attempt) if outcome != :done || order == :full || cost_limited? && run.owed + taken.units >= cost_headroom
      order = taken.leaders(order, plan.distinct_on) if plan.distinct_on
      if held
        owner = sort_owner(held, run.folded, keep, taken.replaced?) or return discard_column_run(attempt)
      end
      debit(run.owed + taken.units)
      trace_column_sort(plan, run, keep)
      rows = KeyOrder.gather(taken.rows, row_window(plan, order))
      if reader.projected? then output.pass_all(rows)
      else host_batch_rows(rows, plan.projections, pulled: true).each { |row| output.project(row) }
      end
      query_memory_release(owner) if owner
      true
    end

    # Makes the rows a sort holds: finished ones where every projection names a column.
    class SortedRowReader
      # The most bytes a row of the batches read so far takes.
      attr_reader :widest

      def initialize(engine, plan)
        @projected = plan.projections.map(&:value) if engine.bare_projections?(plan)
        definitions = plan.relations.first.stored[:columns]
        @ordinals = @projected&.uniq || engine.touched_ordinals(plan, 0)
        @texts = @ordinals.select { |ordinal| ColumnForms.of(definitions[ordinal]) == :text }
        decimals = @ordinals.count { |ordinal| definitions[ordinal][:type] == 'decimal' }
        @fixed = PlanStreams::HEAP_ROW + PlanStreams::HEAP_VALUE * @ordinals.length + DECIMAL_BYTES * decimals
        @unformed, others = @ordinals.reject { |ordinal| ColumnForms.of(definitions[ordinal]) }.partition { |ordinal| ColumnForms.free_decimal?(definitions[ordinal]) }
        @fixed = Float::INFINITY unless others.empty?
        @bounded = engine.spill_available?
        @widest = 0
        @rows = ColumnScans::BatchRows.new(plan, 0, @ordinals, nil) unless @projected
      end
      # The digits of a decimal that has a typed form.
      DECIMAL_BYTES = MemorySchedule::DECIMAL_GROUP * (ColumnProgram::MAX_DIGITS / ColumnProgram::GROUP_DIGITS + 1)

      def projected? = !@projected.nil?

      def read(batch, slots)
        width = @fixed + @texts.sum { |ordinal| batch.column(ordinal)&.widest || 0 }
        width += @unformed.sum { |ordinal| batch.values(ordinal, slots).map { |value| LogicalMemory.payload(value) }.max || 0 } if @bounded
        @widest = width if width > @widest
        return @rows.read(batch, slots) unless @projected
        return @projected.map { |ordinal| batch.values(ordinal, slots) }.transpose if batch.is_a?(LeafBatch)
        slots.map { |slot| batch.row(slot).values_at(*@projected) }
      end
    end

    # The keys of a block's order as expressions over its input.
    def sort_key_expressions(plan)
      plan.order.map do |slot|
        next plan.order_expressions[slot.slot - plan.order_base] if slot.slot >= plan.order_base
        Expression.new(kind: :column, type: input_slot_type(plan, slot.slot), value: slot.slot)
      end
    end

    # Whether every projection is a column whose value leaves as it is.
    def bare_projections?(plan)
      !plan.projections.empty? && plan.projections.all? { |expression| expression.kind == :column && (expression.collation.nil? || expression.collation.lone) }
    end

    private

    def sort_plan(plan)
      return if !typed_operators? || @plan_run.profile || @host_batch_source_charges || plan.order.any?(&:collation)
      columnar = plan.instance_variable_get(:@native_sort_plan)
      return if columnar == false
      columnar ||= plan.instance_variable_set(:@native_sort_plan, SortPlan.new(self, plan, plan.physical.top_k))
      if columnar.ready?(self) { long_scan?(plan) }
        # Collated text takes its collation with it, which a typed column does not hold.
        return columnar unless (labeled_collations? || @native_text_compilation_disabled) && (columnar.text? || plan.projections.any? { |expression| collatable_type?(expression.type) })
      elsif columnar.unsupported? then plan.instance_variable_set(:@native_sort_plan, false)
      end
      nil
    end

    # The bytes that the row sort reserves for each row it holds, nil without a memory limit, or :unknown
    # where they differ by row or the rows could move to scratch.
    def sort_reservation(plan)
      return unless accounts_memory?
      return :unknown unless @query_memory && plan.order_expressions.empty? && plan.distinct_on.nil? && heap_fits?(plan)
      definitions = plan.relations.first.stored[:columns]
      return :unknown unless touched_ordinals(plan, 0).all? { |ordinal| %i[integer boolean float].include?(ColumnForms.of(definitions[ordinal])) }
      query_memory_row_bytes(Array.new(definitions.length), nil, block_facts(plan).mask)
    end

    # Reserves the most that the row sort holds at once, and keeps what it holds at the end. It holds one
    # row more than it keeps while it replaces one.
    def sort_owner(bytes, count, keep, replaced)
      count = keep if keep && keep < count
      peak = (count + (replaced ? 1 : 0)) * bytes
      return if peak > @query_memory.limit - @query_memory.used
      query_memory_owner.tap do |owner|
        query_memory_add(owner, peak)
        query_memory_release(owner, bytes) if replaced
      end
    end

    def trace_column_sort(plan, run, keep)
      return unless @paths
      trace_scan(plan, run.source, stream: streaming_sort?(plan))
      @paths.filter(run.visited) if plan.residual_filter
      @paths.sort(keep, run.folded)
    end
  end
  Engine.include(ColumnSort)
end
