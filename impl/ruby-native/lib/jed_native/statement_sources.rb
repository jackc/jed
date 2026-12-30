# frozen_string_literal: true

module JedNative
  # Runs the key-bound sources of a statement's own blocks, and of the blocks of
  # its subqueries, before the statement reads a row (cost.md §3 "Subqueries",
  # planner.md §2). A derived table, view, CTE or nested WITH body is not among
  # them: its sources run when that body does (PlanExecution#run_block_sources).
  module StatementSources
    # A WHERE or ON with a key-bound source. `block` is the block whose Filter
    # step pays for it, or nil when the statement's outermost step does.
    StatementSource = Struct.new(:filter, :block)

    private

    # `within` marks a query that a WITH or an INSERT pays for as a whole.
    def run_query_sources(plan, within: false)
      profile = @plan_run.profile
      query_sources(plan).each do |source|
        next run_key_bound_sources(source.filter) unless profile
        profile.prepay(source.block, within ? nil : plan) { run_key_bound_sources(source.filter) }
      end
    end

    # The rows of a VALUES list are complete before a source of the clauses
    # after it runs (run_clause_sources).
    def run_write_sources(plan)
      run_query_sources(plan.source, within: true) if plan.source
      run_clause_sources(plan) unless plan.source.is_a?(QueryPlan::ValuesPlan)
    end

    def run_clause_sources(plan)
      plan.sources ||= gather_write(plan, [])
      plan.sources.each { |source| run_key_bound_sources(source.filter) }
    end

    def query_sources(plan)
      return [] if plan.is_a?(QueryPlan::WithPlan)
      plan.sources ||= gather_query(plan, true, [])
    end

    # Adds the sources of a query to `found`, in the order they run. `outer`
    # marks a block of the statement itself rather than of a subquery.
    def gather_query(plan, outer, found)
      HostRegistry.nested_level(self, :@source_depth) do
        case plan
        when QueryPlan::SelectPlan then gather_block(plan, outer, found)
        when QueryPlan::ValuesPlan then plan.rows.flatten.each { |expression| gather_expression(expression, found) }
        when QueryPlan::SetPlan
          gather_query(plan.left, outer, found)
          gather_query(plan.right, outer, found)
        end
      end
      found
    end

    def gather_block(plan, outer, found)
      plan.joins.each { |join| gather_filter(join.on, nil, found) }
      first = found.length
      gather_filter(plan.filter, nil, found)
      found.drop(first).each { |source| source.block = plan } if outer && plan.residual_filter
      calls = plan.aggregates.flat_map { |call| [*call.args, call.extra[:filter_expr], *(call.extra[:aggregate_order] || []).map(&:first)] }
      windows = plan.windows.flat_map { |window| [*window.arguments, window.filter] }
      arguments = plan.relations.flat_map { |relation| relation.function ? relation.function.arguments : [] }
      [plan.having, *plan.group_expressions, *calls, *plan.window_keys, *windows, *plan.projections, *plan.order_expressions, *arguments]
        .grep(Expression).each { |expression| gather_expression(expression, found) }
    end

    # The clauses of a write, after its source query.
    def gather_write(plan, found)
      case plan.kind
      when :insert
        gather_all(plan.returning, found)
        gather_all(plan.view_visibility, found)
        gather_all(plan.assignments, found)
        gather_all([plan.conflict_filter], found)
      when :merge
        gather_merge(plan, found)
        gather_all(plan.merge[:return_exprs], found)
      else
        gather_all(plan.assignments, found)
        gather_filter(plan.target.filter, nil, found)
        gather_all(plan.returning, found)
      end
      gather_all(plan.view_checks, found)
      found
    end

    def gather_merge(plan, found)
      gather_filter(plan.on, nil, found)
      gather_filter(plan.target.filter, nil, found)
      gather_filter(plan.unmatched&.filter, nil, found)
      plan.merge[:clauses].each do |clause|
        gather_expression(clause[:condition], found) if clause[:condition]
        gather_all(clause[:assignments], found)
        gather_all(clause.dig(:insert, :provided), found)
      end
    end

    def gather_all(expressions, found)
      Array(expressions).flatten.grep(Expression).each { |expression| gather_expression(expression, found) }
    end

    # The sources of the subqueries in a WHERE or ON come before its own.
    def gather_filter(filter, block, found)
      return unless filter
      gather_expression(filter, found)
      found << StatementSource.new(filter, block) if key_bound_sources?(filter)
    end

    # A subquery's left operand comes before its body.
    def gather_expression(expression, found)
      pending = [expression]
      until pending.empty?
        node = pending.pop
        case node
        when Array then pending.concat(node.reverse)
        when Expression
          body = node.extra.is_a?(Hash) && node.extra[:native_subplan]
          pending << body if body
          pending.concat(node.args.reverse) if node.args
        when nil then next
        else gather_query(node, false, found)
        end
      end
    end

    def key_bound_sources?(filter)
      pending = [filter]
      until pending.empty?
        node = pending.pop
        if node.kind == :binary && (node.value == 'and' || node.value == 'or') then pending.concat(node.args)
        elsif node.kind == :query_membership && key_bound_source?(node) then return true
        end
      end
      false
    end
  end
  Engine.include(StatementSources)
end
