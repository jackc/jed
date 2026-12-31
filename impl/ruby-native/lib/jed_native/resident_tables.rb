# frozen_string_literal: true

module JedNative
  # A table without pages keeps its rows by storage key, and each index's rows by entry key, in entry
  # lists beside the native trees. A statement's edits reach them through its pending rows, so that
  # none of them is derived again for the rows it left alone.
  module ResidentTables
    # Finds a row by its integer primary key.
    class IntegerLookup
      def initialize(entries, ordinal) = (@runs, @ordinal = entries.runs, ordinal)

      def [](key)
        return unless key.is_a?(Integer)
        ordinal = @ordinal
        run = @runs.bsearch { |candidate| candidate.rows.last[ordinal] >= key }
        run&.rows&.bsearch { |row| key <=> row[ordinal] }
      end
    end

    # The overlay a statement writes a table through.
    def pending_rows(table)
      return table[:rows].dup if table[:rows].is_a?(PendingRows)
      PendingRows.new(table, self)
    end

    # The storage key of one of a table's stored rows.
    def stored_row_key(table, row)
      return row.storage_key if row.is_a?(PagedRow)
      table.dig(:native_primary_metadata, :columns)&.empty? ? table[:native_primary_entries].key_of(row) : written_storage_key(table, row, 0)
    end

    # The storage key a row takes: its primary key, or its rowid in a table without one.
    def written_storage_key(table, row, rowid)
      known = @written_keys&.[](row)
      return known if known
      primary = table.dig(:native_primary_metadata, :columns) || primary_ordinals(table)
      codec = table[:native_primary_codec] || statistics_codec
      primary.empty? ? codec.encode_int(8, rowid) : resident_storage_key(table, codec, row, 0, primary)
    end

    # The row stored under a key, or nil.
    def stored_point(table, key)
      return table[:rows].point(key) if table[:rows].is_a?(PagedRows)
      resident_entries(table).point(key)
    end

    # The rows stored with `values` in the primary key, or in the ordered index `name`.
    # `key` is their encoded form where the caller has it.
    def stored_key_rows(table, name, values, key = nil)
      return [] if table[:rows].empty?
      key ||= ordered_key(table, name, values)
      name ? stored_key_prefix_rows(table, name, key) : [stored_point(table, key)].compact
    end

    # The rows whose entries begin with `prefix` in the primary key, or in the ordered index `name`.
    def stored_key_prefix_rows(table, name, prefix)
      upper = prefix_successor(prefix)
      return storage_scan_entries(table, name, lower: prefix, upper: upper).lazy.map(&:last) if table[:rows].is_a?(PagedRows)
      (name ? table[:native_secondary_indexes].fetch(name) : resident_entries(table)).each_between(prefix, upper).map { |_, row| row }
    end

    # Whether a table's trees are those of its rows, so that keys can be looked up in them.
    def trees_current?(table)
      table[:native_paged_rows].equal?(table[:rows]) && !table[:native_paged_rows].nil? ||
        table[:native_page_signature]&.first == table[:rows].object_id
    end

    # The stored records that hold the out-of-line values of a resident row: column => [record, its
    # column there]. nil for a row that has none.
    def resident_references(table, row)
      return @carried_values[row] if @carried_values.key?(row)
      return unless table.dig(:native_primary_metadata, :scan_units)&.key?(row)
      record = tree_record(statistics_codec, table[:native_primary_tree], stored_row_key(table, row))
      record.forms.each_index.filter_map do |column|
        next unless %i[external external_comp].include?(record.forms[column])
        [column, record.carried&.[](column) || [record, column]]
      end.to_h
    end

    def storage_row(table, row) = row.is_a?(Integer) ? table[:rows][row] : row

    # A resident table's EntryList of rows by storage key.
    def resident_entries(table) = statistics_storage_rows(table, statistics_codec)

    def stored_rowid(key) = statistics_codec.decode_int(8, key)

    private

    # Everything outside a resident table that its derived state depends on.
    def resident_signatures(stored, page_size)
      rows, columns, indexes, constraints = stored.values_at(:rows, :columns, :indexes, :constraints).map(&:object_id)
      { native_page_signature: [rows, columns, constraints, page_size, storage_capacity(stored)],
        native_secondary_signature: [rows, columns, indexes, constraints], native_auxiliary_signature: [rows, columns, indexes, constraints] }
    end

    # The table a statement's pending rows make of its resident base.
    def publish_resident_rows(table)
      pending = table[:rows]
      base = pending.base_table
      edits = pending.edits
      return table.merge(rows: base[:rows], rowids: base[:rowids]) if edits.empty?
      staged = @staged_tables&.[](table[:name])
      raise Error.new('XX001', 'pending rows have no staged tree') unless staged || !base[:native_primary_metadata]
      page_size = storage_page_size(table)
      signatures = resident_signatures(base, page_size)
      current = staged && %i[columns indexes constraints].all? { |part| table[part].equal?(base[part]) } &&
                signatures.all? { |name, value| base[name].nil? && name != :native_page_signature || base[name] == value }
      unless current
        entries = pending.entries_by_key
        rowids = primary_ordinals(table).empty? ? entries.map { |key, _| statistics_codec.decode_int(8, key) } : entries.each_index.to_a
        return table.merge(rows: entries.map(&:last), rowids: rowids)
      end
      entries = base[:native_primary_entries].edit(edits)
      published = table.merge(resident_row_store(entries, base[:native_primary_metadata][:columns].empty?, base[:native_primary_ordinal]),
                              native_primary_tree: staged.primary)
      published[:native_primary_metadata] = base[:native_primary_metadata].merge(
        tree_profile(staged.primary), scan_units: published_scan_units(base, edits, staged)
      ).freeze
      publish_resident_indexes(published, base, edits, staged) unless staged_index_metadata(base).empty?
      signatures = resident_signatures(published, page_size)
      signatures.each { |name, value| published[name] = value if base[name] }
      @staged_tables.delete(table[:name])
      published
    end

    # What a table finds its resident rows by. `integer` is the column of a one-integer primary key.
    def resident_row_store(entries, keyed_by_rowid, integer)
      codec = statistics_codec if keyed_by_rowid
      rowids = keyed_by_rowid ? ->(index) { codec.decode_int(8, entries.key_at(index)) } : ->(index) { index }
      { rows: ResidentRows.new(entries), native_primary_entries: entries, rowids: PageSequence.new(entries.length, rowids),
        native_primary_index: integer && IntegerLookup.new(entries, integer) }
    end

    def published_scan_units(base, edits, staged)
      units = base[:native_primary_metadata][:scan_units]
      return units if units.empty? && !staged.spilled
      codec, capacity = statistics_codec, storage_capacity(base)
      changed = nil
      edits.each do |key, row|
        before = stored_point(base, key)
        added = row && record_scan_units(tree_record(codec, staged.primary, key), capacity)
        next unless added || before && units.key?(before)
        changed ||= units.dup
        changed.delete(before) if before
        changed[row] = added if added
      end
      changed ? changed.freeze : units
    end

    def tree_record(codec, node, key)
      node = node[:children][codec.child_slot(node, key)] until node[:children].empty?
      node[:recs][node[:keys].bsearch_index { |stored| stored >= key }]
    end

    # The overflow pages and decompression slabs that reading each spilled column of a record costs.
    def record_scan_units(record, capacity)
      return if record.inline?
      codec = statistics_codec
      units = {}
      record.forms.each_with_index do |form, index|
        next if form == :inline
        value = record.row[index]
        length = value.is_a?(StoredValue) ? value.payload_length : codec.value_payload(record.table[:columns][index][:type], value).bytesize
        slab = codec.chain_capacity(capacity)
        pages = case form
                when :external then (length + slab - 1) / slab
                when :external_comp then (record.comps[index].bytesize + slab - 1) / slab
                else 0
                end
        slabs = %i[inline_comp external_comp].include?(form) ? (length + capacity - 1) / capacity : 0
        units[index] = [pages, slabs].freeze unless pages.zero? && slabs.zero?
      end
      units.freeze unless units.empty?
    end

    def tree_profile(root) = { tree: root, node_count: TreeShape.nodes(root), height: TreeShape.height(root) }

    # Every changed row is a new object, so each of its entries is replaced even where its key stays.
    def publish_resident_indexes(table, base, edits, staged)
      metadata, indexes = base[:native_secondary_metadata].to_h.dup, base[:native_secondary_indexes].to_h.dup
      befores = edits.filter_map { |key, _| (row = stored_point(base, key)) && [key, row] }
      afters = edits.select { |_, row| row }
      unmetered_index_entries do
        metadata.each do |name, details|
          changes = {}
          befores.each { |key, row| (entry = secondary_index_entry(base, name, details, row, key)) && changes[entry] = nil }
          afters.each { |key, row| (entry = secondary_index_entry(base, name, details, row, key)) && changes[entry.freeze] = row }
          indexes[name] = indexes[name].edit(changes.sort_by(&:first))
          next unless staged.indexes.key?(name)
          metadata[name] = details.merge(tree_profile(staged.indexes[name]), physical_tree: staged.indexes[name]).freeze
        end
      end
      auxiliary = base[:native_auxiliary_indexes].to_h.to_h do |name, details|
        next [name, details] unless staged.indexes.key?(name)
        edited = staged.indexes[name]
        [name, details.merge(details[:kind] == 'gist' ? { tree: edited } : tree_profile(edited).merge(physical_tree: edited)).freeze]
      end
      table[:native_secondary_metadata], table[:native_secondary_indexes] = metadata.freeze, indexes.freeze if base[:native_secondary_metadata]
      table[:native_auxiliary_indexes] = auxiliary.freeze if base[:native_auxiliary_indexes]
    end
  end
  Engine.prepend(ResidentTables)
end
