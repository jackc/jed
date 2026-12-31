# frozen_string_literal: true

module JedNative
  # Referential actions and reverse foreign-key checks (constraints.md §6.6,
  # §6.11). An action rewrites its child table as one generated UPDATE or DELETE
  # and applies that table's own actions before the next key. NO ACTION and
  # RESTRICT inspect the statement's end state.
  module ForeignKeyWork
    MAX_ACTION_DEPTH = 256

    # A check that waits for the end of the statement: the written child rows of a foreign key, or a
    # referenced tuple that a parent lost.
    QueuedReference = Struct.new(:child, :foreign, :rows, :parent, :columns, :tuple, :update)

    # The foreign keys of the rows a statement writes, against the +rows+ it leaves. A writable WITH
    # checks them once all of its statements have run (writable-cte.md §7). An action of `assigned`
    # columns checks every row it wrote, whether or not a value changed (constraints.md §6.7).
    def check_written_references(table, rows, changes, assigned: nil)
      foreign = table[:constraints].select { |constraint| constraint[:kind] == :foreign_key }
      return if foreign.empty?
      columns = table_columns(table)
      stored = table.merge(rows: rows)
      foreign.sort_by { |constraint| constraint[:name].to_s.b }.each do |constraint|
        ordinals = constraint[:columns].map { |name| columns.index { |column| column[:name] == name } }
        written = if assigned
          assigned.intersect?(constraint[:columns]) ? changes.map(&:last) : []
        else
          changes.filter_map { |before, after| after if after && !(before && ordinals.all? { |ordinal| before[ordinal] == after[ordinal] }) }
        end
        next if written.empty?
        if @underway.cte_mutation
          @underway.queued_references << QueuedReference.new(table[:name], constraint, written)
        else
          validate_foreign(stored, written, constraint, columns)
        end
      end
    end

    def enforce_references(parent, changes, operation)
      return if changes.empty?
      # An action reads and writes the tables this statement's own rows are in.
      merge_cte_write if @underway.cte_mutation && !@underway.cte_mutation[:merged]
      event = operation == :delete ? :on_delete : :on_update
      references = references_to(parent[:name])
      return if references.empty?
      references = references.sort_by { |child, foreign| [child.b, foreign[:name].b] }
      checked, acting = references.partition { |_, foreign| [nil, :no_action, :restrict].include?(foreign[event]) }
      acting.each do |name, foreign|
        transitions = reference_transitions(parent, foreign, changes)
        run_reference_action(@tables[name], parent, foreign, foreign[event], operation, transitions) unless transitions.empty?
      end
      checked.each do |name, foreign|
        reference_transitions(parent, foreign, changes).each do |tuple, _|
          @underway.queued_references << QueuedReference.new(name, foreign, nil, parent[:name], referenced_columns(parent, foreign), tuple, operation == :update)
        end
      end
    end

    # The queue settles in the order it was filled, against the tables as the statement leaves them.
    def settle_queued_references
      return if @underway.queued_references.empty?
      refresh_primary_indexes
      @underway.queued_references.each do |check|
        child = @tables[check.child]
        next validate_foreign(child, check.rows, check.foreign, table_columns(child)) if check.rows
        parent = @tables[check.parent]
        ordinals = check.columns.map { |name| parent[:columns].index { |column| column[:name] == name } }
        next if check.update && holds_key?(parent, ordinals, check.tuple)
        fk_reverse_check(child, parent, check.foreign, check.columns, check.tuple)
      end
      @underway.queued_references = []
    end

    # The foreign keys that refer to a table, each with the name of its own table. The lists of constraints
    # last until a definition changes.
    def references_to(name)
      known, references = @kept.references
      unless known && known.length == @tables.length && @tables.all? { |child, table| table[:constraints].equal?(known[child]) }
        known, references = {}, {}
        @tables.each do |child, table|
          known[child] = table[:constraints]
          table[:constraints].each { |item| (references[item[:table]] ||= []) << [table[:name], item] if item[:kind] == :foreign_key }
        end
        @kept.references = [known, references]
      end
      references[name] || []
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
      depth = @underway.reference_action_depth || 0
      if depth >= MAX_ACTION_DEPTH
        raise Error.new('54001', "referential action depth exceeds the maximum of #{MAX_ACTION_DEPTH}")
      end
      @underway.reference_action_depth = depth + 1
      refresh_primary_indexes
      child = @tables[child[:name]]
      locals = foreign[:columns].map { |name| child[:columns].index { |column| column[:name] == name } }
      changes = []
      if action == :cascade && operation == :delete
        fk_gather(child, parent, foreign, transitions) { |row, _| changes << [row, nil] }
        write = :delete
      else
        checks = mutation_checks(child)
        defaults = action == :set_default ? locals.map { |index| (default = child[:columns][index][:default]) && compile(default, []) } : []
        generated = child[:columns].each_index.select do |index|
          child[:columns][index][:generated] && generation_references(child[:columns][index]).intersect?(foreign[:columns])
        end
        generation = generation_plan(child, generated) unless generated.empty?
        fk_gather(child, parent, foreign, transitions) do |row, tuple|
          replacement = mutation_copy_row(child, row)
          locals.each_with_index do |index, position|
            value = case action
                    when :cascade then tuple[position]
                    when :set_default then defaults[position] && evaluate(defaults[position], [])
                    end
            replacement[index] = assign_stored(child, value, child[:columns][index].merge(nullable: true))
          end
          compute_generated(child, replacement, generation) if generation
          replaced_values(replacement, locals + (generated || []))
          validate_candidate(child, replacement, checks)
          changes << [row, replacement]
        end
        write = update_operation(child, locals + (generated || []))
      end
      return if changes.empty?
      rows = pending_rows(child)
      changes.each { |before, after| rows.replace(before, after) }
      unless write == :delete
        validate_rows(child.merge(constraints: child[:constraints].reject { |constraint| %i[check foreign_key].include?(constraint[:kind]) }), rows)
        assigned = foreign[:columns] + (generated || []).map { |index| child[:columns][index][:name] }
        check_written_references(child, rows, changes, assigned: assigned)
      end
      written = written_rows(child, changes)
      charge_row_writes(changes, written)
      stage_table_writes(child, written, write)
      @tables[child[:name]] = child.merge(rows: rows, rowids: rows.rowids)
      enforce_references(child, changes, write == :delete ? :delete : :update)
      guard
    ensure
      @underway.reference_action_depth = depth if depth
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
        name = nil
      else
        prefix = secondary_prefix_key(child, path[:name], values)
        pages = secondary_page_count(child, path[:name], prefix, prefix_successor(prefix))
        name = path[:name]
      end
      [pages, stored_key_prefix_rows(child, name, prefix).to_a]
    end

    def fk_reverse_check(child, parent, foreign, remote, key)
      path, locals = fk_access_path(child, parent, foreign, remote)
      if path
        pages, rows = fk_probe(child, path, locals, key)
        debit(pages)
        raise remaining_reference(child, parent, foreign, remote, key) unless rows.empty?
      else
        debit(full_scan_pages(child))
        charge_scan_payload(child, nil, locals)
        child[:rows].each do |row|
          charge
          raise remaining_reference(child, parent, foreign, remote, key) if fk_tuple_equal?(locals.map { |index| row[index] }, key)
        end
      end
    end

    # Yields the child rows that hold one of the old tuples, in storage-key order,
    # each with the tuple that replaces it.
    def fk_gather(child, parent, foreign, transitions)
      path, locals = fk_access_path(child, parent, foreign, referenced_columns(parent, foreign))
      if path
        found_rows = []
        transitions.each do |key, _|
          pages, found = fk_probe(child, path, locals, key)
          pages += found.length * ((child.dig(:native_primary_metadata, :height) || 1) + CostSchedule::INDEX_FETCH) if path[:kind] == :secondary
          debit(pages)
          charge_scan_payload(child, found, locals)
          found_rows.concat(found)
        end
        rows = found_rows.to_h { |row| [stored_row_key(child, row), row] }.sort_by(&:first).map(&:last)
      else
        debit(full_scan_pages(child))
        charge_scan_payload(child, nil, locals)
        rows = child[:rows]
      end
      replacements = transitions.to_h
      rows.each do |row|
        charge
        tuple = locals.map { |index| row[index] }
        next if tuple.any?(&:nil?)
        key = replacements.key?(tuple) ? tuple : replacements.each_key.find { |candidate| fk_tuple_equal?(tuple, candidate) }
        yield row, replacements[key] if key
      end
    end
  end
  Engine.prepend(ForeignKeyWork)
end
