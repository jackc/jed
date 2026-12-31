# frozen_string_literal: true

module JedNative
  # A subquery remains symbolic during EXPLAIN. Its hidden plan supplies types
  # and scheduled work; only the ordinary executor may obtain its row values.
  module ExplainSubqueries
    private

    def plan_compile(node, columns)
      previous = @underway.planning_expression
      @underway.planning_expression = true
      compile(node, columns)
    ensure
      @underway.planning_expression = previous
    end

    def compile_query_expression(node, columns, row_fields: nil)
      return super unless @underway.subquery_plan_frame
      query = node[:query]
      metadata = query_metadata(query, @outer.flat_map(&:first) + columns)
      kind = node[:kind]
      expected = row_fields ? row_fields.length : 1
      raise Error.new('42601', 'subquery column count does not match its operand') if kind != :exists && metadata[:columns].length != expected
      row_fields&.zip(metadata[:columns])&.each do |left, right|
        validate_row_field(left, compared_element(:source, right[:type], right[:record_fields]))
      end
      type = row_fields ? 'record' : kind == :exists ? 'boolean' : metadata[:columns].first[:type]
      type = 'text' if type == 'unknown' && kind == :array_query
      type += '[]' if kind == :array_query && !type.end_with?('[]')
      body = plan_subquery_body(node, query, columns, metadata[:correlated])
      correlated = reads_enclosing_row?(body, metadata)
      # An uncorrelated one is an initplan, marked but never run by EXPLAIN.
      initplan = !correlated && !nested_with_subquery?(query)
      Expression.new(kind: initplan ? :initplan : :query_value, type: type, value: query,
                     extra: { scope: columns, query_kind: kind, row_value: !!row_fields, field_types: metadata[:columns].map { |col| col[:type] },
                              negated: node[:negated], correlated: correlated,
                              native_subplan: body, subquery_origin: true })
    end

    def compile_query_membership(node, columns, quantified)
      return super unless @underway.subquery_plan_frame
      left_node = quantified ? node[:left] : node[:expr] || node[:left]
      left = compile(left_node, columns)
      query = quantified ? node[:right][:query] : node[:query]
      metadata = query_metadata(query, @outer.flat_map(&:first) + columns)
      row_value = left_node[:kind] == :row
      fields = row_value ? left.args : [left]
      raise Error.new('42601', 'subquery column count does not match its operand') unless fields.length == metadata[:columns].length
      begin
        fields.zip(metadata[:columns]).each { |field, column| send(row_value ? :validate_row_field : :validate_comparison, field, compared_element(:source, column[:type], column[:record_fields])) }
      rescue Error => error
        raise Error.new('42883', 'quantified comparison has incompatible operands') if quantified && error.sqlstate == '42804'
        raise
      end
      body = plan_subquery_body(node, query, columns, metadata[:correlated])
      member_cast = membership_cast(fields, metadata[:columns], row_value)
      left = membership_operand(left, metadata[:columns].first[:type]) unless row_value
      Expression.new(kind: :query_membership, type: 'boolean', value: query, args: [left],
                     extra: { scope: columns, correlated: reads_enclosing_row?(body, metadata), rows: nil, row_value: row_value, field_types: metadata[:columns].map { |col| col[:type] },
                              quantified: quantified, quantifier: quantified ? node[:quantifier] : 'any',
                              op: quantified ? node[:op] : '=', negated: node[:negated], member_cast: member_cast, element_type: metadata[:columns].first[:type],
                              native_subplan: body, subquery_origin: true })
    end

    def expression_work(expression)
      result = super
      if expression.is_a?(Expression) && expression.extra.is_a?(Hash) && expression.extra[:native_subplan] && expression.extra[:correlated]
        result += expression.extra[:native_subplan].cost
      end
      result
    end

    def plan_expression(expression)
      case expression.kind
      when :numeric_context then plan_expression(expression.args.first)
      when :query_value, :initplan
        case expression.extra[:query_kind]
        when :exists then "#{expression.extra[:negated] ? 'not ' : ''}exists(<subquery>)"
        when :array_query then 'array(<subquery>)'
        else 'scalar(<subquery>)'
        end
      when :query_membership
        left = plan_expression(expression.args.first)
        data = expression.extra
        data[:quantified] ? "#{left} #{data[:op]} #{data[:quantifier]}(<subquery>)" : "#{left} #{data[:negated] ? 'not ' : ''}in (<subquery>)"
      when :row_query_compare then "(#{plan_expression(expression.args[0])} #{expression.value} #{plan_expression(expression.args[1])})"
      else super
      end
    end

  end
  Engine.prepend(ExplainSubqueries)
end
