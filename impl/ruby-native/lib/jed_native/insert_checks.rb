# frozen_string_literal: true

module JedNative
  # The key checks of a written row, in the order constraints.md §7 fixes: a
  # candidate's primary key and unique indexes before the next candidate is
  # built, and its foreign keys before the statement pays for its writes.
  module InsertChecks
    # One probe per unique key of a table. Calling it raises 23505 when a
    # candidate repeats the key of a stored row or of an earlier candidate.
    def unique_key_probes(table)
      unique_key_specs(table).map { |spec| unique_key_probe(table, spec) }
    end

    # The foreign keys of the rows a statement writes, against the +rows+ it
    # leaves. A writable WITH checks them once all of its statements have run.
    def check_written_references(table, rows, changes)
      foreign = table[:constraints].select { |constraint| constraint[:kind] == :foreign_key }
      return if foreign.empty?
      return if @cte_mutation
      columns = table_columns(table)
      stored = table.merge(rows: rows)
      foreign.sort_by { |constraint| constraint[:name].to_s.b }.each do |constraint|
        ordinals = constraint[:columns].map { |name| columns.index { |column| column[:name] == name } }
        written = changes.filter_map do |before, after|
          after if after && !(before && ordinals.all? { |ordinal| before[ordinal] == after[ordinal] })
        end
        validate_foreign(stored, written, constraint, columns) unless written.empty?
      end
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
        expressions = elements.map { |element| compile_bound(element[:expr], columns, index[:host_deps]) }
        specs << UniqueKeySpec.new(index, nil, expressions, compile_bound_predicate(index, columns))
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
          key = table[:native_primary_metadata] ? ordered_key(table, index, values) : grouping_key(values)
          raise unique_violation(table, spec.key, values) if seen.key?(key) || !stored_key_rows(table, index, values).none?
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
