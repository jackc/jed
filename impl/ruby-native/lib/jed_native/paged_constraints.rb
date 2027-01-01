# frozen_string_literal: true

module JedNative
  # The rows a statement did not write already satisfy their table's constraints. Its pending rows are
  # checked against those through the table's own indexes, so no check reads the whole table: only an
  # index that a table does not have, or whose trees are not built yet, leaves a scan.
  module PagedConstraints
    ExclusionCheck = Struct.new(:name, :expressions, :operators, :predicate)

    # Every constraint but the foreign keys, which check_written_references checks.
    def validate_rows(table, rows)
      return if table[:constraints].empty? && table[:indexes].empty?
      columns = table_columns(table)
      table[:constraints].each do |constraint|
        case constraint[:kind]
        when :primary_key, :unique
          ordinals = constraint[:columns].map { |name| columns.index { |column| column[:name] == name } }
          check_unique_key(table, rows, constraint) { |row| ordinals.map { |ordinal| row[ordinal] } }
        when :exclude
          check_exclusion(table, rows, constraint, columns)
        when :check
          verify_host_dependencies(constraint[:host_deps], "check #{constraint[:name]}")
          expression = compile_bound(constraint[:expr], columns, constraint[:host_deps])
          if constraint[:host_deps] && host_dependencies(expression, check: true) != constraint[:host_deps]
            raise Error.new('XX002', 'CHECK resolved host dependency changed')
          end
          raise Error.new('42804', 'CHECK must be boolean') unless %w[boolean unknown].include?(expression.type)
          rows.each { |row| raise check_violation(table, constraint[:name]) if evaluate(expression, row) == false }
        end
      end
      table[:indexes].each do |index|
        verify_host_dependencies(index[:host_deps], "index #{index[:name]}")
        check_unique_index(table, rows, index, columns) if index[:unique]
      end
    end

    # The table without the keys that an UPDATE of the columns `ordinals` leaves as they were, in which
    # the stored rows already differ. A key with a variable-width column stays: reading a long value of
    # it is charged.
    def with_assigned_keys(table, ordinals)
      codec = statistics_codec
      unassigned = table[:columns].each_with_index.reject { |column, ordinal| ordinals.include?(ordinal) || column[:generated] || !codec.fixed_width(column) }
      unassigned = unassigned.map { |column, _| column[:name] }
      constraints = table[:constraints].reject { |key| %i[primary_key unique].include?(key[:kind]) && (key[:columns] - unassigned).empty? }
      indexes = table[:indexes].reject do |index|
        index[:unique] && index[:elements].nil? && index[:where].nil? && index[:host_deps].to_a.empty? && (index[:columns] - unassigned).empty?
      end
      table.merge(constraints: constraints, indexes: indexes)
    end

    def check_unique_index(table, rows, index, columns = table_columns(table))
      elements = index[:elements] || index[:columns].map { |name| { expr: { kind: :column, name: name } } }
      expressions = elements.map { |element| compile_index_key(element[:expr], columns, index[:host_deps]) }
      predicate = compile_index_predicate(index, columns)
      unmetered_index_entries do
        check_unique_key(table, rows, index) do |row|
          next if predicate && evaluate(predicate, row) != true
          expressions.map { |expression| evaluate(expression, row) }
        end
      end
    end

    # The block gives a row's values for +key+, a primary key, a UNIQUE constraint or a unique index,
    # or nil for a row outside a partial index.
    def check_unique_key(table, rows, key)
      index = key[:name] unless key[:kind] == :primary_key
      base = rows.base_table if rows.is_a?(PendingRows)
      indexed = base && indexed_key?(base, index)
      seen = indexed ? {} : unaccounted { SpillStateMap.new(self) }
      (indexed ? rows.changed_rows : rows).each do |row|
        values = yield row
        next unless values
        if values.any?(&:nil?)
          raise not_null_violation(table, key[:columns][values.index(nil)]) if key[:kind] == :primary_key
          next
        end
        if indexed
          stored_key = ordered_key(base, index, values)
          taken = seen.key?(stored_key) || stored_key_rows(base, index, values).any? { |stored| !rows.changed?(stored_row_key(base, stored)) }
          seen[stored_key] = true
        else
          taken = !seen.insert(grouping_key(values))
        end
        raise unique_violation(table, key, values, existing: !rows.is_a?(PendingRows)) if taken
      end
    ensure
      seen.close if seen.is_a?(SpillStateMap)
    end

    # Whether a key can be looked up in a table's primary key (no name) or in its ordered index.
    def indexed_key?(table, name)
      return false unless table[:native_primary_metadata] && (trees_current?(table) || table[:rows].empty?)
      name.nil? ? !table[:native_primary_metadata][:columns].empty? : !!table.dig(:native_secondary_metadata, name)
    end

    def ordered_key(table, name, values) = name ? secondary_prefix_key(table, name, values) : primary_prefix_key(table, values)

    # The primary key or ordered index over exactly `ordinals`: [name, its columns], or nil.
    def key_over(table, ordinals)
      primary = table.dig(:native_primary_metadata, :columns) or return
      wanted = ordinals.sort
      return [nil, primary] if !primary.empty? && primary.sort == wanted
      name, details = (table[:native_secondary_metadata] || {}).find do |_, index|
        !index[:predicate] && index[:columns].none?(&:nil?) && index[:columns].sort == wanted
      end
      [name, details[:columns]] if name
    end

    # Whether some stored row of `table` holds `key` in its columns `ordinals`, other than those that
    # `pending` writes.
    def holds_key?(table, ordinals, key, pending = nil)
      return false if table[:rows].empty?
      name, columns = key_over(table, ordinals)
      rows = columns ? stored_key_rows(table, name, columns.map { |column| key[ordinals.index(column)] }) : table[:rows]
      rows.any? { |row| !pending&.changed?(stored_row_key(table, row)) && same_key?(table, ordinals, row, key) }
    end

    def same_key?(table, ordinals, row, key)
      values = ordinals.map { |ordinal| row[ordinal] }
      return false if values.any?(&:nil?)
      ordinals.each_with_index do |ordinal, index|
        type = table[:columns][ordinal][:type]
        next unless %w[i16 i32 i64 decimal f32 f64].include?(type)
        return false unless Types.compare(values[index], key[index]).zero?
      end
      column_key(table, ordinals, values) == column_key(table, ordinals, key)
    end

    def column_key(table, ordinals, key)
      codec = table[:native_primary_codec] || statistics_codec
      ordinals.each_with_index.map do |ordinal, index|
        column = table[:columns][ordinal]
        collation = column[:collation]
        codec.key_body(column[:type], statistics_value(column[:type], key[index]), collation == 'C' ? nil : collation)
      end.join.b
    end

    # Each of +rows+ references a key of its parent. A self-reference reads +table+.
    def validate_foreign(table, rows, constraint, columns)
      name = constraint[:table] || constraint[:ref_table] || constraint.dig(:references, :table)
      parent = name == table[:name] ? table : table(name)
      pending = parent[:rows] if parent[:rows].is_a?(PendingRows)
      base = pending ? pending.base_table : parent
      names = constraint[:ref_columns] || constraint[:reference_columns] || constraint.dig(:references, :columns)
      names ||= parent[:constraints].find { |item| item[:kind] == :primary_key }&.dig(:columns)
      raise Error.new('42830', 'no referenced key') unless names
      local = constraint[:columns].map { |name| columns.index { |column| column[:name] == name } }
      remote = names.map { |name| parent[:columns].index { |column| column[:name] == name } }
      current = trees_current?(base) || base[:rows].empty?
      referenced = rows_by_key(parent, remote, current ? pending.changed_rows : parent[:rows]) if pending || !current
      rows.each do |row|
        key = local.map { |ordinal| row[ordinal] }
        if key.any?(&:nil?)
          raise mixed_reference(table, constraint) if constraint[:match] == :full && !key.all?(&:nil?)
          next
        end
        begin
          parent_row = referenced && referenced[column_key(parent, remote, key)]
          found = parent_row && same_key?(parent, remote, parent_row, key) || current && holds_key?(base, remote, key, pending)
        rescue Error => error
          raise unless %w[22003 22P02].include?(error.sqlstate)
          found = false
        end
        raise missing_reference(table, constraint, parent, key) unless found
      end
    end

    def rows_by_key(parent, ordinals, rows)
      rows.each_with_object({}) do |row, keys|
        key = ordinals.map { |ordinal| row[ordinal] }
        keys[column_key(parent, ordinals, key)] = row if key.none?(&:nil?)
      end
    end

    # gist.md §7: no two rows of the statement's end state may satisfy every element's operator.
    # Unmetered, like every constraint probe.
    def check_exclusion(table, rows, constraint, columns)
      check = exclusion_check(constraint, columns)
      unmetered_index_entries do
        earlier = []
        (rows.is_a?(PendingRows) ? rows.changed_rows : rows).each do |row|
          values = exclusion_values(check, row) or next
          other = earlier.find { |candidate| exclusion_conflict?(check, values, candidate) }
          if !other && rows.is_a?(PendingRows) && (stored = stored_exclusion_row(check, rows, values))
            other = exclusion_values(check, stored)
          end
          raise exclusion_violation(table, constraint, values, other, existing: !rows.is_a?(PendingRows)) if other
          earlier << values
        end
      end
    end

    def exclusion_check(constraint, columns)
      ExclusionCheck.new(constraint[:name], constraint[:elements].map { |element| compile_index_key(element[:expr], columns) },
                         constraint[:elements].map { |element| element[:op] }, compile_index_predicate(constraint, columns))
    end

    # The values a row is compared by, or nil for one that conflicts with nothing: outside the
    # predicate, with a NULL, or with an empty range under `&&`.
    def exclusion_values(check, row)
      return if check.predicate && evaluate(check.predicate, row) != true
      values = check.expressions.map { |expression| evaluate(expression, row) }
      return if values.any?(&:nil?)
      values unless values.each_with_index.any? { |value, index| check.operators[index] == '&&' && value.is_a?(RangeValue) && value.empty }
    end

    def exclusion_conflict?(check, left, right)
      check.operators.each_with_index.all? { |operator, index| exclusion_match?(operator, left[index], right[index]) }
    end

    # A stored row that conflicts with `values` and that the statement does not write.
    def stored_exclusion_row(check, rows, values)
      base = rows.base_table
      return if base[:rows].empty?
      candidates = if (index = base.dig(:native_auxiliary_indexes, check.name))
        found = gist_candidates(base, check.name, values, check.operators)
        found && index[:kind] == 'gist' && found[:keys].map { |key| stored_point(base, key) }
      elsif base.dig(:native_secondary_metadata, check.name)
        stored_key_rows(base, check.name, values)
      end
      (candidates || base[:rows]).find do |row|
        next if rows.changed?(stored_row_key(base, row))
        other = exclusion_values(check, row)
        other && exclusion_conflict?(check, values, other)
      end
    end
  end
  Engine.prepend(PagedConstraints)
end
