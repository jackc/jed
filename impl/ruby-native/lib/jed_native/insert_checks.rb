# frozen_string_literal: true

module JedNative
  # The key checks of a written row, in the order constraints.md §7 fixes: a
  # candidate's primary key and unique indexes before the next candidate is
  # built.
  module InsertChecks
    # One probe per unique key of a table. Calling it raises 23505 when a
    # candidate repeats the key of a stored row or of an earlier candidate.
    def unique_key_probes(table, keys)
      keys.map { |spec| unique_key_probe(table, spec) }
    end

    private

    UniqueKeySpec = Struct.new(:key, :ordinals, :expressions, :predicate) do
      def primary = key[:kind] == :primary_key
      def name = key[:name].to_s
    end

    def unique_key_specs(table)
      columns = table_columns(table)
      specs = table[:constraints].filter_map do |constraint|
        next unless %i[primary_key unique].include?(constraint[:kind])
        ordinals = constraint[:columns].map { |name| columns.index { |column| column[:name] == name } }
        UniqueKeySpec.new(constraint, ordinals)
      end
      table[:indexes].each do |index|
        next unless index[:unique]
        elements = index[:elements] || index[:columns].map { |name| { expr: { kind: :column, name: name } } }
        expressions = elements.map { |element| compile_index_key(element[:expr], columns, index[:host_deps]) }
        specs << UniqueKeySpec.new(index.slice(*WriteParts::INDEX_FIELDS), nil, expressions, compile_index_predicate(index, columns))
      end
      specs.sort_by { |spec| [spec.primary ? 0 : 1, spec.name.b] }
    end

    def unique_key_probe(table, spec)
      index = spec.name unless spec.primary
      raise Error.new('XX001', "key #{spec.name} has no index") unless indexed_key?(table, index) || !table[:native_primary_metadata]
      seen = {}
      lambda do |row|
        unmetered_index_entries do
          values = unique_key(spec, row) or next
          ordered = ordered_key(table, index, values) if table[:native_primary_metadata]
          @underway.written_keys[row] = ordered.freeze if ordered && spec.primary
          key = ordered || grouping_key(values)
          raise unique_violation(table, spec.key, values) if seen.key?(key) || !stored_key_rows(table, index, values, ordered).none?
          seen[key] = true
        end
      end
    end

    # Nil when the row takes no key: a NULL part, or outside the index predicate.
    def unique_key(spec, row)
      return if spec.predicate && evaluate(spec.predicate, row) != true
      key = spec.ordinals ? spec.ordinals.map { |ordinal| row[ordinal] } : spec.expressions.map { |expression| evaluate(expression, row) }
      key unless key.any?(&:nil?)
    end
  end
  Engine.include(InsertChecks)
end
