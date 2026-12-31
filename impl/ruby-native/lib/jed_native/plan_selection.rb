# frozen_string_literal: true

module JedNative
  # Chooses a SELECT's physical plan (planner.md §4, §5): access paths, order,
  # and the join of two relations. Larger joins are PlanJoinSearch's.
  module PlanSelection
    # A single relation's scan and the order it gives.
    ScanPipeline = Struct.new(:access, :estimate, :empty, :primary_order, :index_order)
    # `probe` marks an inner access bound by the outer relation's row.
    PairChoice = Struct.new(:order, :outer, :inner, :algorithm, :probe, :hash_keys)

    ALGORITHM_RANKS = { index_nested_loop: 0, hash: 1, nested_loop: 2 }.freeze

    def select_access_paths(plan)
      optimize(plan)
      place_pair_filter(plan)
      plan.filter = nil if exact_primary_membership?(plan)
    end

    # The interval set is the filter: `id IN (1, 2, 3)` needs no recheck.
    def exact_primary_membership?(plan)
      return false unless plan.relations.length == 1 && plan.filter && shape(plan.filter).kind == :in_list

      access = plan.physical.accesses.first
      return false unless access&.kind == :primary_interval && access.key_count == 1 && integer_type?(access.members.first.type)

      parts = disjuncts(plan.filter)
      access.members.first.intervals&.length == parts.length && parts.all? do |part|
        shape = shape(part)
        shape.kind == :compare && shape.op == '=' && shape(shape.lhs).kind == :column && shape(shape.rhs).kind == :const && shape.rhs.value.is_a?(Integer)
      end
    end

    # DISTINCT ON above a join, group or window consumes every input row, so
    # nothing below may count on the ORDER BY or LIMIT above it.
    def optimize(plan)
      if plan.distinct_on && (plan.relations.length != 1 || plan.aggregate || !plan.windows.empty?)
        saved = [plan.order, plan.limit, plan.offset, plan.distinct_on]
        plan.order, plan.limit, plan.offset, plan.distinct_on = [], nil, nil, nil
        select_rules(plan)
        plan.order, plan.limit, plan.offset, plan.distinct_on = saved
      else
        select_rules(plan)
      end
      select_existence_joins(plan)
    end

    def select_rules(plan)
      inventory = select_scans(plan)
      select_probes(plan)
      select_hash_join(plan)
      select_scan_pipeline(plan, inventory) if inventory
      select_pair(plan)
      select_join_order(plan)
      plan.physical.join_primary_order = join_primary_order?(plan)
      select_top_k(plan)
      select_nearest(plan)
    end

    # Scans ---------------------------------------------------------------

    def join_access_paths(plan, relation)
      table = base_table(relation)
      trapping = nil
      access_paths(plan.access_predicate, table).reject do |access|
        next true if relation.nullable && plan.filter && access.name && !nullable_index?(plan, relation, table, access)

        access.kind == :gist && host_gist?(table, access) && (trapping = join_may_trap?(plan) if trapping.nil?; trapping)
      end
    end

    # A NULL-extended row is in no index: an expression's value over it, and a
    # partial index's predicate, are only known for rows ON keeps.
    def nullable_index?(plan, relation, table, access)
      name = access.bound ? access.bound[:name] : access.name
      metadata = table.stored[:native_secondary_metadata]&.[](name) || table.stored[:native_auxiliary_indexes]&.[](name)
      return true unless metadata
      return false unless metadata[:expressions].first.kind == :column
      return true unless metadata[:predicate]

      on = plan.relation_filter(plan.relations.index(relation))
      on.nil? || implied?(metadata[:predicate], conjuncts(localize(on, table)))
    end

    def host_gist?(table, access)
      metadata = table.stored[:native_auxiliary_indexes][access.bound[:name]]
      (metadata[:opclasses] || []).any? { |opclass| opclass && opclass[:kind] == :host }
    end

    # Returns the inventory when the query reads one base table.
    def select_scans(plan)
      if plan.relations.length == 1
        relation = plan.relations.first
        return nil unless relation.base?

        table = base_table(relation)
        paths = access_paths(plan.access_predicate, table, partial_scans: true)
        return nil if settle_scan(plan, table, paths)

        produces = !plan.aggregate && !plan.distinct && plan.limit.nil? && plan.offset.nil? && plan.windows.empty?
        inventory = scan_inventory(paths, table, plan.access_predicate, produces: produces)
        plan.physical.estimates[0] = inventory.estimates
        plan.physical.accesses[0] = cheapest(inventory.estimates).access
        inventory.filter = nil unless inventory.filter && predicate_owner(plan, inventory.filter).is_a?(Integer)
        return inventory
      end
      plan.relations.each_with_index do |relation, index|
        plan.physical.accesses[index] = written_access(join_access_paths(plan, relation)) if relation.base?
      end
      nil
    end

    # Chooses a scan that needs no estimate, so that one plan serves every value
    # of the parameters that bound it. An index may instead give the order a
    # LIMIT stops, and DISTINCT ON stops by groups.
    def settle_scan(plan, table, paths)
      return false if @replay || plan.distinct_on || plan.aggregate && endpoint_access(plan, table)

      orderable = !plan.aggregate && !plan.order.empty? && plan.order_expressions.empty?
      primary = primary_order(table, plan.order) if orderable
      return false if plan.limit && orderable && !primary && !secondary_indexes(table).empty?

      access = settled_key_bound(paths, table, limited: !plan.limit.nil?) or return false
      plan.physical.accesses[0] = access
      plan.physical.primary_order = primary
      true
    end

    # The access of a relation no costed rule reaches.
    def written_access(paths)
      kinds = paths.group_by(&:kind)
      set = kinds[:primary_interval]&.first
      return set if set && (set.key_count > 1 || !set.members.first.clip.empty?)
      return kinds[:primary].first if kinds[:primary]

      if (seek = kinds[:secondary]&.first)
        set = (kinds[:secondary_interval] || []).find { |access| access.name == seek.name }
        return set && (set.members.length > 1 || !set.members.first.clip.empty?) ? set : seek
      end
      %i[gist gin primary_interval secondary_interval].each { |kind| return kinds[kind].first if kinds[kind] }
      nil
    end

    def select_scan_pipeline(plan, inventory)
      table = base_table(plan.relations.first)
      unless table.attachment?
        if (endpoint = endpoint_access(plan, table))
          plan.physical.accesses[0] = endpoint
          return
        end
      end
      pipelines = scan_pipelines(plan, table, inventory)
      whole = pipelines.find { |pipeline| pipeline.access.full? && pipeline.index_order.nil? }
      pipelines.select! { |pipeline| admits?(0, 0, scan_method(pipeline), pipeline.access, pipeline.index_order) }
      pipelines.reject! { |pipeline| empty_containment?(pipeline.access) } if pipelines.include?(whole) && conjuncts(plan.filter).length == 1
      return if pipelines.empty?

      winner = pipelines.length == 1 ? 0 : paged_choice(:cheapest_pipeline, plan, pipelines, inventory)
      plan.physical = pipeline_physical(plan, pipelines[winner])
    end

    def cheapest_pipeline(plan, pipelines, inventory)
      pipelines.each_index.min_by do |index|
        pipeline = pipelines[index]
        [with_physical(plan, pipeline_physical(plan, pipeline)) { estimate_select(plan, inventory: inventory, access: pipeline.estimate) }.root.cost, pipeline.empty ? 0 : 1, index]
      end
    end

    # `column @> '{}'` matches every non-NULL array, which no term finds. Alone in a filter it is no reason
    # to read the index (estimator.md §9.1).
    def empty_containment?(access)
      return false unless access.kind == :gin && access.bound[:arms].length == 1 && access.bound[:arms].first[1] == '@>'

      source = access.bound[:arms].first[2]
      source.type.to_s.end_with?('[]') && known_array_length(source) == 0 && !null_constant?(source)
    end

    def pipeline_physical(plan, pipeline)
      plan.physical.dup.tap do |physical|
        physical.accesses = [pipeline.access]
        physical.primary_order = pipeline.primary_order
        physical.index_order = pipeline.index_order
        physical.join_primary_order = false
        physical.top_k = nil
      end
    end

    # Estimates under other physical choices.
    def with_physical(plan, physical)
      saved, plan.physical = plan.physical, physical
      yield
    ensure
      plan.physical = saved
    end

    # Each path, with the order it gives; then whole walks of the indexes that
    # give the order, which only a LIMIT makes worthwhile.
    def scan_pipelines(plan, table, inventory)
      orderable = !plan.aggregate && !plan.order.empty? && plan.order_expressions.empty?
      primary = primary_order(table, plan.order) if orderable
      indexable = orderable && !table.attachment? && plan.windows.empty? && !plan.distinct
      orders = indexable && !primary ? index_orders(table, plan.order, plan.access_predicate, bound_prefix: true) : []
      full = nil
      pipelines = inventory.estimates.map do |estimate|
        access = estimate.access
        full = estimate if access.full?
        pipeline = ScanPipeline.new(access, estimate, estimate.empty, nil, nil)
        if access.kind == :secondary && !table.attachment? && (exact = exact_aggregate(plan, table, access))
          pipeline.access = exact
        end
        if access.storage_order?
          pipeline.primary_order = primary
        elsif indexable && primary == :forward && plan.distinct_on.nil?
          whole = access.kind == :secondary && access.range.nil? && !access.equalities.empty? && access.equalities.length == access.key_count
          pipeline.index_order = QueryPlan::IndexOrder.new(access.name, false, false) if whole
        else
          pipeline.index_order = orders.find { |order| order.name == access.name }
        end
        pipeline
      end
      if plan.limit
        named = inventory.estimates.filter_map { |estimate| estimate.access.name if estimate.access.kind == :secondary }
        orders.each { |order| pipelines << ScanPipeline.new(PlanAccess::FULL, full, full&.empty || false, nil, order) unless named.include?(order.name) }
      end
      pipelines.sort_by.with_index { |pipeline, index| [pipeline.access.full? && pipeline.index_order ? [PlanAccess::RANKS[:secondary], pipeline.index_order.name.b] : pipeline.access.rank, index] }
    end

    # Order above the scan ------------------------------------------------

    def select_top_k(plan)
      return if plan.aggregate || !plan.windows.empty? || plan.distinct || plan.distinct_on || plan.order.empty? || plan.limit.nil?
      return if plan.physical.primary_order || plan.physical.index_order || plan.physical.join_primary_order

      rows = plan.limit.zero? ? 0 : plan.limit + (plan.offset || 0)
      plan.physical.top_k = rows if rows <= EstimateMath::MAX
    end

    def select_nearest(plan)
      return unless single_table?(plan) && plan.physical.top_k&.positive? && plan.distinct_on.nil? && !plan.contradiction?
      return unless plan.order_expressions.length == 1 && plan.order.first.slot == plan.order_base && (plan.physical.accesses.first || PlanAccess::FULL).full?

      table = base_table(plan.relations.first)
      return if table.attachment?
      return unless plan.order.length == 1 || primary_order(table, plan.order.drop(1)) == :forward

      orders = plan.order.map { |slot| { direction: slot.descending ? :desc : :asc, nulls: slot.nulls_first == slot.descending ? nil : (slot.nulls_first ? :first : :last) } }
      keys = plan.order_expressions + plan.order.drop(1).map { |slot| column_expression(table, slot.slot - table.offset) }
      nearest = @engine.send(:gist_nearest_path, table.stored, { kind: :full }, orders, keys, plan.filter, plan.limit, plan.offset || 0)
      return unless nearest

      plan.physical.nearest = nearest.merge(rows: plan.physical.top_k)
      plan.physical.top_k = nil
    end

    # The outer relation's key order survives an inner join.
    def join_primary_order?(plan)
      count = plan.relations.length
      return false if count < 2 || plan.aggregate || !plan.windows.empty? || plan.distinct || plan.order.empty? || !plan.order_expressions.empty? || plan.limit.nil?
      return false unless plan.joins.all? { |join| %i[inner cross].include?(join.kind) } && plan.relations.all? { |relation| relation.base? && !relation.lateral }

      outer, inner = physical_ordinal(plan, 0), physical_ordinal(plan, count - 1)
      return false unless [:full, :primary].include?((plan.physical.accesses[outer] || PlanAccess::FULL).kind) && plan.physical.probes[outer].nil?
      return false if plan.physical.probes[inner]&.interval_set?

      table = base_table(plan.relations[outer])
      plan.order.length <= table.primary_key.length && primary_order(table, plan.order) == :forward
    end

    # Joins of two --------------------------------------------------------

    def column_ranges(plan, ordinals) = ordinals.map { |ordinal| plan.relations[ordinal].range }

    def join_probes(plan, on_index, where, inner, ranges)
      on = plan.joins[on_index].on if on_index >= 0
      probe_paths(on, where, base_table(plan.relations[inner]), ranges, trapping: join_may_trap?(plan)).each { |access| access.source_on = on_index }
    end

    def select_probes(plan)
      plan.relations.each_with_index do |relation, index|
        next if index.zero? || !relation.base? || relation.lateral || !%i[inner cross left].include?(plan.joins[index - 1].kind)

        plan.physical.probes[index] = join_probes(plan, index - 1, plan.filter, index, [0...relation.offset]).first
      end
    end

    def select_hash_join(plan)
      return unless plan.relations.length == 2 && plan.joins.length == 1 && plan.relations.none?(&:lateral)
      return if plan.physical.probes[1] || !%i[inner left].include?(plan.joins.first.kind) || plan.joins.first.on.nil?

      plan.physical.hash_keys = hash_keys(plan, [0], 1, [0], costed: false)
    end

    # The key pairs of the ON clauses `on`, when every conjunct may be
    # evaluated on rows a nested loop would not have reached.
    def hash_keys(plan, outers, inner, on, costed: true)
      return nil if on.empty? || on.any? { |index| plan.joins[index].on.nil? }

      keys = []
      on.flat_map { |index| conjuncts(plan.joins[index].on) }.each do |part|
        shape = shape(part)
        return nil unless costed ? pushdown_safe?(part) : leaf_comparison?(shape)
        next unless shape.kind == :compare && shape.op == '=' && shape(shape.lhs).kind == :column && shape(shape.rhs).kind == :column

        left, right = shape.lhs.value, shape.rhs.value
        left, right = right, left if plan.relation_of(left) == inner && outers.include?(plan.relation_of(right))
        next unless outers.include?(plan.relation_of(left)) && plan.relation_of(right) == inner && hash_key_pair?(plan, left, right)

        keys << QueryPlan::HashKey.new(left, right, slot_type(plan, left))
      end
      keys.empty? ? nil : keys
    end

    def leaf_comparison?(shape)
      shape.kind == :compare && %w[= <>].include?(shape.op) && [shape.lhs, shape.rhs].all? { |operand| %i[column const null].include?(shape(operand).kind) }
    end

    def movable?(relation) = relation.base? && !relation.lateral

    def select_pair(plan)
      return unless plan.relations.length == 2 && plan.joins.length == 1

      both = plan.relations.all? { |relation| movable?(relation) } && %i[inner cross].include?(plan.joins.first.kind)
      return unless both || plan.physical.probes[1] && !plan.relations.first.lateral

      choices = pair_choices(plan, both ? [[0, 1], [1, 0]] : [[0, 1]])
      return if choices.empty?

      plan.physical = pair_physical(plan, choices[paged_choice(:cheapest_pair, plan, choices, both)], both)
    end

    def cheapest_pair(plan, choices, both)
      choices.each_index.min_by do |index|
        [with_physical(plan, pair_physical(plan, choices[index], both)) do
          plan.physical.join_primary_order = join_primary_order?(plan)
          estimate_select(plan).root.cost
        end, index]
      end
    end

    def pair_choices(plan, orders)
      scans = plan.relations.map { |relation| movable?(relation) ? join_access_paths(plan, relation) : [PlanAccess::FULL] }
      choices = []
      orders.each do |order|
        outer, inner = order
        keys = hash_keys(plan, [outer], inner, [0])
        probes = join_probes(plan, 0, plan.filter, inner, column_ranges(plan, [outer]))
        scans[outer].each do |outer_access|
          next unless admits?(0, outer, 'scan', outer_access)

          probes.each { |access| choices << PairChoice.new(order, outer_access, access, :index_nested_loop, true) }
          scans[inner].each do |access|
            choices << PairChoice.new(order, outer_access, access, :hash, false, keys) if keys
            choices << PairChoice.new(order, outer_access, access, :nested_loop, false)
          end
        end
      end
      choices.select! { |choice| admits?(1, choice.order[1], join_method(choice.algorithm), choice.inner) }
      choices.sort_by.with_index { |choice, index| [choice.order, choice.outer.rank, choice.inner.rank, ALGORITHM_RANKS[choice.algorithm], index] }
    end

    def pair_physical(plan, choice, both)
      outer, inner = choice.order
      plan.physical.dup.tap do |physical|
        physical.relation_order = choice.order if both
        physical.accesses = Array.new(2)
        physical.probes = Array.new(2)
        physical.accesses[outer] = choice.outer
        (choice.probe ? physical.probes : physical.accesses)[inner] = choice.inner
        physical.hash_keys = choice.hash_keys
        physical.primary_order = physical.index_order = physical.top_k = nil
        physical.join_primary_order = false
      end
    end
  end
end
