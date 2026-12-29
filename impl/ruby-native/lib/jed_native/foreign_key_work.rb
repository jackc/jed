# frozen_string_literal: true

module JedNative
  # Referential actions and reverse foreign-key checks (constraints.md §6.6,
  # §6.11). An action rewrites its child table as one generated UPDATE or DELETE
  # and applies that table's own actions before the next key. NO ACTION and
  # RESTRICT inspect the statement's end state.
  module ForeignKeyWork
    MAX_ACTION_DEPTH = 256

    def enforce_references(parent, changes, operation)
      return if changes.empty?
      # An action reads and writes the tables this statement's own rows are in.
      merge_cte_write if @cte_mutation && !@cte_mutation[:merged]
      if @reverse_check_statement != @foreign_key_checks.object_id
        @reverse_check_statement = @foreign_key_checks.object_id
        @reverse_checks = []
      end
      event = operation == :delete ? :on_delete : :on_update
      references = @tables.values.flat_map do |child|
        child[:constraints].filter_map { |foreign| [child[:name], foreign] if foreign[:kind] == :foreign_key && foreign[:table] == parent[:name] }
      end
      references.sort_by! { |child, foreign| [child.b, foreign[:name].b] }
      checked, acting = references.partition { |_, foreign| [nil, :no_action, :restrict].include?(foreign[event]) }
      acting.each do |name, foreign|
        transitions = reference_transitions(parent, foreign, changes)
        run_reference_action(@tables[name], parent, foreign, foreign[event], operation, transitions) unless transitions.empty?
      end
      checked.each do |name, foreign|
        transitions = reference_transitions(parent, foreign, changes)
        next if transitions.empty?
        @foreign_key_checks[name] = true
        remote = referenced_columns(parent, foreign)
        transitions.each { |key, _| @reverse_checks << [name, foreign[:name], parent[:name], remote, key] }
      end
    end

    def flush_foreign_keys
      if @reverse_check_statement == @foreign_key_checks.object_id && @reverse_checks && !@reverse_checks.empty?
        refresh_primary_indexes
        @reverse_checks.each_with_index.sort_by { |(entry, index)| [entry[0].b, entry[1].b, index] }.each do |(child_name, constraint_name, parent_name, remote, key), _|
          child, parent = @tables[child_name], @tables[parent_name]
          next unless child && parent
          foreign = child[:constraints].find { |constraint| constraint[:name] == constraint_name }
          next unless foreign
          indices = remote.map { |name| parent[:columns].index { |column| column[:name] == name } }
          next if parent[:rows].any? { |row| fk_tuple_equal?(indices.map { |index| row[index] }, key) }
          fk_reverse_check(child, parent, foreign, remote, key)
        end
        @reverse_checks.clear
      end
      super
    end

    private

    def referenced_columns(parent, foreign)
      foreign[:ref_columns] || parent[:constraints].find { |constraint| constraint[:kind] == :primary_key }[:columns]
    end

    # The complete referenced tuples that +changes+ removed, each with the tuple
    # that replaced it.
    def reference_transitions(parent, foreign, changes)
      ordinals = referenced_columns(parent, foreign).map { |name| parent[:columns].index { |column| column[:name] == name } }
      transitions = changes.filter_map do |before, after|
        old = ordinals.map { |index| before[index] }
        current = after && ordinals.map { |index| after[index] }
        [old, current] unless old.any?(&:nil?) || current && fk_tuple_equal?(old, current)
      end
      transitions.uniq(&:first)
    end

    def run_reference_action(child, parent, foreign, action, operation, transitions)
      guard
      depth = @reference_action_depth || 0
      if depth >= MAX_ACTION_DEPTH
        raise Error.new('54001', "referential action depth exceeds the maximum of #{MAX_ACTION_DEPTH}")
      end
      @reference_action_depth = depth + 1
      refresh_primary_indexes
      child = @tables[child[:name]]
      locals = foreign[:columns].map { |name| child[:columns].index { |column| column[:name] == name } }
      if action == :cascade && operation == :delete
        targets = fk_gather(child, parent, foreign, transitions)
        changes = targets.map { |row, _| [row, nil] }
        write = :delete
      else
        checks = mutation_checks(child)
        defaults = action == :set_default ? locals.map { |index| (default = child[:columns][index][:default]) && compile(default, []) } : []
        generated = child[:columns].each_index.select do |index|
          child[:columns][index][:generated] && generation_references(child[:columns][index]).intersect?(foreign[:columns])
        end
        generation = generation_plan(child, generated) unless generated.empty?
        targets = fk_gather(child, parent, foreign, transitions)
        changes = targets.map do |row, tuple|
          replacement = mutation_copy_row(child, row)
          locals.each_with_index do |index, position|
            value = case action
                    when :cascade then tuple[position]
                    when :set_default then defaults[position] && evaluate(defaults[position], [])
                    end
            replacement[index] = assign(value, child[:columns][index])
          end
          compute_generated(child, replacement, generation) if generation
          validate_candidate(child, replacement, checks)
          [row, replacement]
        end
        write = :update
      end
      return if changes.empty?
      rows, rowids = replaced_rows(child, changes)
      if write == :update
        validate_rows(child.merge(constraints: child[:constraints].reject { |constraint| constraint[:kind] == :check }), rows)
      end
      written = written_rows(child, changes)
      charge_row_writes(changes, written)
      stage_table_writes(child, written, write)
      @tables[child[:name]] = child.merge(rows: rows, rowids: rowids)
      enforce_references(child, changes, write)
      guard
    ensure
      @reference_action_depth = depth if depth
    end

    def replaced_rows(table, changes)
      if table[:rows].is_a?(PagedRows)
        rows = PendingRows.new(table)
        changes.each { |before, after| rows.replace(before, after) }
        return [rows, rows.rowids]
      end
      replacements = {}.compare_by_identity
      changes.each { |before, after| replacements[before] = after }
      rows, rowids = [], []
      table[:rows].each_with_index do |row, index|
        row = replacements[row] if replacements.key?(row)
        next unless row
        rows << row
        rowids << table[:rowids]&.dig(index)
      end
      [rows, rowids]
    end

    def fk_tuple_equal?(left, right)
      !left.any?(&:nil?) && !right.any?(&:nil?) && left.zip(right).all? { |a, b| Types.compare(a, b).zero? }
    end

    def fk_access_path(child, parent, foreign, remote)
      locals = foreign[:columns].map { |name| child[:columns].index { |column| column[:name] == name } }
      width = locals.length
      collations_match = locals.each_with_index.all? do |ordinal, index|
        column = child[:columns][ordinal]
        next true unless collatable_type?(column[:type])
        other = parent[:columns].find { |entry| entry[:name] == remote[index] }
        collation = column[:collation] || 'C'
        collation == (other[:collation] || 'C') && !(child[:collation_skew] || []).include?(collation)
      end
      return [nil, locals] unless collations_match
      primary = child[:native_primary_metadata]
      if primary && primary[:columns].first(width).sort == locals.sort
        return [{ kind: :primary, columns: primary[:columns].first(width) }, locals]
      end
      (child[:native_secondary_metadata] || {}).sort_by { |name, _| name.b }.each do |name, metadata|
        next if metadata[:predicate]
        columns = metadata[:columns].first(width)
        next if columns.length != width || columns.any?(&:nil?) || columns.sort != locals.sort
        next unless metadata[:types].drop(width).all? { |type| statistics_codec.fixed_width(type) }
        return [{ kind: :secondary, name: name, columns: columns }, locals]
      end
      [nil, locals]
    end

    def fk_probe(child, path, locals, key)
      values = path[:columns].map do |ordinal|
        value = key[locals.index(ordinal)]
        return [0, []] if value.nil?
        begin
          converted = cast_value(value, child[:columns][ordinal][:type])
          return [0, []] unless Types.compare(value, converted).zero?
          converted
        rescue Error
          return [0, []]
        end
      end
      if path[:kind] == :primary
        prefix = primary_prefix_key(child, values)
        pages = primary_page_count(child, prefix, prefix_successor(prefix))
        entries = child[:native_primary_entries]
      else
        prefix = secondary_prefix_key(child, path[:name], values)
        pages = secondary_page_count(child, path[:name], prefix, prefix_successor(prefix))
        entries = child[:native_secondary_indexes][path[:name]]
      end
      upper = prefix_successor(prefix)
      if child[:rows].is_a?(PagedRows)
        name = path[:kind] == :secondary ? path[:name] : nil
        return [pages, storage_scan_entries(child, name, lower: prefix, upper: upper).map(&:last)]
      end
      first = entries.bsearch_index { |entry, _| entry >= prefix } || entries.length
      last = upper ? entries.bsearch_index { |entry, _| entry >= upper } || entries.length : entries.length
      [pages, entries[first...last].map(&:last)]
    end

    def fk_reverse_check(child, parent, foreign, remote, key)
      path, locals = fk_access_path(child, parent, foreign, remote)
      if path
        pages, ordinals = fk_probe(child, path, locals, key)
        debit(pages)
        raise Error.new('23503', 'referencing row still exists') unless ordinals.empty?
      else
        debit(full_scan_pages(child))
        charge_scan_payload(child, nil, locals)
        entries = child[:native_primary_entries] || child[:rows].each_index.map { |index| [nil, index] }
        entries.each do |_, ordinal|
          charge
          raise Error.new('23503', 'referencing row still exists') if fk_tuple_equal?(locals.map { |index| child[:rows][ordinal][index] }, key)
        end
      end
    end

    # The child rows that hold one of the old tuples, in storage-key order, each
    # with the tuple that replaces it.
    def fk_gather(child, parent, foreign, transitions)
      path, locals = fk_access_path(child, parent, foreign, referenced_columns(parent, foreign))
      if path
        ordinals = []
        transitions.each do |key, _|
          pages, found = fk_probe(child, path, locals, key)
          pages += found.length * ((child.dig(:native_primary_metadata, :height) || 1) + CostSchedule::INDEX_FETCH) if path[:kind] == :secondary
          debit(pages)
          charge_scan_payload(child, found, locals)
          ordinals.concat(found)
        end
        ordinals = ordinals.uniq { |ordinal| auxiliary_row_identity(ordinal) }
        charge_each(ordinals.length)
        rows = fk_storage_order(child, ordinals)
      else
        debit(full_scan_pages(child))
        charge_scan_payload(child, nil, locals)
        charge_each(child[:rows].length)
        rows = fk_storage_order(child, nil)
      end
      replacements = transitions.to_h
      targets = []
      rows.each do |row|
        tuple = locals.map { |index| row[index] }
        next if tuple.any?(&:nil?)
        key = replacements.key?(tuple) ? tuple : replacements.each_key.find { |candidate| fk_tuple_equal?(tuple, candidate) }
        targets << [row, replacements[key]] if key
      end
      targets
    end

    def fk_storage_order(child, ordinals)
      return ordinals.sort_by(&:storage_key) if ordinals&.first.is_a?(PagedRow)
      return child[:rows] if !ordinals && child[:rows].is_a?(PagedRows)
      return ordinals.map { |ordinal| child[:rows][ordinal] } if ordinals && ordinals.length < 2
      order = child[:native_primary_entries]&.map(&:last) || child[:rows].each_index.to_a
      if ordinals
        wanted = ordinals.to_h { |ordinal| [ordinal, true] }
        order = order.select { |ordinal| wanted[ordinal] }
      end
      order.map { |ordinal| child[:rows][ordinal] }
    end
  end
  Engine.prepend(ForeignKeyWork)
end
