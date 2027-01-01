# frozen_string_literal: true

module JedNative
  # Resolving a node passes the layers of every feature that gives some syntax a meaning. A column of a
  # built-in type, an integer and a comparison of two of them have one meaning, found here without the
  # layers. Any doubt, and every error, is left to them.
  module PlainExpressions
    TYPES = %w[i16 i32 i64 f32 f64 decimal boolean date timestamp timestamptz text].to_h { |type| [type, true] }.freeze
    COMPARISONS = %w[= <> < <= > >=].to_h { |operator| [operator, true] }.freeze
    # What a node or a column carries that a layer reads.
    NODE_MARKS = %i[native_ordinal native_outer native_body_type collations].freeze
    COLUMN_MARKS = %i[virtual record_fields function_label collation_label].freeze

    def compile(node, columns)
      expression = (plain_expression(node, columns) if node.is_a?(Hash)) || super
      @underway.storage_collations ? stored_expression(node, expression) : expression
    end

    private

    def plain_expression(node, columns)
      return plain_operand(node, columns) unless node[:kind] == :binary
      return unless COMPARISONS.key?(node[:op])
      left = plain_operand(node[:left], columns)
      right = plain_operand(node[:right], columns) if left && Types::INTEGER_BITS.key?(left.type)
      return unless right && Types::INTEGER_BITS.key?(right.type)
      Expression.new(kind: :binary, type: 'boolean', value: node[:op], args: [left, right], extra: { integer_kernel: true, minimum: nil, maximum: nil })
    end

    def plain_operand(node, columns)
      case node[:kind]
      when :column then plain_column(node, columns)
      when :literal
        value, type = node[:value], node[:type] || 'i64'
        bounds = Types::INTEGER_BOUNDS[type] if value.is_a?(Integer)
        Expression.new(kind: :literal, type: type, value: value, extra: node) if bounds && value >= bounds[0] && value < bounds[1]
      end
    end

    def plain_column(node, columns)
      name, table, found = node[:name], node[:table], nil
      columns.each_with_index do |column, index|
        next unless column[:name] == name && (table ? column[:table] == table : !column[:qualified_only])
        return if found
        found = index
      end
      return unless found
      column = columns[found]
      return if !TYPES.key?(column[:type]) || COLUMN_MARKS.any? { |mark| column[mark] } || NODE_MARKS.any? { |mark| node.key?(mark) }
      expression = Expression.new(kind: :column, type: column[:type], value: found)
      expression.collation = collation_label(column[:collation] || 'C') if column[:type] == 'text'
      expression
    end
  end
  Engine.prepend(PlainExpressions)
end
