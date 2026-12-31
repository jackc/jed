# frozen_string_literal: true

module JedNative
  # The rows of an ordered index that one row of another relation asks for, found again and again by the
  # lanes that take rows one after another. It reads the tree straight, and owes what each_index_row
  # (plan_scans.rb) charges.
  class IndexReader
    EMPTY = [].freeze

    # nil for an access that has to be read row by row. `touched` flags the columns read of the table, and
    # `large` says whether their large values are owed for.
    def self.open(engine, stored, access, touched, large: true)
      new(engine, stored, access, touched, large) if reads?(stored, access)
    end

    def self.reads?(stored, access)
      access.kind == :secondary && access.endpoint.nil? && (stored[:rows].is_a?(ResidentRows) || stored[:rows].is_a?(PagedRows))
    end

    def initialize(engine, stored, access, touched, large)
      @stored, @access, @rows = stored, access, stored[:rows]
      @paged = @rows.is_a?(PagedRows)
      @metadata = stored[:native_secondary_metadata].fetch(access.name)
      @entries = stored[:native_secondary_indexes].fetch(access.name) unless @paged
      @ordinals = large ? engine.flagged_columns(touched) : EMPTY
      @codec, @width = stored[:native_secondary_codec], touched.length
      @cover = engine.covering_parts(stored, access.name, touched)
      height = stored.dig(:native_primary_metadata, :height) || 1
      @fetch = 1 + (@cover ? CostSchedule::INDEX_COVER : height + CostSchedule::INDEX_FETCH)
      describe_key
    end

    # Rows to be found, for `find` to add to.
    def found = @paged && !@cover ? JoinFrames::FoundRows.new([], []) : JoinFrames::ListedRows.new(@stored[:columns], [])

    # Adds the rows under the key that `left` asks for, those of one leaf of the index at a time. After each
    # the block takes the rows and what they owe, and answers what the next go to. `left` holds the columns
    # of the relations joined so far. Answers whether anything was read.
    def find(engine, left, found)
      lower, upper = bounds(engine, left)
      return false if lower == :none
      lead = lower&.bytesize if @whole
      read = pages(lower, upper)
      found = yield(found, read)
      if @paged
        walk(@metadata[:tree], lower, upper) do |keys, slot, limit|
          first = found.length
          keys = keys[slot...limit]
          @cover ? keys.each { |key| found.rows << engine.covered_row(key, @cover, @width) } : fetch(keys, lead, found)
          found = yield(found, owed(found, first))
        end
      else
        @entries.each_run(lower, upper) do |run, slot, limit|
          first = found.length
          found.rows.concat(slot.zero? && limit == run.length ? run.rows : run.rows[slot...limit])
          found = yield(found, owed(found, first))
        end
      end
      read.positive?
    ensure
      @batch = @leaf_keys = nil
    end

    # The pages of the range and how many entries it has, or nil when no key can match.
    def count(engine, left)
      lower, upper = bounds(engine, left)
      return if lower == :none
      entries = 0
      if @paged then walk(@metadata[:tree], lower, upper) { |_, slot, limit| entries += limit - slot }
      else @entries.each_run(lower, upper) { |_, slot, limit| entries += limit - slot }
      end
      [pages(lower, upper), entries]
    end

    private

    # Equalities between integers or uuids alone, each on an ascending column, are encoded here. A uuid has
    # no bias.
    KeyPart = Struct.new(:source, :tag, :bias, :pack, :sibling)
    PACKS = { 16 => 'Cn', 32 => 'CN', 64 => 'CQ>' }.freeze

    def describe_key
      return if @access.range || @access.interval_set?
      @parts = @access.equalities.each_with_index.map do |equality, position|
        type = @metadata[:types][position]
        bits = Types::INTEGER_BITS[type]
        source = equality.sources.first.expression
        return @parts = nil unless (bits || type == 'uuid') && equality.sources.length == 1 && !@metadata[:orders][position][0] && %i[outer literal param].include?(source.kind)
        sibling = source.value[1] if source.kind == :outer && source.extra.is_a?(Hash) && source.extra[:native_sibling]
        KeyPart.new(source, @codec.ordered_slot_tags(*@metadata[:orders][position]).first, (1 << (bits - 1) if bits), PACKS[bits], sibling)
      end
      @whole = @parts.length == @metadata[:types].length
    end

    # The range [lower, upper) of index keys, or :none where no key can match.
    def bounds(engine, left)
      return ranged(engine, left) unless @parts
      lower = ''.b
      upper = nil
      @parts.each do |part|
        value = part.sibling ? left[part.sibling] : engine.evaluate(part.source, EMPTY)
        return :none if value.nil?
        unless part.bias
          return ranged(engine, left) unless value.is_a?(UUID)
          lower << part.tag << @codec.uuid_to_bytes(value)
          upper = engine.prefix_successor(lower)
          next
        end
        return ranged(engine, left) unless value.is_a?(Integer)
        body = value + part.bias
        return :none if body.negative? || body >= 2 * part.bias
        # The first key past those that start with this one.
        upper = body + 1 == 2 * part.bias ? lower + [part.tag + 1].pack('C') : lower + [part.tag, body + 1].pack(part.pack)
        lower << [part.tag, body].pack(part.pack)
      end
      [lower, upper]
    end

    def ranged(engine, left)
      range = engine.index_ranges(@stored, @access, left).first
      range ? [range.lower, range.upper] : :none
    end

    def owed(found, first)
      units = (found.length - first) * @fetch
      @cover ? units : units + LargeValues.units(@stored, found, first, @ordinals)
    end

    # The nodes that overlap a range.
    def pages(lower, upper, node = @metadata[:tree])
      return 0 unless node
      children = node[:children]
      return 1 if children.empty?
      first, last = overlap(node[:keys], lower, upper)
      total = 1
      while first <= last
        total += pages(lower, upper, children[first])
        first += 1
      end
      total
    end

    # Yields the keys of each leaf that lie in a range, by their slots.
    def walk(node, lower, upper, &block)
      return unless node
      keys, children = node[:keys], node[:children]
      if children.empty?
        first = lower ? keys.bsearch_index { |key| key >= lower } || keys.length : 0
        last = upper ? keys.bsearch_index { |key| key >= upper } || keys.length : keys.length
        yield keys, first, last if first < last
        return
      end
      first, last = overlap(keys, lower, upper)
      while first <= last
        walk(children[first], lower, upper, &block)
        first += 1
      end
    end

    # The first and last child that a range reaches.
    def overlap(separators, lower, upper)
      [lower ? separators.bsearch_index { |key| key > lower } || separators.length : 0,
       upper ? separators.bsearch_index { |key| key >= upper } || separators.length : separators.length]
    end

    # Finds the row that each index key ends with. Those of one leaf are found together. `lead` is how much
    # of a key comes before that of its row, if every key has as much.
    def fetch(keys, lead, found)
      keys.each do |key|
        unless lead
          row = @metadata[:row_lookup].call(key)
          next found.add(LeafBatch.new(@rows, row.storage_leaf), row.storage_slot)
        end
        storage_key = key.byteslice(lead, key.bytesize - lead)
        slot = slot_of(storage_key) if @leaf_keys && storage_key >= @leaf_keys.first
        unless slot
          leaf = @rows.leaf_of(storage_key) or raise(Error.new('XX001', 'index entry references absent row'))
          @batch, @leaf_keys = LeafBatch.new(@rows, leaf), leaf[:keys]
          slot = slot_of(storage_key) or raise(Error.new('XX001', 'index entry references absent row'))
        end
        found.add(@batch, slot)
      end
    end

    def slot_of(storage_key)
      slot = @leaf_keys.bsearch_index { |key| key >= storage_key }
      slot if slot && @leaf_keys[slot] == storage_key
    end
  end

  # The overflow pages and decompression of the large values among rows that were looked up.
  module LargeValues
    module_function

    # Of the rows of `found` from `first`, for the columns `ordinals`.
    def units(stored, found, first, ordinals)
      units = stored[:native_primary_metadata][:scan_units] unless stored[:rows].is_a?(PagedRows)
      return 0 if units&.empty?
      total = 0
      while first < found.length
        if units
          total += units[found.row(first)].to_h.sum { |column, spent| ordinals.include?(column) ? spent.sum : 0 }
        elsif !(leaf = found.batches[first].leaf).large_units.empty?
          total += leaf.units(found.slots[first], ordinals).sum
        end
        first += 1
      end
      total
    end
  end
end
