# frozen_string_literal: true

module JedNative
  # Per-row key metering (spec/design/cost.md §3 "sort_key / hash_key"). A sort,
  # a grouping or dedup table, and a window's partitioning charge each row's key
  # values once, by logical payload, where the row enters the operator. The
  # comparisons and probes inside them stay unmetered. A charge that is zero
  # adds no guard, so fixed-width and NULL keys move no abort point.
  module KeyMetering
    # One sort-key value: collate per code point for a collated text or text[]
    # key, otherwise sort_key per payload byte. An array without a text element
    # carries no label of its own, so its slot names the collation.
    def charge_sort_key(value, slot_label = nil)
      units = if (value.is_a?(String) || value.is_a?(Bpchar) || value.is_a?(Array)) && (label = CollationRules.label(value) || value.is_a?(Array) && slot_label) && label.table && !label.conflict
        collation_points(value)
      else
        LogicalMemory.payload(value)
      end
      charge_checked(units) if units.positive?
    end

    def charge_sort_keys(values, labels = nil)
      values.each_with_index { |value, index| charge_sort_key(value, labels && labels[index]) }
    end

    # The key values of a row a grouping, dedup, or partition table receives.
    def charge_hash_keys(values)
      values.each do |value|
        next if value.is_a?(Integer) || value.nil?
        charge_hash_key(value)
      end
    end

    def charge_hash_key(value)
      units = LogicalMemory.payload(value)
      charge_checked(hash_work(units)) if units.positive?
    end

    # Short payloads keep their setup price; later bytes cost a word at a time.
    def hash_work(bytes)
      bytes <= 8 ? bytes : 8 + (bytes - 1) / 8
    end
  end
  Engine.include(KeyMetering)
end
