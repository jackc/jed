# frozen_string_literal: true

module JedNative
  # What an ALTER TABLE does to the stored rows, once its whole action list has resolved: one rewriting
  # pass that takes each row through every action in turn, then the scans that prove the end state
  # (alter.md §2, §3). Each scan pays for a row before it reads it, so a statement that fails has paid
  # for the rows it reached.
  module AlterRows
    private

    # The rows of `original` as `table` stores them. Each step edits one row in place.
    def rewrite_rows(original, table, steps, rekey:)
      charge_scan_start(original, (0...original[:columns].length).to_a)
      required = stored_not_null(table)
      keys = primary_ordinals(table)
      primary = table[:constraints].find { |constraint| constraint[:kind] == :primary_key }
      seen = unaccounted { SpillStateMap.new(self) } if rekey && !keys.empty?
      rows = original[:rows].map do |stored|
        charge
        resident = resident_references(original, stored) unless stored.respond_to?(:storage_reference)
        source = resident ? ResidentRow.new(stored, resident) : stored
        row = source.respond_to?(:storage_reference) ? CarriedRow.new(source, []) : stored.dup
        steps.each { |step| step.call(row) }
        require_values(table, row, required)
        keys.each { |key| row.discard_storage_reference(key) } if row.is_a?(CarriedRow)
        if resident
          references = row.storage_references
          row = row.to_a
          @underway.carried_values[row] = references
        end
        if seen
          values = keys.map { |key| row[key] }
          raise unique_violation(table, primary, values, existing: true) unless seen.insert(grouping_key(values))
        end
        row
      end
      @underway.rewritten_rows = written_rows(table.merge(rows: [], rowids: [], next_rowid: 0), rows.map { |row| [nil, row] })
      debit(@underway.rewritten_rows.sum(&:compress_units) * CostSchedule::VALUE_COMPRESS)
      guard
      rows
    ensure
      seen&.close
    end

    # The columns that become NOT NULL are read again from the rows that were there.
    def scan_narrowed_columns(original, table, sources)
      narrowed = table[:columns].filter_map do |column|
        source = sources[column]
        [source, column] if source && !column[:virtual] && column[:nullable] == false && original[:columns][source][:nullable] != false
      end
      return if narrowed.empty?
      charge_scan_start(original, narrowed.map(&:first))
      original[:rows].each do |row|
        charge
        narrowed.each { |source, column| raise not_null_violation(table, column[:name]) if absent?(row, source) }
      end
    end

    # The NOT NULL of virtual columns reads their expressions (generated-columns.md §4.1). `paid` rows
    # were read by this statement's rewrite.
    def scan_virtual_not_null(original, table, ordinals, paid:)
      return if ordinals.empty?
      columns = table_columns(table)
      expressions = ordinals.map { |ordinal| compile({ kind: :column, native_ordinal: ordinal }, columns) }
      charge_scan_start(original, (0...original[:columns].length).to_a) unless paid
      table[:rows].each do |row|
        paid ? guard : charge
        expressions.each_with_index do |expression, position|
          raise not_null_violation(table, table[:columns][ordinals[position]][:name]) if evaluate(expression, row).nil?
        end
      end
    end

    # Each row meets every CHECK and unique key of `constraints` and `indexes` before the next row is
    # read. The foreign keys follow, then the exclusions.
    def validate_alter_constraints(original, table, constraints, indexes, paid:)
      return if constraints.empty? && indexes.empty?
      columns = table_columns(table)
      charge_scan_start(original, (0...original[:columns].length).to_a) unless paid
      checks = constraints.select { |constraint| constraint[:kind] == :check }.sort_by { |check| check[:name].b }.map do |check|
        [check[:name], compile_bound(check[:expr], columns, check[:host_deps])]
      end
      keys = constraints.select { |constraint| constraint[:kind] == :unique }.map do |constraint|
        built_key(constraint.merge(unique: true), columns)
      end
      keys.concat(indexes.filter_map { |index| built_key(index, columns) }).sort_by! { |key| key.definition[:name].b }
      table[:rows].each do |row|
        paid ? guard : charge
        checks.each { |name, expression| raise check_violation(table, name) if evaluate(expression, row) == false }
        keys.each { |key| add_built_key(table, key, row) }
      end
      reserve_written_keys(keys)
      foreign, exclusions = %i[foreign_key exclude].map do |kind|
        constraints.select { |constraint| constraint[:kind] == kind }.sort_by { |constraint| constraint[:name].b }
      end
      foreign.each { |constraint| validate_alter_foreign(table, constraint, columns) }
      exclusions.each { |constraint| validate_alter_exclusion(table, constraint, columns) }
    ensure
      keys&.each { |key| key.seen&.close }
    end

    # A foreign key of the table to itself compares each row to the parents in turn, until one matches.
    def validate_alter_foreign(table, constraint, columns)
      return validate_foreign(table, table[:rows], constraint, columns) unless constraint[:table] == table[:name]
      local, remote = constraint.values_at(:columns, :ref_columns).map do |names|
        names.map { |name| columns.index { |column| column[:name] == name } }
      end
      parents = table[:rows].map do |row|
        key = remote.map { |ordinal| row[ordinal] }
        column_key(table, remote, key) if key.none?(&:nil?)
      end
      table[:rows].each do |row|
        key = local.map { |ordinal| row[ordinal] }
        if key.any?(&:nil?)
          raise mixed_reference(table, constraint) if constraint[:match] == :full && !key.all?(&:nil?)
          next
        end
        wanted = reference_key(table, remote, key)
        found = parents.any? do |parent|
          charge_checked
          parent && parent == wanted
        end
        raise missing_reference(table, constraint, table, key) unless found
      end
    end

    # The key a reference looks for, or nil when no value of the referenced columns can equal it.
    def reference_key(table, ordinals, key)
      column_key(table, ordinals, key)
    rescue Error => error
      raise unless %w[22003 22P02].include?(error.sqlstate)
    end

    # Every pair of rows that the exclusion's predicate admits is one comparison.
    def validate_alter_exclusion(table, constraint, columns)
      check = exclusion_check(constraint, columns)
      members = unmetered_index_entries do
        table[:rows].filter_map do |row|
          next if check.predicate && evaluate(check.predicate, row) != true
          [exclusion_values(check, row)]
        end
      end
      members.each_with_index do |(values), position|
        members.first(position).each do |(other)|
          charge_checked
          next unless values && other && exclusion_conflict?(check, values, other)
          raise exclusion_violation(table, constraint, values, other, existing: true)
        end
      end
    end

    # The block of pages and large values of a scan. A row of it is paid for when it is read.
    def charge_scan_start(table, columns)
      return if table[:rows].empty?
      debit(full_scan_pages(table))
      charge_scan_payload(table, nil, columns)
    end

    def stored_not_null(table)
      table[:columns].each_index.reject { |ordinal| table[:columns][ordinal][:virtual] || table[:columns][ordinal][:nullable] != false }
    end

    def require_values(table, row, ordinals)
      ordinals.each { |ordinal| raise not_null_violation(table, table[:columns][ordinal][:name]) if absent?(row, ordinal) }
    end

    def absent?(row, ordinal) = row.respond_to?(:null_at?) ? row.null_at?(ordinal) : row[ordinal].nil?
  end
  Engine.include(AlterRows)
end
