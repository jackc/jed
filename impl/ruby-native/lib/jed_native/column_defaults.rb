# frozen_string_literal: true

module JedNative
  # What a column's DEFAULT is recorded as (constraints.md §2). A literal over a
  # scalar column is a constant, converted when it is declared. The default of a
  # composite, array, range, enum or domain column is always an expression, evaluated
  # for each row that uses it.
  module ColumnDefaults
    def expression_default?(column)
      !column[:domain].nil? || expression_default_type?(column[:type])
    end

    def expression_default_type?(type)
      container_default_type?(type) || !enum_type(type).nil?
    end

    def container_default_type?(type)
      type.end_with?('[]') || Types::RANGES.key?(type) || @types.key?(type)
    end

    def literal_default?(node)
      node[:kind] == :literal && !node[:deferred] || node[:kind] == :unary && %w[+ -].include?(node[:op]) && node[:expr]&.dig(:kind) == :literal
    end

    def null_default?(node) = node[:kind] == :literal && node[:value].nil?

    # Records a declared default after checking that it converts. DDL checks
    # neither an element's length nor a domain's constraints: both apply per row.
    def record_default(column, node)
      if null_default?(node) && expression_default?(column)
        column.delete(:default)
        return
      end
      validate_column_default(column.merge(default: node))
      expression = compile(node, [])
      if expression.kind == :literal && !(column[:type] == 'date' && date_clock_offset(expression.value))
        checked = column.merge(nullable: true, domain: nil)
        checked[:type_mod] = nil if expression_default?(column)
        begin
          value = assign(expression.value, checked, expression)
          # A constant that the session's zone or clock gives is read once, here (constraints.md §2).
          node = { kind: :literal, type: column[:type], value: value } if timezone_type?(column[:type]) && literal_default?(node) && !expression_default?(column)
        rescue Error => error
          raise expression_default_type?(column[:type]) ? place_value_error(error, node) : error
        end
      end
      column[:default] = node
    end

    # ALTER COLUMN TYPE keeps the default, converted to the new type
    # (alter.md §3.3). A length is left to the column's own assignment.
    def retype_column_default(column, old, action)
      node = old[:default]
      return unless node
      length = character_length?(column)
      type, modifier = length ? [column[:type], nil] : [column[:domain] || action[:type], (action[:type_mod] unless column[:domain])]
      text = length ? unbounded_type_text(column[:type], (action[:type_text] unless column[:domain])) : action[:type_text] || SQLRender.type_name(type, modifier)
      if literal_default?(node) && !expression_default?(old)
        expression = compile(node, [])
        value = assign(evaluate(expression, []), old.merge(nullable: true), expression)
        value = cast_default_constant(value, old, column, type, modifier)
        checked = length || expression_default?(column)
        return column.delete(:default) if value.nil? && checked
        column[:default] = default_literal(value, column[:type])
        # Applying the default still checks its length or its domain.
        column[:default][:deferred] = true if checked
        return
      end
      if node[:kind] == :literal && container_default_type?(old[:type]) && !old[:domain] && old[:type] != column[:type]
        node = default_cast(node, old[:type], nil, SQLRender.type_name(old[:type], nil))
      end
      cast = default_cast(node, type, modifier, text)
      compile(cast, [])
      column[:default] = cast
    end

    # The conversion ALTER COLUMN TYPE applies to each row, and whether the row
    # then takes a length check. Without USING the value converts to the
    # unbounded type and is assigned to the length (alter.md §3.3).
    def column_conversion(column, old, action, columns)
      checked = !action[:using] && character_length?(column)
      if action[:using] && local_aggregate?(action[:using])
        raise misplaced_aggregate(action[:using], 'aggregate functions are not allowed in transform expressions')
      end
      source = action[:using] || { kind: :column, name: old[:name] }
      type, modifier = checked ? [column[:type], nil] : [action[:type], action[:type_mod]]
      [compile(default_cast(source, type, modifier, nil), columns), checked]
    end

    private

    def character_length?(column)
      !column[:type_mod].nil? && %w[text bpchar].include?(column[:type].delete_suffix('[]'))
    end

    # `varchar(3)` is cast to `varchar`, however it was spelled.
    def unbounded_type_text(type, written)
      return SQLRender.type_name(type) if type.delete_suffix('[]') == 'bpchar' || !written
      written.sub(/ \( \d+ \)/, '')
    end

    def cast_default_constant(value, old, column, type, modifier)
      # A domain's constraints apply when its default does, not now.
      type, modifier = column[:type], nil if column[:domain]
      source = Expression.new(kind: :column, type: old[:type], value: 0)
      cast = { kind: :cast, expr: { kind: :resolved_expression, expression: source }, type: type, type_mod: modifier }
      evaluate(compile(cast, [{ name: old[:name], type: old[:type] }]), [value])
    end

    def default_literal(value, type)
      return { kind: :literal, type: type, value: value } if value.nil? || %w[i16 i32 i64 decimal boolean].include?(type)
      { kind: :literal, type: 'text', value: Types.format(value, type), untyped: true }
    end

    def default_cast(node, type, modifier, text)
      { kind: :cast, expr: node, type: type, type_mod: modifier, type_text: text }
    end
  end
end
