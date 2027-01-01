# frozen_string_literal: true

module JedNative
  # Column programs (column_program.rb) over rows that are in memory: the final projections of a block that
  # sorted, joined, grouped or windowed its rows, and the keys and arguments of a grouping. The values of a
  # run of rows are taken as typed columns first. A run with a value that would raise a SQL error, or that a
  # ceiling would cut short, is left to the evaluator, which decides the error and what it accrued.
  module RowPrograms
    # How often the program of a plan is made again because its decimals have come with other scales.
    REMAKES = 3

    # The program of some expressions for decimal columns of certain scales. A column without a typed form,
    # or with decimals of several scales, is taken as the evaluator reads it.
    class RowPlan < PlanColumns::ColumnPlan
      attr_reader :definitions, :scales

      def initialize(engine, outputs, definitions, scales, priced:)
        prepare(engine, definitions, nil)
        @scales, @outputs, @openings, @priced = scales, outputs, [], priced
      end

      # Whether a program does more than call the evaluator for each expression.
      def worthwhile?
        expressions.any? do |expression|
          !%i[column literal param].include?(expression.kind) && !ColumnProgram.prepare(@definitions, types: @types, dense: false, outputs: [expression]).nil?
        end
      end
    end

    # The columns of rows, of these types by their place, as a program takes them.
    def self.definitions(types, scales)
      types.each_with_object([]) do |(ordinal, type), definitions|
        definitions[ordinal] = if type == 'decimal' && scales[ordinal] != :several then { type: type, type_mod: [Taken::DIGITS, scales[ordinal]] }
                               elsif type == 'decimal' || ColumnForms.of({ type: type }).nil? then { type: type, plain: true }
                               else { type: type }
                               end
      end
    end

    # What one place of a plan computes from its rows, and the program for it.
    class Taken
      # The digits a decimal of a typed column may have.
      DIGITS = 38
      LARGEST = 10**DIGITS

      # `outputs` are the values of each row, or a lone expression.
      def initialize(outputs, priced:)
        @outputs, @priced = outputs, priced
        columns = ColumnProgram.nodes(outputs).select { |node| node.kind == :column }
        @types = columns.to_h { |node| [node.value, node.type] }
        @decimals = @types.filter_map { |ordinal, type| ordinal if type == 'decimal' }
        @refused = @types.empty? || columns.any? { |node| node.type != @types[node.value] || !node.value.is_a?(Integer) } || unfit?
        @made = 0
      end

      def refused? = @refused

      # The program for rows like these, or nil. `count` is how many there are in all.
      def program(engine, rows, count)
        scales = @decimals.to_h { |ordinal| [ordinal, scale(rows, ordinal)] }
        unless @plan&.scales == scales
          return refuse if @made > REMAKES
          @made += 1
          @plan = plan(engine, scales)
          return refuse unless @plan.worthwhile?
        end
        return @plan if @plan.ready?(engine) { count >= PlanColumns::FIRST_RUN_ROWS }
        refuse if @plan.unsupported?
      end

      # Whether the decimals of `rows` are those the program was made for.
      def fits?(rows)
        @decimals.all? do |ordinal|
          expected = @plan.scales[ordinal]
          expected == :several || (found = scale(rows, ordinal)) == expected || found.nil?
        end
      end

      private

      def unfit? = ColumnProgram.uncalled?(@outputs)
      def plan(engine, scales) = RowPlan.new(engine, @outputs, RowPrograms.definitions(@types, scales), scales, priced: @priced)
      def refuse = (@refused = true) && nil

      # The one scale of a column's decimals, nil where all are NULL.
      def scale(rows, ordinal)
        scale = nil
        rows.each do |row|
          value = row[ordinal]
          next if value.nil?
          return :several unless value.instance_of?(Decimal) && value.scale == (scale ||= value.scale) && value.coefficient.abs < LARGEST
        end
        scale
      end
    end

    # What tests rows, as a scan of a table does.
    class FilterPlan < ColumnScans::ScanPlan
      attr_reader :definitions, :scales

      def initialize(engine, filter, definitions, scales)
        super(engine, definitions, filter)
        @scales = scales
      end

      def worthwhile? = !@refused
    end

    # The conditions of a filter, whose subqueries a program can look up.
    class TakenFilter < Taken
      private

      def unfit? = false
      def plan(engine, scales) = FilterPlan.new(engine, @outputs, RowPrograms.definitions(@types, scales), scales)
    end

    # Projects rows, pays for each as it leaves, and hands them on.
    def project_rows(plan, rows, output, pulled: false)
      # The part of a spool that OFFSET and LIMIT leave has no known length.
      taken = taken_from_rows(row_places(plan), :projection, plan.projections, rows, priced: true) if rows.respond_to?(:length)
      return host_batch_rows(rows, plan.projections, pulled: pulled).each { |row| output.project(row) } unless taken
      program = inputs = nil
      rows.each_slice(FoldOrder::CHECKPOINT_ROWS) do |slice|
        program ||= taken.program(self, slice, rows.length)
        inputs ||= program && column_inputs(program)
        next if inputs && taken.fits?(slice) && projected_run?(program, inputs, slice, output)
        slice.each { |row| output.project(row) }
      end
    end

    # The value of an expression for each row, paid for, or nil where the evaluator has to say. The values may
    # take up `space` bytes, if that is given.
    def computed_values(places, expression, rows, space = values_room(false))
      taken = taken_from_rows(places, expression, expression, rows, priced: false) or return
      program = taken.program(self, rows, rows.length) or return
      inputs = column_inputs(program) or return
      attempt = meter_mark
      values = []
      run = PlanColumns::ColumnRun.new(self, program, ColumnPipelines::BufferSource.new(rows, program.definitions), inputs, state: program.state, units: 0, read: 0)
      outcome = run.call(output: values) { break if space && run.state[ColumnProgram::HELD] > space }
      return values if outcome == :done
      discard_column_run(attempt)
    end

    # The values of each expression for all rows, paid for and reserved by `owner`, or nil where the evaluator
    # has to take them one by one: a limit or an error may come between two of them.
    def computed_columns(places, expressions, rows, owner)
      attempt = meter_mark
      space = values_room(false)
      columns = expressions.map do |expression|
        values = computed_values(places, expression, rows, space) or return discard_column_run(attempt)
        space -= LogicalMemory.payloads(values, expression.type) if space
        values
      end
      return columns unless owner
      bytes = columns.each_with_index.sum { |values, index| values.length * MemorySchedule::VALUE + LogicalMemory.payloads(values, expressions[index].type) }
      return discard_column_run(attempt) unless query_memory_room?(bytes)
      query_memory_add(owner, bytes)
      columns
    end

    # The places of the rows that pass a filter, paid for, or nil where the evaluator has to test them. The rows are
    # the whole input of the filter, held by the block.
    def passing_rows(places, filter, rows, held: nil)
      return unless taken_from_rows(places, filter, filter, rows, priced: false, kind: TakenFilter)
      program = places[filter].program(self, rows, rows.length) or return
      return if (cost_limited? || @query_memory) && program.rest.any? { |step| step.is_a?(Expression) && ColumnProgram.uncalled?(step) }
      return unless first_subqueries_ran?(filter, program, rows, held: held)
      rows = held.rows if held
      attempt = meter_mark
      inputs = column_inputs(program) or return discard_column_run(attempt)
      passed, slots = [], []
      run = PlanColumns::ColumnRun.new(self, program, ColumnPipelines::BufferSource.new(rows, program.definitions), inputs, state: program.state, units: 0, read: 0)
      outcome = run.call(output: slots) do |_, first, count|
        base = run.visited - count - first
        slots.each { |slot| passed << base + slot }
        slots.clear
      end
      return discard_column_run(attempt) unless outcome == :done
      passed.select! { |slot| passes?(program.rest, rows[slot]) } unless program.rest.empty?
      passed
    rescue Error => error
      raise if FoldLane::ENDING_STATES.include?(error.sqlstate) || attempt.nil?
      discard_column_run(attempt)
    end

    # Under a limit, whether the subqueries of a program have run, if need be for the first of these rows as in
    # the row lanes.
    def first_subqueries_ran?(filter, program, rows, held: nil)
      return true unless cost_limited? || @query_memory
      waiting = subqueries_to_run(program)
      return first_rows_settled?(filter, waiting, held) if held && @query_memory && !waiting.empty?
      waiting.empty? || !filter.nil? && run_first_subqueries(filter, waiting, rows, 0, 0)
    end

    # Where a plan keeps what its parts compute from rows.
    def row_places(plan) = block_facts(plan).programs ||= {}.compare_by_identity

    private

    # What a place of the plan computes, or nil where no program may run.
    def taken_from_rows(places, place, outputs, rows, priced:, kind: Taken)
      return if !typed_operators? || rows.length < ColumnScans::MIN_ROWS || @plan_run.profile || @host_batch_source_charges || labeled_collations? || @native_text_compilation_disabled
      taken = places[place] ||= kind.new(outputs, priced: priced)
      taken unless taken.refused?
    end

    def projected_run?(program, inputs, rows, output)
      batch = RowBatch.new(program.definitions, rows)
      columns = program.layout(false).ordinals.map { |ordinal| batch.column(ordinal) }
      return false if columns.include?(nil)
      dense = !inputs.include?(nil) && columns.all?(&:dense)
      values = program.layout(dense).ordinals.map { |ordinal| batch.column(ordinal).values }
      state, prices, projected, mark = [0, 0, 0, 0], [], [], values_mark
      begin
        done = program.kernel(dense).call(values, 0, rows.length, inputs, state, prices, projected)
      rescue Error
        done = false
      end
      unless done && !(cost_limited? && state[ColumnProgram::FILTERING] + rows.length >= cost_headroom)
        rewind_values(mark)
        return false
      end
      paid = 0
      owed = Array.new(rows.length) do |index|
        # A row owes one unit beside its expressions.
        spent = prices[2 * index] + index + 1
        price = spent - paid
        paid = spent
        price
      end
      output.stream(projected, owed)
      true
    end
  end
  Engine.include(RowPrograms)
end
