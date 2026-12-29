# frozen_string_literal: true

require_relative 'tree_writer'

module JedNative
  # GIN posting runs (spec/design/gin.md §4.5). A term's ascending storage keys are cut into runs, each
  # one record key: term ‖ last key ‖ body ‖ u16 trailer. The trailer's high bit selects the gap codec.
  module GinRuns
    GIN_RUN_MAX_BYTES = 64
    GIN_GAP_FLAG = 0x8000

    # The least byte string after every string that starts with `term`, or nil.
    def self.successor(term)
      length = term.bytesize
      length -= 1 while length.positive? && term.getbyte(length - 1) == 0xFF
      return nil if length.zero?
      term.byteslice(0, length - 1) << (term.getbyte(length - 1) + 1)
    end

    def gin_corrupt = Error.new('XX001', 'a GIN posting run is malformed')

    # [end of term ‖ last, whether the body holds gaps]. A nonempty body always belongs to a bounded run,
    # and a gap body encodes at least one gap.
    def gin_run_header(run)
      length = run.bytesize
      raise gin_corrupt if length < 3
      trailer = run.unpack1('n', offset: length - 2)
      gaps = trailer.anybits?(GIN_GAP_FLAG)
      size = trailer & ~GIN_GAP_FLAG
      finish = length - 2 - size
      raise gin_corrupt if size.zero? ? gaps : finish <= 0 || length > GIN_RUN_MAX_BYTES
      [finish, gaps]
    end

    def gin_gaps?(keys) = keys.length > 1 && keys.all? { |key| key.bytesize == 8 }

    # A run's storage keys, ascending.
    def gin_decode_run(term, run) = gin_decode_postings(term.bytesize, run)

    def gin_decode_postings(term_length, run)
      finish, gaps = gin_run_header(run)
      raise gin_corrupt if finish <= term_length
      last = run.byteslice(term_length, finish - term_length)
      position, limit = finish, run.bytesize - 2
      if gaps
        raise gin_corrupt unless last.bytesize == 8
        words = [last.unpack1('Q>')]
        while position < limit
          gap, position = gin_read_gap(run, position, limit)
          raise gin_corrupt if gap > words.last
          words << words.last - gap
        end
        return words.reverse!.map { |word| [word].pack('Q>') }
      end
      keys = []
      previous = last
      while position < limit
        # Both lengths in a bounded run are single-byte varints.
        raise gin_corrupt if limit - position < 2
        shared, suffix = run.getbyte(position), run.getbyte(position + 1)
        position += 2
        raise gin_corrupt if shared > previous.bytesize || suffix > limit - position || (shared + suffix).zero?
        raise gin_corrupt if suffix.positive? && shared < previous.bytesize && previous.getbyte(shared) == run.getbyte(position)
        key = previous.byteslice(0, shared) << run.byteslice(position, suffix)
        position += suffix
        raise gin_corrupt if keys.any? && previous >= key
        keys << key
        previous = key
      end
      raise gin_corrupt if keys.any? && previous >= last
      keys << last
      raise gin_corrupt if gin_gaps?(keys)
      keys
    end

    # A gap is a positive u64 in its shortest encoding.
    def gin_read_gap(run, position, limit)
      value = shift = 0
      loop do
        raise gin_corrupt if position >= limit
        byte = run.getbyte(position)
        position += 1
        value |= (byte & 0x7F) << shift
        if byte < 0x80
          raise gin_corrupt if byte.zero? || value > 0xFFFF_FFFF_FFFF_FFFF
          return [value, position]
        end
        shift += 7
        raise gin_corrupt if shift > 63
      end
    end

    # A run's posting count, for a reader that does not know where its nonempty term ends.
    def gin_run_postings(run)
      finish, gaps = gin_run_header(run)
      raise gin_corrupt if finish < 2 || gaps && finish < 9
      return gin_decode_postings(finish - 8, run).length if gaps
      position, limit, count = finish, run.bytesize - 2, 1
      while position < limit
        raise gin_corrupt if limit - position < 2
        shared, suffix = run.getbyte(position), run.getbyte(position + 1)
        position += 2 + suffix
        raise gin_corrupt if shared >= 128 || position > limit || (shared + suffix).zero?
        count += 1
      end
      count
    end

    def gin_shared_prefix(a, b)
      limit = [a.bytesize, b.bytesize].min
      shared = 0
      shared += 1 while shared < limit && a.getbyte(shared) == b.getbyte(shared)
      shared
    end

    def gin_encode_run(term, keys)
      last = keys.last
      body = +''.b
      flag = 0
      if gin_gaps?(keys)
        flag = GIN_GAP_FLAG
        words = keys.map { |key| key.unpack1('Q>') }
        (words.length - 1).downto(1) { |i| body << write_uvarint(words[i] - words[i - 1]) }
      else
        previous = last
        keys[0...-1].each do |key|
          shared = gin_shared_prefix(previous, key)
          body << write_uvarint(shared) << write_uvarint(key.bytesize - shared) << key.byteslice(shared..)
          previous = key
        end
      end
      # A trial over the run limit is never stored, so its length may leave the trailer's range.
      ((+''.b) << term << last << body << [flag | body.bytesize & 0x7FFF].pack('n')).b
    end

    # How many of the leading `keys` one run holds: at least the `held` a stored run already has, and at
    # least one (a lone key may exceed the limit).
    def gin_run_prefix(term, keys, held = 0)
      count = [held, 1].max
      front = 0
      gaps = 0
      wide = keys[0].bytesize == 8
      first = keys[0]
      (1...count).each do |i|
        front += 2 + keys[i].bytesize - gin_shared_prefix(keys[i - 1], keys[i])
        wide &&= keys[i].bytesize == 8
        gaps += gin_gap_size(keys[i - 1], keys[i]) if wide
      end
      while count < keys.length
        key = keys[count]
        break if term.bytesize + key.bytesize + 2 > GIN_RUN_MAX_BYTES || first.bytesize > GIN_RUN_MAX_BYTES
        both = wide && key.bytesize == 8
        body = if both
          gaps + gin_gap_size(keys[count - 1], key)
        else
          2 + first.bytesize - gin_shared_prefix(key, first) + front
        end
        break if term.bytesize + key.bytesize + body + 2 > GIN_RUN_MAX_BYTES
        front += 2 + key.bytesize - gin_shared_prefix(keys[count - 1], key)
        gaps = body if both
        wide = both
        count += 1
      end
      count
    end

    def gin_gap_size(a, b) = (((b.unpack1('Q>') - a.unpack1('Q>')).bit_length + 6) / 7)

    # A from-scratch build packs a term's ascending keys greedily.
    def gin_pack_runs(term, keys)
      runs = []
      until keys.empty?
        count = gin_run_prefix(term, keys)
        runs << gin_encode_run(term, keys.first(count))
        keys = keys.drop(count)
      end
      runs
    end

    # The runs of an edited run's keys: halves until each fits or holds one key.
    def gin_split_runs(term, keys)
      run = gin_encode_run(term, keys)
      return [run] if keys.length == 1 || run.bytesize <= GIN_RUN_MAX_BYTES
      middle = (keys.length + 1) / 2
      gin_split_runs(term, keys.take(middle)) + gin_split_runs(term, keys.drop(middle))
    end

    # The separator copied up from the first run of a leaf: its term and last key, which an edit of the
    # compressed body alone leaves in place.
    def gin_separator(run) = run.byteslice(0, gin_run_header(run)[0])

  end

  # A GIN index's posting edits (gin.md §5). An entry is [term ‖ storage key, bytes of the term].
  class GinWriter < IndexWriter
    # Smallest list that is sorted, and the longest one sorted at once: compatibility pins of gin.md §5.1.
    BATCH_MIN = 64
    WINDOW = 1024

    def initialize(codec, root, capacity, **hooks)
      super(codec, root, capacity, gin: true, **hooks)
    end

    # One posting, in the order the statement met it. False when the posting is already there.
    def insert_posting(term, key)
      upper = GinRuns.successor(term)
      run = @codec.first_tree_key(@root, term + key, upper)
      return insert_in_run(term, key, run) if run
      if (previous = @codec.last_tree_key(@root, term, term + key))
        grown = @codec.gin_encode_run(term, @codec.gin_decode_run(term, previous) << key)
        if grown.bytesize <= GinRuns::GIN_RUN_MAX_BYTES
          replace_run(previous, [grown])
          return true
        end
      end
      add_absent(@codec.gin_encode_run(term, [key]))
    end

    def remove_posting(term, key)
      run = @codec.first_tree_key(@root, term + key, GinRuns.successor(term)) or return false
      keys = @codec.gin_decode_run(term, run)
      slot = @codec.leaf_slot(keys, key) or return false
      keys.delete_at(slot)
      replace_run(run, keys.empty? ? [] : @codec.gin_split_runs(term, keys))
      true
    end

    def insert_entry(entry) = insert_posting(entry[0].byteslice(0, entry[1]), entry[0].byteslice(entry[1]..))
    def remove_entry(entry) = remove_posting(entry[0].byteslice(0, entry[1]), entry[0].byteslice(entry[1]..))

    # A statement's whole list, window by window (gin.md §5.1). False when an insertion met its posting.
    def insert_entries(entries)
      entries.each_slice(WINDOW) do |window|
        checkpoint
        if window.length < BATCH_MIN
          window.each { |entry| return false unless insert_entry(entry) }
        else
          each_term(window) { |term, keys| return false unless add_postings(term, keys) }
        end
      end
      true
    end

    def remove_entries(entries)
      edits = []
      entries.each_slice(WINDOW) do |window|
        checkpoint
        if window.length < BATCH_MIN
          window.each { |entry| remove_entry(entry) }
          next
        end
        each_term(window) { |term, keys| subtract_postings(term, keys, edits) }
        flush_edits(edits)
      end
    end

    private

    def each_term(window)
      window = window.sort_by(&:first)
      start = 0
      while start < window.length
        term = window[start][0].byteslice(0, window[start][1])
        finish = start + 1
        finish += 1 while finish < window.length && window[finish][1] == term.bytesize && window[finish][0].start_with?(term)
        yield term, window[start...finish].map { |entry, length| entry.byteslice(length..) }
        start = finish
      end
    end

    def insert_in_run(term, key, run)
      keys = @codec.gin_decode_run(term, run)
      slot = keys.bsearch_index { |item| item >= key } || keys.length
      return false if keys[slot] == key
      replace_run(run, @codec.gin_split_runs(term, keys.insert(slot, key)))
      true
    end

    def replace_run(old, runs)
      if runs.length == 1 && [old, runs[0]].all? { |run| run.bytesize <= GinRuns::GIN_RUN_MAX_BYTES }
        return edit_keys([[old, runs[0]]], limits: false)
      end
      remove(old)
      runs.each { |run| add_absent(run) }
    end

    def flush_edits(edits)
      edit_keys(edits)
      edits.clear
    end

    # Take a term's ascending `keys` out of its runs, each run once. An absent posting is ignored.
    def subtract_postings(term, keys, edits)
      upper = GinRuns.successor(term)
      start = 0
      while start < keys.length
        checkpoint
        run = @codec.first_tree_key(@root, term + keys[start], upper) or return
        held = @codec.gin_decode_run(term, run)
        kept = held.reject do |key|
          start += 1 while start < keys.length && keys[start] < key
          start += 1 if (found = keys[start] == key)
          found
        end
        start += 1 while start < keys.length && keys[start] <= held.last
        next if kept.length == held.length
        runs = kept.empty? ? [] : @codec.gin_split_runs(term, kept)
        if run.bytesize <= GinRuns::GIN_RUN_MAX_BYTES && runs.length <= 1 && (runs.empty? || runs[0].bytesize <= run.bytesize)
          edits << [run, runs[0]]
        else
          flush_edits(edits)
          replace_run(run, runs)
        end
      end
    end

    # Add a term's ascending `keys`. Those before an existing run's end go in one at a time, as a split
    # depends on their order; the rest fill the last run and then new ones, each written once.
    def add_postings(term, keys)
      upper = GinRuns.successor(term)
      start = 0
      while start < keys.length
        checkpoint
        run = @codec.first_tree_key(@root, term + keys[start], upper) or break
        return false unless insert_in_run(term, keys[start], run)
        start += 1
      end
      return true if start == keys.length
      tail = @codec.last_tree_key(@root, term, term + keys[start])
      held = tail ? @codec.gin_decode_run(term, tail) : []
      keys = held + keys.drop(start)
      return false if keys.each_cons(2).any? { |left, right| left == right }
      until keys.empty?
        checkpoint
        count = @codec.gin_run_prefix(term, keys, held.length)
        if count > held.length
          run = @codec.gin_encode_run(term, keys.first(count))
          tail ? replace_run(tail, [run]) : add_absent(run)
        end
        keys = keys.drop(count)
        held, tail = [], nil
      end
      true
    end
  end
  FileFormat.include(GinRuns)
end
