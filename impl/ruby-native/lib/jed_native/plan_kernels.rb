# frozen_string_literal: true

module JedNative
  # What a block computes per row: the methods compiled for a plan that runs
  # again (compiled_plans.rb), or its expressions.
  module PlanKernels
    # Each answers the value, or values, of a row; `pipeline` runs a whole scan
    # and `ordering` compares two entries of a sort.
    BlockCode = Struct.new(:filter, :projection, :keys, :pipeline, :ordering)

    RowValue = Struct.new(:expression) do
      def call(engine, row, _params) = engine.evaluate(expression, row)
    end

    RowValues = Struct.new(:expressions) do
      def call(engine, row, _params) = expressions.map { |expression| engine.evaluate(expression, row) }
    end

    # The bound parameters compiled methods read.
    def params = @params

    def block_code(plan)
      filter, projections, keys = plan.residual_filter, plan.projections, plan.order_expressions
      slots = plan.order.map { |slot| slot_expression(plan, slot) } if streaming_sort?(plan)
      mode = pipeline_mode(plan)
      kernels = native_compiled_kernels(plan, filter, projections, keys.empty? ? nil : keys, pipeline: mode,
                                        offset: !plan.offset.nil?, limit: !plan.limit.nil?, slots: slots, orders: slots && block_facts(plan).orders)
      BlockCode.new(kernels&.predicate || filter && RowValue.new(filter), kernels&.projection || RowValues.new(projections),
                    kernels&.keys || RowValues.new(keys), (kernels&.pipeline if mode && !@native_pipeline_disabled),
                    (kernels&.ordering unless @native_ordering_disabled))
    end

    # Which loop could run the whole block, or nil. A row that is measured,
    # attributed or deduplicated passes through the lanes' own loops, also when an
    # earlier run compiled one.
    def pipeline_mode(plan)
      return if @query_memory || @plan_run.profile || plan.distinct || plan.distinct_on || plan.contradiction?
      return if plan.relations.length != 1 || !plan.relations.first.base? || !%i[full primary].include?((plan.physical.accesses.first || PlanAccess::FULL).kind)
      return if plan.physical.nearest || plan.physical.index_order
      return :stream if streaming_block?(plan)
      :array if projects_columns?(plan)
    end

    def slot_expression(plan, slot)
      expression = Expression.new(kind: :column, type: input_slot_type(plan, slot.slot), value: slot.slot)
      expression.collation = slot_label(slot)
      expression
    end

    # The test of a join or of one relation's rows, whose number compiling it
    # must pay for.
    def row_test(expression, rows: nil)
      native_compiled_join_predicate(expression, input_size: rows) || RowValue.new(expression)
    end

    # The same for a predicate of a plan, which keeps it once it is compiled: writing the source again at
    # each execution costs more than testing a few rows.
    def plan_test(plan, expression, rows: nil)
      return row_test(expression, rows: rows) if @native_compilation_disabled || @native_join_compilation_disabled || @native_text_compilation_disabled
      tests = block_facts(plan).tests
      tests[expression] || row_test(expression, rows: rows).tap { |test| tests[expression] = test unless test.is_a?(RowValue) }
    end

    # The rows of a scan in the plan's direction, each still to be paid for.
    # `read` counts them when the paths of the run are observed.
    class UnpaidRows
      attr_reader :read

      def initialize(engine, plan, path: 'scan/stream')
        @engine, @plan, @path = engine, plan, path
        @read = 0
      end

      def each(&block)
        return walk(&block) unless @engine.paths
        walk { |row| @read += 1; block.call(row) }
      end

      private

      def walk(&)
        stored = @plan.relations.first.stored
        reverse = @plan.physical.reverse?
        ranges = @engine.primary_ranges(stored, @plan.physical.accesses.first || PlanAccess::FULL)
        ranges = ranges.reverse if reverse
        ranges.each do |range|
          @engine.charge_primary_range(stored, range, @engine.touched_ordinals(@plan, 0))
          @engine.each_primary_row(stored, range, reverse, path: @path, &)
        end
      end
    end
  end
  Engine.include(PlanKernels)
end
