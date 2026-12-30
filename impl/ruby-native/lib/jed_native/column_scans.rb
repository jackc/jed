# frozen_string_literal: true

module JedNative
  # Rows for the stages that need them, read and tested by column. A program finds the slots whose rows
  # pass the conditions it can test, the evaluator tests the others on those rows alone, and a row holds
  # only the values its block reads.
  module ColumnScans
    # Fewer rows than this are not worth a pass by column.
    MIN_ROWS = 64

    # What the scan of one relation compiles to: the slots that pass its first conditions.
    class ScanPlan < PlanColumns::ColumnPlan
      # The conditions left to the evaluator, in the form of `ColumnProgram#emit_steps`.
      attr_reader :rest

      # `existence` holds the hashed EXISTS nodes of a filter over the whole input row.
      def initialize(engine, definitions, filter, existence: nil)
        prepare(engine, definitions, nil, existence: existence)
        @openings, @outputs = [], :slots
        steps = ScanPlan.steps(filter)
        count = tested(steps, engine)
        @filter, @rest = steps.first(count), steps.drop(count)
        @filter << @rest.shift while @rest.first.is_a?(Integer)
        @refused = @filter.none?(Expression)
      end

      def layout(dense) = (super unless @refused)

      # Conditions without a program are tested on the rows that pass the others.
      def ready?(engine)
        @calls = false
        super
      end

      # An AND of a filter owes its unit before either side is tested, and stops at the first condition
      # that is not TRUE.
      def self.steps(filter, steps = [])
        return steps << filter unless filter.instance_variable_defined?(:@native_filter_conjunction)
        steps << 1
        filter.args.each { |argument| steps(argument, steps) }
        steps
      end

      private

      # How many steps from the first have a program. The others may only be tested where a pass that is
      # discarded leaves nothing behind.
      def tested(steps, engine)
        return steps.length if program?(steps)
        count = steps.index { |step| step.is_a?(Expression) && !program?([step]) } || steps.length
        steps.drop(count).all? { |step| step.is_a?(Integer) || engine.discard_safe?(step) } ? count : 0
      end

      def program?(steps)
        !ColumnProgram.prepare(@definitions, types: @types, dense: false, filter: steps, outputs: :slots, existence: @existence).nil?
      end
    end

    # The rows of a relation that pass `filter`, or nil when they have to be read one by one, which is also
    # so for a scan that a ceiling would stop. `residual` says that the filter is the block's own.
    def column_rows(plan, index, left, filter, residual: false)
      return if left || plan.contradiction? || @query_memory || @spilling || @plan_run.profile || @native_columns_disabled || @host_batch_source_charges
      stored = plan.relations[index].stored
      return if plan.physical.probes[index] || !%i[full primary].include?((plan.physical.accesses[index] || PlanAccess::FULL).kind)
      return if plan.relations.length == 1 && plan.physical.reverse? && plan.windows.empty?
      return if stored[:rows].length < MIN_ROWS || labeled_collations?
      scan = scan_plan(plan, index, filter, residual) if filter
      return if filter && scan.nil?
      attempt = meter_mark
      rows = filter ? tested_rows(plan, index, scan) : whole_rows(plan, index)
      return discard_column_run(attempt) unless rows
      RowBuffer.adopt(self, rows, nil, mask: plan.touched[index])
    rescue Error
      discard_column_run(attempt) if attempt
    end

    def scan_plan(plan, index, filter, residual)
      return if @native_compilation_disabled
      plans = plan.instance_variable_get(:@native_scan_plans) || plan.instance_variable_set(:@native_scan_plans, {})
      scan = plans[residual ? -1 : index] ||= ScanPlan.new(self, plan.relations[index].stored[:columns], filter, existence: (ColumnLookups.existence(plan) if residual))
      scan if scan.ready?(self)
    end

    def tested_rows(plan, index, scan)
      run, = column_run(plan, scan, index: index)
      return unless run
      reader = BatchRows.new(plan, index, touched_ordinals(plan, index), row_reference_columns(plan, index))
      rows, slots = [], []
      outcome = run.call(output: slots) do |batch|
        found = reader.read(batch, slots)
        found.select! { |row| passes?(scan.rest, row) } unless scan.rest.empty?
        rows.concat(found)
        slots.clear
      end
      return if outcome != :done || cost_limited? && run.units + run.visited >= cost_headroom
      debit(run.units + run.visited)
      @paths&.filter(run.visited)
      trace_scan(plan, run.source, index)
      rows
    end

    def passes?(steps, row)
      steps.all? do |step|
        next evaluate(step, row) == true unless step.is_a?(Integer)
        debit(step)
        true
      end
    end

    # Every row of a relation, paid for together.
    def whole_rows(plan, index)
      stored = plan.relations[index].stored
      ranges = primary_ranges(stored, plan.physical.accesses[index] || PlanAccess::FULL)
      source = ColumnSource.open(stored, ranges) or return
      ordinals = touched_ordinals(plan, index)
      units = ranges.sum { |range| primary_range_units(stored, range, ordinals) }
      return if cost_limited? && units + stored[:rows].length >= cost_headroom
      reader = BatchRows.new(plan, index, ordinals, row_reference_columns(plan, index))
      rows = []
      source.each do |batch, first, last|
        rows.concat(batch.is_a?(LeafBatch) ? reader.read(batch, (first...last).to_a) : batch.slice(first, last))
      end
      debit(units + rows.length)
      trace_scan(plan, source, index)
      rows
    end

    # The large values a join keeps as references (plan_relations.rb).
    def row_reference_columns(plan, index)
      return unless plan.relations.length > 1
      (block_facts(plan).deferrable ||= deferrable_columns(plan))[index]
    end

    # Makes the rows of a batch.
    class BatchRows
      def initialize(plan, index, ordinals, deferrable)
        @ordinals, @deferrable = ordinals, deferrable
        @width = plan.relations[index].stored[:columns].length
      end

      def read(batch, slots)
        return slots.map { |slot| batch.row(slot) } unless batch.is_a?(LeafBatch)
        batch.rows(slots, @ordinals, @width) || slots.map { |slot| @deferrable ? batch.row(slot).selected(@ordinals, @deferrable) : batch.row(slot) }
      end
    end
  end
  Engine.include(ColumnScans)
end
