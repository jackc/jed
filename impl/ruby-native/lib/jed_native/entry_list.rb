# frozen_string_literal: true

module JedNative
  # A resident table's rows, or an index's entries, by key: sorted keys and their rows in short runs.
  # A list never changes. An edit copies the runs it touches and shares the others, so that a write
  # costs the same in a table of any size.
  class EntryList
    include Enumerable

    # An edited run is divided when it grows past this.
    RUN_ENTRIES = 512

    # Parallel arrays: `rows[i]` stands under `keys[i]`.
    class Run
      attr_reader :keys, :rows
      # The typed columns of its rows (column_batch.rb).
      attr_accessor :batch

      def initialize(keys, rows)
        @keys, @rows = keys.freeze, rows.freeze
      end

      def length = @keys.length

      # The position of a row object, or nil.
      def position(row)
        @positions ||= {}.compare_by_identity.tap { |positions| @rows.each_with_index { |stored, index| positions[stored] = index } }
        @positions[row]
      end
    end

    # The list of ascending `keys` and the row of each.
    def self.build(keys, rows)
      runs = keys.each_slice(RUN_ENTRIES).zip(rows.each_slice(RUN_ENTRIES)).map { |slice, stored| Run.new(slice, stored) }
      new(runs, keys.length)
    end

    attr_reader :runs, :length
    alias size length

    def initialize(runs, length)
      @runs, @length = runs.freeze, length
    end

    def empty? = @length.zero?

    def each(&block)
      return enum_for(:each) unless block
      @runs.each { |run| run.keys.zip(run.rows, &block) }
      self
    end

    # Yields each [key, row] with a key in [lower, upper), where nil sets no bound.
    def each_between(lower, upper, reverse: false)
      return enum_for(:each_between, lower, upper, reverse: reverse) unless block_given?
      each_window(lower, upper, reverse) do |run, slot, limit|
        keys, rows = run.keys, run.rows
        if reverse
          yield [keys[limit], rows[limit]] while (limit -= 1) >= slot
        else
          while slot < limit
            yield [keys[slot], rows[slot]]
            slot += 1
          end
        end
      end
    end

    # The rows alone of the same entries.
    def each_row(lower = nil, upper = nil, reverse: false, &block)
      each_window(lower, upper, reverse) do |run, slot, limit|
        rows = run.rows
        rows = rows[slot...limit] unless slot.zero? && limit == rows.length
        reverse ? rows.reverse_each(&block) : rows.each(&block)
      end
    end

    # Yields each run that holds a part of [lower, upper) with the part's first slot and its end.
    def each_run(lower = nil, upper = nil, &) = each_window(lower, upper, false, &)

    # The row stored under a key, or nil.
    def point(key)
      return if @runs.empty? || key > @runs.last.keys.last
      run = @runs.bsearch { |stored| stored.keys.last >= key }
      slot = run.keys.bsearch_index { |stored| stored >= key }
      run.rows[slot] if run.keys[slot] == key
    end

    # The [key, row] at a position, or nil.
    def [](index)
      run, slot = locate(index)
      [run.keys[slot], run.rows[slot]] if run
    end

    def key_at(index)
      run, slot = locate(index)
      run&.keys&.at(slot)
    end

    def row_at(index)
      run, slot = locate(index)
      run&.rows&.at(slot)
    end

    # The key of one of the list's row objects. Rows are asked for in the order of a scan, so the
    # search starts where the last one ended.
    def key_of(row)
      count = @runs.length
      start = @found || 0
      count.times do |step|
        index = (start + step) % count
        slot = @runs[index].position(row) or next
        @found = index
        return @runs[index].keys[slot]
      end
      raise KeyError, 'a row is not in its table'
    end

    # The list after `edits`, [key, row or nil] with ascending keys, each once: a row takes its place
    # under its key and nil removes the key.
    def edit(edits)
      if @runs.empty?
        kept = edits.select(&:last)
        return kept.empty? ? self : EntryList.build(*kept.transpose)
      end
      runs = []
      position = taken = 0
      length = @length
      while position < edits.length
        key = edits[position][0]
        index = @runs.bsearch_index { |run| run.keys.last >= key } || @runs.length - 1
        runs.concat(@runs[taken...index])
        boundary = @runs[index + 1] && @runs[index].keys.last
        stop = boundary ? edits.bsearch_index { |edit| edit[0] > boundary } || edits.length : edits.length
        keys, rows = edited_run(@runs[index], edits, position, stop)
        length += keys.length - @runs[index].length
        divide(runs, keys, rows, growing: boundary.nil? && key > @runs[index].keys.last)
        position, taken = stop, index + 1
      end
      runs.concat(@runs[taken..])
      EntryList.new(runs, length)
    end

    private

    # Yields each run that holds a part of [lower, upper) with the part's first slot and its end.
    def each_window(lower, upper, reverse)
      first = lower ? @runs.bsearch_index { |run| run.keys.last >= lower } || @runs.length : 0
      last = upper ? @runs.bsearch_index { |run| run.keys.last >= upper } || @runs.length - 1 : @runs.length - 1
      index = reverse ? last : first
      while index.between?(first, last)
        run = @runs[index]
        slot = lower && index == first ? run.keys.bsearch_index { |key| key >= lower } : 0
        limit = upper && index == last ? run.keys.bsearch_index { |key| key >= upper } || run.length : run.length
        yield run, slot, limit if slot < limit
        index += reverse ? -1 : 1
      end
    end

    def edited_run(run, edits, position, stop)
      return merged_run(run, edits[position...stop]) if stop - position > 32
      keys, rows = run.keys.dup, run.rows.dup
      while position < stop
        key, row = edits[position]
        slot = keys.bsearch_index { |stored| stored >= key } || keys.length
        if keys[slot] == key
          row ? rows[slot] = row : (keys.delete_at(slot); rows.delete_at(slot))
          keys[slot] = key if row
        elsif row
          keys.insert(slot, key)
          rows.insert(slot, row)
        end
        position += 1
      end
      [keys, rows]
    end

    # As edited_run, in one pass over both.
    def merged_run(run, edits)
      keys, rows = [], []
      from = 0
      edits.each do |key, row|
        slot = run.keys.bsearch_index { |stored| stored >= key } || run.length
        keys.concat(run.keys[from...slot])
        rows.concat(run.rows[from...slot])
        from = run.keys[slot] == key ? slot + 1 : slot
        next unless row
        keys << key
        rows << row
      end
      [keys.concat(run.keys[from..]), rows.concat(run.rows[from..])]
    end

    # Append an edited run to `runs`: in even parts when it is overfull, or in full ones when it grew at
    # the end of the list, as most tables do. A small one joins the run before it.
    def divide(runs, keys, rows, growing:)
      return if keys.empty?
      if keys.length < RUN_ENTRIES / 4 && runs.last && runs.last.length + keys.length <= RUN_ENTRIES
        before = runs.pop
        keys, rows = before.keys + keys, before.rows + rows
      end
      return runs << Run.new(keys, rows) if keys.length <= RUN_ENTRIES
      part = growing ? RUN_ENTRIES : (keys.length / (keys.length * 4 / (RUN_ENTRIES * 3.0)).ceil.to_f).ceil
      keys.each_slice(part).zip(rows.each_slice(part)) { |slice, stored| runs << Run.new(slice, stored) }
    end

    def locate(index)
      index += @length if index.negative?
      return unless index.between?(0, @length - 1)
      ends = (@ends ||= @runs.each_with_object([]) { |run, sums| sums << (sums.last || 0) + run.length })
      slot = ends.bsearch_index { |sum| sum > index }
      [@runs[slot], index - (slot.zero? ? 0 : ends[slot - 1])]
    end
  end

  # The rows of an entry list as a table holds them, in key order.
  class ResidentRows < PageSequence
    attr_reader :entries

    def initialize(entries)
      @entries = entries
      super(entries.length, entries.method(:row_at))
    end

    def each(&block)
      return enum_for(:each) unless block
      @entries.each_row(&block)
      self
    end

    def reverse_each(&block)
      return enum_for(:reverse_each) unless block
      @entries.each_row(reverse: true, &block)
      self
    end

    def to_a = @entries.runs.flat_map(&:rows)

    # Two versions of a table share the runs that no write touched.
    def ==(other)
      return true if equal?(other)
      return to_a == other.to_a unless other.is_a?(ResidentRows)
      return false unless length == other.length
      runs, others = @entries.runs, other.entries.runs
      runs.length == others.length && runs.each_index.all? { |index| runs[index].equal?(others[index]) } || to_a == other.to_a
    end
  end
end
