# frozen_string_literal: true

module JedNative
  # EXISTS subqueries answered without running them per row (planner.md §3.3.2): from
  # a hash of the inner keys, or by one index descent per outer row.
  module PlanExistence
    # `node` is the EXISTS expression in the outer filter and `body` its plan.
    # `inner` and `outer` are the equal columns of the two rows, `local` the
    # conjuncts over the body's own row and `candidate` the other comparisons of
    # the two rows. `index` probes the inner table instead of hashing it, and
    # `local` then has every conjunct but the equality; `target` is the
    # primary-key probe of the body's second table. `work` is one hash build, or
    # one probe.
    class ExistenceJoin
      attr_accessor :node, :body, :anti, :local, :candidate, :inner, :outer, :types, :work, :probe_work, :test_work, :index, :target
      # What the build of the hash by column compiles to (column_lookups.rb).
      attr_accessor :scan
      # What reads the rows of the index and tests many at once (existence_probes.rb).
      attr_accessor :reader, :run_test

      def initialize(body)
        @body = body
        @inner = []
        @outer = []
        @types = []
        @probe_work = @test_work = 0
        @work = PlanEstimate.new
      end

      def index_only? = @target.nil? && @local.nil?

      def estimate(calls)
        return PlanEstimate.new if calls.zero?
        return @work.repeat(calls) if @index

        @work.dup.add_unit(PlanUnits::HASH_PROBE, EstimateMath.mul(calls, @probe_work)).add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(calls, @test_work))
      end
    end

    HASH_CALLS = 8

    def select_existence_joins(plan)
      return if plan.relations.length != 1 || plan.contradiction? || !movable?(plan.relations.first)

      filter = plan.residual_filter
      return unless filter && %i[and not subquery].include?(shape(filter).kind)

      table = base_table(plan.relations.first)
      calls = nil
      conjuncts(filter).each do |term|
        anti = shape(term).kind == :not
        node = anti ? shape(term).lhs : term
        next unless shape(node).kind == :subquery && shape(node).value == :exists && node.extra[:native_subplan].is_a?(QueryPlan::SelectPlan)

        body = node.extra[:native_subplan]
        if calls.nil? && plan.limit.nil? && plan.offset.nil? && body.relations.length == 1
          calls = bound_scan_estimate(table, plan.physical.accesses.first || PlanAccess::FULL, plan.filter).rows
        end
        join = existence_candidate(body, table, calls || -1)
        next unless join

        join.node = node
        join.anti = anti
        @existence_joins[node] = join
        plan.physical.existence << join
      end
    end

    def existence_body?(body)
      return false unless body.relations.length.between?(1, 2) && movable?(body.relations.first) && body.filter && !body.contradiction?

      !bounded_tail?(body) && !body.aggregate && body.windows.empty? && !body.distinct && body.distinct_on.nil? && body.order.empty? &&
        body.projections.all? { |expression| %i[column const null].include?(shape(expression).kind) }
    end

    def existence_candidate(body, outer, calls)
      return nil unless existence_body?(body)

      inner = base_table(body.relations.first)
      join = ExistenceJoin.new(body)
      terms = conjuncts(body.filter)
      return nil if terms.length > 64

      residual = nil
      terms.each do |term|
        column, other = correlated_columns(term)
        if column
          return nil unless inner.local(column)

          if shape(term).op == '='
            type = inner.column_type(column)
            return nil unless @engine.send(:hash_join_key_pair?, type, outer.column_type(other))

            join.inner << column
            join.outer << other
            join.types << type
            next
          end
          return nil unless body.relations.length == 1 && comparison_collation(term) == ''

          join.candidate = conjunction([join.candidate, term])
        else
          return nil unless pushdown_safe?(term)

          join.local = conjunction([join.local, term])
        end
        residual = conjunction([residual, term])
      end
      return nil if join.inner.empty?

      [join.local, join.candidate, residual].each { |filter| @engine.send(:mark_filter_conjunction, filter) }
      indexed = index_existence(join, inner, residual)
      return indexed unless body.relations.length == 1 && calls >= HASH_CALLS

      probe = price_existence_hash(join, inner) && indexed ? index_probe_cost(indexed) : estimate_query(body).root.cost
      join.estimate(calls).cost < EstimateMath.mul(calls, probe) ? join : indexed
    end

    # The columns of the inner and the outer row that a comparison is between.
    def correlated_columns(term)
      compare = shape(term)
      return nil unless compare.kind == :compare

      left, right = shape(compare.lhs), shape(compare.rhs)
      left, right = right, left if left.kind == :outer
      [left.value, right.value] if left.kind == :column && right.kind == :outer && right.level.zero?
    end

    # True when statistics cover every conjunct the build applies.
    def price_existence_hash(join, inner)
      widths = join.inner.each_with_index.map { |column, index| key_width(join.body, column, join.types[index]) }
      join.probe_work = widths.sum { |width| hash_join_work(width) }
      join.work = bound_scan_estimate(inner, PlanAccess::FULL, nil)
      rows = join.work.rows
      passing, known = existence_build_rows(join.local, inner, rows)
      join.work.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(rows, nodes(join.local)))
      join.work.add_unit(PlanUnits::HASH_BUILD, EstimateMath.mul(passing, join.probe_work))
      if join.candidate
        # A probe compares the whole key with one row, and tests that.
        join.probe_work += hash_join_work(widths.sum { |width| 4 + width })
        join.test_work = nodes(join.candidate)
      end
      known
    end

    def index_probe_cost(indexed)
      work = indexed.work.dup
      work.units[PlanUnits::INDEX_FETCH] = [1, work[PlanUnits::INDEX_FETCH]].max
      work.cost
    end

    # [rows the hash holds, whether statistics cover every conjunct]
    def existence_build_rows(filter, table, rows)
      return [rows, true] unless filter
      return [rows, false] unless conjuncts(filter).all? { |term| leaf_statistics(term, table) }

      [selectivity(filter, table).rows(rows), true]
    end

    # Index probes --------------------------------------------------------

    def index_existence(join, driver, residual)
      body = join.body
      access = body.physical.accesses.first
      return nil unless join.inner.length == 1 && access&.kind == :secondary && access.equalities.length == 1 && access.range.nil?

      sources = access.equalities.first.sources
      return nil unless sources.length == 1

      source = sources.first.expression
      return nil unless shape(source).kind == :outer && source.value == [0, join.outer.first]

      indexed = join.dup
      indexed.index, indexed.local = access, residual
      if body.relations.length == 2
        indexed.target = existence_target(body, driver)
        return nil unless indexed.target
      end
      indexed.work = estimate_index_existence(indexed, driver)
      indexed
    end

    # The body's second table, when each driver row names one row of it.
    def existence_target(body, driver)
      return nil if physical_ordinal(body, 0) != 0 || !movable?(body.relations[1]) || body.joins.first.kind != :inner || body.joins.first.on.nil?

      access, on = body.physical.probes[1], shape(body.joins.first.on)
      return nil unless access&.kind == :primary && on.kind == :compare && on.op == '=' && shape(on.lhs).kind == :column && shape(on.rhs).kind == :column
      return nil unless access.key_count == 1 && access.point? && access.equalities.first.sources.length == 1 && access.equalities.first.ranges.empty?

      target = base_table(body.relations[1])
      column, key = [on.lhs.value, on.rhs.value].minmax
      source = access.equalities.first.sources.first.expression
      return nil unless column < target.offset && key == target.offset + target.primary_key.first && shape(source).kind == :sibling && source.value[1] == column

      hash_key_pair?(body, column, key) ? access : nil
    end

    def estimate_index_existence(join, driver)
      body = join.body
      entries = bound_scan_estimate(driver, join.index, body.filter).rows
      work = PlanEstimate.new
      work.add_unit(PlanUnits::PAGE_READ, index_shape(driver, join.index.name)[1])
      return work.add_unit(PlanUnits::STORAGE_ROW_READ, [entries, 1].min) if join.index_only?

      probes, hits = existence_target_rows(join, driver, entries)
      residual = join.local ? plan_selectivity(body, join.local) : Selectivity::ALL
      visited = required_input(residual, 1, entries, hits)
      work.add_unit(PlanUnits::STORAGE_ROW_READ, EstimateMath.mul(visited, 2))
      work.add_unit(PlanUnits::PAGE_READ, EstimateMath.mul(visited, driver.height))
      work.add_unit(PlanUnits::INDEX_FETCH, visited)
      if join.target
        target = base_table(body.relations[1])
        probes = EstimateMath.ceil_mul_div(probes, visited, entries)
        hits = EstimateMath.ceil_mul_div(hits, visited, entries)
        work.add_unit(PlanUnits::PAGE_READ, EstimateMath.mul(probes, target.height))
        work.add_unit(PlanUnits::INDEX_FETCH, target.height < 2 ? 0 : probes)
        work.add_unit(PlanUnits::STORAGE_ROW_READ, hits)
        work.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(hits, nodes(body.joins.first.on)))
      else
        hits = visited
      end
      work.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(hits, nodes(join.local)))
    end

    # [target probes, rows they find] over `entries` driver rows.
    def existence_target_rows(join, driver, entries)
      return [entries, entries] unless join.target

      target = base_table(join.body.relations[1])
      statistics = driver.statistics(join.target.equalities.first.sources.first.expression.value[1])
      probes = statistics&.rows&.positive? ? EstimateMath.ceil_mul_div(entries, statistics.nonnull, statistics.rows) : entries
      hits = probes
      if target.rows.zero?
        hits = 0
      elsif statistics&.ndv && statistics.ndv > target.rows
        hits = EstimateMath.ceil_mul_div(probes, target.rows, statistics.ndv)
      end
      [probes, hits]
    end

    # Primary-key order with LIMIT ----------------------------------------

    OrderedExistence = Struct.new(:read, :filter)
    OrderedProbe = Struct.new(:join, :height, :hits, :misses)

    # Statistics that hold every value of an unchanged integer column.
    def complete_integer_fact(table, column)
      return nil unless integer_type?(table.column_type(column))

      fact = table.fact(column)
      fact if fact && !fact[:stale] && fact[:sample_rows] == fact[:analyzed_rows] && table.rows == fact[:analyzed_rows]
    end

    # The position of a key among the outer keys, 0 when it is not one.
    def key_ranks(fact, rows)
      return nil if fact.nil? || rows != fact[:analyzed_rows] || rows.zero?

      common = fact[:mcv] || []
      if common.length == rows
        ranks = common.map(&:first).sort.each_with_index.to_h { |value, index| [value, index + 1] }
        return ->(key) { ranks.fetch(key, 0) }
      end
      histogram = fact[:histogram] || []
      return nil if histogram.length < 2 || histogram.last - histogram.first != rows - 1

      low, high = histogram.first, histogram.last
      ->(key) { key.between?(low, high) ? key - low + 1 : 0 }
    end

    # The inner keys, all of which pass, or nil when that is not certain.
    def existence_keys(join, driver)
      fact = complete_integer_fact(driver, join.inner.first)
      return nil if fact.nil? || join.anti && !join.index_only?

      common = fact[:mcv] || []
      covered = common.sum { |_, frequency| frequency }
      return nil unless covered == fact[:sample_nonnull_rows]

      if covered.positive? && !join.index_only?
        smallest = common.map { |_, frequency| frequency }.push(fact[:analyzed_rows]).min
        _, hits = existence_target_rows(join, driver, smallest)
        return nil if (join.local ? plan_selectivity(join.body, join.local) : Selectivity::ALL).rows(hits) <= 1
      end
      common.map(&:first)
    end

    # Counts the outer rows read, in key order, until LIMIT rows pass.
    def estimate_ordered_existence(plan, rows, target)
      joins = plan.physical.existence
      return nil if joins.length > 64 || plan.physical.primary_order.nil? || plan.distinct_on || !streaming_scan?(plan)
      return nil unless (plan.physical.accesses.first || PlanAccess::FULL).full?

      outer = base_table(plan.relations.first)
      return nil unless outer.primary_key.length == 1

      key = outer.primary_key.first
      ranks = key_ranks(complete_integer_fact(outer, key), rows)
      terms = conjuncts(plan.filter)
      return nil unless ranks && terms.length == joins.length

      listed = Hash.new(0)
      positive = 0
      probes = joins.each_with_index.map do |join, index|
        node = shape(terms[index]).kind == :not ? shape(terms[index]).lhs : terms[index]
        return nil unless node.equal?(join.node) && join.index && join.outer.first == key

        driver = base_table(join.body.relations.first)
        keys = existence_keys(join, driver)
        return nil unless keys

        positive |= 1 << index unless join.anti
        keys.each do |value|
          rank = ranks.call(value)
          next if rank.zero?

          rank = rows - rank + 1 if plan.physical.primary_order == :reverse
          listed[rank] |= 1 << index
        end
        OrderedProbe.new(join, index_shape(driver, join.index.name)[1], 0, 0)
      end
      existence_prefix(rows, plan.limit.zero? ? 0 : target, listed, positive, probes)
    end

    # `listed` maps an outer row's position to the joins that find its key.
    def existence_prefix(rows, target, listed, positive, probes)
      filter = PlanEstimate.new
      read = 0
      visit = lambda do |mask, count|
        filter.logical += count if mask == positive
        next if count.zero? || filter.rows == target

        if mask == positive
          count = [count, target - filter.rows].min
          filter.rows += count
        end
        read += count
        probes.each_with_index do |probe, index|
          hit = mask[index] == 1
          hit ? probe.hits += count : probe.misses += count
          break if hit == probe.join.anti
        end
      end
      previous = 0
      listed.keys.sort.each do |rank|
        visit.call(0, rank - previous - 1)
        visit.call(listed[rank], 1)
        previous = rank
      end
      visit.call(0, rows - previous)
      filter.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(probes.length - 1, read))
      probes.each do |probe|
        filter.add_unit(PlanUnits::OPERATOR_EVAL, EstimateMath.mul(probe.join.anti ? 2 : 1, probe.hits + probe.misses))
        filter.add_units(probe.join.estimate(probe.hits))
        filter.add_unit(PlanUnits::PAGE_READ, EstimateMath.mul(probe.height, probe.misses))
      end
      OrderedExistence.new(read, filter)
    end
  end
end
