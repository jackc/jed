# frozen_string_literal: true

module JedNative
  # Virtual generated columns (generated-columns.md §5): a reference resolves
  # to the generation expression over the same relation instance, wrapped in an
  # assignment coercion to the column's type and typmod when one is needed, and
  # guarded on a relation an outer join may NULL-extend (§5.3). The slot itself
  # is a stored NULL that nothing reads.
  module VirtualColumns
    NULL_PROPAGATING_BINARY = %w[+ - * / % = <> != < <= > >=].freeze

    def table_columns(table, name = table[:name])
      result = super
      return result unless table[:columns]&.any? { |column| column[:virtual] }
      names = table[:columns].map { |column| column[:name] }
      result.each_with_index.map do |entry, index|
        column = table[:columns][index]
        next entry unless column
        if column[:virtual]
          entry.merge(whole_not_null: false,
                      virtual: { expr: column[:generated], name: column[:name], type: column[:type],
                                 type_mod: column[:type_mod], names: names, guard: virtual_guard_ordinal(table) })
        else
          entry
        end
      end
    end

    def compile(node, columns)
      return super unless node.is_a?(Hash) && node[:kind] == :column
      if (outer = node[:native_outer])
        depth, index = outer
        return Expression.new(kind: :outer, type: @outer[-1 - depth][0].fetch(index)[:type], value: [depth, index])
      end
      expression = super
      return virtual_whole_row(expression, columns) if expression.kind == :row && expression.extra.is_a?(Hash) && expression.extra[:whole_row]
      case expression.kind
      when :column
        entry = columns[expression.value]
        entry && entry[:virtual] ? virtual_expansion(columns, expression.value, nil) : expression
      when :outer
        depth, index = expression.value
        entry = @outer[-1 - depth]&.first&.[](index)
        entry && entry[:virtual] ? virtual_expansion(@outer[-1 - depth][0], index, depth) : expression
      else expression
      end
    end

    def evaluate(expression, row, group = nil)
      return super unless expression.kind == :assign_coerce
      charge_checked
      column = expression.extra[:column]
      assign(evaluate(expression.args[0], row, group), column, expression.args[0])
    end

    private

    # A whole-row reference's fields read a virtual column as its expansion.
    def virtual_whole_row(expression, columns)
      args = expression.args.map do |arg|
        case arg.kind
        when :column
          columns[arg.value]&.dig(:virtual) ? virtual_expansion(columns, arg.value, nil) : arg
        when :outer
          depth, index = arg.value
          scope = @outer[-1 - depth]&.first
          scope&.[](index)&.dig(:virtual) ? virtual_expansion(scope, index, depth) : arg
        else arg
        end
      end
      return expression if args.each_with_index.all? { |arg, i| arg.equal?(expression.args[i]) }
      result = Expression.new(kind: :row, type: expression.type, args: args, extra: expression.extra)
      result.instance_variable_set(:@record_fields, expression.instance_variable_get(:@record_fields))
      result
    end

    # The first NOT NULL column that is not virtual, for the §5.3 guard.
    def virtual_guard_ordinal(table)
      primary = table[:constraints]&.find { |constraint| constraint[:kind] == :primary_key }&.dig(:columns) || []
      table[:columns].index { |column| !column[:virtual] && (column[:nullable] == false || primary.include?(column[:name])) }
    end

    # The expansion of the virtual column at scope[index]: its generation
    # expression with every column reference bound to the same relation
    # instance (by catalog ordinal), coerced to the column type (§5.2), and
    # guarded when the relation may be NULL-extended (§5.3).
    def virtual_expansion(scope, index, depth)
      entry = scope[index]
      info = entry[:virtual]
      return Expression.new(kind: :literal, type: info[:type], value: nil) if entry[:version_absent]
      require_parsed_definition(info[:expr]) if respond_to?(:require_parsed_definition, true)
      siblings = virtual_siblings(scope, index)
      bind = lambda do |ordinal|
        position = siblings[ordinal]
        raise Error.new('42703', "column \"#{info[:names][ordinal]}\" does not exist") unless position
        depth ? { kind: :column, native_outer: [depth, position] } : { kind: :column, native_ordinal: position }
      end
      rewritten = virtual_rebind(info[:expr], info[:names], bind)
      target = depth ? [] : scope
      expression = virtual_coerce(compile_bound(rewritten, target, []), info)
      return expression unless entry[:whole_nullable] && !null_propagating?(info[:expr])
      guard = info[:guard]
      unless guard && siblings[guard]
        raise Error.new('0A000', "cannot read virtual generated column \"#{info[:name]}\" of a relation an outer join may NULL-extend",
                        hint: 'Declare a NOT NULL column on the table, or read the column below the join.')
      end
      condition = compile({ kind: :unary, op: 'is null', expr: bind.call(guard) }, target)
      Expression.new(kind: :case, type: expression.type,
                     args: [nil, [[condition, Expression.new(kind: :literal, type: expression.type, value: nil)]], expression])
    end

    def virtual_coerce(expression, info)
      type = info[:type]
      return expression if expression.type == type && !info[:type_mod]
      column = { name: info[:name], type: type, type_mod: info[:type_mod], nullable: true }
      Expression.new(kind: :assign_coerce, type: type, args: [expression], extra: { column: column })
    end

    # Map each catalog ordinal of the relation to its position in scope: the
    # entries of the same label and source ordinal nearest the virtual entry.
    def virtual_siblings(scope, index)
      label = scope[index][:table]
      result = {}
      scope.each_with_index do |entry, position|
        next unless entry[:table] == label
        ordinal = entry[:source_ordinal]
        next unless ordinal
        if !result.key?(ordinal) || (position - index).abs < (result[ordinal] - index).abs
          result[ordinal] = position
        end
      end
      result
    end

    def virtual_rebind(node, names, bind)
      case node
      when Array then node.map { |child| virtual_rebind(child, names, bind) }
      when Hash
        if node[:kind] == :column && !node.key?(:native_ordinal)
          ordinal = names.index(node[:name])
          return bind.call(ordinal) if ordinal
          raise Error.new('42703', "column \"#{node[:name]}\" does not exist")
        end
        return node if %i[subquery exists array_query].include?(node[:kind])
        SourcePosition.rebuild(node) { |child| virtual_rebind(child, names, bind) }
      else node
      end
    end

    # Null-propagating (§5.3): a syntactic, conservative rule.
    def null_propagating?(node)
      return false unless node.is_a?(Hash)
      case node[:kind]
      when :column then true
      when :cast then null_propagating?(node[:expr])
      when :unary
        node[:op].to_s == '-' && null_propagating?(node[:expr] || node[:operand])
      when :binary
        NULL_PROPAGATING_BINARY.include?(node[:op].to_s) && (null_propagating?(node[:left]) || null_propagating?(node[:right]))
      when :paren, :parenthesized then null_propagating?(node[:expr])
      else false
      end
    end
  end
end
