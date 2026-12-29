# frozen_string_literal: true

module JedNative
  # GIN posting runs (spec/design/gin.md §4.5). A term's ascending storage keys are cut into runs, each
  # one record key: term ‖ last key ‖ body ‖ u16 trailer. The trailer's high bit selects the gap codec.
  module GinRuns
    GIN_RUN_MAX_BYTES = 64
    GIN_GAP_FLAG = 0x8000
    # Batched maintenance (gin.md §5.1): the smallest window that is sorted, and the largest window.
    GIN_BATCH_MIN = 64
    GIN_EDIT_WINDOW = 1024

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

    def gin_edit_posting(tree, runs, term, key, insert, capacity)
      position = runs.bsearch_index { |run| run >= term + key }
      old = position && runs[position]
      if old
        keys = gin_decode_run(term, old)
        slot = keys.bsearch_index { |item| item >= key } || keys.length
        return tree if (keys[slot] == key) == insert
        insert ? keys.insert(slot, key) : keys.delete_at(slot)
        replacements = keys.empty? ? [] : gin_split_runs(term, keys)
      elsif insert
        position = runs.length
        if runs.last
          keys = gin_decode_run(term, runs.last) + [key]
          grown = gin_encode_run(term, keys)
          if grown.bytesize <= GIN_RUN_MAX_BYTES
            old = runs.last
            position -= 1
            replacements = [grown]
          end
        end
        replacements ||= [gin_encode_run(term, [key])]
      else
        return tree
      end
      tree = delete_tree_key(tree, old, capacity) if old
      runs[position, old ? 1 : 0] = replacements
      replacements.each do |encoded|
        record = index_record(encoded, true)
        if tree
          result = put_tree_key(tree, encoded, record, capacity)
          tree = grow_root(result, capacity)
        else
          tree = { keys: [encoded], recs: [record], children: [] }
        end
      end
      tree
    end
  end
  FileFormat.include(GinRuns)
end
