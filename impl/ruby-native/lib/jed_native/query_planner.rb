# frozen_string_literal: true

module JedNative
  # Plans one statement, whose parameters the engine has bound. The memo tables
  # live as long as the planner: an expression's shape, a parameter's value and
  # a table's facts do not change while a statement is planned.
  class QueryPlanner
    include PlanFacts
    include PlanSelectivity
    include PlanGinTerms
    include PlanAccessPaths
    include PlanScanEstimates
    include PlanCardinality
    include PlanJoinEstimates
    include PlanPipelineEstimates
    include PlanOrder
    include PlanExistence
    include PlanSelection
    include PlanReplays
    include PlanJoinSearch
    include PlanGroupBeforeJoin
    include PlanRewrite
    include PlanBuilder
    include PlanPages
    include PlanMutations
    include PlanRender

    # `params` are the bound values, empty for a plan that does not know them.
    # A `plan_request` constrains the SELECT that carries it, not its subqueries.
    # `checks_inserts`: no write follows to report what an INSERT may not say.
    def initialize(engine, params = [], checks_inserts: false)
      @engine = engine
      @params = params
      @checks_inserts = checks_inserts
      @values_read, @nulls_read, @answers, @bound_pairs, @rows_between = {}, {}, {}, {}, {}
      @engine_answers = {}
      @shapes = {}.compare_by_identity
      @bound_literals = {}.compare_by_identity
      @localized = {}
      @interval_facts = {}.compare_by_identity
      @gin_term_columns = {}.compare_by_identity
      @gin_term_tables = {}
      @common_tables = {}.compare_by_identity
      @plan_tables = {}.compare_by_identity
      @existence_joins = {}.compare_by_identity
      @subqueries = {}
      @scan_inventories = {}
      @view_shapes = {}.compare_by_identity
      @read_views = {}.compare_by_identity
    end

    def plan(statement)
      @requested_statement = statement if statement[:plan_request]
      @paged_statement = statement unless statement[:plan_request] || @params.empty?
      @engine.with_planner(self) { plan_statement(statement) }
    end

    # Whether planning with `params` would read what this planner read of its
    # own (estimator.md §6.1). `counts` keeps what statistics said of `params` for the other plans of a
    # statement, which ask the same.
    def same_reads?(params, counts = {})
      (@values_read.empty? || @values_read.all? { |index, value| params[index].eql?(value) }) &&
        (@nulls_read.empty? || @nulls_read.all? { |index, null| params[index].nil? == null }) &&
        (@bound_pairs.empty? || same_pairs?(params)) && (@rows_between.empty? || same_counts?(params, counts)) &&
        (@answers.empty? || @engine.with_bound(params) { dup.same_answers?(params) }) &&
        (@engine_answers.empty? || @engine.with_bound(params) { @engine_answers.each_value.all? { |question, given, answer| @engine.send(question, *given) == answer } }) &&
        (@counts.nil? || same_page?(params))
    end

    # Asks this planner a question about an operand, a filter or an access. Where the answer rests on the
    # values of parameters the plan depends on the answer and not on the values, so it serves all that give
    # it. Whether they are NULL or in order is asked again more cheaply than the question, unless its
    # answer is true: a filter that cannot hold is one for many reasons.
    def remembered(question, *given)
      return send(question, *given) if @params.nil? || @params.empty?

      key = [question, *given.map(&:object_id)]
      known = @answers[key]
      return known.last if known

      read = [@values_read, @nulls_read, @bound_pairs, @rows_between]
      @values_read, @nulls_read, @bound_pairs, @rows_between = {}, {}, {}, {}
      begin
        answer = send(question, *given)
        if @values_read.empty? && (answer != true || @nulls_read.empty? && @bound_pairs.empty?)
          [@nulls_read, @bound_pairs, @rows_between].zip(read.drop(1)) { |own, all| all.merge!(own) }
        else
          @answers[key] = [question, given, answer]
        end
        answer
      ensure
        @values_read, @nulls_read, @bound_pairs, @rows_between = read
      end
    end

    # The engine read a bound value for this planner.
    def reads_value(index) = @values_read[index] = @params[index]

    # What the engine answers to a question about bound values. The plan depends on the answer and not on
    # the values, so it serves all that give it.
    def engine_answer(question, given)
      read, @values_read = @values_read, {}
      answer = @engine.send(question, *given)
      @engine_answers[[question, *given.flatten.map(&:object_id)]] = [question, given, answer] unless @values_read.empty?
      answer
    ensure
      @values_read = read
    end

    def explain(statement, verbose: false)
      @requested_statement = statement if statement[:plan_request]
      @engine.with_planner(self) { super }
    end

    # A planner that has read and memoized what this one has, and goes on from
    # there without changing it. Its parameters must satisfy `same_reads?`.
    def fork(params)
      dup.tap { |copy| copy.own_memos(params) }
    end

    # Whether what the plan depends on of the engine's answers can be asked of another version of its tables.
    def restable? = @engine_answers.empty?

    # A planner that knows which parameters `plan` serves and holds no table. nil when `names` lacks one.
    def rested(names, plan)
      asked = asked_of do |table|
        next unless table.is_a?(PlanTable)
        name = names[table.stored] or return
        PlanTable::Named.new(name, table.offset, table.nullable)
      end
      self.class.new(nil, @params).tap do |planner|
        planner.reads_of(@values_read, @nulls_read, @bound_pairs, *asked)
        planner.pages_of(plan, @counts, @fixed_counts, @page_choice)
      end
    end

    # Goes on with the engine's current versions of the tables.
    def serve(engine, tables)
      @engine = engine
      @answers, @rows_between = asked_of { |table| PlanTable.new(engine, tables.fetch(table.name), table.offset, nullable: table.nullable) if table.is_a?(PlanTable::Named) }
    end

    # The lines of a plan this planner, or the one it was forked from, made.
    def describe(plan) = @engine.with_planner(self) { rendered_lines(plan, false) }

    def join_group_columns(query) = plan(query).group_columns

    # The plan of a subquery in an expression over `columns`.
    def plan_subquery(query, columns)
      @subqueries[[query.object_id, @planning_shape, @expansion_off]] ||=
        @engine.planning_scope(outer: @engine.planning_outer + [[columns, []]]) { plan_query(query) }
    end

    protected

    def reads_of(values, nulls, pairs, answers, rows)
      @values_read, @nulls_read, @bound_pairs, @answers, @rows_between = values, nulls, pairs, answers, rows
    end

    # The questions about other parameters, over the tables that the block puts in the place of theirs.
    def asked_of(&replace)
      [@answers.transform_values { |question, given, answer| [question, given.map { |part| replace.call(part) || part }, answer] },
       @rows_between.transform_values { |(table, *bounds), rows| [[replace.call(table) || table, *bounds], rows] }]
    end

    # Asks a copy of the planner its questions about other parameters.
    def same_answers?(params)
      asked, pairs = @answers, @bound_pairs
      forget_reads(params)
      asked.each_value.all? { |question, given, answer| send(question, *given) == answer } &&
        pairs.each_value.all? { |pair| apart?(*pair.bounds) == pair.apart }
    end

    def same_counts?(params, counts)
      @rows_between.all? do |key, (bounds, rows)|
        counts[key] = measure_between(bounds, params) unless counts.key?(key)
        counts[key] == rows
      end
    end

    # Most bounds are integers, whose order needs no planner.
    def same_pairs?(params)
      @bound_pairs.each_value do |pair|
        left_operator, left, right_operator, right = pair.bounds
        return dup.same_answers?(params) unless integer_operand?(left) && integer_operand?(right)

        left, right = [left, right].map { |side| side.kind == :param ? params[side.value] : side.value }
        apart = !left.nil? && !right.nil? && !ordered_bounds_meet?(left_operator, right_operator, left <=> right)
        return false unless apart == pair.apart
      end
      true
    end

    def integer_operand?(side) = integer_type?(side.type) && (side.kind == :param || side.kind == :literal && side.value.is_a?(Integer))

    def forget_reads(params)
      forget_values(params)
      @values_read, @nulls_read, @answers, @bound_pairs, @rows_between, @engine_answers = {}, {}, {}, {}, {}, {}
    end

    # Leaves what was made of the values of parameters.
    def forget_values(params)
      @params = params
      @scan_inventories = {}
      @bound_literals, @interval_facts = {}.compare_by_identity, {}.compare_by_identity
    end

    # The literals and the estimates are left behind: a question's answer may be all that the other
    # parameters share.
    def own_memos(params)
      forget_values(params)
      instance_variables.each do |name|
        memo = instance_variable_get(name)
        instance_variable_set(name, memo.dup) if memo.is_a?(Hash)
      end
    end
  end

  # What the planner needs of the engine's name scopes.
  module PlanningScope
    def planning_ctes = @ctes
    def planning_outer = @outer

    # The columns around a query, the nearest first: those of the one it stands in, if that is not in
    # @outer yet, and of the ones around that. Each comes with its level, since a nearer column hides a
    # farther one of its name. The relations before a parenthesized join share the level of its own.
    def outer_columns(*inner, level: -1)
      (@outer.map(&:first) + inner).reverse.each_with_index.flat_map do |columns, index|
        level -= 1 unless index.zero? || columns.first&.dig(:lateral_only)
        columns.map { |column| column.merge(binding_scope: level) }
      end
    end

    # `nested` names the bindings of a WITH that is not the statement's own.
    def planning_scope(ctes: @ctes, outer: @outer, nested: [], &block)
      saved_ctes, saved_outer, saved_nested = @ctes, @outer, @underway.nested_with
      @ctes, @outer = ctes, outer
      @underway.nested_with = Array(saved_nested) | nested unless nested.empty?
      HostRegistry.nested_level(self, :@planning_depth, &block)
    ensure
      @ctes, @outer, @underway.nested_with = saved_ctes, saved_outer, saved_nested
    end

    # The rows of a write's own query, whose WITH is a nested one (cte.md §7).
    def select_source(query)
      planning_scope(nested: (query[:with] || []).map { |item| item[:name] }) { nested_execution { select(query) } }
    end

    # A write marks its WHERE's uncorrelated subqueries before it chooses the
    # access path of its target, so one is a constant operand there.
    def planning_target
      previous, @underway.dml_scan = @underway.dml_scan, true
      yield
    ensure
      @underway.dml_scan = previous
    end

    # Expressions compile with their subqueries planned, not run, and charge
    # nothing.
    def with_planner(planner)
      saved = [@query_planner, @underway.subquery_plan_frame, @cost, @session_cost.total]
      @query_planner = planner
      @underway.subquery_plan_frame = {}
      yield
    ensure
      @query_planner, @underway.subquery_plan_frame, @cost, @session_cost.total = saved
    end

    # What the plan being made may depend on, asked through its planner.
    def planning_answer(question, *given)
      @query_planner ? @query_planner.engine_answer(question, given) : send(question, *given)
    end

    def with_bound(params)
      saved, @params = @params, params
      yield
    ensure
      @params = saved
    end

    def plan_subquery_body(site, query, columns, correlated)
      @query_planner ? @query_planner.plan_subquery(query, columns) : super
    end

    def subquery_leaves(body) = @query_planner&.plan_leaves(body)

    # A subquery also depends on the rows its inlined common tables read.
    def reads_enclosing_row?(body, metadata)
      metadata[:correlated] || !@query_planner.nil? && @query_planner.reads_enclosing_row?(body, @outer.length + 1)
    end
  end
  Engine.prepend(PlanningScope)
end
