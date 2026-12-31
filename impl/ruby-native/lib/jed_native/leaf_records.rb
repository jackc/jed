# frozen_string_literal: true

module JedNative
  # The plan of one leaf record: its key, its values in storage form, and how each value is stored.
  # `forms[i]` is :inline, :inline_comp, :external or :external_comp, `comps[i]` the block of a
  # compressed value, and `size` the bytes format.md counts for the record.
  class LeafRecord
    # The forms and blocks of a record whose values are all plain inline, by column count.
    INLINE_FORMS = Array.new(65) { |count| Array.new(count, :inline).freeze }.freeze
    NO_BLOCKS = Array.new(65) { |count| Array.new(count).freeze }.freeze

    def self.inline_forms(count) = INLINE_FORMS[count] || Array.new(count, :inline).freeze
    def self.no_blocks(count) = NO_BLOCKS[count] || Array.new(count).freeze

    attr_reader :key, :row, :table, :forms, :comps, :size, :pointer_tag
    # Column => [record, its column there] of the resident records whose overflow chains this one keeps.
    attr_accessor :carried

    def initialize(key, row, table, forms, comps, size, pointer_tag = 0)
      @key, @row, @table, @forms, @comps, @size, @pointer_tag = key, row, table, forms, comps, size, pointer_tag
      @carried = @slots = @inline = nil
    end

    # Whether every value is plain inline.
    def inline?
      return @inline unless @inline.nil?
      @inline = @forms.equal?(LeafRecord.inline_forms(@forms.length)) || @forms.all?(:inline)
    end

    # Each column's value as its leaf region needs it (LeafEncoder#leaf_slots).
    def slots(codec, shape) = @slots ||= codec.leaf_slots(self, shape)
  end

  # A record read from its page. It keeps the decoded page, not its number, since a commit may give the
  # page to another node. Most edits of its leaf need only its slots, so its row is read when asked for.
  class PagedRecord < LeafRecord
    def initialize(leaf, data, slot, table, size, slots, inline, pointer_tag)
      @leaf, @data, @slot, @table, @size, @slots, @inline, @pointer_tag = leaf, data, slot, table, size, slots, inline, pointer_tag
      @carried = nil
      row unless inline
    end

    def key = @data[:keys][@slot]
    def row = @row ||= @leaf.stored_row(@data[:regions], @slot)
    def inline? = @inline

    def forms
      @forms ||= @inline ? LeafRecord.inline_forms(@leaf.columns.length) : row.map { |value| value.is_a?(StoredValue) ? value.form : :inline }
    end

    def comps
      @comps ||= @inline ? LeafRecord.no_blocks(@leaf.columns.length) : row.map { |value| value.is_a?(StoredValue) ? value.compressed_block : nil }
    end
  end

  # The records of a leaf that was read from its page, held as one array of slots for each column. An
  # edit of a record changes one slot of each, so the other records need no object of their own: `[]`
  # makes one when a caller asks for it. Every record has the layout of `shape`.
  class ColumnarRecords
    include Enumerable

    attr_reader :shape, :columns

    def self.read(leaf, codec, table, data)
      shape = codec.leaf_shape(table)
      keys = data[:keys]
      tag = codec.encrypted? ? Crypto::TAG : 0
      own = false
      columns = codec.region_slots(shape, data[:regions], keys.length) { own = true }
      new(leaf, codec, table, data, shape, tag, (0...keys.length).to_a, columns, own)
    end

    # `places[i]` is a record, or the slot of the page that record i is read from.
    def initialize(leaf, codec, table, data, shape, tag, places, columns, own, weight = nil, sizes = nil)
      @leaf, @codec, @table, @data, @shape, @tag = leaf, codec, table, data, shape, tag
      @places, @columns, @own, @weight, @sizes = places, columns, own, weight, sizes
    end

    # These records as the page that they were written to has them, or nil when its layout is another.
    def written(leaf, table, data)
      shape = @codec.leaf_shape(table)
      ColumnarRecords.new(leaf, @codec, table, data, shape, @tag, (0...length).to_a, @columns, false, weight) if shape.same_layout?(@shape)
    end

    def length = @places.length
    alias size length
    def empty? = @places.empty?
    def first = self[0]
    def last = self[-1]

    def key(index)
      place = @places[index]
      place.is_a?(Integer) ? @data[:keys][place] : place.key
    end

    # Σ record size.
    def weight = @weight ||= @places.length == @data[:keys].length && @places.all?(Integer) ? page_weight : sizes.sum

    # False when every value of every record is plain inline.
    def own_values? = @own

    def [](index, count = nil)
      return slice(index, count) if count
      # The callers ask for the rest of a leaf.
      return slice(index.begin, length) if index.is_a?(Range) && index.end.nil?
      place = @places[index]
      return place unless place.is_a?(Integer)
      slots = @columns.map { |column| column[index] }
      @places[index] = PagedRecord.new(@leaf, @data, place, @table, page_size(place), slots, !@own || !slots.include?(:own), @tag)
    end

    def each
      return enum_for(:each) unless block_given?
      @places.each_index { |index| yield self[index] }
      self
    end

    def initialize_copy(other)
      super
      @places, @columns = @places.dup, @columns.map(&:dup)
    end

    # nil takes the record's place until `compact!`.
    def []=(index, record)
      weight
      @weight += (record ? record.size : 0) - place_size(@places[index])
      @sizes = nil
      @places[index] = record
      @own ||= !record.inline? if record
      slots = record&.slots(@codec, @shape)
      @columns.each_with_index { |column, i| column[index] = slots && slots[i] }
    end

    def insert(index, record)
      @weight = weight + record.size
      @sizes = nil
      @places.insert(index, record)
      @own ||= !record.inline?
      slots = record.slots(@codec, @shape)
      slot = -1
      @columns.each { |column| column.insert(index, slots[slot += 1]) }
      self
    end

    def <<(record) = insert(length, record)

    def pop
      slice!(length - 1, 1).first
    end

    # The records taken out.
    def slice!(start, count)
      taken = part(start, count, nil)
      @weight = weight - taken.weight
      @sizes = nil
      @places.slice!(start, count)
      @columns.each { |column| column.slice!(start, count) }
      taken
    end

    def compact!
      kept = @places.each_index.select { |index| @places[index] }
      @columns.map! { |column| column.values_at(*kept) }
      @places.compact!
      self
    end

    # Two parts of one page join as they are. The records of another page become records of their own.
    def +(other)
      if other.is_a?(ColumnarRecords)
        columns = @columns.zip(other.columns).map { |mine, its| mine + its } if @shape.same_layout?(other.shape)
        return to_a + other.to_a unless columns
        places = @places + (other.page.equal?(@data) ? other.places : other.to_a)
      else
        return to_a + other if other.any? { |record| !@shape.same_layout?(@codec.leaf_shape(record.table)) }
        places, slots = @places + other, other.map { |record| record.slots(@codec, @shape) }
        columns = @columns.each_with_index.map { |column, i| column + slots.map { |record| record[i] } }
      end
      own = @own || (other.is_a?(ColumnarRecords) ? other.own_values? : other.any? { |record| !record.inline? })
      ColumnarRecords.new(@leaf, @codec, @table, @data, @shape, @tag, places, columns, own)
    end

    # Array#+ asks its argument for this.
    alias to_ary to_a

    protected

    attr_reader :places

    def page = @data

    private

    # A split measures many parts of one leaf.
    def slice(start, count) = part(start, count, sizes[start, count])

    def part(start, count, sizes)
      ColumnarRecords.new(@leaf, @codec, @table, @data, @shape, @tag, @places[start, count], @columns.map { |column| column[start, count] }, @own, nil, sizes)
    end

    def sizes = @sizes ||= @places.map { |place| place_size(place) }

    def place_size(place)
      return place.size if place.is_a?(LeafRecord)
      place ? page_size(place) : 0
    end

    def page_size(slot)
      variable_ends.sum(@data[:keys][slot].bytesize + @shape.fixed_bytes) { |ends| ends[slot] - (slot.zero? ? 0 : ends[slot - 1]) }
    end

    def page_weight
      keys = @data[:keys]
      variable_ends.sum((@shape.fixed_key ? keys.length * keys[0].to_s.bytesize : keys.sum(&:bytesize)) + @shape.fixed_bytes * keys.length) { |ends| ends.last || 0 }
    end

    def variable_ends = @variable_ends ||= @shape.variable.map { |column| @data[:regions][column][:ends] }
  end
end
