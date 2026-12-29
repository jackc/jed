# frozen_string_literal: true

module JedNative
  # Both two-base INNER orientations compete using resident catalog facts.
  # Physical order changes never change the logical column slots returned to
  # expression resolution.
  module JoinPlanner
    JOIN_RANK = { index: 0, hash: 1, nested: 2 }.freeze

    # A complete primary key proves uniqueness for a single base input.
    # An already joined prefix can duplicate its component keys.
    def hash_match_count(matches, keys, outer, inner, left_rows, right_rows)
      [outer, inner].each_with_index do |source, side|
        next unless source && source[:kind] == :table && !@ctes.key?(source[:name])
        pk = @tables.dig(source[:name], :native_primary_metadata, :columns)
        next if !pk || pk.empty? || !(pk - keys.map { |key| key[side] }).empty?
        matches = [matches, side.zero? ? right_rows : left_rows].min
      end
      matches
    end

    # Cost only matched bucket entries before adding preserved outer rows.
    # At a fixed edge the staged probe competes with ordinary scans without
    # introducing another join order (estimator.md §10.1).
    def fixed_join_choice(outer, inner, left, right, scan_cost, on, keys, index, matches)
      work = expression_work(on)
      alternatives = []
      if keys
        bytes = keys.sum { |_, _, type| FileFormat::STORAGE_WIDTH.fetch(type, 1) }
        checks = hash_match_count(matches, keys, outer, inner, left, right)
        cost = scan_cost + (left + right) * bytes + checks * (bytes + 4 * keys.size + work)
        alternatives << [cost, :hash, checks]
      end
      alternatives << [scan_cost + left * right * work, :nested, matches] if !keys || index
      if index
        scan = index[:access]
        cost = scan[:scan_cost] + scan[:scan_rows] * expression_work(index[:filter]) + scan[:output_rows] * work
        alternatives << [left * cost, :index, left * scan[:output_rows]]
      end
      alternatives.min_by { |cost, algorithm, _| [[cost, QueryPlans::MAX_ESTIMATE].min, JOIN_RANK.fetch(algorithm)] }
    end

    def materialize_from(sources, joins, predicate = nil)
      plan = @explain_runtime_plans && @explain_join_plans&.[](@native_scan_statement&.object_id)
      plan ||= base_join_plan(sources, joins, predicate, @native_scan_statement)
      return super unless plan
      left = source_relation(plan[:outer])
      inner = plan[:inner].merge(native_join_algorithm: plan[:algorithm], native_index_plan: plan[:index])
      if plan[:ordered]
        scope = left.columns + ParameterBindings.new(self, nil).relation_columns(inner)
        inner = inner.merge(native_join_window: { target: plan[:target], filter: predicate && compile_filter(predicate, scope) })
      end
      join_start = @cost if plan[:node]
      result = join(left, inner, joins.first[:kind], joins.first[:on], nil)
      plan[:node].actual = (plan[:outer_node].actual || 0) + @cost - join_start if plan[:node]
      if plan[:reverse]
        width = left.columns.length
        order = (width...result.columns.length).to_a + (0...width).to_a
        reordered = Relation.new(columns: order.map { |index| result.columns[index] }, rows: result.rows.map { |row| order.map { |index| row[index] } })
        query_memory_transfer(result, reordered) if @query_memory
        result = reordered
      end
      [result, plan[:ordered] ? nil : predicate, plan[:ordered]]
    end

    def base_join_plan(sources, joins, predicate, statement)
      return unless two_base_join?(sources, joins)
      if %i[inner cross].include?(joins.first[:kind])
        two_base_join_plan(sources.first, joins.first, predicate, statement)
      else
        fixed_join_plan(sources.first, joins.first, predicate)
      end
    end

    def two_base_join?(sources, joins)
      return false unless sources.length == 1 && joins.length == 1
      return false if joins.first[:using] || joins.first[:natural]
      [sources.first, joins.first[:relation]].all? do |source|
        source && source[:kind] == :table && !source[:lateral] && @tables.key?(source[:name]) && !@ctes.key?(source[:name])
      end
    end

    def two_base_join_plan(first, edge, where, statement)
      second = edge[:relation]
      sources = [first, second]
      analyzer = ParameterBindings.new(self, nil)
      scopes = sources.map { |source| analyzer.relation_columns(source) }
      labels = sources.map { |source| source[:alias] || source[:name] }
      raise Error.new('42712', 'table name specified more than once') unless labels.uniq.length == labels.length
      inventories = sources.each_with_index.map do |source, index|
        join_scan_candidates(source, scopes[index])
      end
      candidates = []
      [[0, 1], [1, 0]].each do |outer_index, inner_index|
        outer, inner = sources[outer_index], sources[inner_index]
        scope = scopes[outer_index] + scopes[inner_index]
        on = edge[:on] && compile_filter(edge[:on], scope)
        original = second[:native_original_on] || edge[:on]
        gate = original && compile_filter(original, scope)
        filter = where && compile_filter(where, scope)
        inventories[0].product(inventories[1]).each do |scans|
        outer_rows, inner_rows = scans[outer_index][:output_rows], scans[inner_index][:output_rows]
        pairs = [outer_rows * inner_rows, QueryPlans::MAX_ESTIMATE].min
        joined_rows = estimate_join_rows(pairs, on, scope, sources)
        output_rows = estimate_join_rows(joined_rows, filter, scope, sources)
        ordered = join_driver_ordered?(statement, outer, scans[outer_index])
        target = ordered ? join_window_target(statement) : nil
        starts = if ordered && target.zero?
          0
        elsif ordered && output_rows > target
          [outer_rows, (target * outer_rows + output_rows - 1) / output_rows].min
        else outer_rows
        end
        visited = starts * inner_rows
        residual_work = expression_work(filter)
        output_work = ordered ? [output_rows, target].min : output_rows
        common = scans[outer_index][:pipeline_cost] + scans[inner_index][:pipeline_cost] +
          joined_rows * residual_work + output_work
        nested = common + visited * expression_work(on)
        base = { reverse: outer_index == 1, outer: outer.merge(native_access_plan: scans[outer_index]),
                 inner: inner.merge(native_access_plan: scans[inner_index], native_original_on: original, native_join_where: second[:native_join_where]),
                 ordered: ordered, target: target, rows: output_rows, join_rows: estimate_join_rows(visited, on, scope, sources), output_count: output_work, scans: [scans[outer_index], scans[inner_index]],
                 on: on, filter: filter, sources: [outer, inner], scope: scope }
        candidates << base.merge(algorithm: :nested, cost: nested)
        if (keys = hash_join_keys(gate, scopes[outer_index].length, costed: true))
          bytes = keys.sum { |_, _, type| FileFormat::STORAGE_WIDTH.fetch(type, 1) }
          matches = hash_match_count(estimate_join_rows(visited, on, scope, sources), keys, outer, inner, starts, inner_rows)
          total = hash_match_count(joined_rows, keys, outer, inner, outer_rows, inner_rows)
          output = estimate_join_rows(total, filter, scope, sources)
          delivered = ordered ? [output, target].min : output
          cost = scans.sum { |scan| scan[:pipeline_cost] } + total * residual_work + delivered +
            (inner_rows + starts) * bytes + matches * (bytes + 4 * keys.length + expression_work(on))
          candidates << base.merge(algorithm: :hash, cost: cost, keys: keys, join_rows: matches, rows: output, output_count: delivered)
        end
        metadata = Relation.new(columns: scopes[outer_index], rows: [])
        (join_index_plan(metadata, base[:inner], edge[:kind], edge[:on], nil, choose: false, all: true) || []).each do |index|
          scan = index[:access]
          local_work = expression_work(index[:filter])
          inl_where = join_unbound_terms(filter, index, scopes[outer_index].length)
          inl_pairs = outer_rows * scan[:output_rows]
          # The access estimate already accounts for the sibling join bound.
          # ON still runs for every candidate, without a second selectivity fold.
          inl_joined = inl_pairs
          logical = scans[outer_index][:logical_rows] * scans[inner_index][:logical_rows]
          inl_output = [inl_joined, estimate_predicate(logical, inl_where)].min
          inl_starts = if ordered && target.zero?
            0
          elsif ordered && inl_output > target
            [outer_rows, (target * outer_rows + inl_output - 1) / inl_output].min
          else outer_rows
          end
          filtered_pairs = inl_starts * scan[:output_rows]
          cost = scans[outer_index][:pipeline_cost] + inl_starts * (scan[:scan_cost] + scan[:scan_rows] * local_work + scan[:output_rows] * expression_work(on)) +
            filtered_pairs * residual_work + (ordered ? [inl_output, target].min : inl_output)
          candidates << base.merge(algorithm: :index, cost: cost, index: index, rows: inl_output, join_rows: filtered_pairs, output_count: ordered ? [inl_output, target].min : inl_output)
        end
        end
      end
      candidates.min_by do |candidate|
        accesses = [candidate[:scans][0], candidate[:index] ? candidate[:index][:access] : candidate[:scans][1]]
        [[candidate[:cost], QueryPlans::MAX_ESTIMATE].min, candidate[:reverse] ? 1 : 0,
         accesses.map { |access| [AccessPlanning::ACCESS_RANK.fetch(access[:kind]), access[:name].to_s.b] }, JOIN_RANK.fetch(candidate[:algorithm])]
      end
    end

    private

    def join_scan_candidates(source, scope)
      stored = @tables.fetch(source[:name])
      predicate = source[:native_access_predicate] && compile_filter(source[:native_access_predicate], scope)
      filter = source[:native_pushed_filter] && compile_filter(source[:native_pushed_filter], scope)
      scan_access_candidates(stored, predicate).reject { |access| access[:kind] == :secondary && access[:parts].empty? }.each do |access|
        estimate_scan_candidate(stored, predicate, access, nil)
        access[:output_rows] = [access[:scan_rows], estimate_predicate(stored[:rows].length, filter)].min
        access[:logical_rows] = estimate_predicate(stored[:rows].length, filter)
        access[:pipeline_cost] = access[:scan_cost] + access[:scan_rows] * expression_work(filter)
      end.sort_by { |access| [AccessPlanning::ACCESS_RANK.fetch(access[:kind]), access[:name].to_s.b] }
    end

    def estimate_join_rows(rows, expression, scope, sources)
      return rows unless expression
      unless expression.kind == :binary && expression.value == '=' && expression.args.all? { |term| term.kind == :column }
        # A subtree whose columns all belong to one base relation is priced by that relation's
        # statistics (estimator.md §10.1); a left-deep OR chain then prices each owned prefix so.
        owned = estimate_owned_rows(rows, expression, scope, sources)
        return owned if owned
      end
      if expression.kind == :binary && expression.value == 'and'
        return expression.args.reduce(rows) { |count, term| estimate_join_rows(count, term, scope, sources) }
      end
      if expression.kind == :binary && expression.value == 'or'
        return [rows, expression.args.sum { |term| estimate_join_rows(rows, term, scope, sources) }].min
      end
      # The NDV join rule reads two different relations' columns; two of one relation are that
      # relation's own predicate (estimator.md §10.1).
      if expression.kind == :binary && expression.value == '=' && expression.args.all? { |term| term.kind == :column } &&
         expression.args.map { |term| scope[term.value]&.dig(:table) }.uniq.length == 2
        facts = expression.args.map do |term|
          column = scope[term.value]
          source = sources.find { |input| (input[:alias] || input[:name]) == column[:table] }
          stored = source && @tables[source[:name]]
          ordinal = stored && stored[:columns].index { |entry| entry[:name] == column[:name] }
          ordinal && statistics_distribution(stored, ordinal)
        end
        if facts.all? { |fact| fact && fact[:ndv] }
          left, right = facts
          numerator = left[:nonnull] * right[:nonnull]
          denominator = left[:rows] * right[:rows] * [left[:ndv], right[:ndv], 1].max
          return denominator.zero? ? 0 : [QueryPlans::MAX_ESTIMATE, (rows * numerator + denominator - 1) / denominator].min
        end
      end
      estimate_predicate(rows, expression)
    end

    OWNER_KINDS = %i[column literal param binary unary quantified].freeze

    # The rows of `expression` over `rows` joined pairs when one analyzed base relation owns it: its
    # columns, reached through comparisons, AND / OR, NOT / IS NULL and quantified comparisons, all
    # read that relation. nil otherwise.
    def estimate_owned_rows(rows, expression, scope, sources)
      owner = nil
      pending = [expression]
      until pending.empty?
        node = pending.pop
        next unless OWNER_KINDS.include?(node.kind)
        if node.kind == :column
          column = scope[node.value]
          label = column && column[:table]
          return nil unless label
          return nil if owner && owner != label
          owner = label
        else
          pending.concat((node.args || []).grep(Expression))
        end
      end
      return nil unless owner
      source = sources.find { |input| (input[:alias] || input[:name]) == owner }
      stored = source && source[:kind] == :table && @tables[source[:name]]
      return nil unless stored && stored[:storage_statistics]&.any?
      ordinals = {}
      scope.each_with_index do |column, index|
        next unless column[:table] == owner
        ordinal = stored[:columns].index { |entry| entry[:name] == column[:name] }
        ordinals[index] = ordinal if ordinal
      end
      local = owned_expression(expression, ordinals)
      return nil unless local
      previous = @native_estimate_table
      begin
        @native_estimate_table = stored
        estimate = statistics_predicate(local, stored)
      ensure
        @native_estimate_table = previous
      end
      estimate && estimate_scale(rows, estimate, stored[:rows].length)
    end

    # The expression with its owner's column slots renumbered to the base table's ordinals (an
    # explicit stack: an IN list's chain must not recurse per element).
    def owned_expression(root, ordinals)
      copies = {}.compare_by_identity
      pending = [[root, false]]
      until pending.empty?
        node, visited = pending.pop
        next if copies.key?(node)
        if node.kind == :column
          return nil unless ordinals.key?(node.value)
          copies[node] = node.dup.tap { |copy| copy.value = ordinals[node.value] }
          next
        end
        children = node.args.is_a?(Array) ? node.args.grep(Expression) : []
        if visited || children.empty?
          copy = node.dup
          copy.args = node.args.map { |argument| argument.is_a?(Expression) ? copies.fetch(argument) : argument } if node.args.is_a?(Array)
          flag = node.instance_variable_get(:@native_in_list)
          copy.instance_variable_set(:@native_in_list, flag) if flag
          copies[node] = copy
        else
          pending << [node, true]
          children.each { |child| pending << [child, false] }
        end
      end
      copies[root]
    end

    def join_unbound_terms(expression, index, width)
      return unless expression
      bound = index[:access][:terms] || (index[:access][:parts] || []).flat_map { |part| part[:terms] }
      remaining = conjunctions(expression).reject do |term|
        local = join_bound_expression(term, width)
        bound.any? { |used| same_key_expression?(local, used) }
      end
      remaining.reduce { |left, right| Expression.new(kind: :binary, type: 'boolean', value: 'and', args: [left, right]) }
    end

    def join_window_target(statement)
      limit = plan_constant(compile(statement[:limit], []))
      offset = statement[:offset] ? plan_constant(compile(statement[:offset], [])) : 0
      limit.zero? ? 0 : limit + (offset || 0)
    end

    def join_driver_ordered?(statement, source, access)
      return false unless statement && statement[:limit] && !statement[:distinct] && (statement[:group_by] || []).empty? && !contains_aggregate?(statement[:columns]) && !contains_window?(statement[:columns])
      return false unless %i[full primary primary_interval].include?(access[:kind])
      orders = statement[:order_by] || []
      return false if orders.empty?
      limit = plan_constant(compile(statement[:limit], []))
      offset = statement[:offset] ? plan_constant(compile(statement[:offset], [])) : 0
      return false unless limit.is_a?(Integer) && limit >= 0 && (offset.nil? || offset.is_a?(Integer) && offset >= 0)
      table = @tables.fetch(source[:name])
      keys = table[:native_primary_metadata][:columns]
      return false if keys.empty? || orders.length > keys.length
      orders.each_with_index.all? do |order, index|
        node = order[:expr]
        if node[:kind] == :literal && node[:value].is_a?(Integer)
          node = statement[:columns][node[:value] - 1]&.dig(:expr)
        elsif node[:kind] == :column && !node[:table]
          projection = statement[:columns].find { |entry| entry[:alias] == node[:name] }
          node = projection[:expr] if projection
        end
        node && node[:kind] == :column && node[:name] == table[:columns][keys[index]][:name] &&
          (!node[:table] || node[:table] == (source[:alias] || source[:name])) && order[:direction] != :desc
      end
    end
  end

  Engine.prepend(JoinPlanner)
end
