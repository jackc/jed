# frozen_string_literal: true

module JedNative
  module StrictContext
    STRING_NATIVE = %w[f32 f64 bpchar bytea uuid date time timestamp timestamptz interval json jsonb jsonpath].freeze

    def compile(node, columns)
      return node[:expression] if node[:kind] == :resolved_expression
      super
    end

    def assign(value, column, source = nil)
      if source && !value.nil?
        source_type, target = Types.normalize(source.type), Types.normalize(column[:type])
        return super if target == 'date' && date_clock_offset(value)
        unless context_assignable?(source, target)
          raise Error.new('42804', "cannot assign #{source_type} to #{target}")
        end
      end
      super
    end

    def contextual_binary(operator, left, right)
      [[left, right], [right, left]].each do |constant, other|
        if constant.kind == :literal && constant.extra&.dig(:untyped) && constant.type == 'decimal' && Types::INTEGER_BITS.key?(other.type)
          constant.extra = constant.extra.merge(untyped: false)
        end
      end
      if Resolution::COMPARISONS.include?(operator)
        [[left, right], [right, left]].each do |constant, other|
          next unless constant.kind == :literal && constant.extra&.dig(:untyped) && !constant.value.nil?
          next if other.kind == :literal && other.extra&.dig(:untyped) || %w[unknown null].include?(other.type)
          # A string literal reads as a float in a store or a cast, not beside a float operand.
          if !literal_adapts?(constant, other.type) || constant.value.is_a?(String) && %w[f32 f64].include?(other.type)
            raise Error.new('42883', 'literal is incompatible with comparison type')
          end
        end
      end
      super
    end

    private

    def literal_adapts?(expression, target)
      source = Types.normalize(expression.type)
      return true if source == target
      if expression.value.is_a?(String)
        return STRING_NATIVE.include?(target) || Types::RANGES.key?(target) || @types.key?(target) || target.end_with?('[]')
      elsif expression.value.is_a?(Integer)
        return %w[i16 i32 i64 decimal f32 f64].include?(target)
      elsif expression.value.is_a?(Decimal)
        return %w[decimal f32 f64].include?(target)
      elsif expression.value.is_a?(Float)
        return %w[f32 f64].include?(target)
      end
      false
    end

    def context_assignable?(expression, target)
      # A folded slot is assignable exactly as it was written (planner.md §3.7).
      expression = expression.extra[:folded_from] while expression.kind == :literal && expression.extra.is_a?(Hash) && expression.extra[:folded_from]
      source = Types.normalize(expression.type)
      return true if source == target || source == 'unknown'
      return true if source == 'jsonb' && target == 'json'
      return true if @types[target] && source == 'record'
      return literal_adapts?(expression, target) if expression.kind == :literal && expression.extra&.dig(:untyped)
      if expression.kind == :array && target.end_with?('[]')
        return false if expression.extra&.dig(:pruned_arm)
        return expression.args.all? do |child|
          next false if child.type == 'record' && (child.kind != :row || child.extra&.dig(:pruned_arm))
          next context_assignable?(child, target) if child.type.end_with?('[]')
          element = target.delete_suffix('[]')
          bare = child.type == 'unknown' || child.type == 'null' || child.kind == :literal && child.extra&.dig(:untyped)
          context_assignable?(child, element) && (bare || @types[element] || array_element_assigns?(Types.normalize(child.type), element))
        end
      end
      if source.end_with?('[]') && target.end_with?('[]')
        source, target = source.delete_suffix('[]'), target.delete_suffix('[]')
        return false unless array_element_assigns?(source, target)
      end
      %w[implicit assignment].include?(FunctionCatalog::CAST_MODES[[source, target]])
    end

    # An array is stored as its own type or converts between numeric elements (array.md §4).
    def array_element_assigns?(source, target)
      source == target || [source, target].all? { |type| Types::INTEGER_BITS.key?(type) || %w[decimal f32 f64].include?(type) }
    end

    def validate_comparison(left, right)
      if left.type.end_with?('[]') && right.type.end_with?('[]')
        a, b = left.type.delete_suffix('[]'), right.type.delete_suffix('[]')
        unless a == b
          raise Error.new('42883', 'arrays have different element types')
        end
      end
      super
    end
  end
  Engine.prepend(StrictContext)
end
