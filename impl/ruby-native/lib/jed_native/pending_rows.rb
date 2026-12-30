# frozen_string_literal: true

module JedNative
  # A copy of a stored row that a statement writes back. Its values load on demand, and a large value
  # nothing replaces keeps its stored form (large-values.md §15.2).
  class CarriedRow < Array
    include LoadedOnDemand

    def initialize(source, excluded)
      super(source.length)
      @source = source
      # By column: where a value not yet loaded stands in the source, and the stored form it keeps.
      @pending = (0...source.length).to_a
      @references = @pending.map do |column|
        value = source.storage_reference(column) unless excluded.include?(column)
        value if value.is_a?(Array) || value&.large?
      end
    end
    def [](index, count = nil)
      return to_a[index, count] if count
      return to_a[index] if index.is_a?(Range)
      index += length if index.negative?
      return nil unless index.between?(0, length - 1)
      if (column = @pending[index])
        Array.instance_method(:[]=).bind_call(self, index, @source[column])
        @pending[index] = nil
      end
      super(index)
    end
    def []=(index, value)
      @references[index] = @pending[index] = nil
      super
    end
    def <<(value)
      @references << nil
      @pending << nil
      super
    end
    def delete_at(index)
      @references.delete_at(index)
      @pending.delete_at(index)
      super
    end
    def +(other) = to_a + other.to_a
    def payload_length(_column) = nil
    def large_bytes(_column) = nil
    def storage_reference(column) = @references[column]
    def discard_storage_reference(column) = @references[column] = nil
    # By column. In place of a stored value, an array names a resident record and the column's place there.
    def storage_references = @references.each_with_index.filter_map { |reference, column| [column, reference] if reference }.to_h
    def null_at?(column) = @pending[column] ? @source.null_at?(@pending[column]) : self[column].nil?
  end

  # A resident row with the records that hold its out-of-line values.
  ResidentRow = Struct.new(:row, :references) do
    def [](column) = row[column]
    def length = row.length
    def null_at?(column) = row[column].nil?
    def storage_reference(column) = references[column]
  end

  class MutationFrame < Array
    def initialize(rows)
      @segments = rows
      super(rows.sum(&:length))
    end
    def [](index)
      @segments.each do |row|
        return row[index] if index < row.length
        index -= row.length
      end
      nil
    end
  end

  # A statement owns only its changed row versions. The committed tree remains
  # immutable and can still serve pinned readers while this overlay is staged.
  class PendingRows
    include Enumerable
    attr_reader :base_table

    # `engine` keys the rows of a resident table, which do not carry their storage keys.
    def initialize(table, engine)
      @base_table, @base, @engine = table, table[:rows], engine
      @keyed = table[:constraints].any? { |constraint| constraint[:kind] == :primary_key }
      # Stored key => the row that took its place, or nil; and each such row => that stored key.
      @changes, @replaced = {}, {}.compare_by_identity
      # New row => its rowid.
      @additions = {}.compare_by_identity
    end

    def initialize_copy(source)
      super
      @changes, @replaced, @additions = @changes.dup, @replaced.dup, @additions.dup
    end

    def length = @base.length - @changes.count { |_, row| row.nil? } + @additions.length
    alias size length
    def empty? = length.zero?
    def each
      return enum_for(:each) unless block_given?
      each_stored do |key, row|
        row = @changes.fetch(key, row)
        yield row if row
      end
      @additions.each_key { |row| yield row }
      self
    end
    def each_unchanged
      return enum_for(:each_unchanged) unless block_given?
      each_stored { |key, row| yield row unless @changes.key?(key) }
    end
    def changed_rows = @changes.values.compact + @additions.keys
    # Whether the statement writes the row stored under `key`.
    def changed?(key) = @changes.key?(key)
    # The row stored under `key` before the statement.
    def stored(key) = @engine.stored_point(@base_table, key)
    def [](index) = each_with_index { |row, position| return row if position == index } && nil

    def replace(row, replacement)
      if (rowid = @additions.delete(row))
        @additions[replacement] = rowid if replacement
      else
        key = stored_key(row)
        @changes[key] = replacement
        @replaced[replacement] = key if replacement
      end
      replacement
    end
    def append(row, rowid)
      @additions[row] = rowid
      self
    end

    # The storage key of a row the statement sees.
    def storage_key(row)
      return stored_key(row) unless @additions.key?(row) || @keyed && @replaced.key?(row)
      @engine.written_storage_key(@base_table, row, @additions[row] || 0)
    end

    # What the statement leaves under each storage key it touches: [key, row or nil], ascending.
    def edits
      edits = @changes.transform_values { nil }
      @changes.each { |key, row| edits[@keyed ? @engine.written_storage_key(@base_table, row, 0) : key] = row if row }
      @additions.each { |row, rowid| edits[@engine.written_storage_key(@base_table, row, rowid)] = row }
      edits.sort_by(&:first)
    end

    # Every row the statement leaves with its storage key, ascending.
    def entries_by_key
      kept = []
      each_stored { |key, row| kept << [key, row].freeze unless @changes.key?(key) }
      kept.concat(edits.select(&:last)).sort_by(&:first)
    end

    def rowids
      PageSequence.new(-> { length }, ->(index) { rowid_for(self[index]) },
        ->(&block) { each { |row| block.call(rowid_for(row)) } })
    end
    def rowid_for(row)
      return 0 if @keyed
      @additions[row] || @engine.stored_rowid(stored_key(row))
    end
    def +(rows) = to_a + rows.to_a

    private

    def stored_key(row) = @replaced[row] || @engine.stored_row_key(@base_table, row)

    def each_stored
      return @base.each { |row| yield row.storage_key, row } if @base.is_a?(PagedRows)
      @engine.resident_entries(@base_table).each_between(nil, nil) { |key, row| yield key, row }
    end
  end

  # New leaves use the same cursor interface as decoded file leaves, but their
  # records are the pending versions already charged to the transaction.
  class RecordLeaf
    attr_reader :columns
    def initialize(node, columns, codec, capacity)
      @node, @columns, @codec, @capacity = node, columns, codec, capacity
    end
    def [](key) = @node[key]
    def take_measure = @node.delete(:measure)
    def count = @node[:keys].length
    def data = { count: count }
    def value(slot, column)
      value = @node[:recs][slot].row[column]
      value.is_a?(StoredValue) ? value.resolve : value
    end
    # A value written here has its chain from its record.
    def storage_reference(slot, column)
      record = @node[:recs][slot]
      value = record.row[column]
      return value if value.is_a?(StoredValue)
      record.carried&.[](column) || [record, column] if %i[external external_comp].include?(record.forms[column])
    end
    # A pending version holds its own values.
    def long_value(_row, _column) = nil
    def keep_long_value(_row, _column, value) = value
    def large?(_slot, _column) = false
    def null_at?(slot, column) = @node[:recs][slot].row[column].nil?
    def payload_length(slot, column)
      value = @node[:recs][slot].row[column]
      value.is_a?(StoredValue) ? value.payload_length : value.is_a?(String) ? value.bytesize : nil
    end
    def units(slot, selected = nil)
      record = @node[:recs][slot]
      pages = slabs = 0
      record.forms.each_with_index do |form, column|
        next if form == :inline || selected && !selected.include?(column)
        value = record.row[column]
        length = value.is_a?(StoredValue) ? value.payload_length : @codec.value_payload(@columns[column][:type], value).bytesize
        stored = form == :external_comp ? record.comps[column].bytesize : length
        slab = @codec.chain_capacity(@capacity)
        pages += (stored + slab - 1) / slab if %i[external external_comp].include?(form)
        slabs += (length + @capacity - 1) / @capacity if %i[inline_comp external_comp].include?(form)
      end
      [pages, slabs]
    end
    def large_units
      records = @node[:recs]
      @large_units ||= {}.freeze if records.is_a?(ColumnarRecords) && !records.own_values?
      @large_units ||= @columns.each_index.with_object({}) do |column, found|
        next if records.all? { |record| record.forms[column] == :inline }
        sums = Array.new(count) { |slot| units(slot, [column]) }
        found[column] = [sums.sum(&:first), sums.sum(&:last)].freeze
      end.freeze
    end
  end

  # The one-leaf root retains newly written resident values, matching B4. A
  # value already carried from disk keeps its reference through this root too.
  class ResidentLeaf < PagedLeaf
    def initialize(pool, page, columns, records)
      super(pool, page, columns)
      @records = records
      @resident = RecordLeaf.new({ keys: records.map { |record| record.key }, recs: records, children: [] }, columns, pool.codec, pool.codec.payload_capacity(pool.page_size))
    end
    def [](key) = %i[keys recs].include?(key) ? @resident[key] : super
    def records = @records
    def count = @records.length
    def value(slot, column) = @resident.value(slot, column)
    def storage_reference(slot, column) = @resident.storage_reference(slot, column)
    def null_at?(slot, column) = @resident.null_at?(slot, column)
    def payload_length(slot, column) = @resident.payload_length(slot, column)
    def large?(slot, column) = @resident.large?(slot, column)
    def units(slot, selected = nil) = @resident.units(slot, selected)
    def large_units = @resident.large_units
  end
end
