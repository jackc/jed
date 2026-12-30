# frozen_string_literal: true

module JedNative
  # What a leaf's size depends on in its table: each column's region form and the terms of the
  # overhead formula (format.md "Leaf node", "Fan-out").
  class LeafShape
    attr_reader :cols, :fixed_key, :kinds, :widths, :layout

    # `kinds[i]` is :elided, :bits, :offsets, :fixed (fixed-width), :string, :packed or :plain
    # (variable); `widths[i]` a fixed-width column's slot width, or a :packed column's element width.
    def initialize(cols, fixed_key, kinds, widths)
      @cols, @fixed_key, @kinds, @widths = cols, fixed_key, kinds.freeze, widths.freeze
      @layout = [fixed_key, @kinds, @widths].freeze
      @fixed = kinds.count { |kind| %i[bits offsets fixed].include?(kind) }
      @variable = kinds.each_index.select { |i| %i[string packed plain].include?(kinds[i]) }.freeze
      @base = 1 + (fixed_key ? 2 : 0) + 2 * (kinds.size + 1) + @fixed + @variable.size
      @per_record = (fixed_key ? 0 : 2) + 2 * @variable.size
      @bits = kinds.count(:bits)
      @tracked = kinds.each_index.select { |i| %i[offsets string packed].include?(kinds[i]) }.freeze
      # What the fixed-width columns take of each record.
      @fixed_bytes = kinds.each_index.sum { |i| kinds[i] == :elided ? 0 : fixed_width(i) || 0 }
      freeze
    end

    attr_reader :tracked, :fixed_bytes, :variable

    def fixed_width(index) = %i[string packed plain].include?(@kinds[index]) ? nil : @widths[index]
    def same_layout?(other) = equal?(other) || @layout == other.layout

    # The payload beyond Σ record size, before the savings that depend on content (format.md
    # leafOverhead). The bool regions' saving depends only on N, so it is taken here.
    def overhead(count)
      bitmap = (count + 7) / 8
      @base + @per_record * count + @fixed * bitmap - @bits * (count - bitmap)
    end
  end

  # One offsets column's present slots, as ascending integers.
  class OffsetsMeasure
    NARROWER = [0, 1, 2, 4].freeze

    def initialize(width, slots)
      @width = width
      @sorted = slots.compact.sort!
    end

    def add(value)
      return unless value
      @layout = nil
      LeafMeasure.insert(@sorted, value)
    end

    def remove(value)
      return unless value
      @layout = nil
      LeafMeasure.delete(@sorted, value)
    end

    def saving(count) = layout(count)[0]

    # As FileFormat#offsets_plan: [saving, base, offset width, how many values are stored whole].
    def layout(count)
      return @layout if @layout && @count == count
      @count = count
      @layout = plan(count)
    end

    private

    def plan(count)
      sorted, w = @sorted, @width
      return [[count * w - (w + 1), 0].max, nil, 0, 0] if sorted.empty?
      base = sorted[0]
      bw = [LeafMeasure.offset_width(sorted[-1] - base), w].min
      saving = bw < w ? [count * (w - bw) - (w + 1), 0].max : 0
      whole = 0
      unless bw.zero?
        kind_one = bw
        NARROWER.each do |narrow|
          break if narrow >= kind_one
          fewest, below = fewest_exceptions((1 << (8 * narrow)) - 1)
          next unless fewest
          saved = count * (w - narrow) - (fewest + 1) * (w + 2)
          saving, base, bw, whole = saved, sorted[below], narrow, fewest if saved > saving
        end
      end
      [saving, base, bw, whole]
    end

    # The fewest values that no range of `reach` over a present value covers, and the place of the
    # lowest value that leaves so few. nil when more than a region may store whole.
    def fewest_exceptions(reach)
      sorted, m, limit = @sorted, @sorted.length, FileFormat::PFOR_MAX_EXC
      fewest = best = nil
      below = 0
      while below <= limit && below < m && (fewest.nil? || below < fewest)
        top = sorted[below] + reach
        # Most ranges leave more than the limit, or than the best so far.
        most = fewest ? fewest - 1 : limit
        highest = m - 1 - (most - below)
        if highest.negative? || sorted[highest] <= top
          above = 0
          above += 1 while sorted[m - 1 - above] > top
          fewest, best = below + above, below
        end
        below += 1
      end
      [fewest, best]
    end
  end

  # One string column's dictionary: the distinct plain values with their use counts, how many entries
  # are never shared (:own), and the bytes of the spans that repeat an entry (a value and its tag).
  class DictionaryMeasure
    def initialize(slots)
      @uses = slots.tally
      @nulls = @uses.delete(nil) || 0
      @own = @uses.delete(:own) || 0
      @repeated = 0
      @uses.each { |string, uses| @repeated += (uses - 1) * (1 + string.bytesize) if uses > 1 }
      @uses.default = 0
    end

    def add(fact)
      if fact.nil? then @nulls += 1
      elsif fact == :own then @own += 1
      else
        uses = @uses[fact]
        @repeated += 1 + fact.bytesize if uses.positive?
        @uses[fact] = uses + 1
      end
    end

    def remove(fact)
      if fact.nil? then @nulls -= 1
      elsif fact == :own then @own -= 1
      else
        uses = @uses[fact]
        if uses > 1
          @repeated -= 1 + fact.bytesize
          @uses[fact] = uses - 1
        else
          @uses.delete(fact)
        end
      end
    end

    def saving(count)
      entries = @uses.size + @own + (@nulls.positive? ? 1 : 0)
      return 0 if entries > 256

      [count - 2 - 2 * entries + @repeated, 0].max
    end
  end

  # One integer-array column: the counts and bounds that size its packed form.
  class PackedMeasure
    def initialize(width, slots)
      @width = width
      @unpackable = @empty = @arrays = @elements = 0
      @lows, @highs = [], []
      slots.each { |slot| add(slot) }
    end

    def add(slot) = adjust(fact(slot), 1)
    def remove(slot) = adjust(fact(slot), -1)

    def saving(count)
      return 0 if @unpackable.positive?

      bits = @arrays.zero? ? 0 : (@highs[-1] - @lows[0]).bit_length
      plain = 2 * count + 3 * @empty + 11 * @arrays + @elements * @width
      typed = count + @width + 1 + (@elements * bits + 7) / 8
      [plain - typed, 0].max
    end

    private

    # An integer array's span as [elements, least, greatest], :empty, or :unpackable, by the admission
    # rule of FileFormat#packed_plan.
    def fact(span)
      return span && :unpackable unless span.is_a?(String)
      return :empty if span == "\x00\x00\x00".b
      return :unpackable unless span.bytesize >= 11 && span.getbyte(0).zero? && span.getbyte(1) == 1 && span.getbyte(2).zero?

      count, lower = span.unpack('NN', offset: 3)
      return :unpackable unless count.between?(1, 254) && lower == 1 && span.bytesize == 11 + count * @width

      elements = span.unpack({ 2 => 'n*', 4 => 'N*', 8 => 'Q>*' }.fetch(@width), offset: 11)
      [count, *elements.minmax]
    end

    def adjust(fact, step)
      case fact
      when nil then nil
      when :unpackable then @unpackable += step
      when :empty then @empty += step
      else
        elements, low, high = fact
        @arrays += step
        @elements += step * elements
        if step.positive?
          LeafMeasure.insert(@lows, low)
          LeafMeasure.insert(@highs, high)
        else
          LeafMeasure.delete(@lows, low)
          LeafMeasure.delete(@highs, high)
        end
      end
    end
  end

  # The exact payload size of one leaf, kept up to date as records enter and leave it. The record
  # byte sum is always held. The per-column facts are built only when the size without their savings
  # does not already decide a question, and then follow every later edit.
  #
  # A measure is mutable and belongs to one node: an edit moves it from the old leaf to the new one
  # (PersistentTrees#take_measure), and a node without one gets a fresh measure when asked.
  class LeafMeasure
    def self.insert(sorted, value)
      if sorted.empty? || sorted[-1] <= value
        sorted << value
      else
        sorted.insert(sorted.bsearch_index { |item| item >= value }, value)
      end
    end

    def self.delete(sorted, value) = sorted.delete_at(sorted.bsearch_index { |item| item >= value })

    def self.offset_width(span)
      if span.zero? then 0
      elsif span < 0x100 then 1
      elsif span < 0x1_0000 then 2
      elsif span < 0x1_0000_0000 then 4
      else 8
      end
    end

    def initialize(codec, records)
      if records.is_a?(ColumnarRecords)
        @weight, @shape = records.weight, records.shape
        return
      end
      table = nil
      @weight = 0
      records.each do |record|
        @weight += record.size
        next if record.table.equal?(table)

        table = record.table
        shape = codec.leaf_shape(table)
        @shape ||= shape
        @mixed = true unless @shape.same_layout?(shape)
      end
    end

    # A leaf holds two layouts at once only while a schema change rewrites its records one by one. Its
    # size is then measured in full.
    def mixed? = @mixed

    # Record the edit; false when the new record's layout differs, and the measure is then void.
    def replace(codec, before, after)
      return false if @mixed

      if after
        shape = codec.leaf_shape(after.table)
        return false unless @shape.same_layout?(shape)

        @shape = shape
      end
      @weight += (after ? after.size : 0) - (before ? before.size : 0)
      if @columns
        old = before&.slots(codec, @shape)
        new = after&.slots(codec, @shape)
        @columns.each do |i, column|
          next if old && new && old[i] == new[i]
          column.remove(old[i]) if old
          column.add(new[i]) if new
        end
      end
      true
    end

    def fits?(codec, records, capacity)
      return codec.full_leaf_size(records) <= capacity if @mixed

      plain = @weight + @shape.overhead(records.length)
      return true if plain <= capacity

      plain -= prefix_saving(records)
      plain <= capacity || !@shape.tracked.empty? && plain - column_saving(codec, records) <= capacity
    end

    def size(codec, records)
      return codec.full_leaf_size(records) if @mixed

      @weight + @shape.overhead(records.length) - prefix_saving(records) - column_saving(codec, records)
    end

    # One tracked column's measure, nil for any other column.
    def column(codec, records, index)
      return unless @shape.tracked.include?(index)
      (@columns ||= build_columns(codec, records))[index]
    end

    private

    # The records of a leaf ascend by key, so its first and last key bound the shared prefix.
    def prefix_saving(records)
      count = records.length
      return 0 if count < 2

      low, high = records.is_a?(ColumnarRecords) ? [records.key(0), records.key(-1)] : [records[0].key, records[-1].key]
      limit = [low.bytesize, high.bytesize, 0xFFFF].min
      length = 0
      length += 1 while length < limit && low.getbyte(length) == high.getbyte(length)
      [count * length - length - 2, 0].max
    end

    def column_saving(codec, records)
      return 0 if @shape.tracked.empty?

      @columns ||= build_columns(codec, records)
      count = records.length
      @columns.sum { |_, column| column.saving(count) }
    end

    # Each tracked column's measure, by column.
    def build_columns(codec, records)
      rows = records.map { |record| record.slots(codec, @shape) } unless records.is_a?(ColumnarRecords)
      @shape.tracked.to_h do |column|
        slots = rows ? rows.map { |row| row[column] } : records.columns[column]
        measure = case @shape.kinds[column]
                  when :offsets then OffsetsMeasure.new(@shape.widths[column], slots)
                  when :string then DictionaryMeasure.new(slots)
                  else PackedMeasure.new(@shape.widths[column], slots)
                  end
        [column, measure]
      end
    end
  end

  # The codec's side of leaf sizing: a table's shape, and a node's measure.
  module LeafSizing
    # The records and pages of an index tree carry its column list, by identity: a table may have no
    # columns either, and a GIN tree's separators are cut from its run keys (gin.md §4.5). Array.new:
    # Ruby shares one object between `[].freeze` literals.
    INDEX_TABLE = { columns: Array.new.freeze }.freeze
    GIN_TABLE = { columns: Array.new.freeze }.freeze
    INDEX_SHAPE = LeafShape.new([].freeze, false, [], [])
    LEAF_SHAPES = 64

    def index_leaf_columns(kind) = (kind == 'gin' ? GIN_TABLE : INDEX_TABLE)[:columns]

    def index_columns?(columns) = columns.equal?(INDEX_TABLE[:columns]) || columns.equal?(GIN_TABLE[:columns])

    EMPTY_LIST = [].freeze
    def index_record(key, gin = false)
      LeafRecord.new(key, EMPTY_LIST, gin ? GIN_TABLE : INDEX_TABLE, EMPTY_LIST, EMPTY_LIST, key.bytesize)
    end

    # The separator a leaf's first record copies up.
    def leaf_separator(key, record) = record.table.equal?(GIN_TABLE) ? gin_separator(key) : key.dup

    # A table's shape, cached by the identity of what defines it.
    def leaf_shape(table)
      columns = table[:columns]
      return INDEX_SHAPE if index_columns?(columns)

      registry = HostRegistry.current
      entry = @leaf_shapes[columns]
      if entry && entry[0].equal?(registry) && entry[1].equal?(table[:constraints]) &&
         entry[2] == table[:pk_order] && entry[3] == table[:pk]
        return entry[4]
      end
      @leaf_shapes.clear if @leaf_shapes.size >= LEAF_SHAPES
      cols = leaf_table_cols(table)
      kinds, widths = cols.empty? ? [[], []] : cols.map { |col| leaf_column_kind(col) }.transpose
      shape = LeafShape.new(cols, tree_fixed_key?(table), kinds, widths)
      @leaf_shapes[columns] = [registry, table[:constraints], table[:pk_order], table[:pk], shape]
      shape
    end

    def leaf_column_kind(col)
      width = fixed_width(col)
      if col[:key_at] then [:elided, width]
      elsif bits_col?(col) then [:bits, width]
      elsif width then [offset_col?(col) ? :offsets : :fixed, width]
      elsif string_col?(col) then [:string, nil]
      elsif (element = packed_width(col)) then [:packed, element]
      else [:plain, nil]
      end
    end

    # The payload size of a leaf holding these record plans.
    def recs_payload_size(records) = records.empty? ? 3 : LeafMeasure.new(self, records).size(self, records)

    # The size of the first `m` of these records, and of the others, for the search of a split point. It
    # asks for some of them more than once.
    def part_sizes(records)
      left, right = {}, {}
      [->(m) { left[m] ||= recs_payload_size(records[0, m]) }, ->(m) { right[m] ||= recs_payload_size(records[m..]) }]
    end

    def leaf_size(node)
      records = node[:recs]
      records.empty? ? 3 : leaf_measure(node, records).size(self, records)
    end

    def leaf_fits?(node, capacity)
      records = node[:recs]
      records.empty? || leaf_measure(node, records).fits?(self, records, capacity)
    end

    def leaf_measure(node, records)
      node[:measure] || begin
        measure = LeafMeasure.new(self, records)
        node[:measure] = measure if node.is_a?(Hash)
        measure
      end
    end
  end
  FileFormat.include(LeafSizing)
end
