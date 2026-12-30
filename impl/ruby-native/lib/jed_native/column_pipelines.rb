# frozen_string_literal: true

module JedNative
  # A block over a derived table, a view or a CTE that is read once, fused with the blocks below it down
  # to their base table: one program filters and projects for every block and then folds, or hands over
  # the rows that the outermost block goes on with. It pays what the pipeline of plan_pipelines.rb and
  # what one block after another pay for the same rows.
  module ColumnPipelines
    # What the chain compiles to. `bodies` are the blocks below `plan`, from the base table outward.
    class FusedPlan < PlanColumns::ColumnPlan
      def initialize(engine, plan, bodies)
        prepare(engine, bodies.first.relations.first.stored[:columns], plan.residual_filter)
        @stages = bodies.map { |body| ColumnProgram::Stage.new(body.residual_filter, body.projections) }
        if plan.aggregate then describe_folds(engine, plan)
        else
          @openings, @folds = [], []
          @outputs = plan.relations.first.columns.each_with_index.map do |column, ordinal|
            Expression.new(kind: :column, type: column[:type], value: ordinal) if plan.touched.first[ordinal]
          end
        end
        texts = [*@keys, *@folds.map(&:argument).select { |argument| argument.kind == :column }].select { |expression| expression.type == 'text' }
        # Limits on groups go by the widest text of a stored column.
        @refused = texts.any? { |expression| stored_ordinal(expression.value).nil? }
      end

      # The evaluator reads the columns of the table, not those of a block between.
      def ready?(engine)
        @calls = false
        super
      end

      def layout(dense) = (super unless @refused)
      def bulk? = false
      def text_keys = @text_keys ||= @keys.select { |key| key.type == 'text' }.map { |key| slot_of(key) }

      def text_folds
        @text_folds ||= @folds.select { |fold| fold.form == :text }.map { |fold| slot_of(fold.argument) }
      end

      private

      def slot_of(expression) = layout(false).ordinals.index(stored_ordinal(expression.value))

      # The column of the table that column `ordinal` of the outermost block's input is, or nil.
      def stored_ordinal(ordinal)
        @stages.reverse_each do |stage|
          projection = stage.projections[ordinal]
          return unless projection.kind == :column
          ordinal = projection.value
        end
        ordinal
      end
    end

    # The finished groups of a block that folds the output of the blocks below it, or nil.
    def fused_groups(plan)
      with_fused_plan(plan) do |columnar, base|
        attempt = meter_mark
        # The row pipeline folds everything itself where the groups may not fit.
        fold_columns(plan, columnar, base) { discard_column_run(attempt) }
      end
    end

    # The rows of a block's derived input that pass its filter, or nil.
    def fused_rows(plan)
      return if @query_memory || @spilling || plan.aggregate
      with_fused_plan(plan) do |columnar, base|
        attempt = meter_mark
        run, = column_run(base, columnar)
        next unless run
        rows = []
        outcome = run.call(output: rows) {}
        next discard_column_run(attempt) if outcome != :done || cost_limited? && run.owed >= cost_headroom
        debit(run.owed)
        RowBuffer.adopt(self, rows, nil, mask: plan.touched.first)
      end
    end

    private

    # Yields the program of the chain below `plan` and the block that reads the base table. Whoever asks
    # for profiles or paths gets them from the blocks one by one.
    def with_fused_plan(plan)
      return if !typed_operators? || @plan_run.profile || @paths || @host_batch_source_charges || plan.contradiction?
      columnar = plan.instance_variable_get(:@native_fused_plan)
      return if columnar == false
      stages = pipeline_stages(plan, consumer: plan.aggregate)
      # What a CTE's reader may do depends on the statement around it, so nothing is kept for a chain that ends here.
      return unless stages && fusable?(plan, stages)
      stages.each { |stage| block_facts(stage.plan) }
      columnar ||= plan.instance_variable_set(:@native_fused_plan, FusedPlan.new(self, plan, stages.drop(1).reverse.map(&:plan)))
      if columnar.ready?(self)
        # Collated text takes its collation with it, which a typed column does not hold.
        return if (labeled_collations? || @native_text_compilation_disabled) && columnar.text?
        # The scan's bounds are those of its own block.
        return within(stages.last.outer) { yield(columnar, stages.last.plan) }
      end
      plan.instance_variable_set(:@native_fused_plan, false) if columnar.unsupported?
      nil
    end

    def fusable?(plan, stages)
      base = stages.last.plan
      stages.length > 1 && pipeline_base?(base) && !base.physical.reverse? && block_facts(plan).filters.first.nil? &&
        stages.drop(1).all? { |stage| stage.skip.zero? && stage.left.nil? }
    end
  end
  Engine.include(ColumnPipelines)
end
