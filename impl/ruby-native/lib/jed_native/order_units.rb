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

    def nulls_first_order?(order)
      nulls = order[:nulls]
      nulls ? nulls.to_s == 'first' : descending_order?(order)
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

    extend self
  end
  Engine.include(OrderUnits)
end
