# frozen_string_literal: true

module JedNative
  # Computes one window function over one sorted partition. A frame is a span
  # [low, high) of sorted positions less the rows EXCLUDE drops from it.
  module WindowResults
    def evaluate_window_partition(node, expression, spec, frame, partition)
      return if partition.empty?
      owner = query_memory_owner if @query_memory
      if WindowExecution::WINDOW_ARITIES.key?(expression.value)
        window_row_results(node, expression, spec, frame, partition, owner)
      elsif spec[:frame]
        framed_aggregate_results(node, expression, spec, frame, partition, owner)
      else
        running_aggregate_results(node, expression, partition, owner)
      end
    ensure
      query_memory_release(owner) if owner
    end

    # Positions move forward with the current row, never past the partition.
    def window_frame_bounds(frame, partition, index, orders)
      low = window_frame_edge(frame[:start], false, frame[:mode], partition, index, orders).clamp(0, partition.length)
      high = window_frame_edge(frame[:end], true, frame[:mode], partition, index, orders).clamp(0, partition.length)
      [low, [low, high].max]
    end

    # How many rows of the frame EXCLUDE keeps for the row at +index+.
    def window_frame_size(frame, partition, index, low, high)
      high - low - excluded_spans(frame, partition, index, low, high).sum { |from, to| to - from }
    end

    # The sorted position of the frame's row number +offset+, from 0, or nil.
    def window_frame_row(frame, partition, index, low, high, offset)
      return if offset.negative?
      position = low + offset
      excluded_spans(frame, partition, index, low, high).each do |from, to|
        position += to - from if position >= from
      end
      position if position < high
    end

    private

    def excluded_spans(frame, partition, index, low, high)
      entry = partition[index]
      spans = case frame[:exclude]
              when :current_row then [[index, index + 1]]
              when :group then [[entry[:peer_start], entry[:peer_end]]]
              when :ties then [[entry[:peer_start], index], [index + 1, entry[:peer_end]]]
              else return []
              end
      spans.map do |from, to|
        from = [from, low].max
        [from, [from, [to, high].min].max]
      end
    end

    def store_window_result(node, entry, value)
      @window_values[[node.object_id, entry[:row].object_id, entry[:group]&.object_id]] = value
    end

    def window_row_results(node, expression, spec, frame, partition, owner)
      count = partition.length
      name = expression.value
      args = expression.args
      if %w[lag lead first_value last_value nth_value].include?(name)
        values = partition.map do |entry|
          value = evaluate(args[0], entry[:row], entry[:group])
          query_memory_add(owner, LogicalMemory.value_bytes(value, args[0].type)) if owner
          value
        end
      end
      if name == 'ntile'
        buckets = evaluate(args.first, partition.first[:row], partition.first[:group])
        raise Error.new('22014', 'argument of ntile must be greater than zero') if buckets && buckets <= 0
      end
      partition.each_with_index do |entry, index|
        charge_checked
        value = case name
                when 'row_number' then index + 1
                when 'rank' then entry[:peer_start] + 1
                when 'dense_rank' then entry[:peer] + 1
                when 'percent_rank' then count == 1 ? 0.0 : entry[:peer_start].to_f / (count - 1)
                when 'cume_dist' then entry[:peer_end].to_f / count
                when 'ntile' then buckets && ntile_bucket(index, count, buckets)
                when 'lag', 'lead' then shifted_window_value(name, args, entry, index, values)
                else framed_window_value(name, args, spec, frame, partition, index, values)
                end
        store_window_result(node, entry, value)
      end
    end

    def ntile_bucket(index, count, buckets)
      base, remainder = count.divmod(buckets)
      threshold = (base + 1) * remainder
      index < threshold ? index / (base + 1) + 1 : (index - threshold) / base + remainder + 1
    end

    def shifted_window_value(name, args, entry, index, values)
      offset = args[1] ? evaluate(args[1], entry[:row], entry[:group]) : 1
      return if offset.nil?
      target = name == 'lead' ? index + offset : index - offset
      return values[target] if target.between?(0, values.length - 1)
      evaluate(args[2], entry[:row], entry[:group]) if args[2]
    end

    def framed_window_value(name, args, spec, frame, partition, index, values)
      low, high = window_frame_bounds(frame, partition, index, spec[:order_by])
      offset = 0
      case name
      when 'last_value' then offset = window_frame_size(frame, partition, index, low, high) - 1
      when 'nth_value'
        nth = evaluate(args[1], partition[index][:row], partition[index][:group])
        return if nth.nil?
        raise Error.new('22016', 'nth_value argument must be greater than zero') if nth <= 0
        offset = nth - 1
      end
      position = window_frame_row(frame, partition, index, low, high, offset)
      values[position] if position
    end

    # The default frame is one pass over the partition, read at the end of each
    # peer group.
    def running_aggregate_results(node, expression, partition, owner)
      state = aggregate_state(expression)
      retained = aggregate_retention(expression) if owner
      filter = expression.extra[:filter_expr]
      position = 0
      while position < partition.length
        peers = partition[position...partition[position][:peer_end]]
        peers.each do |entry|
          debit
          next if filter && evaluate(filter, entry[:row], entry[:group]) != true
          values = window_operands(expression, entry)
          state.add.call(values)
          query_memory_add(owner, retained.call(values)) if retained
        end
        value = state.result.call
        peers.each do |entry|
          charge
          store_window_result(node, entry, value)
        end
        position += peers.length
      end
    end

    # An explicit frame carries one state while its bounds only move forward and
    # the aggregate can drop the rows that leave it. EXCLUDE and FILTER fold each
    # row's frame from nothing. Operands are evaluated once per row.
    def framed_aggregate_results(node, expression, spec, frame, partition, owner)
      expression = moving_aggregate(expression, frame)
      filter = expression.extra[:filter_expr]
      retained = aggregate_retention(expression) if owner
      state_owner = query_memory_owner if retained
      carried = !filter && [nil, :no_others].include?(frame[:exclude])
      operands = Array.new(partition.length)
      operands_at = lambda do |position|
        operands[position] ||= window_operands(expression, partition[position]).tap do |values|
          query_memory_add(owner, window_operand_bytes(expression, values)) if owner
        end
      end
      state = nil
      start = lambda do
        query_memory_release(state_owner) if state_owner
        state = aggregate_state(expression)
      end
      fold = lambda do |from, to|
        (from...to).each do |position|
          debit
          values = operands_at.call(position)
          state.add.call(values)
          query_memory_add(state_owner, retained.call(values)) if retained
        end
      end
      start.call
      last_low = last_high = 0
      partition.each_with_index do |entry, index|
        low, high = window_frame_bounds(frame, partition, index, spec[:order_by])
        if !carried
          start.call
          refold_window_frame(expression, frame, partition, index, low, high) do |position|
            values = operands_at.call(position)
            state.add.call(values)
            query_memory_add(state_owner, retained.call(values)) if retained
          end
        elsif low < last_low || high < last_high || low > last_low && !state.remove ||
              !remove_window_rows(state, last_low, [low, last_high].min, operands_at)
          start.call
          fold.call(low, high)
        else
          fold.call([last_high, low].max, high)
        end
        last_low, last_high = low, high
        charge
        store_window_result(node, entry, state.result.call)
      end
    ensure
      query_memory_release(state_owner) if state_owner
    end

    def refold_window_frame(expression, frame, partition, index, low, high)
      excluded = excluded_spans(frame, partition, index, low, high)
      filter = expression.extra[:filter_expr]
      (low...high).each do |position|
        next if excluded.any? { |from, to| position >= from && position < to }
        debit
        entry = partition[position]
        next if filter && evaluate(filter, entry[:row], entry[:group]) != true
        yield position
      end
    end

    def remove_window_rows(state, from, to, operands_at)
      (from...to).all? do |position|
        debit
        state.remove.call(operands_at.call(position))
      end
    end

    def moving_aggregate(expression, frame)
      host = expression.extra[:host_aggregate]
      return expression if frame[:start][:kind] == :unbounded || !host.is_a?(TransitionAggregate)
      return expression unless host.moving && moving_transition_allowed?(expression)
      expression.dup.tap { |moving| moving.extra = expression.extra.merge(host_aggregate: host.moving) }
    end

    def window_operands(expression, entry)
      values = expression.args.map { |arg| arg.kind == :star ? 1 : evaluate(arg, entry[:row], entry[:group]) }
      # Several operands are one row value.
      debit if AggregateExecution::ROW_OPERANDS.include?(expression.value)
      values
    end

    def window_operand_bytes(expression, values)
      return 0 if expression.args.all? { |arg| arg.kind == :star }
      values.length > 1 ? LogicalMemory.value_bytes(values) : LogicalMemory.value_bytes(values.first, expression.args.first.type)
    end
  end

  Engine.include(WindowResults)
end
