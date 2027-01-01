# frozen_string_literal: true

module JedNative
  # Resolves a query's syntax into plans. Every expression is compiled against
  # the flat input row: the relations' columns in FROM order, with a USING
  # pair's second column hidden from unqualified names.
  module PlanBuilder
    include QueryPlan
    Relation = QueryPlan::Relation

    ORDER_EXPRESSION = 1 << 40
    LIFT_STACK_SLICE = 96

    def plan_query(statement, pushed = [])
      return plan_with(statement) unless statement[:with].to_a.empty?

      case statement[:kind]
      when :select then plan_select(statement, pushed)
      when :values then statement[:native_relation] ? plan_values(statement) : plan_select(values_select(statement), pushed)
      when :set_operation, :setop then plan_set(statement, pushed)
      else raise Error.new('42601', 'statement has no query plan')
      end
    end

    # A VALUES query is SELECT * over a VALUES relation (grammar.md §25), which
    # a FROM item without ORDER BY or LIMIT is already.
    def values_select(statement)
      reject_default_slots(statement)
      body = statement.reject { |key, _| %i[order_by limit offset].include?(key) }.merge(native_relation: true)
      { kind: :select, from: [{ kind: :subquery, query: body, alias: '*VALUES*' }], joins: [], columns: [{ expr: { kind: :star } }],
        order_by: statement[:order_by], limit: statement[:limit], offset: statement[:offset] }
    end

    def reject_default_slots(statement)
      slot = statement[:rows].flatten(1).find { |node| node[:kind] == :default }
      raise Error.new('42601', 'DEFAULT is only allowed in an INSERT VALUES slot', position: SourcePosition.of(slot)) if slot
    end

    def resolve(node, scope) = @engine.send(:plan_compile, node, scope)
    def compile(node, scope) = fold(resolve(node, scope))

    def compile_filter(node, scope)
      # The condition of a write through a view runs only on the rows of the view (views.md §15.2).
      return conjunction([compile_filter(node[:left], scope), compile_filter(node[:right], scope)]) if node[:view_filter]

      order_conjuncts(compile_predicate(node, scope))
    end

    def compile_predicate(node, scope)
      expression = compile(node, scope)
      raise @engine.boolean_argument_error(node, scope, 'predicate must be boolean') unless %w[boolean unknown null].include?(expression.type)
      expression
    end

    def require_equality(expressions) = expressions.each { |expression| @engine.require_equality(expression.type, expression.instance_variable_get(:@record_fields)) }
    def fold(expression) = @engine.send(:fold_constants, expression)

    # Evaluates cheap conjuncts first and correlated subqueries last, ties as
    # written (planner.md §3.0).
    def order_conjuncts(expression)
      return expression unless expression && shape(expression).kind == :and

      parts = conjuncts(expression)
      keys = parts.each_with_index.map { |part, index| [correlated?(part) ? 1 : 0, operator_nodes(part), index] }
      sorted = keys.sort
      sorted == keys ? expression : conjunction(sorted.map { |_, _, index| parts[index] })
    end

    def correlated?(expression)
      @engine.send(:expression_nodes, expression).any? { |node| node.extra.is_a?(Hash) && node.extra[:native_subplan] && node.extra[:correlated] }
    end

    def query_columns(statement) = @engine.send(:query_metadata, statement, @engine.outer_columns, planned: true)[:columns]

    def plan_values(statement)
      reject_default_slots(statement)
      @engine.reject_row_functions(statement[:rows], [])

      columns = values_columns(statement)
      rows = statement[:rows].map { |row| row.map { |expression| resolve(expression, []) } }
      # The values of one column take their type before those of the next.
      columns.each_with_index do |column, index|
        rows.each_with_index { |row, number| row[index] = values_conversion(statement, number, index, row[index], column[:type]) }
      end
      ValuesPlan.new(statement: statement, rows: rows, columns: columns)
    end

    def values_conversion(statement, number, index, value, type)
      return values_literal(statement, index, value, type) if Types.untyped_string?(statement[:rows][number][index]) && type != 'text'
      return @engine.send(:host_unify_conversion, value, type) if value.type != type && @engine.send(:host_involved?, value.type)

      type.to_s.end_with?('[]') ? @engine.send(:convert_to_common, value, type) : value
    end

    def values_columns(statement)
      query_columns(statement)
    rescue Error
      # What is wrong in a value comes before how the values of a column fit together.
      @engine.send(:uncharged) { statement[:rows].each { |row| row.each { |value| compile(value, []) } } }
      # A column is complete, its literals read, before the next one is.
      width = statement[:rows].first.length
      raise if width == 1 || statement[:rows].any? { |row| row.length != width }

      width.times { |index| plan_values({ kind: :values, rows: statement[:rows].map { |row| [row[index]] } }) }
      raise
    end

    # A bare string literal is read as its column's type while the query resolves.
    def values_literal(statement, index, literal, type)
      if type == 'date' && (offset = @engine.send(:date_clock_offset, literal.value))
        return Expression.new(kind: :date_clock, type: type, value: offset)
      end
      Expression.new(kind: :literal, type: type, value: @engine.cast_value(literal.value, type))
    rescue Error => error
      raise @engine.place_column_error(error, statement[:rows].map { |row| row[index] })
    end

    def plan_set(statement, pushed)
      # What is wrong in an arm comes before the arms are compared.
      left = plan_set_arm(statement[:left], pushed, statement)
      right = plan_set_arm(statement[:right], pushed, statement)
      columns = query_columns(statement)
      @engine.send(:check_set_operation, statement)
      limit, offset = row_counts(statement)
      SetPlan.new(statement: statement, operation: statement[:op], all: !!statement[:all], left: left, right: right,
                  columns: columns, order: statement[:order_by] || [], limit: limit, offset: offset)
    end

    # A pushed conjunct reads the set operation's columns; each arm gets its own.
    def plan_set_arm(arm, pushed, statement)
      return plan_query(arm) if pushed.empty?

      plan_pushed_query(arm, shape_of(arm), pushed, query_columns(statement).map { |column| column[:type] })
    end

    def shape_of(statement)
      saved, @planning_shape = @planning_shape, true
      plan_query(statement)
    ensure
      @planning_shape = saved
    end

    # The LIMIT and OFFSET a plan may rely on. nil when absent, NULL or unbound.
    def row_counts(statement)
      %i[limit offset].map do |clause|
        next unless statement[clause]

        value = constant(compile(statement[clause], []))&.value
        next unless value.is_a?(Integer)
        raise Error.new(clause == :limit ? '2201W' : '2201X', "negative #{clause.upcase}") if value.negative?

        value
      end
    end

    # FROM ----------------------------------------------------------------

    # The FROM list as one left-deep chain of [source, join kind, join].
    def from_chain(statement)
      chain = []
      (statement[:from] || []).each_with_index do |source, index|
        joins = (statement[:joins] || []).select { |join| (join[:from_index] || 0) == index }
        while source[:kind] == :join_group && !source[:alias]
          joins = source[:joins] + joins
          source = source[:from].first
        end
        # A RIGHT or FULL join would also keep rows of its own once for all the rows of the items before.
        if !index.zero? && joins.any? { |join| %i[right full].include?(join_kind(join[:kind])) }
          source = { kind: :join_group, from: [source], joins: joins.map { |join| join.merge(from_index: 0) } }
          joins = []
        end
        chain << [source, :cross, nil]
        joins.each { |join| chain << [join[:relation], join_kind(join[:kind]), join] }
      end
      chain
    end

    def join_kind(kind) = kind.to_s.sub('_outer', '').to_sym

    # Builds plan.relations and plan.joins; returns the scope columns and the
    # slots `*` expands to.
    def plan_from(plan, statement)
      chain = from_chain(statement)
      scope, star, segment_star, segment = [], [], [], 0
      labels = []
      chain.each_with_index do |(source, kind, join), index|
        sources = chain.first(index)
        relation = plan_relation(source, scope, right_side: %i[right full].include?(kind), first: index.zero?)
        # An unaliased parenthesized join has no label; its members keep theirs.
        named = source[:kind] == :join_group && !source[:alias] ? relation.columns.map { |column| column[:table] }.uniq : [relation.label]
        repeated = labels & named.compact
        raise Error.new('42712', "table name #{repeated.first} specified more than once") unless repeated.empty?
        labels.concat(named.compact)
        relation.offset = scope.length
        relation.nullable = %i[left full].include?(kind) || chain.drop(index + 1).any? { |_, later, _| %i[right full].include?(later) }
        relation.columns = null_extended(relation.columns) if %i[left full].include?(kind)
        scope = null_extended(scope) if %i[right full].include?(kind)
        plan.relations << relation
        hidden = relation.columns.map { |column| column[:qualified_only] || column[:star_hidden] }
        shown = relation.range.reject.with_index { |_, ordinal| hidden[ordinal] }
        if join.nil?
          star.concat(segment_star)
          segment_star = shown
          segment = relation.offset
          scope += relation.columns
          plan.joins << Join.new(:cross, nil) unless sources.empty?
          next
        end
        names = using_names(join, scope, segment_star, relation)
        scope += relation.columns
        on = nil
        if names.empty?
          segment_star += shown
          if join[:on]
            visible = scope.each_with_index.map { |column, slot| slot < segment ? column.merge(name: nil, table: nil) : column }
            on = @engine.planning_scope(outer: item_outer(nil)) do
              @engine.send(:refuse_calls, join[:on], visible)
              simplify_join_equalities(compile_filter(join[:on], visible), scope)
            end
          end
        else
          segment_star, on = merge_using(names, scope, segment_star, shown, relation, kind)
        end
        plan.joins << Join.new(kind, on)
      end
      [scope, star + segment_star]
    end

    def null_extended(columns) = columns.map { |column| column.merge(whole_nullable: true) }

    def using_names(join, scope, segment_star, relation)
      return join[:using] if join[:using]
      return [] unless join[:natural]

      right = relation.columns.reject { |column| column[:qualified_only] }.map { |column| column[:name] }
      segment_star.map { |slot| scope[slot][:name] } & right
    end

    def merge_using(names, scope, left_star, right_star, relation, kind)
      raise Error.new('0A000', 'FULL JOIN with a merged (USING/NATURAL) condition is not supported yet') if kind == :full

      pairs = names.map do |name|
        lefts = left_star.select { |slot| scope[slot][:name] == name }
        rights = right_star.select { |slot| scope[slot][:name] == name }
        raise Error.new('42702', "ambiguous USING column #{name}") if lefts.length > 1 || rights.length > 1
        raise Error.new('42703', "unknown USING column #{name}") if lefts.empty? || rights.empty?
        if [lefts.first, rights.first].any? { |slot| scope[slot][:virtual] }
          raise Error.new('0A000', "a USING or NATURAL join on virtual generated column \"#{name}\" is not supported yet")
        end
        [lefts.first, rights.first]
      end
      condition = pairs.map { |left, right| { kind: :binary, op: '=', left: slot_node(left), right: slot_node(right) } }
                       .reduce { |left, right| { kind: :binary, op: 'and', left: left, right: right } }
      on = compile_join_columns(condition, scope)
      pairs.each { |pair| hide = kind == :right ? pair[0] : pair[1]; scope[hide] = scope[hide].merge(qualified_only: true) }
      merged = pairs.map { |left, right| kind == :right ? right : left }
      [merged + (left_star - pairs.map(&:first)) + (right_star - pairs.map(&:last)), on]
    end

    # The comparisons of a USING are written nowhere, but have the hint of an operator.
    def compile_join_columns(condition, scope)
      compile_filter(condition, scope)
    rescue Error => error
      error.hint ||= ErrorPositions::OPERATOR_HINT if error.sqlstate == '42883'
      raise
    end

    def slot_node(slot) = { kind: :column, native_ordinal: slot }

    # `scope` is the columns of the relations before it.
    def plan_relation(source, scope, right_side:, first:)
      common = source[:kind] == :table && !source[:database] ? @engine.planning_ctes[source[:name]] : nil
      joined = source[:kind] == :join_group && !source[:alias]
      # The right side of a RIGHT or FULL JOIN is planned without its left side, which it cannot name.
      refused = right_side && lateral_item?(source)
      columns = relation_columns(source, refused ? @engine.send(:lateral_left, scope, :right) : scope) if refused || !joined
      columns = [] if joined
      name = source[:name]
      base = { source: source, name: name, label: source[:alias] || name, columns: columns, offset: 0, lateral: false }
      case source[:kind]
      when :table
        if common then plan_common_reference(source, common, base)
        elsif @engine.send(:introspection_relation?, name)
          Relation.new(**base, kind: :catalog, function: FunctionSource.new(name: name, arguments: [], scope: @engine.send(:introspection_scope, source[:database])))
        elsif (view = @engine.send(:plain_view, name))
          Relation.new(**base, kind: :derived, name: base[:label], **plan_view(view[:query]))
        else
          stored = @engine.send(:table, name)
          Relation.new(**base, kind: :table, name: stored[:local_name] || stored[:name], stored: stored)
        end
      when :subquery, :derived, :join_group
        query = source[:query] || join_group_query(source)
        query = query.merge(native_relation: true) if query[:kind] == :values && %i[with order_by limit offset].all? { |clause| [nil, []].include?(query[clause]) }
        body = if !first && !right_side && lateral_item?(source) then plan_lateral_body(query, source, scope)
               else plan_body(query, ctes: @engine.planning_ctes, outer: item_outer(source))
               end
        relation = Relation.new(**base, kind: :derived, name: source[:alias], **body)
        relation.columns = relation.body.group_columns if joined
        relation
      else plan_function(source, scope, base, lateral: !first && !right_side)
      end
    end

    def lateral_item?(source)
      return source[:lateral] || source[:kind] == :function unless source[:kind] == :join_group

      (source[:from] + source[:joins].map { |join| join[:relation] }).any? { |item| lateral_item?(item) }
    end

    # The body of an item that may name the rows before it, and whether it is
    # read again for each of them: only if it reads an outer row. The rows of
    # an enclosing query count too, except for a parenthesized join.
    def plan_lateral_body(query, source, scope)
      scope = scope.map { |column| column.merge(lateral_only: true) } if source[:kind] == :join_group
      around = item_outer(source)
      planned = plan_body(query, ctes: @engine.planning_ctes, outer: around + [[scope.dup, []]])
      return planned.merge(lateral: true) if reads_outer?(planned[:body], exact: source[:kind] == :join_group)

      # Planning the body again would double the work with each nested item. It
      # is needed only where the levels of the rows around the query change.
      return plan_body(query, ctes: @engine.planning_ctes, outer: around) if reads_outer?(planned[:body])
      planned.merge(scope: planned[:scope].merge(outer: around))
    end

    # The scopes around this query as an item of its FROM sees them, or its join conditions for nil. In
    # a parenthesized join, those that only LATERAL items may name keep their level without their names.
    def item_outer(source)
      return @engine.planning_outer if source && source[:kind] == :join_group
      fenced = source.nil? || !lateral_item?(source)
      @engine.planning_outer.map do |columns, row|
        next [columns, row] unless columns.first&.dig(:lateral_only)
        [columns.map { |column| fenced ? column.merge(name: nil, table: nil) : column.except(:lateral_only) }, row]
      end
    end

    def relation_columns(source, scope)
      analyzer = ParameterBindings.new(@engine, nil)
      ctes = @engine.planning_ctes.transform_values(&:columns)
      visible = @engine.outer_columns(scope, level: 0)
      visible = @engine.send(:from_item_scope, source, visible.take(scope.length), visible.drop(scope.length))
      @engine.send(:query_source_columns, source, ctes, visible, analyzer)
    rescue Error => error
      raise argument_error(source, scope) || error if source[:kind] == :function
      raise unless source[:kind] == :subquery
      raise @engine.part_error(source[:query], visible) || error
    end

    # What is wrong within the arguments of a function in FROM comes before their types.
    def argument_error(source, scope)
      call = source[:expr]
      nodes = call[:kind] == :json_table ? [call[:context]] : call[:args] || []
      return if nodes.first&.dig(:kind) == :star
      json = JsonRelations::JSON_RELATIONS.include?(call[:name])
      # What no form of a function takes is refused before its arguments.
      return unless json || call[:kind] == :json_table || call[:name] == 'generate_series' ||
                    !FunctionCatalog::SET_RETURNING.include?(call[:name]) && @engine.send(:known_function_name?, call[:name])

      @engine.send(:uncharged) do
        @engine.planning_scope(outer: item_outer(source) + [[scope, []]]) { json ? json_arguments(source) : nodes.each { |node| resolve(node, []) } }
      end
      nil
    rescue Error => error
      error
    end

    # A function that fills a row takes no column definitions, and needs the type of its row before its document.
    def json_arguments(source)
      call = source[:expr]
      populate = call[:name].include?('_populate_')
      return if populate && source[:definitions]

      @engine.send(:check_json_arity, call)
      arguments = []
      call[:args].each do |node|
        arguments << resolve(node, [])
        return if populate && !@engine.instance_variable_get(:@types).key?(arguments.first.type)
      end
      @engine.send(:bind_set_arguments, call, arguments)
    end

    # A parenthesized join is the SELECT * of its chain, plus the columns only
    # a qualified name reaches.
    def join_group_query(source)
      { kind: :select, from: source[:from], joins: source[:joins], columns: [{ expr: { kind: :star } }], native_join_group: !source[:alias] }
    end

    # A body is planned for its outputs first; plan_bodies plans it again with
    # the conjuncts the reading query moves into it.
    def plan_body(query, ctes:, outer:)
      scope = { ctes: ctes, outer: outer }
      { body: @engine.planning_scope(**scope) { shape_of(query) }, query: query, scope: scope }
    end

    # A view's body reads nothing around it, so one shape serves every reference.
    def plan_view(query)
      scope = { ctes: {}, outer: [] }
      shape = @view_shapes[query] ||= @engine.planning_scope(**scope) { shape_of(query) }
      return { body: shape, query: query, scope: scope } if @planning_shape

      own = @read_views[query] ? own_subqueries(query) : query
      @read_views[query] = true
      { body: shape, query: own, scope: scope }
    end

    # What is written once but stands for another expression or query runs its own subqueries (cost.md
    # §3), whose results are kept by their nodes.
    def own_subqueries(node) = @engine.send(:host_subquery?, node) ? Marshal.load(Marshal.dump(node)) : node

    def plan_function(source, scope, base, lateral:)
      call = source[:expr] || source[:call] || source
      raise Error.new('42883', 'function row does not exist', position: SourcePosition.of(call), hint: ErrorPositions::FUNCTION_HINT) if call[:kind] == :row
      outer = lateral ? item_outer(source) + [[scope, []]] : item_outer(source)
      arguments, signature = @engine.planning_scope(outer: outer) do
        nodes = call[:kind] == :json_table ? [call[:context], *(call[:passing] || []).map { |binding| binding[:expr] }] : call[:args] || []
        @engine.send(:refuse_aggregate, nodes, [], 'aggregate functions are not allowed in functions in FROM')
        @engine.send(:refuse_window, nodes, [], 'window functions are not allowed in functions in FROM')
        compiled = nodes.map { |node| resolve(node, []) }
        candidates = @engine.send(:set_candidates, call) if call[:name]
        signature, _, compiled = @engine.resolve_set_call(call, compiled, candidates) if candidates
        if call[:name] && !signature
          check_value_function(call)
          @engine.send(:refuse_column_definitions, call[:name]) if source[:definitions]
          compiled = @engine.send(:bind_set_arguments, call, compiled)
        end
        [compiled, signature]
      end
      lateral &&= arguments.any? { |argument| expression_reads_outer?(argument, 0, false) }
      name = call[:kind] == :json_table ? 'json_table' : call[:name]
      # A function of rows is known by its alias, one of values by its name.
      row = base[:columns].length > 1 || name == 'json_table' || name.match?(/\Ajsonb?_(?:to|populate)_record/) || record_arguments?(name, arguments)
      Relation.new(**base, kind: :function, name: row ? source[:alias] || name : name, label: source[:alias] || name, lateral: lateral,
                           function: FunctionSource.new(name: name, arguments: arguments, call: call, signature: signature))
    end

    # A function of one value in FROM is an ordinary call of its arguments.
    def check_value_function(call)
      name = call[:name]
      return if FunctionCatalog::SET_RETURNING.include?(name) || JsonRelations::JSON_RELATIONS.include?(name)
      raise Error.new('42809', 'window function in FROM', position: SourcePosition.of(call)) if WindowExecution::WINDOW_ARITIES.key?(name)
      raise @engine.send(:misplaced_aggregate, call, 'aggregate in FROM') if Functions.aggregate_call?(call)

      resolve(call, [])
    end

    def record_arguments?(name, arguments)
      name == 'unnest' && arguments.length == 1 && arguments.first.type == 'record[]'
    end

    # WITH ----------------------------------------------------------------

    def plan_common_reference(source, binding, base)
      own = @common_tables[binding]
      # An expression of a write is planned by itself, for the common tables of
      # the statement around it.
      table = own || binding.table
      relation = Relation.new(**base, kind: :cte, cte: table)
      return relation unless table&.at_reference && !@planning_shape && !@expansion_off && !(own && table.expanded)

      table.expanded = true
      plan_body(table.query, ctes: binding.ctes, outer: []).each { |field, value| relation[field] = value }
      relation
    end

    def plan_with(statement, top_level: false)
      engine = @engine
      main = statement.reject { |key, _| %i[with recursive].include?(key) }
      @paged_statement = main if statement.equal?(@paged_statement)
      nested = top_level ? [] : statement[:with].map { |item| item[:name] }
      engine.planning_scope(ctes: engine.planning_ctes.dup, nested: nested) do
        tables = plan_common_tables(statement, main, top_level)
        body = plan_statement(main)
        settle_common_modes(tables)
        WithPlan.new(statement: statement, tables: tables, body: body)
      end
    end

    def settle_common_modes(tables)
      tables.each do |table|
        table.mode = if table.recursive || table.modifying then :materialize
                     elsif table.expanded then :inline
                     else table.buffered? ? :materialize : :inline
                     end
        table.at_reference = false if table.mode == :materialize
      end
    end

    def plan_common_tables(statement, main, top_level)
      items = @engine.cte_planning_order(statement)
      items.each_with_index.map do |item, index|
        references = @engine.send(:cte_reference_count, main, item[:name]) +
                     items.drop(index + 1).sum { |later| @engine.send(:cte_reference_count, later[:query], item[:name]) }
        table = CommonTable.new(name: item[:name], query: item[:query], hint: item[:materialized], references: references)
        plan_common_table(table, item, statement, main, items.length, top_level)
        table
      end
    end

    def plan_common_table(table, item, statement, main, count, top_level)
      ctes = @engine.planning_ctes
      visible = ctes.dup
      if %i[insert update delete merge].include?(table.query[:kind])
        table.modifying = true
        raise Error.new('0A000', 'data-modifying CTE has no RETURNING clause') if table.references.positive? && !table.query[:returning]
        table.plan = plan_statement(table.query)
        table.columns = common_columns(table, item, query_columns(table.query))
      elsif statement[:recursive] && @engine.send(:cte_reference_count, table.query, table.name).positive?
        plan_recursive_table(table, item, visible)
      else
        metadata = body_metadata(table.query)
        candidate = table.references == 1 && table.hint != true && !metadata[:correlated]
        table.plan = candidate ? without_expansion { plan_query(table.query) } : plan_query(table.query)
        demanded = top_level && !@planning_shape && !statement[:recursive] && count == 1 && table.hint == true &&
                   !metadata[:correlated] && single_reader_limit?(main, table)
        table.at_reference = candidate || demanded
        table.columns = common_columns(table, item, metadata[:columns])
      end
      table.binding ||= CTEs::CTEBinding.new(columns: table.columns, rows: [], query: table.query, ctes: visible, outer: @engine.planning_outer)
      @common_tables[table.binding] = table
      ctes[table.name] = table.binding
    end

    # A body planned where it is defined and again where it is read resolves its columns once.
    def body_metadata(query)
      ctes, outer = @engine.planning_ctes.transform_values(&:columns), @engine.outer_columns
      known = (@body_metadata ||= {}.compare_by_identity)[query]
      return known[2] if known && known[0] == ctes && known[1] == outer

      metadata = @engine.send(:query_metadata, query, outer)
      @body_metadata[query] = [ctes, outer, metadata]
      metadata
    end

    def without_expansion
      saved, @expansion_off = @expansion_off, true
      yield
    ensure
      @expansion_off = saved
    end

    def common_columns(table, item, columns)
      raise Error.new('42P10', 'too many CTE column names') if (item[:columns] || []).length > columns.length

      columns.each_with_index.map { |column, index| column.merge(table: table.name, name: item[:columns]&.[](index) || column[:name]) }
    end

    # The recursive term reads a population of zero; later readers see the seed.
    def plan_recursive_table(table, item, visible)
      body = table.query
      table.plan = plan_query(body[:left])
      anchor = query_columns(body[:left])
      table.recursion = @engine.planning_scope(ctes: visible.dup) { @engine.send(:resolve_recursive_cte, @engine.send(:adopt_recursive_literals, item), anchor) }
      seed = common_columns(table, item, anchor)
      added = @engine.send(:cte_search_cycle_columns, item, seed)
      table.columns = seed + added
      table.rows = 0
      table.binding = CTEs::CTEBinding.new(columns: seed + added.map { |column| column.merge(star_hidden: true) }, rows: [], ctes: visible, outer: @engine.planning_outer)
      @common_tables[table.binding] = table
      table.recursive = @engine.planning_scope(ctes: visible.merge(table.name => table.binding)) { plan_query(body[:right]) }
      table.rows = nil
      table.binding = nil
    end

    # WITH x AS MATERIALIZED (...) SELECT ... FROM x LIMIT n reads only what it
    # needs of a body that streams.
    def single_reader_limit?(main, table)
      body = table.plan
      return false unless body.is_a?(SelectPlan) && !body.aggregate && body.relations.length == 1 && @engine.pipeline_block?(body) && @engine.pipeline_base?(body)
      return false unless main[:kind] == :select && main[:limit] && !main[:distinct] && main[:having].nil?
      return false unless %i[order_by joins group_by].all? { |clause| (main[clause] || []).empty? } && main[:from]&.length == 1

      source = main[:from].first
      source[:kind] == :table && source[:name] == table.name && !source[:database] && @engine.send(:cte_reference_count, main, table.name) == 1
    end

    # SELECT --------------------------------------------------------------

    def plan_select(statement, pushed = [])
      plan = SelectPlan.new
      plan.statement = statement
      plan.relations, plan.joins = [], []
      scope, star = plan_from(plan, statement)
      frame = { statement: statement, scope: scope, star: star, aliases: output_names(statement, scope, star) }
      plan_clauses(plan, frame, pushed)
      finish_windows(plan, frame)
      plan.order.each { |slot| slot.slot = plan.order_base + slot.slot - ORDER_EXPRESSION if slot.slot >= ORDER_EXPRESSION }
      plan.limit, plan.offset = page_counts(plan, statement) || row_counts(statement)
      plan.join_group = !!statement[:native_join_group]
      plan.group_columns = group_slots(scope, star).map { |slot| scope[slot] } if plan.join_group
      prune_dependent_keys(plan, frame[:explicit_keys])
      plan.touched = touched_columns(plan)
      rewrite_plan_filters(plan)
      return plan if @planning_shape

      plan_bodies(plan)
      plan.physical = Physical.new(plan.relations.length)
      select_requested_paths(plan, statement)
      fix_page if paged?(plan) && (plan.physical.nearest || !plan.physical.existence.empty?)
      pushed.empty? ? group_before_join(plan, statement) : plan
    end

    def plan_clauses(plan, frame, pushed)
      statement, scope = frame[:statement], frame[:scope]
      raise @clause_errors[statement] if @clause_errors&.key?(statement)

      plan_grouping(plan, frame)
      @engine.send(:resolve_window_calls, statement, scope)
      plan_outputs(plan, frame)
      plan.filter = statement[:where] && compile_filter(statement[:where], scope)
      plan.filter = order_conjuncts(conjunction([plan.filter, *pushed])) unless pushed.empty?
      plan_order(plan, frame)
      @engine.send(:require_distinct_keys, statement, scope)
    rescue Error => error
      raise if error.sqlstate.start_with?('53', '54', '57')

      # A clause around this query resolves it again.
      (@clause_errors ||= {}.compare_by_identity)[statement] ||= @engine.send(:uncharged) { clause_error(plan, frame) } || error
      raise @clause_errors[statement]
    end

    # The error of the first clause that has one, in the order clauses resolve, or nil when the error is
    # between two of them.
    def clause_error(plan, frame)
      statement, scope = frame[:statement], frame[:scope]
      keys = clause_keys(frame)
      check = lambda do |node|
        calls = @engine.send(:window_nodes, node)
        calls.each { |call| @engine.send(:resolve_window_spec, call[:over], statement[:windows] || {}) if call[:over].is_a?(String) }
        # A call that its clauses do not fit comes before the columns it reads.
        compile(node, scope) if clauses?(node)
        if plan.aggregate
          resolve_names(node, scope)
          clause = { from: statement[:from], joins: statement[:joins], columns: [{ expr: node }], group_by: keys }
          @engine.send(:validate_aggregate_scope, clause, scope, true)
        end
        @engine.send(:resolve_window_calls, { windows: statement[:windows], columns: [{ expr: node }] }, scope) unless calls.empty?
        compile(node, scope)
      end
      frame[:aliases].each { |item| check.call(item[:expr]) }
      if statement[:having]
        check.call(statement[:having])
        compile_predicate(statement[:having], scope)
      end
      if statement[:where]
        @engine.send(:refuse_calls, statement[:where], scope)
        compile_predicate(statement[:where], scope)
      end
      (statement[:distinct_on] || []).each { |node| check.call(order_target(node, frame).first) }
      (statement[:order_by] || []).each { |item| check.call(order_target(item[:expr], frame).first) }
      nil
    rescue Error => error
      error
    end

    # Raises for a column, a function or a type that does not exist, outside of subqueries. The names of a
    # window come after the grouping rules.
    def resolve_names(node, scope)
      return node.each { |child| resolve_names(child, scope) } if node.is_a?(Array)
      return if !node.is_a?(Hash) || %i[subquery exists array_query].include?(node[:kind])

      compile(node, scope) if node[:kind] == :column || node[:kind] == :call && !@engine.send(:known_function_name?, node[:name])
      @engine.send(:require_cast_type, node) if node[:kind] == :cast
      # An IN or a quantified comparison holds its subquery beside its operand.
      resolve_names(node.except(:query, :over).values, scope)
    end

    def clauses?(node)
      pending = [node]
      while (current = pending.pop)
        if current.is_a?(Array)
          current.each { |child| pending << child if child.is_a?(Hash) || child.is_a?(Array) }
        elsif current.is_a?(Hash)
          return true if current[:within_group] || current[:over]
          return true if current[:kind] == :call && !Functions.aggregate_call?(current) &&
                         (current[:distinct] || current[:filter] || !(current[:order_by] || []).empty? || WindowExecution::WINDOW_ARITIES.key?(current[:name]))

          current.each { |key, child| pending << child if key != :query && (child.is_a?(Hash) || child.is_a?(Array)) }
        end
      end
      false
    end

    # The grouping keys as they are written.
    def clause_keys(frame)
      statement, scope = frame[:statement], frame[:scope]
      return [] unless statement[:group_by]

      outputs = frame[:aliases].map { |item| { alias: item[:name], expr: item[:expr] } }
      nodes = @engine.send(:resolve_group_nodes, statement.merge(columns: outputs), scope).first(statement[:group_by].length)
      @engine.send(:expand_grouping_sets, nodes).flatten(1).uniq.each do |key|
        @engine.send(:refuse_calls, key, scope)
        require_equality([compile(key, scope)])
      end
      nodes
    end

    # A lone reader of a MATERIALIZED body leaves the body as it is.
    def rewrite_plan_filters(plan)
      relation = plan.relations.first if plan.relations.length == 1
      return if relation&.kind == :cte && relation.body && relation.cte.hint

      windowed = relation&.body.is_a?(SelectPlan) && !relation.body.windows.empty?
      plan.filter = simplify_join_equalities(plan.filter, relation.columns) if plan.filter && windowed
      rewrite_filters(plan)
    end

    # The select list with stars expanded to slots of the input row.
    def output_names(statement, scope, star)
      items = statement[:columns].flat_map do |item|
        node = item[:expr]
        next [item] unless node[:kind] == :star && !node[:table]
        raise Error.new('42601', 'SELECT * requires a FROM relation') if scope.empty?

        slots = statement[:native_join_group] ? group_slots(scope, star) : star
        slots.map { |slot| { expr: slot_node(slot), alias: scope[slot][:name] } }
      end
      @engine.send(:expand_stars, items, scope).map { |item| { name: item[:alias] || @engine.send(:expression_name, item[:expr]), expr: item[:expr] } }
    rescue Error
      @engine.send(:refuse_items, statement[:columns], scope)
      raise
    end

    # The outputs of a parenthesized join: its star, then the merged keys it hides.
    def group_slots(scope, star)
      star + (scope.each_index.select { |slot| scope[slot][:qualified_only] && !scope[slot][:star_hidden] } - star)
    end

    def plan_grouping(plan, frame)
      statement, scope = frame[:statement], frame[:scope]
      plan.aggregate = !(statement[:group_by] || []).empty? || !!statement[:having] || @engine.send(:local_aggregate?, [statement[:columns], statement[:windows], statement[:distinct_on]])
      # A key may name an output by its position, which counts the columns of a star one by one.
      statement = statement.merge(columns: frame[:aliases].map { |item| { alias: item[:name], expr: item[:expr] } }) if plan.aggregate
      # A key's collation is settled before the outputs are held to the keys.
      query_columns(statement) if statement[:group_by] && @engine.send(:labeled_collations?)
      @engine.send(:validate_aggregate_scope, statement, scope, plan.aggregate)
      plan.group_keys, plan.group_expressions, plan.group_sets = [], [], []
      plan.aggregates, plan.groupings = [], []
      frame[:keys] = []
      return unless plan.aggregate

      nodes = @engine.send(:resolve_group_nodes, statement, scope)
      frame[:explicit_keys] = 0
      written = (statement[:group_by] || []).length
      implied = nodes.drop(written)
      identities = frame[:identities] = []
      plan.group_sets = @engine.send(:expand_grouping_sets, nodes).map do |set|
        set.map do |node|
          key = implied_group_slot(node, scope) if implied.any? { |other| other.equal?(node) }
          identity = key ? @engine.send(:aggregate_expression_key, key) : written_key(node, scope)
          key ||= compile(node, scope)
          position = frame[:keys].index.with_index { |prior, index| identities[index] == identity && same_written?(prior, key) }
          unless position
            position = frame[:keys].length
            frame[:keys] << key
            identities << identity
            stored = key.kind == :column && identity.first == :column && !conversion_node?(node, key.type)
            slot = stored ? key.value : plan.input_width + plan.group_expressions.length
            plan.group_expressions << key unless stored
            plan.group_keys << slot
          end
          plan.group_keys[position]
        end
      end
      explicit = nodes.first(written)
      # A key the primary key implies compares nothing: the primary key tells its groups apart.
      own = @engine.send(:expand_grouping_sets, explicit).flatten(1).map { |node| compile(node, scope) }
      require_equality(own)
      # Two keys that fold to the same are told apart in the same way.
      frame[:constant_keys] = frame[:keys].any? { |key| key.kind != :column && @engine.send(:expression_nodes, key).any? { |part| part.kind == :literal } } ||
                              frame[:keys].each_with_index.any? { |key, index| frame[:keys].index { |prior| same_written?(prior, key) } != index }
      frame[:explicit_keys] = explicit.any? { |node| %i[rollup cube grouping_sets].include?(node[:kind]) } ? frame[:keys].length : explicit.map { |node| written_key(node, scope) }.uniq.length
    end

    # A column a grouped primary key implies is grouped as its slot. A virtual
    # column's slot holds nothing: its readers expand it over the other slots.
    def implied_group_slot(node, scope)
      slot = node[:native_ordinal]
      Expression.new(kind: :column, type: scope[slot][:type], value: slot) if scope[slot][:virtual]
    end

    def plan_outputs(plan, frame)
      scope, statement = frame[:scope], frame[:statement]
      plan.windows, plan.window_keys = [], []
      frame[:definitions] = {}
      (statement[:windows] || {}).each { |name, spec| frame[:definitions][name] = @engine.send(:resolve_window_spec, spec, frame[:definitions]) }
      frame[:rewritten] = {}.compare_by_identity
      compiled = frame[:aliases].map { |item| compile_output(item[:expr], frame) }
      require_equality(compiled) if statement[:distinct] && !statement[:distinct_on]
      plan.projections = compiled.map { |expression| lift_output(expression, plan, frame) }
      plan.columns = frame[:aliases].each_with_index.map { |item, index| { name: item[:name], type: compiled[index].type } }
      plan.having = statement[:having] && plan_having(statement[:having], plan, frame)
    end

    # An expression of the select list as its own row holds it: grouping keys,
    # aggregate calls and window calls become slots.
    def lift(expression, plan, frame)
      return expression.map { |item| lift(item, plan, frame) } if expression.is_a?(Array)
      return expression unless expression.is_a?(Expression)
      return frame[:rewritten][expression] if frame[:rewritten].key?(expression)

      depth = @lift_depth || 0
      # An expanded IN list is one deep chain.
      if depth >= LIFT_STACK_SLICE
        @lift_depth = 0
        return HostRegistry.on_new_stack { lift(expression, plan, frame) }
      end
      @lift_depth = depth + 1
      frame[:rewritten][expression] = lift_node(expression, plan, frame)
    ensure
      @lift_depth = depth if depth
    end

    def lift_node(expression, plan, frame)
      extra = expression.extra.is_a?(Hash) ? expression.extra : {}
      if expression.kind == :call && extra[:over]
        plan.windows << lift_window(expression, plan, frame)
        return slot_expression(expression, ORDER_EXPRESSION + plan.windows.length - 1)
      end
      if plan.aggregate
        position = grouping_position(expression, frame)
        return slot_expression(expression, position) if position
        if expression.kind == :call && Functions.aggregate?(expression.value) || extra[:host_aggregate]
          if frame[:constant_keys]
            expression = fold(expression)
            extra = expression.extra.is_a?(Hash) ? expression.extra : {}
          end
          plan.aggregates << expression
          slot = slot_expression(expression, plan.group_keys.length + plan.aggregates.length - 1)
          # WITHIN GROUP's direct arguments read the grouped row, once per group.
          if extra[:within_group]
            direct = extra[:direct_args].is_a?(Array) ? extra[:direct_args] : (expression.args || []).reject { |argument| argument.kind == :star }
            expression.extra = extra.merge(native_group_arguments: direct.map { |argument| lift(argument, plan, frame) })
          end
          return slot
        end
        if expression.kind == :grouping
          plan.groupings << expression.args.map do |argument|
            frame[:identities].index(@engine.send(:aggregate_expression_key, argument)) || frame[:keys].index { |key| same_written?(key, argument) }
          end
          return slot_expression(expression, 2 * ORDER_EXPRESSION + plan.groupings.length - 1)
        end
      end
      return expression if expression.args.nil? || expression.args.empty?

      args = expression.args.map { |argument| lift(argument, plan, frame) }
      return expression if same_items?(args, expression.args)

      copy = expression.dup
      copy.args = args
      copy.extra = lift_metadata(expression.extra, plan, frame)
      copy
    end

    # The grouping key an expression is, by what was written: folded, 1 + 1 and 2 are one constant.
    def grouping_position(expression, frame)
      return frame[:identities].index(@engine.send(:aggregate_expression_key, expression)) if frame[:constant_keys]

      frame[:keys].index { |key| same_written?(key, expression) } unless expression.kind == :literal
    end

    # Compiles an expression that is then lifted to the grouped row. A key is NULL where a grouping set
    # leaves it out, so with a constant in one nothing folds before the keys are found.
    def compile_output(node, frame) = frame[:constant_keys] ? resolve(node, frame[:scope]) : compile(node, frame[:scope])

    def lift_output(expression, plan, frame)
      lifted = lift(expression, plan, frame)
      frame[:constant_keys] ? fold(lifted) : lifted
    end

    # The conjuncts are ordered over the grouped row, where an aggregate is a value and no work.
    def plan_having(node, plan, frame)
      condition = compile_predicate(node, frame[:scope])
      condition = resolve(node, frame[:scope]) if frame[:constant_keys]
      order_conjuncts(lift_output(condition, plan, frame))
    end

    # Metadata may repeat an operand; it is lifted once.
    def lift_metadata(value, plan, frame)
      case value
      when Expression then frame[:rewritten].key?(value) ? frame[:rewritten][value] : value
      when Array then value.map { |item| lift_metadata(item, plan, frame) }
      when Hash then value.transform_values { |item| item.is_a?(Hash) ? item : lift_metadata(item, plan, frame) }
      else value
      end
    end

    def slot_expression(expression, slot)
      result = Expression.new(kind: :column, type: expression.type, value: slot)
      %i[@native_collation @record_fields].each do |name|
        result.instance_variable_set(name, expression.instance_variable_get(name)) if expression.instance_variable_defined?(name)
      end
      result
    end

    def lift_window(expression, plan, frame)
      spec = @engine.send(:resolve_window_spec, expression.extra[:over], frame[:definitions])
      arguments = (expression.args || []).reject { |argument| argument.kind == :star }.map { |argument| lift_output(argument, plan, frame) }
      partition = spec[:partition_by].map { |node| window_slot(lift_output(compile_output(node, frame), plan, frame), plan) }
      order = spec[:order_by].map do |item|
        key = lift_output(compile_output(item[:expr], frame), plan, frame)
        OrderSlot.new(window_slot(key, plan), descending?(item), nulls_first?(item), order_collation(key, item[:expr], frame[:scope]))
      end
      filter = expression.extra[:filter_expr] && lift_output(expression.extra[:filter_expr], plan, frame)
      Window.new(call: expression, partition: partition, order: order, arguments: arguments, filter: filter, frame: spec[:frame])
    end

    def window_slot(expression, plan)
      # The slot of an order key names its collation.
      expression = expression.args.first while expression.kind == :collate
      return expression.value if expression.kind == :column

      plan.window_keys << expression
      3 * ORDER_EXPRESSION + plan.window_keys.length - 1
    end

    # Window keys, window results and GROUPING masks get their slots once the
    # widths before them are known.
    def finish_windows(plan, _frame)
      groupings = plan.group_keys.length + plan.aggregates.length
      results = plan.window_base + plan.window_keys.length
      place = lambda do |slot|
        case slot / ORDER_EXPRESSION
        when 1 then results + slot % ORDER_EXPRESSION
        when 2 then groupings + slot % ORDER_EXPRESSION
        when 3 then plan.window_base + slot % ORDER_EXPRESSION
        else slot
        end
      end
      seen = {}.compare_by_identity
      expressions = plan.projections + plan.order_expressions + plan.window_keys + [plan.having].compact +
                    plan.windows.flat_map { |window| window.arguments + [window.filter].compact }
      expressions.each do |expression|
        @engine.send(:expression_nodes, expression).each do |node|
          next if node.kind != :column || seen.key?(node) || node.value < ORDER_EXPRESSION

          seen[node] = true
          node.value = place.call(node.value)
        end
      end
      plan.windows.each do |window|
        window.partition.map!(&place)
        window.order.each { |slot| slot.slot = place.call(slot.slot) }
      end
    end

    # ORDER BY ------------------------------------------------------------

    def descending?(item) = !!(item[:descending] || item[:direction].to_s == 'desc' || item[:desc])

    def nulls_first?(item)
      case item[:nulls]&.to_s
      when 'first' then true
      when 'last' then false
      else descending?(item)
      end
    end

    # [syntax node, explicit collation] an ORDER BY or DISTINCT ON key names:
    # an output column by position or name, or an expression over the input.
    def order_target(node, frame)
      collation = nil
      while node[:kind] == :collate
        collation ||= node[:name]
        node = node[:expr]
      end
      # Only DISTINCT ON's key, and an ORDER BY it is held to, are places of these errors.
      position = SourcePosition.of(node) if frame[:statement][:distinct_on]
      if node[:kind] == :literal && node[:value].is_a?(Integer) && collation.nil?
        raise Error.new('42P10', 'ORDER BY position is not in select list', position: position) unless node[:value].between?(1, frame[:aliases].length)

        node = own_subqueries(frame[:aliases][node[:value] - 1][:expr])
      elsif node[:kind] == :column && !node[:table] && !node.key?(:native_ordinal) && collation.nil?
        named = frame[:aliases].select { |item| item[:name] == node[:name] }
        if named.length > 1 && !@engine.send(:same_outputs?, named.map { |item| item[:expr] }) { |expr| resolve(expr, frame[:scope]) }
          raise Error.new('42702', 'ORDER BY name is ambiguous', position: position)
        end

        node = own_subqueries(named.first[:expr]) unless named.empty?
      end
      return [node, collation] unless node[:kind] == :collate

      [node[:expr], collation || node[:name]]
    end

    # Casts to these types stay conversions, whatever they are applied to.
    def conversion_node?(node, type)
      node[:kind] == :cast && (%w[bpchar interval].include?(type) || type.end_with?('[]') || Types::RANGES.key?(type))
    end

    # What keys are matched by: the expression as written, before it folds.
    def written_key(node, scope) = @engine.send(:aggregate_expression_key, resolve(node, scope))

    def plan_order(plan, frame)
      plan.order, plan.order_expressions = [], []
      items = (frame[:statement][:order_by] || []).map { |item| [order_target(item[:expr], frame), item] }
      items, plan.distinct_on = distinct_on_order(items, frame) if frame[:statement][:distinct_on]
      plan.distinct = !!frame[:statement][:distinct] && plan.distinct_on.nil?
      items.each do |(node, collation), item|
        expression = resolve(node, frame[:scope])
        # Only a key written as a column is one a scan can give in order (planner.md §3.7).
        written = expression.kind == :column && node[:kind] != :cast
        expression = fold(expression) unless frame[:constant_keys]
        @engine.require_ordering(expression.type, expression.instance_variable_get(:@record_fields))
        if collation && !@engine.send(:collatable_type?, expression.type) && !%w[null unknown].include?(expression.type)
          raise Error.new('42804', "collations are not supported by type #{expression.type}")
        end
        @engine.send(:resolve_collation, collation) if collation
        lifted = lift_output(expression, plan, frame)
        name = collation || order_collation(expression, node, frame[:scope])
        # A cast that changes nothing is still an expression key (grammar.md §10).
        slot = if written
          lifted.value
        else
          plan.order_expressions << lifted
          ORDER_EXPRESSION + plan.order_expressions.length - 1
        end
        plan.order << OrderSlot.new(slot, descending?(item), nulls_first?(item), name == 'C' ? nil : name)
      end
    end

    def order_collation(expression, _node, scope)
      label = expression.instance_variable_get(:@native_collation)
      name = label&.name
      name ||= scope[expression.value][:collation] if expression.kind == :column && expression.value < scope.length
      name == 'C' ? nil : name
    end

    # The effective sort keys of DISTINCT ON, and how many of them it groups by.
    def distinct_on_order(items, frame)
      identity = lambda do |(node, collation)|
        [written_key(node, frame[:scope]), collation]
      end
      keys = frame[:statement][:distinct_on].map { |node| order_target(node, frame) }
      identities = keys.map(&identity)
      matched = {}
      skipped = false
      prefix = 0
      mismatch = lambda do |index|
        position = @engine.expression_location(frame[:statement][:distinct_on][index], frame[:scope])
        raise Error.new('42P10', 'SELECT DISTINCT ON expressions must match initial ORDER BY expressions', position: position)
      end
      items.each do |target, _|
        written = identity.call(target)
        hits = identities.each_index.select { |index| DeepStack.same?(identities[index], written) }
        hits.each { |index| matched[index] = true }
        if hits.empty? then skipped = true
        elsif skipped then mismatch.call(hits.first)
        else prefix += 1
        end
      end
      effective = items.dup
      keys.each_with_index do |target, index|
        next if matched[index] || identities.first(index).any? { |earlier| DeepStack.same?(earlier, identities[index]) }

        mismatch.call(index) if skipped
        effective << [target, {}]
        prefix += 1
      end
      [effective, prefix]
    end

    # Columns read --------------------------------------------------------

    # Which columns of each relation the plan reads.
    def touched_columns(plan)
      width = plan.input_width
      touched = Array.new(width, false)
      read = ->(expression, *) { touch_expression(expression, touched, width) if expression }
      read.call(plan.filter)
      plan.joins.each { |join| read.call(join.on) }
      if plan.aggregate
        plan.group_keys.each { |slot| touched[slot] = true if slot < width }
        plan.group_expressions.each(&read)
        plan.aggregates.each do |call|
          direct = call.extra[:native_group_arguments]
          (call.args || []).each { |argument| read.call(argument) } unless direct && !call.extra[:direct_args].is_a?(Array)
          read.call(call.extra[:filter_expr])
          (call.extra[:aggregate_order] || []).each { |argument, _| read.call(argument) }
          # The supported cores mark a direct argument's grouped slot as if it were an input column.
          direct&.each(&read)
        end
      else
        (plan.projections + plan.order_expressions + plan.window_keys).each(&read)
        plan.order.each { |slot| touched[slot.slot] = true if slot.slot < width }
        plan.windows.each do |window|
          (window.partition + window.order.map(&:slot)).each { |slot| touched[slot] = true if slot < width }
          window.arguments.each(&read)
          read.call(window.filter)
        end
      end
      plan.relations.each do |relation|
        relation.function&.arguments&.each { |argument| touch_outer(argument, 0, touched, width) }
        touch_plan(relation.body, 0, touched, width) if relation.lateral && relation.body
      end
      plan.relations.map { |relation| touched[relation.range] }
    end

    def touch_expression(expression, touched, width)
      @engine.send(:expression_nodes, expression).each do |node|
        touched[node.value] = true if node.kind == :column && node.value < width
        touch_subplan(node, 0, touched, width)
      end
    end

    # A correlated subquery reads this row as its outer level `depth`.
    def touch_subplan(node, depth, touched, width)
      body = node.extra.is_a?(Hash) && node.extra[:native_subplan]
      touch_plan(body, depth, touched, width) if body
    end

    def touch_outer(expression, depth, touched, width)
      @engine.send(:expression_nodes, expression).each do |node|
        touched[node.value[1]] = true if node.kind == :outer && node.value[0] == depth && node.value[1] < width
        touch_subplan(node, depth + 1, touched, width)
      end
    end

    def touch_plan(plan, depth, touched, width)
      HostRegistry.nested_level(self, :@touch_depth) do
        plan_expressions(plan).each { |expression, levels| touch_outer(expression, depth + levels, touched, width) }
        child_plans(plan).each { |child, levels| touch_plan(child, depth + levels, touched, width) }
      end
    end

    # The plan reads the row directly around it, or (unless `exact`) any further out.
    def reads_outer?(plan, depth = 0, exact: false)
      HostRegistry.nested_level(self, :@outer_depth) do
        plan_expressions(plan).any? { |expression, levels| expression_reads_outer?(expression, depth + levels, exact) } ||
          child_plans(plan).any? { |child, levels| reads_outer?(child, depth + levels, exact: exact) }
      end
    end

    # A subquery's plan reads one of the `levels` rows around it, itself or
    # through a common table read where it stands.
    def reads_enclosing_row?(body, levels)
      return true if reads_outer?(body)

      common_tables_read(body).any? do |table|
        !table.buffered? && table.binding && reads_outer?(table.plan, [table.binding.outer.length - levels, 0].max)
      end
    end

    def common_tables_read(plan)
      own = plan.is_a?(SelectPlan) ? plan.relations.filter_map { |relation| relation.cte unless relation.scope } : []
      own.flat_map { |table| [table, *common_tables_read(table.plan)] } + child_plans(plan).flat_map { |child, _| common_tables_read(child) }
    end

    def expression_reads_outer?(expression, depth, exact)
      @engine.send(:expression_nodes, expression).any? do |node|
        next true if node.kind == :outer && (exact ? node.value[0] == depth : node.value[0] >= depth)

        body = node.extra.is_a?(Hash) && node.extra[:native_subplan]
        body && reads_outer?(body, depth + 1, exact: exact)
      end
    end

    # What running a plan leaves behind where its results are forgotten (cost.md §6.1): :lasting for a volatile
    # call or the code of a host aggregate, :pattern for a pattern that the statement has paid for, else :nothing.
    def plan_leaves(plan)
      HostRegistry.nested_level(self, :@leaves_depth) do
        found = plan_expressions(plan).flat_map { |expression, _| @engine.send(:expression_nodes, expression).map { |node| node_leaves(node) } }
        if plan.is_a?(SelectPlan)
          found << :lasting if plan.aggregates.any? { |call| call.extra[:host_aggregate] }
          found.concat(plan.relations.filter_map(&:function).map { |function| function_leaves(function) })
        end
        found.concat(child_plans(plan).map { |child, _| plan_leaves(child) })
        %i[lasting pattern].find { |left| found.include?(left) } || :nothing
      end
    end

    def node_leaves(node)
      extra = node.extra.is_a?(Hash) ? node.extra : {}
      return extra[:body_leaves] if extra[:native_subplan]
      case node.kind
      when :call then FunctionCatalog::VOLATILITY[node.value]&.any? { |_, volatility| volatility == 'volatile' } ? :lasting : :nothing
      when :host_call, :host_cast then node.value.volatility == :volatile ? :lasting : :nothing
      when :regex_operator, :regex_function then extra[:program] || extra[:matcher] ? :pattern : :nothing
      else :nothing
      end
    end

    # A function in FROM has no node of its own. Its pattern is constant where its arguments are.
    def function_leaves(function)
      return :lasting if @engine.host_function_name?(function.name)
      function.name.start_with?('regexp_') && function.arguments.drop(1).all? { |argument| argument.kind == :literal && argument.value } ? :pattern : :nothing
    end

    # Every expression a plan evaluates itself, with the outer levels its place adds.
    def plan_expressions(plan)
      case plan
      when SelectPlan
        [plan.filter, plan.having, *plan.joins.map(&:on), *plan.group_expressions, *plan.projections, *plan.order_expressions,
         *plan.window_keys, *plan.windows.flat_map { |window| [*window.arguments, window.filter] },
         *plan.aggregates.flat_map { |call| [*call.args, call.extra[:filter_expr], *(call.extra[:aggregate_order] || []).map(&:first)] }]
          .grep(Expression).map { |expression| [expression, 0] } +
          plan.relations.select(&:function).flat_map { |relation| relation.function.arguments.map { |argument| [argument, relation.lateral ? 1 : 0] } }
      when ValuesPlan then plan.rows.flatten.map { |expression| [expression, 0] }
      else []
      end
    end

    # The plans under a plan, with the outer levels each adds.
    def child_plans(plan)
      case plan
      when SelectPlan then plan.relations.filter_map { |relation| [relation.body, relation.lateral ? 1 : 0] if relation.body }
      when SetPlan then [[plan.left, 0], [plan.right, 0]]
      when WithPlan then plan.tables.flat_map { |table| [table.plan, table.recursive] }.compact.map { |body| [body, 0] } + [[plan.body, 0]]
      else []
      end
    end
  end
end
