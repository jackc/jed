# frozen_string_literal: true

module JedNative
  # The rows of an ordered index that one row of another relation asks for, found again and again by the
  # lanes that take rows one after another. It reads the tree straight, and owes what each_index_row
  # (plan_scans.rb) charges.
  class IndexReader
    EMPTY = [].freeze

    # nil for an access that has to be read row by row. `touched` flags the columns read of the table, and
    # `large` says whether their large values are owed for. With `cover` a row is made from its key where the
    # index has all that is read of it.
    def self.open(engine, stored, access, touched, large: true, cover: true)
      new(engine, stored, access, touched, large, cover) if reads?(stored, access)
    end

    def self.reads?(stored, access)
      access.kind == :secondary && access.endpoint.nil? && (stored[:rows].is_a?(ResidentRows) || stored[:rows].is_a?(PagedRows))
    end

    def initialize(engine, stored, access, touched, large, cover)
      @stored, @access, @rows = stored, access, stored[:rows]
      @paged = @rows.is_a?(PagedRows)
      @metadata = stored[:native_secondary_metadata].fetch(access.name)
      @entries = stored[:native_secondary_indexes].fetch(access.name) unless @paged
      @ordinals = large ? engine.flagged_columns(touched) : EMPTY
      @codec, @width = stored[:native_secondary_codec], touched.length
      @cover = engine.covering_parts(stored, access.name, touched) if cover
      height = stored.dig(:native_primary_metadata, :height) || 1
      @fetch = 1 + (@cover ? CostSchedule::INDEX_COVER : height + CostSchedule::INDEX_FETCH)
      describe_key
    end

    # Rows to be found, for `find` to add to.
    def found = @paged && !@cover ? JoinFrames::FoundRows.new([], []) : JoinFrames::ListedRows.new(@stored[:columns], [])

    # Adds the rows under the key that `left` asks for, those of one leaf of the index at a time. After each
    # the block takes the rows and what they owe, and answers what the next go to. `left` holds the columns
    # of the relations joined so far.
    def find(engine, left, found)
      lower, upper = bounds(engine, left)
      return if lower == :none
      lead = lower&.bytesize if @whole
      found = yield(found, pages(lower, upper))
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
    ensure
      @batch = @leaf_keys = nil
    end

    # Yields the entries of a range (see bounds) that lie together, with the place of the first and that past the
    # last. `row` and `gather` find the rows of some of them.
    def each_part(lower, upper, &)
      @lead = (lower&.bytesize if @whole)
      @paged ? walk(@metadata[:tree], lower, upper, &) : @entries.each_run(lower, upper, &)
    ensure
      @batch = @leaf_keys = nil
    end

    # One row, which may hold the touched columns alone, and what the lookup of it owes.
    def row(part, slot)
      return [part.rows[slot], @fetch + LargeValues.of_row(@stored, part.rows[slot], @ordinals)] unless @paged
      batch, place = locate(part[slot], @lead)
      leaf = batch.leaf
      [batch.partial_row(place, @ordinals, @width), @fetch + (leaf.large_units.empty? ? 0 : leaf.units(place, @ordinals).sum)]
    end

    # The rows of some entries together.
    def gather(part, slot, limit)
      found.tap { |rows| @paged ? fetch(part[slot...limit], @lead, rows) : rows.rows.concat(part.rows[slot...limit]) }
    end

    # What the lookups of the rows from `first` to before `limit` owe.
    def owed(found, first, limit = found.length)
      units = (limit - first) * @fetch
      @cover ? units : units + LargeValues.units(@stored, found, first, @ordinals, limit)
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

    def ranged(engine, left)
      range = engine.index_ranges(@stored, @access, left).first
      range ? [range.lower, range.upper] : :none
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
        first = lower ? KeySearch.from(keys, lower) : 0
        last = upper ? KeySearch.from(keys, upper, first) : keys.length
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
      [lower ? KeySearch.after(separators, lower) : 0,
       upper ? KeySearch.from(separators, upper) : separators.length]
    end

    # Finds the row that each index key ends with. Those of one leaf are found together. `lead` is how much
    # of a key comes before that of its row, if every key has as much.
    def fetch(keys, lead, found)
      keys.each { |key| found.add(*locate(key, lead)) }
    end

    def locate(key, lead)
      start = lead || lead_of(key)
      storage_key = key.byteslice(start, key.bytesize - start)
      slot = slot_of(storage_key) if @leaf_keys && storage_key >= @leaf_keys.first
      unless slot
        leaf = @rows.leaf_of(storage_key) or raise(Error.new('XX001', 'index entry references absent row'))
        @batch, @leaf_keys = LeafBatch.new(@rows, leaf), leaf[:keys]
        slot = slot_of(storage_key) or raise(Error.new('XX001', 'index entry references absent row'))
      end
      [@batch, slot]
    end

    # Where the key of the row starts in an index key that ends with it.
    def lead_of(key)
      offset = 0
      @key_slots ||= @metadata[:types].each_with_index.map { |type, slot| [type, *@codec.ordered_slot_tags(*@metadata[:orders][slot]), @metadata[:collations][slot], @metadata[:orders][slot][0]] }
      @key_slots.each do |type, present, absent, collation, descending|
        tag = key.getbyte(offset)
        offset += 1
        if tag == present then offset = @codec.skip_key_body(type, key, offset, collation, descending)
        elsif tag != absent then raise Error.new('XX001', 'invalid index slot tag')
        end
      end
      offset
    end

    def slot_of(storage_key)
      slot = KeySearch.from(@leaf_keys, storage_key)
      slot if @leaf_keys[slot] == storage_key
    end
  end

  # The rows of an index range as a pass reads those of a table (ColumnSource), some leaves of the index at a
  # time. `units` is what finding them has cost so far, beside one for each row.
  class IndexSource
    RUN = 1024

    attr_reader :units

    def initialize(engine, reader)
      @engine, @reader = engine, reader
      @units = 0
    end

    # Finds all rows at once, for one who has to know of them before the first is read. False where they are
    # more than `most`.
    def hold(most)
      held = find(@reader.found) { |rows| rows.length > most ? (return false) : rows }
      @held = held
      true
    end

    def length = @held.length
    def rows(skip) = (skip...length).lazy.map { |index| @held.row(index) }

    def each
      last = @held || find(@reader.found) do |rows|
        next rows if rows.length < RUN
        yield rows, 0, rows.length
        @reader.found
      end
      yield last, 0, last.length if last.length.positive?
    end

    private

    # The block takes the rows after each leaf, and answers what the next go to.
    def find(rows)
      seen = 0
      @reader.find(@engine, nil, rows) do |same, owed|
        @units += owed - (same.length - seen)
        rows = yield same
        seen = rows.length
        rows
      end
      rows
    end
  end

  # The overflow pages and decompression of the large values among rows that were looked up.
  module LargeValues
    module_function

    # Of a row of a resident table.
    def of_row(stored, row, ordinals)
      units = stored[:native_primary_metadata][:scan_units]
      return 0 if units.nil? || units.empty?
      units[row].to_h.sum { |column, spent| ordinals.include?(column) ? spent.sum : 0 }
    end

    # Of the rows of `found` from `first` to before `limit`, for the columns `ordinals`.
    def units(stored, found, first, ordinals, limit = found.length)
      units = stored[:native_primary_metadata][:scan_units] unless stored[:rows].is_a?(PagedRows)
      return 0 if units&.empty?
      total = 0
      while first < limit
        if units
          total += of_row(stored, found.row(first), ordinals)
        elsif !(leaf = found.batches[first].leaf).large_units.empty?
          total += leaf.units(found.slots[first], ordinals).sum
        end
        first += 1
      end
      total
    end
  end
end
