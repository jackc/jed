# frozen_string_literal: true

module JedNative
  # Pin changes belong to the same working snapshot as the keys they rebuild.
  # This is a host operation; no SQL function can invoke it.
  module CollationUpgrade
    def snapshot
      super + [{ native_collation_snapshot: true, pins: @storage_collations, default: @default_collation }]
    end

    def restore(state)
      if state.last.is_a?(Hash) && state.last[:native_collation_snapshot]
        pins = state.last
        @storage_collations, @default_collation = pins.values_at(:pins, :default)
        super(state[0...-1])
      else
        super
      end
    end

    # What the database compares and stores text by when nothing names a collation (collation.md §4).
    # A change is a write: it commits by itself, or with the open transaction.
    def set_default_collation(name)
      check_collation_write
      resolve_collation(name)
      return if name == default_collation

      before, dirty = snapshot, @dirty
      begin
        @default_collation = name.dup.freeze
        @native_select_plans&.clear
        catalog_changed
        persist unless @transaction
      rescue StandardError
        restore(before)
        @dirty = dirty
        raise
      end
      nil
    end

    # The collations that the schema and the default name, each with the version that the file records.
    def collations
      export_collations.map do |entry|
        loaded = resolve_collation(entry[:name])
        same = [entry[:unicode], entry[:cldr]] == [loaded.unicode_version, loaded.cldr_version]
        CollationInfo.new(name: entry[:name], unicode_version: entry[:unicode], cldr_version: entry[:cldr], content_hash: loaded.checksum,
                          description: entry[:desc], default: entry[:default], verdict: same ? :full : :skewed).freeze
      end
    end

    def upgrade_collations
      check_collation_write
      references = @storage_collations || []
      changed = references.filter_map do |entry|
        loaded = resolve_collation(entry[:name])
        entry[:name] if [entry[:unicode], entry[:cldr]] != [loaded.unicode_version, loaded.cldr_version]
      end
      return 0 if changed.empty?

      before, dirty = snapshot, @dirty
      old_cost, old_lifetime = @cost, @session_cost.total
      old_max, old_lifetime_max = @max_cost, @lifetime_max_cost
      begin
        @max_cost = @lifetime_max_cost = 0
        @tables = @tables.transform_values do |table|
          next table if table[:database] || (table[:collation_skew].to_a & changed).empty?
          rebuild_skewed_keys(table, changed)
        end
        refresh_primary_indexes
        @storage_collations = references.map do |entry|
          next entry unless changed.include?(entry[:name])
          loaded = resolve_collation(entry[:name])
          entry.merge(unicode: loaded.unicode_version, cldr: loaded.cldr_version, desc: loaded.description)
        end
        @native_select_plans&.clear
        catalog_changed
        persist unless @transaction
        changed.length
      rescue StandardError
        restore(before)
        @dirty = dirty
        raise
      ensure
        @cost, @session_cost.total = old_cost, old_lifetime
        @max_cost, @lifetime_max_cost = old_max, old_lifetime_max
      end
    end

    private

    def check_collation_write
      raise Error.new('55000', 'database is closed') if @closed
      raise Error.new('25P02', 'transaction is aborted') if @failed
      raise Error.new('25006', 'cannot change collations in a read-only database or transaction') if @read_only || @storage&.read_only?
    end

    # A primary key over a changed collation moves every storage key, so the table and all its
    # indexes are built again. Otherwise only the indexes over such a column are (collation.md §12).
    def rebuild_skewed_keys(table, changed)
      moved = table[:columns].select { |column| changed.include?(column[:collation]) }.map { |column| column[:name] }
      ordinals = moved.map { |name| table[:columns].index { |column| column[:name] == name } }
      statistics = table[:storage_statistics]&.reject { |fact| ordinals.include?(fact[:column]) }
      table = table.merge(collation_skew: table[:collation_skew] - changed, storage_statistics: statistics)
      primary = table[:constraints].find { |constraint| constraint[:kind] == :primary_key }
      if primary && primary[:columns].intersect?(moved)
        clean = table.reject { |key, _| key.to_s.start_with?('native_') || %i[storage_tree_profile storage_tree_rows].include?(key) }
        clean = clean.merge(rows: clean[:rows].map(&:to_a), rowids: clean[:rowids].to_a) if clean[:rows].is_a?(PagedRows)
        return clean.merge(indexes: table[:indexes].map { |index| index.except(:storage_tree_profile, :storage_gist_profile, :storage_index) })
      end
      stale = catalog_indexes(table).select do |index|
        next if index[:unparsed]
        read = catalog_column_names(index.slice(:elements, :where)) | index[:columns].to_a
        read.intersect?(moved)
      end
      stale.empty? ? table : rebuild_paged_indexes(table, stale)
    end
  end
  Engine.prepend(CollationUpgrade)
end
