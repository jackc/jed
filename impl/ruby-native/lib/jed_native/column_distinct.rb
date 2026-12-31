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

    # What the scan of a block with one DISTINCT aggregate compiles to: a grouped pass with that
    # aggregate's argument as one more key, which folds the aggregates beside it.
    class ValueSetPlan < PlanColumns::ColumnPlan
      def initialize(engine, plan, call)
        prepare(engine, plan.relations.first.stored[:columns], plan.residual_filter, existence: ColumnLookups.existence(plan))
        inner = plan.dup
        inner.aggregates = plan.aggregates.reject { |aggregate| aggregate.equal?(call) }
        inner.group_expressions = [*plan.group_expressions, call.args.first]
        inner.group_keys = [*plan.group_keys, plan.input_width + plan.group_expressions.length]
        describe_folds(engine, inner)
      end

      def bulk? = false
    end

    # The aggregates beside a DISTINCT one whose results for parts of a group make up that of the whole,
    # at the price of the whole.
    def composable?(call)
      return true if call.value == 'count'
      return false unless Types::INTEGER_BITS.key?(call.args.first.type)
      %w[min max].include?(call.value) || call.value == 'sum' && call.type == 'i64'
    end

    # The groups of a block over one table with one DISTINCT aggregate, or nil. A pass groups by the value too, and its groups are then the values each group has seen.
    def value_set_groups(plan)
      return if @query_memory || plan.contradiction? || !typed_operators? || @plan_run.profile || @paths || @host_batch_source_charges
      columnar = plan.instance_variable_get(:@native_value_set_plan)
      return if columnar == false
      call, *others = plan.aggregates.select { |aggregate| aggregate.extra[:distinct] }
      return unless call && others.empty?
      columnar ||= plan.instance_variable_set(:@native_value_set_plan, value_set_plan(plan, call))
      return unless columnar
      if !columnar.ready?(self) { long_scan?(plan) }
        plan.instance_variable_set(:@native_value_set_plan, false) if columnar.unsupported?
        return
      end
      return if (labeled_collations? || @native_text_compilation_disabled) && columnar.text?
      return if fold_attempt?(plan) && !discardable_fold?(plan)
      attempt = meter_mark
      run, sets = column_run(plan, columnar, width: plan.aggregates.length, before: :scan)
      return unless run
      outcome = run.call(fits: group_allowance(columnar, sets))
      return discard_column_run(attempt) if outcome != :done || cost_limited? && run.owed >= cost_headroom
      debit(run.owed)
      *keys, values = group_key_columns(columnar, sets)
      parts = columnar.folds.map { |fold| fold_results(fold, run.state) }
      rows = combined_value_sets(plan, call, keys, values, parts)
      charge_state_entry(values.length - values.count(nil) + (keys.empty? ? 0 : rows.length))
      return discard_column_run(attempt) if cost_limited? && cost_headroom <= 0
      output = stage_rows
      rows.each { |row| output << row }
      output
    end

    def value_set_plan(plan, call)
      return false unless folds_one_scan?(plan, plan.aggregates - [call]) && plan.aggregates.all? { |aggregate| composable?(aggregate) }
      extra = call.extra
      return false if extra[:host_aggregate] || extra[:filter_expr] || extra[:within_group] || !(extra[:aggregate_order] || []).empty?
      return false unless call.args.length == 1 && (call.args.first.kind == :column || discard_safe?(call.args.first)) && %w[i16 i32 i64 f64 boolean text].include?(call.args.first.type)
      ValueSetPlan.new(self, plan, call)
    end

    # Puts the parts of each group together, in the order the groups were opened.
    def combined_value_sets(plan, call, keys, values, parts)
      if keys.empty? then numbers, opened = Array.new(values.length, 0), [[]]
      else
        found = {}
        tuples = keys.length == 1 ? keys.first : keys.transpose
        numbers = tuples.map { |tuple| found[tuple] ||= found.length }
        opened = keys.length == 1 ? found.keys.map { |key| [key] } : found.keys
      end
      parts = parts.each
      results = plan.aggregates.map do |aggregate|
        distinct = aggregate.equal?(call)
        combine_parts(aggregate.value, numbers, distinct ? values : parts.next, opened.length, distinct)
      end
      opened.each_with_index.map { |key, number| [*key, *results.map { |result| result[number] }] }
    end

    def combine_parts(name, numbers, parts, count, distinct)
      results = Array.new(count, name == 'count' ? 0 : nil)
      numbers.each_with_index do |number, index|
        part = parts[index]
        next if part.nil?
        held = results[number]
        results[number] =
          if name == 'count' then held + (distinct ? 1 : part)
          elsif held.nil? then part
          elsif name == 'sum' then held + part
          elsif name == 'min' then part < held ? part : held
          else part > held ? part : held
          end
      end
      results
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
      run, groups = column_run(plan, columnar, width: columnar.first ? OrderUnits::FULL_SORT * CostSchedule::ORDER_WORK : 0, before: :scan)
      return unless run
      outcome = run.call(output: groups, fits: group_allowance(columnar, groups)) {}
      if outcome == :ceiling && !columnar.first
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
      @spilling ? output.pass_distinct(row_window(plan, rows)) : output.identity(rows, plan.offset || 0, plan.limit)
      true
    end

    private

    def distinct_plan(plan)
      return if !typed_operators? || @plan_run.profile || @host_batch_source_charges || @query_memory || plan.order.any?(&:collation)
      columnar = plan.instance_variable_get(:@native_distinct_plan)
      return if columnar == false
      columnar ||= plan.instance_variable_set(:@native_distinct_plan, DistinctPlan.new(self, plan, projected_order(plan)))
      if columnar.unordered? || !bare_text?(plan.projections) then nil
      elsif columnar.ready?(self) { long_scan?(plan) }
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
