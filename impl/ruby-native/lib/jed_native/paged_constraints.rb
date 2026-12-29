# frozen_string_literal: true

module JedNative
  # The rows a statement did not write already satisfy their table's constraints. Its pending rows are
  # checked against those through the table's own indexes, so no check reads the whole table: only an
  # index that a table does not have, or whose trees are not built yet, leaves a scan.
  module PagedConstraints
    ExclusionCheck = Struct.new(:name, :expressions, :operators, :predicate)

    def validate_rows(table, rows)
      return super unless rows.is_a?(PagedRows) || rows.is_a?(PendingRows)
      columns = table_columns(table)
      table[:constraints].each do |constraint|
        case constraint[:kind]
        when :primary_key, :unique
          ordinals = constraint[:columns].map { |name| columns.index { |column| column[:name] == name } }
          primary = constraint[:kind] == :primary_key
          check_unique_key(rows, primary: primary, index: (constraint[:name] unless primary)) { |row| ordinals.map { |ordinal| row[ordinal] } }
        when :foreign_key
          if @checking_foreign_keys
            validate_foreign(table, rows, constraint, columns)
          else
            note_foreign_key_check(table, rows)
          end
        when :exclude
          check_exclusion(rows, constraint, columns)
        else
          super(table.merge(constraints: [constraint], indexes: []), rows)
        end
      end
      table[:indexes].each do |index|
        verify_host_dependencies(index[:host_deps], "index #{index[:name]}")
        next unless index[:unique]
        elements = index[:elements] || index[:columns].map { |name| { expr: { kind: :column, name: name } } }
        expressions = elements.map { |element| compile_bound(element[:expr], columns, index[:host_deps]) }
        predicate = compile_bound_predicate(index, columns)
        unmetered_index_entries do
          check_unique_key(rows, index: index[:name]) do |row|
            next if predicate && evaluate(predicate, row) != true
            expressions.map { |expression| evaluate(expression, row) }
          end
        end
      end
    end

    # The block gives a row's key values, or nil for a row outside the index.
    def check_unique_key(rows, primary: false, index: nil)
      base = rows.base_table if rows.is_a?(PendingRows)
      indexed = base && indexed_key?(base, index)
      seen = indexed ? {} : SpillStateMap.new(self)
      (indexed ? rows.changed_rows : rows).each do |row|
        values = yield row
        next unless values
        if values.any?(&:nil?)
          raise Error.new('23502', 'NULL primary key') if primary
          next
        end
        if indexed
          key = ordered_key(base, index, values)
          taken = seen.key?(key) || stored_key_rows(base, index, values).any? { |stored| !rows.changed?(stored_row_key(base, stored)) }
          seen[key] = true
        else
          taken = !seen.insert(grouping_key(values))
        end
        raise Error.new('23505', 'duplicate key') if taken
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

    # The foreign keys of these rows wait for the end of the statement.
    def note_foreign_key_check(table, rows)
      return if @foreign_key_checks[table[:name]] == true
      return @foreign_key_checks[table[:name]] = true unless rows.is_a?(PendingRows)
      keys = @foreign_key_checks[table[:name]] ||= {}
      rows.edits.each { |key, row| keys[key] = true if row }
    end

    # Each of +rows+ references a key of its parent. A self-reference reads +table+.
    def validate_foreign(table, rows, constraint, columns)
      name = constraint[:table] || constraint[:ref_table] || constraint.dig(:references, :table)
      parent = name == table[:name] ? table : table(name)
      pending = parent[:rows] if parent[:rows].is_a?(PendingRows)
      base = pending ? pending.base_table : parent
      return super unless trees_current?(base) || base[:rows].empty?
      names = constraint[:ref_columns] || constraint[:reference_columns] || constraint.dig(:references, :columns)
      names ||= parent[:constraints].find { |item| item[:kind] == :primary_key }&.dig(:columns)
      raise Error.new('42830', 'no referenced key') unless names
      local = constraint[:columns].map { |name| columns.index { |column| column[:name] == name } }
      remote = names.map { |name| parent[:columns].index { |column| column[:name] == name } }
      written = pending_keys(parent, remote) if pending
      rows.each do |row|
        key = local.map { |ordinal| row[ordinal] }
        if key.any?(&:nil?)
          raise Error.new('23503', 'MATCH FULL does not allow mixed nulls') if constraint[:match] == :full && !key.all?(&:nil?)
          next
        end
        begin
          parent_row = pending && written[column_key(parent, remote, key)]
          found = parent_row && same_key?(parent, remote, parent_row, key) || holds_key?(base, remote, key, pending)
        rescue Error => error
          raise unless %w[22003 22P02].include?(error.sqlstate)
          found = false
        end
        raise Error.new('23503', 'foreign key violation') unless found
      end
    end

    # The rows a statement has written to a referenced table, by key.
    def pending_keys(parent, ordinals)
      parent[:rows].changed_rows.each_with_object({}) do |row, keys|
        key = ordinals.map { |ordinal| row[ordinal] }
        keys[column_key(parent, ordinals, key)] = row if key.none?(&:nil?)
      end
    end

    # gist.md §7: no two rows of the statement's end state may satisfy every element's operator.
    # Unmetered, like every constraint probe.
    def check_exclusion(rows, constraint, columns)
      check = exclusion_check(constraint, columns)
      unmetered_index_entries do
        earlier = []
        (rows.is_a?(PendingRows) ? rows.changed_rows : rows).each do |row|
          values = exclusion_values(check, row) or next
          if earlier.any? { |other| exclusion_conflict?(check, values, other) } || rows.is_a?(PendingRows) && stored_exclusion_row(check, rows, values)
            raise Error.new('23P01', 'exclusion constraint violation')
          end
          earlier << values
        end
      end
    end

    def exclusion_check(constraint, columns)
      ExclusionCheck.new(constraint[:name], constraint[:elements].map { |element| compile(element[:expr], columns) },
                         constraint[:elements].map { |element| element[:op] }, compile_bound_predicate(constraint, columns))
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
