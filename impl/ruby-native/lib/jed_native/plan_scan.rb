# frozen_string_literal: true

module JedNative
  # Prices the access paths of one base table (estimator.md §8.1, §9.1).
  module PlanScanEstimates
    # One path's work. `pages` counts the pages of the path itself, before any
    # table lookup; `empty` marks a bound no key can satisfy.
    AccessEstimate = Struct.new(:access, :rows, :units, :cost, :pages, :empty)
    ScanInventory = Struct.new(:estimates, :population, :filter, :selectivity, :filter_nodes)

    def access_selectivity(access, table, structural: false)
      estimate = case access.kind
                 when :full then Selectivity::ALL
                 when :primary, :secondary then prefix_selectivity(access, table, structural)
                 when :gin, :gist then auxiliary_selectivity(access, table)
                 else members_selectivity(access, table, structural)
                 end
      structural ? estimate : partial_selectivity(estimate, access, table)
    end

    def prefix_selectivity(access, table, structural)
      return Selectivity::ZERO if access.equalities.any? { |equality| impossible_equalities?(equality.sources.map(&:expression), equality.type) }
      return Selectivity::UNIQUE if access.unique && access.equalities.length == access.key_count && access.range.nil?

      result = Selectivity::ALL
      access.equalities.each do |equality|
        refined = source_selectivity(table, equality.column, '=', equality.sources.first.expression, key: true) if equality.column && !structural
        result &= refined || Selectivity.of(:equality)
      end
      if (range = access.range)
        refined = terms_statistics(table, range.column, range.terms) if range.column && !structural
        result &= refined || terms_structural(range.terms, range.type)
      end
      result
    end

    def auxiliary_selectivity(access, table)
      arms = access.bound[:arms]
      parts = arms.each_with_index.map do |(position, _operator, _source), index|
        next Selectivity.of(:matching) if access.kind == :gin

        name = access.bound[:arm_names]&.[](index) || access.bound[:name]
        type = table.stored[:native_auxiliary_indexes][name][:types][position]
        Selectivity.of(@engine.send(:gist_equality_class?, type) ? :equality : :matching)
      end
      return Selectivity.any(parts) if access.kind == :gin && !access.bound[:combined]

      parts.reduce { |left, right| left & right }
    end

    # Interval sets -------------------------------------------------------

    # Each disjunct with its array spread into one point per element.
    def spread_intervals(intervals, type)
      intervals.flat_map do |interval|
        next [interval.terms] unless interval.array

        array_elements_of(interval.array).map do |element|
          [PlanSelectivity::BoundTerm.new('=', point_element(type, element), nil)] + interval.terms
        end
      end
    end

    def array_elements_of(source)
      return Array.new(EstimatorData::DEFAULT_ARRAY_ELEMENTS) { source } if %i[initplan subquery].include?(shape(source).kind)

      array_elements(source)
    end

    def interval_selectivity(intervals, clip, member, table, unique, structural)
      parts = spread_intervals(intervals, member.type).map do |terms|
        structure = terms_structural(terms, member.type)
        next structure if structure.zero?
        next Selectivity::UNIQUE if unique && !terms.empty? && terms.all? { |term| term.op == '=' }

        structural ? structure : terms_statistics(table, member.column, terms) || structure
      end
      result = Selectivity.any(parts)
      return result if clip.empty?

      refined = terms_statistics(table, member.column, clip) unless structural
      result & (refined || terms_structural(clip, member.type))
    end

    def member_selectivity(member, table, structural)
      return interval_selectivity(member.intervals, member.clip, member, table, false, structural) if member.intervals

      if member.point
        equality = member.clip.find { |term| term.op == '=' }
        refined = source_selectivity(table, member.column, '=', equality.source, key: true) unless structural
        return refined || Selectivity.of(:equality)
      end
      refined = terms_statistics(table, member.column, member.clip) unless structural
      refined || terms_structural(member.clip, member.type)
    end

    def member_count(member)
      return 1 unless member.intervals

      spread_intervals(member.intervals, member.type).count { |terms| !terms_structural(terms, member.type).zero? }
    end

    def empty_member?(member)
      equalities = member.clip.select { |term| term.op == '=' }.map(&:source)
      impossible_equalities?(equalities, member.type) || terms_structural(member.clip, member.type).zero? || member_count(member).zero?
    end

    def members_selectivity(access, table, structural)
      members = access.members
      if members.length == 1 && access.key_count == 1
        member = members.first
        return interval_selectivity(member.intervals, member.clip, member, table, access.unique, structural)
      end
      if members.length == 1 && access.kind == :secondary_interval
        member = members.first
        return interval_selectivity(member.intervals, member.clip, member, table, false, structural)
      end
      consumed, product = consumed_members(members)
      return Selectivity::ZERO unless consumed

      result = members.first(consumed).map { |member| member_selectivity(member, table, structural) }.reduce { |left, right| left & right }
      if access.unique && consumed == access.key_count && members.first(consumed).all?(&:point)
        result &= Selectivity.any(Array.new(product, Selectivity::UNIQUE))
      end
      result
    end

    # The members a probe expands before the product passes the probe limit;
    # nil when one of them can hold no value.
    def consumed_members(members)
      product = 1
      consumed = 0
      members.each do |member|
        return nil if empty_member?(member)

        count = member_count(member)
        break if consumed.positive? && count > 1 && EstimateMath.mul(product, count) > PlanAccessPaths::MAX_KEY_SET_PROBES

        product = EstimateMath.mul(product, count)
        consumed += 1
      end
      [consumed, product]
    end

    # A partial index holds only rows its predicate keeps. A conjunct over a
    # column the bound already reads is taken as counted.
    def partial_selectivity(estimate, access, table)
      return estimate if estimate.zero? || estimate.unique? || access.partial.nil? || access.kind == :gin

      read = bound_columns(access, table)
      own = table.offset.zero? ? table : PlanTable.new(@engine, table.stored, 0)
      conjuncts(access.partial).reduce(estimate) do |result, part|
        columns = @engine.send(:expression_nodes, part).select { |node| node.kind == :column }.map(&:value)
        (columns & read).empty? ? result & selectivity(part, own) : result
      end
    end

    def bound_columns(access, table)
      keys = if access.kind == :gist
        table.stored[:native_auxiliary_indexes][access.bound[:name]][:expressions]
      elsif access.members
        access.members.map(&:key)
      else
        access.equalities.map(&:key) + [access.range&.key].compact
      end
      keys.flat_map { |key| @engine.send(:expression_nodes, key).select { |node| node.kind == :column }.map(&:value) }.uniq
    end

    # Point descents of a primary-key path (cost.md §3 "index_fetch").
    def point_probes(access, table)
      return 0 if table.height < 2

      if access.kind == :primary
        return 0 unless access.point?

        return access.equalities.any? { |equality| impossible_equalities?(equality.sources.map(&:expression), equality.type) } ? 0 : 1
      end
      return 0 unless access.kind == :primary_interval

      # The ranges the scan will read tell a point apart, also at the largest key, which has none after it.
      return @engine.primary_ranges(table.stored, access).count(&:point?) if readable_intervals(access, table)

      if access.key_count == 1
        member = access.members.first
        return spread_intervals(member.intervals, member.type).count do |terms|
          !terms.empty? && terms.all? { |term| term.op == '=' } && !terms_structural(terms, member.type).zero?
        end
      end
      consumed, product = consumed_members(access.members)
      return 0 unless consumed == access.key_count && access.members.all?(&:point)

      product
    end

    # The key intervals of a set whose every source is known, or nil.
    def readable_intervals(access, table)
      @readable_intervals.fetch(access) do
        @readable_intervals[access] = if access.members.all? { |member| readable_member?(member) }
          @engine.send(:pk_plan_intervals, table.stored, access_descriptor(access))
        end
      end
    end

    def readable_member?(member)
      member.clip.all? { |term| readable?(term.source) } && (member.intervals || []).all? do |interval|
        interval.terms.all? { |term| readable?(term.source) } && (interval.array.nil? || readable?(interval.array))
      end
    end

    def readable?(source)
      return true if constant(source)

      shape = shape(source)
      shape.kind == :array && shape.args.all? { |item| readable?(item) }
    end

    # The form access execution takes.
    def access_descriptor(access)
      case access.kind
      when :full then { kind: :full, terms: [] }
      when :gin, :gist then access.bound.merge(kind: access.kind, terms: [])
      when :primary, :secondary
        parts = access.equalities.map do |equality|
          { key: equality.key, comparisons: equality.sources.map { |source| ['=', source.expression] }, point: true, terms: equality.sources.map(&:term) }
        end
        if access.range
          parts << { key: access.range.key, comparisons: access.range.terms.map { |term| [term.op, term.source] }, point: false, terms: access.range.terms.map(&:term) }
        end
        { kind: access.kind, name: access.name, parts: parts, terms: parts.flat_map { |part| part[:terms] }, unique: access.unique, partial: access.partial }
      else
        members = access.members.map do |member|
          { key: member.key, source: member.source, clips: member.clip.map(&:term), point: member.point,
            intervals: member.intervals ? member.intervals.length : 0, arrays: (member.intervals || []).count(&:array) }
        end
        { kind: access.kind, name: access.name, tuple_members: members, key: members.first[:key], source: members.find { |member| member[:source] }[:source],
          intervals: members.sum { |member| member[:intervals] }, arrays: members.sum { |member| member[:arrays] },
          terms: members.flat_map { |member| [member[:source], *member[:clips]].compact }, unique: access.unique, partial: access.partial, key_count: access.key_count }
      end
    end

    # Inventory estimates -------------------------------------------------

    def bounded_pages(rows, nodes, height)
      return 0 if rows.zero? || nodes.zero?

      [[rows, height].max, nodes].min
    end

    def index_shape(table, name)
      metadata = table.stored[:native_secondary_metadata]&.[](name) || table.stored[:native_auxiliary_indexes]&.[](name)
      metadata ? [metadata[:node_count], metadata[:height]] : [table.nodes, table.height]
    end

    def scan_inventory(paths, table, filter, produces: false)
      population = table.rows
      structures = paths.map { |access| access_selectivity(access, table, structural: true) }
      selectivities = paths.each_with_index.map do |access, index|
        structures[index].zero? || structures[index].unique? ? structures[index] : access_selectivity(access, table)
      end
      selectivity = selectivity(filter, table)
      output = selectivities.any?(&:zero?) ? 0 : selectivity.rows(population)
      nodes = operator_nodes(filter)
      estimates = paths.each_with_index.map do |access, index|
        estimate = access_estimate(access, table, filter, selectivities[index], population, output, nodes, produces)
        estimate.empty = provably_empty?(access, table, structures[index])
        estimate
      end
      ScanInventory.new(estimates, population, filter, selectivity, nodes)
    end

    def provably_empty?(access, table, structure)
      return false if access.full?
      return true if access.kind == :primary_interval && readable_intervals(access, table)&.empty?

      structure.zero?
    end

    def access_estimate(access, table, _filter, selectivity, population, output, filter_nodes, produces)
      rows = selectivity.rows(population)
      height = table.height
      pages, work = path_pages(access, table, selectivity, population, rows)
      if access.endpoint
        rows = [rows, 1].min
        pages = index_shape(table, access.name)[1]
      end
      if access.kind == :gin && (terms = gin_bound_estimate(table, access))
        rows, work, pages = terms.rows, terms.entries, terms.pages
      end
      estimate = PlanEstimate.new(output)
      estimate.add_unit(PlanUnits::STORAGE_ROW_READ, rows)
      estimate.add_unit(PlanUnits::PAGE_READ, pages)
      if access.index? || %i[gin gist].include?(access.kind)
        estimate.add_unit(PlanUnits::PAGE_READ, EstimateMath.mul(rows, height))
        estimate.add_unit(PlanUnits::INDEX_FETCH, rows)
      elsif !access.full?
        estimate.add_unit(PlanUnits::INDEX_FETCH, point_probes(access, table))
      end
      estimate.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(rows, filter_nodes))
      estimate.add_unit(PlanUnits::ROW_PRODUCED, output) if produces
      estimate.add_unit(PlanUnits::GIN_ENTRY, work) if access.kind == :gin
      estimate.add_unit(PlanUnits::GIST_DESCENT, work) if access.kind == :gist
      AccessEstimate.new(access, output, estimate, estimate.cost, pages, false)
    end

    # [pages of the path, GIN entries or GiST descents]
    def path_pages(access, table, selectivity, population, rows)
      return [table.nodes, 0] if access.full?

      if access.kind == :gin
        names = access.bound[:arm_names]&.uniq || [access.bound[:name]]
        pages = names.sum do |name|
          nodes, height = index_shape(table, name)
          bounded_pages(selectivity.rows(nodes), nodes, height)
        end
        return [pages, rows]
      end
      nodes, height = access.index? ? index_shape(table, access.name) : [table.nodes, table.height]
      pages = bounded_pages(selectivity.rows(nodes), nodes, height)
      [pages, access.kind == :gist ? [population, pages * EstimatorData::DEFAULT_GIST_NODE_ENTRIES].min : 0]
    end

    # The bound on the primary key when it and the whole table are the only
    # paths and it is the cheaper one whatever its operands hold: it reads no
    # more rows and pages, passes no more on, and wins a tie. A point also pays
    # for its fetch, which the rows it leaves out must make up for; under a
    # LIMIT the whole scan may leave them out too.
    def settled_key_bound(paths, table, limited: false)
      access = paths.first
      return unless paths.length == 2 && access.kind == :primary && paths.last.full?
      return access if !access.point? || table.height < 2

      saved = (table.rows - 1) * CostSchedule::STORAGE_ROW_READ + (table.nodes - table.height) * CostSchedule::PAGE_READ
      access if !limited && saved >= CostSchedule::INDEX_FETCH
    end

    # Minimum cost; on an exact tie a provably empty path wins, then the
    # inventory's order.
    def cheapest(estimates)
      estimates.min_by.with_index { |estimate, index| [estimate.cost, estimate.empty ? 0 : 1, index] }
    end

    # A path as a plan node: the filter and output work belong to its parents.
    def scan_estimate(estimate, population, covered: false, access: estimate.access)
      units = estimate.units.dup
      rows = units[PlanUnits::STORAGE_ROW_READ]
      units.units[PlanUnits::OPERATOR_EVAL] = 0
      units.units[PlanUnits::ROW_PRODUCED] = 0
      if covered || access.count_only
        units.units[PlanUnits::PAGE_READ] = estimate.pages
        units.units[PlanUnits::INDEX_FETCH] = 0
        if covered
          units.units[PlanUnits::INDEX_COVER] = rows
        else
          units.units[PlanUnits::STORAGE_ROW_READ] = EstimateMath.add(rows, 31) / 32
        end
      end
      units.rows = rows
      units.logical = population
      units
    end

    # A join search asks for the same scans with every pair of them.
    def bound_scan_estimate(table, access, filter, covered: false)
      inventory = @scan_inventories[[table.object_id, access.object_id, access.endpoint, filter.object_id]] ||= scan_inventory([access], table, filter)
      scan_estimate(inventory.estimates.first, inventory.population, covered: covered)
    end
  end
end
