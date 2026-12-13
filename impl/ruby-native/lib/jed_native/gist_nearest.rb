# frozen_string_literal: true

module JedNative
  # GiST distance ordering (gist.md §6.2). The frontier bounds can only
  # exclude work. Exact distances and storage keys decide every winner.
  module GistNearest
    private

    def gist_nearest_path(stored, access, orders, keys, predicate, limit, offset)
      return unless access[:kind] == :full && !access[:provably_empty] && stored[:collation_skew].to_a.empty?
      return unless limit.is_a?(Integer) && limit.positive? && offset.is_a?(Integer) && limit + offset <= QueryPlans::MAX_ESTIMATE
      exact = keys.first
      return unless exact.kind == :host_call && exact.type == 'f64' && exact.extra&.dig(:operator)
      return unless exact.value.strict && exact.value.volatility != :volatile
      return if orders.first[:direction] == :desc || orders.first[:nulls] == :first
      return if predicate && !pushdown_safe?(predicate)
      primary = stored.dig(:native_primary_metadata, :columns) || []
      return unless keys.drop(1).each_with_index.all? do |key, i|
        key.kind == :column && !primary.empty? && (i >= primary.length || key.value == primary[i] && orders[i + 1][:direction] != :desc)
      end
      indexes = stored[:native_auxiliary_indexes] || {}
      indexes.keys.sort_by(&:b).each do |name|
        index = indexes[name]
        next unless index[:kind] == 'gist' && !index[:predicate] && index[:expressions].size == 1
        opclass = index.dig(:opclasses, 0, :opclass)
        next unless opclass && !opclass.ordering.empty?
        key = index[:expressions].first
        operand, probe = exact.args
        symbol = exact.extra[:operator]
        if same_key_expression?(key, probe)
          operand, probe = probe, operand
          symbol = exact.extra[:commutator]
        end
        next unless opclass.ordering.key?(symbol) && same_key_expression?(key, operand)
        next unless host_registry.operators_for(symbol).any? { |op| op.left == operand.type && op.right == probe.type }
        next unless %i[literal param outer].include?(probe.kind) || scan_constant?(probe) && pushdown_safe?(probe)
        return { name: name, index: index, probe: probe, exact: exact, lower: opclass.ordering[symbol] }
      end
      nil
    end

    def estimate_gist_nearest(node, nearest, stored, predicate, target)
      rows = node.rows
      cap = [required_scan_input(predicate, target, rows, rows), rows].min
      pages = node.cost - rows
      if cap < rows
        pages = cap.zero? ? 0 : [pages, [cap, stored[:native_primary_metadata][:height]].max].min
      end
      node.rows = cap
      node.cost = [pages + cap * (1 + CostSchedule::INDEX_FETCH + expression_work(nearest[:exact])), QueryPlans::MAX_ESTIMATE].min
      node.detail = node.detail.sub('Full scan') { "GiST nearest: using #{nearest[:name]}" }
    end

    def gist_nearest_select(stored, nearest, resolved, limit, offset)
      scope, columns, predicate = resolved.scope, resolved.columns, resolved.predicate
      output = cursor_output(columns)
      output_owner = query_memory_owner if @query_memory && query_memory_collect_result?
      start = @cost
      filter_cost = produced_cost = emitted = 0
      probe = evaluate(nearest[:probe], [])
      qualifies = lambda do |row|
        next true unless predicate
        before = @cost
        accepted = evaluate(predicate, row) == true
        filter_cost += @cost - before
        accepted
      end
      emit = lambda do |row|
        if offset.positive?
          offset -= 1
          next
        end
        before = @cost
        values = resolved.expressions.map { |expression| evaluate(expression, row) }
        query_memory_add_row(output_owner, values, columns) if output_owner
        charge
        produced_cost += @cost - before
        emitted += 1
        output << values
      end
      unless probe.nil? || !nearest[:index][:tree]
        gist_nearest_winners(stored, nearest, probe, scope, limit + offset, qualifies, &emit)
      end
      if emitted < limit
        # Omitted NULL keys and exact NULL distances share one storage-order pass.
        charge(full_scan_pages(stored))
        charge_scan_payload(stored)
        ordinals = stored[:native_primary_entries]&.lazy&.map(&:last) || stored[:rows].each_index
        scan_rows(stored, ordinals).each do |row|
          charge
          next unless qualifies.call(row)
          next unless probe.nil? || evaluate(nearest[:exact], row).nil?
          emit.call(row)
          break if emitted == limit
        end
      end
      if @explain_profile_frames
        profile_accumulate(:scan, @cost - start - filter_cost - produced_cost)
        profile_accumulate(:filter, @cost - start - produced_cost) if predicate
        profile_checkpoint(:root)
      end
      result = Relation.new(columns: columns, rows: output)
      query_memory_attach(result, output_owner) if output_owner
      result
    end

    def gist_nearest_winners(stored, nearest, probe, scope, capacity, qualifies)
      index = nearest[:index]
      # Reversing the comparison makes the sort heap a min-heap. Nodes
      # precede keys, with FIFO order for nodes at the same lower bound.
      priority = lambda do |a, b|
        cmp = Types.compare(b[0], a[0])
        cmp = b[1] <=> a[1] if cmp.zero?
        cmp.zero? ? b[2] <=> a[2] : cmp
      end
      compare = lambda do |a, b|
        cmp = Types.compare(a[0], b[0])
        cmp.zero? ? a[1] <=> b[1] : cmp
      end
      if @query_memory
        pending, held = query_memory_owner, query_memory_owner
        mask = query_memory_mask(scope)
        query_memory_add(pending, MemorySchedule::ENTRY)
      end
      frontier = [[-Float::INFINITY, 0, 0, index[:tree]]]
      seen, winners, serial = Set.new, [], 0
      until frontier.empty?
        charge(0)
        break if winners.length == capacity && Types.compare(frontier.first[0], winners.first[0]).positive?
        _, kind, key, node = frontier.first
        tail = frontier.pop
        unless frontier.empty?
          frontier[0] = tail
          sort_heap_down(frontier, 0, priority)
        end
        size = MemorySchedule::ENTRY + (kind.zero? ? 0 : key.bytesize)
        query_memory_release(pending, size) if pending
        if node
          charge(CostSchedule::PAGE_READ)
          query_memory_add(pending, MemorySchedule::ENTRY + 4) if pending
          raise Error.new('XX001', 'GiST page reached twice') if node[:page] && !seen.add?(node[:page])
          node = node.load if node.is_a?(PagedGistNode)
          leaf = node[:leaf]
          charge(CostSchedule::GIST_DESCENT) unless leaf
          node[leaf ? :entries : :children].each do |bounds, child|
            lower = nil
            if leaf || !bounds.first.empty?
              charge(CostSchedule::OPERATOR_EVAL)
              lower = nearest[:lower]&.call(bounds.first, probe)
            end
            query_memory_add(pending, MemorySchedule::ENTRY + (leaf ? child.bytesize : 0)) if pending
            serial += 1
            frontier << [lower || -Float::INFINITY, leaf ? 1 : 0, leaf ? child : serial, leaf ? nil : child]
            sort_heap_up(frontier, frontier.length - 1, priority)
          end
          next
        end
        ordinal = index[:row_positions].fetch(key) { raise Error.new('XX001', 'missing GiST row') }
        row = scan_rows(stored, [ordinal], lookup: true).first
        charge
        next unless qualifies.call(row)
        distance = evaluate(nearest[:exact], row)
        next if distance.nil?
        entry = [distance, key, row]
        full = winners.length == capacity
        next if full && !compare.call(entry, winners.first).negative?
        if held
          query_memory_release(held, winners.first[3]) if full
          entry << size + query_memory_row_bytes(row, scope, mask)
          query_memory_add(held, entry[3])
        end
        if full
          winners[0] = entry
          sort_heap_down(winners, 0, compare)
        else
          winners << entry
          sort_heap_up(winners, winners.length - 1, compare)
        end
      end
      frontier.clear
      seen.clear
      query_memory_release(pending)
      winners.sort!(&compare).reverse!
      until winners.empty?
        _, _, row, bytes = winners.pop
        query_memory_release(held, bytes) if held
        yield row
      end
    ensure
      query_memory_release(pending)
      query_memory_release(held)
    end
  end
  Engine.prepend(GistNearest)
end
