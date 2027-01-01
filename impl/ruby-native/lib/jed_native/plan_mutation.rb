# frozen_string_literal: true

module JedNative
  # Plans and prices INSERT, UPDATE, DELETE and MERGE (explain.md §5,
  # estimator.md §9.4).
  module PlanMutations
    def plan_statement(statement)
      return plan_with(statement, top_level: true) unless statement[:with].to_a.empty?

      case statement[:kind]
      when :insert, :update, :delete then plan_mutation(statement)
      when :merge then plan_merge(statement)
      when :create_table, :create_matview then plan_query(statement[:query])
      else plan_query(statement)
      end
    end

    def plan_mutation(statement) = @engine.send(:mark_mutation_checkpoints, plan_row_mutation(statement))

    def plan_row_mutation(statement)
      if @engine.send(:plain_view?, statement[:table])
        return @engine.send(:rewrite_view_mutation, statement, statement[:kind]) do |rewritten, checks, visibility|
          plan_row_mutation(rewritten).tap { |plan| plan.view_checks, plan.view_visibility = checks, visibility }
        end
      end

      @engine.send(:refuse_matview_write, statement[:table])
      stored = @engine.send(:table, statement[:table])
      table = PlanTable.new(@engine, stored, 0)
      name = "#{statement[:kind].to_s.capitalize} #{stored[:local_name] || stored[:name]}"
      return plan_insert(statement, table, name) if statement[:kind] == :insert

      scope = @engine.send(:table_columns, stored, statement[:alias] || stored[:name])
      @engine.reject_row_functions([statement[:assignments], statement[:where]], scope)
      assignments = plan_assignments(stored, statement[:assignments], scope) if statement[:kind] == :update
      filter = statement[:where] && compile_filter(statement[:where], scope)
      lasting = @values_read.empty? && @nulls_read.empty? && @answers.empty? && @engine_answers.empty? && only_plain_expressions?(statement)
      read = @engine.send(:scan_column_inventory, statement, mutation: true)[stored[:name]] || []
      plan = QueryPlan::MutationPlan.new(statement: statement, kind: statement[:kind], name: name, target: fixing_subqueries { target_scan(table, filter, read) },
                                         detail: assignments ? "sets=#{assignments.length}" : '', assignments: assignments, **plan_returning(statement, stored))
      # DDL may still change the columns of an unpublished definition in place.
      @lasting = [plan, stored[:columns]] if lasting && stored[:columns].frozen?
      plan
    end

    # The plan of an UPDATE or a DELETE as far as other rows in its table leave it as it is, for `renew`.
    # It holds the table's columns and not its rows. nil when the plan has a part that may differ.
    def lasting_part(plan)
      planned, columns = @lasting
      return unless planned && planned.equal?(plan)
      kept = plan.dup
      kept.target = QueryPlan::TargetScan.new(filter: plan.target.filter, touched: plan.target.touched)
      [kept, columns]
    end

    # The whole plan again, with the target's access path chosen anew. nil when the table's definition
    # changed.
    def renew(kept, columns)
      statement = kept.statement
      return if @engine.send(:plain_view?, statement[:table])
      stored = @engine.send(:table, statement[:table])
      return unless columns.equal?(stored[:columns])
      target = @engine.with_planner(self) { fixing_subqueries { target_scan(PlanTable.new(@engine, stored, 0), kept.target.filter, nil, kept.target.touched) } }
      kept.dup.tap { |plan| plan.target = target }
    end

    # Whether each of a write's expressions reads only its row and the parameters.
    def only_plain_expressions?(statement)
      nodes = [statement[:where], *(statement[:assignments] || []).map { |assignment| assignment[:expr] },
               *(statement[:returning] || []).map { |item| item[:expr] }]
      nodes.all? { |node| node.nil? || node[:kind] == :default || @engine.send(:cacheable_expression?, node) }
    end

    def plan_assignments(stored, assignments, scope) = @engine.send(:resolve_assignments, stored, assignments, scope)

    def plan_returning(statement, stored)
      scope, expressions, columns = @engine.send(:mutation_returning, statement, stored, statement[:kind])
      { returning: expressions, returning_scope: scope, returning_columns: columns }
    end

    # An UPDATE or a DELETE chooses how to read its target after its uncorrelated subqueries have been found, so
    # their values count as constants in its estimates and in those of the bodies within.
    def fixing_subqueries
      fixed, @subqueries_fixed = @subqueries_fixed, true
      yield
    ensure
      @subqueries_fixed = fixed
    end

    # How a write reads its target. A partial index may serve an unbounded scan.
    def target_scan(table, filter, read, touched = nil)
      touched ||= Array.new(table.columns.length) { |column| read.include?(column) }
      QueryPlan::TargetScan.new(table: table, filter: filter, access: target_access(table, filter), touched: touched, contradiction: contradiction?(conjuncts(filter)))
    end

    def target_access(table, filter)
      @engine.planning_target do
        paths = access_paths(filter, table, partial_scans: true)
        settled_key_bound(paths, table) || cheapest(scan_inventory(paths, table, filter).estimates).access
      end
    end

    # The target once the filter's key-bound sources have run: the choice reads
    # their values, and the proof of a contradiction does not (estimator.md §9.3).
    def settle_target(target)
      known = target.filter && with_source_values(target.filter)
      return target if known.equal?(target.filter) || target.contradiction
      target.dup.tap { |settled| settled.access = fixing_subqueries { target_access(target.table, known) } }
    end

    # The filter with each source that has run as `= ANY` over its values, which prove nothing of a
    # partial index's predicate (indexes.md §9.1).
    def with_source_values(node)
      case shape(node).kind
      when :and, :or, :in_list
        args = node.args.map { |part| with_source_values(part) }
        same_items?(args, node.args) ? node : node.dup.tap { |copy| copy.args = args }
      when :initplan
        rows = @engine.source_rows(node) or return node
        operand, type = node.args.first.type, node.extra[:element_type]
        type = 'text' if type == 'unknown'
        type = 'f64' if member_types?(operand, type) && !point_types?(operand, type)
        values = literal("#{type}[]", ArrayValue.new(rows.map(&:first), element_type: type))
        copy = Expression.new(kind: :quantified, type: 'boolean', args: [node.args.first, values], extra: { op: '=', quantifier: 'any', source_values: true })
        copy.collation = node.instance_variable_get(:@native_collation)
        copy
      else node
      end
    end

    def plan_insert(statement, table, name)
      query, targets = statement.values_at(:query, :columns)
      @engine.send(:mutation_target_indices, table.stored, targets, SourcePosition.part(targets, :names)) if targets
      @engine.send(:check_insert, statement, table.stored) if @checks_inserts
      defaults = []
      if query && query[:kind] == :view_source
        defaults = query[:defaults].map { |_, node| compile(node, []) }
        query = query[:query]
      end
      source = if query
        plan_query(query)
      else
        @engine.reject_row_functions(statement[:rows], [])
        rows = (statement[:rows] || [[]]).map { |row| row.map { |node| node[:kind] == :default ? literal('null', nil) : compile(node, []) } }
        QueryPlan::ValuesPlan.new(statement: statement, rows: rows, columns: [])
      end
      conflict = statement[:on_conflict]
      QueryPlan::MutationPlan.new(statement: statement, kind: :insert, name: name, source: source, defaults: defaults,
                                  detail: conflict ? "on conflict do #{conflict[:action]}" : '', **plan_insert_clauses(statement, table.stored))
    rescue Error
      # A row is held to its columns before the next row and the clauses after them resolve.
      @engine.send(:check_insert, statement, table.stored) if statement[:rows]
      raise
    end

    # What an INSERT plans after its rows: ON CONFLICT and RETURNING.
    def plan_insert_clauses(statement, stored)
      conflict = statement[:on_conflict]
      if conflict
        scope = @engine.send(:table_columns, stored, statement[:alias] || stored[:name]) +
                @engine.send(:table_columns, stored, 'excluded').map { |column| column.merge(qualified_only: true) }
        @engine.send(:conflict_arbiters, stored, conflict)
        @engine.reject_row_functions([conflict[:assignments], conflict[:where]], scope)
        assignments = plan_assignments(stored, conflict[:assignments] || [], scope)
        filter = conflict[:where] && compile(conflict[:where], scope)
      end
      { assignments: assignments, conflict_filter: filter, **plan_returning(statement, stored) }
    end

    def plan_merge(original)
      @engine.send(:refuse_matview_write, original[:table])
      @engine.send(:refuse_system_relation, original[:table])
      statement, view = @engine.send(:merge_target_statement, original)
      merge = @engine.send(:merge_prepare, statement, view)
      plan = plan_merge_loop(merge)
      plan.view_checks = view && view[:checks]
      plan.statement = original
      plan.name = "#{(original[:origin] || :merge).to_s.capitalize} #{merge[:t][:local_name] || merge[:t][:name]}"
      plan.detail = original[:origin] ? 'joined' : "when=#{original[:clauses].length}"
      plan
    end

    # The matching loop reads the target through `probe` once per source row,
    # or builds a hash table over all of it (merge.md §3).
    def plan_merge_loop(merge)
      table = PlanTable.new(@engine, merge[:t], 0)
      target = @engine.send(:table_columns, merge[:t], merge[:label])
      plan = QueryPlan::MutationPlan.new(kind: :merge, merge: merge, source: plan_query(merge[:query]), on: merge[:on], target: target_scan(table, merge[:probe], merge[:touched]),
                                         unmatched: merge[:by_source] ? target_scan(table, merge[:filter], merge[:touched]) : nil)
      plan.hash_keys = merge_hash_keys(plan, target.length, merge[:source_scope]) if plan.target.access.full? && !plan.target.contradiction
      @engine.send(:mark_mutation_checkpoints, plan)
    end

    # The equalities of ON as HashKeys, `left` a source column and `right` a
    # target column, when hashing is cheaper than probing.
    def merge_hash_keys(plan, width, source)
      keys = []
      conjuncts(plan.on).each do |part|
        return nil unless pushdown_safe?(part)

        shape = shape(part)
        next unless shape.kind == :compare && shape.op == '=' && shape(shape.lhs).kind == :column && shape(shape.rhs).kind == :column

        target, other = [shape.lhs.value, shape.rhs.value].minmax
        next unless target < width && other >= width

        type = plan.target.table.column_type(target)
        keys << QueryPlan::HashKey.new(other - width, target, type) if @engine.send(:hash_join_key_pair?, type, source[other - width][:type])
      end
      return nil if keys.empty?

      source_estimate = estimate_query(plan.source)
      estimate_merge_hash(plan, keys, source_estimate).root.cost < estimate_merge_probe(plan, source_estimate).root.cost ? keys : nil
    end

    # Estimates -----------------------------------------------------------

    def estimate_mutation(plan)
      children = if plan.kind == :merge
        source = estimate_query(plan.source)
        [plan.hash_keys ? estimate_merge_hash(plan, plan.hash_keys, source) : estimate_merge_probe(plan, source),
         *(estimate_target(plan.unmatched) if plan.unmatched)]
      elsif plan.kind == :insert
        [plan.statement[:query] ? estimate_query(plan.source) : EstimatedTree.new(PlanEstimate.new(plan.source.rows.length))]
      else
        [fixing_subqueries { estimate_target(plan.target) }]
      end
      root = children.map(&:root).reduce(PlanEstimate.new, :+)
      root.rows = children.first.root.rows
      root.rows = source.root.rows if source
      root.rows = EstimateMath.add(root.rows, children.last.root.rows) if plan.unmatched
      root.logical = plan.kind == :merge ? root.rows : children.first.root.logical
      root.add_unit(PlanUnits::ROW_WRITE, root.rows)
      EstimatedTree.new(root, children)
    end

    # The target's scan under its filter.
    def estimate_target(target)
      scan = EstimatedTree.new(target.contradiction ? PlanEstimate.new : bound_scan_estimate(target.table, target.access, target.filter))
      return scan unless target.filter

      rows = scan.root.rows
      logical = structural_selectivity(target.filter).rows(scan.root.logical)
      tree = scan.wrap([logical, rows].min, logical, PlanUnits::OPERATOR_EVAL => EstimateMath.mul(operator_nodes(target.filter), rows))
      add_subqueries(tree.root, target.filter, rows)
      tree
    end

    def estimate_merge_probe(plan, source)
      each = estimate_target(plan.target)
      probes = each.root.repeat(source.root.rows)
      root = source.root + probes
      root.rows, root.logical = probes.rows, probes.logical
      EstimatedTree.new(root, [source, EstimatedTree.new(each.nodes.last.repeat(source.root.rows))])
    end

    def estimate_merge_hash(plan, keys, source)
      each = estimate_target(plan.target)
      scan = each.nodes.last
      matches = each.root.repeat(source.root.rows)
      work = framed = 0
      keys.each do |key|
        width = codec.fixed_width(key.type) || [1, plan.target.table.statistics(key.right)&.average_width || EstimatorData::DEFAULT_VARIABLE_KEY_BYTES].max
        work += hash_join_work(width)
        framed += 4 + width
      end
      root = source.root + scan
      root.add_unit(PlanUnits::HASH_BUILD, EstimateMath.mul(scan.rows, work))
      root.add_unit(PlanUnits::HASH_PROBE, EstimateMath.add(EstimateMath.mul(source.root.rows, work), EstimateMath.mul(matches.rows, hash_join_work(framed))))
      root.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(operator_nodes(plan.on), matches.rows))
      root.rows, root.logical = matches.rows, matches.logical
      EstimatedTree.new(root, [source, EstimatedTree.new(scan)])
    end
  end
end
