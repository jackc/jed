# frozen_string_literal: true

module JedNative
  # `(t).name` over a relation `t` IS the column `t.name`, and `(t).*` is `t.*`
  # (grammar.md §15). Rewriting both to those forms before a statement is planned
  # leaves grouping, DISTINCT, ORDER BY and access paths with a plain column.
  module RelationFields
    module_function

    # The relation a field is selected from: a bare name that is no column in
    # scope but labels a relation. A scalar function's label is its one column.
    def label(node, scope)
      base = node[:expr]
      return unless base.is_a?(Hash) && base[:kind] == :column && !base[:table]
      name = base[:name]
      return if scope.any? { |column| column[:name] == name && !column[:qualified_only] }
      positions = WholeRowColumns.positions(scope, name)
      return if positions.empty? || positions.length == 1 && scope[positions.first][:function_label]
      name
    end

    # The qualifier a FROM item gives its columns. A derived table without an alias has none, and a
    # parenthesized join without one leaves its members theirs (grammar.md §42, §15).
    def qualifier(source, column)
      source[:alias] || source[:name] || (column[:table] unless %i[subquery values].include?(source[:kind]))
    end

    def column(node, relation) = { kind: :column, table: relation, name: node[:name] }

    # A stored query may nest deeper than a call stack allows.
    def candidate?(value)
      pending = [value]
      until pending.empty?
        node = pending.pop
        case node
        when Array then pending.concat(node)
        when Hash
          next if node[:kind] == :literal
          return true if %i[field field_star].include?(node[:kind]) && node.dig(:expr, :kind) == :column && !node[:expr][:table]
          return true if node[:kind] == :select && star_candidate?(node)
          pending.concat(node.values)
        end
      end
      false
    end

    # A star's columns are needed one by one where a clause may name them by
    # position, and where the star reads an enclosing query's relation.
    def star_candidate?(select)
      return false unless (select[:columns] || []).any? { |item| item[:expr][:kind] == :star }
      !(select[:group_by] || []).empty? || (select[:from] || []).empty?
    end

    def replace(value, replacements)
      case value
      when Array
        changed = false
        items = value.flat_map do |child|
          item = replace(child, replacements)
          changed ||= !item.equal?(child)
          item.is_a?(Replacements) ? item.items : [item]
        end
        changed ? items : value
      when Hash
        return replacements[value] if replacements.key?(value)
        changed = nil
        value.each do |key, child|
          item = replace(child, replacements)
          (changed ||= value.dup)[key] = item unless item.equal?(child)
        end
        changed || value
      else value
      end
    end

    # The select items one star item stands for.
    Replacements = Struct.new(:items)

    # The fields of a table's own expressions, which see that table alone. A
    # stored expression keeps its text.
    def bind_table(value, table, names)
      case value
      when Array then value.map { |child| bind_table(child, table, names) }
      when Hash
        if value[:kind] == :field && value[:expr][:kind] == :column && !value[:expr][:table] &&
           value[:expr][:name] == table && !names.include?(table)
          bound = column(value, table)
          return value.is_a?(WrittenExpression) ? WrittenExpression.new(bound, value.text) : bound
        end
        WrittenExpression.bind(value) { |child| bind_table(child, table, names) }
      else value
      end
    end
  end

  # Finds the fields and stars to replace, with the scope each is read in.
  module RelationFieldBindings
    def relation_field_replacements(statement)
      @relation_fields = {}.compare_by_identity
      @types = Array.new(@count, ParameterBindings::UNKNOWN) if @types.empty? && @count.positive?
      statement(statement)
      @relation_fields
    end

    def record_fields(node, scope)
      if node.is_a?(Hash) && node[:kind] == :field && (relation = RelationFields.label(node, scope))
        return super(RelationFields.column(node, relation), scope)
      end
      super
    end

    private

    def resolve_expression(node, scope, wanted = nil)
      if node.is_a?(Hash) && node[:kind] == :field && (relation = RelationFields.label(node, scope))
        column = RelationFields.column(node, relation)
        @relation_fields[node] = column if @relation_fields
        return super(column, scope, wanted)
      end
      super
    end

    def star_expression(item, scope, group)
      expression = item[:expr]
      if expression[:kind] == :field_star && (relation = RelationFields.label(expression, scope))
        expression = { kind: :star, table: relation }
        @relation_fields[item] = item.merge(expr: expression) if @relation_fields
      end
      refuse_left_side(star_columns(expression, scope)) if expression[:kind] == :star && expression[:table]
      return expression unless expression[:kind] == :star && @relation_fields && (group || expression[:table])
      columns = star_columns(expression, scope)
      if columns.empty?
        raise Error.new('42601', 'SELECT * with no tables specified is not valid') unless expression[:table]
        raise Error.new('42P01', "missing FROM-clause entry for table \"#{expression[:table]}\"")
      end
      return expression unless group || columns.first && columns.first[:binding_scope] != @scope_depth
      items = columns.map do |column|
        slot = scope.index { |candidate| candidate.equal?(column) }
        node = { kind: :column, table: column[:table], name: column[:name] }
        node[:native_ordinal] = slot if column[:binding_scope] == @scope_depth
        { expr: node, alias: column[:name] }
      end
      @relation_fields[item] = RelationFields::Replacements.new(items)
      expression
    end

    # `*` reads this query's relations; `t.*` the nearest relation of that label.
    def star_columns(expression, scope)
      unless expression[:table]
        return scope.select { |column| !column[:star_hidden] && !column[:qualified_only] && column[:binding_scope] == @scope_depth }
      end
      columns = scope.select { |column| !column[:star_hidden] && column[:table] == expression[:table] }
      depth = columns.map { |column| column[:binding_scope] || @scope_depth }.max
      columns.select { |column| (column[:binding_scope] || @scope_depth) == depth }
    end
  end
  ParameterBindings.prepend(RelationFieldBindings)

  module RelationFieldResolution
    # The statement with its relation fields as columns. A statement without any
    # is returned as it is, so caches keyed by its identity keep working.
    def bind_relation_fields(statement)
      @kept.relation_field_plans ||= {}.compare_by_identity
      entry = @kept.relation_field_plans[statement]
      return entry[1] if entry && (entry[0].nil? || parameter_binding_schema_current?(entry[0]))
      unless RelationFields.candidate?(statement)
        return remember_relation_fields(statement, nil, statement)
      end
      bound = bound_relation_fields(statement)
      remember_relation_fields(statement, parameter_binding_schema, bound)
    end

    def compile(node, columns)
      if node[:kind] == :field && node[:expr][:kind] == :column && !node[:expr][:table]
        scope = [columns, *@outer.reverse.map(&:first)].flatten(1)
        if (relation = RelationFields.label(node, scope))
          return compile(RelationFields.column(node, relation), columns)
        end
      end
      super
    end

    private

    def remember_relation_fields(statement, schema, bound)
      StatementMemory.make_room(@kept.relation_field_plans, statement)
      @kept.relation_field_plans[statement] = [schema, bound]
      bound
    end

    def bound_relation_fields(statement)
      case statement[:kind]
      when :create_table
        return bind_query_fields(statement) if statement[:query]
        names = (statement[:columns] || []).map { |column| column[:name] }
        RelationFields.bind_table(statement, statement[:name], names)
      when :alter_table
        table = @tables[statement[:name]]
        table ? RelationFields.bind_table(statement, statement[:name], table[:columns].map { |column| column[:name] }) : statement
      when :create_index
        table = @tables[statement[:table]]
        names = table ? table[:columns].map { |column| column[:name] } : []
        if table && RelationFields.bind_table(statement, statement[:table], names) != statement
          raise Error.new('0A000', "a whole-row reference to #{statement[:table]} is not supported in an index expression or predicate")
        end
        statement
      when :create_view, :create_matview, :alter_view then statement
      else bind_query_fields(statement)
      end
    end

    def bind_query_fields(statement)
      binding = ParameterBindings.new(self, statement)
      replacements = binding.relation_field_replacements(statement)
      replacements.empty? ? statement : RelationFields.replace(statement, replacements)
    end
  end
  Engine.prepend(RelationFieldResolution)
end
