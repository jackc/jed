# frozen_string_literal: true

module JedNative
  # The key checks of a written row, in the order constraints.md §7 fixes: a
  # candidate's primary key and unique indexes before the next candidate is
  # built, and its foreign keys before the statement pays for its writes.
  module InsertChecks
    # One probe per unique key of a table. Its +admit+ raises 23505 when a
    # candidate repeats the key of a stored row or of an earlier candidate.
    def unique_key_probes(table)
      unique_key_specs(table).map { |spec| unique_key_probe(table, spec) }
    end

    def close_unique_keys(probes)
      probes.each { |probe| probe.seen.close if probe.seen.is_a?(SpillStateMap) }
    end

    # The foreign keys of the rows a statement writes, against the +rows+ it
    # leaves. A writable WITH checks them once all of its statements have run.
    def check_written_references(table, rows, changes)
      foreign = table[:constraints].select { |constraint| constraint[:kind] == :foreign_key }
      return if foreign.empty?
      return @foreign_key_checks[table[:name]] = true if @cte_mutation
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

    UniqueKeySpec = Struct.new(:primary, :name, :ordinals, :expressions, :predicate)
    UniqueKeyProbe = Struct.new(:admit, :seen)

    def unique_key_specs(table)
      columns = table_columns(table)
      specs = table[:constraints].filter_map do |constraint|
        next unless %i[primary_key unique].include?(constraint[:kind])
        ordinals = constraint[:columns].map { |name| columns.index { |column| column[:name] == name } }
        UniqueKeySpec.new(constraint[:kind] == :primary_key, constraint[:name].to_s, ordinals)
      end
      table[:indexes].each do |index|
        next unless index[:unique]
        elements = index[:elements] || index[:columns].map { |name| { expr: { kind: :column, name: name } } }
        expressions = elements.map { |element| compile_bound(element[:expr], columns, index[:host_deps]) }
        specs << UniqueKeySpec.new(false, index[:name], nil, expressions, compile_bound_predicate(index, columns))
      end
      specs.sort_by { |spec| [spec.primary ? 0 : 1, spec.name.b] }
    end

    # A table on disk is probed by key where an index holds it. Otherwise the
    # stored keys are collected once.
    def unique_key_probe(table, spec)
      stored = table[:rows]
      if spec.ordinals && stored.is_a?(PagedRows)
        seen = {}
        admit = lambda do |row|
          key = unique_key(spec, row) or next
          encoded = paged_constraint_key(table, spec.ordinals, key)
          raise Error.new('23505', 'duplicate key') if seen.key?(encoded) ||
                                                       paged_key_exists?(table, stored, spec.ordinals, key, index_name: spec.primary ? nil : spec.name)
          seen[encoded] = true
        end
        return UniqueKeyProbe.new(admit, seen)
      end
      seen = stored.is_a?(Array) ? {} : SpillStateMap.new(self)
      add = lambda do |key|
        next seen.insert(key) if seen.is_a?(SpillStateMap)
        !seen.key?(key) && seen[key] = true
      end
      stored.each { |row| (key = unique_key(spec, row)) && add.call(grouping_key(key)) }
      admit = lambda do |row|
        key = unique_key(spec, row) or next
        raise Error.new('23505', 'duplicate key') unless add.call(grouping_key(key))
      end
      UniqueKeyProbe.new(admit, seen)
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
