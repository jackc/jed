# frozen_string_literal: true

module JedNative
  # EXPLAIN's lines for a plan (explain.md §3). Lines come in the pre-order the
  # estimator lists its nodes in.
  module PlanRender
    # `site` names the step of the plan a line shows, for an executor's counters:
    # the owner's object_id, a stage, and the relation (:scan) or join step
    # (:join) within the owner. The owner is the SelectPlan, SetPlan, ValuesPlan,
    # WithPlan or MutationPlan; a CommonTable's line and a TargetScan's own theirs.
    # `measured` is what a run of the plan counted there.
    Line = Struct.new(:depth, :node, :detail, :estimate, :site, :measured)

    def explain(statement, verbose: false)
      plan = plan_statement(statement)
      [plan, rendered_lines(plan, verbose)]
    end

    # The lines of a plan with their estimates.
    def rendered_lines(plan, verbose)
      @lines = []
      @verbose = verbose
      render(plan, 0)
      estimates = estimate_query_or_mutation(plan).nodes
      raise Error.new('XX000', "EXPLAIN renders #{@lines.length} nodes for #{estimates.length} estimates") unless estimates.length == @lines.length

      @lines.each_with_index { |line, index| line.estimate = estimates[index] }
    end

    # How the statement's rows reach the host: `streaming` pulls the scan as the
    # host reads, `deferred` runs at the first read, `buffered` runs at once.
    def lane(statement, plan)
      return 'buffered' if writes?(statement)
      return 'deferred' if plan.is_a?(QueryPlan::WithPlan) || plan.is_a?(QueryPlan::SetPlan)
      return 'buffered' unless plan.is_a?(QueryPlan::SelectPlan) && statement[:kind] == :select && streaming_scan?(plan)

      %i[full primary].include?((plan.physical.accesses.first || PlanAccess::FULL).kind) ? 'streaming' : 'buffered'
    end

    # Whether syntax changes data or a sequence, itself or through a view.
    def writes?(node, views = [])
      return node.any? { |item| writes?(item, views) } if node.is_a?(Array)
      return false unless node.is_a?(Hash)
      return true if %i[insert update delete merge].include?(node[:kind])
      return true if node[:kind] == :call && %w[nextval setval].include?(node[:name])
      # A recursive view's body names itself.
      return true if node[:kind] == :table && !views.include?(node[:name]) && (view = @engine.send(:plain_view, node[:name])) &&
                     writes?(view[:query], views + [node[:name]])

      node.each_value.any? { |value| writes?(value, views) }
    end

    def line(depth, node, detail, owner, stage, index = 0)
      @lines << Line.new(depth, node, detail.empty? ? '-' : detail, nil, [owner.object_id, stage, index].freeze)
    end

    def render(plan, depth)
      case plan
      when QueryPlan::SelectPlan then render_select(plan, depth)
      when QueryPlan::SetPlan then render_set(plan, depth)
      when QueryPlan::ValuesPlan then line(depth, 'Values', "rows=#{plan.rows.length}", plan, :values)
      when QueryPlan::WithPlan then render_with(plan, depth)
      else render_mutation(plan, depth)
      end
    end

    def expression_text(expression) = @engine.send(:plan_expression, expression)

    def predicate_text(label, expression)
      return "#{label}=#{expression_text(expression)}" if @verbose

      "#{"#{label}:" unless label == 'filter'}conjuncts=#{conjuncts(expression).length}"
    end

    def limit_text(plan)
      [plan.limit && "limit=#{plan.limit}", plan.offset && "offset=#{plan.offset}"].compact.join(' ')
    end

    def render_select(plan, depth)
      first = @lines.length
      wrap = lambda do |stage, node, detail = ''|
        line(depth, node, detail, plan, stage)
        depth += 1
      end
      wrap.call(:limit, 'Limit', limit_text(plan)) if plan.limit || plan.offset
      wrap.call(:distinct_on, 'Distinct', "on=#{plan.distinct_on}") if plan.distinct_on
      wrap.call(:sort, 'Sort', "keys=#{plan.order.length}#{", top-k=#{plan.physical.top_k}" if plan.physical.top_k}") if plan.sorted?
      wrap.call(:distinct, 'Distinct') if plan.distinct
      wrap.call(:window, 'Window', "funcs=#{plan.windows.length}") unless plan.windows.empty?
      wrap.call(:aggregate, 'Aggregate', aggregate_text(plan)) if plan.aggregate
      if (filter = plan.residual_filter)
        wrap.call(:filter, 'Filter', predicate_text('filter', filter) + filter_notes(plan))
      end
      render_from(plan, depth)
      return unless @verbose

      output = "output=[#{plan.projections.map { |expression| expression_text(expression) }.join(', ')}]"
      root = @lines[first]
      root.detail = root.detail == '-' ? output : "#{root.detail}; #{output}"
    end

    def aggregate_text(plan)
      text = "groups=#{plan.group_keys.length} aggs=#{plan.aggregates.length}"
      text += "; sets=#{plan.group_sets.length}" if plan.group_sets.length > 1
      text += "; #{predicate_text('having', plan.having)}" if plan.having
      text
    end

    def filter_notes(plan)
      notes = plan.contradiction? ? '; contradiction' : ''
      plan.physical.existence.each do |join|
        method = join.index ? (join.index_only? ? 'Index Only' : 'Index') : 'Hash'
        notes += "; #{method} #{join.anti ? 'Anti' : 'Semi'} Join"
      end
      notes
    end

    def order_note(plan)
      physical = plan.physical
      return '' if plan.order.empty?
      return "pk ordered#{' (reverse)' if physical.reverse?}" if physical.primary_order
      return "index order: #{physical.index_order.name}#{' (reverse)' if physical.reverse?}" if physical.index_order

      physical.join_primary_order ? 'join pk ordered' : ''
    end

    def noted(detail, note)
      return detail if note.empty?

      detail.empty? ? "ordered: #{note}" : "#{detail}; ordered: #{note}"
    end

    def render_from(plan, depth)
      note = order_note(plan)
      return line(depth, 'Result', noted('', note), plan, :result) if plan.relations.empty?

      render_joins(plan, plan.relations.length, depth, note)
    end

    def render_joins(plan, count, depth, note)
      physical = plan.physical
      return render_relation(plan, physical_ordinal(plan, 0), depth, note) if count == 1

      ordered = physical.relation_order && physical.steps.length + 1 == plan.relations.length
      if ordered
        step = physical.steps[count - 2]
        kind, on, keys = step_kind(plan, step), step.on.filter_map { |index| plan.join_on(index) }, step.hash_keys
      else
        kind, on, keys = plan.joins[count - 2].kind, [plan.join_on(count - 2)].compact, (physical.hash_keys if count == 2)
      end
      detail = kind.to_s
      detail += "; keys=#{keys.length}" if keys
      detail += "; #{join_text(on)}" unless on.empty?
      line(depth, keys ? 'Hash Join' : 'Nested Loop', noted(detail, note), plan, :join, count - 2)
      render_joins(plan, count - 1, depth + 1, '')
      render_relation(plan, physical_ordinal(plan, count - 1), depth + 1, '')
    end

    def join_text(on)
      return predicate_text('on', on.first) if on.length == 1
      return "on=[#{on.map { |expression| expression_text(expression) }.join(', ')}]" if @verbose

      "on:predicates=#{on.length},conjuncts=#{on.sum { |expression| conjuncts(expression).length }}"
    end

    def render_relation(plan, index, depth, note)
      relation = plan.relations[index]
      detail = case relation.kind
               when :catalog then "db=#{relation.function.scope}"
               when :table then plan.physical.nearest ? nearest_text(plan) : scan_text(plan, index)
               else ''
               end
      if (pushed = plan.relation_filter(index))
        text = @verbose ? "filter=#{expression_text(pushed)}" : "filter:conjuncts=#{conjuncts(pushed).length}"
        detail = detail.empty? ? text : "#{detail}; #{text}"
      end
      line(depth, relation_text(relation), noted(detail, note), plan, :scan, index)
      render(relation.body, depth + 1) if relation.body
    end

    def relation_text(relation)
      case relation.kind
      when :table then "Scan #{relation.name}"
      when :catalog then "Catalog Scan #{relation.name}"
      when :function then "SRF #{relation.name}"
      when :cte then "CTE Scan #{relation.name}"
      else relation.name ? "Subquery #{relation.name}" : 'Subquery'
      end
    end

    # Access paths --------------------------------------------------------

    def nearest_text(plan) = "GiST nearest: using #{plan.physical.nearest[:name]}; touched=#{plan.touched_count(0)}"

    def scan_text(plan, index)
      probe = plan.physical.probes[index]
      access_text(base_table(plan.relations[index]), probe || plan.physical.accesses[index] || PlanAccess::FULL, !probe.nil?, plan.touched_count(index))
    end

    def access_text(table, access, probe, touched)
      text = path_text(table, access)
      text = "Index-nested-loop #{text}" if probe
      touched.positive? ? "#{text}; touched=#{touched}" : text
    end

    def path_text(table, access)
      case access.kind
      when :full then 'Full scan'
      when :primary then "PK bound: #{bound_texts(table, access).join(' and ')}"
      when :secondary
        return "Index endpoint: using #{access.name}" if access.endpoint

        "#{access.equalities.empty? && access.range.nil? ? 'Index scan' : 'Index bound'}: using #{access.name}"
      when :gin then "GIN bound: using #{access.name}"
      when :gist then "GiST bound: using #{access.name}"
      else interval_text(table, access)
      end
    end

    def interval_text(table, access)
      names = access.members.map { |member| table.columns[member.column][:name] }
      text = if access.kind == :primary_interval
        "PK interval set: #{names.join(', ')}"
      else
        "Index interval set: using #{access.name}#{" (#{names.join(', ')})" if names.length > 1}"
      end
      intervals = access.members.flat_map { |member| member.intervals || [] }
      arrays = intervals.count(&:array)
      "#{text}; intervals=#{intervals.length}#{"; arrays=#{arrays}" if arrays.positive?}"
    end

    def bound_texts(table, access)
      name = ->(column) { table.columns[column][:name] }
      parts = access.equalities.flat_map do |equality|
        equality.sources.map { |source| "#{name.call(equality.column)} = #{source_text(source.expression)}" } +
          equality.ranges.map { |term| "#{name.call(equality.column)} #{term.op} #{source_text(term.source)}" }
      end
      parts + (access.range ? access.range.terms.map { |term| "#{name.call(access.range.column)} #{term.op} #{source_text(term.source)}" } : [])
    end

    # A bound's constant: numbers, booleans and text print, others do not.
    def source_text(expression)
      shape = shape(expression)
      case shape.kind
      when :arithmetic then "(#{source_text(shape.lhs)} #{shape.op} #{source_text(shape.rhs)})"
      when :param then "$#{expression.value + 1}"
      when :outer then 'outer'
      when :sibling then 'join'
      when :const
        value = expression.value
        return expression_text(expression) if value.is_a?(Integer) || value == true || value == false || value.is_a?(Decimal) || value.is_a?(Float)
        return expression_text(literal('text', value)) if expression.type == 'text' && value.is_a?(String)
        return expression_text(literal('text', value.to_s.sub(/ +\z/, ''))) if expression.type == 'bpchar'

        '<value>'
      else '<value>'
      end
    end

    # Other queries -------------------------------------------------------

    def render_set(plan, depth)
      if plan.limit || plan.offset
        line(depth, 'Limit', limit_text(plan), plan, :limit)
        depth += 1
      end
      unless plan.order.empty?
        line(depth, 'Sort', "keys=#{plan.order.length}", plan, :sort)
        depth += 1
      end
      line(depth, plan.operation.to_s.capitalize, plan.all ? 'all' : 'distinct', plan, :combine)
      render(plan.left, depth + 1)
      render(plan.right, depth + 1)
    end

    def render_with(plan, depth)
      line(depth, 'WITH', "ctes=#{plan.tables.length}", plan, :with)
      plan.tables.each do |table|
        line(depth + 1, "CTE #{table.name}", "#{table.mode == :materialize ? 'materialized' : 'inlined'}#{'; recursive' if table.recursive}", table, :common_table)
        render(table.plan, depth + 2) unless table.expanded
      end
      render(plan.body, depth + 1)
    end

    def render_mutation(plan, depth)
      line(depth, plan.name, plan.detail, plan, :mutation)
      return render(plan.source, depth + 1) if plan.kind == :insert
      return render_target(plan.target, depth + 1) unless plan.kind == :merge

      on = predicate_text('on', plan.on)
      line(depth + 1, plan.hash_keys ? 'Hash Join' : 'Nested Loop', "left; #{"keys=#{plan.hash_keys.length}; " if plan.hash_keys}#{on}", plan, :join)
      render(plan.source, depth + 2)
      render_target_scan(plan.target, depth + 2)
      render_target(plan.unmatched, depth + 1) if plan.unmatched
    end

    def render_target(target, depth)
      if target.filter
        line(depth, 'Filter', predicate_text('filter', target.filter) + (target.contradiction ? '; contradiction' : ''), target, :filter)
        depth += 1
      end
      render_target_scan(target, depth)
    end

    def render_target_scan(target, depth)
      stored = target.table.stored
      line(depth, "Scan #{stored[:local_name] || stored[:name]}", access_text(target.table, target.access, false, target.touched.count(true)), target, :scan)
    end
  end
end
