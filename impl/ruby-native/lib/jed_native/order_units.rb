# frozen_string_literal: true

module JedNative
  # The sort and dedup stage of the materialized SELECT path: which rows a sort
  # receives, what each pays, and what a DISTINCT retains (cost.md §2, §3
  # "sort_key / hash_key"; grammar.md §10, §11).
  module OrderUnits
    FULL_SORT = 8
    TOP_K = 4
    SMALL_TOP_K = 2
    SMALL_TOP_K_ROWS = 32
    MAX_ROWS = (1 << 63) - 1

    # The rows a blocking sort of a plain SELECT must keep: OFFSET + LIMIT, or
    # nil when it sorts everything. LIMIT 0 keeps none whatever the OFFSET.
    def top_k_rows(limit, offset)
      return nil unless limit
      return 0 if limit.zero?
      return nil if offset > MAX_ROWS - limit
      offset + limit
    end

    def order_units(top_k)
      return FULL_SORT unless top_k
      top_k <= SMALL_TOP_K_ROWS ? SMALL_TOP_K : TOP_K
    end

    # Every row a blocking sort receives pays before the sort reads its keys.
    def charge_order_work(rows, units)
      debit(rows * units * CostSchedule::ORDER_WORK)
    end

    # A new group key, SELECT DISTINCT row or aggregate DISTINCT value.
    def charge_state_entry(count = 1)
      debit(count * CostSchedule::STATE_ENTRY)
    end

    # Stable: +entries+ hold [item, keys]. Input order breaks a full tie.
    def stable_sort(entries, orders)
      if entries.all? { |entry| entry[1].all?(Integer) }
        signs = orders.map { |order| descending_order?(order) ? -1 : 1 }
        entries.each_with_index.sort_by do |entry, ordinal|
          keys = entry[1]
          keys.length == 1 ? [keys[0] * signs[0], ordinal] : keys.each_with_index.map { |key, i| key * signs[i] } << ordinal
        end.map(&:first)
      else
        entries.each_with_index.sort do |(left, a), (right, b)|
          comparison = compare_order_keys(left[1], right[1], orders)
          comparison.zero? ? a <=> b : comparison
        end.map(&:first)
      end
    end

    def compare_order_keys(left, right, orders)
      orders.each_with_index do |order, i|
        comparison = order_compare(left[i], right[i], order)
        return comparison unless comparison.zero?
      end
      0
    end

    def descending_order?(order)
      order[:desc] || order[:direction].to_s.downcase == 'desc'
    end

    # A direct-column DISTINCT dedups before its sort, so only first occurrences
    # reach it (grammar.md §11). Answers each key over the projected row, or nil when
    # the shape does not qualify.
    def projected_distinct_keys(compiled, keys, grouped, windowed)
      return nil if grouped || windowed || keys.empty?
      bare = ->(expression) { expression.kind == :collate ? expression.args.first : expression }
      return nil unless compiled.all? { |expression| bare.call(expression).kind == :column }
      projected = keys.map do |key|
        column = bare.call(key)
        slot = compiled.index { |expression| bare.call(expression).value == column.value } if column.kind == :column
        next nil unless slot
        output = Expression.new(kind: :column, type: column.type, value: slot, extra: column.extra)
        next output if key.equal?(column)
        Expression.new(kind: :collate, type: key.type, value: key.value, args: [output], extra: key.extra)
      end
      projected unless projected.include?(nil)
    end

    # Sorts the row contexts of the query and, for DISTINCT ON, keeps the first
    # of each run of its leading +dedup_width+ keys.
    # A computed key stays charged to +key_owner+ with the row it was appended to.
    # A top-k sort (+keep+ rows) drops the rest of +source+ (memory.md §5.3).
    def sort_contexts(contexts, keys, orders, units:, dedup_width: nil, key_owner: nil, keep: nil, source: nil)
      charge_order_work(contexts.length, units)
      owner = query_memory_owner if @query_memory
      computed = keys.each_index.select { |i| computed_sort_key?(keys[i]) }
      entries = contexts.map do |context|
        row, group = context
        values = keys.map { |key| evaluate(key, row, group) }
        query_memory_add(key_owner, computed.sum { |i| LogicalMemory.value_bytes(values[i], keys[i].type) }) if key_owner && !computed.empty?
        [context, values]
      end
      entries.each do |_, values|
        charge_sort_keys(values)
        query_memory_add(owner, query_memory_collation_bytes(values, owner)) if owner
      end
      entries = stable_sort(entries, orders)
      if dedup_width
        leading = orders.take(dedup_width)
        previous = nil
        entries.select! do |_, values|
          fresh = !previous || !compare_order_keys(values, previous, leading).zero?
          previous = values if fresh
          fresh
        end
      end
      query_memory_release(owner) if owner
      if keep
        entries = entries.first(keep)
        if key_owner
          query_memory_release(key_owner)
          query_memory_readmit(source, entries.map { |(row, _), _| row })
          entries.each { |_, values| query_memory_add(key_owner, computed.sum { |i| LogicalMemory.value_bytes(values[i], keys[i].type) }) }
        end
      end
      entries.map(&:first)
    end

    # Ruby's hash equality is SQL grouping equality except for NaN, which equals
    # itself. Hash lookup tests identity first, so one shared NaN object is enough.
    def grouping_key(values)
      return values unless values.any? { |value| holds_nan?(value) }
      values.map { |value| shared_nan(value) }
    end

    def holds_nan?(value)
      case value
      when Float then value.nan?
      when Array then value.any? { |item| holds_nan?(item) }
      else false
      end
    end

    def shared_nan(value)
      return value unless holds_nan?(value)
      value.is_a?(Float) ? Float::NAN : value.dup.map! { |item| shared_nan(item) }
    end

    # Projects every row and keeps first occurrences.
    def distinct_rows(contexts, compiled, columns, output_owner)
      seen = {}
      owner = query_memory_owner if @query_memory
      types = compiled.map(&:type)
      rows = []
      contexts.each do |row, group|
        values = compiled.map { |expression| evaluate(expression, row, group) }
        charge_hash_keys(values)
        key = grouping_key(values)
        next if seen.key?(key)
        query_memory_add(owner, MemorySchedule::ENTRY + query_memory_key_bytes(values, types)) if owner
        seen[key] = true
        query_memory_add_row(output_owner, values, columns) if output_owner
        charge_state_entry
        rows << values
      end
      query_memory_release(owner) if owner
      rows
    end

    def sort_projected_rows(rows, keys, orders)
      charge_order_work(rows.length, FULL_SORT)
      entries = rows.map do |row|
        values = keys.map { |key| evaluate(key, row) }
        charge_sort_keys(values)
        [row, values]
      end
      stable_sort(entries, orders).map(&:first)
    end
  end
  Engine.include(OrderUnits)
end
