# frozen_string_literal: true

module JedNative
  # Anonymous records have structural metadata even when no value is produced.
  # Keep it beside a column's public pseudo-type rather than inventing catalog
  # type names for expression-local shapes.
  module RecordBindings
    def record_fields(node, scope)
      return nil unless node.is_a?(Hash)
      HostRegistry.nested_level(self, :@record_depth) { node_record_fields(node, scope) }
    end

    def node_record_fields(node, scope)
      case node[:kind]
      when :row
        (node[:args] || node[:values] || []).each_with_index.map do |arg, i|
          type = expression(arg, scope)
          # An untyped NULL field is text.
          type = 'text' if arg[:kind] == :literal && arg[:value].nil? && !known?(type)
          { name: "f#{i + 1}", type: type, record_fields: record_fields(arg, scope) }
        end
      when :column
        return scope[node[:native_ordinal]]&.dig(:record_fields) if node[:native_ordinal]
        matches = scope.select { |column| column[:name] == node[:name] && (node[:table] ? column[:table] == node[:table] : !column[:qualified_only]) }
        matches.max_by { |column| column[:binding_scope] || @scope_depth }&.dig(:record_fields)
      when :array then unified_record_fields(node[:args] || node[:elements] || node[:values] || [], scope)
      when :subscript, :collate then record_fields(node[:expr], scope)
      when :cast then @engine.instance_variable_get(:@types)[Types.normalize(node[:type]).delete_suffix('[]')]
      when :subquery, :array_query
        # Its type was read first; resolving it again would double the work at every level of nesting.
        (@subquery_outputs&.[](node[:query]) || statement(node[:query], scope)).first&.dig(:record_fields)
      when :field then record_fields(node[:expr], scope)&.find { |field| field[:name] == node[:name] }&.dig(:record_fields)
      when :call
        case node[:name]
        when 'coalesce', 'greatest', 'least' then unified_record_fields(node[:args], scope)
        when 'array_append', 'array_prepend', 'array_cat' then element_record_fields(node, node[:args], scope)
        when 'array_remove', 'array_replace' then element_record_fields(node, node[:args], scope)
        when 'array_agg', 'nullif', 'unnest' then record_fields(node[:args]&.first, scope)
        end
      when :binary
        element_record_fields(node, [node[:left], node[:right]], scope) if node[:op] == '||'
      when :case
        unified_record_fields([node[:else], *node[:branches].map(&:last)], scope)
      end
    end

    # The fields that several expressions of one site share. The error is at the first expression that
    # does not unify with those before it.
    def unified_record_fields(nodes, scope)
      shapes = nodes.map { |node| record_fields(node, scope) }
      common_record_fields(shapes)
    rescue Error => error
      raise unless shapes && error.sqlstate == '42804' && !error.placed
      at = (1...shapes.length).find { |index| !unify_record_fields?(shapes.take(index + 1)) }
      error.position = @engine.expression_location(nodes[at], scope)
      error.placed = true
      raise
    end

    # An array operator or function has no form over records of different shapes.
    def element_record_fields(node, operands, scope)
      shapes = operands.map { |operand| record_fields(operand, scope) }
      return common_record_fields(shapes) if unify_record_fields?(shapes)
      hint = node[:kind] == :binary ? ErrorPositions::OPERATOR_HINT : ErrorPositions::FUNCTION_HINT
      raise Error.new('42883', "#{node[:name] || node[:op]} does not take records of different shapes", hint: hint, position: SourcePosition.of(node), placed: true)
    end

    def unify_record_fields?(shapes)
      common_record_fields(shapes)
      true
    rescue Error
      false
    end

    # Two anonymous records unify when their fields differ at most in integer width (composite.md §13).
    def common_record_fields(shapes)
      shapes = shapes.compact
      return nil if shapes.empty?
      raise Error.new('42804', 'record field counts do not match') unless shapes.all? { |fields| fields.length == shapes.first.length }
      shapes.first.each_index.map do |i|
        fields = shapes.map { |shape| shape[i] }
        fields.first.merge(type: fields.map { |field| field[:type] }.reduce { |a, b| common_record_field(a, b) },
                           record_fields: common_record_fields(fields.map { |field| field[:record_fields] }))
      end
    end

    def common_record_field(left, right)
      return right unless known?(left)
      return left unless known?(right)
      names = [left, right].map { |type| Types.normalize(type) }
      return left if names.uniq.length == 1
      widths = names.map { |type| type.delete_suffix('[]') }
      return common(left, right) if widths.all? { |type| Types::INTEGER_BITS.key?(type) } && names.map { |type| type.end_with?('[]') }.uniq.length == 1
      raise Error.new('42804', "record field types #{left} and #{right} cannot be matched")
    end

    private

    def relation(node, outer)
      if node && node[:kind] == :function && node.dig(:expr, :name) == 'unnest'
        argument, extra = node[:expr][:args]
        raise Error.new('42883', 'unnest takes one array') if extra || argument.nil?
        type = expression(argument, outer)
        # What is wrong in the argument comes before its type.
        @engine.send(:uncharged) { @engine.compile(argument, outer) } unless type.end_with?('[]') || highest_parameter(argument).positive?
        return @engine.record_unnest_columns(node, type, record_fields(argument, outer))
      end
      super
    end
  end
  ParameterBindings.prepend(RecordBindings)

  module RecordShapes
    def record_unnest_columns(source, type, fields)
      raise Error.new('42P18', 'could not determine the element type of an untyped NULL') if %w[unknown null].include?(type)
      raise Error.new('42883', 'unnest requires an array') unless type.end_with?('[]')
      type = type.delete_suffix('[]')
      definitions = source[:definitions]
      if type == 'record'
        raise Error.new('42601', 'record-returning unnest requires column definitions') unless definitions
        raise Error.new('42701', 'duplicate column definition') unless definitions.map { |field| field[:name] }.uniq.length == definitions.length
        definitions = definitions.map { |field| erase_domain_member(field) }
        definitions.each { |field| validate_type(field[:type], field[:type_mod]) }
        fields ||= []
        unless fields.length == definitions.length
          raise Error.new('42804', 'function return row and query-specified return row do not match',
                          detail: "Returned row contains #{fields.length} attribute#{'s' unless fields.length == 1}, but query expects #{definitions.length}.")
        end
        definitions.zip(fields).each_with_index do |(declared, actual), index|
          next if record_field_compatible?(actual[:type], declared[:type])
          raise Error.new('42804', 'function return row and query-specified return row do not match',
                          detail: "Returned type #{actual[:type]} at ordinal position #{index + 1}, but query expects #{declared[:type]}.")
        end
        columns = definitions
      else
        raise Error.new('42601', 'column definitions require an anonymous record') if definitions
        columns = [{ name: source[:alias] || 'unnest', type: type }]
      end
      raise Error.new('42P10', 'too many function column aliases') if (source[:columns] || []).length > columns.length
      columns.each_with_index.map { |column, i| column.merge(table: source[:alias] || 'unnest', name: source[:columns]&.[](i) || column[:name], source_ordinal: i) }
    end

    def composite_field(fields, name, type)
      raise Error.new('42809', "column notation .#{name} applied to type #{type}, which is not a composite type") unless fields

      fields.find { |field| field[:name] == name } || raise(Error.new('42703', "column #{name} not found in data type #{type}"))
    end
    public :composite_field

    def compile(node, columns)
      raise Error.new('42883', 'unnest is only available as a table function') if node[:kind] == :call && node[:name] == 'unnest'
      if node[:kind] == :field
        value = compile(node[:expr], columns)
        fields = @types[value.type] || value.instance_variable_get(:@record_fields) unless value.type.end_with?('[]')
        field = composite_field(fields, node[:name], value.type)
        result = Expression.new(kind: :field, type: field[:type], value: fields.index(field), args: [value])
        result.instance_variable_set(:@record_fields, field[:record_fields])
        return result
      end
      result = super
      if %w[record record[]].include?(result.type) && node[:kind] != :resolved_expression
        analyzer = ParameterBindings.new(self, nil)
        fields = analyzer.record_fields(node, columns + @outer.reverse.flat_map(&:first))
        result.instance_variable_set(:@record_fields, fields)
      elsif node[:kind] == :call && %w[array_position array_positions].include?(node[:name]) && result.args.first&.type == 'record[]'
        ParameterBindings.new(self, nil).element_record_fields(node, node[:args].first(2), columns + @outer.reverse.flat_map(&:first))
      end
      result
    end

    def expand_stars(projections, columns)
      expanded = projections.flat_map do |item|
        next item unless item.dig(:expr, :kind) == :field_star
        parent = item[:expr][:expr]
        expression = compile(parent, columns)
        fields = @types[expression.type] || expression.instance_variable_get(:@record_fields)
        raise Error.new('42809', 'star requires a composite value') unless fields
        fields.map { |field| { expr: { kind: :field, expr: parent, name: field[:name] }, alias: field[:name] } }
      end
      super(expanded, columns)
    end

    private

    def record_field_compatible?(source, target)
      return true if source == target
      return record_field_compatible?(source[0...-2], target[0...-2]) if source.end_with?('[]') && target.end_with?('[]')
      Types::INTEGER_BITS.key?(source) && Types::INTEGER_BITS.key?(target)
    end
  end

  # Install below the scan-filter wrapper: generated rows first enter that
  # wrapper, which owns pushed predicates and their execution checkpoints.
  module RecordSources
    def source_relation(source)
      return super unless source[:kind] == :function && source.dig(:expr, :name) == 'unnest'
      args = source[:expr][:args]
      raise Error.new('42883', 'unnest requires one argument') unless args.length == 1
      argument = source_expression(args.first)
      columns = record_unnest_columns(source, argument.type, argument.instance_variable_get(:@record_fields))
      mask, @underway.relation_mask = @underway.relation_mask, nil
      values = evaluate(argument, [])
      values = values&.respond_to?(:elements) ? values.elements : values
      rows = []
      owner = query_memory_owner if @query_memory
      element = argument.type.delete_suffix('[]')
      spread = element == 'record'
      (values || []).each do |value|
        charge
        row = if spread
                columns.each_with_index.map { |column, i| assign(value && value[i], column) }
              else [value]
              end
        query_memory_add_row(owner, row, nil, mask) if @query_memory
        rows << row
      end
      relation = Relation.new(columns: columns, rows: rows)
      query_memory_attach(relation, owner) if @query_memory
      relation
    rescue StandardError
      query_memory_release(owner) if @query_memory && owner
      raise
    end

  end
  Engine.prepend(RecordSources)
end
