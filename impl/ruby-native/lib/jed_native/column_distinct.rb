# frozen_string_literal: true

module JedNative
  # SELECT DISTINCT over one base table: a grouped pass whose keys are the projections and which folds
  # nothing. A group's key is the row that leaves. It pays what emit_distinct pays for the same rows.
  module ColumnDistinct
    # What the pass compiles to.
    class DistinctPlan < PlanColumns::ColumnPlan
      # `positions` say which output column each key of the order is. When it sorts `first`, before the
      # rows are deduplicated, each row pays for its place in the sort.
      attr_reader :positions, :first

      def initialize(engine, plan, sorted_late)
        prepare(engine, plan.relations.first.stored[:columns], plan.residual_filter, existence: ColumnLookups.existence(plan))
        @openings, @folds, @keys = [], [], plan.projections
        return unless plan.sorted?
        @positions, @first = sorted_late, sorted_late.nil?
        return unless @first
        keys = engine.sort_key_expressions(plan)
        @positions = keys.map { |key| @keys.index { |projection| DistinctPlan.gives?(projection, key) } }
        @sort = ColumnProgram::Sort.new(keys: keys)
      end

      # Whether a projection has the value of a sort key. A key that is a column carries no collation.
      def self.gives?(projection, key)
        return projection.kind == :column && projection.value == key.value if key.kind == :column
        PlanColumns::ColumnPlan.same?(projection, key)
      end

      # Whether some sort key is not among the output columns.
      def unordered? = @positions&.include?(nil)
    end

    def distinct_scan?(plan)
      return false unless plan.distinct && !plan.distinct_on && plan.relations.length == 1 && plan.relations.first.base?
      return false if plan.aggregate || !plan.windows.empty? || plan.physical.top_k
      %i[full primary].include?((plan.physical.accesses.first || PlanAccess::FULL).kind)
    end

    # Runs the whole block. nil when the row operators have to, as in `column_sort`.
    def column_distinct(plan, output)
      columnar = distinct_plan(plan) or return
      attempt = meter_mark
      run, groups = column_run(plan, columnar, width: columnar.first ? OrderUnits::FULL_SORT * CostSchedule::ORDER_WORK : 0)
      return unless run
      outcome = run.call(output: groups, fits: group_allowance(columnar, groups)) {}
      if outcome == :ceiling
        debit(run.owed)
        guard
      end
      owed = run.owed + groups.length * CostSchedule::STATE_ENTRY
      return discard_column_run(attempt) if outcome != :done || cost_limited? && owed >= cost_headroom
      debit(owed)
      trace_column_distinct(plan, columnar, run)
      columns = group_key_columns(columnar, groups)
      rows = columns.transpose
      if columnar.first && !rows.empty? then rows = ordered_groups(plan, columnar, columns, rows)
      elsif columnar.positions && !columnar.first then rows = sort_projected(plan, rows, columnar.positions)
      end
      # Rows that could have moved to scratch are paid for as they would leave it.
      @spilling ? output.pass_all(row_window(plan, rows)) : output.identity(rows, plan.offset || 0, plan.limit)
      true
    end

    private

    def distinct_plan(plan)
      return if !typed_operators? || @plan_run.profile || @host_batch_source_charges || @query_memory || plan.order.any?(&:collation)
      columnar = plan.instance_variable_get(:@native_distinct_plan)
      return if columnar == false
      columnar ||= plan.instance_variable_set(:@native_distinct_plan, DistinctPlan.new(self, plan, projected_order(plan)))
      if columnar.unordered? || !bare_text?(plan.projections) then nil
      elsif columnar.ready?(@native_compilation_immediate)
        # Collated text takes its collation with it, which a typed column does not hold.
        return columnar unless (labeled_collations? || @native_text_compilation_disabled) && columnar.text?
        return
      elsif !columnar.unsupported? then return
      end
      plan.instance_variable_set(:@native_distinct_plan, false)
      nil
    end

    # Whether no projection says which collation its text has.
    def bare_text?(projections)
      projections.none? { |expression| expression.kind == :collate || expression.collation && !expression.collation.lone }
    end

    # The rows by the keys each has paid for already.
    def ordered_groups(plan, columnar, columns, rows)
      keys = plan.order.each_with_index.map do |slot, index|
        KeyOrder::Key.new(KeyOrder.codes(columns[columnar.positions[index]]), slot.descending, slot.nulls_first)
      end
      KeyOrder.gather(rows, KeyOrder.permutation(keys))
    end

    def trace_column_distinct(plan, columnar, run)
      return unless @paths
      trace_scan(plan, run.source)
      @paths.filter(run.visited) if plan.residual_filter
      @paths.sort(nil, run.folded) if columnar.first
      @paths.project(run.folded)
    end
  end
  Engine.include(ColumnDistinct)
end
