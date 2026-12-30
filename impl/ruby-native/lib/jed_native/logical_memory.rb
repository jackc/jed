# frozen_string_literal: true
require_relative 'memory_schedule'

module JedNative
  module LogicalMemory
    extend MemorySchedule
    module_function
    def value_bytes(value, type = nil) = MemorySchedule::VALUE + payload(value, type)
    def row_bytes(row, types = nil)
      MemorySchedule::ROW + row.each_with_index.sum { |value, i| value_bytes(value, types && types[i]) }
    end
    def payload(value, type = nil)
      case value
      when nil, UUID then 0
      when String, Bpchar then value.bytesize
      when Decimal
        value.zero? ? 0 : (value.coefficient.abs.to_s.length + 3) / 4 * MemorySchedule::DECIMAL_GROUP
      when JsonValue then value.binary ? JsonValue.payload(value.value) : value.to_s.bytesize
      when JsonPathValue then value.to_s.bytesize
      when ArrayValue
        value.dimensions.length * MemorySchedule::ARRAY_DIM + value.sum { |item| value_bytes(item, value.element_type) }
      when Array then value.sum { |item| value_bytes(item) }
      when HostValue
        # A value of a fixed-width class counts as a fixed scalar, another by its body (memory.md §3).
        return payload(value.lane) unless value.lane.is_a?(String)
        value.key_type && value.key_type.cls != TypeDirectory::CLASS_VARBYTES ? 0 : value.lane.bytesize
      when RangeValue
        value.empty ? 0 : [value.lower, value.upper].compact.sum { |bound| value_bytes(bound, value.element_type) }
      else 0
      end
    end
  end

  module ScalarGrowth
    GROWTH_FUNCTIONS = %w[array_append array_prepend array_cat overlay concat json_build_array jsonb_build_array
                          json_build_object jsonb_build_object json_object jsonb_object to_json to_jsonb
                          array_to_json row_to_json json_scalar json_serialize encode quote_literal quote_ident
                          quote_nullable like_escape similar_to_escape to_char jsonb_set jsonb_set_lax jsonb_insert].freeze

    def constant_expression?(value)
      case value
      when nil then true
      when Array then value.all? { |child| constant_expression?(child) }
      when Expression
        # An uncorrelated subquery is one value per statement: constant for the
        # growth rule (cost.md), never for planning, which sees it before it runs.
        if value.kind == :initplan || value.extra.is_a?(Hash) && value.extra[:subquery_origin]
          return false unless @native_growth_mode
          return true if %i[literal initplan].include?(value.kind)
          return value.kind == :query_membership && !value.extra[:correlated] && constant_expression?(value.args)
        end
        memo = @native_growth_mode ? :@native_growth_constant : :@native_constant
        return value.instance_variable_get(memo) if value.instance_variable_defined?(memo)
        constant = case value.kind
        when :literal, :param then true
        when :column, :outer, :subquery, :exists, :array_query, :query_compare, :query_value, :query_membership, :row_query_compare then false
        when :call
          entries = FunctionCatalog::VOLATILITY[value.value]
          fixed = @native_growth_mode ? %w[immutable stable] : %w[immutable]
          (!entries || entries.all? { |_, volatility| fixed.include?(volatility) }) && constant_expression?(value.args)
        else constant_expression?(value.args)
        end
        value.instance_variable_set(memo, constant)
        constant
      else true
      end
    end

    def evaluate(expression, row, group = nil)
      charge_checked if %i[array row].include?(expression.kind) && !@native_literal_container
      result = super
      return result if result.nil? || growth_constant?(expression)
      growth = expression.kind == :array ||
               expression.kind == :binary && expression.value == '||' ||
               expression.kind == :call && GROWTH_FUNCTIONS.include?(expression.value)
      if expression.kind == :cast
        source = expression.args[0].type
        growth ||= expression.type == 'text' && !expression.extra&.dig(:type_mod) && (source.end_with?('[]') || %w[bytea jsonb record].include?(source) || @types[source].is_a?(Array)) ||
                   expression.type == 'json' && source == 'jsonb' || expression.type == 'text[]' && source == 'bytea[]'
      end
      charge_checked(LogicalMemory.payload(result, expression.type)) if growth
      result
    end

    def growth_constant?(expression)
      previous, @native_growth_mode = @native_growth_mode, true
      constant_expression?(expression)
    ensure
      @native_growth_mode = previous
    end

    def assignment_value(expression)
      previous = @native_literal_container
      @native_literal_container = literal_container?(expression)
      evaluate(expression, [])
    ensure
      @native_literal_container = previous
    end

    # A column's DEFAULT, or NULL without one. A constant composite is a ROW node
    # of its fields' constants here, unlike a VALUES slot's.
    def default_value(table, expression, column)
      return assign(nil, column) unless expression
      assign_default(table, assignment_value(expression), expression, column)
    end

    def assign_default(table, value, expression, column)
      return assign(nil, column) unless expression
      value = assign_stored(table, value, column, expression)
      charge_checked(composite_nodes(value)) if value.is_a?(CompositeValue) && literal_container?(expression)
      value
    end

    private

    def literal_container?(expression)
      return true if %i[literal param].include?(expression.kind)
      return false unless %i[array row].include?(expression.kind)
      # Only a row written with ROW is a literal (grammar.ebnf literal_value).
      return false if expression.extra&.dig(:parenthesized)
      # Free only over elements written as literals. A typed literal outside the
      # fold domain kept its constructor from folding, so it was never a bare one.
      return false if expression.args.any? do |arg|
        folded = arg.extra[:folded_from] if arg.extra.is_a?(Hash)
        folded && !literal_container?(folded) || arg.kind == :literal && (!fold_constant?(arg) || typed_text_literal?(arg))
      end

      expression.args.all? { |arg| literal_container?(arg) }
    end

    # `'x'::text` or `'{1}'::int[]`: a cast that left its constant, not a bare literal.
    def typed_text_literal?(expression)
      extra = expression.extra
      !expression.value.nil? && !(extra.is_a?(Hash) && (extra[:untyped] || extra[:folded_from])) &&
        (%w[text bpchar].include?(expression.type) || expression.type.to_s.end_with?('[]'))
    end
  end
  Engine.prepend(ScalarGrowth)
end
