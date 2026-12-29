# frozen_string_literal: true

module JedNative
  module PagedDeltas
    def refresh_primary_indexes
      @tables.each do |name, table|
        @tables[name] = table[:rows].base_table[:rows].is_a?(PagedRows) ? publish_paged_rows(table) : publish_resident_rows(table) if table[:rows].is_a?(PendingRows)
      end
      super
      @staged_tables&.clear
    end

    private

    # The table over the trees its statement edited.
    def publish_paged_rows(table)
      pending = table[:rows]
      base = pending.base_table
      staged = @staged_tables&.delete(table[:name])
      unless staged
        raise Error.new('XX001', 'pending rows have no staged tree') unless pending.edits.empty?
        return table.merge(rows: base[:rows], rowids: base[:rowids])
      end
      codec = statistics_codec
      raise Error.new('XX001', 'persisted row count does not match empty tree') unless staged.primary.nil? == pending.length.zero?
      raw = PagedRows.new(base[:rows].pool, 0, codec.leaf_table_cols(table), pending.length, tree: staged.primary)
      rows = raw.converted { |type, value| from_storage_value(type, value) }
      indexes = table[:indexes].map do |index|
        next index unless staged.indexes.key?(index[:name])
        edited = staged.indexes[index[:name]]
        metadata = base[:native_secondary_metadata]&.[](index[:name]) || base[:native_auxiliary_indexes].fetch(index[:name])
        next index.merge(storage_gist_profile: { tree: edited, opclasses: metadata[:opclasses] }) if metadata[:kind] == 'gist'
        tree = PagedRows.new(metadata[:paged_rows].pool, 0, codec.index_leaf_columns(metadata[:kind]), nil, tree: edited)
        index.merge(storage_tree_profile: tree.profile)
      end
      rowids = base[:native_primary_metadata][:columns].empty? ? rows.rowids(codec) : PageSequence.new(rows.length, ->(index) { index })
      table.merge(rows: rows, rowids: rowids, indexes: indexes,
        native_primary_tree: rows.tree, storage_tree_rows: rows, storage_rows: rows,
        storage_tree_profile: rows.profile, storage_keys: rows.keys)
    end
  end
  Engine.prepend(PagedDeltas)
end
