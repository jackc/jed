# frozen_string_literal: true

module JedNative
  # Runs plans. A block (SELECT) reads its relations, joins and filters them,
  # then groups, computes windows, sorts, dedups and projects; plan_streams.rb
  # holds the lanes that pull rows through one at a time instead.
  module PlanExecution
    # What one statement's plans share while they run: the rows of common
    # tables and the enclosing rows their WITH ran under, by CommonTable; the
    # EXISTS probes of the blocks being run, by expression; and the profile
    # EXPLAIN ANALYZE reads. `pending` is the plan of the statement about to be
    # dispatched, `write` that of the write being run.
    # `statement` is the plan the run is of. `recalls` and `joins` hold what the bodies of correlated
    # subqueries keep from one run to the next (correlated_bodies.rb, kept_joins.rb).
    PlanRun = Struct.new(:common, :frames, :existence, :profile, :statement, :pending, :write, :source_calls, :recalls, :joins)

    # What execution derives from a SelectPlan once.
    BlockFacts = Struct.new(:filters, :orders, :labels, :mask, :windows, :deferrable, :tests, :programs, keyword_init: true)

    # A statement's plans, good while everything they were resolved against is
    # unchanged. Each serves the parameters its planner would read alike. `programs`
    # is where they find the column programs of the last one (plan_columns.rb). `reads` names the tables the
    # statement reads, nil for one that may read any. `admitted` says that the statement has run, so that
    # every check of it that no parameter can change has passed. `rested` names the tables whose current
    # version the plans wait for (plan_renewal.rb), nil for none.
    CachedPlans = Struct.new(:types, :context, :tables, :reads, :views, :names, :outer, :plans, :programs, :admitted, :rested) do
      # The kept plan that serves the parameters.
      def serving(params)
        counts = {}
        custom = plans.find { |known| known.planner.same_reads?(params, counts) }
        return unless custom
        if custom.planner.pages?
          page = custom.planner.paged(custom.plan, params)
          # EXPLAIN lines name the blocks of the plan they were made of.
          custom.plan, custom.renderings = page, [] unless page.equal?(custom.plan)
        end
        custom
      end
    end
    # `renderings` are its EXPLAIN lines, each with the planner that estimated
    # them: an estimate can read more of a parameter than the choice did.
    CustomPlan = Struct.new(:planner, :plan, :renderings)
    Rendering = Struct.new(:planner, :lines, :choices)
    CUSTOM_PLANS = 8

    def accounts_memory? = !@query_memory.nil?

    def select(statement)
      if (plan = @plan_run&.pending)
        @plan_run.pending = nil
        adopt_source_literals(plan, statement) if @plan_run.write
        return with_read_tables do
          run_query_sources(plan) unless @plan_run.write
          execute_plan(plan, root: root_output?)
        end
      end
      return super if @query_planner
      captured, @captured_read = @captured_read, nil
      return with_read_tables { run_plan(captured.plan, root: root_output?, profile: captured.profile) } if captured
      with_read_tables do
        result = run_plan(execution_plan(statement), root: root_output?)
        @native_execution_plans[statement]&.admitted = true
        result
      end
    end

    # An INSERT reads the bare string literals of its source as values of the
    # columns they are written to.
    def adopt_source_literals(plan, statement)
      plan = plan.body while plan.is_a?(QueryPlan::WithPlan)
      return unless plan.is_a?(QueryPlan::SelectPlan) && statement[:columns]&.length == plan.projections.length
      statement[:columns].zip(plan.statement[:columns]).each_with_index do |(item, planned), index|
        next if item.equal?(planned) || item[:expr][:kind] != :literal
        plan.projections[index] = compile(item[:expr], [])
        plan.columns[index] = plan.columns[index].merge(type: item[:expr][:type])
      end
    end

    # The parts of a writing WITH all read the tables as they were before it.
    def with_read_tables
      return yield unless @underway.cte_read_tables
      working, @tables = @tables, @underway.cte_read_tables
      begin
        yield
      ensure
        @tables = working
      end
    end

    # An INSERT is planned when it is explained, or for the key-bound sources of
    # subqueries in the clauses after its rows or in the view it goes through.
    def insert(statement)
      return run_write { super } if @plan_run&.pending.is_a?(QueryPlan::MutationPlan)
      return super unless host_subquery?({ clauses: [statement[:returning], statement[:on_conflict]].flatten }) || view_subquery?(statement[:table])
      plan_write(statement) { super }
    end

    def update(statement) = plan_write(statement) { super }
    def delete(statement) = plan_write(statement) { super }

    def plan_write(statement, &)
      return run_write(&) if @plan_run&.pending.is_a?(QueryPlan::MutationPlan)
      enclosing, plan = @plan_run, execution_plan(statement)
      begin
        @plan_run = new_plan_run(plan, nil)
        @plan_run.pending = plan
        run_write(&)
      ensure
        @plan_run = enclosing
      end
    end

    # Runs a write whose plan is chosen. Its source, which it reads before any
    # other query, runs from that plan too.
    def run_write
      plan = @plan_run.pending
      enclosing, before = @plan_run.write, @session_cost.total
      @plan_run.write = plan
      @plan_run.pending = (plan.source unless plan.source&.statement.equal?(plan.statement))
      run_write_sources(plan)
      result = yield
      @plan_run.profile&.record(plan, :mutation, @session_cost.total - before)
      result
    ensure
      @plan_run.write, @plan_run.pending = enclosing, nil if plan
    end

    def with_mutation(statement)
      return execute_pending(statement) if @plan_run&.pending
      return super if @query_planner || !@outer.empty? || !@ctes.empty?
      plan = execution_plan(statement)
      return super unless executable_plan?(plan)
      analyzed(plan, nil) { execute_pending(statement) }
    end

    def execute_pending(_statement)
      plan, @plan_run.pending = @plan_run.pending, nil
      execute_plan(plan)
    end

    # Runs a statement whose plan is chosen.
    def analyzed(plan, profile)
      raise Error.new('0A000', 'EXPLAIN ANALYZE of this plan is not supported') unless executable_plan?(plan)
      enclosing = @plan_run
      @plan_run = new_plan_run(plan, profile)
      @plan_run.pending = plan
      yield
    ensure
      @plan_run = enclosing
    end

    def new_plan_run(plan, profile)
      PlanRun.new({}.compare_by_identity, {}.compare_by_identity, {}.compare_by_identity, profile, plan)
    end

    # Runs a statement's plan. The rows of a root plan go to the host as they
    # are produced; any other plan's are collected.
    def run_plan(plan, root: false, profile: nil)
      enclosing = @plan_run
      @plan_run = new_plan_run(plan, profile)
      @plan_run.common, @plan_run.frames = enclosing.common, enclosing.frames if enclosing
      run_query_sources(plan)
      execute_plan(plan, root: root)
    ensure
      @plan_run = enclosing
    end

    def execution_plan(statement) = custom_plan(statement).plan

    # The plan kept for a statement under the bound parameters.
    def custom_plan(statement)
      @native_execution_plans ||= {}.compare_by_identity
      types = @native_binding_types
      context = read_plan_context
      unless (cached = current_plans(statement, types, context))
        StatementMemory.make_room(@native_execution_plans, statement)
        cached = @native_execution_plans[statement] =
          CachedPlans.new(types, context, @tables.dup, tables_read(statement), @views.dup, @ctes.dup, @outer.map(&:first), [], [], false)
      end
      known = cached.serving(@params)
      return known if known
      # Deriving the output's collations finds the ones that conflict, and where.
      query_metadata(statement) if labeled_collations?
      planner = QueryPlanner.new(self, @params)
      plan = write_plan(planner, statement, types, context) || planner.plan(statement)
      plan.programs = cached.programs if plan.is_a?(QueryPlan::SelectPlan)
      cached.plans.shift if cached.plans.length >= CUSTOM_PLANS
      CustomPlan.new(planner, plan, []).tap { |custom| cached.plans << custom }
    end

    # The plans kept for a statement, if everything they were resolved against is unchanged.
    def current_plans(statement, types = @native_binding_types, context = read_plan_context)
      cached = @native_execution_plans[statement]
      cached if cached && cached.types == types && cached.context == context && same_tables?(cached) &&
                same_objects?(cached.views, @views) && same_objects?(cached.names, @ctes) && same_scopes?(cached.outer)
    end

    # A table that the statement does not read may have other rows, but not another definition: an
    # expression can name its row type.
    # `resting` leaves plans over a replaced table for the statement's next run.
    def same_tables?(cached, resting: false)
      tables, reads = cached.tables, cached.reads
      return false unless tables.length == @tables.length
      tables.each do |name, table|
        current = @tables[name]
        next if current.equal?(table)
        return false if current.nil?
        if table.is_a?(PlanRenewal::RestedTable) || reads&.key?(name)
          next if rest_plans(cached, name)
          return false
        end
        return false if reads.nil? || !current[:columns].equal?(table[:columns])
        # The older version would keep its pages alive.
        tables[name] = current
      end
      resting || cached.rested.nil? || wake_plans(cached)
    end

    # The names of the tables a query reads, or nil when it could read any: a write, or one that reads the
    # catalog or a view.
    def tables_read(statement)
      return unless CursorExecution::CURSOR_KINDS.include?(statement[:kind])
      reads, pending = {}, [statement]
      while (node = pending.pop)
        next node.each { |item| pending << item if item.is_a?(Hash) || item.is_a?(Array) } if node.is_a?(Array)
        if node[:kind] == :table
          return if introspection_relation?(node[:name]) || @views.key?(node[:name])
          reads[node[:name]] = reads[node[:name].to_s.delete_prefix('main.')] = true
        end
        node.each_value { |value| pending << value if value.is_a?(Hash) || value.is_a?(Array) }
      end
      reads unless Session.statement_writes?(statement)
    end

    # The plan of an UPDATE or a DELETE that runs again. Its table has other rows after each run, which
    # drops the plan above, but its expressions last as long as the table's definition.
    def write_plan(planner, statement, types, context)
      return unless %i[update delete].include?(statement[:kind]) && @outer.empty? && @ctes.empty?
      @native_lasting_writes ||= {}.compare_by_identity
      kept_types, kept_context, kept = @native_lasting_writes[statement]
      plan = planner.renew(*kept) if kept && kept_types == types && kept_context == context
      return plan if plan
      plan = planner.plan(statement)
      StatementMemory.make_room(@native_lasting_writes, statement)
      kept = planner.lasting_part(plan)
      kept ? @native_lasting_writes[statement] = [types, context, kept] : @native_lasting_writes.delete(statement)
      plan
    end

    # What EXPLAIN shows of a kept plan, for the bound parameters.
    def plan_rendering(custom)
      known = custom.renderings.find { |rendering| rendering.planner.same_reads?(@params) }
      return known if known
      planner = custom.planner.fork(@params).tap(&:fix_page)
      lines = planner.describe(custom.plan)
      custom.renderings.shift if custom.renderings.length >= CUSTOM_PLANS
      Rendering.new(planner, lines, planner.plan_choices(custom.plan) || []).tap { |rendering| custom.renderings << rendering }
    end

    def same_objects?(left, right)
      left.equal?(right) || left.length == right.length && (left.empty? || left.all? { |name, object| object.equal?(right[name]) })
    end

    def same_scopes?(scopes)
      scopes.length == @outer.length && scopes.each_with_index.all? { |scope, level| scope.equal?(@outer[level].first) }
    end

    # Only the statement's own query yields rows to a cursor, from the stack it began on.
    def execute_plan(plan, root: false)
      return execute_profiled(plan, root) if root
      HostRegistry.nested_level(self, :@execution_depth) { execute_profiled(plan, false) }
    end

    # Runs one plan, under the profile only the first time.
    def execute_profiled(plan, root)
      profile = @plan_run.profile or return execute_in_scope(plan, root)
      return unprofiled { execute_in_scope(plan, root) } unless profile.enter(plan)
      relation = execute_in_scope(plan, root)
      profile.leave(relation.rows.length)
      relation
    end

    # Runs work whose steps EXPLAIN does not show.
    def unprofiled
      profile, @plan_run.profile = @plan_run.profile, nil
      yield
    ensure
      @plan_run.profile = profile
    end

    def execute_in_scope(plan, root)
      in_memory_scope(plan) do
        case plan
        when QueryPlan::SelectPlan then execute_select(plan, root)
        when QueryPlan::SetPlan then execute_set(plan)
        when QueryPlan::ValuesPlan then execute_values(plan)
        when QueryPlan::WithPlan then execute_with(plan)
        end
      end
    end

    # Runs one plan in a memory scope of its own. What it returns stays
    # reserved, by the scope around it; everything else is released.
    def in_memory_scope(plan)
      if @query_memory
        context = { statement: plan.statement, depth: @query_memory_contexts.length, owners: [] }
        @query_memory_contexts << context
      end
      result = yield
    ensure
      if context
        output = result&.instance_variable_get(:@native_memory_owner)
        context[:owners].each { |owner| query_memory_release(owner) unless owner.equal?(output) }
        @query_memory_contexts.pop
        @query_memory_contexts.last&.dig(:owners)&.push(output) if output
      end
    end

    # Query compositions --------------------------------------------------

    def execute_values(plan)
      owner = query_memory_owner if @query_memory
      types = plan.output_types
      rows = plan.rows.map do |expressions|
        charge_checked
        row = expressions.each_with_index.map { |expression, index| cast_value(evaluate(expression, []), types[index]) }
        query_memory_add_row(owner, row) if owner
        row
      end
      relation = Relation.new(columns: plan.columns, rows: rows)
      query_memory_attach(relation, owner) if owner
      relation
    end

    def execute_set(plan)
      enclosing, @underway.executing_set = @underway.executing_set, plan
      relation = select_set(plan.statement)
      labeled_collations? ? decorate_collation_relation(relation, plan.columns) : relation
    ensure
      @underway.executing_set = enclosing
    end

    # An arm of the set operation being run. Where a bare literal took the
    # other arm's type, its values are read as that type.
    def select_arm(statement, side)
      return super unless @underway.executing_set
      set = @underway.executing_set
      arm = set.public_send(side)
      begin
        @underway.executing_set = nil
        relation = execute_plan(arm)
      ensure
        @underway.executing_set = set
      end
      written = set.statement[side]
      return relation if written.equal?(statement[side]) || !written[:columns]
      types = query_metadata(statement[side], outer_columns)[:columns].map { |column| column[:type] }
      adopted = types.each_index.reject { |index| types[index] == relation.columns[index][:type] }
      adopted.each { |index| relation.columns[index] = relation.columns[index].merge(type: types[index]) }
      relation.rows.each { |row| adopted.each { |index| row[index] = cast_value(row[index], types[index], source_type: 'text') } }
      relation
    end

    def execute_with(plan)
      names = @ctes
      @ctes = names.dup if (writes = plan.body.is_a?(QueryPlan::MutationPlan) || plan.tables.any?(&:modifying))
      plan.tables.each { |table| @plan_run.frames[table] = @outer.dup }
      plan.tables.each do |table|
        before = @session_cost.total
        execute_common_table(table, plan) if table.modifying || table.mode == :materialize && table.references.positive?
        rows = @plan_run.common[table]&.rows
        @plan_run.profile&.record(table, :common_table, @session_cost.total - before, output: rows&.length)
        bind_common_table(table, rows) if writes
      end
      result = nested_execution do
        next execute_body_write(plan) if plan.body.is_a?(QueryPlan::MutationPlan)
        run_query_sources(plan.body, within: true) if plan.equal?(@plan_run.statement)
        execute_plan(plan.body)
      end
      guard_statement_total
      result
    ensure
      @ctes = names
      plan.tables.each { |table| @plan_run.common.delete(table) }
    end

    # The write a WITH applies to.
    def execute_body_write(plan)
      @plan_run.pending = plan.body
      dispatch(plan.statement.reject { |key, _| %i[with recursive].include?(key) })
    end

    def execute_common_table(table, plan)
      @plan_run.common[table] =
        if table.modifying
          @plan_run.pending = table.plan
          Relation.new(columns: table.columns, rows: nested_execution { dispatch(table.query) }.rows)
        elsif table.recursive then execute_recursive_table(table, plan)
        else nested_execution { execute_plan(table.plan) }
        end
      guard_statement_total
    end

    # A write's own expressions still find common tables by name.
    def bind_common_table(table, rows)
      @ctes[table.name] = if rows
                            CTEs::CTEBinding.new(columns: table.columns, rows: rows, table: table,
                                                 side_effect: table.modifying && !table.query[:returning])
                          else
                            CTEs::CTEBinding.new(columns: table.columns, query: table.query, ctes: @ctes.dup, outer: @outer.dup,
                                                 native_body_pushable: table.references == 1, table: table)
                          end
    end

    # The recursive term reads the rows its last run added (recursive-cte.md §4).
    def execute_recursive_table(table, plan)
      anchor = nested_execution { execute_plan(table.plan) }
      guard_statement_total
      term = recursive_term(table)
      earlier = @query_memory ? plan.tables.take_while { |other| !other.equal?(table) }.filter_map { |other| @plan_run.common[other]&.rows } : []
      shared = earlier.sum { |rows| rows.sum { |row| query_memory_row_bytes(row) } }
      grow_recursive_table(table.query[:all], table.recursion, anchor, shared) do |working|
        @plan_run.common[table] = working
        correlated_result(term) || nested_execution { execute_plan(term) }
      end
    end

    # The plan of a recursive term, with the SEARCH and CYCLE columns of the
    # working row passed on after its own.
    def recursive_term(table)
      added = table.recursion[:added]
      return table.recursive if added.empty?
      term = table.recursive
      term = term.body while term.is_a?(QueryPlan::WithPlan)
      return table.recursive if term.columns.length > table.recursion[:columns].length
      relation = term.relations.find { |source| source.cte.equal?(table) }
      first = relation.width - added.length
      added.each_with_index do |column, index|
        term.projections << Expression.new(kind: :column, type: column[:type], value: relation.offset + first + index)
        term.columns << column
        term.touched[term.relations.index(relation)][first + index] = true
      end
      table.recursive
    end

    # Subqueries ----------------------------------------------------------

    # The rows of an uncorrelated subquery, which runs once for a statement and
    # again only when a common table it reads has.
    def hoisted_query(query, body = nil)
      return super(query) unless body && @plan_run
      hoisted(query, plan_scope(body)) { nested_execution { metered_body { unprofiled { execute_plan(body) } } } }
    end

    # The materialized common tables a plan reads from around it.
    def plan_scope(body)
      return Subqueries::EMPTY_SCOPE if @plan_run.common.empty?
      @plan_run.common.filter_map { |table, relation| relation.object_id if reads_common_table?(body, table) }
    end

    def reads_common_table?(body, table)
      cte_reference_count(body.statement, table.name).positive?
    end

    # Runs the body of a subquery that reads the row around it.
    def correlated_query(expression)
      body = expression.extra[:native_subplan]
      body && @plan_run ? metered_body { unprofiled { execute_plan(body) } } : super
    end

    # The rows of a membership source that has already run, or nil.
    def membership_rows(expression)
      data = expression.extra
      return data[:rows] if data[:rows]
      body = data[:native_subplan]
      return unless body && @plan_run && !data[:correlated]
      rows = @subquery_hoists[expression.value]&.[](plan_scope(body))&.rows
      rows && operand_members(expression, rows)
    end

    # Key-bound sources run before the block reads a row, those of the ON clauses first (cost.md §3).
    def run_block_sources(plan)
      plan.joins.each { |join| run_key_bound_sources(join.on) if join.on }
      return unless plan.filter
      profile = @plan_run.profile
      profile&.at(:filter) if plan.residual_filter
      run_key_bound_sources(plan.filter)
      profile&.at_root
    end

    # Blocks --------------------------------------------------------------

    def execute_select(plan, root)
      block_facts(plan)
      run_block_sources(plan)
      output = SelectOutput.new(self, plan, root && !collects_output?(plan), block_code(plan))
      with_scratch(plan) { with_existence_probes(plan) { execute_lane(plan, output) || execute_stages(plan, output) } }
      @paths&.project(output.rows.length) unless plan.distinct
      output.relation
    ensure
      forget_inputs(plan)
    end

    # The first lane that takes the block runs it.
    def execute_lane(plan, output)
      return if plan.contradiction?
      if plan.physical.nearest then stream_nearest(plan, output)
      elsif streaming_set?(plan) then stream_set(plan, output)
      elsif streaming_block?(plan) then stream_block(plan, output)
      elsif streaming_sort?(plan) then column_sort(plan, output) || stream_sort(plan, output)
      elsif plan.physical.join_primary_order then stream_join(plan, output)
      elsif streaming_windows?(plan) then stream_windows(plan, output)
      elsif projects_columns?(plan) then project_columns(plan, output)
      elsif projects_scan?(plan) || projects_slots?(plan) && reads_index?(plan) then project_scan(plan, output)
      elsif sorts_scan?(plan) then column_sort(plan, output)
      elsif distinct_scan?(plan) then column_distinct(plan, output)
      else stream_pipeline(plan, output)
      end
    end

    def block_facts(plan)
      cached = plan.execution
      return cached if cached
      [plan.filter, plan.residual_filter, plan.having, *plan.relations.each_index.map { |index| plan.relation_filter(index) },
       *plan.joins.flat_map.with_index { |join, index| [join.on, plan.join_on(index)] }].each { |filter| mark_filter_conjunction(filter) }
      mark_nested_checkpoints(plan.projections)
      mark_nested_checkpoints(plan.order_expressions)
      mark_nested_checkpoints(plan.group_expressions)
      [plan.residual_filter, plan.having, *plan.joins.each_index.map { |index| plan.join_on(index) }].compact.each { |filter| mark_nested_checkpoint(filter, false) }
      filters = plan.relations.each_with_index.map do |relation, index|
        filter = plan.relation_filter(index)
        mark_nested_checkpoint(filter, false) if filter
        filter && !relation.offset.zero? ? relation_expression(filter, relation.offset) : filter
      end
      map_grouped_subqueries(plan)
      plan.execution = BlockFacts.new(filters: filters, orders: plan.order.map { |slot| order_hash(slot) },
                                     labels: plan.order.map { |slot| slot_label(slot) }, mask: plan.touched.flatten(1), tests: {}.compare_by_identity)
    end

    # An expression over the input row, as one over its relation's own columns.
    def relation_expression(node, offset)
      return node.map { |item| relation_expression(item, offset) } if node.is_a?(Array)
      return node unless node.is_a?(Expression)
      if node.kind == :column
        copy = node.dup
        copy.value -= offset
        return copy
      end
      return node if node.args.nil? || node.args.empty?
      copy = node.dup
      copy.args = relation_expression(node.args, offset)
      copy
    end

    def order_hash(slot)
      { direction: slot.descending ? :desc : :asc, nulls: slot.nulls_first ? :first : :last }
    end

    def labeled_collations? = !@environment.nil? && !@environment.collations.empty?

    # The collation a sort slot compares under, or nil for byte order.
    def slot_label(slot)
      collation_label(slot.collation || 'C') if labeled_collations?
    end

    # A slot's value as its sort key compares it.
    def slot_value(row, slot, label)
      value = row[slot]
      label && value ? CollationRules.wrap(value, label) : value
    end

    # Rows of the input row's layout, reserved for the columns the plan reads.
    def input_buffer(plan) = stage_rows(block_facts(plan).mask)

    def execute_stages(plan, output)
      profile = @plan_run.profile
      if columnar_fold?(plan) && (rows = columnar_groups(plan, output.code))
        profile&.at_root
        return emit_rows(plan, rows.rows, output)
      end
      return if project_join(plan, output)
      finish_stages(plan, plan.aggregate ? kept_groups(plan, aggregate_rows(plan)) : filtered_rows(plan), output)
    end

    # What a block does with its rows or groups.
    def finish_stages(plan, rows, output)
      profile = @plan_run.profile
      unless plan.windows.empty?
        profile&.at(:window)
        rows = windowed_rows(plan, rows)
      end
      return emit_distinct(plan, rows, output) if plan.distinct
      rows = sort_rows(plan, rows, output.code) if plan.sorted?
      keep_first_of_runs(plan, rows) if plan.distinct_on
      profile&.at_root
      emit_rows(plan, rows.resident || rows.rows, output)
    end

    # The groups HAVING accepts.
    def kept_groups(plan, rows)
      profile = @plan_run.profile
      profile&.at(:aggregate)
      rows.keep { |row| guard; evaluate(plan.having, row) == true } if plan.having
      profile&.output(:aggregate, rows.length)
      rows
    end

    # The first way of grouping that takes the block's shape (cost.md §3).
    def aggregate_rows(plan)
      return grouped_rows(plan, filtered_rows(plan)) if plan.contradiction?
      held = holds_byte_keys?(plan)
      groups = fused_groups(plan) and return groups unless @query_memory && held
      pipeline = open_pipeline(plan) unless held
      return pipeline_groups(plan, pipeline) if pipeline
      (unnested_groups(plan) if folds_elements?(plan)) || (index_groups(plan) if folds_index?(plan)) ||
        staged_groups(plan) || value_set_groups(plan) || joined_groups(plan) ||
        (joined_groups(plan, measured: true) if @query_memory && @spilling && grouped_probes(plan)) || grouped_join(plan) || buffered_groups(plan) ||
        (joined_groups(plan, measured: true) if @query_memory) || grouped_rows(plan, filtered_rows(plan))
    end

    def filtered_rows(plan)
      filter = plan.residual_filter
      rows = if plan.relations.length > 1 then column_joined_rows(plan)
             elsif plan.relations.length == 1
               plan.relations.first.base? ? filter && column_rows(plan, 0, nil, filter, residual: true) : fused_rows(plan)
             end
      rows || tested_input(plan, joined_rows(plan))
    end

    # The rows of a block's relations that pass its WHERE.
    def tested_input(plan, rows)
      filter = plan.residual_filter
      unless filter
        # The filter stage copies a spool even when it has nothing to test (memory.md §6.6).
        rows.keep { true } if @query_memory && rows.is_a?(SpooledRows)
        return rows
      end
      profile = @plan_run.profile
      profile&.at(:filter)
      keep_rows(plan, rows, filter) unless plan.contradiction?
      profile&.output(:filter, rows.length)
      rows
    end

    # Narrows a stage's rows to those a predicate accepts.
    def keep_rows(plan, rows, filter)
      @paths&.filter(rows.length)
      if rows.is_a?(RowBuffer)
        kernel = native_compiled_relation_filter(filter, memory: !@query_memory.nil?)
        return rows.arrange(kernel.call(self, rows.rows, @params, rows.owner, nil, rows.mask)) if kernel
        passed = passing_rows(row_places(plan), filter, rows.rows, held: rows)
        return rows.pick(passed) if passed
      end
      test = plan_test(plan, filter, rows: rows.length)
      rows.keep { |row| test.call(self, row, @params) == true }
    end

    # The projection of the rows OFFSET and LIMIT leave.
    def emit_rows(plan, rows, output)
      rows = row_window(plan, rows)
      return output.project_columns(rows) if typed_operators? && plan.projections.all? { |expression| expression.kind == :column }
      project_rows(plan, rows, output)
    end

    # The rows OFFSET and LIMIT leave.
    def row_window(plan, rows)
      return rows unless plan.offset&.positive? || plan.limit
      skip, last = plan.offset || 0, plan.limit && (plan.offset || 0) + plan.limit
      return skip < rows.length ? rows[skip...(last && [last, rows.length].min)] : [] if rows.is_a?(Array)
      Enumerator.new do |window|
        next if last == skip
        rows.each_with_index do |row, index|
          window << row if index >= skip
          break if index + 1 == last
        end
      end
    end

    # Sorting --------------------------------------------------------------

    # Appends the sort expressions to each row and orders them. Under a plain
    # LIMIT only the first rows are kept (cost.md §3).
    def sort_rows(plan, rows, code)
      @plan_run.profile&.at(:sort)
      @paths&.sort(plan.physical.top_k, rows.length)
      return sort_spooled(plan, rows, code) if rows.is_a?(SpooledRows)
      facts = block_facts(plan)
      keep = plan.physical.top_k
      charge_order_work(rows.length, row_number_sort?(plan) ? 0 : order_units(keep))
      if @query_memory then rows.append_values(plan.order_expressions, row_places(plan))
      elsif !plan.order_expressions.empty? then rows.extend_rows { |row| code.keys.call(self, row, @params) }
      end
      if (sorted = sorted_by_columns(rows.rows, plan.order, plan.order.map(&:slot), facts, keep))
        return keep && keep < rows.length ? rows.replace(sorted) : rows.arrange(sorted)
      end
      entries = rows.each_with_index.map { |row, index| [row, sort_keys(plan, facts, row), index] }
      if keep && labeled_collations?
        order = arrival_order(facts.orders)
        # The selection discards rows, so its input gives up its reservation first (memory.md §5.3).
        rows.close
        kept = select_labeled(entries, keep, facts.labels, order)
        return rows.replace(kept.sort(&order).map(&:first))
      end
      decorations = decorate_labeled(entries, facts.labels)
      sorted = stable_sort(entries, facts.orders).map(&:first)
      query_memory_release(decorations) if decorations
      return rows.arrange(sorted) unless keep && keep < sorted.length
      rows.replace(sorted.first(keep))
    end

    # Orders entries [row, keys, arrival], equal keys by their arrival.
    def arrival_order(orders)
      lambda do |left, right|
        comparison = compare_order_keys(left[1], right[1], orders)
        comparison.zero? ? left[2] <=> right[2] : comparison
      end
    end

    # The rows, or the first `keep` of them, in the order of their values at `slots`. nil when a key has
    # no Integer to sort by, or when paying for the keys would reach a ceiling.
    def sorted_by_columns(rows, order, slots, facts, keep = nil)
      return if !typed_operators? || rows.empty? || facts.labels.any? { |label| label&.table }
      sort_by_slots(rows, order.map(&:descending), order.map(&:nulls_first), slots, keep)
    end

    def sort_by_slots(rows, descending, nulls_first, slots, keep = nil)
      columns = slots.map { |slot| rows.map { |row| row[slot] } }
      codes = columns.map { |values| KeyOrder.codes(values) or return }
      units = columns.sum { |values| KeyOrder.key_units(values) }
      return if units.positive? && cost_limited? && units >= cost_headroom
      debit(units)
      keys = codes.each_with_index.map { |values, index| KeyOrder::Key.new(values, descending[index], nulls_first[index]) }
      KeyOrder.gather(rows, KeyOrder.permutation(keys, keep))
    end

    def sort_keys(plan, facts, row)
      plan.order.each_with_index.map { |slot, index| slot_value(row, slot.slot, facts.labels[index]) }
    end

    # The one window already left the rows in this order (cost.md §3).
    def row_number_sort?(plan)
      return false unless plan.windows.length == 1
      window = plan.windows.first
      window.call.value == 'row_number' && window.partition.empty? && window.order == plan.order && plan.order.all? { |slot| slot.collation.nil? }
    end

    # DISTINCT ON keeps the first row of each run of its leading keys.
    def keep_first_of_runs(plan, rows)
      run = DistinctRun.new(self, plan)
      rows.keep { |row| run.first?(row) }
      @plan_run.profile&.output(:distinct_on, rows.length)
    end

    class DistinctRun
      def initialize(engine, plan)
        @engine, @facts = engine, engine.block_facts(plan)
        @slots = plan.order.first(plan.distinct_on)
        @orders = @facts.orders.first(@slots.length)
      end

      def first?(row)
        keys = @slots.each_with_index.map { |slot, index| @engine.slot_value(row, slot.slot, @facts.labels[index]) }
        fresh = @previous.nil? || !@engine.compare_order_keys(keys, @previous, @orders).zero?
        @previous = keys if fresh
        fresh
      end
    end

    # DISTINCT ------------------------------------------------------------

    # Bare columns dedup before their sort, which then takes only the rows
    # kept (grammar.md §11).
    def emit_distinct(plan, rows, output)
      projected_order = projected_order(plan)
      rows = sort_rows(plan, rows, output.code) if plan.sorted? && !projected_order
      profile = @plan_run.profile
      profile&.at(:distinct)
      kept = distinct_plan_rows(plan, rows.rows, output)
      profile&.output(:distinct, kept.length)
      rows.close
      kept = sort_projected(plan, kept, projected_order) if projected_order
      profile&.at_root
      return output.pass_distinct(row_window(plan, kept)) if kept.is_a?(SpooledRows)
      output.identity(kept, plan.offset || 0, plan.limit)
    end

    # The output column each sort key names, when DISTINCT may go first.
    def projected_order(plan)
      return if !plan.sorted? || plan.aggregate || !plan.windows.empty? || !plan.order_expressions.empty? || plan.order.any?(&:collation)
      return unless plan.projections.all? { |expression| expression.kind == :column }
      slots = plan.projections.map(&:value)
      positions = plan.order.map { |slot| slots.index(slot.slot) }
      positions unless positions.include?(nil)
    end

    def distinct_plan_rows(plan, rows, output)
      @paths&.project(rows.length)
      return distinct_spooled(plan, rows) if rows.is_a?(SpooledRows)
      kept = distinct_by_column(plan, rows)
      if kept
        hold_distinct(kept, output)
        return kept.rows
      end
      owner = query_memory_owner if @query_memory
      seen = {}
      types = plan.projections.map(&:type)
      kept = []
      rows.each do |row|
        values = plan.projections.map { |expression| evaluate(expression, row) }
        charge_hash_keys(values)
        key = grouping_key(values)
        next if seen.key?(key)
        query_memory_add(owner, MemorySchedule::ENTRY + query_memory_key_bytes(values, types)) if owner
        seen[key] = true
        output.reserve_row(values)
        charge_state_entry
        kept << values
      end
      query_memory_release(owner) if owner
      kept
    end

    def sort_projected(plan, rows, positions)
      @plan_run.profile&.at(:sort)
      @paths&.sort(nil, rows.length)
      return sort_projected_spool(plan, rows, positions) if rows.is_a?(SpooledRows)
      charge_order_work(rows.length, OrderUnits::FULL_SORT)
      facts = block_facts(plan)
      sorted = sorted_by_columns(rows, plan.order, positions, facts) and return sorted
      entries = rows.map do |row|
        keys = row.values_at(*positions)
        charge_sort_keys(keys, facts.labels)
        [row, keys]
      end
      stable_sort(entries, facts.orders).map(&:first)
    end

    # Which plans run here. The others still run from their syntax.
    def executable_plan?(plan) = HostRegistry.nested_level(self, :@executable_depth) { executable_node?(plan) }

    def executable_node?(plan)
      case plan
      when QueryPlan::ValuesPlan then plan.rows.flatten.all? { |expression| executable_expressions?(expression) }
      when QueryPlan::SetPlan then executable_plan?(plan.left) && executable_plan?(plan.right)
      when QueryPlan::WithPlan
        plan.tables.all? { |table| executable_plan?(table.plan) && (table.recursive.nil? || executable_plan?(table.recursive)) } && executable_plan?(plan.body)
      when QueryPlan::MutationPlan then plan.source.nil? || plan.source.statement.equal?(plan.statement) || executable_plan?(plan.source)
      when QueryPlan::SelectPlan then executable_select?(plan)
      else false
      end
    end

    def executable_select?(plan)
      return false unless plan.relations.all? { |relation| executable_relation?(relation) }
      expressions = [plan.filter, plan.having, *plan.joins.map(&:on), *plan.group_expressions, *plan.projections, *plan.order_expressions,
                     *plan.window_keys, *plan.windows.flat_map { |window| [*window.arguments, window.filter] }, *plan.aggregates]
      expressions.compact.all? { |expression| executable_expressions?(expression) }
    end

    def executable_relation?(relation)
      relation.body.nil? || executable_plan?(relation.body)
    end

    def executable_expressions?(expression)
      expression_nodes(expression).all? do |node|
        body = node.extra.is_a?(Hash) && node.extra[:native_subplan]
        !body || executable_plan?(body)
      end
    end
  end

  # Where a block's rows go: to the host for a statement's own query, else into
  # a collected relation, reserved as it grows.
  class SelectOutput
    attr_reader :code, :rows

    def initialize(engine, plan, root, code)
      @engine, @plan, @code = engine, plan, code
      @projection, @params = code.projection, engine.params
      @columns = plan.columns
      @rows = root ? engine.cursor_output(@columns) : []
      collected = !root || engine.accounts_memory? && engine.query_memory_collect_result?
      @owner = engine.query_memory_owner if engine.accounts_memory? && (collected || plan.distinct && !engine.streaming_block?(plan) && !engine.send(:spills_block?, plan))
    end

    # A lane that may spill keeps the rows it holds back in `spool`.
    def buffer(spool)
      @spool = spool
    end

    # Hands over the rows a spool buffered, each paid for already.
    def deliver
      spool, @spool = @spool, nil
      spool&.each { |values| emit(values) }
    end

    # Pays for one row of the result, then projects it.
    def project(row)
      @engine.charge_checked
      emit(@projection.call(@engine, row, @params))
    end

    # The same for rows whose projections only name columns, so that none can fail or owe anything.
    def project_columns(rows)
      # Text takes its collation with it where there are others.
      slots = @plan.projections.map(&:value) if @plan.projections.none? { |expression| expression.collation && !expression.collation.lone }
      rows.each_slice(CursorOutput::BATCH) do |slice|
        pass_all(slice.map { |row| slots && row.instance_of?(Array) ? row.values_at(*slots) : @projection.call(@engine, row, @params) })
      end
    end

    # Pays for one row of the result that needs no projection.
    def pass(values)
      @engine.charge_checked
      emit(values)
    end

    def emit(values)
      return @spool << values if @spool
      @engine.query_memory_add_row(@owner, values, @columns) if @owner
      @rows << values
    end

    # Whether the host takes the rows one by one, and may stop after any of them.
    def cursor? = @rows.is_a?(CursorOutput)

    # Collects projected rows whose price is settled with the block, and empties `rows` for the next.
    def pass_on(rows)
      @rows.concat(rows)
      rows.clear
    end

    # Pays for the projected rows of a block. Those of a cursor leave only now.
    def settle(rows)
      return pass_all(rows) if cursor?
      @engine.charge_checked(rows.length) unless rows.empty?
    end

    # Hands over projected rows, for each of which `prices` says what is owed before it leaves.
    def stream(rows, prices)
      return if rows.empty?
      if @spool || @owner && !hold_all(rows, prices)
        return rows.each_with_index { |values, index| @engine.debit(prices[index]); emit(values) }
      end
      return @rows.append(rows, prices: prices) if cursor?
      @engine.debit(prices.sum)
      @rows.concat(rows)
    end

    # Pays for each of the rows, already projected, as it leaves.
    def pass_all(rows)
      return rows.each { |values| pass(values) } if @spool || @owner && !hold_all(rows)
      return @rows.append(rows, priced: true) if cursor?
      @engine.charge_checked(rows.length) unless rows.empty?
      @rows.concat(rows)
    end

    # Reserves rows at once that a limit would not stop among them. Those with `prices` are known to fit a ceiling.
    def hold_all(rows, prices = nil)
      return if cursor? || prices.nil? && @engine.cost_limited? && @engine.cost_headroom <= rows.length
      bytes = @engine.query_memory_rows_bytes(rows, @columns)
      return unless @engine.query_memory_room?(bytes)
      @engine.query_memory_add(@owner, bytes)
      true
    end

    # The same for the rows DISTINCT leaves. Nothing is evaluated for them, so the last may end on the ceiling.
    def pass_distinct(rows)
      if @spool || !rows.is_a?(Array) || @owner && !hold_all(rows)
        rows.each do |values|
          @engine.charge
          emit(values)
        end
      elsif cursor? then @rows.append(rows, priced: true, spare: 0)
      else
        @engine.charge_each(rows.length)
        @rows.concat(rows)
      end
    end

    def reserve_row(values)
      @engine.query_memory_add_row(@owner, values, @columns) if @owner
    end

    def reserve(bytes)
      @engine.query_memory_add(@owner, bytes) if @owner
    end

    # Rows already projected and reserved: those OFFSET and LIMIT leave.
    def identity(rows, offset, limit)
      last = limit ? [offset + limit, rows.length].min : rows.length
      rows.each_with_index do |row, index|
        next if index >= offset && index < last
        @engine.query_memory_release(@owner, @engine.query_memory_row_bytes(row, @columns)) if @owner
      end
      (rows[offset...last] || []).each do |row|
        @engine.charge
        @rows << row
      end
    end

    def relation
      columns = @columns.each_with_index.map do |column, index|
        expression = @plan.projections[index]
        fields = expression.instance_variable_get(:@record_fields)
        label = expression.instance_variable_get(:@native_collation)
        column = column.merge(record_fields: fields) if fields
        column = column.merge(collation: label.name, collation_label: label) if label
        column
      end
      result = Relation.new(columns: columns, rows: @rows)
      @engine.query_memory_attach(result, @owner) if @owner
      result
    end
  end

  Engine.prepend(PlanExecution)
end
