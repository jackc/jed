# frozen_string_literal: true

require_relative 'sql_render'

module JedNative
  # Read-only relations derived from the selected database's catalog. They own no
  # pages and do not expose host state or execute stored default expressions.
  module Introspection
    CATALOG_COLUMNS = {
      'jed_aggregates' => %w[name arguments transition_function state_type final_function initial_condition kernel definition].map { |name| [name, 'text'] },
      'jed_operators' => %w[name left_type right_type function commutator negator restrict definition].map { |name| [name, 'text'] },
      'jed_casts' => %w[source target function context definition].map { |name| [name, 'text'] },
      'jed_functions' => %w[name arguments result kernel definition].map { |name| [name, 'text'] },
      'jed_tables' => [['name', 'text']],
      'jed_columns' => [['table_name', 'text'], ['name', 'text'], ['ordinal', 'i32'], ['type', 'text'], ['not_null', 'boolean'], ['pk_ordinal', 'i32'], ['column_default', 'text'], ['identity_generation', 'text'], ['generation_expression', 'text'], ['generation_kind', 'text']],
      'jed_indexes' => [['name', 'text'], ['table_name', 'text'], ['columns', 'text[]'], ['is_unique', 'boolean'], ['method', 'text'], ['predicate', 'text'], ['descending', 'boolean[]'], ['nulls_first', 'boolean[]']],
      'jed_constraints' => [['name', 'text'], ['table_name', 'text'], ['type', 'text'], ['columns', 'text[]'], ['expression', 'text'], ['ref_table', 'text'], ['ref_columns', 'text[]'], ['operators', 'text[]'], ['match_type', 'text']],
      'jed_statistics' => [['table_name', 'text'], ['column_name', 'text'], ['analyzed_rows', 'i64'], ['is_stale', 'boolean'], ['null_count', 'i64'], ['distinct_count', 'i64'], ['sample_rows', 'i64'], ['average_width', 'i64'], ['mcv_count', 'i32'], ['histogram_count', 'i32'], ['term_count', 'i32']],
      'jed_sequences' => [['name', 'text'], ['start_value', 'i64'], ['min_value', 'i64'], ['max_value', 'i64'], ['increment_by', 'i64'], ['cycle', 'boolean'], ['cache_size', 'i64'], ['last_value', 'i64'], ['owned_by_table', 'text'], ['owned_by_column', 'text']],
      'jed_types' => [['name', 'text'], ['kind', 'text']],
      'jed_type_fields' => [['type_name', 'text'], ['name', 'text'], ['ordinal', 'i32'], ['type', 'text'], ['not_null', 'boolean']],
      'jed_matviews' => [['name', 'text'], ['definition', 'text'], ['columns', 'text[]'], ['populated', 'boolean']],
      'jed_views' => [['name', 'text'], ['definition', 'text'], ['columns', 'text[]'], ['check_option', 'text'], ['security_barrier', 'boolean'], ['security_invoker', 'boolean']]
    }.transform_values { |columns| columns.map(&:freeze).freeze }.freeze

    def introspection_relation?(name) = CATALOG_COLUMNS.key?(name)

    def introspection_columns(name, database = nil, relation_alias = nil)
      return nil unless introspection_relation?(name)
      introspection_scope(database)
      CATALOG_COLUMNS.fetch(name).map { |column, type| { name: column, type: type, table: relation_alias || name } }
    end

    def source_relation(source)
      name = source[:name]
      return super unless source[:kind] == :table && introspection_relation?(name)
      return super if !source[:database] && @ctes.key?(name)
      columns = introspection_columns(name, source[:database], source[:alias])
      aliases = source[:columns] || source[:column_aliases]
      raise Error.new('42P10', 'too many column aliases') if aliases && aliases.length > columns.length
      columns = columns.each_with_index.map { |column, index| aliases&.at(index) ? column.merge(name: aliases[index]) : column }
      rows = introspection_rows(name, introspection_scope(source[:database]))
      charge_each(rows.length)
      Relation.new(columns: columns, rows: rows)
    end

    def refuse_system_relation(name, action = 'modify')
      raise Error.new('42809', "cannot #{action} system relation \"#{name}\"") if introspection_relation?(name)
    end

    def dispatch(statement)
      kind = statement[:kind]
      targets = case kind
                when :insert, :update, :delete, :merge, :create_index then [statement[:table]]
                when :drop_table, :drop_view, :drop_matview, :truncate then statement[:names] || [statement[:name] || statement[:table]]
                when :alter_table, :alter_view, :alter_matview, :refresh_matview then [statement[:name]]
                else []
                end
      action = %i[drop_table drop_view drop_matview].include?(kind) ? 'drop' : 'modify'
      targets.each { |target| refuse_system_relation(target, action) }
      if %i[create_table create_view create_matview create_index create_sequence create_type].include?(kind)
        table(statement[:table]) if kind == :create_index
        check_reserved_catalog_name(statement[:name], kind.to_s.delete_prefix('create_'))
        (statement[:constraints] || []).each do |constraint|
          check_reserved_catalog_name(constraint[:name], 'constraint') if %i[unique exclude].include?(constraint[:kind])
        end
        (statement[:columns] || []).each do |column|
          check_reserved_catalog_name(column[:unique_name], 'constraint') if column.is_a?(Hash)
        end
      elsif kind == :alter_sequence && statement[:action] == :rename
        check_reserved_catalog_name(statement[:new_name], 'sequence')
      end
      super
    end

    private

    def check_reserved_catalog_name(name, kind)
      if name&.start_with?('jed_')
        raise Error.new('42939', "#{kind} name #{name} is reserved (the jed_ prefix is reserved for system objects)")
      end
    end

    def introspection_scope(database)
      scope = database || 'main'
      raise Error.new('42P01', "database #{scope} is not attached") unless %w[main temp].include?(scope)
      scope
    end

    def catalog_tables(scope)
      @tables.values.select { |table| !!table[:temporary] == (scope == 'temp') }.sort_by { |table| table[:name].b }
    end

    def catalog_views(scope)
      @views.sort_by { |name, _| name.b }.select { |_, view| !view[:materialized] && !!view[:temporary] == (scope == 'temp') }
    end

    def catalog_array(values, type = 'text') = ArrayValue.new(values, element_type: type)

    def introspection_rows(name, scope)
      tables = catalog_tables(scope)
      case name
      when 'jed_aggregates' then scope == 'main' ? aggregate_catalog_rows : []
      when 'jed_operators' then scope == 'main' ? operator_catalog_rows : []
      when 'jed_casts' then scope == 'main' ? cast_catalog_rows : []
      when 'jed_functions' then scope == 'main' ? function_catalog_rows : []
      when 'jed_tables' then tables.reject { |table| table[:matview] }.map { |table| [table[:name]] }
      when 'jed_matviews'
        scope != 'main' ? [] : @views.select { |_, view| view[:materialized] }.sort_by { |name, _| name.b }.map do |view_name, view|
          [view_name, view[:definition], catalog_array(view_schema(view).map { |column| column[:name] }), !!view[:populated]]
        end
      when 'jed_columns'
        rows = tables.flat_map do |table|
          primary = table[:constraints].find { |constraint| constraint[:kind] == :primary_key }&.dig(:columns) || []
          table[:columns].each_with_index.map do |column, index|
            key = primary.index(column[:name])
            identity = column[:identity].is_a?(Hash) ? column[:identity][:mode] : column[:identity]
            identity = identity && (identity.to_s == 'always' ? 'ALWAYS' : 'BY DEFAULT')
            [table[:name], column[:name], index + 1, introspection_type(column), column[:nullable] == false || !key.nil?,
             key && key + 1, introspection_default(column), identity, column[:generated] && catalog_expression(column[:generated]),
             column[:generated] && (column[:virtual] ? 'VIRTUAL' : 'STORED')]
          end
        end
        catalog_views(scope).each do |view_name, view|
          view_schema(view).each_with_index do |column, index|
            column = column.merge(default: view[:defaults]&.dig(column[:name]), view_default: true)
            rows << [view_name, column[:name], index + 1, introspection_type(column), false, nil, introspection_default(column), nil, nil, nil]
          end
        end
        rows
      when 'jed_indexes'
        tables.flat_map do |table|
          catalog_indexes(table).map do |index|
            elements = index[:elements] || (index[:columns] || []).map { |column| { expr: { kind: :column, name: column } } }
            method = index[:method] || 'btree'
            descending = elements.map { |element| method == 'btree' && element[:direction] == :desc }
            nulls = elements.each_with_index.map { |element, ordinal| method == 'btree' && (element[:nulls] ? element[:nulls] == :first : descending[ordinal]) }
            [index[:local_name] || index[:name], table[:name], catalog_array(elements.map { |element| catalog_key(element[:expr]) }), !!index[:unique], method,
             index[:where] && catalog_expression(index[:where]), catalog_array(descending, 'boolean'), catalog_array(nulls, 'boolean')]
          end
        end
      when 'jed_constraints'
        tables.flat_map do |table|
          constraints = catalog_constraints(table)
          constraints.sort_by { |constraint| [%i[check unique foreign_key exclude].index(constraint[:kind]), constraint[:name].b] }.map do |constraint|
            kind = constraint[:kind]
            names = constraint[:columns] || constraint[:elements]&.map { |element| catalog_key(element[:expr]) }
            parent = constraint[:table] || constraint[:ref_table]
            remote = constraint[:ref_columns] || constraint[:reference_columns]
            remote ||= @tables[parent]&.dig(:constraints)&.find { |item| item[:kind] == :primary_key }&.dig(:columns) if kind == :foreign_key
            expression = kind == :check ? constraint[:expr] : (kind == :exclude ? constraint[:where] : nil)
            [constraint[:name], table[:name], kind.to_s, names && catalog_array(names), expression && catalog_expression(expression),
             kind == :foreign_key ? parent : nil, kind == :foreign_key && remote ? catalog_array(remote) : nil,
             kind == :exclude ? catalog_array(constraint[:elements].map { |element| element[:op] }) : nil,
             kind == :foreign_key ? (constraint[:match] || :simple).to_s : nil]
          end
        end
      when 'jed_sequences'
        return [] unless %w[main temp].include?(scope)
        @sequences.sort_by { |sequence_name, _| sequence_name.b }.filter_map do |sequence_name, sequence|
          owner, ordinal = sequence[:owned_by]
          temporary = sequence[:temporary] || (owner && @tables[owner]&.dig(:temporary))
          next unless !!temporary == (scope == 'temp')
          [sequence_name, sequence[:start], sequence[:min_value], sequence[:max_value], sequence[:increment], !!sequence[:cycle], sequence[:cache] || 1,
           sequence[:called] ? sequence[:value] : nil, owner, owner && @tables[owner]&.dig(:columns, ordinal, :name)]
        end
      when 'jed_types'
        return [] unless scope == 'main'
        kinds = @types.keys.to_h { |type| [type, 'composite'] }
        @domains.each_key { |type| kinds[type] = 'domain' }
        @enums.each_key { |type| kinds[type] = 'enum' }
        kinds.map { |type, kind| [ShadowedTypes.written(type), kind] }.sort_by { |type, _| type.b }
      when 'jed_type_fields'
        scope != 'main' ? [] : @types.map { |type, fields| [ShadowedTypes.written(type), fields] }.sort_by { |type, _| type.b }.flat_map do |type, fields|
          fields.each_with_index.map { |column, index| [type, column[:name], index + 1, introspection_type(column), column[:nullable] == false] }
        end
      when 'jed_views'
        catalog_views(scope).map do |view_name, view|
          options = view[:options] || {}
          [view_name, view[:definition], catalog_array(view_schema(view).map { |column| column[:name] }),
           (view[:check_option] || 'NONE').to_s.upcase, !!options['security_barrier'], !!options['security_invoker']]
        end
      when 'jed_statistics'
        tables.flat_map do |table|
          (table[:storage_statistics] || []).sort_by { |stat| stat[:column] }.map do |stat|
            count = stat[:analyzed_rows] - stat[:null_count]
            [table[:name], table[:columns][stat[:column]][:name], stat[:analyzed_rows], !!stat[:stale] || table[:rows] != table[:storage_rows],
             stat[:null_count], stat[:distinct_count], stat[:sample_rows], count.zero? ? nil : (stat[:width_sum] + count - 1) / count,
             stat[:mcv].length, stat[:histogram].length, stat[:terms]&.dig(:entries)&.length]
          end
        end
      end
    end

    def catalog_constraints(table)
      used = table[:constraints].filter_map { |constraint| constraint[:name] }
      constraints = table[:constraints].filter_map do |constraint|
        next unless %i[check unique foreign_key exclude].include?(constraint[:kind])
        next constraint if constraint[:name]
        if constraint[:kind] == :unique && constraint[:columns]&.length == 1
          column = table[:columns].find { |item| item[:name] == constraint[:columns][0] }
          next constraint.merge(name: column[:unique_name]) if column && column[:unique_name]
        end
        names = constraint[:columns] || constraint[:elements]&.map { |element| element[:expr][:name] }
        names ||= catalog_column_names(constraint[:expr]).take(1) if constraint[:kind] == :check
        suffix = { check: 'check', unique: 'key', foreign_key: 'fkey', exclude: 'excl' }.fetch(constraint[:kind])
        base = ([table[:name]] + names.to_a.compact + [suffix]).join('_')
        name, counter = base, 0
        while used.include?(name)
          counter += 1
          name = "#{base}#{counter}"
        end
        used << name
        constraint.merge(name: name)
      end
      # A bare CREATE UNIQUE INDEX is an index, not a constraint (constraints.md §5.5).
      constraints
    end

    def catalog_indexes(table)
      indexes = table[:indexes].dup
      catalog_constraints(table).each do |constraint|
        next unless %i[unique exclude].include?(constraint[:kind]) && !indexes.any? { |index| index[:name] == constraint[:name] }
        indexes << { name: constraint[:name], columns: constraint[:columns], elements: constraint[:elements],
                     host_deps: constraint[:host_deps], opclass_deps: constraint[:opclass_deps],
                     unique: constraint[:kind] == :unique, method: constraint[:method] || 'btree', where: constraint[:where] }
      end
      indexes.sort_by { |index| index[:name].b }
    end

    def catalog_column_names(node)
      return [] unless node.is_a?(Hash)
      return [node[:name]] if node[:kind] == :column
      node.values.flat_map { |value| value.is_a?(Array) ? value.flat_map { |item| catalog_column_names(item) } : catalog_column_names(value) }.uniq
    end

    def introspection_type(column)
      declared = column[:type]
      type = @types.key?(declared.delete_suffix('[]')) ? declared : Types.normalize(declared)
      modifier = column[:type_mod] || column[:typmod]
      return type unless modifier
      return introspection_type(column.merge(type: type[0...-2])) + '[]' if type.end_with?('[]') && !@types.key?(type[0...-2])
      return type if type.end_with?('[]')
      modifier = { precision: modifier[0], scale: modifier[1] } if modifier.is_a?(Array)
      precision = modifier[:precision]
      case type
      when 'text' then precision ? "varchar(#{precision})" : type
      when 'bpchar' then precision ? "bpchar(#{precision})" : type
      when 'decimal' then precision ? "decimal(#{precision},#{modifier[:scale] || 0})" : type
      when 'timestamp', 'timestamptz', 'time' then precision ? "#{type}(#{[precision, 6].min})" : type
      when 'interval'
        fields = modifier[:fields]
        fields = nil if fields == 0
        "interval#{fields ? " #{fields}" : ''}#{precision ? "(#{[precision, 6].min})" : ''}"
      else type
      end
    end

    def introspection_default(column)
      node = column[:default]
      return nil unless node
      return catalog_expression(node) if column[:view_default]
      if literal_default?(node) && !expression_default?(column)
        cost, scalar = @cost, @scalar_bytes
        begin
          expression = compile(node, [])
          value = assign(evaluate(expression, []), column.merge(nullable: true), expression)
          return nil if value.nil?
          return catalog_constant(value, column[:type])
        ensure
          @cost, @scalar_bytes = cost, scalar
        end
      end
      catalog_expression(node)
    end

    def catalog_constant(value, type)
      text = Types.format(value, type)
      %w[i16 i32 i64 decimal boolean].include?(type) ? text : SQLRender.string(text)
    end

    # A key is shown as a column's name, or as an expression's text.
    def catalog_key(node) = node[:kind] == :column ? node[:name] : catalog_expression(node)

    # A stored expression is its written text. An engine-made one is a constant,
    # a sequence's nextval, or a cast of either.
    def catalog_expression(node)
      return node.text if node.is_a?(WrittenExpression)
      case node[:kind]
      when :cast
        type = node[:type_text] || SQLRender.type_name(node[:type], node[:type_mod])
        "cast ( #{catalog_expression(node[:expr])} as #{type} )"
      when :call then "#{catalog_identifier(node[:name])} ( #{node[:args].map { |arg| catalog_expression(arg) }.join(' , ')} )"
      when :literal then node[:value].nil? ? 'null' : catalog_constant(node[:value], node[:type])
      else raise Error.new('XX000', "a #{node[:kind]} has no stored text")
      end
    end

    def catalog_identifier(name, quoted = false)
      quoted || !name.match?(/\A[a-z_][a-z_0-9]*\z/) ? SQLRender.identifier(name) : name
    end
  end

  Engine.prepend(Introspection)
end
