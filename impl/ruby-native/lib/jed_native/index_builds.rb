# frozen_string_literal: true

module JedNative
  # The scan of a table's rows that builds an index (cost.md §3 "DDL costs"). It pays for each row
  # before it reads the row's key, so a build that fails has paid for the rows it reached. The keys
  # themselves are unmetered.
  module IndexBuilds
    # A key that rows are added to one by one. `seen` holds the values of a unique one, and `reserved`
    # the scalar bytes that computing them took.
    BuiltKey = Struct.new(:definition, :expressions, :predicate, :seen, :reserved)

    private

    def scan_index_build(stored, index)
      names = index[:columns].to_a | catalog_column_names(index.slice(:elements, :where))
      debit(full_scan_pages(stored))
      charge_scan_payload(stored, nil, stored[:columns].each_index.select { |ordinal| names.include?(stored[:columns][ordinal][:name]) })
      key = built_key(index, table_columns(stored))
      return charge_each(stored[:rows].length) unless key
      stored[:rows].each do |row|
        charge
        add_built_key(stored, key, row)
      end
      reserve_written_keys([key])
    ensure
      key&.seen&.close
    end

    # Nil for an index whose keys are stored values that may repeat: no row can fail to build one.
    def built_key(index, columns)
      elements = index[:elements] || index[:columns].map { |name| { expr: { kind: :column, name: name } } }
      return if !index[:unique] && !index[:where] && elements.all? { |element| element[:expr][:kind] == :column }
      expressions = elements.map { |element| compile_index_key(element[:expr], columns, index[:host_deps]) }
      BuiltKey.new(index, expressions, compile_index_predicate(index, columns), index[:unique] ? unaccounted { SpillStateMap.new(self) } : nil, 0)
    end

    # The build computes the keys of a unique index again to write them.
    def reserve_written_keys(keys)
      consume_scalar_bytes(keys.sum { |key| key.seen ? key.reserved : 0 })
    end

    def add_built_key(table, key, row)
      used = @scalar_bytes
      unmetered_index_entries do
        next if key.predicate && evaluate(key.predicate, row) != true
        values = key.expressions.map { |expression| evaluate(expression, row) }
        next if key.seen.nil? || values.any?(&:nil?)
        raise unique_violation(table, key.definition, values, existing: true) unless key.seen.insert(grouping_key(values))
      end
      key.reserved += @scalar_bytes - used
    end
  end
  Engine.include(IndexBuilds)
end
