# frozen_string_literal: true

module JedNative
  # Compared records have the same field types, read from their static shapes even when no row is
  # compared (composite.md §5). Two row constructors compare field by field with scalar operators
  # instead, so only the records inside them are checked here.
  module RecordComparisons
    def validate_comparison(left, right)
      types = [left.type, right.type]
      # Two composite types compare as the records that they are, but their arrays do not.
      records = types.all? { |type| record_type?(type) } &&
                (types.any? { |type| type.start_with?('record') } || types.uniq.length == 2 && types.none? { |type| type.end_with?('[]') })
      return super unless records && types.map { |type| type.end_with?('[]') }.uniq.length == 1
      return super if left.kind == :row && right.kind == :row
      shapes = [compared_fields(left, right.type), compared_fields(right, left.type)]
      return if shapes.any?(&:nil?)
      unless same_record_fields?(*shapes)
        # Arrays of different element types have no operator at all.
        raise Error.new(types.first.end_with?('[]') ? '42883' : '42804', 'cannot compare dissimilar column types')
      end
      shapes.first.each { |field| ensure_comparable_type(field[:type]) unless %w[unknown null].include?(field[:type]) }
    end

    # One value of a set that a record is compared with: an array's elements or a query's column.
    def compared_element(kind, type, record_fields)
      element = Expression.new(kind: kind, type: type)
      element.instance_variable_set(:@record_fields, record_fields)
      element
    end

    def record_type?(type)
      element = type.to_s.delete_suffix('[]')
      element == 'record' || @types.key?(element)
    end

    private

    def compared_fields(expression, other)
      fields = @types[expression.type.delete_suffix('[]')] || expression.instance_variable_get(:@record_fields)
      return fields unless fields && expression.kind == :row && @types.key?(other)
      # A bare string has no text coercion in a row that faces a named composite.
      fields.zip(expression.args).map do |field, argument|
        argument.kind == :literal && argument.extra&.dig(:untyped) && argument.value.is_a?(String) ? field.merge(type: 'untyped string') : field
      end
    end

    def same_record_fields?(left, right)
      left.length == right.length && left.zip(right).all? do |fields|
        types = fields.map { |field| domain_param_type(Types.normalize(field[:type])) }
        next true if types.include?('unknown')
        shapes = fields.zip(types).map { |field, type| field[:record_fields] || @types[type.delete_suffix('[]')] }
        # Two composite types are different types, though a record of the same fields is like either.
        next types.uniq.length == 1 unless shapes.all? && types.any? { |type| type.start_with?('record') }
        types.map { |type| type.end_with?('[]') }.uniq.length == 1 && same_record_fields?(*shapes)
      end
    end
  end
  Engine.prepend(RecordComparisons)
end
