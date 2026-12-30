# frozen_string_literal: true

module JedNative
  # Runs plans. A block (SELECT) reads its relations, joins and filters them,
  # then groups, computes windows, sorts, dedups and projects; plan_streams.rb
  # holds the lanes that pull rows through one at a time instead.
  module PlanExecution
    # What one statement's plans share while they run: the rows of common
    # tables and the enclosing rows their WITH ran under, by CommonTable; the
    # EXISTS probes of the blocks being run, by expression; and the profile
    # EXPLAIN ANALYZE reads.
    PlanRun = Struct.new(:common, :frames, :existence, :profile)

    # What execution derives from a SelectPlan once.
    BlockFacts = Struct.new(:filters, :orders, :labels, :mask, :windows, keyword_init: true)

    # A statement's plans, good while everything they were resolved against is
    # unchanged. Each serves the parameters its planner would read alike.
    CachedPlans = Struct.new(:types, :context, :tables, :views, :plans)
    CustomPlan = Struct.new(:planner, :plan)
    PLAN_CACHE_ENTRIES = 64
    CUSTOM_PLANS = 8

    def accounts_memory? = !@query_memory.nil?

    def select(statement)
      return super unless plan_driven?(statement)
      plan = execution_plan(statement)
      return super unless executable_plan?(plan)
      run_plan(plan, root: root_output?)
    end

    # Runs a statement's plan. The rows of a root plan go to the host as they
    # are produced; any other plan's are collected.
    def run_plan(plan, root: false, profile: nil)
      enclosing = @plan_run
      @plan_run = PlanRun.new({}.compare_by_identity, {}.compare_by_identity, {}.compare_by_identity, profile)
      execute_plan(plan, root: root)
    ensure
      @plan_run = enclosing
    end

    def plan_driven?(statement)
      return false if @query_planner || @explain_runtime_plans || @explain_profile_frames || @native_plans_disabled
      return false unless @outer.empty? && @ctes.empty? && @cte_read_tables.nil?
      !(statement[:kind] == :select && cacheable_select?(statement) && !indexed_source?(statement))
    end

    def indexed_source?(statement)
      source = statement[:from]&.first
      stored = source && @tables[source[:name]]
      !stored.nil? && %i[native_secondary_metadata native_auxiliary_indexes].any? { |indexes| !(stored[indexes] || {}).empty? }
    end

    def execution_plan(statement)
      @native_execution_plans ||= {}.compare_by_identity
      types = @native_binding_types
      cached = @native_execution_plans[statement]
      context = read_plan_context
      unless cached && cached.types == types && cached.context == context &&
             same_objects?(cached.tables, @tables) && same_objects?(cached.views, @views)
        @native_execution_plans.shift if @native_execution_plans.length >= PLAN_CACHE_ENTRIES
        cached = @native_execution_plans[statement] = CachedPlans.new(types, context, @tables.dup, @views.dup, [])
      end
      known = cached.plans.find { |custom| custom.planner.same_reads?(@params) }
      return known.plan if known
      planner = QueryPlanner.new(self, @params)
      plan = planner.plan(statement)
      # Deriving the output's collations finds the ones that conflict.
      query_metadata(statement) if labeled_collations?
      cached.plans.shift if cached.plans.length >= CUSTOM_PLANS
      cached.plans << CustomPlan.new(planner, plan)
      plan
    end

    def same_objects?(left, right)
      left.length == right.length && left.all? { |name, object| object.equal?(right[name]) }
    end

    # Runs one plan in a memory scope of its own. What it returns stays
    # reserved, by the scope around it; everything else is released.
    def execute_plan(plan, root: false)
      if @query_memory
        context = { statement: plan.statement, depth: @query_memory_contexts.length, owners: [] }
        @query_memory_contexts << context
      end
      result = case plan
               when QueryPlan::SelectPlan then execute_select(plan, root)
               when QueryPlan::SetPlan then execute_set(plan)
               when QueryPlan::ValuesPlan then execute_values(plan)
               when QueryPlan::WithPlan then execute_with(plan)
               end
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
      enclosing, @executing_set = @executing_set, plan
      relation = select_set(plan.statement)
      labeled_collations? ? decorate_collation_relation(relation, plan.columns) : relation
    ensure
      @executing_set = enclosing
    end

    # An arm of the set operation being run. Where a bare literal took the
    # other arm's type, its values are read as that type.
    def select_arm(statement, side)
      return super unless @executing_set
      set = @executing_set
      arm = set.public_send(side)
      begin
        @executing_set = nil
        relation = execute_plan(arm)
      ensure
        @executing_set = set
      end
      written = set.statement[side]
      return relation if written.equal?(statement[side]) || !written[:columns]
      types = query_metadata(statement[side], @outer.flat_map(&:first))[:columns].map { |column| column[:type] }
      adopted = types.each_index.reject { |index| types[index] == relation.columns[index][:type] }
      adopted.each { |index| relation.columns[index] = relation.columns[index].merge(type: types[index]) }
      relation.rows.each { |row| adopted.each { |index| row[index] = cast_value(row[index], types[index], source_type: 'text') } }
      relation
    end

    def execute_with(plan)
      plan.tables.each { |table| @plan_run.frames[table] = @outer.dup }
      plan.tables.each { |table| execute_common_table(table) if table.mode == :materialize && table.references.positive? }
      relation = nested_execution { execute_plan(plan.body) }
      guard_statement_total
      relation
    ensure
      plan.tables.each { |table| @plan_run.common.delete(table) }
    end

    def execute_common_table(table)
      @plan_run.common[table] = nested_execution { execute_plan(table.plan) }
      guard_statement_total
    end

    # Subqueries ----------------------------------------------------------

    # The rows of an uncorrelated subquery, which runs once for a statement and
    # again only when a common table it reads has.
    def hoisted_query(query, body = nil)
      return super(query) unless body && @plan_run
      entries = (@subquery_hoists[query] ||= {})
      scope = plan_scope(body)
      entries[scope] ||= nested_execution { execute_plan(body) }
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
      body && @plan_run ? execute_plan(body) : super
    end

    # The rows of a membership source that has already run, or nil.
    def membership_rows(expression)
      data = expression.extra
      return data[:rows] if data[:rows]
      body = data[:native_subplan]
      return unless body && @plan_run && !data[:correlated]
      @subquery_hoists[expression.value]&.[](plan_scope(body))&.rows
    end

    # Key-bound sources run before the block reads a row (cost.md §3).
    def run_block_sources(plan)
      return if plan.contradiction?
      [plan.filter, *plan.joins.map(&:on)].compact.each { |expression| run_key_bound_sources(expression) }
    end

    # Blocks --------------------------------------------------------------

    def execute_select(plan, root)
      check_row_counts(plan)
      block_facts(plan)
      run_block_sources(plan)
      output = SelectOutput.new(self, plan, root)
      with_existence_probes(plan) { execute_lane(plan, output) || execute_stages(plan, output) }
      output.relation
    end

    # The first lane that takes the block runs it.
    def execute_lane(plan, output)
      return if plan.contradiction?
      if streaming_block?(plan) then stream_block(plan, output)
      elsif streaming_sort?(plan) then stream_sort(plan, output)
      elsif plan.physical.join_primary_order then stream_join(plan, output)
      elsif streaming_windows?(plan) then stream_windows(plan, output)
      elsif projects_columns?(plan) then project_columns(plan, output)
      else stream_pipeline(plan, output)
      end
    end

    def check_row_counts(plan)
      statement = plan.statement
      select_window_bounds(statement) if statement[:limit] || statement[:offset]
    end

    def block_facts(plan)
      cached = plan.execution
      return cached if cached
      [plan.filter, plan.residual_filter, plan.having, *plan.relations.each_index.map { |index| plan.relation_filter(index) },
       *plan.joins.flat_map.with_index { |join, index| [join.on, plan.join_on(index)] }].each { |filter| mark_filter_conjunction(filter) }
      filters = plan.relations.each_with_index.map do |relation, index|
        filter = plan.relation_filter(index)
        filter && !relation.offset.zero? ? relation_expression(filter, relation.offset) : filter
      end
      map_grouped_subqueries(plan)
      plan.execution = BlockFacts.new(filters: filters, orders: plan.order.map { |slot| order_hash(slot) },
                                     labels: plan.order.map { |slot| slot_label(slot) }, mask: plan.touched.flatten(1))
    end

    # An expression over the input row, as one over its relation's own columns.
    def relation_expression(node, offset)
      return node.map { |item| relation_expression(item, offset) } if node.is_a?(Array)
      return node unless node.is_a?(Expression)
      if node.kind == :column
        copy = node.dup
        copy_metadata(node, copy)
        copy.value -= offset
        return copy
      end
      return node if node.args.nil? || node.args.empty?
      copy = node.dup
      copy_metadata(node, copy)
      copy.args = relation_expression(node.args, offset)
      copy
    end

    def copy_metadata(from, to)
      from.instance_variables.each { |name| to.instance_variable_set(name, from.instance_variable_get(name)) }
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
    def input_buffer(plan) = RowBuffer.new(self, mask: block_facts(plan).mask)

    def execute_stages(plan, output)
      if plan.aggregate
        rows = aggregate_rows(plan)
        rows.keep { |row| guard; evaluate(plan.having, row) == true } if plan.having
      else
        rows = filtered_rows(plan)
      end
      append_windows(plan, rows) unless plan.windows.empty?
      rows.arrange(rows.rows.reverse) if plan.physical.primary_order == :reverse && !plan.windows.empty?
      return emit_distinct(plan, rows, output) if plan.distinct
      rows = sort_rows(plan, rows) if plan.sorted?
      keep_first_of_runs(plan, rows) if plan.distinct_on
      emit_rows(plan, rows.rows, output)
    end

    # The first way of grouping that takes the block's shape (cost.md §3).
    def aggregate_rows(plan)
      return grouped_rows(plan, filtered_rows(plan)) if plan.contradiction?
      pipeline = open_pipeline(plan)
      return pipeline_groups(plan, pipeline) if pipeline
      (unnested_groups(plan) if folds_elements?(plan)) || (index_groups(plan) if folds_index?(plan)) ||
        (columnar_groups(plan) if columnar_fold?(plan)) ||
        grouped_rows(plan, filtered_rows(plan))
    end

    def filtered_rows(plan)
      rows = joined_rows(plan)
      filter = plan.residual_filter
      rows.keep { |row| evaluate(filter, row) == true } if filter && !plan.contradiction?
      rows
    end

    # The projection of the rows OFFSET and LIMIT leave.
    def emit_rows(plan, rows, output)
      rows = rows.drop(plan.offset) if plan.offset&.positive?
      rows = rows.first(plan.limit) if plan.limit
      host_batch_rows(rows, plan.projections).each { |row| output.project(row) }
    end

    # Sorting --------------------------------------------------------------

    # Appends the sort expressions to each row and orders them. Under a plain
    # LIMIT only the first rows are kept (cost.md §3).
    def sort_rows(plan, rows)
      facts = block_facts(plan)
      keep = plan.physical.top_k
      charge_order_work(rows.length, row_number_sort?(plan) ? 0 : order_units(keep))
      rows.extend_rows { |row| plan.order_expressions.map { |expression| evaluate(expression, row) } } unless plan.order_expressions.empty?
      entries = rows.map { |row| [row, sort_keys(plan, facts, row)] }
      decorations = query_memory_owner if @query_memory
      entries.each do |_, keys|
        charge_sort_keys(keys)
        query_memory_add(decorations, query_memory_collation_bytes(keys, decorations)) if decorations && labeled_collations?
      end
      sorted = stable_sort(entries, facts.orders).map(&:first)
      query_memory_release(decorations) if decorations
      return rows.arrange(sorted) unless keep && keep < sorted.length
      rows.replace(sorted.first(keep))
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
      rows = sort_rows(plan, rows) if plan.sorted? && !projected_order
      kept = distinct_plan_rows(plan, rows.rows, output)
      rows.close
      kept = sort_projected(plan, kept, projected_order) if projected_order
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
      seen = {}
      owner = query_memory_owner if @query_memory
      types = plan.projections.map(&:type)
      kept = []
      rows.each do |row|
        values = plan.projections.map { |expression| evaluate(expression, row) }
        charge_hash_keys(values)
        key = grouping_key(values)
        next if seen.key?(key)
        query_memory_add(owner, MemorySchedule::ENTRY + query_memory_key_bytes(values, types)) if owner
        seen[key] = true
        output.reserve(values)
        charge_state_entry
        kept << values
      end
      query_memory_release(owner) if owner
      kept
    end

    def sort_projected(plan, rows, positions)
      charge_order_work(rows.length, OrderUnits::FULL_SORT)
      entries = rows.map do |row|
        keys = row.values_at(*positions)
        charge_sort_keys(keys)
        [row, keys]
      end
      stable_sort(entries, block_facts(plan).orders).map(&:first)
    end

    # Which plans run here. The others still run from their syntax.
    def executable_plan?(plan)
      case plan
      when QueryPlan::ValuesPlan then plan.rows.flatten.all? { |expression| executable_expressions?(expression) }
      when QueryPlan::SetPlan then executable_plan?(plan.left) && executable_plan?(plan.right)
      when QueryPlan::WithPlan
        plan.tables.none? { |table| table.modifying || table.recursive } && plan.tables.all? { |table| executable_plan?(table.plan) } && executable_plan?(plan.body)
      when QueryPlan::SelectPlan then executable_select?(plan)
      else false
      end
    end

    def executable_select?(plan)
      return false if plan.physical.nearest || spill_available? && !streaming_block?(plan)
      return false unless plan.relations.all? { |relation| executable_relation?(relation) }
      expressions = [plan.filter, plan.having, *plan.joins.map(&:on), *plan.group_expressions, *plan.projections, *plan.order_expressions,
                     *plan.window_keys, *plan.windows.flat_map { |window| [*window.arguments, window.filter] }, *plan.aggregates]
      expressions.compact.all? { |expression| executable_expressions?(expression) }
    end

    def executable_relation?(relation)
      return relation.function.signature.nil? if relation.kind == :function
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
    def initialize(engine, plan, root)
      @engine, @plan = engine, plan
      @columns = plan.columns
      @rows = root ? engine.cursor_output(@columns) : []
      collected = !root || engine.accounts_memory? && engine.query_memory_collect_result?
      @owner = engine.query_memory_owner if engine.accounts_memory? && (collected || plan.distinct)
    end

    # Pays for one row of the result, then projects it.
    def project(row)
      @engine.charge_checked
      emit(@plan.projections.map { |expression| @engine.evaluate(expression, row) })
    end

    def emit(values)
      @engine.query_memory_add_row(@owner, values, @columns) if @owner
      @rows << values
    end

    def reserve(values)
      @engine.query_memory_add_row(@owner, values, @columns) if @owner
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
