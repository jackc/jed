# frozen_string_literal: true

module JedNative
  # A CTE keeps its declaration scope. Query bodies can be evaluated at their
  # reference sites; writable bodies always produce one materialized buffer.
  module CTEs
    CTEBinding = Struct.new(:columns, :rows, :query, :ctes, :outer, :side_effect, :native_body_pushable, :table, keyword_init: true)

    def cte_body_pushable?(name)
      binding = @ctes[name]
      binding.is_a?(CTEBinding) && binding.native_body_pushable == true
    end

    def dispatch(statement)
      owns_structure = !@cte_structure_active
      if owns_structure
        validate_cte_structure(statement, true)
        @cte_structure_active = true
      end
      owns_pin = !@cte_read_tables && writable_with?(statement)
      if owns_pin
        @cte_read_tables = @tables.dup
        @cte_working_tables = @tables
      end
      super
    ensure
      if owns_pin
        @tables = @cte_working_tables
        @cte_read_tables = @cte_working_tables = nil
      end
      @cte_structure_active = false if owns_structure
    end

    def select(statement)
      previous_tables = @tables
      @tables = @cte_read_tables if @cte_read_tables
      super
    ensure
      @tables = previous_tables if @cte_read_tables
    end

    def table(name)
      if @cte_mutation && !@cte_mutation[:merged] && @cte_read_tables.key?(name)
        @cte_read_tables[name]
      else
        super
      end
    end

    def compile(node, columns)
      if node[:kind] == :field && node.dig(:expr, :kind) == :column
        source = node[:expr]
        column = (columns + @outer.reverse.flat_map(&:first)).find do |candidate|
          candidate[:name] == source[:name] && (!source[:table] || candidate[:table] == source[:table])
        end
        if (fields = column&.dig(:record_fields))
          index = fields.index { |field| field[:name] == node[:name] }
          raise Error.new('42703', 'record field does not exist') unless index
          return Expression.new(kind: :field, type: fields[index][:type], value: index, args: [compile(source, columns)])
        end
      end
      super
    end

    def cte_search_cycle_columns(cte, columns)
      names = columns.map { |column| column[:name] }
      added = []
      [cte[:search], cte[:cycle]].compact.each do |clause|
        keys = clause[:columns]
        raise Error.new('42701', 'column appears twice in SEARCH/CYCLE', position: SourcePosition.of(clause)) unless keys.uniq.length == keys.length
        raise Error.new('42601', 'SEARCH/CYCLE column does not exist', position: SourcePosition.of(clause)) unless (keys - names).empty?
      end
      fields_for = lambda do |keys|
        keys.each_with_index.map { |name, index| { name: "f#{index + 1}", type: columns.find { |column| column[:name] == name }[:type] } }
      end
      if (search = cte[:search])
        fields = fields_for.call(search[:columns])
        if search[:order] == 'breadth'
          fields = [{ name: 'f1', type: 'i64' }] + fields.each_with_index.map { |field, index| field.merge(name: "f#{index + 2}") }
        end
        added << { name: search[:column], type: search[:order] == 'depth' ? 'record[]' : 'record', record_fields: fields }
      end
      if (cycle = cte[:cycle])
        mark_type, = cycle_mark_values(cycle)
        added << { name: cycle[:mark], type: mark_type }
        added << { name: cycle[:path], type: 'record[]', record_fields: fields_for.call(cycle[:columns]) }
      end
      all_names = names + added.map { |column| column[:name] }
      raise Error.new('42601', 'SEARCH/CYCLE output column already exists', position: SourcePosition.of(cte[:search] || cte[:cycle])) unless all_names.uniq.length == all_names.length
      added
    end

    def materialize_ctes(statement)
      items = statement[:with] || statement[:ctes] || []
      names = items.map { |item| item[:name] }
      raise Error.new('42712', 'duplicate CTE name') unless names.uniq.length == names.length
      items = recursive_cte_order(items) if statement[:recursive]
      primary = statement.reject { |key, _| %i[with ctes].include?(key) }
      items.each_with_index do |cte, ordinal|
        body = cte[:query]
        if statement[:recursive] && cte_reference_count(body, cte[:name]).positive?
          materialize_recursive_cte(cte)
          next
        end
        references = cte_reference_count(primary, cte[:name])
        items.drop(ordinal + 1).each do |later|
          references += cte_reference_count(later[:query], cte[:name])
        end
        modifying = %i[insert update delete merge].include?(body[:kind])
        if modifying && !body[:returning] && references.positive?
          raise Error.new('0A000', 'data-modifying CTE has no RETURNING clause')
        end
        metadata = query_metadata(body, @outer.flat_map(&:first))
        columns = metadata[:columns]
        if cte[:columns] && cte[:columns].length > columns.length
          raise Error.new('42P10', 'too many CTE column names')
        end
        columns = columns.each_with_index.map { |column, index| column.merge(name: cte[:columns]&.[](index) || column[:name]) }
        declaration = @ctes.dup
        materialized = modifying || references.positive? && (cte[:materialized] == true || cte[:materialized].nil? && references > 1)
        if materialized
          definition_start = @cost
          if modifying
            result = nested_execution { dispatch(body) }
            relation = Relation.new(columns: columns, rows: result.rows)
          else
            relation = nested_execution { select(body) }
          end
          guard_statement_total
          @ctes[cte[:name]] = CTEBinding.new(columns: columns, rows: relation.rows, side_effect: modifying && !body[:returning])
          explain_cte_definition(cte[:name], definition_start) if respond_to?(:explain_cte_definition)
        else
          @ctes[cte[:name]] = CTEBinding.new(columns: columns, query: body, ctes: declaration, outer: @outer.dup,
                                           native_body_pushable: references == 1 && !metadata[:correlated])
        end
      end
    end

    def source_relation(source)
      binding = source[:kind] == :table && !source[:database] && @ctes[source[:name]]
      return super unless binding.is_a?(CTEBinding)
      raise Error.new('0A000', 'data-modifying CTE has no RETURNING clause') if binding.side_effect
      body = respond_to?(:explain_cte_source_query) ? explain_cte_source_query(source, binding) : source[:native_body_query] || binding.query
      if binding.query
        previous_ctes, previous_outer = @ctes, @outer
        begin
          @ctes, @outer = binding.ctes.dup, binding.outer.dup
          relation = nested_execution { select(body) }
        ensure
          @ctes, @outer = previous_ctes, previous_outer
        end
      else
        relation = binding
        charge_each(relation.rows.length, CostSchedule::CTE_SCAN_ROW)
      end
      aliases = source[:columns] || source[:column_aliases]
      raise Error.new('42P10', 'too many relation column names') if aliases && aliases.length > binding.columns.length
      columns = binding.columns.each_with_index.map do |column, index|
        column.merge(table: source[:alias] || source[:name], name: aliases&.[](index) || column[:name], source_ordinal: index)
      end
      result = Relation.new(columns: columns, rows: relation.rows)
      query_memory_transfer(relation, result) if @query_memory && binding.query
      result
    end

    def insert(statement)
      return super unless @cte_read_tables && !@cte_mutation
      with_cte_mutation(statement) { super }
    end

    def update(statement)
      return super unless @cte_read_tables && !@cte_mutation
      with_cte_mutation(statement) { super }
    end

    def delete(statement)
      return super unless @cte_read_tables && !@cte_mutation
      with_cte_mutation(statement) { super }
    end

    private

    def validate_cte_structure(node, top_level = false)
      if top_level
        @native_cte_validation ||= {}.compare_by_identity
        return if @native_cte_validation.key?(node)
      end
      case node
      when Array then node.each { |child| validate_cte_structure(child) }
      when Hash
        if node[:with] && !node[:with].empty?
          names = node[:with].map { |cte| cte[:name] }
          raise Error.new('42712', 'duplicate CTE name') unless names.uniq.length == names.length
          recursive_cte_order(node[:with]) if node[:recursive]
        end
        (node[:with] || []).each do |cte|
          body = cte[:query]
          if !top_level && %i[insert update delete merge].include?(body[:kind])
            raise Error.new('0A000', 'data-modifying CTE must be at statement top level')
          end
          if (cte[:search] || cte[:cycle]) && (!node[:recursive] || cte_reference_count(body, cte[:name]).zero?)
            raise Error.new('42601', 'SEARCH/CYCLE requires a recursive CTE', position: SourcePosition.of(cte[:search] || cte[:cycle]))
          end
          validate_recursive_shape(cte) if node[:recursive] && cte_reference_count(body, cte[:name]).positive?
        end
        node.each do |key, child|
          validate_cte_structure(child, key == :query && %i[create_table create_table_as].include?(node[:kind]))
        end
      end
      if top_level
        @native_cte_validation.shift if @native_cte_validation.length >= 64
        @native_cte_validation[node] = true
      end
    end

    SET_OPERATION_KINDS = %i[set_operation setop].freeze
    RECURSION_MESSAGES = {
      nonrecursive: 'must not appear within its non-recursive term', sublink: 'must not appear within a subquery',
      outer_join: 'must not appear within an outer join', intersect: 'must not appear within INTERSECT',
      except: 'must not appear within EXCEPT', ok: 'must not appear more than once'
    }.freeze

    # recursive-cte.md §6: PostgreSQL's checkWellFormedRecursion, one context-carrying walk per term.
    def validate_recursive_shape(cte)
      body, name = cte[:query], cte[:name]
      search_cycle = cte[:search] || cte[:cycle]
      unless SET_OPERATION_KINDS.include?(body[:kind]) && body[:op] == 'union'
        raise Error.new('42P19', %(recursive query "#{name}" does not have the form non-recursive-term UNION [ALL] recursive-term))
      end
      raise Error.new('0A000', 'ORDER BY in a recursive query is not implemented') unless (body[:order_by] || []).empty?
      raise Error.new('0A000', 'LIMIT in a recursive query is not implemented') if body[:limit] || body[:offset]
      walk = { name: name, refs: 0, aggregate: false }
      recursion_walk_query(walk, body[:left], :nonrecursive, false)
      if search_cycle && SET_OPERATION_KINDS.include?(body[:left][:kind])
        raise Error.new('0A000', 'with a SEARCH or CYCLE clause, the left side of the UNION must be a SELECT')
      end
      if search_cycle && SET_OPERATION_KINDS.include?(body[:right][:kind])
        raise Error.new('42601', 'with a SEARCH or CYCLE clause, the right side of the UNION must be a SELECT')
      end
      recursion_walk_query(walk, body[:right], :ok, false)
      raise Error.new('42P19', "aggregate functions are not allowed in a recursive query's recursive term") if walk[:aggregate]
      if search_cycle && !search_cycle_select(body[:right], name)
        raise Error.new('0A000', %(with a SEARCH or CYCLE clause, the recursive reference to WITH query "#{name}" must be at the top level of its right-hand SELECT))
      end
    end

    # The SELECT whose own FROM / JOIN list holds the SEARCH / CYCLE self-reference (§9): the
    # recursive term itself, or the SELECT a WITH wraps when that WITH does not rebind the name.
    def search_cycle_select(term, name)
      return nil unless term[:kind] == :select
      return nil if (term[:with] || []).any? { |item| item[:name] == name }
      sources = (term[:from] || []) + (term[:joins] || []).map { |join| join[:relation] }
      sources.any? { |source| source[:kind] == :table && !source[:database] && source[:name] == name } ? term : nil
    end

    def recursion_error(walk, context)
      Error.new('42P19', %(recursive reference to query "#{walk[:name]}" #{RECURSION_MESSAGES.fetch(context)}))
    end

    # One term of the walk. `shadowed` is true where an inner WITH rebinds the name.
    def recursion_walk_query(walk, query, context, shadowed)
      return if shadowed || !query.is_a?(Hash)
      if (items = query[:with]) && !items.empty?
        inner = query[:recursive] && items.any? { |item| item[:name] == walk[:name] }
        items.each do |item|
          if %i[insert update delete merge].include?(item[:query][:kind])
            raise recursion_error(walk, :sublink) if !inner && cte_reference_count(item[:query], walk[:name]).positive?
          else
            recursion_walk_query(walk, item[:query], context, inner)
          end
          inner ||= item[:name] == walk[:name]
        end
        return recursion_walk_query(walk, query.reject { |key, _| %i[with recursive].include?(key) }, context, inner)
      end
      # These clauses can contain sublinks on SELECT and set-operation
      # nodes. Validate them before entering the recursive work loop.
      %i[order_by distinct_on windows limit offset].each { |key| recursion_walk_expr(walk, query[key]) }
      if SET_OPERATION_KINDS.include?(query[:kind])
        left, right =
          if context == :ok && query[:op] == 'intersect' && query[:all] then %i[intersect intersect]
          elsif context == :ok && query[:op] == 'except' && query[:all] then %i[except except]
          elsif context == :ok && query[:op] == 'except' then %i[ok except]
          else [context, context]
          end
        recursion_walk_query(walk, query[:left], left, false)
        recursion_walk_query(walk, query[:right], right, false)
        return
      end
      return recursion_walk_expr(walk, query) unless query[:kind] == :select
      (query[:columns] || []).each { |item| recursion_walk_expr(walk, item) }
      recursion_walk_from(walk, query[:from] || [], query[:joins] || [], context, query)
      recursion_walk_expr(walk, query[:where])
      recursion_walk_expr(walk, query[:group_by])
      recursion_walk_expr(walk, query[:having])
    end

    # FROM items left to right, each followed by its joins (each right operand, then its ON). A LEFT
    # join's right, everything left of a RIGHT join, and both sides of a FULL join are nullable.
    def recursion_walk_from(walk, from, joins, context, owner)
      from.each_with_index do |source, index|
        group_joins = joins.select { |join| join[:from_index] == index }
        group = [source] + group_joins.map { |join| join[:relation] }
        nullable = Array.new(group.length, false)
        group_joins.each_with_index do |join, position|
          right = position + 1
          case join[:kind]
          when :left, :left_outer then nullable[right] = true
          when :right, :right_outer then (0...right).each { |i| nullable[i] = true }
          when :full, :full_outer then (0..right).each { |i| nullable[i] = true }
          end
        end
        group.each_with_index do |relation, position|
          recursion_walk_relation(walk, relation, context == :ok && nullable[position] ? :outer_join : context, owner)
          recursion_walk_expr(walk, group_joins[position - 1][:on]) if position.positive?
        end
      end
    end

    def recursion_walk_relation(walk, relation, context, owner)
      case relation[:kind]
      when :table
        return unless relation[:name] == walk[:name] && !relation[:database]
        raise recursion_error(walk, context) unless context == :ok
        walk[:refs] += 1
        raise recursion_error(walk, :ok) if walk[:refs] > 1
        walk[:aggregate] = recursive_term_aggregate?(owner[:columns] || []) || recursive_term_aggregate?(owner[:having])
      when :subquery
        recursion_walk_query(walk, relation[:query], context, false)
      when :join_group
        recursion_walk_from(walk, relation[:from] || [], relation[:joins] || [], context, owner)
      else
        recursion_walk_expr(walk, relation)
      end
    end

    # An expression reaches the CTE only through a sublink: any reference is "within a subquery".
    def recursion_walk_expr(walk, node)
      return if node.nil?
      raise recursion_error(walk, :sublink) if cte_reference_count(node, walk[:name]).positive?
    end

    # recursive-cte.md §3: a RECURSIVE list in PostgreSQL's TopologicalSort order; a cycle between
    # CTEs is mutual recursion.
    def recursive_cte_order(items)
      names = items.map { |item| item[:name] }
      deps = items.each_with_index.map do |item, index|
        names.each_index.select { |other| other != index && cte_reference_count(item[:query], names[other]).positive? }
      end
      order = (0...items.length).to_a
      order.each_index do |position|
        found = (position...order.length).find { |candidate| deps[order[candidate]].empty? }
        raise Error.new('0A000', 'mutual recursion between WITH items is not implemented') unless found
        order[position], order[found] = order[found], order[position]
        done = order[position]
        order.drop(position + 1).each { |later| deps[later].delete(done) }
      end
      order.map { |index| items[index] }
    end
    public :recursive_cte_order

    # The planning order of a WITH list for the metadata walks (a duplicate name is reported later).
    def cte_planning_order(node)
      items = node[:with] || []
      return items unless node[:recursive] && items.map { |item| item[:name] }.uniq.length == items.length
      recursive_cte_order(items)
    end
    public :cte_planning_order

    def recursive_type_error(body, index)
      column = output_expression(body[:left], index)
      Error.new('42804', 'recursive term widens the anchor column type', hint: ErrorPositions::RECURSIVE_TYPE_HINT,
                position: column && expression_location(column, []), placed: true)
    end

    # What a recursive CTE resolves to over its anchor's columns, checked against
    # the recursive term. The CTE's name reads as an empty working table after.
    def resolve_recursive_cte(cte, anchor_columns)
      body = cte[:query]
      metadata = view_query_columns(body[:left], nil, @outer.flat_map(&:first))
      if cte[:columns] && cte[:columns].length > anchor_columns.length
        raise Error.new('42P10', 'too many CTE column names')
      end
      columns = anchor_columns.each_with_index.map { |column, index| column.merge(name: cte[:columns]&.[](index) || column[:name], type_mod: metadata[index]&.dig(:type_mod)) }
      added = cte_search_cycle_columns(cte, columns)
      recursive_scope = columns + added.map { |column| column.merge(star_hidden: true) }
      @ctes[cte[:name]] = Relation.new(columns: recursive_scope, rows: [])
      recursive_columns = view_query_columns(body[:right], nil, @outer.flat_map(&:first))
      raise Error.new('42601', 'recursive query column count differs') unless columns.length == recursive_columns.length
      literal_columns = {}
      columns.zip(recursive_columns).each_with_index do |(anchor, recursive), index|
        literal = set_literal_column(body[:left], body[:right], index, anchor[:type], recursive[:type])
        literal_columns[index] = true if literal&.last == :right
        if recursive_column_type(body[:left], body[:right], index, anchor[:type], recursive[:type]) != anchor[:type] || anchor[:type_mod] && anchor[:type_mod] != recursive[:type_mod]
          raise recursive_type_error(body, index)
        end
        require_set_equality(anchor[:type]) unless body[:all]
      rescue Error => error
        raise place_set_error(error, body, index)
      end
      anchor_expressions, step_expressions, cycle_filter = cte_generated_expressions(cte, columns, added)
      { columns: columns, added: added, scope: recursive_scope, literals: literal_columns,
        anchor: anchor_expressions, step: step_expressions, filter: cycle_filter }
    end

    def materialize_recursive_cte(cte)
      body = cte[:query]
      relation = nested_execution { select(body[:left]) }
      guard_statement_total
      resolved = resolve_recursive_cte(cte, relation.columns)
      recursive_query = body[:right]
      unless resolved[:added].empty?
        sources = (recursive_query[:from] || []) + (recursive_query[:joins] || []).map { |join| join[:relation] }
        source = sources.find { |item| item[:kind] == :table && item[:name] == cte[:name] }
        extras = resolved[:added].map { |column| { expr: { kind: :column, table: source[:alias] || source[:name], name: column[:name] } } }
        recursive_query = recursive_query.merge(columns: recursive_query[:columns] + extras)
      end
      @ctes[cte[:name]] = grow_recursive_table(body[:all], resolved, relation) do |working|
        @ctes[cte[:name]] = working
        nested_execution { select(recursive_query) }
      end
    end

    # The rows of a recursive CTE from those of its anchor. The block runs the
    # recursive term over one working table; its rows carry the SEARCH and CYCLE
    # columns of the row they came from after the term's own.
    def grow_recursive_table(all, resolved, relation)
      columns, added, recursive_scope, literal_columns = resolved.values_at(:columns, :added, :scope, :literals)
      anchor_expressions, step_expressions, cycle_filter = resolved.values_at(:anchor, :step, :filter)
      rows = relation.rows.map { |row| row + anchor_expressions.map { |expression| evaluate(expression, row) } }
      unless all
        rows.each { |row| charge_hash_keys(row) }
        rows = rows.uniq
      end
      if @query_memory
        result_owner = query_memory_owner
        dedup_owner = query_memory_owner unless all
        rows.each do |row|
          query_memory_add(dedup_owner, MemorySchedule::ENTRY + query_memory_key_bytes(row)) if dedup_owner
          query_memory_add_row(result_owner, row, recursive_scope)
        end
        working_owner = relation.instance_variable_get(:@native_memory_owner)
      end
      working = rows
      seen = rows.to_h { |row| [row, true] }
      until working.empty?
        next_relation = yield Relation.new(columns: recursive_scope, rows: working)
        guard_statement_total
        previous_working = working_owner
        working = next_relation.rows.filter_map do |row|
          own = row.first(columns.length).each_with_index.map { |value, index| cast_value(value, columns[index][:type], source_type: literal_columns[index] ? 'text' : nil) }
          context = own + row.drop(columns.length)
          next if cycle_filter && evaluate(cycle_filter, context) != true
          own + step_expressions.map { |expression| evaluate(expression, context) }
        end
        working_owner = next_relation.instance_variable_get(:@native_memory_owner) if @query_memory
        if all
          if @query_memory
            retained = working.sum { |row| query_memory_row_bytes(row, recursive_scope) }
            query_memory_release(working_owner, working_owner.bytes - retained) if working_owner && working_owner.bytes > retained
            working.each { |row| query_memory_add_row(result_owner, row, recursive_scope) }
          end
        else
          # UNION takes the term's rows one at a time: a duplicate is released
          # at once, a kept row reserves its dedup entry and then its result
          # copy (memory.md §5.3 "Recursive UNION dedup drops").
          working.each { |row| charge_hash_keys(row) }
          if @query_memory && working_owner
            retained = working.sum { |row| query_memory_row_bytes(row, recursive_scope) }
            query_memory_release(working_owner, working_owner.bytes - retained) if working_owner.bytes > retained
          end
          kept = []
          working.each do |row|
            if seen.key?(row)
              query_memory_release(working_owner, query_memory_row_bytes(row, recursive_scope)) if @query_memory && working_owner
              next
            end
            seen[row] = true
            kept << row
            if @query_memory
              query_memory_add(dedup_owner, MemorySchedule::ENTRY + query_memory_key_bytes(row)) if dedup_owner
              query_memory_add_row(result_owner, row, recursive_scope)
            end
          end
          working = kept
        end
        # The previous working table stays charged through this term's run
        # and dedup (memory.md §5.3).
        query_memory_release(previous_working) if @query_memory
        rows.concat(working)
      end
      result = Relation.new(columns: columns + added, rows: rows)
      if @query_memory
        query_memory_release(working_owner)
        query_memory_release(dedup_owner)
        query_memory_attach(result, result_owner)
      end
      result
    end

    def cycle_mark_values(cycle)
      values = [cycle[:value], cycle[:default]].map do |node|
        if node[:kind] == :literal
          type = Types.normalize(node[:type])
          [type == 'decimal' ? cast_value(node[:value], type) : node[:value], type, node[:untyped]]
        elsif node[:kind] == :cast && node.dig(:expr, :kind) == :literal
          type = Types.normalize(node[:type])
          [cast_value(node[:expr][:value], type), type, false]
        else raise Error.new('42601', 'CYCLE marks must be unsigned literal constants')
        end
      end
      left, right = values
      left[1] = right[1] if left[2] && left[1] == 'text' && right[1] != 'unknown'
      right[1] = left[1] if right[2] && right[1] == 'text' && left[1] != 'unknown'
      type = common_type(left[1], right[1])
      type = 'text' if type == 'unknown'
      require_set_equality(type)
      [type, cast_value(left[0], type), cast_value(right[0], type)]
    end

    def cte_generated_expressions(cte, columns, added)
      return [[], [], nil] if added.empty?
      scope = columns + added.map { |column| column.merge(table: '__parent') }
      key_row = lambda { |names| { kind: :row, args: names.map { |name| { kind: :column, name: name } } } }
      parent = lambda { |name| { kind: :column, name: name, table: '__parent' } }
      singleton = lambda { |row| { kind: :array, args: [row] } }
      append = lambda { |name, row| { kind: :binary, op: '||', left: parent.call(name), right: singleton.call(row) } }
      anchor, step = [], []
      if (search = cte[:search])
        row = key_row.call(search[:columns])
        if search[:order] == 'depth'
          anchor << singleton.call(row)
          step << append.call(search[:column], row)
        else
          anchor << row.merge(args: [{ kind: :literal, value: 0, type: 'i64' }] + row[:args])
          depth = { kind: :binary, op: '+', left: { kind: :field, expr: parent.call(search[:column]), name: 'f1' }, right: { kind: :literal, value: 1, type: 'i64' } }
          step << row.merge(args: [depth] + row[:args])
        end
      end
      filter = nil
      if (cycle = cte[:cycle])
        type, yes_value, no_value = cycle_mark_values(cycle)
        yes = { kind: :literal, type: type, value: yes_value }
        no = { kind: :literal, type: type, value: no_value }
        row = key_row.call(cycle[:columns])
        condition = { kind: :quantified, op: '=', quantifier: 'any', left: row, right: parent.call(cycle[:path]) }
        anchor.concat([no, singleton.call(row)])
        step.concat([{ kind: :case, branches: [[condition, yes]], else: no }, append.call(cycle[:path], row)])
        filter = compile({ kind: :binary, op: '<>', left: parent.call(cycle[:mark]), right: yes }, scope)
      end
      [anchor.map { |node| compile(node, columns) }, step.map { |node| compile(node, scope) }, filter]
    end

    def project_mutation(statement, table, operation, changes, scope, expressions, columns, **options)
      if @cte_mutation && !@cte_mutation[:merged]
        @cte_mutation[:changes] = changes
        @cte_mutation[:name] = table[:name]
        @cte_mutation[:before] = table
      end
      super
    end

    def with_cte_mutation(statement)
      previous_tables = @tables
      @tables = @cte_working_tables.dup
      name = statement[:table]
      # Views delegate to their underlying table while this wrapper remains in
      # scope; their target is found when project_mutation captures the changes.
      @tables[name] = @cte_read_tables[name] if @cte_read_tables.key?(name)
      @cte_mutation = { working: @cte_working_tables }
      result = yield
      merge_cte_write unless @cte_mutation[:merged]
      @cte_working_tables = @tables
      result
    ensure
      @cte_mutation = nil
      @tables = previous_tables.equal?(@cte_read_tables) ? @cte_read_tables : @cte_working_tables
    end

    def merge_cte_write
      context = @cte_mutation
      context[:merged] = true
      return unless context[:name]
      before = context[:before]
      name = context[:name]
      working = context[:working][name]
      changes = context[:changes] || []
      if changes.empty?
        @tables[name] = working
        return
      end
      rows = pending_rows(working)
      next_id = working[:next_rowid]
      changes.each do |old_row, new_row|
        if old_row
          key = before[:rows].is_a?(PendingRows) ? before[:rows].storage_key(old_row) : stored_row_key(before, old_row)
          original = rows.stored(key)
          rows.replace(original, new_row) if original
        else
          rows.append(new_row, next_id)
          next_id += 1
        end
      end
      result = @tables[name].merge(rows: rows, rowids: rows.rowids, next_rowid: next_id)
      begin
        validate_rows(result.merge(constraints: result[:constraints].reject { |constraint| constraint[:kind] == :check }), rows)
      rescue Error => error
        error.detail = nil # an earlier part of the statement staged the key (error-fields.md §9.2)
        raise
      end
      @tables[name] = result
      @cte_working_tables = @tables
    end

    def writable_with?(statement)
      return writable_with?(statement[:query]) if statement[:kind] == :create_table && statement[:query]
      items = statement[:with] || []
      !items.empty? && (%i[insert update delete merge].include?(statement[:kind]) || items.any? { |cte| %i[insert update delete merge].include?(cte[:query][:kind]) })
    end

    def cte_reference_count(node, name)
      case node
      when Array then node.sum { |child| cte_reference_count(child, name) }
      when Hash
        return node[:name] == name && !node[:database] ? 1 : 0 if node[:kind] == :table
        if node[:with]
          count = 0
          node[:with].each do |cte|
            count += cte_reference_count(cte[:query], name)
            return count if cte[:name] == name
          end
          count + cte_reference_count(node.reject { |key, _| key == :with }, name)
        else
          node.values.sum { |child| cte_reference_count(child, name) }
        end
      else 0
      end
    end

    # An aggregate of the term's own level; a subquery's aggregates are its own.
    def recursive_term_aggregate?(node)
      case node
      when Array then node.any? { |child| recursive_term_aggregate?(child) }
      when Hash
        return true if node[:kind] == :call && Functions.aggregate_call?(node) && !node[:over]
        node.any? { |key, child| key != :query && recursive_term_aggregate?(child) }
      else false
      end
    end
  end
  Engine.prepend(CTEs)
end
