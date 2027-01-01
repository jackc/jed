# frozen_string_literal: true

module JedNative
  # Estimates of whole queries (estimator.md §8). The same walk prices the
  # candidates of plan selection and labels EXPLAIN, so the two cannot differ.
  module PlanPipelineEstimates
    def estimate_query(plan) = HostRegistry.nested_level(self, :@estimate_depth) { estimate_node(plan) }

    def estimate_node(plan)
      case plan
      when QueryPlan::SelectPlan then estimate_select(plan)
      when QueryPlan::SetPlan then estimate_set(plan)
      when QueryPlan::ValuesPlan then estimate_values(plan)
      when QueryPlan::WithPlan then estimate_with(plan)
      else raise ArgumentError, "no estimate for #{plan.class}"
      end
    end

    # Subqueries ----------------------------------------------------------

    # Adds the bodies `expressions` run: once each, or once per row of the
    # clause when correlated with it.
    def add_subqueries(estimate, expressions, invocations)
      Array(expressions.is_a?(Expression) ? [expressions] : expressions).each do |expression|
        @engine.send(:expression_nodes, expression).each do |node|
          body = node.extra.is_a?(Hash) && node.extra[:native_subplan]
          next unless body

          if (join = @existence_joins[node])
            estimate.add_units(join.estimate(invocations))
            next
          end
          count = node.extra[:correlated] ? invocations : 1
          estimate.add_units(estimate_query(body).root.repeat(count))
        end
      end
      estimate
    end

    # LIMIT ---------------------------------------------------------------

    def limited_rows(rows, limit, offset)
      rows = [rows - offset, 0].max if offset
      limit ? [rows, limit].min : rows
    end

    # Input rows expected before `target` of them pass, spreading survivors
    # evenly over the input.
    def required_input(selectivity, target, maximum, logical)
      return 0 if target.zero? || maximum.zero?

      survivors = [selectivity.rows(logical), maximum].min
      return maximum if survivors < target

      [maximum, EstimateMath.ceil_mul_div(target, EstimateMath.add(maximum, 1), EstimateMath.add(survivors, 1))].min
    end

    # Cuts a single table's scan to its first `rows` rows.
    def cap_scan(plan, scan, rows)
      read = scan[PlanUnits::STORAGE_ROW_READ]
      return if plan.relations.length != 1 || rows >= read

      units = scan.units
      scan.rows = rows
      units[PlanUnits::STORAGE_ROW_READ] = rows
      return unless plan.relations.first.base?

      table = base_table(plan.relations.first)
      access = plan.physical.accesses.first || PlanAccess::FULL
      if units[PlanUnits::INDEX_COVER].positive?
        units[PlanUnits::INDEX_COVER] = rows
      elsif access.index? || %i[gin gist].include?(access.kind)
        units[PlanUnits::PAGE_READ] = [units[PlanUnits::PAGE_READ] - EstimateMath.mul(read - rows, table.height), 0].max
        units[PlanUnits::INDEX_FETCH] = [rows, units[PlanUnits::INDEX_FETCH]].min
      elsif plan.physical.index_order && access.full?
        nodes, height = index_shape(table, plan.physical.index_order.name)
        units[PlanUnits::PAGE_READ] = EstimateMath.add(bounded_pages(rows, nodes, height), EstimateMath.mul(rows, table.height))
        units[PlanUnits::INDEX_FETCH] = rows
      else
        units[PlanUnits::PAGE_READ] = [units[PlanUnits::PAGE_READ], bounded_pages(rows, table.nodes, table.height)].min
        units[PlanUnits::INDEX_FETCH] = [rows, units[PlanUnits::INDEX_FETCH]].min if access.kind == :primary_interval
      end
    end

    def cap_host_set(plan, scan, rows)
      produced = scan[PlanUnits::GENERATED_ROW]
      return if rows >= produced

      scan.rows = rows
      scan.units[PlanUnits::GENERATED_ROW] = rows
      saved = EstimateMath.mul(produced - rows, plan.relations.first.function.signature.cost)
      scan.units[PlanUnits::OPERATOR_EVAL] = [scan[PlanUnits::OPERATOR_EVAL] - saved, 0].max
    end

    def streams_host_set?(plan)
      relation = plan.relations.first if plan.relations.length == 1
      relation&.kind == :function && !relation.function.signature.nil? && !plan.aggregate && plan.windows.empty? && plan.order.empty? &&
        !plan.distinct && plan.distinct_on.nil?
    end

    def limit_target(plan) = plan.offset ? EstimateMath.add(plan.limit, plan.offset) : plan.limit

    # SELECT --------------------------------------------------------------

    # `inventory` and `access` are the already priced access paths of a query
    # over one table, and the one this trial reads it by.
    def estimate_select(plan, inventory: nil, access: nil)
      covering = estimate_covering_gin(plan)
      tree = if covering
        EstimatedTree.new(covering)
      elsif access && plan.pushdown.nil?
        estimate_trial_scan(plan, inventory, access)
      elsif plan.relations.empty?
        EstimatedTree.new(PlanEstimate.new(plan.contradiction? ? 0 : 1))
      else
        estimate_from(plan)
      end
      existence = groups = nil
      if covering.nil? && plan.limit && !plan.distinct && stops_early?(plan)
        existence, groups = apply_limit(plan, tree.root, inventory)
      end
      if plan.limit && streams_host_set?(plan) && !plan.contradiction?
        target = limit_target(plan)
        target = required_input(plan_selectivity(plan, plan.filter), target, tree.root.rows, tree.root.logical) if plan.filter
        cap_host_set(plan, tree.root, target)
      end
      tree = if covering
        tree.wrap(covering.rows, covering.logical)
      elsif plan.residual_filter
        estimate_filter(plan, tree, inventory, existence)
      else
        tree
      end
      tree = estimate_aggregate(plan, tree) if plan.aggregate
      tree = estimate_windows(plan, tree) unless plan.windows.empty?
      distinct_input = tree.root.rows if plan.distinct
      tree = estimate_distinct(plan, tree) if plan.distinct
      tree = estimate_sort(plan, tree) if plan.sorted?
      if plan.distinct_on
        rows = groups || distinct_on_rows(plan, tree.root.rows)
        tree = tree.wrap(rows, rows)
      end
      if plan.limit || plan.offset
        rows = limited_rows(tree.root.rows, plan.limit, plan.offset)
        tree = tree.wrap(rows, rows)
      end
      add_projection(plan, tree.root, distinct_input || tree.root.rows)
      tree
    end

    def estimate_trial_scan(plan, inventory, access)
      chosen = plan.physical.accesses.first
      scan = scan_estimate(access, inventory.population, covered: covered_read?(plan, 0, chosen), access: chosen)
      price_index_order(plan, scan) if chosen.full? && plan.physical.index_order
      EstimatedTree.new(scan)
    end

    def stops_early?(plan)
      plan.physical.index_order || plan.physical.nearest || streaming_scan?(plan) || streaming_windows?(plan)
    end

    # Reads only what LIMIT needs. Returns the existence filter's estimate when
    # its joins decide that, and the groups a streamed DISTINCT ON yields.
    def apply_limit(plan, scan, inventory)
      target = limit_target(plan)
      existence = estimate_ordered_existence(plan, scan.rows, target) if !plan.physical.existence.empty? && scan.rows == scan.logical
      selectivity = filter_selectivity(plan, plan.filter, inventory) if plan.filter && existence.nil?
      rows = target
      groups = nil
      if plan.distinct_on
        target = 0 if plan.limit.zero?
        survivors = selectivity ? [scan.rows, selectivity.rows(scan.logical)].min : scan.rows
        found = distinct_on_rows(plan, survivors)
        groups = [found, target].min
        rows = if target.zero? then 0
               elsif target > found then scan.rows
               else EstimateMath.add(1, EstimateMath.ceil_mul_div(target - 1, survivors, found))
               end
      end
      if existence
        rows = existence.read
      elsif selectivity
        rows = required_input(selectivity, rows, scan.rows, scan.logical)
      end
      cap_scan(plan, scan, rows)
      if plan.physical.nearest
        scan.add_unit(PlanUnits::INDEX_FETCH, scan.rows)
        scan.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(nodes_of(plan.order_expressions), scan.rows))
      end
      [existence, groups]
    end

    def filter_selectivity(plan, filter, inventory)
      inventory && filter.equal?(inventory.filter) ? inventory.selectivity : plan_selectivity(plan, filter)
    end

    def estimate_filter(plan, tree, inventory, existence)
      return tree.wrap(existence.filter.rows, existence.filter.logical).tap { |wrapped| wrapped.root.add_units(existence.filter) } if existence

      filter = plan.residual_filter
      input = tree.root.rows
      logical = filter_selectivity(plan, filter, inventory).rows(tree.root.logical)
      access = plan.physical.accesses.first if plan.relations.length == 1
      local = {}
      unless access && (access.count_only || access.fold_column)
        local[PlanUnits::OPERATOR_EVAL] = EstimateMath.mul(operator_nodes(filter), input)
        local[PlanUnits::VALUE_BLOCK] = traversal(plan, filter, input)
      end
      tree = tree.wrap([logical, input].min, logical, local)
      add_subqueries(tree.root, filter, input)
      tree
    end

    def aggregate_order(call) = (call.extra[:aggregate_order] || []).map(&:first)

    # [argument read per row, expressions computed once per group]. An
    # ordered-set aggregate's direct arguments are per group; its input is the
    # ordering key.
    # The operator nodes one input row evaluates for an aggregate's operands. Two
    # operands travel as one row, which is a node of its own.
    def operand_nodes(operands) = nodes_of(operands) + (operands.length > 1 ? 1 : 0)

    def aggregate_operands(call)
      arguments = (call.args || []).reject { |argument| argument.kind == :star }
      # A registered one keeps its keys as arguments, and the direct ones apart.
      return [arguments, call.extra[:direct_args]] if call.extra[:direct_args].is_a?(Array)

      return [arguments, []] unless call.extra[:within_group]

      # The arguments of a hypothetical-set aggregate are not estimated.
      [[], AggregateExecution::HYPOTHETICAL.include?(call.value) ? [] : arguments]
    end

    def estimate_aggregate(plan, tree)
      input = tree.root.rows
      units = Hash.new(0)
      add = ->(unit, count) { units[unit] = EstimateMath.add(units[unit], count) }
      conditional, survivors = conditional_groups(plan, input)
      rows = 0
      plan.group_sets.each do |set|
        keys = plan.group_sets.length == 1 ? independent_keys(plan) : set
        groups = conditional || key_buckets(plan, keys, input)
        rows = EstimateMath.add(rows, groups)
        add.call(PlanUnits::STATE_ENTRY, groups) unless keys.empty?
        set.each { |key| add.call(PlanUnits::HASH_KEY, payload(plan, key, input, PlanUnits::HASH_KEY)) }
        plan.aggregates.each do |call|
          next unless call.extra[:distinct]

          entries = [input, EstimateMath.mul(groups, EstimatorData::DEFAULT_DISTINCT_VALUES)].min
          argument = call.args.first if call.args.length == 1
          if argument && (column = shape(argument)).kind == :column
            entries = key_buckets(plan, keys + [column.value], input, column.value)
            add.call(PlanUnits::HASH_KEY, payload(plan, column.value, input, PlanUnits::HASH_KEY))
          end
          add.call(PlanUnits::STATE_ENTRY, entries)
        end
      end
      groups = rows
      add.call(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(nodes_of(plan.group_expressions), input))
      plan.aggregates.each do |call|
        read, direct = aggregate_operands(call)
        filter = call.extra[:filter_expr]
        add.call(PlanUnits::VALUE_BLOCK, aggregate_traversal(plan, read.length == 1 ? read.first : nil, input))
        add.call(PlanUnits::VALUE_BLOCK, traversal(plan, filter, input))
        add.call(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(operand_nodes(read) + nodes(filter) + nodes_of(aggregate_order(call)), input))
        add.call(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(nodes_of(direct), groups))
      end
      access = plan.physical.accesses.first if plan.relations.length == 1
      visits = access&.count_only ? EstimateMath.add(input, 31) / 32 : input
      add.call(PlanUnits::AGGREGATE_ACCUMULATE, EstimateMath.mul(visits, plan.aggregates.length))
      if plan.having
        add.call(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(operator_nodes(plan.having), groups))
        rows = survivors || structural_selectivity(plan.having).rows(rows)
      end
      tree = tree.wrap(rows, rows, units)
      add_subqueries(tree.root, plan.group_expressions, input)
      plan.aggregates.each do |call|
        read, direct = aggregate_operands(call)
        add_subqueries(tree.root, read + [call.extra[:filter_expr]].compact + aggregate_order(call), input)
        add_subqueries(tree.root, direct, groups)
      end
      add_subqueries(tree.root, plan.having, groups) if plan.having
      tree
    end

    def estimate_windows(plan, tree)
      rows = tree.root.rows
      count = nodes_of(plan.window_keys)
      plan.windows.each do |window|
        aggregate = Functions.aggregate?(window.call.value) || window.call.extra[:host_aggregate]
        count += (aggregate ? operand_nodes(window.arguments) : nodes_of(window.arguments)) + nodes(window.filter)
        host = window.call.extra[:host_window]
        count += host.cost if host
      end
      tree = tree.wrap(rows, tree.root.logical, PlanUnits::OPERATOR_EVAL => EstimateMath.mul(count, rows),
                                                PlanUnits::WINDOW_RESULT => EstimateMath.mul(rows, plan.windows.length))
      add_subqueries(tree.root, plan.window_keys + plan.windows.flat_map { |window| window.arguments + [window.filter].compact }, rows)
      tree
    end

    def estimate_distinct(plan, tree)
      input = tree.root.rows
      columns = plan.projections.map { |expression| shape(expression) }
      slots = columns.all? { |expression| expression.kind == :column } && !plan.aggregate ? columns.map(&:value) : []
      rows = slots.empty? ? capped_combinations(input, plan.projections.length) : key_buckets(plan, slots, input)
      keys = slots.reduce(0) { |sum, slot| EstimateMath.add(sum, payload(plan, slot, input, PlanUnits::HASH_KEY)) }
      tree.wrap(rows, rows, PlanUnits::STATE_ENTRY => rows, PlanUnits::HASH_KEY => keys)
    end

    # Comparisons per sorted row, as order_work units.
    def sort_work(plan)
      if plan.windows.length == 1
        window = plan.windows.first
        return 0 if window.call.value == 'row_number' && window.partition.empty? && window.order == plan.order && plan.order.all? { |slot| slot.collation.nil? }
      end
      return 8 unless plan.physical.top_k

      plan.physical.top_k <= 32 ? 2 : 4
    end

    def estimate_sort(plan, tree)
      rows = tree.root.rows
      keys = 0
      unless plan.aggregate
        plan.order.each { |slot| keys = EstimateMath.add(keys, payload(plan, slot.slot, rows, PlanUnits::SORT_KEY)) if slot.collation.nil? }
      end
      tree = tree.wrap(rows, tree.root.logical, PlanUnits::ORDER_WORK => EstimateMath.mul(sort_work(plan), rows), PlanUnits::SORT_KEY => keys,
                                                PlanUnits::OPERATOR_EVAL => EstimateMath.mul(nodes_of(plan.order_expressions), rows))
      add_subqueries(tree.root, plan.order_expressions, rows)
      tree
    end

    # Projections have no plan node: the topmost one carries them.
    def add_projection(plan, root, rows)
      root.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(nodes_of(plan.projections), rows))
      plan.projections.each { |expression| root.add_unit(PlanUnits::VALUE_BLOCK, traversal(plan, expression, rows)) } unless plan.aggregate
      add_subqueries(root, plan.projections, rows)
      root.add_unit(PlanUnits::ROW_PRODUCED, root.rows)
    end

    # The primary key of an integer array's GIN matches needs no row fetch.
    def estimate_covering_gin(plan)
      access = plan.physical.accesses.first if plan.relations.length == 1
      return nil unless access&.kind == :gin && plan.filter && !plan.contradiction? && streaming_scan?(plan) && gin_covers?(plan, access)

      found = scan_inventory([access], base_table(plan.relations.first), plan.filter).estimates.first
      logical = found.units[PlanUnits::STORAGE_ROW_READ]
      rows = plan.limit ? [logical, plan.limit.zero? ? 0 : limit_target(plan)].min : logical
      PlanEstimate.new(rows, logical).add_unit(PlanUnits::PAGE_READ, found.pages).add_unit(PlanUnits::GIN_ENTRY, found.units[PlanUnits::GIN_ENTRY])
                  .add_unit(PlanUnits::STORAGE_ROW_READ, rows)
    end

    # While planning, a parameter counts as an integer. Given the values of a run, each is checked.
    def gin_covers?(plan, access, values = nil)
      table = base_table(plan.relations.first)
      primary = table.primary_key
      return false if plan.distinct || plan.distinct_on || plan.projections.length != 1 || primary.length != 1 || access.bound[:arms].length != 1

      output = plan.projections.first
      position, operator, source = access.bound[:arms].first
      type = table.stored[:native_auxiliary_indexes][access.bound[:name]][:types][position].to_s
      return false unless integer_type?(table.column_type(primary.first)) && output.kind == :column && output.value == table.offset + primary.first
      return false unless type.end_with?('[]') && integer_type?(type.delete_suffix('[]'))

      kind = shape(plan.filter).kind
      case operator
      when 'any' then kind == :quantified && plain_integer?(source, values)
      when '@>', '&&'
        return false unless kind == :array_function

        operand = shape(source)
        readable = %i[const param].include?(operand.kind) || operand.kind == :array && operand.args.all? { |item| plain_integer?(item, values) }
        readable && (operator == '&&' || known_array_length(source)&.positive?)
      else false
      end
    end

    def plain_integer?(expression, values)
      shape = shape(expression)
      expression = shape.lhs if shape.kind == :cast && integer_type?(expression.type)
      kind = shape(expression).kind
      return values.nil? || values[expression.value].nil? || values[expression.value].is_a?(Integer) if kind == :param

      kind == :null || kind == :const && expression.value.is_a?(Integer)
    end

    # Other queries -------------------------------------------------------

    def estimate_values(plan)
      estimate = PlanEstimate.new(plan.rows.length)
      plan.rows.each do |row|
        estimate.add_unit(PlanUnits::OPERATOR_EVAL, nodes_of(row))
        add_subqueries(estimate, row, 1)
      end
      EstimatedTree.new(estimate.add_unit(PlanUnits::ROW_PRODUCED, plan.rows.length))
    end

    def estimate_set(plan)
      left, right = estimate_query(plan.left), estimate_query(plan.right)
      rows = EstimateMath.add(left.root.rows, right.root.rows)
      unless plan.all
        rows = case plan.operation.to_s
               when 'union' then capped_combinations(rows, plan.columns.length)
               when 'intersect' then Selectivity.of(:opaque).rows([left.root.rows, right.root.rows].min)
               else Selectivity.of(:opaque).rows(left.root.rows)
               end
      end
      root = left.root + right.root
      root.rows = root.logical = rows
      tree = EstimatedTree.new(root, [left, right])
      tree = tree.wrap(rows, rows) unless plan.order.empty?
      return tree unless plan.limit || plan.offset

      rows = limited_rows(rows, plan.limit, plan.offset)
      tree.wrap(rows, rows)
    end

    # Reads of a CTE inside are priced from its body's estimate. The renderer
    # prints each table's node, and under it the body unless an inlined
    # reference carries it.
    def estimate_with(plan)
      saved = @common_estimates
      @common_estimates = (saved || {}).dup.compare_by_identity
      saved&.each { |table, body| @common_estimates[table] = body }
      shared = PlanEstimate.new
      nodes = plan.tables.flat_map do |table|
        body = estimate_common_table(table)
        @common_estimates[table] = body
        materialized = table.mode == :materialize && (table.references.positive? || table.modifying)
        shared.add_units(body.root) if materialized
        entry = materialized ? body.root.dup : PlanEstimate.new(body.root.rows)
        table.expanded ? [entry] : [entry, *body.nodes]
      end
      body = estimate_query_or_mutation(plan.body)
      root = shared + body.root
      root.rows, root.logical = body.root.rows, body.root.logical
      EstimatedTree.new(root).tap { |tree| tree.nodes.concat(nodes, body.nodes) }
    ensure
      @common_estimates = saved
    end

    def estimate_common_table(table)
      estimate_query_or_mutation(table.plan)
    end

    def estimate_query_or_mutation(plan) = plan.is_a?(QueryPlan::MutationPlan) ? estimate_mutation(plan) : estimate_query(plan)
  end
end
