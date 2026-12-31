# frozen_string_literal: true

module JedNative
  # Materialized views (spec/design/materialized-views.md). A materialized view
  # has two halves under one name: a view entry in @views (materialized: true,
  # the bound body, the stored column schema, and the populated state) and a
  # table half in @tables (matview: true) that holds the rows, the indexes and
  # the statistics. Reading the name reads the table half; the body runs only
  # when CREATE or REFRESH fills it.
  module MaterializedViews
    UNPOPULATED_GATED = %i[select values set_operation setop with insert update delete merge].freeze

    def dispatch(statement)
      refuse_matview_target(statement)
      matview_populated_gate(statement)
      result = super
      sweep_matview_tables
      result
    end

    def create_matview(statement)
      name = statement[:name]
      raise Error.new('42939', 'reserved relation name') if name.start_with?('jed_')
      if statement[:database] == 'temp' || statement[:temporary]
        raise Error.new('0A000', 'a materialized view cannot be temporary')
      end
      raise Error.new('0A000', 'attachment catalog operation is not supported') if statement[:native_database]
      raise Error.new('42601', 'DDL does not accept parameters') unless @params.empty?
      query = statement[:query]
      visit_view_nodes(query) do |node|
        raise Error.new('0A000', 'materialized views cannot contain data-modifying CTEs') if %i[insert update delete merge].include?(node[:kind])
      end
      attached = false
      visit_view_nodes(query) { |node| attached ||= node[:native_database] }
      raise Error.new('0A000', 'materialized views cannot read an attached database') if attached
      visit_view_nodes(query) do |node|
        raise Error.new('42P02', 'materialized views cannot contain parameters') if node[:kind] == :param
      end
      frozen_query, definition, dependencies = freeze_view_definition(statement[:definition], SourcePosition.part(statement[:definition], :tokens))
      if dependencies.keys.any? { |dependency| (@tables[dependency] || @views[dependency])&.dig(:temporary) }
        raise Error.new('0A000', 'a materialized view cannot read a temporary relation')
      end
      columns = view_query_columns(frozen_query)
      if columns.any? { |column| (label = column[:collation_label]) && (label.none || label.conflict) }
        raise CollationRules.indeterminate('materialized view column needs a determinate collation')
      end
      if relation_name_taken?(name)
        resolve_view_body(frozen_query)
        return Result.new if statement[:if_not_exists]
        raise Error.new('42P07', 'relation already exists')
      end
      names = statement[:columns] || []
      raise Error.new('42601', 'too many column names were specified') if names.length > columns.length
      columns = columns.each_with_index.map do |column, index|
        { name: names[index] || column[:name], type: column[:type] == 'unknown' ? 'text' : Types.normalize(column[:type]),
          type_mod: column[:type_mod], collation: column[:collation], nullable: true }
      end
      raise Error.new('42701', 'duplicate column') unless columns.map { |column| column[:name] }.uniq.length == columns.length
      raise Error.new('42P16', 'anonymous record columns cannot be stored') if columns.any? { |column| %w[record record[]].include?(column[:type]) }
      raise Error.new('0A000', 'a materialized view must have at least one column') if columns.empty?
      frozen_query = verify_view_definition(definition, frozen_query)
      create_table({ kind: :create_table, name: name, columns: columns, constraints: [] })
      @tables[name] = @tables.fetch(name).merge(matview: true)
      schema = columns.map { |column| { name: column[:name], type: column[:type], type_mod: column[:type_mod], collation: column[:collation] } }
      view = { kind: :create_view, name: name, query: frozen_query, definition: definition, columns: schema.map { |column| column[:name] }, schema: schema,
               temporary: false, dependencies: dependencies, defaults: {}, materialized: true, populated: !statement[:with_no_data] }
      view[:sequence_dependencies], view[:type_dependencies] = view_catalog_dependencies(frozen_query, schema)
      @views[name] = view
      catalog_changed
      return Result.new if statement[:with_no_data]
      Result.new(rows_affected: matview_fill(name))
    end

    def refresh_matview(statement)
      name = statement[:name]
      view = bound_view(name)
      unless view&.dig(:materialized)
        raise Error.new('0A000', "\"#{name}\" is not a materialized view") if @tables.key?(name)
        raise Error.new('42809', "\"#{name}\" is not a materialized view") if relation_name_taken?(name) || introspection_relation?(name)
        raise Error.new('42P01', "relation \"#{name}\" does not exist")
      end
      if statement[:concurrently]
        raise Error.new('0A000', 'CONCURRENTLY cannot be used when the materialized view is not populated') unless view[:populated]
        raise Error.new('42601', 'CONCURRENTLY and WITH NO DATA options cannot be used together') if statement[:with_no_data]
        unless matview_concurrent_key?(@tables.fetch(name))
          raise Error.new('55000', "cannot refresh materialized view \"#{name}\" concurrently",
                          hint: 'Create a unique index with no WHERE clause on one or more columns of the materialized view.')
        end
      end
      matview_empty(name)
      @views[name] = view.merge(populated: !statement[:with_no_data])
      catalog_changed
      return Result.new if statement[:with_no_data]
      matview_fill(name)
      Result.new
    end

    def drop_matview(statement)
      names = (statement[:names] || [statement[:name]]).uniq
      names.each do |name|
        next if matview?(name)
        if relation_name_taken?(name)
          kind = if @views.key?(name) then :view
                 elsif @sequences.key?(name) then :sequence
                 else @tables.key?(name) ? :table : :index
                 end
          raise Error.new('42809', "\"#{name}\" is not a materialized view", hint: Views::DROP_HINTS[kind])
        end
        raise Error.new('42P01', "materialized view \"#{name}\" does not exist") unless statement[:if_exists]
      end
      names = names.select { |name| matview?(name) }
      return Result.new if names.empty?
      drop_dependent_views(names, statement[:cascade], except: names)
      names.each do |name|
        @views.delete(name)
        @tables.delete(name)
      end
      sweep_matview_tables
      catalog_changed
      Result.new
    end

    # ALTER MATERIALIZED VIEW … RENAME [COLUMN], and the same ALTER TABLE forms
    # on a materialized view: both halves are renamed together.
    def alter_matview(statement)
      name = statement[:name]
      unless matview?(name)
        raise Error.new('42809', "\"#{name}\" is not a materialized view") if relation_name_taken?(name) || introspection_relation?(name)
        return Result.new if statement[:if_exists]
        raise Error.new('42P01', "relation \"#{name}\" does not exist")
      end
      view = @views[name]
      schema = view_schema(view).map(&:dup)
      case statement[:action]
      when :rename
        new_name = statement[:new_name]
        raise Error.new('42939', 'reserved relation name') if new_name.start_with?('jed_')
        raise Error.new('42P07', 'relation already exists') if relation_name_taken?(new_name)
      when :rename_column
        index = schema.index { |column| column[:name] == statement[:column] }
        raise Error.new('42703', 'column does not exist') unless index
        raise Error.new('42701', 'column already exists') if schema.any? { |column| column[:name] == statement[:new_name] }
        schema[index][:name] = statement[:new_name]
        new_name = name
      else
        raise Error.new('0A000', 'this ALTER MATERIALIZED VIEW action is not supported')
      end
      @views.delete(name)
      begin
        result = alter_table(statement.merge(kind: :alter_table, if_exists: false))
      rescue StandardError
        @views[name] = view
        raise
      end
      @tables[new_name] = @tables.fetch(new_name).merge(matview: true)
      @views[new_name] = view.merge(name: new_name, schema: schema, columns: schema.map { |column| column[:name] })
      catalog_changed
      result
    end

    private

    def plain_view(name)
      view = bound_view(name)
      view unless view.nil? || view[:materialized]
    end

    def plain_view?(name) = !plain_view(name).nil?

    def matview?(name) = !!@views[name]&.dig(:materialized)

    def refuse_matview_write(name)
      return if @underway.matview_filling || !matview?(name)
      raise Error.new('42809', "cannot change materialized view \"#{name}\"")
    end

    def refuse_matview_target(statement)
      return if @views.empty?
      case statement[:kind]
      when :insert, :update, :delete, :merge then refuse_matview_write(statement[:table])
      end
    end

    # A dropped view entry takes its table half with it (CASCADE through the
    # plain-view dependency machinery deletes only the view entry).
    def sweep_matview_tables
      return unless @tables.any? { |name, table| table[:matview] && !matview?(name) }
      @tables = @tables.reject { |name, table| table[:matview] && !matview?(name) }
    end

    def matview_concurrent_key?(table)
      (table[:indexes] || []).any? do |index|
        next false unless index[:unique] && !index[:where]
        elements = index[:elements] || (index[:columns] || []).map { |column| { expr: { kind: :column, name: column } } }
        !elements.empty? && elements.all? { |element| element[:expr].is_a?(Hash) && element[:expr][:kind] == :column }
      end
    end

    def matview_empty(name)
      table = @tables.fetch(name)
      @tables[name] = table.merge(rows: [], rowids: [], next_rowid: 0)
    end

    # The fill runs the body as INSERT INTO the (empty) table half SELECT …,
    # so it is metered and constraint-checked like that statement (§3).
    def matview_fill(name)
      view = @views.fetch(name)
      previous = @underway.matview_filling
      @underway.matview_filling = true
      begin
        result = insert({ kind: :insert, table: name, query: view[:query] })
      ensure
        @underway.matview_filling = previous
      end
      result.rows_affected.to_i
    end

    # Reading an unpopulated materialized view is 55000, decided from the
    # statement as written: every relation it names, and every plain view body
    # those reach (§4). Plain EXPLAIN, CREATE VIEW and WITH NO DATA forms do
    # not read rows.
    def matview_populated_gate(statement)
      return if @views.empty? || @views.none? { |_, view| view[:materialized] && !view[:populated] }
      roots = case statement[:kind]
              when *UNPOPULATED_GATED then [statement]
              when :create_table then statement[:query] && !statement[:with_no_data] ? [statement[:query]] : []
              when :create_matview then statement[:with_no_data] ? [] : [statement[:query]]
              when :refresh_matview
                view = @views[statement[:name]]
                view&.dig(:materialized) && !statement[:with_no_data] ? [view[:query]] : []
              else []
              end
      return if roots.empty?
      found = []
      matview_unpopulated_references(roots, {}, found)
      return if found.empty?
      raise Error.new('55000', "materialized view \"#{found.min_by(&:b)}\" has not been populated", hint: 'Use the REFRESH MATERIALIZED VIEW command.')
    end

    def matview_unpopulated_references(node, seen, found)
      case node
      when Array then node.each { |child| matview_unpopulated_references(child, seen, found) }
      when Hash
        if node[:kind] == :table && node[:name].is_a?(String) && [nil, 'main'].include?(node[:database])
          name = node[:name]
          view = @views[name]
          if view && !seen[name]
            seen[name] = true
            if view[:materialized]
              found << name unless view[:populated]
            else
              matview_unpopulated_references(view[:query], seen, found)
            end
          end
        end
        node.each_value { |child| matview_unpopulated_references(child, seen, found) if child.is_a?(Hash) || child.is_a?(Array) }
      end
    end
  end

  Engine.prepend(MaterializedViews)
end
