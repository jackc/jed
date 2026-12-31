# frozen_string_literal: true

module JedNative
  # What a join by column would hold as rows, under a query-memory limit. The row lanes reserve the rows of
  # each relation, then for each step its hash table and its joined rows, and give each back when the next
  # stage has read it (memory.md §5, §6.2, §6.6). This lane adds the same bytes up by stage as the frames
  # go by, and when the join is complete reserves the most that was held at once.
  class JoinFootprint
    # Types whose values hold nothing beside their slots.
    SIZELESS = %w[i16 i32 i64 boolean date time timestamp timestamptz uuid f32 f64].freeze

    # The bytes of some columns beside their slots, for the rows of a frame.
    class Payload
      # `slots` are the columns read of the frames that are measured.
      def initialize(definitions, slots)
        @kinds = slots.filter_map do |slot|
          type = definitions[slot][:type]
          case ColumnForms.of(definitions[slot])
          when :text, :decimal then [slot, ColumnForms.of(definitions[slot])]
          when nil then [slot, type]
          end
        end
      end

      def none? = @kinds.empty?

      def total(frame) = @kinds.sum { |slot, kind| sizes(frame, slot, kind).sum }

      # `fixed` and the payload of each row, or of those `at` some positions, or `fixed` alone where all rows
      # have the same.
      def each(frame, fixed, at = nil)
        return fixed if none?
        columns = @kinds.map { |slot, kind| sizes(frame, slot, kind, at) }
        return columns[0].map { |size| size + fixed } if columns.length == 1
        columns[0].zip(*columns.drop(1)).map { |sizes| sizes.sum + fixed }
      end

      private

      def sizes(frame, slot, kind, at = nil)
        return at ? frame.sizes(slot, at) : frame.sizes(slot) if kind.is_a?(Symbol)
        (at ? frame.values(slot, at) : frame.values(slot)).map { |value| value.nil? ? 0 : LogicalMemory.payload(value, kind) }
      end
    end

    # A step of the join. The rows it finds for one row on the left are `held` until that row is joined, if it
    # looks them up in the table or if the statement may spill. `mark` is what the note takes up that a row of
    # the relation was matched, where such notes are held till the unmatched rows have followed.
    class Stage
      attr_reader :joined

      def initialize(row, payload, found, found_payload, mark, room)
        @row, @payload, @found, @found_payload, @mark, @room = row, payload, found, found_payload, mark, room
        @joined = @most = @marked = @bound = 0
      end

      # Takes the rows `frame` that the step made of its candidates, the rows `positions` of `side` with
      # their left rows `picks`, both in the order of the left rows. `fresh` says of each row of the frame
      # whether it is the first with its row of the relation, or is nil where nobody asks.
      def take(frame, side, positions, picks, fresh)
        @marked += fresh.count(true) * @mark if fresh
        add(frame)
        return if @found.nil? || positions.empty?
        measure if waits?
        # A step mostly has one side for all of its frames.
        unless side.equal?(@side)
          @side, @sizes = side, @found_payload.each(side, @found)
          @widest = @sizes.is_a?(Array) ? @sizes.max : @sizes
        end
        level = @joined + @marked
        @bound = level + (picks ? positions.length : 1) * @widest
        @last = [level, frame, @sizes, @widest, positions, picks, fresh]
      end

      # The most held at once so far. While the rows joined since the last candidates hold more than all that
      # those could have added, they need no closer look.
      def most
        measure if waits?
        @most
      end

      # What the values of a joined frame hold beside their slots. The last one is asked for again as it leaves.
      def total(frame)
        return @total if frame.equal?(@frame)
        @frame = frame
        @total = @payload.total(frame)
      end

      # Whether it needs to know which rows of the relation are matched for the first time.
      def marks? = @mark.positive?

      # Adds the rows of a frame that hold nothing else while they are made.
      def add(frame)
        @joined += frame.length * @row + total(frame) if frame
        JoinFrames.decline if @joined + @marked > @room
        @most = @joined + @marked if @joined + @marked > @most
      end

      private

      def waits? = @bound > @joined + @marked

      def measure
        @most = [@most, peak(@joined + @marked, *@last)].max
        @bound = 0
      end

      # The most held at the end of a left row: what is joined by then, up to `level` at the last of them, and
      # its own candidates. From the last to the first, till no row before can have been at more than that or
      # than what is `reached` since.
      def peak(reached, level, frame, sizes, widest, positions, picks, fresh)
        index = positions.length
        widest *= index unless picks.nil? || picks.uniq.length == index
        return reached if level + widest <= reached
        rows = @payload.each(frame, @row) if frame
        out = frame ? frame.length : 0
        lefts = frame&.picks
        most = reached
        while index.positive? && level + widest > most
          left = picks ? picks[index - 1] : index - 1
          while out.positive? && (lefts ? lefts[out - 1] : out - 1) > left
            out -= 1
            level -= rows.is_a?(Array) ? rows[out] : rows
            level -= @mark if fresh && fresh[out]
          end
          held = 0
          while index.positive? && (picks ? picks[index - 1] : index - 1) == left
            index -= 1
            held += sizes.is_a?(Array) ? sizes[positions[index]] : sizes
          end
          most = level + held if level + held > most
        end
        most
      end
    end

    # `hashed` says of each step whether it builds a table, and `keeps_right` whether rows of its relation that
    # nothing matched follow the others. `account` is that of the statement, and `budget`
    # what one owner may hold before it moves to scratch, or nil where none does. An `untested` join leaves its
    # WHERE, and the copy which that makes, to the row lanes.
    def initialize(engine, plan, definitions, hashed, keeps_right, account, budget, untested: false)
      @plan, @definitions, @hashed, @keeps_right, @untested = plan, definitions, hashed, keeps_right, untested
      @order = plan.physical.relation_order || plan.relations.each_index.to_a
      @wide = !plan.physical.relation_order.nil? || !budget.nil?
      @touched = plan.relations.each_index.map { |index| engine.flagged_columns(plan.touched[index]) }
      @payloads = {}
      open(account, budget)
    end

    attr_reader :plan, :stages, :kept
    # The slots of texts and decimals of which each group keeps one.
    attr_writer :watched

    # The same for another run of the join, which shares what only depends on the plan.
    def again(account, budget) = dup.open(account, budget)

    def open(account, budget)
      @account, @budget = account, budget
      @scanned = @plan.relations.each_index.to_h { |index| [index, 0] }
      @tables = Array.new(@order.length - 1, 0)
      @driver = @kept = @left = 0
      @watched, @widest = [], nil
      self
    end
    protected :open

    # Begins the account of the join beside the `inputs` that are held already.
    def begin(inputs)
      @room = @account.limit - @account.used
      @computed = inputs.reject { |_, input| input.is_a?(JoinColumns::ReadInput) }
      @computed.each { |index, input| @scanned[index] = input.reserved }
      @stages = @hashed.each_with_index.map { |keys, step| Stage.new(*(@payloads[step] ||= stage(step + 1, keys)), @room) }
    end

    # Gives back the inputs once all that the join held has found room, before its rows are held.
    def close = @computed.each_value(&:close)

    # The bytes of a frame that a scan of relation `index` leaves, whose own columns start at `offset`.
    def scanned_bytes(index, frame, offset) = row_bytes(index, frame.length, payload(index, offset).total(frame))

    # The bytes of `count` rows of relation `index` whose values hold `payload` beside their slots.
    def row_bytes(index, count, payload) = count * row(@plan.relations[index].width) + payload

    # What the values of a scan's parts hold beside their slots.
    def payload_of(index, parts) = parts.sum { |part| payload(index, 0).total(JoinFrames::ScanFrame.new(*part, 0)) }

    # The rows of a relation, by a frame of them.
    def scan(index, frame, offset) = scanned(index, frame.length, payload(index, offset).total(frame))

    def scanned(index, count, payload)
      @scanned[index] += row_bytes(index, count, payload) unless @computed.key?(index)
      @driver += count * row(width(index)) + payload if index == @order[0]
      JoinFrames.decline if @scanned[index] > @room
    end

    # The entries of a hash step: a key each, and in a statement that may spill the row as well.
    def table(step, table)
      count, text = table.entries
      bytes = count * (MemorySchedule::ENTRY + table.keys.length * MemorySchedule::VALUE) + text
      if @budget
        relation = @plan.relations[@order[step + 1]]
        present = table.present
        encoded = table.keys.sum { |key| 4 + (key.width || 2) }
        bytes = count * (MemorySchedule::ENTRY + row(2) + encoded + relation.width * MemorySchedule::VALUE) + text
        measured = payload(@order[step + 1], 0)
        unless measured.none?
          sizes = measured.each(table.side, 0)
          bytes += present ? present.sum { |position| sizes[position] } : sizes.sum
        end
      end
      @tables[step] = bytes
    end

    # The rows that leave the join, after the WHERE that is left.
    def leave(frame)
      @left += frame.length
      @widest = @watched.zip(@widest || @watched.map { 0 }).map { |slot, widest| [widest, *frame.sizes(slot).max].max } unless @watched.empty?
      @kept += frame.length * row(@plan.input_width) + @stages.last.total(frame)
    end

    # The most that one row held in the watched slots, each by itself.
    def widest = @widest.to_a.sum

    # What each of the rows `at` some positions of a frame that leaves takes up.
    def sizes(frame, at)
      sizes = whole.each(frame, row(@plan.input_width), at)
      sizes.is_a?(Array) ? sizes : Array.new(at.length, sizes)
    end

    # Reserves what the join holds till the last row is joined, and keeps the joined rows held. Answers their owner.
    def finish_join(engine)
      most = peak
      @finished = @stages.last.joined
      owner = engine.query_memory_owner
      engine.query_memory_add(owner, most)
      engine.query_memory_release(owner, most - @finished)
      owner
    end

    # What a subquery holds since then has taken from the room.
    def refresh = @room = @account.limit - @account.used

    # The most held at once. The lane declines where that does not fit, for the row lanes to end the
    # statement or to use scratch.
    def peak
      return finished_peak if @finished
      JoinFrames.decline if @budget && [*@scanned.values, @driver, *@tables, *@stages.map(&:most), @kept].max > @budget
      level = most = 0
      reserve = lambda do |bytes|
        level += bytes
        most = level if level > most
      end
      held = @scanned.dup
      @plan.relations.each_index { |index| reserve.call(held[index]) unless @computed.key?(index) }
      left = @driver
      if @budget || @plan.relations.length > 2 && (@wide || !@plan.relations[@order[0]].offset.zero?) then reserve.call(@driver)
      else left, held[@order[0]] = held[@order[0]], 0
      end
      release = lambda do |index|
        level -= held[index]
        held[index] = 0
      end
      release.call(@order[0]) if @budget
      @stages.each_with_index do |stage, step|
        reserve.call(@tables[step])
        release.call(@order[step + 1]) if @budget && @hashed[step] && !stage.marks?
        most = [most, level + stage.most].max
        level += stage.joined - left - @tables[step]
        release.call(@order[step + 1]) if @budget
        left = stage.joined
      end
      # A spool is copied by the stage of the WHERE.
      most = [most, level + @kept].max if @budget && !@untested
      JoinFrames.decline if most > @room
      most
    end

    # The most held at once where the joined rows, each with `keys` computed keys, are grouped to `rows`.
    # Within `budget` that takes the `states` of the groups and the rows of their `entries` as well. States that
    # may have `shrunk` by so much must not have mattered.
    def fold_peak(rows, keys, states, entries, shrunk)
      # The inputs that were held before are given back when the join has ended.
      most, level = peak, @kept - @computed.each_key.sum { |index| @scanned[index] }
      output = rows.sum { |row| LogicalMemory.row_bytes(row) }
      computed = @left * keys * MemorySchedule::VALUE
      if @budget
        # Values that shrink may have been larger before.
        JoinFrames.decline if [@kept + computed, states + shrunk + rows.length * SLACK, entries, output].max > @budget
        most = [most, level + @kept + computed].max unless keys.zero?
        level += states + entries
      end
      most = [most, level + computed + output].max
      JoinFrames.decline if @budget && shrunk.positive? && level + computed + shrunk > most
      JoinFrames.decline if most > @room
      most
    end
    SLACK = 256

    private

    # The same from where the join was finished.
    def finished_peak
      JoinFrames.decline if @budget && @kept > @budget
      most = @finished + (@budget ? @kept : 0)
      JoinFrames.decline if most > @room
      most
    end

    def row(width) = MemorySchedule::ROW + width * MemorySchedule::VALUE

    # How wide a joined row is once relation `index` is in it.
    def width(index)
      relation = @plan.relations[index]
      @wide ? @plan.input_width : relation.offset + relation.width
    end

    def payload(index, offset)
      relation = @plan.relations[index]
      @payloads[[index, offset]] ||= begin
        slots = @touched[index]
        definitions = @definitions[relation.range]
        Payload.new(Array.new(offset) + definitions, slots.map { |slot| slot + offset })
      end
    end

    def whole = @payloads[:whole] ||= Payload.new(@definitions, slots(@order))

    def slots(relations) = relations.flat_map { |index| @touched[index].map { |slot| slot + @plan.relations[index].offset } }

    # What a stage is made from.
    def stage(step, hashed)
      index = @order[step]
      relation = @plan.relations[index]
      found = row(relation.width) if @plan.physical.probes[index] || @budget && hashed
      mark = @budget && @keeps_right[step - 1] ? MemorySchedule::ENTRY + LogicalMemory.value_bytes(0) : 0
      [row(width(index)), Payload.new(@definitions, slots(@order.first(step + 1))), found, payload(index, 0), mark]
    end
  end
end
