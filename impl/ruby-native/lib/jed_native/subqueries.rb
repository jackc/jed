# frozen_string_literal: true

module JedNative
  # Subquery bodies contribute their own cost. An independent body is folded once
  # per statement; a correlated body runs at the expression site for each row.
  module Subqueries
    ORDERINGS = %w[< <= > >=].freeze

    ROW_QUERY_OPERATORS = %w[= <> != < <= > >=].freeze

    def run(statement, params = [])
      @subquery_hoists = {}.compare_by_identity
      @initplan_values = {}.compare_by_identity
      super
    ensure
      @subquery_hoists = @initplan_values = @underway.converted_members = @underway.member_positions = @underway.listed_members = nil
    end

    def compile(node, columns)
      if node[:kind] == :binary && ROW_QUERY_OPERATORS.include?(node[:op]) && node.dig(:left, :kind) == :row && node.dig(:right, :kind) == :subquery
        left = compile(node[:left], columns)
        right = compile_query_expression(node[:right], columns, row_fields: left.args)
        return Expression.new(kind: :row_query_compare, type: 'boolean', value: node[:op], args: [left, right])
      end
      if node[:kind] == :in && node[:query]
        return compile_query_membership(node, columns, false)
      end
      if node[:kind] == :quantified && node.dig(:right, :kind) == :subquery
        return compile_query_membership(node, columns, true)
      end
      return compile_query_expression(node, columns) if %i[subquery exists array_query].include?(node[:kind])
      super
    end

    def evaluate_initplan(expression, row, group = nil)
      guard
      value = initplan_value(expression)
      # A folded composite is a ROW of its fields' constants, nested ones too.
      charge_checked(composite_nodes(value)) if value.is_a?(CompositeValue) || expression.extra[:row_value] && value
      nested_checkpoint(expression, value)
      value
    end

    def evaluate_query_value(expression, row, group = nil)
      charge
      probe = @plan_run&.existence&.[](expression)
      if probe
        found = probe.found?(row)
        return expression.extra[:negated] ? !found : found
      end
      relation = correlated_relation(expression, row)
      begin
        value = query_expression_value(expression.extra[:query_kind], relation, expression.type, expression.extra[:row_value], expression.extra[:negated])
        nested_checkpoint(expression, value)
        value
      ensure
        query_memory_release(relation) if @query_memory
      end
    end

    def evaluate_row_query_compare(expression, row, group = nil)
      charge_checked
      a, b = expression.args
      types = [a.args.map(&:type), b.extra[:field_types]]
      left = float_fields(evaluate(a, row, group), *types)
      right = float_fields(evaluate(b, row, group), *types.reverse)
      compare_sql_rows(expression.value, left, right)
    end

    def evaluate_quantified(expression, row, group = nil)
      charge_checked
      left, values = expression.args.map { |argument| evaluate(argument, row, group) }
      return nil if values.nil?
      all = expression.extra[:quantifier] == 'all'
      unknown = false
      values.each do |right|
        charge_checked
        decimal_work(expression.extra[:op], left, right)
        charge_collated_ordering(left, right) if ORDERINGS.include?(expression.extra[:op])
        value = Types.element_compare(expression.extra[:op], left, right)
        return !all if value == !all
        unknown ||= value.nil?
      end
      unknown ? nil : all
    end

    def evaluate_query_membership(expression, row, group = nil)
      data = expression.extra
      operand = expression.args.first
      types = data[:row_value] ? operand.args.map(&:type) : [operand.type]
      if data[:correlated]
        charge
        query_relation = correlated_relation(expression, row)
        guard
        left = evaluate(operand, row, group)
        choices = float_members(query_relation.rows, data[:field_types], types)
        choices = cast_members(choices, data[:member_cast]) if data[:member_cast]
      else
        # An uncorrelated source runs on first use, before the node is paid for.
        guard
        choices = data[:rows] || hoisted_query(expression.value, data[:native_subplan]).rows
        choices = hoisted_members(choices, data[:field_types], types)
        choices = ((@underway.cast_members ||= {}.compare_by_identity)[choices] ||= {})[data[:member_cast]] ||= cast_members(choices, data[:member_cast]) if data[:member_cast]
        charge_checked
        left = evaluate(operand, row, group)
      end
      if !data[:correlated] && (members = member_positions(expression, choices))
        position = members.positions[left] unless left.nil?
        charge_checked(position || members.length)
        result = position ? true : members.absent? || left.nil? && !members.length.zero? ? nil : false
        return data[:negated] && !result.nil? ? !result : result
      end
      left = float_fields(left, types, data[:field_types]) if data[:row_value]
      all = data[:quantifier] == 'all'
      result = all
      unknown = false
      choices.each do |values|
        charge_checked
        right = data[:row_value] ? values : values.first
        value = if data[:row_value]
          compare_sql_rows(data[:op], left, right)
        else
          decimal_work(data[:op], left, right)
          charge_collated_ordering(left, right) if ORDERINGS.include?(data[:op])
          data[:quantified] ? Types.element_compare(data[:op], left, right) : Types.binary(data[:op], left, right, type: 'boolean')
        end
        unknown ||= value.nil?
        if all
          return false if value == false
        elsif value == true
          result = true
          break
        end
      end
      result = nil if !result && unknown || all && unknown
      data[:negated] && !result.nil? ? !result : result
    ensure
      query_memory_release(query_relation) if @query_memory && query_relation
    end

    private

    # Every member converts before one is compared (float.md §6), so an earlier match does not hide a
    # value outside the float's range.
    def float_members(rows, types, others)
      return rows unless types.zip(others).any? { |type, other| float_crossing?(type, other) }
      rows.map { |row| float_fields(row, types, others) }
    end

    def hoisted_members(rows, types, others)
      return rows unless types.zip(others).any? { |type, other| float_crossing?(type, other) }
      key = [types, others]
      members = ((@underway.converted_members ||= {}.compare_by_identity)[rows] ||= {})
      members[key] ||= float_members(rows, types, others)
    end

    # The values of a one-column source as its operand compares with them.
    def operand_members(expression, rows)
      hoisted_members(rows, expression.extra[:field_types], [expression.args.first.type])
    end

    # The implicit cast the subquery's values take to meet the operand, nil
    # when they need none (host-types.md §5.2).
    def membership_cast(_fields, _columns, _row_value) = nil

    def composite_nodes(value) = 1 + value.sum { |field| field.is_a?(CompositeValue) ? composite_nodes(field) : 0 }

    # The output columns of a subquery, which the block holds against what reads them. What is wrong
    # within the subquery comes before that.
    def fitted_subquery(query, columns)
      outer = outer_columns(columns)
      metadata = query_metadata(query, outer)
      yield metadata[:columns]
      metadata
    rescue Error => error
      raise part_error(query, outer) || error
    end

    # The output of a subquery that is a value, a row or an array, and its type.
    def subquery_output(node, columns, row_fields)
      kind = node[:kind]
      metadata = fitted_subquery(node[:query], columns) do |output|
        if kind != :exists && output.length != (row_fields ? row_fields.length : 1)
          raise Error.new('42601', 'subquery column count does not match its operand')
        end
        row_fields&.zip(output)&.each { |left, right| validate_row_field(left, compared_element(:source, right[:type], right[:record_fields])) }
      end
      type = row_fields ? 'record' : kind == :exists ? 'boolean' : metadata[:columns].first[:type]
      type = 'text' if type == 'unknown' && kind == :array_query
      type += '[]' if kind == :array_query && !type.end_with?('[]')
      [metadata, type]
    end

    # The output of a subquery whose rows are compared with the fields of an operand.
    def compared_subquery(query, columns, fields, row_value, quantified)
      fitted_subquery(query, columns) do |output|
        raise Error.new('42601', 'subquery column count does not match its operand') unless fields.length == output.length

        fields.zip(output).each { |field, column| send(row_value ? :validate_row_field : :validate_comparison, field, compared_element(:source, column[:type], column[:record_fields])) }
      rescue Error => error
        raise Error.new('42883', 'quantified comparison has incompatible operands') if quantified && error.sqlstate == '42804'
        raise
      end
    end

    def compile_query_expression(node, columns, row_fields: nil)
      query, kind = node[:query], node[:kind]
      metadata, type = subquery_output(node, columns, row_fields)
      if metadata[:correlated] || nested_with_subquery?(query)
        Expression.new(kind: :query_value, type: type, value: query,
                       extra: { scope: columns, query_kind: kind, row_value: !!row_fields, field_types: metadata[:columns].map { |col| col[:type] }, negated: node[:negated] })
      else
        # An initplan: run at most once per statement, on first use.
        Expression.new(kind: :initplan, type: type, value: query,
                       extra: { query_kind: kind, row_value: !!row_fields, field_types: metadata[:columns].map { |col| col[:type] }, negated: node[:negated] })
      end
    end

    # A local WITH binding can change on each invocation. Independent
    # subqueries still use the statement cache, including shadowing WITHs.
    def nested_with_subquery?(query)
      @underway.nested_with&.any? { |name| cte_reference_count(query, name).positive? }
    end

    def initplan_value(expression)
      query = expression.value
      scope = subquery_cte_scope(query)
      known = @initplan_values&.[](query)
      return known[scope] if known&.key?(scope)
      data = expression.extra
      relation = hoisted_query(query, data[:native_subplan])
      value = query_expression_value(data[:query_kind], relation, expression.type, data[:row_value], data[:negated])
      # As in `hoisted`, this may be another table than the one read above.
      (@initplan_values[query] ||= {})[scope] = value if @initplan_values
      guard
      value
    end

    # A WHERE / ON's key-bound sources run when its block is set up (cost.md
    # "Subqueries — Key-bound sources"): an uncorrelated, non-negated
    # `col IN (SELECT …)` / `col = ANY (SELECT …)` over a bare column whose
    # values are point-capable, reached from the root through AND / OR alone.
    # Walks that spine with an explicit stack: a long IN list's OR chain must
    # not recurse per element (resource limits, planner.md §3.6).
    def run_key_bound_sources(root)
      pending = [root]
      until pending.empty?
        expression = pending.pop
        if expression.kind == :binary && (expression.value == 'and' || expression.value == 'or')
          pending.concat(expression.args.reverse)
        elsif expression.kind == :query_membership && expression.extra[:rows].nil? && key_bound_source?(expression)
          rows = operand_members(expression, hoisted_query(expression.value, expression.extra[:native_subplan]).rows)
          # A plan outlives the run whose rows these are.
          expression.extra = expression.extra.merge(rows: rows, native_unfolded: false) unless expression.extra[:native_subplan]
        end
      end
    end

    def key_bound_source?(expression)
      data = expression.extra
      !data[:correlated] && !data[:negated] && !data[:row_value] && data[:op] == '=' && data[:quantifier] != 'all' &&
        PlanShape.of(expression.args.first).kind == :column && interval_set_source?(expression)
    end

    def query_expression_value(kind, relation, type, row_value, negated)
      case kind
      when :exists then negated ? relation.rows.empty? : !relation.rows.empty?
      when :array_query
        values = relation.rows.map(&:first)
        if relation.columns.first[:type].end_with?('[]')
          raise Error.new('22004', 'cannot accumulate null arrays') if values.any?(&:nil?)
          raise Error.new('2202E', 'cannot accumulate empty arrays') if values.any?(&:empty?)
        end
        ArrayValue.new(values, element_type: type[0...-2])
      else
        raise Error.new('21000', 'scalar subquery returned multiple rows') if relation.rows.length > 1
        row_value ? relation.rows.first : relation.rows.first&.first
      end
    end

    def compile_query_membership(node, columns, quantified)
      left_node = quantified ? node[:left] : node[:expr] || node[:left]
      left = compile(left_node, columns)
      query = quantified ? node[:right][:query] : node[:query]
      row_value = left_node[:kind] == :row
      fields = row_value ? left.args : [left]
      metadata = compared_subquery(query, columns, fields, row_value, quantified)
      # Uncorrelated sources run on first use unless key-bound (run_key_bound_sources).
      deferred = !metadata[:correlated]
      rows = nil
      member_cast = membership_cast(fields, metadata[:columns], row_value)
      left = membership_operand(left, metadata[:columns].first[:type]) unless row_value
      Expression.new(kind: :query_membership, type: 'boolean', value: query, args: [left],
                     extra: { scope: columns, correlated: metadata[:correlated], rows: rows, row_value: row_value, field_types: metadata[:columns].map { |col| col[:type] },
                              native_unfolded: deferred, element_type: metadata[:columns].first[:type],
                              quantified: quantified, quantifier: quantified ? node[:quantifier] : 'any',
                              op: quantified ? node[:op] : '=', negated: node[:negated], member_cast: member_cast })
    end

    # An integer or decimal compared with float rows is cast once, before them.
    def membership_operand(operand, type)
      %w[f32 f64].include?(operand.type) || !float_crossing?(operand.type, type) ? operand : widen_float(operand)
    end

    # What a subquery answers for the row around it.
    def correlated_relation(expression, row)
      correlated(expression.extra[:scope], row) do
        body = expression.extra[:native_subplan]
        body && correlated_result(body) || nested_execution { correlated_query(expression) }
      end
    end

    def correlated_query(expression) = select(expression.value)

    def hoisted_query(query, _body = nil)
      return nested_execution { select(query) } unless @subquery_hoists
      hoisted(query, subquery_cte_scope(query)) { nested_execution { select(query) } }
    end

    # The result kept for a subquery, or the block's. An attempt that is discarded within the block puts
    # another table of results in the place of this one (fold_order.rb), so it is looked up again after.
    def hoisted(query, scope)
      known = @subquery_hoists[query]&.[](scope)
      return known if known
      before, spent = @cost, @underway.hoisted_spent || 0
      result = retain_for_statement(yield)
      # With what the subqueries inside it spent.
      @underway.hoisted_spent = spent + (@cost - before)
      (@subquery_hoists[query] ||= {})[scope] = result
    end

    # The visible CTE bindings a subquery reads: its value changes only with them.
    def subquery_cte_scope(query)
      return EMPTY_SCOPE if @ctes.empty?
      @ctes.filter_map { |name, relation| [name, relation.object_id] if cte_reference_count(query, name).positive? }
    end
    EMPTY_SCOPE = [].freeze
  end
  Engine.prepend(Subqueries)
end
