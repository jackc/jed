# frozen_string_literal: true

module JedNative
  # The window stage over columns of keys and operands (window.md §5). Each definition sorts the rows
  # once, by one Integer for partition, order and arrival, and a function is one pass over that order.
  # An operator here states what it owes and holds before it changes anything. Where that would reach a
  # ceiling, or a value has no typed form, the entries of WindowExecution do the work instead.
  module TypedWindows
    # The rows of one definition: their numbers in window order, where each partition starts in it, and
    # where each group of peers does, or nil where no two rows of a partition are peers. Both lists end
    # with the number of rows.
    WindowOrder = Struct.new(:rows, :starts, :groups, :order_values) do
      # The entries that WindowExecution#window_partitions makes. Its partitions are in the order of their
      # first rows, which decides the error of a statement and what is paid before it.
      def partitions(contexts)
        return @partitions if @partitions
        group = 0
        spans = starts.each_cons(2).map do |first, last|
          next [first, last, (0..last - first).to_a] unless groups
          bounds = []
          while groups[group] < last
            bounds << groups[group] - first
            group += 1
          end
          [first, last, bounds << last - first]
        end
        @partitions = spans.sort_by { |first, last,| rows[first...last].min }.map do |first, last, bounds|
          entries = rows[first...last].map do |number|
            { row: contexts[number][0], group: nil, order: order_values.map { |values| values[number] }, ordinal: number, group_starts: bounds }
          end
          bounds.each_cons(2).with_index do |(from, to), peer|
            entries[from...to].each { |entry| entry[:peer], entry[:peer_start], entry[:peer_end] = peer, from, to }
          end
          entries
        end
      end
    end

    # What a function answers for each row, by row number, what it owes, and the most it holds beside
    # its answers.
    WindowAnswer = Struct.new(:values, :units, :held)

    def typed_operators? = !(@native_compilation_disabled || @native_columns_disabled)

    # Partitions and sorts the rows by one definition, and pays for it. nil when a key has no Integer to
    # sort by or a limit would be reached.
    def typed_window_order(rows, window, resolved)
      return if !typed_operators? || rows.empty? || expression_labels(resolved.order).any? { |label| label&.table }
      partition, order = [window.partition, window.order.map(&:slot)].map { |slots| slots.map { |slot| rows.map { |row| row[slot] } } }
      partition_codes, order_codes = [partition, order].map { |columns| columns.map { |values| KeyOrder.codes(values) or return } }
      units = partition.sum { |values| KeyOrder.hash_units(values) } + order.sum { |values| KeyOrder.key_units(values) }
      return if units.positive? && cost_limited? && units >= cost_headroom
      keys = partition_codes.map { |codes| KeyOrder::Key.new(codes, false, false) }
      parts, = KeyOrder.combine(keys) unless keys.empty?
      if @query_memory
        bytes = window_partition_bytes(partition, resolved.partition.map(&:type), parts)
        return if bytes > @query_memory.limit - @query_memory.used
        query_memory_add(@underway.query_memory_window_partition_owner, bytes)
      end
      debit(units)
      orders = window.order.each_with_index.map { |slot, index| KeyOrder::Key.new(order_codes[index], slot.descending, slot.nulls_first) }
      peers, = KeyOrder.combine(orders) unless orders.empty?
      whole = [parts, peers].compact.map { |codes| KeyOrder::Key.new(codes, false, false) }
      sorted = whole.empty? ? Array.new(rows.length) { |number| number } : KeyOrder.permutation(whole)
      starts, groups = window_boundaries(sorted, parts, peers)
      WindowOrder.new(sorted, starts, peers ? groups : starts, order)
    end

    # The entry of each partition, whose key is that of the first row to arrive (memory.md §6.4).
    def window_partition_bytes(columns, types, parts)
      return MemorySchedule::ENTRY unless parts
      return parts.uniq.length * (MemorySchedule::ENTRY + types.length * MemorySchedule::VALUE) if types.all? { |type| JoinFootprint::SIZELESS.include?(type) }
      seen = {}
      parts.each_with_index.sum do |part, number|
        next 0 if seen[part]
        seen[part] = true
        MemorySchedule::ENTRY + query_memory_key_bytes(columns.map { |values| values[number] })
      end
    end

    def window_boundaries(sorted, parts, peers)
      return [[0, sorted.length], nil] unless parts || peers
      starts, groups = parts ? [] : [0], []
      part = peer = nil
      sorted.each_with_index do |number, position|
        if parts && parts[number] != part
          part = parts[number]
          starts << position
          peer = nil
        end
        next if peers.nil? || peers[number] == peer
        peer = peers[number]
        groups << position
      end
      starts << sorted.length
      groups << sorted.length
      [starts, (groups unless groups.length > sorted.length)]
    end

    # The values of a window function over ordered rows, paid for, or nil.
    def typed_window_values(rows, order, resolved)
      answer = typed_window_answer(rows, order, resolved) or return
      return if cost_limited? && answer.units >= cost_headroom
      if @query_memory && answer.held.positive?
        return if answer.held > @query_memory.limit - @query_memory.used
        owner = query_memory_owner
        query_memory_add(owner, answer.held)
        query_memory_release(owner)
      end
      debit(answer.units)
      answer.values
    end

    WINDOW_FOLDS = %w[count count_star sum avg min max].freeze

    # An error leaves the call to the entries, which raise it after the rows before it are paid for.
    def typed_window_answer(rows, order, resolved)
      ordered_window_answer(rows, order, resolved)
    rescue Error
      nil
    end

    def ordered_window_answer(rows, order, resolved)
      call, name, args = resolved.call, resolved.call.value, resolved.call.args
      return if call.extra[:host_window] || call.extra[:host_aggregate] || call.extra[:within_group]
      return if call.extra[:filter_expr] && !WINDOW_FOLDS.include?(name)
      count = rows.length
      case name
      when 'row_number' then WindowAnswer.new(WindowPasses.row_numbers(order), count, 0)
      when 'rank', 'dense_rank', 'percent_rank', 'cume_dist' then WindowAnswer.new(WindowPasses.ranks(order, name), count, 0)
      when 'ntile'
        buckets = args.first
        WindowAnswer.new(WindowPasses.buckets(order, buckets.value, method(:ntile_bucket)), count, 0) if buckets.kind == :literal && buckets.value&.positive?
      when 'lag', 'lead'
        offset, default = args[1], args[2]
        return unless args[0].kind == :column && (offset.nil? || offset.kind == :literal && offset.value) && (default.nil? || default.kind == :literal)
        values = window_operand(rows, args[0])
        shift = offset ? offset.value : 1
        WindowAnswer.new(WindowPasses.shifted(order, values, name == 'lag' ? -shift : shift, default && evaluate(default, [])), count, window_held(order, values, args[0].type))
      when 'first_value', 'last_value'
        return unless args[0].kind == :column
        values = window_operand(rows, args[0])
        held = window_held(order, values, args[0].type)
        if (extent = running_extent(resolved.frame))
          WindowAnswer.new(WindowPasses.edges(order, values, name == 'first_value' ? nil : extent), count, held)
        elsif (frames = window_frames(order, resolved))
          WindowAnswer.new(MovingFrames.edges(order, frames, values, name == 'first_value'), count, held)
        end
      when 'nth_value'
        return unless args[0].kind == :column && args[1].kind == :literal && args[1].value.is_a?(Integer) && args[1].value.positive?
        frames = window_frames(order, resolved) or return
        values = window_operand(rows, args[0])
        WindowAnswer.new(MovingFrames.nth(order, frames, values, args[1].value), count, window_held(order, values, args[0].type))
      when *WINDOW_FOLDS then typed_window_aggregate(rows, order, resolved)
      end
    end

    # Which rows after the current one belong to a frame that starts with the partition: :row for none,
    # :peers for its peers, :partition for all. nil for another frame.
    def running_extent(frame)
      return unless [nil, :no_others].include?(frame[:exclude]) && frame[:start][:kind] == :unbounded
      case frame[:end][:kind]
      when :unbounded then :partition
      when :current_row then frame[:mode] == :rows ? :row : :peers
      end
    end

    # The frame of each row, or nil where it leaves rows out or its bounds are distances between keys that
    # are not integers.
    def window_frames(order, resolved)
      frame = resolved.frame
      return unless [nil, :no_others].include?(frame[:exclude])
      return MovingFrames.bounds(order, frame) unless frame[:mode] == :range && [frame[:start], frame[:end]].any? { |bound| bound[:kind] == :offset }
      return unless order.order_values.first.all? { |key| key.nil? || key.is_a?(Integer) }
      MovingFrames.distances(order, frame, resolved.spec[:order_by].first[:direction] == :desc)
    end

    # The operand of each row as the evaluator reads it: text carries its collation.
    def window_operand(rows, expression)
      return rows.map { |row| evaluate(expression, row) } if expression.type == 'text'
      slot = expression.value
      rows.map { |row| row[slot] }
    end

    # The values of an expression for each row and what they cost, or nil where they allocate, or take a
    # subquery or the host's code.
    def computed_operand(places, rows, expression)
      return if !discard_safe?(expression) || ColumnProgram.nodes(expression).any? { |node| ColumnProgram::UNCALLED_KINDS.include?(node.kind) }
      allocated, cost, lifetime, spent = @scalar_bytes, @cost, @session_cost.total, 0
      if (values = computed_values(places, expression, rows))
        spent = @cost - cost
        @cost, @session_cost.total = cost, lifetime
      else
        values, spent = evaluate_all_apart(expression, rows.length) { |index| rows[index] } || return
      end
      return [values, spent] if @scalar_bytes == allocated
      nil
    ensure
      @scalar_bytes = allocated if allocated
    end

    # The most that the operands of one partition hold (memory.md §6.8).
    def window_held(order, values, type)
      return 0 unless @query_memory
      return order.starts.each_cons(2).map { |first, last| last - first }.max * MemorySchedule::VALUE if JoinFootprint::SIZELESS.include?(type)
      order.starts.each_cons(2).map { |first, last| order.rows[first...last].sum { |number| LogicalMemory.value_bytes(values[number], type) } }.max
    end

    def typed_window_aggregate(rows, order, resolved)
      call, argument = resolved.call, resolved.call.args.first
      return unless call.args.length == 1
      extent = running_extent(resolved.frame)
      frames = window_frames(order, resolved) unless extent
      return unless extent || frames
      filter, computed = call.extra[:filter_expr], !%i[star column].include?(argument.kind)
      # A frame that is written out evaluates the filter again for each row it is asked for.
      return if filter && resolved.spec[:frame]
      # Only a row that passes the filter has its operand computed.
      return if filter && computed
      values = window_operand(rows, argument) unless argument.kind == :star || computed
      taken, spent = computed_operand(resolved.places, rows, filter) || return if filter
      values, spent = computed_operand(resolved.places, rows, argument) || return if computed
      # A frame pays for a row that the filter refuses, too.
      values = taken.each_with_index.map { |take, number| (values ? values[number] : true) if take } if filter
      # Only a frame that is written out keeps its operands, and those of the rows no frame has are never read.
      held = values && resolved.spec[:frame] ? window_held(order, values, argument.type) : 0
      return if frames && (computed || held.positive?) && !MovingFrames.whole?(order, frames)
      single = rows.length + (spent || 0)
      units = rows.length + single
      case call.value
      when 'count', 'count_star'
        return WindowAnswer.new(WindowPasses.counts(order, values, extent), units, held) if extent
        answers, moved = MovingFrames.counts(order, frames, values)
        return WindowAnswer.new(answers, single + moved, held)
      when 'min', 'max'
        # Comparing text costs by its length.
        return if values.find { |value| !value.nil? }.is_a?(String)
        codes, least = KeyOrder.codes(values) || return, call.value == 'min'
        return if frames && cost_limited? && MovingFrames.folded(order, frames) >= cost_headroom
        return WindowAnswer.new(WindowPasses.extremes(order, values, codes, least, extent), units, held) if extent
        answers, folded = MovingFrames.extremes(order, frames, values, codes, least)
        return WindowAnswer.new(answers, single + folded, held)
      end
      # The passes below go through the rows of a frame again where it starts anew.
      return if frames && cost_limited? && MovingFrames.folded(order, frames) >= cost_headroom
      return float_window_answer(call, argument, order, values, extent, frames, single, held) if call.type == 'f64'
      integers, scale = window_sum_inputs(values, call.type)
      return (scaled_window_answer(call, order, values, extent, units, held) if extent) unless integers
      decimal = call.type == 'decimal' && scale
      if extent
        totals, work = WindowPasses.sums(order, integers, decimal)
        counts = WindowPasses.counts(order, values, :row) if call.value == 'avg'
        units += work
      else
        totals, counts, folded = MovingFrames.sums(order, frames, integers, decimal)
        units = single + folded
      end
      # A sum outside its type is an error wherever a row reads it.
      return if call.type == 'i64' && totals.any? { |total| total && total.bit_length > 63 }
      if call.value == 'avg'
        totals = totals.each_with_index.map { |total, number| total && sum_result(call, Decimal.new(total, scale, check: false), counts[number]) }
      elsif decimal
        totals.map! { |total| total && Decimal.new(total, scale, check: false).in_range }
      end
      WindowAnswer.new(extent ? WindowPasses.spread(order, totals, extent) : totals, units, held)
    end

    # The sum or average of the finite floats of each frame, or nil. Infinity and NaN, and a total that
    # leaves the type, are left to the fold (float.md §7).
    def float_window_answer(call, argument, order, values, extent, frames, single, held)
      return unless argument.type == 'f64' && values.all? { |value| value.nil? || value.finite? }
      if extent
        totals, folded = WindowPasses.float_sums(order, values), values.length
        counts = WindowPasses.counts(order, values, :row)
      else
        totals, counts, folded = MovingFrames.float_sums(order, frames, values)
      end
      return unless totals.all? { |total| total.nil? || total.finite? }
      totals = totals.each_with_index.map { |total, number| total && total / counts[number] } if call.value == 'avg'
      WindowAnswer.new(extent ? WindowPasses.spread(order, totals, extent) : totals, single + folded, held)
    end

    # The sum or average of decimals of several scales up to each row.
    def scaled_window_answer(call, order, values, extent, units, held)
      return unless call.type == 'decimal' && values.all? { |value| value.nil? || value.instance_of?(Decimal) }
      totals, work = WindowPasses.scaled_sums(order, values)
      counts = WindowPasses.counts(order, values, :row) if call.value == 'avg'
      totals = totals.each_with_index.map { |total, number| total && (counts ? sum_result(call, total, counts[number]) : total.in_range) }
      WindowAnswer.new(WindowPasses.spread(order, totals, extent), units + work, held)
    end

    # The operands of a sum as Integers at one scale, or nil.
    def window_sum_inputs(values, type)
      return unless %w[i64 decimal].include?(type)
      sample = values.find { |value| !value.nil? }
      case sample
      when nil then [values, 0]
      when Integer then [values, 0] if values.all? { |value| value.nil? || value.instance_of?(Integer) }
      when Decimal
        scale = sample.scale
        [values.map { |value| value && value.coefficient }, scale] if values.all? { |value| value.nil? || value.instance_of?(Decimal) && value.scale == scale }
      end
    end
  end

  # One pass over the rows of a definition for each kind of function. All answer an Array by row number.
  module WindowPasses
    module_function

    def each_partition(order)
      starts = order.starts
      index, last = 0, starts.length - 1
      while index < last
        yield starts[index], starts[index + 1]
        index += 1
      end
    end

    def row_numbers(order)
      rows = order.rows
      answers = Array.new(rows.length)
      each_partition(order) do |first, last|
        position, before = first, first - 1
        while position < last
          answers[rows[position]] = position - before
          position += 1
        end
      end
      answers
    end

    # A partition's groups of peers, as their bounds.
    def each_peers(order)
      groups = order.groups
      at = 0
      each_partition(order) do |first, last|
        position, peer = first, 0
        while position < last
          following = groups ? groups[at += 1] : position + 1
          yield position, following, first, last, peer
          position = following
          peer += 1
        end
      end
    end

    def ranks(order, name)
      rows = order.rows
      answers = Array.new(rows.length)
      each_peers(order) do |from, to, first, last, peer|
        value = case name
                when 'rank' then from - first + 1
                when 'dense_rank' then peer + 1
                when 'percent_rank' then last - first == 1 ? 0.0 : (from - first).to_f / (last - first - 1)
                else (to - first).to_f / (last - first)
                end
        while from < to
          answers[rows[from]] = value
          from += 1
        end
      end
      answers
    end

    def buckets(order, count, bucket)
      rows = order.rows
      answers = Array.new(rows.length)
      each_partition(order) do |first, last|
        (first...last).each { |position| answers[rows[position]] = bucket.call(position - first, last - first, count) }
      end
      answers
    end

    # The value `shift` rows further on in the partition.
    def shifted(order, values, shift, default)
      rows = order.rows
      answers = Array.new(rows.length)
      each_partition(order) do |first, last|
        position = first
        while position < last
          source = position + shift
          answers[rows[position]] = source >= first && source < last ? values[rows[source]] : default
          position += 1
        end
      end
      answers
    end

    # The first value of the partition, or the last of the frame.
    def edges(order, values, extent)
      return spread(order, values, extent) if extent
      rows = order.rows
      answers = Array.new(rows.length)
      each_partition(order) do |first, last|
        value = values[rows[first]]
        (first...last).each { |position| answers[rows[position]] = value }
      end
      answers
    end

    # Gives every row the answer of the last row in its frame.
    def spread(order, answers, extent)
      bounds = case extent
               when :row then return answers
               when :partition then order.starts
               else order.groups or return answers
               end
      rows = order.rows
      spread = Array.new(rows.length)
      position = 0
      bounds.each do |bound|
        next if bound.zero?
        value = answers[rows[bound - 1]]
        while position < bound
          spread[rows[position]] = value
          position += 1
        end
      end
      spread
    end

    # How many rows, or values, there are up to each row.
    def counts(order, values, extent)
      return spread(order, row_numbers(order), extent) if values.nil? || values.none?(&:nil?)
      rows = order.rows
      answers = Array.new(rows.length)
      each_partition(order) do |first, last|
        count = 0
        while first < last
          number = rows[first]
          count += 1 unless values[number].nil?
          answers[number] = count
          first += 1
        end
      end
      spread(order, answers, extent)
    end

    def extremes(order, values, codes, least, extent)
      rows = order.rows
      answers = Array.new(rows.length)
      each_partition(order) do |first, last|
        best = value = nil
        while first < last
          number = rows[first]
          code = codes[number]
          if code && (best.nil? || (least ? code < best : code > best))
            best = code
            value = values[number]
          end
          answers[number] = value
          first += 1
        end
      end
      spread(order, answers, extent)
    end

    # The sum of floats up to each row, added in the order of the window.
    def float_sums(order, values)
      rows = order.rows
      answers = Array.new(rows.length)
      each_partition(order) do |first, last|
        total = nil
        while first < last
          number = rows[first]
          value = values[number]
          total = (total || 0.0) + value if value
          answers[number] = total
          first += 1
        end
      end
      answers
    end

    # The sum up to each row, and what the additions cost. With a `scale` they are those of decimals
    # (cost.md §3 "Aggregate folds"): each works on the digit groups of the longer operand.
    def sums(order, values, scale)
      rows = order.rows
      answers = Array.new(rows.length)
      work = 0
      each_partition(order) do |first, last|
        total = nil
        while first < last
          number = rows[first]
          first += 1
          value = values[number]
          next answers[number] = total if value.nil?
          if scale
            size = value < 0 ? -value : value
            if total.nil?
              # The running total starts as a zero of scale zero, whose digits at the operand's scale count.
              opening = (scale + 3) / 4
              groups = ColumnProgram.groups(size)
              work += (groups > opening ? groups : opening) - 1 if groups > 1 || opening > 1
            else
              other = total < 0 ? -total : total
              size = other if other > size
              work += size < 100_000_000 ? 1 : ColumnProgram.groups(size) - 1 if size >= 10_000
            end
          end
          answers[number] = total = total.nil? ? value : total + value
        end
      end
      [answers, work]
    end

    # The same for decimals of several scales. A sum has the largest scale it has met.
    def scaled_sums(order, values)
      rows = order.rows
      answers = Array.new(rows.length)
      work = 0
      each_partition(order) do |first, last|
        total, scale, answer = 0, 0, nil
        while first < last
          number = rows[first]
          first += 1
          value = values[number]
          next answers[number] = answer if value.nil?
          added, gap = value.coefficient, value.scale - scale
          work += GroupedColumns::GroupFolds.addition_work(total, added, gap)
          if gap > 0
            total *= Decimal.power(gap)
            scale = value.scale
          elsif gap < 0 then added *= Decimal.power(-gap)
          end
          total += added
          answers[number] = answer = Decimal.new(total, scale, check: false)
        end
      end
      [answers, work]
    end
  end

  # Frames that move with the row. A frame is the places [low, high) in the window order of the rows it
  # has. An aggregate that cannot take a row back folds the frame again when its start moves, and pays for
  # that (window.md §6), though a sum here comes from the sums up to each place.
  module MovingFrames
    module_function

    # The low and high bounds of each place.
    def bounds(order, frame)
      start, finish = [frame[:start], frame[:end]].map do |bound|
        next if bound[:kind] == :unbounded
        bound[:kind] == :current_row ? 0 : bound[:direction] == :preceding ? -bound[:offset] : bound[:offset]
      end
      lows, highs = [], []
      if frame[:mode] == :rows
        WindowPasses.each_partition(order) do |first, last|
          (first...last).each do |place|
            low = start ? (place + start).clamp(first, last) : first
            high = finish ? (place + finish + 1).clamp(first, last) : last
            lows << low
            highs << (high > low ? high : low)
          end
        end
        return [lows, highs]
      end
      peers = nil
      WindowPasses.each_peers(order) do |from, to, first, last, peer|
        peers = peer_starts(order, first, last) if peer.zero?
        low = start ? peer_edge(peers, peer + start) : first
        high = finish ? peer_edge(peers, peer + finish, 1) : last
        high = low if high < low
        (to - from).times do
          lows << low
          highs << high
        end
      end
      [lows, highs]
    end

    # The same for frames whose bounds are distances between keys, which are Integers here. The keys rise
    # with the place, or fall in descending order, so both bounds only move forward. NULLs come first or
    # last, and the frame of one ends with its peers.
    def distances(order, frame, descending)
      start, finish = [frame[:start], frame[:end]].map do |bound|
        next if bound[:kind] == :unbounded
        bound[:kind] == :current_row ? 0 : bound[:direction] == :preceding ? -bound[:offset] : bound[:offset]
      end
      keys, rows = order.order_values.first, order.rows
      ranked = rows.map { |number| (key = keys[number]) && (descending ? -key : key) }
      lows, highs = [], []
      WindowPasses.each_partition(order) do |first, last|
        from, to = first, last
        from += 1 while from < last && ranked[from].nil?
        to -= 1 while to > from && ranked[to - 1].nil?
        low, high = start ? from : first, finish ? from : last
        (first...last).each do |place|
          key = ranked[place]
          if key.nil?
            peers = place < from ? [first, from] : [to, last]
            lows << (start ? peers[0] : first)
            next highs << (finish ? peers[1] : last)
          end
          low += 1 while start && low < to && ranked[low] < key + start
          high += 1 while finish && high < to && ranked[high] <= key + finish
          lows << low
          highs << (high > low ? high : low)
        end
      end
      [lows, highs]
    end

    # Where each group of peers of a partition starts, and the end of the partition.
    def peer_starts(order, first, last)
      return (first..last).to_a unless order.groups
      from = order.groups.bsearch_index { |start| start >= first }
      order.groups[from..order.groups.bsearch_index { |start| start >= last }]
    end

    def peer_edge(starts, peer, after = 0)
      return starts.first if peer.negative?
      peer >= starts.length - 1 ? starts.last : starts[peer + after]
    end

    # Whether some frame has each row, so that every operand is read.
    def whole?(order, frames)
      lows, highs = frames
      order.starts.each_cons(2).all? do |first, last|
        reached = first
        (first...last).each do |place|
          reached = highs[place] if highs[place] > reached && lows[place] <= reached
        end
        reached == last
      end
    end

    # Yields each place with its frame, the place its fold goes on from, and whether it starts anew there.
    # Answers how many rows are folded in all.
    def each_fold(order, frames)
      lows, highs = frames
      folded = 0
      WindowPasses.each_partition(order) do |place, last|
        last_low = last_high = nil
        while place < last
          low, high = lows[place], highs[place]
          anew = low != last_low || high < last_high
          from = anew ? low : last_high
          folded += high - from
          yield place, low, high, from, anew
          last_low, last_high = low, high
          place += 1
        end
      end
      folded
    end

    def folded(order, frames) = each_fold(order, frames) {}

    def edges(order, frames, values, least)
      lows, highs = frames
      answers = Array.new(values.length)
      order.rows.each_with_index do |number, place|
        low, high = lows[place], highs[place]
        answers[number] = values[order.rows[least ? low : high - 1]] if high > low
      end
      answers
    end

    # The value of the row that is `nth` in each frame, counted from 1.
    def nth(order, frames, values, nth)
      lows, highs = frames
      answers = Array.new(values.length)
      order.rows.each_with_index do |number, place|
        wanted = lows[place] + nth - 1
        answers[number] = values[order.rows[wanted]] if wanted < highs[place]
      end
      answers
    end

    # How many rows, or values, each frame has. A count takes back the rows that leave.
    def counts(order, frames, values)
      upto = 0
      present = [0]
      order.rows.each { |number| present << (upto += values.nil? || !values[number].nil? ? 1 : 0) }
      lows, highs = frames
      answers = Array.new(order.rows.length)
      moved = 0
      WindowPasses.each_partition(order) do |place, last|
        last_low = last_high = place
        while place < last
          low, high = lows[place], highs[place]
          if high < last_high then moved += high - low
          else moved += (low < last_high ? low : last_high) - last_low + high - (low > last_high ? low : last_high)
          end
          answers[order.rows[place]] = present[high] - present[low]
          last_low, last_high = low, high
          place += 1
        end
      end
      [answers, moved]
    end

    # The sums and counts of the values of each frame, and what they cost: a unit for each addition, and
    # with a `scale` the digit groups it works on (see WindowPasses.sums).
    def sums(order, frames, values, scale)
      rows = order.rows
      upto = [0]
      present = [0]
      sum = count = 0
      rows.each do |number|
        value = values[number]
        if value
          sum += value
          count += 1
        end
        upto << sum
        present << count
      end
      answers, counts = Array.new(rows.length), Array.new(rows.length)
      folded = each_fold(order, frames) do |place, low, high, _, _|
        number = rows[place]
        counts[number] = held = present[high] - present[low]
        answers[number] = upto[high] - upto[low] if held.positive?
      end
      folded += addition_work(order, frames, values, scale) if scale
      [answers, counts, folded]
    end

    # The sums of floats, whose value depends on the order of the additions, so no sum is taken from another.
    def float_sums(order, frames, values)
      rows = order.rows
      answers, counts = Array.new(rows.length), Array.new(rows.length)
      total = count = nil
      folded = each_fold(order, frames) do |place, _, high, from, anew|
        total, count = 0.0, 0 if anew
        while from < high
          value = values[rows[from]]
          from += 1
          next unless value
          total += value
          count += 1
        end
        next if count.zero?
        answers[rows[place]] = total
        counts[rows[place]] = count
      end
      [answers, counts, folded]
    end

    def addition_work(order, frames, values, scale)
      rows = order.rows
      opening = (scale + 3) / 4
      work = 0
      total = nil
      each_fold(order, frames) do |_, _, high, from, anew|
        total = nil if anew
        while from < high
          value = values[rows[from]]
          from += 1
          next unless value
          size = value < 0 ? -value : value
          if total.nil?
            groups = ColumnProgram.groups(size)
            work += (groups > opening ? groups : opening) - 1 if groups > 1 || opening > 1
            total = value
          else
            other = total < 0 ? -total : total
            size = other if other > size
            work += size < 100_000_000 ? 1 : ColumnProgram.groups(size) - 1 if size >= 10_000
            total += value
          end
        end
      end
      work
    end

    def extremes(order, frames, values, codes, least)
      rows = order.rows
      answers = Array.new(rows.length)
      best = extreme = nil
      folded = each_fold(order, frames) do |place, _, high, from, anew|
        best = extreme = nil if anew
        while from < high
          number = rows[from]
          from += 1
          code = codes[number]
          next unless code && (best.nil? || (least ? code < best : code > best))
          best = code
          extreme = values[number]
        end
        answers[rows[place]] = extreme
      end
      [answers, folded]
    end
  end
  Engine.include(TypedWindows)
end
