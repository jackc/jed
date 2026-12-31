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
      # What a program calls the evaluator for although it could be left to the rows that pass the rest: most of
      # a row's work is around these.
      CALLED_KINDS = %i[regex_operator json_operator].freeze

      # The conditions left to the evaluator, in the form of `ColumnProgram#emit_steps`.
      attr_reader :rest

      # `existence` holds the hashed EXISTS nodes of a filter over the whole input row. `steps` are those of
      # the filter that are left of one.
      def initialize(engine, definitions, filter, existence: nil, steps: ScanPlan.steps(filter))
        prepare(engine, definitions, nil, existence: existence, scales: true)
        @openings, @outputs = [], :slots
        count = tested(steps, engine)
        @filter, @rest = steps.first(count), steps.drop(count)
        @filter << @rest.shift while @rest.first.is_a?(Integer)
        @refused = @filter.none?(Expression)
      end

      def layout(dense) = (super unless @refused)

      def ready?(_)
        @calls ||= false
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

      # How many steps from the first have a program. The others are tested on the rows that pass these. A step may
      # only call the evaluator where a pass that is discarded leaves nothing behind.
      def tested(steps, engine)
        return steps.length if program?(steps)
        count = steps.index { |step| step.is_a?(Expression) && !program?([step]) } || steps.length
        return 0 unless steps.drop(count).all? { |step| step.is_a?(Integer) || engine.discard_safe?(step, program: true) }
        return count unless steps.grep(Expression).any? { |step| ColumnProgram.nodes(step).any? { |node| CALLED_KINDS.include?(node.kind) } } && !engine.labeled_collations? && program?(steps, calls: true)
        @calls = true
        steps.length
      end

      def program?(steps, calls: false)
        !ColumnProgram.prepare(@definitions, types: @types, dense: false, filter: steps, outputs: :slots, existence: @existence, calls: calls).nil?
      end
    end

    # The rows of a relation that pass `filter`, or nil when they have to be read one by one, which is also
    # so for a scan that a ceiling would stop. `residual` says that the filter is the block's own.
    def column_rows(plan, index, left, filter, residual: false)
      return if left || plan.contradiction? || @plan_run.profile || @native_columns_disabled || @host_batch_source_charges
      stored = plan.relations[index].stored
      return if plan.physical.probes[index] || !%i[full primary].include?((plan.physical.accesses[index] || PlanAccess::FULL).kind)
      return if plan.relations.length == 1 && plan.physical.reverse? && plan.windows.empty?
      return if stored[:rows].length < MIN_ROWS || labeled_collations?
      scan = scan_plan(plan, index, filter, residual) if filter
      return if filter && scan.nil?
      attempt = meter_mark
      # Under a limit each batch is reserved, or goes to its spool, before the next is read.
      kept = accounts_memory? || @spilling ? stage_rows(plan.touched[index]) : RowBuffer.new(self, mask: plan.touched[index], owner: nil)
      done = catch(:untyped) do
        next whole_rows(plan, index, kept) unless filter
        tested_rows(plan, index, scan, kept, whole: residual && !@query_memory.nil?)
      end
      return kept if done
      discard_rows(kept, attempt)
    rescue Error
      discard_rows(kept, attempt) if kept
    end

    def discard_rows(kept, attempt)
      discard(kept) if kept.is_a?(SpooledRows)
      discard_column_run(attempt)
    end

    def scan_plan(plan, index, filter, residual)
      return if @native_compilation_disabled
      plans = plan.instance_variable_get(:@native_scan_plans) || plan.instance_variable_set(:@native_scan_plans, {})
      scan = plans[residual ? -1 : index] ||= ScanPlan.new(self, plan.relations[index].stored[:columns], filter, existence: (ColumnLookups.existence(plan) if residual))
      scan if scan.ready?(self) { long_scan?(plan, index) }
    end

    # Hands rows of a batch to the next stage, which reserves them together where their `bytes` are known.
    def keep_batch(kept, rows, bytes = nil)
      return kept.rows.concat(rows) if kept.is_a?(RowBuffer) && kept.owner.nil?
      return if bytes && kept.append(rows, bytes)
      rows.each { |row| kept << row }
    end

    # The filter of a block narrows a relation that was read as a `whole`: all of its rows are reserved, and
    # those that fail give theirs back at the end. In a statement that may spill, the rows that pass are a copy.
    def tested_rows(plan, index, scan, kept, whole:)
      # A subquery of the evaluator's conditions would reserve its own rows among these.
      return if (@query_memory || @spilling) && scan.rest.any? { |step| step.is_a?(Expression) && ColumnProgram.uncalled?(step) }
      input = InputFootprint.new(self, plan, @spilling) if whole
      run, = column_run(plan, scan, index: index, before: (:scan if whole || @query_memory.nil?), input: input)
      return unless run
      reader = BatchRows.new(plan, index, touched_ordinals(plan, index), row_reference_columns(plan, index))
      slots, passed = [], 0
      outcome = run.call(output: slots) do |batch, _, _|
        found = reader.read(batch, slots) or return
        found.select! { |row| passes?(scan.rest, row) } unless scan.rest.empty?
        bytes = bytes_at(plan, index, batch, slots) if found.length == slots.length && (accounts_memory? || @spilling)
        if whole && !@spilling
          passed += bytes || found.sum { |row| query_memory_row_bytes(row, nil, kept.mask) }
          kept.rows.concat(found)
        else keep_batch(kept, found, bytes)
        end
        slots.clear
      end
      return if outcome != :done || cost_limited? && run.units + run.visited >= cost_headroom
      if whole && @spilling
        # The copy is held already.
        return unless query_memory_room?(input.scanned)
        query_memory_release(query_memory_owner.tap { |owner| query_memory_add(owner, input.scanned) })
      elsif whole then return unless input.hold(passed, kept.owner)
      end
      debit(run.units + run.visited)
      @paths&.filter(run.visited)
      trace_scan(plan, run.source, index)
      true
    end

    # What the rows of a run take up, or nil where a value has no typed form.
    def scanned_bytes(plan, index, batch, first, count)
      touched_ordinals(plan, index).sum(count * slots_bytes(plan, index)) { |ordinal| (batch.column(ordinal) or return).payload(first, count) }
    end

    # The same for the rows at `slots`, or nil where a value has no typed form.
    def bytes_at(plan, index, batch, slots)
      touched_ordinals(plan, index).sum(slots.length * slots_bytes(plan, index)) { |ordinal| (batch.column(ordinal) or return).payload_at(slots) }
    end

    def slots_bytes(plan, index) = MemorySchedule::ROW + plan.relations[index].stored[:columns].length * MemorySchedule::VALUE

    def passes?(steps, row)
      steps.all? do |step|
        next evaluate(step, row) == true unless step.is_a?(Integer)
        debit(step)
        true
      end
    end

    # Every row of a relation, paid for together.
    def whole_rows(plan, index, kept)
      stored = plan.relations[index].stored
      ranges = primary_ranges(stored, plan.physical.accesses[index] || PlanAccess::FULL)
      source = ColumnSource.open(stored, ranges) or return
      ordinals = touched_ordinals(plan, index)
      units = ranges.sum { |range| primary_range_units(stored, range, ordinals) }
      return if cost_limited? && units + stored[:rows].length >= cost_headroom
      reader = BatchRows.new(plan, index, ordinals, row_reference_columns(plan, index))
      accounted = accounts_memory? || @spilling
      source.each do |batch, first, last|
        slots = (first...last).to_a
        rows = batch.is_a?(LeafBatch) ? reader.read(batch, slots) : batch.slice(first, last)
        return unless rows
        keep_batch(kept, rows, (bytes_at(plan, index, batch, slots) if accounted))
      end
      debit(units + kept.length)
      trace_scan(plan, source, index)
      true
    end

    # The large values a join keeps as references (plan_relations.rb).
    def row_reference_columns(plan, index)
      return unless plan.relations.length > 1 && !@spilling
      (block_facts(plan).deferrable ||= deferrable_columns(plan))[index]
    end

    # Makes the rows of a batch.
    class BatchRows
      def initialize(plan, index, ordinals, deferrable)
        @ordinals, @deferrable = ordinals, deferrable
        @width = plan.relations[index].stored[:columns].length
        @stored = 0
      end

      # nil where the rows so far would hold too much of what is still in storage. The row lanes read it when it is needed.
      def read(batch, slots)
        return slots.map { |slot| batch.row(slot) } unless batch.is_a?(LeafBatch)
        return if (@stored += @ordinals.sum { |ordinal| batch.large_bytes(ordinal, slots) }) > PlanColumns::RUN_VALUES
        batch.rows(slots, @ordinals, @width) || slots.map { |slot| @deferrable ? batch.row(slot).selected(@ordinals, @deferrable) : batch.row(slot) }
      end
    end
  end
  Engine.include(ColumnScans)
end
