# frozen_string_literal: true

module JedNative
  # Writes a leaf's payload column by column from its records' slots. FileFormat#encode_leaf writes the
  # same bytes value by value: the integrity check compares stored pages with that one.
  module LeafEncoder
    OFFSET_PACK = { 1 => 'C*', 2 => 'n*', 4 => 'N*' }.freeze
    # What a base-plus-offsets column adds to an integer to give its slot: the bias of the stored form,
    # except at eight bytes, where a biased value would not be a native integer.
    SLOT_SHIFT = { 2 => 1 << 15, 4 => 1 << 31, 8 => 0 }.freeze
    STORED_SHIFT = { 2 => 0, 4 => 0, 8 => 1 << 63 }.freeze
    BARE = [FileFormat::TAG_INLINE_BARE].pack('C').freeze
    PLAIN = [FileFormat::REGION_PLAIN].pack('C').freeze
    ZERO = "\0".b.freeze
    # Its stored form is eight zero bytes.
    LOWEST = -(1 << 63)

    # A record's values by column, nil for NULL and for an elided key column: the integer of a
    # base-plus-offsets column (SLOT_SHIFT), 0 or 1 for a boolean, the slot's bytes for another
    # fixed-width column, the content of an inline string, the span of another inline value, and :own
    # for a value that is not plain inline.
    def leaf_slots(record, shape)
      row, forms, cols, kinds, widths = record.row, record.forms, shape.cols, shape.kinds, shape.widths
      Array.new(kinds.length) do |i|
        kind, value = kinds[i], row[i]
        if kind == :elided
          check_elided_value(record, cols[i], value)
          next
        end
        next if value.nil?
        case kind
        when :offsets then offset_slot(cols[i], value, widths[i])
        when :bits then fixed_slot(cols[i], value).getbyte(0)
        when :fixed then fixed_slot(cols[i], value)
        when :string
          next :own unless forms[i] == :inline
          value = value.planning_payload if value.is_a?(StoredValue)
          # Equal content must be one Hash key, so text outside ASCII is held as bytes.
          value.ascii_only? ? value : value.b
        else
          next :own unless forms[i] == :inline
          value.is_a?(StoredValue) ? value.stored_bytes : leaf_inline(cols[i], value)
        end
      end
    end

    # The slots of every record of a decoded page, one Array for each column. The block is called when a
    # value is not plain inline.
    def region_slots(shape, regions, count, &own)
      shape.kinds.each_with_index.map do |kind, i|
        region, width = regions[i], shape.widths[i]
        case kind
        when :elided then Array.new(count)
        when :offsets then clear_nulls(region_integers(region[:body], width), region[:bitmap])
        when :bits then clear_nulls(region[:body].bytes, region[:bitmap])
        when :fixed then clear_nulls(Array.new(count) { |slot| region[:body].byteslice(slot * width, width) }, region[:bitmap])
        else region_spans(region, kind == :string ? FileFormat::TAG_INLINE_BARE : 0, kind == :string ? 1 : 0, &own)
        end
      end
    end

    # A leaf's payload. Its overflow chains are allocated by `alloc` in (record, column) order, unless
    # `retain` or `chains`, which knows the chains of the committed records, keeps one.
    def emit_leaf_pax(node, cap, alloc, pages, retain: nil, chains: nil)
      records = node[:recs]
      by_column = records.is_a?(ColumnarRecords)
      shape = by_column ? records.shape : leaf_shape(records[0].table)
      measure = leaf_measure(node, records)
      raise 'a leaf holds records of two layouts' if measure.mixed?
      columns = if by_column then records.columns
                elsif shape.cols.empty? then []
                else records.map { |record| record.slots(self, shape) }.transpose
                end
      own = own_values(records, shape, cap, alloc, pages, retain, chains) unless by_column && !records.own_values?
      regions = columns.each_with_index.map do |slots, i|
        if own&.key?(i) then encode_leaf_region(shape.cols[i], records.length, mixed_spans(shape.kinds[i], slots, own[i])).first
        else encode_column(shape, i, slots, measure.column(self, records, i))
        end
      end
      payload = assemble_leaf(node[:keys], shape.fixed_key, regions)
      raise 'emitted leaf differs in size from its measure' unless payload.bytesize == measure.size(self, records)
      payload
    end

    # What parse_pax_leaf reads from the page of this leaf, all of whose values are plain inline.
    def leaf_data(node, cols)
      keys, records = node[:keys], node[:recs]
      shape, measure = records.shape, leaf_measure(node, records)
      regions = records.columns.each_with_index.map do |slots, i|
        width = shape.widths[i]
        case shape.kinds[i]
        when :elided
          at = shape.cols[i][:key_at]
          # The key of a table with one key column is that column.
          whole = shape.fixed_key && keys[0].bytesize == width
          { width: width, bitmap: ZERO * ((keys.length + 7) / 8), elided: true, body: (whole ? keys : keys.map { |key| key.byteslice(at, width) }).join.b }
        when :offsets then { width: width, bitmap: null_bitmap(slots), body: pack_integers(slots, width) }
        when :bits then { width: width, bitmap: null_bitmap(slots), body: slots.map(&:to_i).pack('C*') }
        when :fixed then { width: width, bitmap: null_bitmap(slots), body: fixed_body(slots, width) }
        when :string
          at = 0
          region = { ends: slots.map { |string| string ? at += string.bytesize + 1 : at }, body: string_bodies(slots) }
          next region unless measure.column(self, records, i).saving(slots.length).positive?
          places, strings = dictionary(slots)
          region.merge(codes: places.freeze, entries: strings.map { |string| string ? BARE + string.b : ''.b })
        else
          at = 0
          { ends: slots.map { |span| span ? at += span.bytesize : at }, body: slots.join.b }
        end
      end
      { keys: keys, regions: regions, count: keys.length, schema: cols }
    end

    private

    def check_elided_value(record, col, value)
      body = value.nil? ? nil : fixed_slot(col, value)
      return if body && record.key.byteslice(col[:key_at], body.bytesize) == body
      raise "a key column's value is not recoverable from its key"
    end

    def offset_slot(col, value, width)
      if col[:type] == 'decimal'
        units = value.is_a?(String) && scaled_units(value, fixed_decimal_scale(col))
        return units + SLOT_SHIFT[width] if units && units.bit_length < 8 * width
      elsif value.is_a?(Integer)
        return value + SLOT_SHIFT[width]
      end
      be_uint(fixed_slot(col, value)) - STORED_SHIFT[width]
    end

    # A decimal string that has exactly `scale` fractional digits, in units of 10^-scale.
    def scaled_units(text, scale)
      point = text.index('.')
      return (text.to_i if scale.zero? && text.match?(/\A-?\d+\z/)) unless point
      text.delete('.').to_i if text.length - point - 1 == scale && text.match?(/\A-?\d*\.\d+\z/)
    end

    def region_integers(body, width)
      return body.unpack(width == 2 ? 'n*' : 'N*') unless width == 8
      flip_signs(body.dup).unpack('q>*')
    end

    # Between a signed eight-byte integer and its stored form, which is biased: their sign bits differ. The biased
    # value itself is too large for a native integer.
    def flip_signs(bytes)
      at, length = 0, bytes.bytesize
      while at < length
        bytes.setbyte(at, bytes.getbyte(at) ^ 0x80)
        at += 8
      end
      bytes
    end

    def clear_nulls(slots, bitmap)
      return slots unless bitmap.match?(/[^\0]/n)
      slots.each_index { |slot| slots[slot] = nil if bitmap.getbyte(slot >> 3).anybits?(0x80 >> (slot & 7)) }
    end

    # The spans of a variable-width region without their first `skip` bytes, :own for one whose tag is
    # not `tag`.
    def region_spans(region, tag, skip)
      body, low = region[:body], 0
      region[:ends].map do |finish|
        start, low = low, finish
        next if finish == start
        body.getbyte(start) == tag ? body.byteslice(start + skip, finish - start - skip) : (yield; :own)
      end
    end

    # The stored bytes of the values that are not plain inline: column => record's place => bytes, or
    # nil when there is none.
    def own_values(records, shape, cap, alloc, pages, retain, chains)
      own = nil
      records.each_with_index do |record, place|
        next if record.inline?
        record.forms.each_with_index do |form, i|
          next if form == :inline
          col, value, block = shape.cols[i], record.row[i], record.comps[i]
          bytes = if chains && form != :inline_comp
            chains.place(record, i, value, alloc) do |chain, allocate|
              emit_value(col, value, form, block, cap, allocate, pages, chain: chain)
            end
          else
            emit_value(col, value, form, block, cap, alloc, pages, retain: retain)
          end
          ((own ||= {})[i] ||= {})[place] = bytes
        end
      end
      own
    end

    def mixed_spans(kind, slots, own)
      slots.each_with_index.map do |slot, place|
        if slot == :own then own.fetch(place)
        elsif slot && kind == :string then BARE + slot.b
        else slot
        end
      end
    end

    # The leaf flags, the key directory, the keys, the column directory and the regions (format.md "Leaf
    # node").
    def assemble_leaf(keys, fixed_key, regions)
      prefix = leaf_key_prefix(keys)
      cut = prefix.bytesize
      out = [(fixed_key ? FileFormat::LEAF_FIXED_KEY : 0) | (cut.zero? ? 0 : FileFormat::LEAF_KEY_PREFIX)].pack('C')
      stored = cut.zero? ? keys : keys.map { |key| key.byteslice(cut, key.bytesize) }
      if fixed_key
        length = keys[0].bytesize
        raise "a key's length is not its tree's fixed key length" unless length.positive? && keys.all? { |key| key.bytesize == length }
        raise "a fixed-key leaf's prefix is the whole key" unless cut < length
        out << [length].pack('n')
      end
      out << [cut].pack('n') << prefix unless cut.zero?
      out << span_ends(stored, 0) unless fixed_key
      out << stored.join.b
      start = out.bytesize + 2 * (regions.length + 1)
      starts = regions.map { |region| (start += region.bytesize) - region.bytesize } << start
      raise 'leaf payload exceeds a u16 offset' if start > 0xFFFF
      out << starts.pack('n*')
      regions.each { |region| out << region }
      out
    end

    # The end offset of each span; `extra` is the bytes each present one has beside its string.
    def span_ends(strings, extra)
      at = 0
      strings.map { |string| string ? at += string.bytesize + extra : at }.pack('n*')
    end

    # A region whose values are all plain inline or fixed-width, in the form its measure chose.
    def encode_column(shape, i, slots, measure)
      case shape.kinds[i]
      when :elided then ''.b
      when :offsets then encode_offsets(slots, shape.widths[i], measure)
      when :bits then encode_bits(slots)
      when :fixed then PLAIN + null_bitmap(slots) << fixed_body(slots, shape.widths[i])
      when :string then encode_strings(slots, measure)
      when :packed then encode_leaf_region(shape.cols[i], slots.length, slots).first
      else PLAIN + span_ends(slots, 0) << slots.join
      end
    end

    def fixed_body(slots, width)
      (slots.all? ? slots : slots.map { |slot| slot || ZERO * width }).join.b
    end

    def null_bitmap(slots)
      return ZERO * ((slots.length + 7) / 8) if slots.all?
      [slots.map { |slot| slot ? '0' : '1' }.join].pack('B*')
    end

    def encode_bits(slots)
      return PLAIN + null_bitmap(slots) << (slots[0] || 0) if slots.length == 1
      [FileFormat::REGION_BITS].pack('C') << null_bitmap(slots) << [slots.map { |slot| slot == 1 ? '1' : '0' }.join].pack('B*')
    end

    def encode_offsets(slots, width, measure)
      saving, base, narrow, exceptions = measure.layout(slots.length)
      return PLAIN + null_bitmap(slots) << pack_integers(slots, width) if saving.zero?
      out = [exceptions.zero? ? FileFormat::REGION_OFFSETS : FileFormat::REGION_OFFSETS_EXC].pack('C') << null_bitmap(slots)
      # Without a present value the stored base is zero.
      out << be_bytes(base ? base + STORED_SHIFT[width] : 0, width) << narrow
      reach = (1 << (8 * narrow)) - 1
      if exceptions.positive?
        places = slots.each_index.select { |place| slots[place] && !slots[place].between?(base, base + reach) }
        out << places.length << places.pack('n*') << pack_integers(slots.values_at(*places), width)
        slots = slots.dup
        places.each { |place| slots[place] = nil }
      end
      return out if narrow.zero?
      out << (slots.all? ? slots.map { |slot| slot - base } : slots.map { |slot| slot ? slot - base : 0 }).pack(OFFSET_PACK.fetch(narrow))
    end

    def pack_integers(slots, width)
      return (slots.all? ? slots : slots.map { |slot| slot || 0 }).pack(width == 2 ? 'n*' : 'N*') unless width == 8
      flip_signs((slots.all? ? slots : slots.map { |slot| slot || LOWEST }).pack('q>*'))
    end

    # A dictionary's entries stand in the order of their first use.
    def encode_strings(slots, measure)
      return PLAIN + string_spans(slots) unless measure.saving(slots.length).positive?
      places, strings = dictionary(slots)
      [FileFormat::REGION_DICT, strings.length].pack('Cn') << string_spans(strings) << places.pack('C*')
    end

    # Each slot's place among the distinct strings, and those.
    def dictionary(slots)
      codes = {}
      [slots.map { |slot| codes[slot] ||= codes.length }, codes.keys]
    end

    # The end offsets of the inline strings' spans, then the spans.
    def string_spans(strings)
      span_ends(strings, 1) << string_bodies(strings)
    end

    def string_bodies(strings)
      strings = strings.compact unless strings.all?
      strings.empty? ? ''.b : BARE + strings.join(BARE).b
    end
  end
  FileFormat.include(LeafEncoder)
end
