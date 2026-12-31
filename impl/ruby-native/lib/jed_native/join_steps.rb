# frozen_string_literal: true

module JedNative
  # The steps of a join by column. Each takes a frame of the rows joined so far, finds the rows of its own
  # relation for it, and yields the frames of the rows that its ON clauses accept, in the order the row
  # lanes make them. What the rows owe is added up for the frame and paid at once (cost.md §3 "JOIN").
  module JoinSteps
    # Rows a frame holds before it is handed on, unless one row has more matches.
    FRAME_ROWS = FoldOrder::CHECKPOINT_ROWS

    # What the statement pays with. A frame is paid for before the next one is begun.
    class Purse
      def initialize(engine)
        @engine, @limited = engine, engine.cost_limited?
        @closings = {}
        @short = false
      end

      # Stops at a ceiling that is reached with more work to come.
      def test = (@engine.guard if @limited)

      # Once a frame has owed more than was left, the next one ends the statement.
      def pay(units)
        return if units.zero?
        @engine.guard if @short
        @short = @limited && units > @engine.cost_headroom
        @engine.debit(units)
      end

      # Whether the last frame owed more than was left. The row lanes tell whether anything followed.
      def short? = @short

      # Notes how the last charge of a stage was made: with a test of the ceilings after it, without one, or
      # `:elsewhere`, by a statement that read the relation. Stages are numbered in the order the row lanes
      # run them.
      def close(stage, tested) = (@closings[stage] = tested if @limited)

      # A statement that spent just what it had may answer, unless its last charge was tested. Where that is
      # not known, or the last frame owed more, the row lanes tell.
      def settle
        return unless @limited
        last = @closings[@closings.keys.max]
        JoinFrames.decline if @short || last == :elsewhere && @engine.cost_headroom <= 0
        @engine.guard if last
      end
    end

    # Conditions over a frame, compiled to the slots that pass them.
    class FrameTest
      def initialize(engine, scan, purse)
        @scan, @purse = scan, purse
        @inputs = engine.column_inputs(scan) or JoinFrames.decline
        @absent = @inputs.include?(nil)
      end

      # The slots of the rows that pass, or nil when all of them do.
      def call(frame)
        return if frame.length.zero?
        columns = @scan.layout(false).ordinals.map { |slot| frame.column(slot) }
        dense = !@absent && columns.all?(&:dense)
        values = @scan.layout(dense).ordinals.map { |slot| frame.column(slot).values }
        state, slots = [0, 0, 0], []
        first, last = 0, frame.length
        while first < last
          stop = [first + FRAME_ROWS, last].min
          @purse.test
          @scan.kernel(dense).call(values, first, stop, @inputs, state, nil, slots) or JoinFrames.decline
          @purse.pay(state[ColumnProgram::FILTERING])
          state[ColumnProgram::FILTERING] = 0
          first = stop
        end
        slots unless slots.length == frame.length
      end
    end

    # An ON clause that the lookup has already proved, and what testing it for one row costs.
    class ProvedTest
      def initialize(units, purse)
        @units, @purse = units, purse
      end

      def call(frame)
        @purse.pay(frame.length * @units)
        nil
      end
    end

    class Step
      # How many rows it was asked to match.
      attr_reader :probes
      # `stage` numbers it for the purse.
      attr_accessor :tests, :stage
      # What its rows would take up, if that is accounted for (JoinFootprint::Stage).
      attr_accessor :footprint

      # `range` are the slots of its relation in the input row.
      def initialize(kind, range, purse)
        @range, @purse = range, purse
        @keeps_left = %i[left full].include?(kind)
        @keeps_right = %i[right full].include?(kind)
        @probes = 0
        @tests = []
      end

      # Whether what it looks rows up by proves the equalities of its ON clauses.
      def proves? = false

      # The rows of the relation that nothing matched, once every frame has been joined.
      def unmatched(definitions)
        return unless @keeps_right
        positions = @matched.each_index.reject { |position| @matched[position] }
        positions.each_slice(FRAME_ROWS) { |slice| yield JoinFrames::UnmatchedFrame.new(definitions, @side, slice, @range) }
      end

      private

      # Tests the candidates of rows `from` to `to` of a frame, and yields what is left of them. A left
      # join puts each row that has none beside NULLs.
      def settle(frame, picks, side, positions, from, to)
        candidates, lefts = positions, picks
        joined = JoinFrames::JoinedFrame.new(frame, picks, side, positions, @range)
        @tests.each do |test|
          slots = test.call(joined) or next
          picks = picks ? picks.values_at(*slots) : slots
          positions = positions.values_at(*slots)
          joined = JoinFrames::JoinedFrame.new(frame, picks, side, positions, @range)
        end
        if @keeps_left && picks && !covered?(picks, from, to)
          picks, positions = extended(picks, positions, from, to, side.length)
          joined = JoinFrames::JoinedFrame.new(frame, picks, side, positions, @range, extended: true)
        end
        fresh = matched(positions) if @keeps_right
        @footprint&.take(joined, side, candidates, lefts, (fresh if @footprint.marks?))
        yield joined unless positions.empty?
      end

      # The same for a side found for these rows alone, one of its rows for each pick. Its own conditions
      # come first.
      def settle_found(frame, picks, side, from, to, &block)
        positions = @filter&.call(side)
        picks = picks.values_at(*positions) if positions
        settle(frame, picks, side, positions || (0...picks.length).to_a, from, to, &block)
      end

      # Notes the rows of the relation that `positions` name, and says of each whether it is the first match.
      # The row of NULLs has the place behind the last.
      def matched(positions)
        count = @matched.length
        positions.map { |position| position < count && !@matched[position] && (@matched[position] = true) }
      end

      # Whether every row has a match.
      def covered?(picks, from, to) = picks.length >= to - from && picks.uniq.length == to - from

      def extended(picks, positions, from, to, absent)
        all_picks, all_positions = [], []
        index, count = 0, picks.length
        while from < to
          if index == count || picks[index] != from
            all_picks << from
            all_positions << absent
          else
            while index < count && picks[index] == from
              all_picks << from
              all_positions << positions[index]
              index += 1
            end
          end
          from += 1
        end
        [all_picks, all_positions]
      end
    end

    # How a key column is priced and compared: `width` is the bytes of its encoding, nil for text, whose
    # encoding has two bytes more than the value.
    WIDTHS = { 'i16' => 2, 'i32' => 4, 'i64' => 8, 'date' => 4, 'time' => 8, 'timestamp' => 8, 'timestamptz' => 8, 'boolean' => 1, 'uuid' => 16, 'text' => nil }.freeze
    KeyColumn = Struct.new(:left, :right, :width) do
      # nil when the values of a side do not compare as they are held.
      def self.of(key, definitions)
        return unless WIDTHS.key?(key.type)
        sides = [definitions[key.left], definitions[key.right]]
        integers = Types::INTEGER_BITS.key?(key.type)
        return unless sides.all? { |side| ColumnForms.of(side) && (side[:type] == key.type || integers && Types::INTEGER_BITS.key?(side[:type])) }
        new(key.left, key.right, WIDTHS[key.type])
      end
    end

    # The rows of a relation by their key (cost.md §3 "hash JOIN"). Rows with equal keys are chained from the
    # first, so a single lookup finds them in order.
    class KeyTable
      # `blocks` are those of all its keys, by which it is paid for. `rows` is the position of the first row
      # of each key, and `following` that of the next row with the key of this one, if any key has several.
      attr_reader :side, :keys, :blocks, :rows, :following

      # `slots` are the places of the key columns in the relation.
      def initialize(side, keys, slots)
        @side, @keys = side, keys
        @columns = slots.map { |slot| side.column(slot) }
        @blocks = KeyTable.blocks(@columns, keys)
        values = self.values
        absent = @columns.all?(&:dense) ? nil : absent_rows
        @rows = {}
        index = values.length
        while index.positive?
          index -= 1
          next if absent && absent[index]
          key = values[index]
          if (next_row = @rows[key])
            (@following ||= Array.new(values.length))[index] = next_row
          end
          @rows[key] = index
        end
      end

      # The keys of all rows, in their order.
      def values = KeyTable.values(@columns)

      # The positions of the rows in the table, or nil where all of them are.
      def present
        return if @columns.all?(&:dense)
        absent = absent_rows
        absent.each_index.reject { |index| absent[index] }
      end

      # How many rows it has, and the bytes of the text in their keys.
      def entries
        rows = present
        texts = @columns.each_index.reject { |index| @keys[index].width }.map { |index| rows ? @columns[index].values.values_at(*rows) : @columns[index].values }
        [rows ? rows.length : @side.length, texts.sum { |values| values.sum(&:bytesize) }]
      end

      def self.values(columns)
        return columns[0].values if columns.length == 1
        columns[0].values.zip(*columns.drop(1).map(&:values))
      end

      def self.blocks(columns, keys) = columns.each_with_index.sum { |column, index| column_blocks(column, keys[index]) }

      # A NULL counts as one block.
      def self.column_blocks(column, key)
        values = column.values
        if key.width
          return values.length if key.width <= 4
          blocks = (key.width + 3) / 4
          return values.length * blocks if column.dense
          absent = values.count(nil)
          return (values.length - absent) * blocks + absent
        end
        total = index = 0
        count = values.length
        while index < count
          value = values[index]
          total += value.nil? ? 1 : (value.bytesize + 5) / 4
          index += 1
        end
        total
      end

      private

      # NULL equals nothing, so a row with one in its key is not in the table.
      def absent_rows
        @columns.map { |column| column.values.map(&:nil?) }.transpose.map(&:any?)
      end
    end

    # Looks up the rows of a relation in a hash table.
    class HashStep < Step
      attr_reader :keys

      def initialize(kind, range, purse, table)
        super(kind, range, purse)
        @table, @keys, @side = table, table.keys, table.side
        @matched = Array.new(@side.length, false) if @keeps_right
        @frame_bytes = @keys.sum { |key| 4 + (key.width || 2) }
        @sized = @keys.any? { |key| key.width.nil? }
        purse.pay(table.blocks * CostSchedule::HASH_BUILD)
      end

      def join(frame, &block)
        count = frame.length
        @probes += count
        columns = @keys.map { |key| frame.column(key.left) }
        @purse.pay(KeyTable.blocks(columns, @keys) * CostSchedule::HASH_PROBE)
        values = KeyTable.values(columns)
        return join_many(frame, columns, values, count, &block) if @table.following
        found = @table.rows.values_at(*values)
        @purse.close(@stage, !found.last.nil?)
        picks = nil
        if found.include?(nil)
          picks = present(found)
          found.compact!
        end
        @purse.pay(match_units(columns, picks || (0...count)))
        settle(frame, picks, @side, found, 0, count, &block)
      end

      # The same for all rows of the first relation at once, which `driver` finds by their keys. It looks up
      # the rows of this relation there, since they are few.
      def join_whole(frame, driver)
        @probes += frame.length
        @purse.pay(driver.blocks * CostSchedule::HASH_PROBE)
        rows, following = driver.rows, driver.following
        pairs = []
        @table.values.each_with_index do |key, position|
          row = rows[key]
          while row
            pairs << (row << POSITION_BITS | position)
            row = following && following[row]
          end
        end
        pairs.sort!
        @purse.close(@stage, !pairs.empty? && pairs.last >> POSITION_BITS == frame.length - 1)
        columns = @keys.map { |key| frame.column(key.left) }
        pairs.each_slice(FRAME_ROWS) do |slice|
          picks = slice.map { |pair| pair >> POSITION_BITS }
          @purse.pay(match_units(columns, picks))
          settle(frame, picks, @side, slice.map { |pair| pair & (1 << POSITION_BITS) - 1 }, 0, frame.length) { |joined| yield joined }
        end
      end
      POSITION_BITS = 31

      # Whether that is less work than looking up each of `count` rows here.
      def few?(count) = !@keeps_left && @side.length * 8 <= count

      def proves? = true
      def built? = @side.length.positive?

      private

      # What comparing the whole key with one match costs, for each of `rows`.
      def match_units(columns, rows)
        return rows.size * ((@frame_bytes + 3) / 4) * CostSchedule::HASH_PROBE unless @sized
        total = 0
        texts = columns.each_index.reject { |index| @keys[index].width }.map { |index| columns[index].values }
        rows.each { |row| total += (@frame_bytes + 3 + texts.sum { |values| values[row].bytesize }) / 4 }
        total * CostSchedule::HASH_PROBE
      end

      def present(found)
        picks = []
        index, count = 0, found.length
        while index < count
          picks << index unless found[index].nil?
          index += 1
        end
        picks
      end

      def join_many(frame, columns, values, count, &block)
        table, following = @table.rows, @table.following
        @purse.close(@stage, table.key?(values.last))
        picks, positions = [], []
        row = from = 0
        while row < count
          position = table[values[row]]
          until position.nil?
            picks << row
            positions << position
            position = following[position]
          end
          row += 1
          next if picks.length < FRAME_ROWS && row < count
          @purse.pay(match_units(columns, picks))
          settle(frame, picks, @side, positions, from, row, &block)
          picks, positions = [], []
          from = row
        end
      end
    end

    # Pairs each row with every row of a relation.
    class LoopStep < Step
      def initialize(kind, range, purse, side)
        super(kind, range, purse)
        @side = side
        @matched = Array.new(side.length, false) if @keeps_right
      end

      def join(frame, &block)
        count, width = frame.length, @side.length
        @probes += count
        return settle(frame, [], @side, [], 0, count, &block) if width.zero?
        # So many rows at a time as fill a frame, and at least one.
        rows = [FRAME_ROWS / width, 1].max
        first = 0
        while first < count
          stop = [first + rows, count].min
          @purse.pay((stop - first) * width * CostSchedule::NESTED_PAIR)
          @purse.close(@stage, !@tests.empty?)
          picks = (first...stop).flat_map { |row| Array.new(width, row) }
          settle(frame, picks, @side, all_rows * (stop - first), first, stop, &block)
          first = stop
        end
      end

      private

      def all_rows = @all_rows ||= (0...@side.length).to_a
    end

    # The same where a Hash finds the pairs that an equality accepts (LoopKeys). The other conditions are
    # tested on those.
    class KeyedLoopStep < LoopStep
      def initialize(engine, kind, range, purse, side, keys)
        super(kind, range, purse, side)
        @engine, @keys = engine, keys
      end

      def join(frame, &block)
        count, width = frame.length, @side.length
        @probes += count
        return settle(frame, [], @side, [], 0, count, &block) if width.zero?
        @table ||= @keys.table(@engine, @side)
        left = @keys.keys(@engine, frame)
        @purse.pay(count * width * CostSchedule::NESTED_PAIR + @table.units(left))
        @purse.close(@stage, true)
        rows, following = @table.rows, @table.following
        picks, positions = [], []
        row = from = 0
        while row < count
          key = left.keys[row]
          position = key.nil? ? nil : rows[key]
          until position.nil?
            picks << row
            positions << position
            position = following[position]
          end
          row += 1
          next if picks.length < FRAME_ROWS && row < count
          settle(frame, picks, @side, positions, from, row, &block)
          picks, positions = [], []
          from = row
        end
      end
    end

    # Finds one row of a base table by its integer primary key.
    class PointStep < Step
      # `filter` is the relation's own test, over its own columns.
      def initialize(engine, kind, range, purse, stored, slot, columns, filter)
        super(kind, range, purse)
        @engine, @stored, @slot, @columns, @filter = engine, stored, slot, columns, filter
        @reader = PointReader.new(stored)
        height = stored[:native_primary_metadata][:height]
        @fetch = height + (height > 1 ? CostSchedule::INDEX_FETCH : 0)
      end

      def join(frame, &block)
        count = frame.length
        @probes += count
        batches, slots, picks = [], [], []
        asked, last = @reader.read(frame.column(@slot).values, batches, slots, picks)
        found = JoinFrames::FoundRows.new(batches, slots)
        unless last.nil?
          @purse.pay(asked * @fetch + slots.length + LargeValues.units(@stored, found, 0, @columns))
          @purse.close(@stage, picks.last == last)
        end
        settle_found(frame, picks, found, 0, count, &block)
      end

      def proves? = true
    end

    # Finds rows by integer primary key, starting from the batch that held the last one.
    class PointReader
      def initialize(stored)
        @stored, @rows = stored, stored[:rows]
        @definitions = stored[:columns]
        @ordinal = stored[:native_primary_metadata][:columns].first
        if (bits = Types::INTEGER_BITS[@definitions[@ordinal][:type]])
          @least, @greatest = -(1 << (bits - 1)), (1 << (bits - 1)) - 1
          @bytes = bits / 8
        else
          # Every uuid lies between these.
          @least, @greatest = '', 'g'
        end
        @codec, @batches = stored[:native_primary_codec], {}.compare_by_identity
        @low, @high = @greatest, @least
      end

      # Whether an access asks for one row by a whole primary key that is found here: an integer or a uuid.
      def self.finds?(stored, access)
        return false unless access.point? && access.key_count == 1 && (stored[:rows].is_a?(ResidentRows) || stored[:rows].is_a?(PagedRows)) && !stored[:rows].empty?
        equality = access.equalities.first
        type = equality.type
        equality.sources.length == 1 && equality.ranges.empty? && comparable?(type, type) && stored[:columns][equality.column][:type] == type
      end

      # Whether a value of a type is held against such a key as it is.
      def self.comparable?(type, key) = Types::INTEGER_BITS.key?(key) ? Types::INTEGER_BITS.key?(type) : key == 'uuid' && type == key

      # Adds the batch and slot of each key's row, and the position of the key. Answers how many of the
      # keys a stored one could equal, and the position of the last of them.
      def read(keys, batches, slots, picks)
        asked = index = 0
        last = nil
        count = keys.length
        while index < count
          key = keys[index]
          unless key.nil? || key < @least || key > @greatest
            asked += 1
            last = index
            open(key) if key < @low || key > @high
            if key >= @low && key <= @high && (slot = find(key))
              batches << @batch
              slots << slot
              picks << index
            end
          end
          index += 1
        end
        [asked, last]
      end

      private

      # Integers without a gap are found by subtraction.
      def find(key)
        if @bytes
          slot = key - @low
          return slot if @keys[slot] == key
        end
        slot = KeySearch.from(@keys, key)
        slot if @keys[slot] == key
      end

      # Makes the batch that would hold `key` the current one.
      def open(key)
        @low, @high = @greatest, @least
        holder = holder(key) or return
        @batch = (@batches[holder] ||= batch(holder))
        @keys = JoinFrames.typed(@batch, @ordinal).values
        @low, @high = @keys.first, @keys.last unless @keys.empty?
      end

      def batch(holder)
        @batches.clear if @batches.length >= 1024
        holder.is_a?(EntryList::Run) ? RowBatch.of(holder, @definitions) : LeafBatch.new(@rows, holder)
      end

      def holder(key)
        bytes = @bytes ? @codec.encode_int(@bytes, key) : @codec.uuid_to_bytes(key)
        return @rows.leaf_of(bytes) if @rows.is_a?(PagedRows)
        @stored[:native_primary_entries].run_of(bytes)
      end
    end

    # Finds ranges of a base table's primary key. Rows on the left with equal values share a range.
    class RangeStep < Step
      # The ranges that are kept for the next row with their values.
      RANGES = 1024
      Found = Struct.new(:units, :parts, :length)

      # `slots` are what the ranges depend on. `find` answers the units and the ranges for one left row.
      def initialize(kind, range, purse, stored, slots, filter, &find)
        super(kind, range, purse)
        @stored, @slots, @filter, @find = stored, slots, filter, find
        @left = Array.new(@slots.max.to_i + 1)
        @found = {}
      end

      def join(frame, &block)
        count = frame.length
        @probes += count
        keys = @slots.map { |slot| frame.values(slot) }
        keys = keys.length == 1 ? keys[0] : keys.empty? ? Array.new(count) : keys.transpose
        side, picks = JoinFrames::Side.new, []
        units = from = row = 0
        while row < count
          found = @found[keys[row]] || find(keys[row])
          units += found.units
          @purse.close(@stage, found.length.positive?) if found.units.positive?
          if found.length.positive?
            side.append(found.parts)
            picks.concat(Array.new(found.length, row))
          end
          row += 1
          next if picks.length < FRAME_ROWS && row < count
          @purse.pay(units)
          settle_found(frame, picks, side, from, row, &block)
          side, picks = JoinFrames::Side.new, []
          units, from = 0, row
        end
      end

      private

      def find(key)
        @slots.length == 1 ? @left[@slots[0]] = key : @slots.each_with_index { |slot, index| @left[slot] = key[index] }
        units, ranges = @find.call(@left)
        parts = []
        ColumnSource.new(@stored, ranges).each { |batch, first, last| parts << JoinFrames::ScanFrame.new(batch, first, last - first, nil, 0) if last > first }
        length = parts.sum(&:length)
        @found.clear if @found.length >= RANGES
        @found[key] = Found.new(units + length, parts, length)
      end
    end

    # Finds the rows of a base table by an ordered index, one left row after another.
    class IndexStep < Step
      # What lookups may owe before they are paid for.
      PAID_TOGETHER = 4096

      # `slots` are what the lookup depends on.
      def initialize(engine, kind, range, purse, reader, slots, filter)
        super(kind, range, purse)
        @engine, @reader, @slots, @filter = engine, reader, slots, filter
        @left = Array.new(@slots.max.to_i + 1)
      end

      def join(frame, &block)
        count = frame.length
        @probes += count
        siblings = @slots.map { |slot| frame.values(slot) }
        found, picks = @reader.found, []
        units = from = row = 0
        while row < count
          @slots.each_with_index { |slot, index| @left[slot] = siblings[index][row] }
          first = found.length
          asked = @reader.find(@engine, @left, found) do |same, owed|
            units += owed
            if units > PAID_TOGETHER
              @purse.pay(units)
              units = 0
            end
            same
          end
          @purse.close(@stage, found.length > first) if asked
          first.upto(found.length - 1) { picks << row }
          row += 1
          next if picks.length < FRAME_ROWS && row < count
          @purse.pay(units)
          settle_found(frame, picks, found, from, row, &block)
          found, picks = @reader.found, []
          units, from = 0, row
        end
      end
    end

    # Reads the rows of a relation for each row on its left as the row lanes do, by any access.
    class ProbeStep < Step
      # `read` yields the rows for one left row, each already paid for, and answers whether it paid anything.
      def initialize(engine, kind, range, purse, definitions, slots, filter, &read)
        super(kind, range, purse)
        @definitions, @slots, @filter, @read = definitions, slots, filter, read
      end

      def join(frame, &block)
        count = frame.length
        @probes += count
        siblings = @slots.map { |slot| frame.values(slot) }
        rows, picks = [], []
        left = Array.new(@slots.max.to_i + 1)
        from = 0
        count.times do |row|
          @slots.each_with_index { |slot, index| left[slot] = siblings[index][row] }
          found = @read.call(left) do |one|
            rows << one
            picks << row
          end
          @purse.close(@stage, picks.last == row) if found
          next if rows.length < FRAME_ROWS && row + 1 < count
          hand_on(frame, rows, picks, from, row + 1, &block)
          rows, picks = [], []
          from = row + 1
        end
      end

      private

      def hand_on(frame, rows, picks, from, to, &block)
        side = JoinFrames::Side.new
        side.add(RowBatch.new(@definitions, rows), 0, rows.length, nil)
        settle_found(frame, picks, side, from, to, &block)
      end
    end
  end
end
