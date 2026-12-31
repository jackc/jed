# frozen_string_literal: true

module JedNative
  # Views retain a bound, star-expanded query and its exact catalog dependencies.
  # Planning never executes that query; in particular CREATE VIEW cannot advance
  # a sequence or visit rows which might fail when the view is later read.
  module Views
    def dispatch(statement)
      validate_view_limits(statement)
      return alter_view(statement) if statement[:kind] == :alter_view
      if statement[:kind] == :drop_type
        drop_catalog_view_dependencies(:type_dependencies, statement[:names] || [statement[:name]], statement[:cascade])
      end
      super
    end

    def create_view(statement)
      name = statement[:name]
      raise Error.new('42939', 'reserved relation name') if name.start_with?('jed_')
      raise Error.new('42809', "\"#{name}\" is not a view") if statement[:replace] && matview?(name)
      old = plain_view(name)
      raise Error.new('42P07', 'persistent view cannot become temporary') if old && !old[:temporary] && statement[:temporary]
      return Result.new if statement[:if_not_exists] && relation_name_taken?(name)
      definition = statement[:definition]
      places = SourcePosition.part(definition, :tokens)
      query = parse_definition(definition, places: places)
      if statement[:recursive]
        seed = query[:kind] == :set_operation ? query[:left] : query
        raise Error.new('42P10', 'too many recursive view column names') if statement[:columns].length > view_query_columns(seed).length
        label = SQLRender.identifier(name)
        columns = statement[:columns].map { |column| SQLRender.identifier(column) }.join(' , ')
        definition = "with recursive #{label} ( #{columns} ) as ( #{definition} ) select #{columns} from #{label}"
        query, places = parse_definition(definition), nil
      end
      visit_view_nodes(query) do |node|
        raise Error.new('42P02', 'views cannot contain parameters') if node[:kind] == :param
        raise Error.new('0A000', 'views cannot contain data-modifying CTEs') if %i[insert update delete merge].include?(node[:kind])
      end
      begin
        frozen_query, definition, dependencies = freeze_view_definition(definition, places)
      rescue Error
        # Freezing finds the relations of every part first. The body's own order says which error is its own.
        resolve_view_body(query)
        raise
      end
      temporary = statement[:temporary] || old&.dig(:temporary) || dependencies.keys.any? { |dependency| (@tables[dependency] || @views[dependency])&.dig(:temporary) }
      schema = view_query_columns(frozen_query)
      resolve_view_body(query)
      options = validated_view_options(statement[:options] || {})
      statement = statement.merge(options: options)
      raise Error.new('22023', 'CHECK OPTION was specified twice') if options.key?('check_option') && statement[:check_option]
      check_option = statement[:check_option] || options['check_option']&.to_s&.downcase&.to_sym
      candidate = statement.merge(query: frozen_query)
      if check_option && (!updatable_view_shape?(candidate) || frozen_query[:columns].none? { |item| item[:expr][:kind] == :column })
        raise Error.new('0A000', 'CHECK OPTION requires an automatically updatable view')
      end
      names = statement[:columns] || []
      raise Error.new('42601', 'too many view column names') if names.length > schema.length
      schema = schema.each_with_index.map { |column, index| column.merge(name: names[index] || column[:name], type: Types.normalize(column[:type])) }
      raise Error.new('0A000', 'view must have at least one column') if schema.empty?
      raise Error.new('42701', 'duplicate view column') unless schema.map { |column| column[:name] }.uniq.length == schema.length
      frozen_query = verify_view_definition(definition, frozen_query)
      raise Error.new('42P16', 'view column has pseudo-type record') if schema.any? { |column| %w[record record[]].include?(column[:type]) }
      schema.each { |column| column[:type] = 'text' if column[:type] == 'unknown' }
      view = statement.except(:database).merge(query: frozen_query, definition: definition, columns: schema.map { |column| column[:name] }, schema: schema, temporary: temporary,
                             dependencies: dependencies, defaults: {}, check_option: check_option)
      view[:sequence_dependencies], view[:type_dependencies] = view_catalog_dependencies(frozen_query, schema)
      if (old = @views[name]) && statement[:replace]
        previous = view_schema(old)
        if schema.length < previous.length || previous.each_with_index.any? { |column, index| column[:name] != schema[index][:name] || column[:type] != schema[index][:type] || column[:type_mod] != schema[index][:type_mod] || column[:domain] != schema[index][:domain] || column[:collation] != schema[index][:collation] }
          raise Error.new('42P16', 'cannot change existing view columns')
        end
        if view_reaches?(dependencies.keys, name)
          raise Error.new('42P17', 'infinite recursion in view definition')
        end
        view[:defaults] = old[:defaults] || {}
      elsif relation_name_taken?(name)
        raise Error.new(statement[:replace] ? '42809' : '42P07', 'relation already exists')
      end
      bind_view_dependents(name) if old
      @views[name] = view
      revalidate_view_bindings(name) if old
      catalog_changed(view)
      Result.new
    end

    def insert(statement)
      refuse_matview_write(statement[:table])
      return super unless plain_view?(statement[:table])
      rewrite_view_mutation(statement, :insert) { |rewritten| super(rewritten) }
    end

    def update(statement)
      return super unless plain_view?(statement[:table])
      rewrite_view_mutation(statement, :update) { |rewritten| super(rewritten) }
    end

    def delete(statement)
      return super unless plain_view?(statement[:table])
      rewrite_view_mutation(statement, :delete) { |rewritten| super(rewritten) }
    end

    def compile(node, columns)
      if node[:kind] == :view_filter
        return Expression.new(kind: :view_filter, type: 'boolean', args: [compile_filter(node[:left], columns), compile_filter(node[:right], columns)])
      end
      super
    end

    def evaluate_view_filter(expression, row, group = nil)
      return false unless evaluate(expression.args.first, row, group) == true
      return evaluate(expression.args.last, row, group)
    end

    def table_columns(table, name = table[:name])
      super.each_with_index.map { |column, index| column.merge(type_mod: table[:columns][index][:type_mod], domain: table[:columns][index][:domain]) }
    end

    DROP_HINTS = {
      matview: 'Use DROP MATERIALIZED VIEW to remove a materialized view.', view: 'Use DROP VIEW to remove a view.',
      index: 'Use DROP INDEX to remove an index.', sequence: 'Use DROP SEQUENCE to remove a sequence.',
      table: 'Use DROP TABLE to remove a table.'
    }.freeze

    def drop_view(statement)
      names = (statement[:names] || [statement[:name]]).uniq
      names.each do |name|
        if !plain_view?(name) && relation_name_taken?(name)
          raise Error.new('42809', "\"#{name}\" is not a view", hint: (DROP_HINTS[:matview] if matview?(name)))
        end
        raise Error.new('42P01', 'view does not exist') unless plain_view?(name) || statement[:if_exists]
      end
      drop_dependent_views(names, statement[:cascade], except: names)
      names.each do |name|
        dropped = @views.delete(name)
        catalog_changed(dropped) if dropped
      end
      Result.new
    end

    def drop_table(statement)
      names = (statement[:names] || [statement[:name]]).uniq
      # Every name is looked up before anything that depends on one of them.
      names.each do |name|
        raise Error.new('42809', "\"#{name}\" is not a table", hint: (DROP_HINTS[:matview] if matview?(name))) if @views.key?(name)
        next if @tables.key?(name)
        raise Error.new('42809', 'relation is not a table') if relation_exists?(name)
        raise Error.new('42P01', "relation #{name} does not exist") unless statement[:if_exists]
      end
      owned = @sequences.select { |_, sequence| sequence[:owned_by] && names.include?(sequence[:owned_by].first) }.keys
      drop_catalog_view_dependencies(:sequence_dependencies, owned, statement[:cascade])
      drop_dependent_views(names, statement[:cascade])
      super
    end

    def drop_sequence(statement)
      drop_sequence_preflight(statement)
      drop_catalog_view_dependencies(:sequence_dependencies, statement[:names] || [statement[:name]], statement[:cascade])
      super
    end

    def alter_sequence(statement)
      result = super
      if statement[:action] == :rename
        @views.transform_values! do |view|
          next view unless (view[:sequence_dependencies] || view_catalog_dependencies(view[:query], view_schema(view)).first).include?(statement[:name])
          rewritten_view(view, rename_sequence_text(view[:definition], statement[:name], statement[:new_name]))
            .merge(sequence_dependencies: (view[:sequence_dependencies] || []).map { |name| name == statement[:name] ? statement[:new_name] : name })
        end
      end
      result
    end

    def alter_table(statement)
      if matview?(statement[:name])
        return alter_matview(statement) if %i[rename rename_column].include?(statement[:action])
        raise Error.new('42809', "\"#{statement[:name]}\" is a materialized view", detail: 'This operation is not supported for materialized views.')
      end
      return alter_view(statement) if @views.key?(statement[:name])
      bind_view_dependents(statement[:name])
      original_columns = @tables[statement[:name]]&.dig(:columns)&.map { |column| column[:name] } || []
      result = super
      revalidate_view_bindings(statement[:name]) if (statement[:actions] || []).any? { |action| action[:kind] == :add_column }
      (statement[:actions] || []).each do |action|
        next unless action[:kind] == :drop_column
        ordinal = original_columns.index(action[:column])
        next unless ordinal
        @views.transform_values! do |view|
          next view unless view_dependencies(view).key?(statement[:name])
          sources = view_sources(view[:definition], statement[:name])
          rewritten_view(view, DefinitionText.drop_column_alias(view[:definition], sources, ordinal))
        end
        original_columns.delete_at(ordinal)
      end
      if statement[:action] == :rename
        rewrite_view_relation(statement[:name], statement[:new_name])
      elsif statement[:action] == :rename_column
        rewrite_view_column(statement[:name], statement[:column], statement[:new_name])
      end
      result
    end

    # The views reading a column or a sequence that an ALTER TABLE action drops (views.md §6.1, §6.2).
    def release_view_dependents(table, action)
      return unless %i[drop_column drop_identity].include?(action[:kind])
      ordinal = table[:columns].index { |column| column[:name] == action[:column] }
      owned = @sequences.select { |_, sequence| sequence[:owned_by] == [table[:name], ordinal] }.keys
      drop_catalog_view_dependencies(:sequence_dependencies, owned, action[:cascade])
      return unless action[:kind] == :drop_column
      dependents = column_views(table[:name], action[:column])
      return if dependents.empty?
      raise Error.new('2BP01', 'view depends on column') unless action[:cascade]
      drop_dependent_views(dependents, true, except: dependents)
      dependents.each { |name| @views.delete(name) }
    end

    # Read after every action, so that a view which a CASCADE drops does not count (views.md §6.1).
    def validate_view_column_types(table, columns)
      raise Error.new('0A000', 'view depends on column type') if columns.any? { |column| !column_views(table[:name], column).empty? }
    end

    def column_views(table, column)
      @views.select { |_, view| (view_dependencies(view)[table] || []).include?(column) }.keys
    end

    # Validated and folded as a table column's (views.md §16.1).
    def set_view_default(view, column, node)
      target = { name: column[:name], type: Types.normalize(column[:type]), domain: column[:domain] }
      record_default(target, node)
      if target[:default] && literal_default?(node) && !expression_default?(target)
        expression = compile(node, [])
        value = assign(evaluate(expression, []), target.merge(nullable: true), expression)
        target[:default] = value.nil? ? nil : { kind: :literal, type: target[:type], value: value }
      end
      if target[:default]
        view[:defaults][column[:name]] = target[:default]
      else
        view[:defaults].delete(column[:name])
      end
    end

    def alter_view(statement)
      name = statement[:name]
      unless (view = plain_view(name))
        raise Error.new('42809', 'relation is not a view') if relation_name_taken?(name)
        return Result.new if statement[:if_exists]
        raise Error.new('42P01', 'view does not exist')
      end
      bind_view_dependents(name)
      view = view.merge(schema: view_schema(view).map(&:dup), columns: view_schema(view).map { |column| column[:name] }, defaults: (view[:defaults] || {}).dup)
      case statement[:action]
      when :rename
        raise Error.new('42939', 'reserved relation name') if statement[:new_name].start_with?('jed_')
        raise Error.new('42P07', 'relation already exists') if relation_name_taken?(statement[:new_name])
        @views.each_value do |dependent|
          next unless view_dependencies(dependent).key?(name)
          visit_view_nodes(dependent[:query]) do |node|
            if (node[:with] || []).any? { |cte| cte[:name] == statement[:new_name] }
              raise Error.new('0A000', 'renamed view would be captured by a CTE')
            end
          end
        end
        @views.delete(name)
        view[:name] = statement[:new_name]
        @views[view[:name]] = view
        rewrite_view_relation(name, view[:name])
      when :rename_column
        index = view[:columns].index(statement[:column])
        raise Error.new('42703', 'view column does not exist') unless index
        raise Error.new('42701', 'view column already exists') if view[:columns].include?(statement[:new_name])
        view[:columns][index] = statement[:new_name]
        view[:schema][index][:name] = statement[:new_name]
        if view[:defaults].key?(statement[:column])
          view[:defaults][statement[:new_name]] = view[:defaults].delete(statement[:column])
        end
        @views[name] = view
        rewrite_view_column(name, statement[:column], statement[:new_name])
      else
        (statement[:actions] || []).each do |action|
          raise Error.new('42809', 'operation is not supported on a view') unless %i[set_default drop_default set_options reset_options].include?(action[:kind])
          column = view[:schema].find { |item| item[:name] == action[:column] }
          if %i[set_default drop_default].include?(action[:kind])
            raise Error.new('42703', 'view column does not exist') unless column
            if action[:kind] == :set_default
              set_view_default(view, column, action[:expr])
            else
              view[:defaults].delete(column[:name])
            end
          elsif action[:kind] == :set_options
            options = validated_view_options(action[:options])
            view[:options] = (view[:options] || {}).merge(options)
            if options.key?('check_option')
              raise Error.new('0A000', 'CHECK OPTION requires an updatable view') unless updatable_view_shape?(view)
              view[:check_option] = options['check_option'].to_s.downcase.to_sym
            end
          else
            view[:options] = (view[:options] || {}).reject { |key, _| action[:options].include?(key) }
            view[:check_option] = nil if action[:options].include?('check_option')
          end
        end
        @views[name] = view
      end
      catalog_changed(view)
      Result.new
    end

    private

    def validate_view_limits(statement)
      return if @views.empty?
      query = statement[:kind] == :create_view ? statement[:query] : statement
      base = query[:native_query_base]&.value || 0
      enclosing = statement[:kind] == :create_view ? 1 : 0
      cache = {}
      view_references(query).each do |source|
        depth, count = view_expansion_metrics(source[:name], cache, [])
        reference = (source[:native_ref_depth]&.value || 1) - base
        raise Error.new('54001', 'view expansion exceeds nesting depth') if enclosing + reference + depth > Parser::MAX_EXPR_DEPTH
        raise Error.new('54001', 'view expands to more than 1024 definitions') if count > 1024
      end
    end

    def view_expansion_metrics(name, cache, active)
      return cache[name] if cache.key?(name)
      raise Error.new('42P17', 'recursive view definition') if active.include?(name)
      query = bound_view(name)[:query]
      depth, count = [query[:native_depth]&.value || 1, 1].max, 1
      base = query[:native_query_base]&.value || 0
      view_references(query).each do |source|
        child_depth, child_count = view_expansion_metrics(source[:name], cache, active + [name])
        depth = [depth, (source[:native_ref_depth]&.value || 1) - base + child_depth].max
        count = [1025, count + child_count].min
      end
      cache[name] = [depth, count]
    end

    def view_references(node) = relation_references(node).select { |source| plain_view?(source[:name]) }

    # The FROM items that name a catalog relation, not a CTE.
    def relation_references(node, ctes = {}, result = [])
      case node
      when Array then node.each { |child| relation_references(child, ctes, result) }
      when Hash
        if node[:kind] == :table
          result << node if !ctes[node[:name]] && [nil, 'main', 'temp'].include?(node[:database])
        elsif node[:with]
          scope = ctes.dup
          node[:with].each do |cte|
            scope[cte[:name]] = true if node[:recursive]
            relation_references(cte[:query], scope, result)
            scope[cte[:name]] = true
          end
          node.each { |key, value| relation_references(value, scope, result) unless key == :with }
        else
          node.each_value { |value| relation_references(value, ctes, result) }
        end
      end
      result
    end

    def rewrite_view_mutation(statement, operation)
      view = bound_view(statement[:table])
      plan = view_write_plan(view, operation)
      label = statement[:alias] || statement[:table]
      aliases = { old: 'old', new: 'new' }.merge(statement[:returning_aliases] || {})
      qualifiers = [label, *aliases.values, 'excluded']
      rewritten = statement.merge(table: plan[:table], alias: label)
      if operation == :insert
        insert_defaults = plan[:defaults].merge(view[:defaults] || {})
        names = statement[:columns] || view_schema(view).map { |column| column[:name] }
        raise Error.new('42701', 'duplicate target column') unless names.uniq.length == names.length
        places = SourcePosition.part(names, :names) || []
        rewritten[:columns] = names.zip(places).map { |name, position| writable_view_column(plan, name, position) }
        if statement[:default_values]
          rewritten[:columns] = nil
          if !insert_defaults.empty?
            names = insert_defaults.keys
            rewritten[:columns] = names.map { |name| writable_view_column(plan, name) }
            rewritten[:rows] = [names.map { |name| insert_defaults[name] }]
            rewritten[:default_values] = false
          end
        elsif statement[:rows]
          extra = insert_defaults.keys - names
          rewritten[:columns] += extra.map { |name| writable_view_column(plan, name) }
          rewritten[:rows] = statement[:rows].map do |row|
            raise Error.new('42601', 'INSERT column count mismatch') unless row.length == names.length
            row.each_with_index.map { |node, index| node[:kind] == :default && insert_defaults.key?(names[index]) ? insert_defaults[names[index]] : node } + extra.map { |name| insert_defaults[name] }
          end
        elsif statement[:query]
          extra = insert_defaults.keys - names
          unless extra.empty?
            rewritten[:columns] += extra.map { |name| writable_view_column(plan, name) }
            rewritten[:query] = { kind: :view_source, query: statement[:query], defaults: extra.to_h { |name| [name, insert_defaults[name]] } }
          end
        end
        if statement[:on_conflict]
          conflict = statement[:on_conflict].dup
          raise Error.new('42704', 'views have no named constraints') if conflict[:constraint]
          if conflict[:elements]
            conflict[:elements] = conflict[:elements].map do |node|
              resolve_conflict_element(node, view_schema(view))
              rewrite_view_value(node, plan[:columns], qualifiers, nil).merge(node.slice(:opclass, :direction, :nulls))
            end
            conflict[:columns] = conflict[:elements].map { |node| node[:name] }
          end
          conflict[:assignments] = rewrite_view_assignments(conflict[:assignments] || [], view, plan, qualifiers, label)
          conflict[:where] = rewrite_view_value(conflict[:where], plan[:columns], qualifiers, label)
          conflict[:predicate] = rewrite_view_value(conflict[:predicate], plan[:columns], qualifiers, nil)
          rewritten[:on_conflict] = conflict
        end
      elsif operation == :update
        rewritten[:assignments] = rewrite_view_assignments(statement[:assignments], view, plan, qualifiers, label)
      end
      if operation != :insert
        own_where = rewrite_view_value(statement[:where], plan[:columns], qualifiers, label)
        rewritten[:where] = conjunction(relabel_view_targets(plan[:predicate], label), own_where)
      end
      if statement[:returning]
        projections = statement[:returning].flat_map do |item|
          node = item[:expr]
          if node[:kind] == :star
            if node[:table] && !qualifiers.include?(node[:table])
              raise Error.new('42P01', 'unknown RETURNING relation')
            end
            view_schema(view).map { |column| { expr: { kind: :column, name: column[:name], table: node[:table] }, alias: column[:name] } }
          else
            [item.merge(alias: item[:alias] || expression_name(node))]
          end
        end
        versions = view_version_columns(statement, view, plan, aliases)
        rewritten[:returning] = projections.map do |item|
          item.merge(expr: rewrite_view_value(item[:expr], plan[:columns], qualifiers, label, versions: versions))
        end
      end
      previous_checks, previous_visibility = @underway.view_write_checks, @underway.view_conflict_visibility
      @underway.view_write_checks =
        if operation != :delete
          plan[:checks].map { |name, node| [name, compile_source_order_filter(relabel_view_targets(node, label), table_columns(table(plan[:table]), label))] }
        end
      @underway.view_conflict_visibility =
        if operation == :insert && statement.dig(:on_conflict, :action) == :update
          plan[:visibility].map { |name, node| [name, compile_source_order_filter(relabel_view_targets(node, label), table_columns(table(plan[:table]), label))] }
        end
      yield rewritten, @underway.view_write_checks, @underway.view_conflict_visibility
    ensure
      @underway.view_write_checks, @underway.view_conflict_visibility = previous_checks, previous_visibility
    end

    # Whether a view of the chain that a write through `name` goes through has a subquery in its WHERE.
    def view_subquery?(name)
      seen = [] # a recursive view reads a query of its own name
      while !seen.include?(name) && (view = bound_view(name))
        return true if host_subquery?(view[:query][:where])
        seen << name
        name = view[:query][:from]&.first&.[](:name)
      end
      false
    end

    # views.md §15.7: the existing row a DO UPDATE through a view would update must be visible
    # through every view of the chain, nearest the table first.
    def validate_view_conflict_visibility(row)
      (@plan_run&.write&.view_visibility || @underway.view_conflict_visibility || []).each do |name, predicate|
        next if evaluate(predicate, row) == true
        raise Error.new('55000', %(conflicting row is not visible through view "#{name}"))
      end
    end

    def validate_view_candidate(_table, row)
      (@plan_run&.write&.view_checks || @underway.view_write_checks || []).each do |name, predicate|
        next if evaluate(predicate, row) == true
        raise Error.new('44000', %(new row violates check option for view "#{name}"))
      end
    end

    def view_write_plan(view, operation, seen = [])
      raise Error.new('42P17', 'recursive view is not updatable') if seen.include?(view[:name])
      raise Error.new('55000', 'view is not automatically updatable') unless updatable_view_shape?(view)
      query = view[:query]
      source = query[:from].first
      raise Error.new('55000', 'view is not automatically updatable') if matview?(source[:name])
      if (inner = bound_view(source[:name]))
        child = view_write_plan(inner, operation, seen + [view[:name]])
        input_names = view_schema(inner).map { |column| column[:name] }
      else
        raise Error.new('55000', 'catalog view is not updatable') if introspection_relation?(source[:name])
        base = table(source[:name])
        input_names = base[:columns].map { |column| column[:name] }
        child = { table: source[:name], columns: input_names.to_h { |name| [name, { kind: :column, name: name, view_target: true }] },
                  writable: input_names.to_h { |name| [name, name] }, predicate: nil, checks: [], visibility: [], defaults: {} }
      end
      aliases = source[:columns] || []
      input_map = input_names.each_with_index.to_h { |name, index| [aliases[index] || name, child[:columns][name]] }
      input_writable = input_names.each_with_index.to_h { |name, index| [aliases[index] || name, child[:writable][name]] }
      input_defaults = input_names.each_with_index.to_h do |name, index|
        [aliases[index] || name, inner && inner[:defaults]&.[](name) || child[:defaults][name]]
      end
      label = source[:alias] || source[:name]
      columns, writable, defaults = {}, {}, {}
      view_schema(view).each_with_index do |column, index|
        expression = query[:columns][index][:expr]
        columns[column[:name]] = rewrite_view_value(expression, input_map, [label], nil)
        if expression[:kind] == :column && (!expression[:table] || expression[:table] == label)
          writable[column[:name]] = input_writable[expression[:name]] if input_writable[expression[:name]]
          inherited = input_defaults[expression[:name]]
          defaults[column[:name]] = inherited if inherited
        end
      end
      raise Error.new('55000', 'view has no updatable columns') if operation != :delete && writable.empty?
      predicate = rewrite_view_value(query[:where], input_map, [label], nil)
      own = predicate ? [[view[:name], predicate]] : []
      visibility = child[:visibility] + own
      # views.md §15.6: CASCADED checks every view below, LOCAL those with their own option.
      checks = case view[:check_option]
               when nil then child[:checks]
               when :local then child[:checks] + own
               else visibility
               end
      { table: child[:table], columns: columns, writable: writable,
        predicate: conjunction(child[:predicate], predicate), checks: checks, visibility: visibility, defaults: defaults }
    end

    def writable_view_column(plan, name, position = nil)
      raise Error.new('42703', "unknown view column #{name}", position: position) unless plan[:columns].key?(name)
      plan[:writable][name] || raise(Error.new('0A000', "view column #{name} is not updatable"))
    end

    def rewrite_view_assignments(assignments, view, plan, qualifiers, label)
      assignments.map do |assignment|
        name = assignment[:column]
        target = writable_view_column(plan, name, SourcePosition.of(assignment))
        node = assignment[:expr]
        if node[:kind] == :default
          node = view[:defaults]&.[](name) || { kind: :literal, type: 'unknown', value: nil }
        else
          node = rewrite_view_value(node, plan[:columns], qualifiers, label)
        end
        SourcePosition.keep(assignment, assignment.merge(column: target, expr: node))
      end
    end

    # versions maps a RETURNING qualifier to the view's columns in that row version.
    def rewrite_view_value(value, mapping, qualifiers, current_label, local_names = [], versions: {})
      case value
      when Array then value.map { |child| rewrite_view_value(child, mapping, qualifiers, current_label, local_names, versions: versions) }
      when Hash
        if value[:kind] == :column
          qualifier = value[:table]
          return value if qualifier ? !qualifiers.include?(qualifier) : local_names.include?(value[:name])
          replacement = versions.fetch(qualifier, mapping)[value[:name]]
          raise Error.new('42703', "unknown view column #{value[:name]}", position: SourcePosition.of(value), reference: true) unless replacement
          if replacement[:kind] == :unreadable_version
            raise Error.new('0A000', "cannot read virtual generated column \"#{value[:name]}\" of a relation an outer join may NULL-extend")
          end
          replacement = Marshal.load(Marshal.dump(replacement))
          version = current_label ? qualifier || current_label : qualifier
          visit_view_nodes(replacement) { |node| node[:table] = version if node[:kind] == :column && node[:view_target] }
          SourcePosition.keep(value, replacement)
        elsif %i[select values set_operation].include?(value[:kind])
          sources = (value[:from] || []) + (value[:joins] || []).map { |join| join[:relation] }
          analyzer = ParameterBindings.new(self, value)
          local_columns = sources.flat_map { |source| analyzer.relation_columns(source) }
          local_qualifiers = sources.map { |source| source[:alias] || source[:name] }
          active_qualifiers = qualifiers - local_qualifiers
          SourcePosition.rebuild(value) do |child|
            rewrite_view_value(child, mapping, active_qualifiers, current_label, local_names + local_columns.map { |column| column[:name] }, versions: versions)
          end
        else
          SourcePosition.rebuild(value) { |child| rewrite_view_value(child, mapping, qualifiers, current_label, local_names, versions: versions) }
        end
      else value
      end
    end

    def conjunction(left, right)
      return left || right unless left && right
      { kind: :binary, op: 'and', left: left, right: right }
    end

    def relabel_view_targets(value, label)
      return nil unless value
      copy = Marshal.load(Marshal.dump(value))
      visit_view_nodes(copy) { |node| node[:table] = label if node[:kind] == :column && node[:view_target] }
      copy
    end

    def relation_name_taken?(name)
      @tables.key?(name) || @views.key?(name) || @sequences.key?(name) || @tables.values.any? { |table| (table[:indexes] || []).any? { |index| index[:name] == name } }
    end

    def view_schema(view)
      return view[:schema] if view[:schema]
      view_query_columns(view[:query]).each_with_index.map do |column, index|
        column.merge(name: view[:columns]&.at(index) || column[:name],
                     type: column[:type] == 'unknown' ? 'text' : column[:type])
      end
    end

    # A view's column types are not catalog facts (views.md §3): its body resolves again when a
    # routine it may call changes, and so do the bodies that read it.
    def retype_views
      loop do
        @kept.query_shape_cache&.clear
        changed = @views.select do |_, view|
          next if view[:materialized] || view[:schema].nil? || opaque_definition?(view[:query])
          types = view_query_columns(view[:query]).map { |column| column[:type] == 'unknown' ? 'text' : Types.normalize(column[:type]) }
          types != view[:schema].map { |column| column[:type] }
        end
        return if changed.empty?
        changed.each { |name, view| @views[name] = view.merge(schema: view_schema(view.except(:schema))) }
      end
    end

    def view_query_columns(query, ctes = {}, outer = [])
      analyzer = ParameterBindings.new(self, query)
      analyzer.instance_variable_set(:@ctes, ctes)
      columns = analyzer.query_columns(query, outer)
      if query[:kind] == :select && !query[:with]
        sources = (query[:from] || []) + (query[:joins] || []).map { |join| join[:relation] }
        scope = sources.flat_map { |source| analyzer.relation_columns(source, outer) }
        (query[:columns] || []).each_with_index do |item, index|
          expression = item[:expr]
          modifier = case expression[:kind]
                     when :cast then expression[:type_mod]
                     when :column
                       scope.find { |column| column[:name] == expression[:name] && (!expression[:table] || column[:table] == expression[:table]) }&.dig(:type_mod)
                     end
          columns[index] = columns[index].merge(type_mod: modifier) if columns[index]
        end
      end
      columns
    end

    def view_dependencies(view)
      return view[:dependencies] if view[:dependencies]
      dependencies = {}
      freeze_view_query(view[:query], {}, [], dependencies)
      dependencies
    end

    def view_catalog_dependencies(query, schema)
      sequences, types = [], []
      add_type = lambda do |type|
        base = Types.base(type).delete_suffix('[]')
        if (@types.key?(base) || user_type_name?(base)) && !types.include?(base)
          types << base
          (@types[base] || []).each { |field| add_type.call(field[:type]) }
        end
      end
      schema.each { |column| add_type.call(column[:type]) }
      visit_view_nodes(query) do |node|
        add_type.call(node[:type]) if node[:kind] == :cast || node[:type] && node[:name]
        Array(node[:definitions]).each { |definition| add_type.call(definition[:type]) } if node[:kind] == :function
        if node[:kind] == :call && names_sequence?(node)
          name = sequence_name(node[:args].first[:value])
          sequences << name unless sequences.include?(name)
        end
      end
      [sequences, types]
    end

    def drop_catalog_view_dependencies(key, names, cascade)
      dependents = @views.select do |_, view|
        refs = view[key] || view_catalog_dependencies(view[:query], view_schema(view))[key == :sequence_dependencies ? 0 : 1]
        (refs & names).any?
      end.keys
      return if dependents.empty?
      raise Error.new('2BP01', "cannot drop #{names.first} because view #{dependents.first} depends on it", hint: DependentObjects::CASCADE_HINT) unless cascade
      drop_dependent_views(dependents, true, except: dependents)
      dependents.each { |name| @views.delete(name) }
    end

    def freeze_view_query(query, ctes, outer, dependencies)
      query = query.dup
      ctes = ctes.dup
      if query[:with]
        frozen = {}.compare_by_identity
        cte_planning_order(query).each do |cte|
          body = cte[:query]
          additions = []
          if query[:recursive] && body[:kind] == :set_operation
            seed = view_query_columns(body[:left], ctes, outer)
            seed = seed.each_with_index.map { |column, index| column.merge(name: cte[:columns]&.at(index) || column[:name]) }
            additions = cte_search_cycle_columns(cte, seed)
            ctes[cte[:name]] = seed + additions.map { |column| column.merge(star_hidden: true) }
          end
          frozen_body = freeze_view_query(body, ctes, outer, dependencies)
          ctes[cte[:name]] = view_query_columns(frozen_body, ctes, outer).each_with_index.map do |column, index|
            column.merge(name: cte[:columns]&.at(index) || column[:name])
          end + additions
          frozen[cte] = cte.merge(query: frozen_body)
        end
        query[:with] = query[:with].map { |cte| frozen.fetch(cte) }
      end
      case query[:kind]
      when :select
        scope = []
        visible = ->(source, siblings) { source[:lateral] || %i[function join_group].include?(source[:kind]) ? siblings + outer : outer }
        joins = (query[:joins] || []).dup
        query[:from] = (query[:from] || []).each_with_index.map do |source, item|
          frozen_source, component = freeze_view_source(source, ctes, visible.call(source, scope), dependencies)
          joins.each_index.select { |index| (joins[index][:from_index] || 0) == item }.each do |index|
            join = joins[index]
            joined, columns = freeze_view_source(join[:relation], ctes, visible.call(join[:relation], component + scope), dependencies)
            merged = join[:natural] ? [component, columns].map { |side| side.reject { |column| column[:qualified_only] }.map { |column| column[:name] } }.reduce(:&) : join[:using] || []
            component = query_join_columns(component, columns, join)
            component.each { |column| record_view_dependency(column, dependencies) if merged.include?(column[:name]) }
            joins[index] = join.merge(relation: joined, on: freeze_view_expression(join[:on], ctes, component + outer, dependencies))
          end
          scope.concat(component)
          frozen_source
        end
        query[:joins] = joins
        query[:columns] = query[:columns].flat_map do |item|
          relation = RelationFields.label(item[:expr], scope + outer) if item[:expr][:kind] == :field_star
          item = item.merge(expr: { kind: :star, table: relation, span: item[:expr][:span] }) if relation
          if item[:expr][:kind] == :star
            # A star may name a relation of an enclosing query.
            columns = item[:expr][:table] && scope.none? { |column| column[:table] == item[:expr][:table] } ? outer : scope
            visible = columns.select { |column| item[:expr][:table] ? column[:table] == item[:expr][:table] : !column[:qualified_only] }
            query[:ambiguous_star] = true if visible.group_by { |column| [column[:table], column[:name]] }.any? { |_, fields| fields.length > 1 }
            expanded_items = expand_stars([item], columns).map do |expanded|
              expanded.merge(expr: expanded[:expr].except(:native_ordinal))
            end
            @underway.view_stars[item[:expr][:span]] = expanded_items.map { |expanded| expanded[:expr] } if @underway.view_stars && item[:expr][:span]
            expanded_items
          else
            [item]
          end
        end
        query.each do |key, value|
          next if %i[from joins with].include?(key)
          query[key] = freeze_view_expression(value, ctes, scope + outer, dependencies)
        end
      when :set_operation
        query[:left] = freeze_view_query(query[:left], ctes, outer, dependencies)
        query[:right] = freeze_view_query(query[:right], ctes, outer, dependencies)
      when :values
        query[:rows] = freeze_view_expression(query[:rows], ctes, outer, dependencies)
      end
      query
    end

    def freeze_view_source(source, ctes, outer, dependencies)
      label = source[:alias] || source[:name]
      columns = case source[:kind]
                when :table
                  if !source[:database] && ctes.key?(source[:name])
                    ctes[source[:name]]
                  elsif (view = @views[source[:name]])
                    source = source.merge(view_bound_relation: true)
                    dependencies[source[:name]] ||= []
                    view_schema(view).map { |column| column.merge(view_relation: source[:name], view_column: column[:name]) }
                  elsif (catalog = introspection_columns(source[:name], source[:database]))
                    catalog
                  else
                    source = source.merge(view_bound_relation: true)
                    table = table(source[:name])
                    dependencies[source[:name]] ||= []
                    table_columns(table).map { |column| column.merge(view_relation: source[:name], view_column: column[:name]) }
                  end
                when :subquery
                  query = freeze_view_query(source[:query], ctes, outer, dependencies)
                  source = source.merge(query: query)
                  view_query_columns(query, ctes, outer)
                when :join_group
                  inner = { kind: :select, columns: [{ expr: { kind: :star } }], from: source[:from], joins: source[:joins] }
                  frozen = freeze_view_query(inner, ctes, outer, dependencies)
                  source = source.merge(from: frozen[:from], joins: frozen[:joins])
                  view_query_columns(frozen, ctes, outer)
                else
                  source = freeze_view_expression(source, ctes, outer, dependencies)
                  analyzer = ParameterBindings.new(self, source)
                  analyzer.instance_variable_set(:@ctes, ctes)
                  analyzer.relation_columns(source, outer)
                end
      names = source[:columns] || []
      raise Error.new('42601', 'too many relation column aliases') if names.length > columns.length
      [source, columns.each_with_index.map { |column, index| column.merge(table: RelationFields.qualifier(source, column), name: names[index] || column[:name]) }]
    end

    def freeze_view_expression(value, ctes, scope, dependencies)
      case value
      when Array then value.map { |item| freeze_view_expression(item, ctes, scope, dependencies) }
      when Hash
        return freeze_view_query(value, ctes, scope, dependencies) if %i[select values set_operation].include?(value[:kind])
        relation = RelationFields.label(value, scope) if value[:kind] == :field
        value = RelationFields.column(value, relation) if relation
        if value[:kind] == :column
          matches = scope.select { |column| column[:name] == value[:name] && (value[:table] ? column[:table] == value[:table] : !column[:qualified_only]) }
          value = value.merge(view_binding: matches.map { |column| [column[:view_relation], column[:view_column], column[:table]] })
          matches.each { |column| record_view_dependency(column, dependencies) }
        elsif value[:kind] == :call && names_sequence?(value)
          name = sequence_name(value[:args].first[:value])
          raise Error.new('42P01', 'sequence does not exist') unless @sequences.key?(name)
        end
        SourcePosition.rebuild(value) { |child| freeze_view_expression(child, ctes, scope, dependencies) }
      else value
      end
    end

    def names_sequence?(call)
      name = call[:args]&.first
      %w[nextval currval setval].include?(call[:name]) && name && name[:kind] == :literal && name[:value].is_a?(String)
    end

    def record_view_dependency(column, dependencies)
      return unless column[:view_relation]
      names = (dependencies[column[:view_relation]] ||= [])
      names << column[:view_column] unless names.include?(column[:view_column])
    end

    def revalidate_view_bindings(relation)
      @views.each do |name, view|
        next if name == relation || !view_dependencies(view).key?(relation)
        before = []
        visit_view_nodes(view[:query]) { |node| before << node[:view_binding] if node[:kind] == :column }
        next if before.all?(&:nil?)
        begin
          rebound = freeze_view_query(view[:query], {}, [], {})
          after = []
          visit_view_nodes(rebound) { |node| after << node[:view_binding] if node[:kind] == :column }
          raise Error.new('0A000', 'schema change would alter a view binding') unless before == after
          view_query_columns(rebound)
        rescue Error
          raise Error.new('0A000', 'schema change would alter a view binding')
        end
      end
    end

    def visit_view_nodes(value, &block)
      case value
      when Array then value.each { |child| visit_view_nodes(child, &block) }
      when Hash
        yield value
        value.each_value { |child| visit_view_nodes(child, &block) }
      end
    end

    # The options with each boolean one read as PostgreSQL reads a boolean: any unique prefix.
    def validated_view_options(options)
      options.to_h do |key, value|
        if key.to_s == 'check_option'
          raise Error.new('22023', 'invalid CHECK OPTION') unless %w[local cascaded].include?(value.to_s.downcase)
          [key, value]
        else
          raise Error.new('22023', 'unknown view option') unless %w[security_barrier security_invoker].include?(key.to_s)
          text = value.to_s.downcase
          choices = %w[true false yes no on off 1 0].select { |choice| choice.start_with?(text) }
          raise Error.new('22023', 'view option requires boolean') if text.empty? || choices.length != 1
          [key, %w[true yes on 1].include?(choices.first)]
        end
      end
    end

    def view_reaches?(names, target, seen = {})
      names.any? do |name|
        next true if name == target
        next false unless @views[name] && !seen[name]
        seen[name] = true
        view_reaches?(view_dependencies(@views[name]).keys, target, seen)
      end
    end

    def drop_dependent_views(names, cascade, except: [])
      remaining = @views.keys - except
      loop do
        found = remaining.select { |name| (view_dependencies(@views[name]).keys & names).any? }
        break if found.empty?
        raise Error.new('2BP01', 'view depends on relation') unless cascade
        found.each { |name| @views.delete(name) }
        remaining -= found
        names += found
      end
    end

    # A rename of something a view reads edits the view's stored text (views.md §7).
    def rewrite_view_relation(old_name, new_name)
      @views.transform_values! do |view|
        next view unless view_dependencies(view).key?(old_name)
        dependencies = view_dependencies(view).dup
        dependencies[new_name] = dependencies.delete(old_name)
        sources = view_sources(view[:definition], old_name)
        rewritten_view(view, DefinitionText.rename_relation(view[:definition], sources, old_name, new_name))
          .merge(dependencies: dependencies)
      end
    end

    def rewrite_view_column(relation, old_name, new_name)
      columns = (@tables[relation] ? @tables[relation][:columns] : view_schema(@views[relation])).map { |column| column[:name] }
      exposed = columns.first(columns.index(new_name)) << old_name
      @views.transform_values! do |view|
        next view unless view_dependencies(view).key?(relation)
        dependencies = view_dependencies(view).transform_values(&:dup)
        dependencies[relation].map! { |name| name == old_name ? new_name : name }
        sources = view_sources(view[:definition], relation)
        rewritten_view(view, DefinitionText.alias_columns(view[:definition], sources, relation, exposed))
          .merge(dependencies: dependencies)
      end
    end

    def rewritten_view(view, definition)
      view.merge(definition: definition, query: parse_definition(definition), unbound: true)
    end

    # Each FROM item of a definition that binds the relation, with its tokens'
    # positions. A CTE of the same name binds first.
    def view_sources(definition, relation)
      relation_references(parse_definition(definition, positions: true)).select { |source| source[:name] == relation }
    end

    def parse_definition(text, positions: false, places: nil) = Parser.new(text, positions: positions, places: places).parse.first

    # The bound query of a new view, its text with each `*` written out, and the
    # relations it reads.
    def freeze_view_definition(text, places = nil)
      @underway.view_stars = {}
      dependencies = {}
      query = freeze_view_query(parse_definition(text, positions: true, places: places), {}, [], dependencies)
      [query, DefinitionText.expand_stars(text, @underway.view_stars), dependencies]
    ensure
      @underway.view_stars = nil
    end

    # A view that no query could read is refused as it is created.
    def resolve_view_body(query)
      uncharged { QueryPlanner.new(self, []).plan(query) }
    end

    # The query of the text a view stores, which must give the columns the
    # written one gave (views.md §5).
    def verify_view_definition(text, written)
      ambiguous = false
      visit_view_nodes(written) { |node| ambiguous ||= node[:ambiguous_star] }
      unless ambiguous
        query = freeze_view_query(parse_definition(text), {}, [], {})
        names, expected = [query, written].map { |candidate| view_query_columns(candidate).map { |column| column.values_at(:name, :type) } }
      end
      raise Error.new('0A000', "a view's * expansion cannot be written by name") if ambiguous || names != expected
      query
    end

    # File open and a rewrite keep a view's query as parsed. One that reads a relation's field
    # as `(t).a` is bound when it is first used, so that it reads the column.
    def bound_view(name)
      view = @views[name]
      return view unless view && view[:unbound] && RelationFields.candidate?(view[:query])
      @kept.bound_views ||= {}.compare_by_identity
      return @kept.bound_views[view] if @kept.bound_views.key?(view)
      @kept.bound_views.shift if @kept.bound_views.length >= 64
      @kept.bound_views[view] = view.merge(query: freeze_view_query(view[:query], {}, [], {}), unbound: false)
    end

    # Binding is also needed when a DDL edit must distinguish catalog relations
    # from CTEs with the same spelling.
    def bind_view_dependents(relation)
      @views.transform_values! do |view|
        next view unless view[:unbound] && view_dependencies(view).key?(relation)
        view.merge(query: freeze_view_query(view[:query], {}, [], {}), unbound: false)
      end
    end

    def updatable_view_shape?(view)
      query = view[:query]
      query[:kind] == :select && !query[:with] && !query[:distinct] && !query[:distinct_on] &&
        (query[:group_by] || []).empty? && !query[:having] && !query[:limit] && !query[:offset] &&
        (query[:from] || []).length == 1 && query[:from].first[:kind] == :table && (query[:joins] || []).empty? &&
        !(query[:columns] || []).any? { |item| contains_aggregate?(item[:expr]) || !window_nodes(item[:expr]).empty? }
    end
  end
  Engine.prepend(Views)
end
