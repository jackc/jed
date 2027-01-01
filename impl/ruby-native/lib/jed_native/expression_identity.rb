# frozen_string_literal: true

module JedNative
  # Whether two resolved expressions are one expression written again: the match of a grouping key, a
  # DISTINCT ON key, an output column and an index key (indexes.md §5.1). A constant is itself only with
  # the same bytes, so 1.0 is not 1.00 and -0 is not 0.
  module ExpressionIdentity
    # What a node holds beside its kind, type, value and operands that makes it another expression.
    METADATA = {
      call: %i[over distinct filter_expr aggregate_order within_group direct_args],
      cast: %i[type_mod],
      host_call: %i[operator],
      initplan: %i[query_kind negated],
      is_json: %i[json_kind unique negated],
      json_sql: %i[kind type_mod wrapper on_empty on_error passing],
      quantified: %i[op quantifier],
      query_membership: %i[op quantifier negated],
      query_value: %i[query_kind negated],
      regex_operator: %i[flags similar],
      subscript: %i[specs]
    }.freeze
    NO_METADATA = [].freeze

    private

    # The match of an access path's key, which takes the shapes of indexes.md §5.1 and no others.
    def same_key_expression?(left, right)
      same_resolved_expression?(left, right) && (left.kind == :column || comparable_shape?(left, index_key: true))
    end

    # The match of a query's own keys, which also tells apart the names one type is cast to by.
    def same_written_expression?(left, right) = same_resolved_expression?(left, right, written: true)

    def same_resolved_expression?(left, right, written: false)
      return false unless left.is_a?(Expression) && right.is_a?(Expression)
      return true if left.equal?(right)
      # COLLATE only labels a value, and what reads the label compares it below.
      left, right = uncollated(left), uncollated(right) unless written
      return false unless left.kind == right.kind
      if left.kind == :column
        return left.value == right.value && (left.type == right.type || resized_column?(left, right))
      end
      return false unless left.type == right.type && same_part?(left.value, right.value, written)

      METADATA.fetch(left.kind, NO_METADATA).each do |name|
        return false unless same_part?(metadata_part(left, name), metadata_part(right, name), written)
      end
      return false if written ? written_form(left) != written_form(right) : reads_collation?(left) && collation_name(left) != collation_name(right)

      same_part?(left.args || NO_METADATA, right.args || NO_METADATA, written)
    end

    # Whether the collation of a node's operands decides its value (collation.md §7).
    def reads_collation?(expression)
      case expression.kind
      when :binary then %w[< <= > >=].include?(expression.value)
      when :call then %w[greatest least].include?(expression.value)
      else expression.kind == :host_call
      end
    end

    def collation_name(expression) = expression.collation&.name || 'C'

    # The same rule as a hash key.
    def aggregate_expression_key(expression)
      metadata = METADATA.fetch(expression.kind, NO_METADATA).map { |name| part_key(metadata_part(expression, name)) }
      metadata << written_form(expression)
      [expression.kind, expression.type, part_key(expression.value), metadata, part_key(expression.args || NO_METADATA)]
    end

    # A column pushed into a body keeps its slot at the width of the body's own column.
    def resized_column?(left, right)
      Types::INTEGER_BITS.key?(left.type) && Types::INTEGER_BITS.key?(right.type) &&
        !!(left.extra&.dig(:native_body_type) || right.extra&.dig(:native_body_type))
    end

    # The name a cast gives its type, and whether a constant is a bare one: a cast of 'a' to text is the
    # same constant written another way.
    def written_form(expression)
      return unless expression.extra.is_a?(Hash)

      case expression.kind
      when :cast then expression.extra[:type]
      when :literal then !!expression.extra[:untyped]
      end
    end

    def metadata_part(expression, name)
      value = expression.extra.is_a?(Hash) ? expression.extra[name] : nil
      # The bounds of a subscript are operands. This is which of them it has.
      name == :specs ? value.map { |spec| [spec[:slice], !!spec[:low], !!spec[:high]] } : value
    end

    def same_part?(left, right, written)
      return true if left.equal?(right)

      case left
      when Expression then same_resolved_expression?(left, right, written: written)
      when nil, true, false, Symbol, Integer then left == right
      else
        if left.instance_of?(Array)
          right.instance_of?(Array) && left.length == right.length &&
            left.each_index.all? { |index| same_part?(left[index], right[index], written) }
        elsif left.instance_of?(Hash)
          right.instance_of?(Hash) && left.length == right.length &&
            left.all? { |name, value| right.key?(name) && same_part?(value, right[name], written) }
        else
          left.instance_of?(right.class) && constant_key(left) == constant_key(right)
        end
      end
    end

    def part_key(part)
      return HostRegistry.nested_level(self, :@key_depth) { aggregate_expression_key(part) } if part.is_a?(Expression)
      return part.map { |item| part_key(item) } if part.instance_of?(Array)
      return part.transform_values { |item| part_key(item) } if part.instance_of?(Hash)

      constant_key(part)
    end

    def constant_key(value)
      case value
      when Float then [Float, value.nan? ? nil : [value].pack('G')]
      when Decimal, JsonPathValue then [value.class, value.to_s]
      when IntervalValue then [IntervalValue, value.months, value.days, value.micros]
      when Bpchar then [Bpchar, value.text]
      when JsonValue then [JsonValue, value.binary, value.to_s]
      when ArrayValue then [ArrayValue, value.element_type, value.dimensions, value.lower_bounds, value.map { |item| constant_key(item) }]
      when CompositeValue then [CompositeValue, value.type_name, value.map { |item| constant_key(item) }]
      when RangeValue
        [RangeValue, value.element_type, value.empty, value.lower_inc, value.upper_inc, constant_key(value.lower), constant_key(value.upper)]
      when HostValue then [HostValue, value.type_name, value.lane]
      else value
      end
    end
  end
  Engine.prepend(ExpressionIdentity)
end
