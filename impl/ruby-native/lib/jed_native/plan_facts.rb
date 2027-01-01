# frozen_string_literal: true

module JedNative
  # Plan-time reading of resolved expressions: shapes, constants, and the
  # comparisons between them. Nothing here evaluates SQL.
  module PlanFacts
    LEAF_KINDS = %i[const null column param outer sibling clock].freeze
    INTEGER_TYPES = Types::INTEGER_BITS.keys.freeze
    FLOAT_TYPES = %w[f32 f64].freeze

    # Two bounds, one of them a parameter, and whether no value satisfies both.
    BoundPair = Struct.new(:bounds, :apart)

    def shape(expression)
      @shapes[expression] ||= PlanShape.of(expression)
    end

    def literal(type, value) = Expression.new(kind: :literal, type: type, value: value)

    # The constant an operand is known to hold while planning: a literal, or a
    # bound parameter as the literal it would be. nil when it is not known.
    def constant(expression)
      return nil unless expression

      # COLLATE labels the constant under it.
      expression = expression.args[0] while expression.kind == :collate
      case shape(expression).kind
      when :const, :null then expression
      when :param
        index = expression.value
        return nil unless @params && index < @params.length

        @values_read[index] = @params[index]
        @bound_literals[expression] ||= literal(expression.type, @params[index])
      end
    end

    def null_constant?(expression)
      if expression && shape(expression).kind == :param
        index = shape(expression).value
        return false unless @params && index < @params.length

        return @nulls_read[index] = @params[index].nil?
      end
      known = constant(expression)
      !known.nil? && known.value.nil?
    end

    def literal_operand?(expression) = %i[const null param].include?(shape(expression).kind)

    def integer_type?(type) = INTEGER_TYPES.include?(type)

    def integer_in_range?(type, value) = value.bit_length < Types::INTEGER_BITS[type]

    # Fixed for one execution of the relation: no column, no volatile call.
    # `outer` also admits an enclosing query's row.
    def constant_expression?(expression, outer: false)
      pending = [expression]
      until pending.empty?
        node = pending.pop
        if node.is_a?(Array)
          pending.concat(node)
          next
        end
        next unless node.is_a?(Expression)

        case shape(node).kind
        when :const, :null, :param then next
        when :column, :sibling, :clock, :subquery then return false
        when :outer then return false unless outer
        # Its value is not known yet, only that it is the same for every row, which the scan of a write's target asks for.
        when :initplan
          return false unless @subqueries_fixed
          pending.concat(node.args || [])
        else
          return false if volatile_node?(node) || %i[domain_cast assignment_cast].include?(node.kind)

          pending.concat(node.args || [])
        end
      end
      true
    end

    def volatile_node?(node)
      return node.value.volatility == :volatile if %i[host_call host_cast].include?(node.kind)
      return false unless node.kind == :call

      entries = FunctionCatalog::VOLATILITY[node.value]
      !entries.nil? && entries.any? { |_, volatility| volatility == 'volatile' }
    end

    def same?(left, right) = @engine.send(:same_key_expression?, left, right)

    # The match of a query's own keys: grouping, DISTINCT ON and ORDER BY.
    def same_written?(left, right) = @engine.send(:same_written_expression?, left, right)

    # The narrower equality of the estimator (indexes.md §5.1).
    def same_operand?(left, right) = @engine.send(:same_expression?, left, right)

    # The AND or OR chain under a node, left to right.
    def flatten(expression, *kinds)
      parts = []
      pending = [expression]
      until pending.empty?
        node = pending.pop
        shape = shape(node)
        if kinds.include?(shape.kind)
          pending << shape.rhs << shape.lhs
        else
          parts << node
        end
      end
      parts
    end

    def conjuncts(expression) = expression ? flatten(expression, :and) : []
    def disjuncts(expression) = flatten(expression, :or, :in_list)

    def conjunction(parts)
      parts = parts.compact
      parts.reduce do |left, right|
        Expression.new(kind: :binary, type: 'boolean', value: 'and', args: [left, right])
      end
    end

    # operator_eval units one evaluation costs, subquery bodies excluded.
    def operator_nodes(expression)
      total = 0
      pending = [expression]
      until pending.empty?
        node = pending.pop
        if node.is_a?(Array)
          pending.concat(node)
          next
        end
        next unless node.is_a?(Expression)

        case node.kind
        when :numeric_context, :aggregate_lane, :collate, :host_conversion
          total += 1 if node.kind == :host_conversion && @engine.array_conversion?(node)
          pending << node.args[0]
          next
        when :cast
          if node.extra.is_a?(Hash) && node.extra[:host_argument]
            pending << node.args[0]
            next
          end
        end
        shape = shape(node)
        next if LEAF_KINDS.include?(shape.kind)

        total += case node.kind
                 when :host_call, :host_cast then node.value.cost
                 when :composite_literal then node.value.constructors
                 when :row then nullable_row?(node) ? 3 : 1
                 else 1
                 end
        total += known_array_length(shape.rhs) || 0 if shape.kind == :quantified
        total += converted_rows(node)
        pending.concat(node.args || [])
        pending.concat(node.extra.values_at(:on_empty, :on_error).filter_map { |behavior| behavior[:expression] if behavior }) if node.kind == :json_sql
      end
      EstimateMath.clamp(total)
    end

    # A whole row an outer join may omit tests a NOT NULL column of it first.
    def nullable_row?(node) = node.extra.is_a?(Hash) && !node.extra[:sentinel].nil?

    # Rows compared field by field whose integer or decimal fields meet a float:
    # each such row converts once per comparison.
    def converted_rows(node)
      left, right = node.args
      return 0 unless left.is_a?(Expression) && left.kind == :row

      types = left.args.map(&:type)
      others = case node.kind
               when :binary, :row_query_compare
                 return 0 unless right.is_a?(Expression)

                 right.kind == :row ? right.args.map(&:type) : right.extra.is_a?(Hash) && right.extra[:field_types]
               when :query_membership then node.extra[:row_value] && node.extra[:field_types]
               end
      return 0 unless others

      pairs = types.zip(others)
      sides = node.kind == :query_membership ? [pairs] : [pairs, pairs.map(&:reverse)]
      sides.count { |side| side.any? { |type, other| %w[f32 f64].include?(other) && (Types::INTEGER_BITS.key?(type) || type == 'decimal') } }
    end

    def nodes_of(expressions) = expressions.sum { |expression| operator_nodes(expression) }

    # Array operands ------------------------------------------------------

    def known_array_length(array)
      shape = shape(array)
      return shape.args.length if shape.kind == :array

      shape.kind == :param ? remembered(:constant_array_length, array) : constant_array_length(array)
    end

    def constant_array_length(array)
      known = constant(array)
      return nil unless known
      return 0 if known.value.nil?

      known.value.respond_to?(:to_a) ? elements_of(known.value).length : nil
    end

    # An ArrayValue is flat already; a bound host array may be nested.
    def elements_of(value) = value.is_a?(ArrayValue) ? value.to_a : value.to_a.flatten

    def array_operand?(array)
      shape = shape(array)
      return true if %i[param const null outer].include?(shape.kind)
      return false unless shape.kind == :array

      shape.args.all? { |element| literal_operand?(element) || shape(element).kind == :outer }
    end

    # The elements an `= ANY` compares with. An unknown array stands for
    # default_array_elements unknown values, each the array node itself.
    def array_elements(array)
      shape = shape(array)
      return shape.args if shape.kind == :array
      return array_elements(shape.rhs) if shape.kind == :quantified

      known = constant(array)
      if known
        return [] if known.value.nil?

        if known.value.respond_to?(:to_a)
          type = known.type.delete_suffix('[]')
          return elements_of(known.value).map { |value| literal(type, value) }
        end
      end
      Array.new(EstimatorData::DEFAULT_ARRAY_ELEMENTS) { array }
    end

    # Comparisons ---------------------------------------------------------

    # [operand, operator, literal] of a comparison with a constant side.
    def comparison_parts(expression)
      shape = shape(expression)
      return nil unless shape.kind == :compare && shape.op != '<>'
      return [shape.lhs, shape.op, shape.rhs] if literal_operand?(shape.rhs) && !constant_expression?(shape.lhs)
      return [shape.rhs, PlanShape::FLIPPED[shape.op], shape.lhs] if literal_operand?(shape.lhs) && !constant_expression?(shape.rhs)

      nil
    end

    # The order of two known constants of one kind, or nil.
    def compare_constants(left, right)
      left = constant(left)
      right = constant(right)
      return nil if left.nil? || right.nil? || left.value.nil? || right.value.nil?
      return nil unless comparable_family(left) && comparable_family(left) == comparable_family(right)
      return left.value.b <=> right.value.b if comparable_family(left) == 'text'

      Types.compare(left.value, right.value)
    end

    def comparable_family(constant)
      type = shape(constant).type
      return 'integer' if integer_type?(type) && constant.value.is_a?(Integer)
      return 'float' if FLOAT_TYPES.include?(type)
      return nil if type.end_with?('[]') || type == 'record' || type == 'bpchar' || Types::RANGES.key?(type) || %w[json jsonb jsonpath].include?(type)
      return nil if constant.value.is_a?(Array) || @engine.enum_type(type)

      type
    end

    def order_accepts?(order, operator)
      case operator
      when '=' then order.zero?
      when '<' then order.negative?
      when '<=' then order <= 0
      when '>' then order.positive?
      when '>=' then order >= 0
      else true
      end
    end

    # Two bounds on one value that no value satisfies together. A key's bpchar
    # source is the trimmed text the key encodes (encoding.md §2.18).
    def bounds_contradict?(left_operator, left, right_operator, right, key_sources: false)
      return false unless literal_operand?(left) && literal_operand?(right)

      key_sources = false unless left.type == 'bpchar' || right.type == 'bpchar'
      pair = [left_operator, left, right_operator, right, key_sources]
      return apart?(*pair) unless shape(left).kind == :param || shape(right).kind == :param

      # The plan depends on the answer and not on the parameters, so it serves all that give it.
      key = [left_operator, left.object_id, right_operator, right.object_id, key_sources]
      known = @bound_pairs[key]
      return known.apart if known

      read, @values_read = @values_read, {}
      begin
        answer = apart?(*pair)
        @bound_pairs[key] = BoundPair.new(pair, answer) unless @values_read.empty?
        answer
      ensure
        @values_read = read
      end
    end

    def apart?(left_operator, left, right_operator, right, key_sources)
      left = constant(left)
      right = constant(right)
      return false if left.nil? || right.nil?
      left, right = [left, right].map { |side| key_source_text(side) } if key_sources
      return false if (left.type == 'text' || right.type == 'text') && (left_operator != '=' || right_operator != '=')
      return false unless left_operator == '=' || right_operator == '=' || left_operator.start_with?('>') != right_operator.start_with?('>')

      order = compare_constants(left, right)
      !order.nil? && !ordered_bounds_meet?(left_operator, right_operator, order)
    end

    # Whether some value satisfies both bounds, given the order of the first bound to the second.
    def ordered_bounds_meet?(left_operator, right_operator, order)
      return order_accepts?(order, right_operator) if left_operator == '='
      return order_accepts?(-order, left_operator) if right_operator == '='

      order = -order unless left_operator.start_with?('>')
      order.negative? || order.zero? && left_operator.end_with?('=') && right_operator.end_with?('=')
    end

    def key_source_text(constant)
      constant.type == 'bpchar' && constant.value ? literal('text', constant.value.to_s.sub(/ +\z/, '')) : constant
    end

    def conjuncts_contradict?(parts)
      seen = []
      parts.each do |part|
        operand, operator, literal = comparison_parts(part)
        next unless operand
        return true if null_constant?(literal)
        return true if seen.any? { |other, prior, bound| same_operand?(operand, other) && bounds_contradict?(prior, bound, operator, literal) }

        seen << [operand, operator, literal]
      end
      false
    end

    # [operand, lower bound?] of an inequality with exactly one constant side.
    def range_operand(expression)
      shape = shape(expression)
      return nil unless shape.kind == :compare && %w[> >= < <=].include?(shape.op)

      left = constant_expression?(shape.lhs)
      return nil if left == constant_expression?(shape.rhs)

      left ? [shape.rhs, shape.op.start_with?('<')] : [shape.lhs, shape.op.start_with?('>')]
    end

    def paired_range?(left, right)
      operand, lower = range_operand(left)
      return false unless operand

      other, other_lower = range_operand(right)
      !other.nil? && lower != other_lower && same_operand?(operand, other)
    end
  end
end
