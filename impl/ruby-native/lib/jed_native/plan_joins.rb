# frozen_string_literal: true

module JedNative
  # Work of a SELECT's relations and joins (estimator.md §8, joins.md §4).
  module PlanJoinEstimates
    # The built-in functions that return a set; any other one yields one row.
    SET_FUNCTIONS = /\A(jsonb?_(table|array_elements|array_elements_text|object_keys|each|each_text|to_record|to_recordset|populate_record|populate_recordset|path_query|path_query_tz)|regexp_matches|regexp_split_to_table)\z/

    # Rows an index join reads and keeps over all of its outer rows, from the
    # key domains of both sides.
    ProbePopulation = Struct.new(:calls, :reads, :rows, :filter_nodes, :secondary, :height)

    def physical_ordinal(plan, position) = plan.physical.relation_order&.[](position) || position

    def nodes(expression) = expression ? operator_nodes(expression) : 0

    def scan_access(plan, index)
      plan.physical.probes[index] || plan.physical.accesses[index] || PlanAccess::FULL
    end

    # Every column the plan reads of relation `index` is an integer the index
    # entry holds.
    def covered_read?(plan, index, access)
      return false if access.nil? || access.kind != :secondary || access.count_only
      return true if access.endpoint
      return integer_cover(base_table(plan.relations[index]), access.name, plan.touched[index]) if access.fold_column.nil?

      access.covered
    end

    def integer_cover(table, name, touched)
      return false if table.primary_key.empty?

      columns = index_columns(table.stored[:native_secondary_metadata][name])
      return false if columns.nil?

      held = columns + table.primary_key
      held.all? { |column| integer_type?(table.column_type(column)) } && touched.each_with_index.all? { |read, column| !read || held.include?(column) }
    end

    # Relations -----------------------------------------------------------

    def estimate_relation(plan, index)
      tree = estimate_relation_read(plan, index)
      return tree unless plan.contradiction?

      EstimatedTree.new(PlanEstimate.new, []).tap { |empty| (tree.nodes.length - 1).times { empty.nodes << PlanEstimate.new } }
    end

    def estimate_relation_read(plan, index)
      relation = plan.relations[index]
      return EstimatedTree.new(estimate_base_scan(plan, index)) if relation.base?

      tree = relation.body ? estimate_body(relation.body) : EstimatedTree.new(estimate_source(plan, relation))
      if (pushed = plan.relation_filter(index))
        root = tree.root
        produced = root.rows
        root.logical = plan_selectivity(plan, pushed).rows(root.logical)
        root.rows = [root.logical, produced].min
        root.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(nodes(pushed), produced))
      end
      tree
    end

    # The Subquery node repeats its body's estimate.
    def estimate_body(body)
      tree = estimate_query(body)
      EstimatedTree.new(tree.root.dup, [tree])
    end

    def estimate_base_scan(plan, index)
      table = base_table(plan.relations[index])
      access = scan_access(plan, index)
      estimate = bound_scan_estimate(table, access, plan.access_predicate, covered: covered_read?(plan, index, access))
      price_index_order(plan, estimate) if index.zero? && access.full? && plan.physical.index_order
      pushed = plan.relation_filter(index)
      return estimate unless pushed

      read = estimate.rows
      kept = plan_selectivity(plan, pushed)
      estimate.logical = kept.rows(estimate.logical)
      estimate.rows = plan.physical.probes[index] ? kept.rows(read) : [estimate.logical, read].min
      estimate.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(nodes(pushed), read))
    end

    # A whole walk in index order instead of a full scan.
    def price_index_order(plan, estimate)
      table = base_table(plan.relations.first)
      index_nodes, = index_shape(table, plan.physical.index_order.name)
      if integer_cover(table, plan.physical.index_order.name, plan.touched.first)
        estimate.units[PlanUnits::PAGE_READ] = index_nodes
        estimate.units[PlanUnits::INDEX_COVER] = estimate.rows
      else
        estimate.units[PlanUnits::PAGE_READ] = EstimateMath.add(index_nodes, EstimateMath.mul(estimate.rows, table.height))
        estimate.units[PlanUnits::INDEX_FETCH] = estimate.rows
      end
    end

    def estimate_source(plan, relation)
      return estimate_common_scan(relation.cte) if relation.kind == :cte
      return generated_rows(catalog_rows(relation.function), []) if relation.kind == :catalog

      function = relation.function
      if function.signature
        estimate = PlanEstimate.new(function.signature.rows)
        estimate.add_unit(PlanUnits::GENERATED_ROW, function.signature.rows)
        estimate.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.add(nodes_of(function.arguments), EstimateMath.mul(function.signature.rows, function.signature.cost)))
        add_subqueries(estimate, function.arguments, 1)
        return estimate
      end
      set = SET_FUNCTIONS.match?(function.name)
      rows = case function.name
             when 'unnest' then element_count(plan, function.arguments.first)
             when 'generate_series' then series_rows(function.arguments)
             else set ? EstimatorData::DEFAULT_SRF_ROWS : 1
             end
      # A regexp set's one argument is the call itself.
      # A scalar function in FROM, or a regular expression match, is itself one
      # evaluation; the other producers charge only their rows.
      evaluated = function.name.start_with?('regexp_') || !set && !%w[unnest generate_series].include?(function.name)
      generated_rows(rows, function.arguments).tap { |estimate| estimate.add_unit(PlanUnits::OPERATOR_EVAL, 1) if evaluated }
    end

    def generated_rows(rows, arguments)
      estimate = PlanEstimate.new(rows)
      estimate.add_unit(PlanUnits::GENERATED_ROW, rows)
      estimate.add_unit(PlanUnits::OPERATOR_EVAL, nodes_of(arguments))
      add_subqueries(estimate, arguments, 1)
      estimate
    end

    # Inside an estimate of the whole WITH, a reader costs what its table's
    # mode makes it cost; while selecting a plan only its rows matter.
    def estimate_common_scan(table)
      body = @common_estimates && @common_estimates[table]
      return PlanEstimate.new(table.rows ||= estimate_query(table.plan).root.rows) unless body
      return body.root.dup unless table.mode == :materialize

      PlanEstimate.new(body.root.rows).add_unit(PlanUnits::CTE_SCAN_ROW, body.root.rows)
    end

    def series_rows(arguments)
      default = EstimatorData::DEFAULT_SRF_ROWS
      return default unless [2, 3].include?(arguments.length)

      values = arguments.map { |argument| constant(argument)&.value }
      return default unless values.all? { |value| value.is_a?(Integer) || value.is_a?(Decimal) }

      if values.any? { |value| value.is_a?(Decimal) }
        decimals = values.map { |value| Decimal.parse(value) }
        scale = decimals.map(&:scale).max
        values = decimals.map { |value| value.coefficient * 10**(scale - value.scale) }
        step = values[2] || 10**scale
        return default unless [values[0], values[1], step].all? { |value| value.between?(-(1 << 63), (1 << 63) - 1) }
      else
        step = values[2] || 1
      end
      raise Error.new('22023', 'step size cannot equal zero') if step.zero?

      first, last = values
      return 0 if step.positive? ? first > last : first < last

      EstimateMath.clamp((last - first) / step + 1)
    end

    def catalog_rows(function) = @engine.send(:introspection_rows, function.name, function.scope).length

    # Joins ---------------------------------------------------------------

    def estimate_from(plan, count = plan.relations.length)
      physical = plan.physical
      return estimate_ordered_join(plan, count) if physical.relation_order && physical.steps.length + 1 == plan.relations.length
      return estimate_pair(plan) if count == 2 && (physical.relation_order || physical.hash_keys)
      return estimate_relation(plan, 0) if count == 1

      estimate_written_join(plan, count)
    end

    # The FROM order as written, for joins the search leaves alone.
    def estimate_written_join(plan, count)
      left = estimate_from(plan, count - 1)
      right = estimate_relation(plan, count - 1)
      per_call = right.root.logical
      larger = [left.root.rows, right.root.rows].max
      probed = !plan.physical.probes[count - 1].nil?
      if probed || plan.relations[count - 1].lateral
        right = repeat_probe(probe_population(plan, count - 1, left.root.rows, right.root), right, left.root.rows)
        pairs = right.root.rows
      else
        pairs = EstimateMath.mul(left.root.rows, right.root.rows)
      end
      logical = probed ? pairs : EstimateMath.mul(left.root.logical, per_call)
      on = plan.join_on(count - 2)
      rows, logical = joined_rows(plan, plan.joins[count - 2].kind, on, pairs, logical, left.root.rows, right.root.rows, larger, probed)
      root = left.root + right.root
      root.rows, root.logical = rows, logical
      root.add_unit(PlanUnits::NESTED_PAIR, pairs) unless probed
      root.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(nodes(on), pairs))
      add_subqueries(root, on, pairs)
      EstimatedTree.new(root, [left, right])
    end

    def joined_rows(plan, kind, on, pairs, logical, left, right, larger, probed)
      if on && !probed
        kept = plan_selectivity(plan, on, larger)
        pairs, logical = kept.rows(pairs), kept.rows(logical)
      end
      preserved = case kind
                  when :left then left
                  when :right then right
                  when :full then [left, right].max
                  else 0
                  end
      [[pairs, preserved].max, [logical, preserved].max]
    end

    # A hash join on a whole primary key matches each other-side row once.
    def cap_hash_matches(plan, count, keys, outer, inner, rows, logical)
      if primary_key_joined?(plan, physical_ordinal(plan, count - 1), keys.map(&:right))
        rows, logical = [rows, outer.rows].min, [logical, outer.logical].min
      end
      if count == 2 && primary_key_joined?(plan, physical_ordinal(plan, 0), keys.map(&:left))
        rows, logical = [rows, inner.rows].min, [logical, inner.logical].min
      end
      [rows, logical]
    end

    def primary_key_joined?(plan, ordinal, slots)
      relation = plan.relations[ordinal]
      primary = relation.base? ? base_table(relation).primary_key : []
      !primary.empty? && primary.all? { |column| slots.include?(relation.offset + column) }
    end

    def hash_join_work(width) = 1 + ([1, width].max - 1) / 4

    def add_hash_units(root, plan, keys, build_rows, probes, matches)
      build = probe = framed = 0
      keys.each do |key|
        build_width, probe_width = key_width(plan, key.right, key.type), key_width(plan, key.left, key.type)
        build += hash_join_work(build_width)
        probe += hash_join_work(probe_width)
        framed += 4 + [build_width, probe_width].min
      end
      root.add_unit(PlanUnits::HASH_BUILD, EstimateMath.mul(build_rows, build))
      root.add_unit(PlanUnits::HASH_PROBE, EstimateMath.add(EstimateMath.mul(probes, probe), EstimateMath.mul(matches, hash_join_work(framed))))
    end

    # nil unless the probe is one equality with one column of another relation
    # and both columns have statistics.
    def probe_population(plan, ordinal, calls, leaf)
      access = plan.physical.probes[ordinal]
      return nil if access.nil? || calls.zero? || leaf[PlanUnits::STORAGE_ROW_READ].zero?
      return nil unless %i[primary secondary].include?(access.kind) && access.equalities.length == 1 && access.range.nil?

      equality = access.equalities.first
      return nil unless equality.ranges.empty? && equality.sources.length == 1 && equality.column
      return nil if access.kind == :secondary && (access.count_only || access.endpoint || access.partial)

      source = shape(equality.sources.first.expression)
      return nil unless source.kind == :sibling

      table = base_table(plan.relations[ordinal])
      inner = table.statistics(equality.column)
      other = plan.relation_of(source.index)
      outer = column_statistics(plan, source.index)
      return nil unless inner&.ndv && outer&.ndv && other != ordinal

      eligible = EstimateMath.ceil_mul_div(calls, outer.nonnull, outer.rows)
      reads = EstimateMath.ceil_mul_div(eligible, inner.nonnull, key_domain(outer, inner, 0))
      reads = [reads, eligible].min if access.unique && access.key_count == 1
      surviving = EstimateMath.ceil_mul_div(leaf.logical, inner.nonnull, inner.rows)
      rows = [reads, EstimateMath.ceil_mul_div(eligible, surviving, key_domain(outer, inner, [calls, leaf.logical].max))].min
      ProbePopulation.new(calls, reads, rows, nodes(plan.relation_filter(ordinal)), access.kind == :secondary, table.height)
    end

    # One probe's estimate as the work of `calls` of them.
    def repeat_probe(probe, inner, calls)
      nodes = inner.nodes.map { |node| node.repeat(calls) }
      tree = EstimatedTree.new(nodes.first)
      tree.nodes.concat(nodes.drop(1))
      return tree unless probe

      reads, rows = probe.reads, probe.rows
      if calls != probe.calls
        reads = EstimateMath.ceil_mul_div(reads, calls, probe.calls)
        rows = EstimateMath.ceil_mul_div(rows, calls, probe.calls)
      end
      one, root = inner.root, tree.root
      root.rows = root.logical = rows
      root.units[PlanUnits::STORAGE_ROW_READ] = reads
      root.units[PlanUnits::OPERATOR_EVAL] = EstimateMath.mul(probe.filter_nodes, reads)
      if probe.secondary && !one[PlanUnits::INDEX_COVER].zero?
        root.units[PlanUnits::INDEX_COVER] = reads
      elsif probe.secondary
        pages = one[PlanUnits::PAGE_READ] - EstimateMath.mul(one[PlanUnits::STORAGE_ROW_READ], probe.height)
        root.units[PlanUnits::PAGE_READ] = EstimateMath.add(EstimateMath.mul(pages, calls), EstimateMath.mul(reads, probe.height))
        root.units[PlanUnits::INDEX_FETCH] = reads
      end
      tree
    end

    # A probe that finds nothing still descends the index.
    def add_probe_floor(root, inner, calls)
      unit = inner[PlanUnits::INDEX_COVER].positive? ? PlanUnits::INDEX_COVER : PlanUnits::INDEX_FETCH
      root.add_unit(unit, [0, calls - inner[unit]].max)
    end

    def estimate_pair(plan)
      outer_index, inner_index = physical_ordinal(plan, 0), physical_ordinal(plan, 1)
      outer, inner = estimate_relation(plan, outer_index), estimate_relation(plan, inner_index)
      probed = !plan.physical.probes[inner_index].nil?
      probe = probe_population(plan, inner_index, outer.root.rows, inner.root)
      pairs = probe ? probe.rows : EstimateMath.mul(outer.root.rows, inner.root.rows)
      logical = probe ? probe.rows : EstimateMath.mul(outer.root.logical, inner.root.logical)
      on = plan.join_on(0)
      larger = [outer.root.rows, inner.root.rows].max
      rows, logical = joined_rows(plan, :inner, on, pairs, logical, 0, 0, larger, probed)
      keys = plan.physical.hash_keys
      rows, logical = cap_hash_matches(plan, 2, keys, outer.root, inner.root, rows, logical) if keys
      matches = rows
      if plan.joins.first.kind == :left
        rows, logical = [rows, outer.root.rows].max, [logical, outer.root.logical].max
      end
      finish_join(plan, outer, inner, probe, probed: probed, lateral: false, pairs: pairs, rows: rows, logical: logical, matches: matches,
                                             keys: keys, on: [on].compact, last: true, pull: true)
    end

    def step_kind(plan, step)
      kinds = step.on.map { |index| plan.joins[index].kind }
      kinds.reverse.find { |kind| %i[left right full].include?(kind) } || (kinds.empty? ? :cross : :inner)
    end

    def estimate_ordered_join(plan, count)
      return estimate_relation(plan, plan.physical.relation_order.first) if count == 1

      estimate_join_step(plan, count, estimate_ordered_join(plan, count - 1), estimate_relation(plan, plan.physical.relation_order[count - 1]))
    end

    # Joins the relation at position `count - 1` of the join order.
    def estimate_join_step(plan, count, outer, inner)
      ordinal = plan.physical.relation_order[count - 1]
      step = plan.physical.steps[count - 2]
      probed = !plan.physical.probes[ordinal].nil?
      probe = probe_population(plan, ordinal, outer.root.rows, inner.root)
      pairs = probe ? probe.rows : EstimateMath.mul(outer.root.rows, inner.root.rows)
      logical = probed ? pairs : EstimateMath.mul(outer.root.logical, inner.root.logical)
      rows = pairs
      unless probed
        step.on.each do |index|
          kept = plan_selectivity(plan, plan.join_on(index), [outer.root.rows, inner.root.rows].max)
          rows, logical = kept.rows(rows), kept.rows(logical)
        end
      end
      rows, logical = cap_hash_matches(plan, count, step.hash_keys, outer.root, inner.root, rows, logical) if step.hash_keys
      matches = rows
      kind = step_kind(plan, step)
      if %i[left full].include?(kind)
        rows, logical = [rows, outer.root.rows].max, [logical, outer.root.logical].max
      end
      if %i[right full].include?(kind)
        rows, logical = [rows, inner.root.rows].max, [logical, inner.root.logical].max
      end
      finish_join(plan, outer, inner, probe, probed: probed, lateral: plan.relations[ordinal].lateral, pairs: pairs, rows: rows, logical: logical, matches: matches,
                                             keys: step.hash_keys, on: step.on.filter_map { |index| plan.join_on(index) }, last: count == plan.relations.length, pull: false)
    end

    # [outer rows pulled, rows delivered] when LIMIT stops an ordered join.
    def limited_calls(plan, outer, rows)
      return [outer, rows] unless plan.physical.join_primary_order && plan.limit

      target = EstimateMath.add(plan.limit, plan.offset || 0)
      return [0, 0] if target.zero?

      filter = plan.residual_filter
      kept = filter ? plan_selectivity(plan, filter).rows(rows) : rows
      return [outer, rows] unless kept > target && rows.positive?

      calls = [EstimateMath.ceil_mul_div(target, outer, kept), outer].min
      [calls, [EstimateMath.ceil_mul_div(calls, rows, outer), rows].min]
    end

    def finish_join(plan, outer, inner, probe, probed:, lateral:, pairs:, rows:, logical:, matches:, keys:, on:, last:, pull:)
      build_rows = inner.root.rows
      calls, delivered = last ? limited_calls(plan, outer.root.rows, rows) : [outer.root.rows, rows]
      visited = pairs
      if probed || lateral
        inner = repeat_probe(probe, inner, calls)
        visited = inner.root.rows
      elsif calls < outer.root.rows
        visited = EstimateMath.ceil_mul_div(calls, pairs, outer.root.rows)
      end
      if pull && calls < outer.root.rows && pulls_driver?(plan)
        outer.root.rows = calls
        outer.root.units[PlanUnits::STORAGE_ROW_READ] = calls
      end
      root = outer.root + inner.root
      add_probe_floor(root, inner.root, calls) if probed && calls >= EstimatorData::REPEATED_PROBE_THRESHOLD
      root.rows, root.logical = delivered, logical
      invocations = visited
      if keys
        invocations = [matches, delivered].min
        add_hash_units(root, plan, keys, build_rows, calls, invocations)
      elsif !probed
        root.add_unit(PlanUnits::NESTED_PAIR, invocations)
      end
      root.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(nodes_of(on), invocations))
      add_subqueries(root, on, invocations)
      EstimatedTree.new(root, [outer, inner])
    end

    # An ordered join of two tables that probes a whole primary key reads its
    # driving table one row at a time.
    def pulls_driver?(plan)
      return false unless plan.relations.length == 2 && plan.physical.join_primary_order

      driver = physical_ordinal(plan, 0)
      probe = plan.physical.probes[physical_ordinal(plan, 1)]
      probe&.kind == :primary && probe.point? && (plan.physical.accesses[driver].nil? || plan.physical.accesses[driver].full?) && plan.relation_filter(driver).nil?
    end
  end
end
