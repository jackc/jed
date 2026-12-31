# frozen_string_literal: true

module JedNative
  # The size of a B+tree. An interior node remembers its own, since a published node never changes.
  module TreeShape
    module_function

    def nodes(node)
      return 0 unless node
      children = node[:children]
      return 1 if children.empty?
      return node[:nodes] if node[:nodes]
      # Every leaf has the same depth.
      count = 1 + (children.first[:children].empty? ? children.length : children.sum { |child| nodes(child) })
      node[:nodes] = count unless node.frozen?
      count
    end

    def height(node)
      height = 0
      while node
        height += 1
        node = node[:children].first
      end
      height
    end
  end

  # The pages of one committed generation, found from its roots when asked for.
  class LivePages
    include Enumerable

    # `tables` are committed or exported tables; `catalog` is the catalog tree. A resident tree's nodes
    # have their pages in `page_ids`, and its leaves their chains in `overflow_ids`.
    def initialize(tables, catalog, page_ids: nil, overflow_ids: nil)
      @tables, @catalog, @page_ids, @overflow_ids = tables, catalog, page_ids, overflow_ids
    end

    def each(&block)
      return enum_for(:each) unless block
      except({}).each(&block)
    end

    # The roots of the B+trees of the tables, without those that `settled` names.
    def data_roots(settled = {}) = roots(settled).first.compact

    # The pages outside the subtrees `kept` names by page and the tables `settled` names. A commit reads only the
    # paths it replaced.
    def except(kept, settled = {})
      reached = Set.new
      nodes = []
      walk = lambda do |node|
        page = page_of(node)
        next if kept.key?(page)
        claim(reached, page)
        nodes << node
        if node[:children].empty?
          overflow_of(node).each { |id| claim(reached, id) }
        else
          node[:children].each { |child| walk.call(child) }
        end
      end
      trees, gists = roots(settled)
      [@catalog, *trees].each { |root| walk.call(root) if root }
      walk_gist = lambda do |node|
        page = page_of(node)
        next if kept.key?(page)
        claim(reached, page)
        nodes << node
        node[:children].each { |_, child| walk_gist.call(child) } unless node[:leaf]
      end
      gists.each { |root| walk_gist.call(root) if root }
      @walked = nodes
      reached
    end

    # The nodes the last `except` read.
    attr_reader :walked

    private

    # The roots of the B+trees and those of the GiST trees.
    def roots(settled)
      trees, gists = [], []
      @tables.each do |table|
        next if settled.key?(table[:name])
        trees << (table[:rows].is_a?(PagedRows) ? table[:rows].tree : table[:physical_tree])
        table.fetch(:indexes, []).each do |index|
          if index[:kind] == 'gist'
            gists << (index.key?(:physical_gist) ? index[:physical_gist] : index.dig(:gist_profile, :tree))
          else
            trees << (index.key?(:physical_tree) ? index[:physical_tree] : index.dig(:tree_profile, :tree))
          end
        end
      end
      [trees, gists]
    end

    def page_of(node) = @page_ids && @page_ids[node] || node[:page]
    def overflow_of(leaf) = @overflow_ids && @overflow_ids[leaf] || leaf[:overflow_pages] || []
    def claim(reached, page)
      raise Error.new('XX001', 'a committed node has no page') unless page
      raise Error.new('XX001', 'a page is referenced twice') unless reached.add?(page)
    end
  end

  # Decoded leaves are refaultable. Routing nodes stay resident, while neither
  # row values nor leaf key arrays escape this bounded cache unless a query or
  # pending write actually retains them.
  class LeafPool
    attr_reader :codec, :image, :page_size, :fetch_page
    # `private_cache`: decode into a cache of this pool's own, not the image's shared one (the catalog
    # tree's leaves are not left in the buffer pool by a load — catalog-tree.md §3.4).
    def initialize(codec, image, page_size, limit, private_cache: false)
      @codec, @image, @page_size = codec, image, page_size
      @fetch_page = method(:page)
      @fallback_cache = DecodedLeafCache.new(limit) if private_cache || !image.respond_to?(:decoded_leaf_cache)
    end

    def page(index)
      @codec.read_page(@image, @page_size, index)
    rescue Error
      raise
    rescue StandardError => error
      raise Error.new('XX001', error.message)
    end

    def leaf(index, columns, key = nil)
      key ||= DecodedLeafCache.key(index, columns)
      decoded_cache.fetch(key) do
        raw = page(index)
        raise Error.new('XX001', 'expected a B-tree leaf') unless raw[:type] == FileFormat::PAGE_LEAF
        keys, regions = @codec.parse_pax_leaf(raw[:payload], raw[:item_count], columns)
        raise Error.new('XX001', 'leaf keys are not strictly ascending') unless (1...keys.length).all? { |i| keys[i - 1] < keys[i] }
        { keys: keys, regions: regions, count: raw[:item_count], schema: columns }
      end
    rescue Error
      raise
    rescue StandardError => error
      raise Error.new('XX001', error.message)
    end

    def keep_leaf(key, data) = decoded_cache.fetch(key) { data }

    # The long strings of the row that was read last, shared by everything that
    # reads it (large-values.md §19).
    def long_value(row, column)
      owner, values = @long_values
      values[column] if owner.equal?(row)
    end

    def keep_long_value(row, column, value)
      owner, values = @long_values
      @long_values = [row, values = {}] unless owner.equal?(row)
      values[column] = value
    end

    def decoded_cache = @fallback_cache || @image.decoded_leaf_cache
    def cached_leaves = decoded_cache.size
  end

  class PagedLeaf
    attr_reader :page, :pool, :columns
    EMPTY = [].freeze
    NO_UNITS = [0, 0].freeze
    def initialize(pool, page, columns)
      @pool, @page, @columns = pool, page, columns
      @cache_key = DecodedLeafCache.key(page, columns)
    end

    def [](key)
      case key
      when :page then @page
      when :children then EMPTY
      when :keys then data[:keys]
      when :recs then records
      when :overflow_pages then overflow_pages
      end
    end

    # Only a leaf that a commit wrote has a measure to hand to the leaf that replaces it.
    def take_measure = @pool.decoded_cache.peek(@cache_key)&.delete(:measure)
    def data = @pool.leaf(@page, @columns, @cache_key)
    def long_value(row, column) = @pool.long_value(row, column)
    def keep_long_value(row, column, value) = @pool.keep_long_value(row, column, value)
    def count
      raw = @pool.page(@page)
      raise Error.new('XX001', 'expected a B-tree leaf') unless raw[:type] == FileFormat::PAGE_LEAF
      raw[:item_count]
    end

    def value(slot, column)
      region = data[:regions].fetch(column)
      @pool.codec.leaf_value(region, @columns[column], slot, @pool.fetch_page)
    rescue Error
      raise
    rescue StandardError => error
      raise Error.new('XX001', error.message)
    end

    def units(slot, selected = nil)
      return NO_UNITS if @large_units && @large_units.empty?
      pages = slabs = 0
      data[:regions].each_with_index do |region, column|
        next if region[:width] || selected && !selected.include?(column)
        low = slot.zero? ? 0 : region[:ends][slot - 1]
        length = region[:ends][slot] - low
        next if length.zero? || region[:body].getbyte(low) == FileFormat::TAG_INLINE_BARE
        a, b = value_units(region[:body], low, length)
        pages += a
        slabs += b
      end
      [pages, slabs]
    rescue Error
      raise
    rescue StandardError => error
      raise Error.new('XX001', error.message)
    end

    # The units of the whole leaf, by column with a large value. A page never changes, so
    # they are counted once: a scan owes them again each time it runs.
    def large_units
      @large_units ||= begin
        found = {}
        data[:regions].each_with_index do |region, column|
          next if region[:width]
          body, low, pages, slabs = region[:body], 0, 0, 0
          region[:ends].each do |finish|
            if finish > low && body.getbyte(low) != FileFormat::TAG_INLINE_BARE
              a, b = value_units(body, low, finish - low)
              pages += a
              slabs += b
            end
            low = finish
          end
          found[column] = [pages, slabs].freeze unless pages.zero? && slabs.zero?
        end
        found.freeze
      end
    rescue Error
      raise
    rescue StandardError => error
      raise Error.new('XX001', error.message)
    end

    # The overflow pages and decompression slabs of one stored value. Overflow pages hold a chain
    # slab (C less a successor tag when encrypted); decompression units count C-sized slabs (cost.md §3).
    def value_units(body, low, length)
      capacity = @pool.codec.payload_capacity(@pool.page_size)
      slab = @pool.codec.chain_capacity(capacity)
      case body.getbyte(low)
      when FileFormat::TAG_EXTERNAL
        raise Error.new('XX001', 'short external value span') if length < 9
        [(body.unpack1('N', offset: low + 5) + slab - 1) / slab, 0]
      when FileFormat::TAG_INLINE_COMP
        raise Error.new('XX001', 'short compressed value span') if length < 5
        [0, (body.unpack1('N', offset: low + 1) + capacity - 1) / capacity]
      when FileFormat::TAG_EXTERNAL_COMP
        raise Error.new('XX001', 'short compressed external value span') if length < 13
        [(body.unpack1('N', offset: low + 5) + slab - 1) / slab, (body.unpack1('N', offset: low + 9) + capacity - 1) / capacity]
      else NO_UNITS
      end
    end

    def overflow_pages
      # Only a variable-width value can spill, so a leaf without such a column need not be read.
      return EMPTY if @unchained || @columns.all? { |column| @pool.codec.fixed_width(column) }
      pages = Set.new
      data[:regions].each do |region|
        next if region[:width]
        previous = 0
        region[:ends].each do |finish|
          bytes = region[:body].byteslice(previous, finish - previous)
          previous = finish
          next unless [FileFormat::TAG_EXTERNAL, FileFormat::TAG_EXTERNAL_COMP].include?(bytes.getbyte(0))
          @pool.codec.note_external(bytes)
          page = bytes.byteslice(1, 4).unpack1('N')
          until page.zero?
            raise Error.new('XX001', 'overflow page reached twice') unless pages.add?(page)
            raw = @pool.page(page)
            raise Error.new('XX001', 'expected an overflow page') unless raw[:type] == FileFormat::PAGE_OVERFLOW
            page = raw[:next_page]
          end
        end
      end
      pages.to_a
    end

    # One object for every read, so records of one page share a cached leaf shape.
    def record_table
      return FileFormat::GIN_TABLE if @columns.equal?(FileFormat::GIN_TABLE[:columns])
      @record_table ||= { columns: @columns, pk_order: @columns.each_index.select { |i| @columns[i].key?(:key_at) }.sort_by { |i| @columns[i][:key_at] } }
    end

    def records
      codec, data = @pool.codec, self.data
      columns = data[:records]&.dup || ColumnarRecords.read(self, codec, record_table, data)
      @unchained = true unless columns.own_values?
      columns
    rescue Error
      raise
    rescue StandardError => error
      raise Error.new('XX001', error.message)
    end

    # Put the decoded form of the page that a commit just wrote from `node` in the cache, so the next read of the
    # leaf need not decode it, and with it what the next write needs, which would be made from every record.
    def keep(data, node)
      data[:records] = node[:recs].written(self, record_table, data)
      data[:measure] = @pool.codec.take_measure(node) if data[:records]
      @pool.keep_leaf(@cache_key, data)
    end

    # The row of a slot in storage form: a variable-width value stays as the page has it.
    def stored_row(regions, slot)
      @columns.each_index.map do |column|
        StoredValue.from_region(self, regions[column], slot, column) || @pool.codec.leaf_value(regions[column], @columns[column], slot, @pool.fetch_page)
      end
    rescue Error
      raise
    rescue StandardError => error
      raise Error.new('XX001', error.message)
    end

    def storage_reference(slot, column) = StoredValue.from_leaf(self, slot, column)
    def null_at?(slot, column)
      region = data[:regions].fetch(column)
      if region[:width]
        region[:bitmap].getbyte(slot / 8).anybits?(0x80 >> (slot % 8))
      else
        region[:ends][slot] == (slot.zero? ? 0 : region[:ends][slot - 1])
      end
    end

    # Whether a value of a string column stands compressed or outside its leaf.
    def large?(slot, column)
      region = data[:regions].fetch(column)
      return false if region[:width]
      low = slot.zero? ? 0 : region[:ends][slot - 1]
      region[:ends][slot] > low && region[:body].getbyte(low) != FileFormat::TAG_INLINE_BARE
    end

    # The bytes of a present string value, from its record alone.
    def payload_length(slot, column)
      region = data[:regions].fetch(column)
      low = slot.zero? ? 0 : region[:ends][slot - 1]
      length = region[:ends][slot] - low
      body = region[:body]
      offset = case body.getbyte(low)
               when FileFormat::TAG_INLINE_BARE then return length - 1
               when FileFormat::TAG_EXTERNAL then 5
               when FileFormat::TAG_INLINE_COMP then 1
               when FileFormat::TAG_EXTERNAL_COMP then 9
               else raise Error.new('XX001', 'invalid stored value form')
               end
      raise Error.new('XX001', 'short stored value span') if length < offset + 4
      body.unpack1('N', offset: low + offset)
    end
  end

  # A virtual sequence keeps the existing executor's ordinal interface without
  # retaining a Ruby array for every committed row or index entry.
  class PageSequence
    include Enumerable
    def initialize(length, getter, iterator = nil)
      @length, @getter, @iterator = length, getter, iterator
    end

    ORDINAL = ->(index) { index }

    # The numbers below `length`.
    def self.ordinals(length) = new(length, ORDINAL)
    def length = @length.respond_to?(:call) ? @length.call : @length
    alias size length
    def empty? = length.zero?
    def [](index, count = nil)
      return Array.new(count) { |i| self[index + i] }.compact if count
      return index.map { |i| self[i] }.compact if index.is_a?(Range)
      index += length if index.negative?
      return nil unless index.between?(0, length - 1)
      @getter.call(index)
    end
    def fetch(index) = self[index] || raise(IndexError, 'row ordinal out of bounds')
    def at(index) = self[index]
    def dig(index, *rest)
      value = self[index]
      rest.empty? || value.nil? ? value : value.dig(*rest)
    end
    def first = self[0]
    def last = self[-1]
    def each
      return enum_for(:each) unless block_given?
      if @iterator
        @iterator.call { |value| yield value }
      else
        length.times { |index| yield self[index] }
      end
      self
    end
    def each_index = block_given? ? length.times { |index| yield index } : (0...length).each
    def reverse_each = block_given? ? (length - 1).downto(0) { |index| yield self[index] } : enum_for(:reverse_each)
    def bsearch_index
      low, high = 0, length
      while low < high
        middle = (low + high) / 2
        yield(self[middle]) ? high = middle : low = middle + 1
      end
      low == length ? nil : low
    end
    def +(other) = to_a + other.to_a
    def dup = to_a
    def ==(other) = equal?(other) || to_a == other
  end

  # The readers of a row whose `[]` loads a value when it is first read.
  module LoadedOnDemand
    def each
      return enum_for(:each) unless block_given?
      length.times { |index| yield self[index] }
      self
    end
    def each_with_index
      return enum_for(:each_with_index) unless block_given?
      length.times { |index| yield self[index], index }
      self
    end
    def map = block_given? ? each.map { |value| yield value } : enum_for(:map)
    def to_a = each.to_a
    alias to_ary to_a
    def dup = to_a
    def zip(*others, &block) = to_a.zip(*others, &block)
    def values_at(*indices) = indices.map { |index| self[index] }
    def ==(other) = to_a == other.to_a
  end

  class PagedRow < Array
    include LoadedOnDemand

    # A longer string stays out of the row, which a buffer may hold for a whole
    # statement (large-values.md §16, §19).
    RETAINED_BYTES = 4096
    DEFERRED_TYPES = %w[text bytea json].freeze

    attr_reader :storage_leaf, :storage_slot
    def initialize(leaf, slot, converter = nil)
      super(leaf.columns.length)
      @storage_leaf, @storage_slot, @converter = leaf, slot, converter
      @loaded = 0
    end
    def [](index, count = nil)
      return to_a[index, count] if count
      return to_a[index] if index.is_a?(Range)
      index += length if index.negative?
      return nil unless index.between?(0, length - 1)
      mask = 1 << index
      if (@loaded & mask).zero?
        long = @storage_leaf.long_value(self, index)
        return long if long
        if @converter
          column = @storage_leaf.columns[index]
          if ColumnForms.decimal?(column) then value = @storage_leaf.decimal(@storage_slot, index)
          # The stand-in of a host type may go by the same name.
          elsif column[:type].instance_of?(String) && column[:type] == 'jsonb' then value = @storage_leaf.jsonb(@storage_slot, index)
          end
        end
        unless value
          value = @storage_leaf.value(@storage_slot, index)
          value = @converter.call(@storage_leaf.columns[index][:type], value) if @converter
        end
        return @storage_leaf.keep_long_value(self, index, value) if value.is_a?(String) && value.bytesize > RETAINED_BYTES
        self[index] = value
        @loaded |= mask
      end
      super(index)
    end

    # A longer row whose stored values still load on demand.
    def +(other)
      row = clone(freeze: false)
      row.append_loaded(other)
    end

    # A plain row with the values of `columns` alone. A column nothing reads is
    # never fetched (large-values.md §14), and a large value of a `deferrable`
    # one stays a reference (§16).
    def selected(columns, deferrable)
      held = columns & deferrable
      held = held.select { |column| @storage_leaf.large?(@storage_slot, column) } unless held.empty?
      row = held.empty? ? Array.new(length) : DeferredRow.new(length)
      columns.each { |column| row[column] = held.include?(column) ? StoredReference.new(self, column) : self[column] }
      row
    end

    def storage_key = @storage_leaf[:keys][@storage_slot]
    def storage_reference(column) = @storage_leaf.storage_reference(@storage_slot, column)
    def null_at?(column) = stored?(column) ? @storage_leaf.null_at?(@storage_slot, column) : self[column].nil?
    # The bytes of a present value of a string column, or nil when only its
    # value tells.
    def payload_length(column) = (@storage_leaf.payload_length(@storage_slot, column) if stored?(column))
    # The same for a value whose bytes may stay unread (large-values.md §16.1).
    def large_bytes(column)
      return unless stored?(column) && DEFERRED_TYPES.include?(@storage_leaf.columns[column][:type]) && @storage_leaf.large?(@storage_slot, column)
      @storage_leaf.payload_length(@storage_slot, column)
    end
    # Whether the slot is one of the record, not one appended to it.
    def stored?(column) = column < @storage_leaf.columns.length

    protected

    def append_loaded(values)
      @loaded |= ((1 << values.length) - 1) << length
      concat(values)
    end
  end

  # A large value left in the row that stores it.
  StoredReference = Struct.new(:row, :column) do
    def value = row[column]
    def bytes = row.payload_length(column)
  end

  # A buffered row some of whose large values are still references. Copying it
  # copies them, and reading one reads the value (large-values.md §16).
  class DeferredRow < Array
    include LoadedOnDemand

    def [](index, count = nil)
      return to_a[index, count] if count || index.is_a?(Range)
      value = super(index)
      value.is_a?(StoredReference) ? value.value : value
    end
    def +(other)
      row = DeferredRow.new(length + other.length)
      copy_to(row, 0)
      other.each_with_index { |value, index| row[length + index] = value }
      row
    end
    def slot(index) = Array.instance_method(:[]).bind_call(self, index)
    def copy_to(row, offset)
      length.times { |index| row[offset + index] = slot(index) }
    end
    def null_at?(column) = slot(column).nil?
    def payload_length(column) = large_bytes(column) || (self[column].bytesize if self[column].is_a?(String))
    def large_bytes(column)
      value = slot(column)
      value.bytes if value.is_a?(StoredReference)
    end
  end

  class PagedRows < PageSequence
    attr_reader :tree, :pool, :columns, :raw, :profile, :entries
    def initialize(pool, root, columns, row_count, converter: nil, raw: nil, tree: :load)
      @pool, @columns, @converter, @raw = pool, columns, converter, raw
      @tree = tree == :load ? load_skeleton(root, Set.new).first : adopt_tree(tree)
      @profile = { tree: @tree, height: TreeShape.height(@tree), node_count: TreeShape.nodes(@tree), paged_rows: self }
      length = row_count || -> { actual_count }
      super(length, ->(index) { leaf, slot = locate(index); leaf && PagedRow.new(leaf, slot, @converter) },
            ->(&block) { each_leaf_row { |leaf, slot, _| block.call(PagedRow.new(leaf, slot, @converter)) } })
      @entries = PageSequence.new(length, ->(index) { leaf, slot = locate(index); leaf && [leaf[:keys][slot], row_at(leaf, slot)] },
                                  ->(&block) { each_leaf_row { |leaf, slot, _| block.call([leaf[:keys][slot], row_at(leaf, slot)]) } })
    end

    # A view whose values pass through `converter`. A lambda kept with a version of a table also keeps all
    # that the method which wrote it could name, so one written beside the version before would hold every
    # older version.
    def converted(converter)
      result = dup_view
      result.instance_variable_set(:@raw, self)
      result.instance_variable_set(:@converter, converter)
      result
    end

    # A physical slot remains stable for the lifetime of this immutable tree.
    # Passing it through a cursor avoids reading every leaf merely to compute
    # its position in a hypothetical flat row array.
    def row_at(leaf, slot) = PagedRow.new(leaf, slot, @converter)

    # One value of such a row, without the row. The few values of an enum are kept by their bytes.
    def value_at(leaf, slot, ordinal)
      labels = (@labels ||= {})[ordinal]
      bytes = leaf.stored_bytes(slot, ordinal) if labels
      return labels[bytes] if bytes && labels.key?(bytes)
      value = leaf.value(slot, ordinal)
      value = @converter.call(@columns[ordinal][:type], value) if @converter
      (@labels[ordinal] ||= {})[leaf.stored_bytes(slot, ordinal)] = value if value.is_a?(EnumValue)
      value
    end

    def [](index, count = nil)
      return index if index.is_a?(PagedRow) && count.nil?
      super
    end

    def each_entry(lower: nil, upper: nil, reverse: false, &block)
      return enum_for(:each_entry, lower: lower, upper: upper, reverse: reverse) unless block
      walk = lambda do |node|
        next unless node
        if node[:children].empty?
          keys = node[:keys]
          first = lower ? KeySearch.from(keys, lower) : 0
          last = upper ? KeySearch.from(keys, upper, first) : keys.length
          slots = reverse ? (last - 1).downto(first) : (first...last).each
          slots.each { |slot| block.call([keys[slot], row_at(node, slot)]) }
        else
          first = lower ? KeySearch.after(node[:keys], lower) : 0
          last = upper ? KeySearch.from(node[:keys], upper) : node[:children].length - 1
          children = reverse ? last.downto(first) : (first..last).each
          children.each { |slot| walk.call(node[:children][slot]) }
        end
      end
      walk.call(@tree)
    end

    # Yields [leaf, first, last] for the slots whose keys are in [lower, upper), in key order.
    def each_leaf_range(lower: nil, upper: nil, reverse: false)
      return (reverse ? leaves.reverse_each : leaves.each).each { |leaf| yield leaf, 0, leaf.data[:count] } unless lower || upper
      walk = lambda do |node|
        keys = node[:keys]
        if node[:children].empty?
          first = lower ? KeySearch.from(keys, lower) : 0
          last = upper ? KeySearch.from(keys, upper, first) : keys.length
          yield node, first, last if first < last
        else
          first = lower ? KeySearch.after(keys, lower) : 0
          last = upper ? KeySearch.from(keys, upper) : node[:children].length - 1
          (reverse ? last.downto(first) : first..last).each { |slot| walk.call(node[:children][slot]) }
        end
      end
      walk.call(@tree) if @tree
    end

    def dup_view
      # Reuse the resident routing skeleton and bounded pool across raw and
      # typed views. Rebuilding the closures binds them to the correct view.
      self.class.new(@pool, 0, @columns, length, raw: @raw, tree: @tree)
    end

    def keys = @keys ||= PageSequence.new(@length, ->(index) { @entries[index]&.first }, ->(&block) { @entries.each { |key, _| block.call(key) } })
    def rowids(codec) = PageSequence.new(length, ->(index) { codec.decode_int(8, keys[index]) })
    def actual_count
      ensure_offsets
      @offsets.last || 0
    end

    def point(key)
      leaf, slot = point_slot(key)
      leaf && PagedRow.new(leaf, slot, @converter)
    end

    # The leaf that holds `key` if any does, or nil for an empty tree.
    def leaf_of(key)
      node = @tree
      while node && !node[:children].empty?
        index = KeySearch.after(node[:keys], key)
        node = node[:children][index]
      end
      node
    end

    def point_slot(key)
      node = leaf_of(key)
      return [nil, nil] unless node
      keys = node[:keys]
      slot = KeySearch.from(keys, key)
      slot < keys.length && keys[slot] == key ? [node, slot] : [nil, nil]
    end

    # The overflow pages and decompression slabs of some rows, or of all.
    def scan_units(ordinals = nil, columns = nil)
      return range_units(nil, nil, columns) unless ordinals
      return PagedLeaf::NO_UNITS unless large_values?(columns)
      pages = slabs = 0
      ordinals.each do |ordinal|
        leaf, slot = ordinal.is_a?(PagedRow) ? [ordinal.storage_leaf, ordinal.storage_slot] : locate(ordinal)
        a, b = leaf.units(slot, columns)
        pages += a; slabs += b
      end
      [pages, slabs]
    end

    # The same for the rows of a key range. A node wholly inside it remembers what lies under
    # it, so once those leaves have been counted only the ends of the range are read.
    def range_units(lower, upper, columns)
      return PagedLeaf::NO_UNITS unless @tree && large_values?(columns)
      add_range_units(@tree, lower, upper, columns, [0, 0])
    end

    private

    # Fixed-width columns cannot spill or compress. Their zero payload block
    # must not force later leaves merely to price a short LIMIT scan.
    def large_values?(columns)
      (columns || @columns.each_index).any? { |column| !@pool.codec.fixed_width(@columns[column]) }
    end

    def add_range_units(node, lower, upper, columns, totals)
      leaf = node[:children].empty?
      if lower.nil? && upper.nil?
        subtree_units(node).each do |column, (pages, slabs)|
          next if columns && !columns.include?(column)
          totals[0] += pages
          totals[1] += slabs
        end
        return totals
      end
      keys = node[:keys]
      first = lower ? leaf ? KeySearch.from(keys, lower) : KeySearch.after(keys, lower) : 0
      last = upper ? KeySearch.from(keys, upper, first) : keys.length
      if leaf
        # One row is counted alone; the leaf's own count pays only for more.
        return totals if last - first > 1 && node.large_units.empty?
        (first...last).each do |slot|
          pages, slabs = node.units(slot, columns)
          totals[0] += pages
          totals[1] += slabs
        end
      else
        (first..last).each do |index|
          add_range_units(node[:children][index], index == first ? lower : nil, index == last ? upper : nil, columns, totals)
        end
      end
      totals
    end

    # What a node's leaves hold, by column with a large value.
    def subtree_units(node)
      return node.large_units if node[:children].empty?
      node[:large_units] ||= node[:children].each_with_object({}) do |child, sums|
        subtree_units(child).each do |column, (pages, slabs)|
          before = sums[column] || PagedLeaf::NO_UNITS
          sums[column] = [before[0] + pages, before[1] + slabs].freeze
        end
      end.freeze
    end

    private

    # The tree with its new leaves behind the cursor interface. `adopted` marks a node whose whole
    # subtree has it, so only the paths of an edit are read.
    def adopt_tree(node)
      return node if node.nil? || node.is_a?(PagedLeaf) || node.is_a?(RecordLeaf) || node[:adopted]
      return RecordLeaf.new(node, @columns, @pool.codec, @pool.codec.payload_capacity(@pool.page_size)) if node[:children].empty?
      children = node[:children].map { |child| adopt_tree(child) }
      # A node that needed no adoption keeps its identity, which names the row store in a commit.
      node = node.merge(children: children) unless children.each_with_index.all? { |child, index| child.equal?(node[:children][index]) }
      node[:adopted] = true
      node
    end

    def leaves
      @leaves ||= [].tap do |leaves|
        walk = ->(node) { node[:children].empty? ? leaves << node : node[:children].each(&walk) }
        walk.call(@tree) if @tree
      end
    end

    def load_skeleton(page, seen)
      return [nil, 0] if page.zero?
      raise Error.new('XX001', 'B-tree page reached twice') unless seen.add?(page)
      raw = @pool.page(page)
      if raw[:type] == FileFormat::PAGE_LEAF
        return [PagedLeaf.new(@pool, page, @columns), 1]
      end
      raise Error.new('XX001', 'expected a B-tree interior') unless raw[:type] == FileFormat::PAGE_INTERIOR
      pointers = Array.new(raw[:item_count] + 1) { |index| raw[:payload].byteslice(index * 4, 4).unpack1('N') }
      first, height = load_skeleton(pointers.shift, seen)
      children = [first]
      pointers.each do |child|
        if height == 1
          raise Error.new('XX001', 'B-tree page reached twice') unless seen.add?(child)
          children << PagedLeaf.new(@pool, child, @columns)
        else
          node, child_height = load_skeleton(child, seen)
          raise Error.new('XX001', 'unbalanced B-tree') unless child_height == height
          children << node
        end
      end
      [{ page: page, keys: @pool.codec.interior_keys(raw), recs: [], children: children, adopted: true }, height + 1]
    end

    def each_leaf_row
      ordinal = 0
      leaves.each do |leaf|
        leaf.data[:count].times do |slot|
          yield leaf, slot, ordinal
          ordinal += 1
        end
      end
    end

    def ensure_offsets
      @offsets ||= leaves.each_with_object([0]) { |leaf, offsets| offsets << offsets.last + leaf.count }
    end

    def locate(index)
      ensure_offsets
      return [nil, nil] unless index.between?(0, @offsets.last - 1)
      leaf = @offsets.bsearch_index { |offset| offset > index } - 1
      [leaves[leaf], index - @offsets[leaf]]
    end
  end
end
