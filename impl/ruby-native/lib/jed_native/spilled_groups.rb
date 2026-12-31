# frozen_string_literal: true

module JedNative
  # The groups of one grouping set, whose keys, states and retained inputs move
  # to scratch when they outgrow memory (memory.md §6.6). A group's state is its
  # ordinal, then what each aggregate holds.
  class SpilledGroups
    attr_reader :keys, :inputs, :charged

    # Unless `charged`, the caller pays for the groups and the rows each aggregate folds.
    def initialize(engine, calls, charged: true)
      @engine, @charged = engine, charged
      @states, @keys = SpillStateMap.new(engine), RowSpool.new(engine)
      @seen, @unique = SpillStateMap.new(engine), SpillStateMap.new(engine)
      @inputs = SpillHashRows.new(engine)
      @aggregates = calls.each_with_index.map { |call, index| SpilledAggregate.for(call).new(engine, call, index, self) }
    end

    # Yields the state of the key's group, and whether it is a new one, then
    # stores what the block left in it.
    def update(key)
      key = @engine.grouping_key(key)
      found, state = @states.get(key)
      state = found ? state.dup : opening(@keys.length)
      @keys.push(key) unless found
      @state = state
      yield state, !found
      @states.put(key, state)
    end

    # Folds one input row into the group `key` names.
    def fold(key, row)
      update(key) do |_, fresh|
        @engine.charge_state_entry if fresh && @charged && !key.empty?
        @aggregates.each_index { |index| accumulate(index, row) }
      end
    end

    # Folds a row into one aggregate of the group being updated.
    def accumulate(index, row) = @aggregates[index].take.call(row)

    # The group a whole-table fold has even without a row.
    def open_whole
      @states.put([], opening(0))
      @keys.push([])
    end

    # Appends the row the block makes of each group, in creation order.
    def finish(output)
      @keys.each { |key| output << yield(key, @states.get(@engine.grouping_key(key)).last) }
    end

    def results(state) = @aggregates.map { |aggregate| aggregate.finish(state) }

    # What aggregate `index` holds of the group being folded.
    def packed(index) = @state[index + 1]

    def store(index, values)
      @state[index + 1] = CompositeValue.new(values)
    end

    # The inputs aggregate `index` keeps of the group being folded.
    def retain(index, values) = @inputs.push([@state[0], index], values)

    # Several arguments are one row value.
    def distinct?(index, key) = @seen.insert([@state[0], index, key.length == 1 ? key.first : key])

    def unique?(index, key) = @unique.insert([@state[0], index, key])

    def close
      [@states, @keys, @seen, @unique, @inputs].each(&:close)
    end

    private

    def opening(ordinal) = [ordinal, *@aggregates.map { |aggregate| CompositeValue.new(aggregate.start) }]
  end

  # The groups of a columnar fold: a table in memory that hands over to scratch
  # once a row is refused its reservation (memory.md §6.6.1). In memory a group
  # keeps its aggregates' running states, measured as scratch would hold them.
  class HandoverGroups < SpilledGroups
    # `bytes` are what the running values that can change size hold.
    Resident = Struct.new(:states, :bytes)

    def initialize(engine, calls, charged: true)
      super
      @calls = calls
      @table, @held = {}, SpillOwner.new(engine)
      @takes = calls.each_index.map do |index|
        engine.aggregate_intake(calls[index], ->(values) { @group.states[index].add.call(values) }, charged: charged)
      end
      @fixed = calls.map { |call| fixed_size?(call) }
    end

    def length = (@table || @keys).length

    # Takes over a group from its aggregates' packed values.
    def adopt(key, packed)
      unless @table
        @states.put(key, [@keys.length, *packed.map { |values| CompositeValue.new(values) }])
        return @keys.push(key)
      end
      states = @calls.map { |call| @engine.aggregate_state(call) }
      states.each_with_index { |state, index| state.load.call(packed[index]) }
      hand_over unless @held.reserve(MemorySchedule::ENTRY + measure(key) + open(key, states))
    end

    def fold(key, row)
      return super unless @table
      key = @engine.grouping_key(key)
      accepted = true
      unless (@group = @table[key])
        accepted = @held.reserve(MemorySchedule::ENTRY + measure(key) + open(key))
        @engine.charge_state_entry if @charged
      end
      @takes.each_with_index do |take, index|
        take.call(row)
        accepted = false unless @fixed[index] || resize(index)
      end
      hand_over unless accepted
    end

    def finish(output)
      return super unless @table
      rows = @table.map { |key, group| yield key, group }
      @held.release
      rows.each { |row| output << row }
    end

    def results(group) = group.is_a?(Resident) ? group.states.map { |state| state.result.call } : super

    def close
      super
      @held.release
    end

    private

    # Whether the running value of `call` holds as much whatever it folds.
    def fixed_size?(call)
      return true if call.value == 'count'
      type = %w[min max].include?(call.value) ? call.args.first.type : call.type
      type != 'interval' && !FileFormat::STORAGE_WIDTH[type].nil?
    end

    # Opens the group of `key`, and answers what its state holds.
    def open(key, states = @calls.map { |call| @engine.aggregate_state(call) })
      bytes = states.map { |state| measure(state.pack.call) }
      @group = @table[key] = Resident.new(states, bytes)
      LogicalMemory.value_bytes(0) + bytes.sum { |payload| MemorySchedule::VALUE + payload }
    end

    # Reserves what the last fold added to aggregate `index`.
    def resize(index)
      bytes = @group.bytes
      before, bytes[index] = bytes[index], measure(@group.states[index].pack.call)
      before == bytes[index] || @held.reserve(bytes[index] - before)
    end

    def measure(values) = values.sum { |value| LogicalMemory.value_bytes(value) }

    def hand_over
      @held.release
      table, @table = @table, nil
      table.each_with_index do |(key, group), ordinal|
        @states.put(key, [ordinal, *group.states.map { |state| CompositeValue.new(state.pack.call) }])
        @keys.push(key)
      end
    end
  end

  # The one group of a columnar fold of a whole table. Its running values have a
  # fixed size, so nothing spills (memory.md §5.4).
  class WholeGroup < SpilledGroups
    def open_whole
      @owner = @engine.query_memory_owner if @engine.accounts_memory?
      @engine.query_memory_add(@owner, MemorySchedule::ENTRY) if @owner
      @state = opening(0)
    end

    def update(_key) = yield(@state, false)

    def finish(output)
      row = yield [], @state
      @engine.query_memory_release(@owner) if @owner
      output << row
    end
  end

  # One group's sorted inputs, folded again by the aggregate without its ORDER
  # BY. The running value is a local one; only what the fold keeps is held.
  class SortedFold < SpilledGroups
    def initialize(engine, call)
      super(engine, [])
      @aggregates = [SpilledAggregate.for(call, sorted: true).new(engine, call, 0, self)]
      @state = opening(0)
    end

    def fold(values) = @aggregates.first.add(values)
    def result = results(@state).first
  end

  # An aggregate whose running value is a short list of values.
  class SpilledAggregate
    # The values a DISTINCT aggregate took from the group being folded.
    DistinctInputs = Struct.new(:groups, :index) do
      def add?(key) = groups.distinct?(index, key)
    end

    RETAINING = {
      'array_agg' => :SpilledArray, 'string_agg' => :SpilledString,
      'json_agg' => :SpilledJsonArray, 'json_object_agg' => :SpilledJsonObject
    }.freeze

    # `sorted` names the fold of inputs the aggregate's ORDER BY has arranged.
    def self.for(call, sorted: false)
      extra = call.extra
      unless sorted
        return SpilledOrderedSet if extra[:within_group]
        return SpilledOrderedInputs unless (extra[:aggregate_order] || []).empty?
      end
      return SpilledAggregate if extra[:host_aggregate]
      name = call.value.sub(/\Ajsonb/, 'json').sub(/(_agg)_.*\z/, '\1')
      RETAINING.key?(name) ? JedNative.const_get(RETAINING.fetch(name)) : SpilledAggregate
    end

    def initialize(engine, call, index, groups)
      @engine, @call, @index, @groups = engine, call, index, groups
    end

    def take
      @take ||= @engine.aggregate_intake(@call, method(:add), charged: @groups.charged, seen: DistinctInputs.new(@groups, @index))
    end

    # What a new group holds.
    def start = @start ||= @engine.aggregate_state(@call).pack.call

    def add(values)
      running.load.call(@groups.packed(@index))
      running.add.call(values)
      @groups.store(@index, running.pack.call)
    end

    def finish(state)
      running.load.call(state[@index + 1])
      running.result.call
    end

    private

    def running = @running ||= @engine.aggregate_state(@call)
    def retained(state, &) = @groups.inputs.each([state[0], @index], &)
  end

  # Aggregates that keep their inputs hold only whether they have one.
  class SpilledRetained < SpilledAggregate
    def start = [false]
    def finish(state) = state[@index + 1][0] ? build(state) : nil

    private

    def seen! = @groups.store(@index, [true])
    def binary? = @call.value.start_with?('jsonb')
    def strict? = @call.value.end_with?('_strict')

    # What a JSON aggregate keeps of an input. A json one keeps no image of NULL.
    def json_image(value, argument)
      return if value.nil? && !binary?
      image = @engine.json_image_value(value, argument.type, argument, binary: binary?)
      JsonValue.new(image.value, binary: binary?, source: binary? ? nil : image.to_s)
    end
  end

  class SpilledArray < SpilledRetained
    # The shape of the first of several arrays, which the others must have.
    def add((value))
      if arrays?
        raise Error.new('22004', 'cannot accumulate null arrays') if value.nil?
        seen, *shape = @groups.packed(@index)
        if !seen
          raise Error.new('2202E', 'cannot accumulate empty arrays') if value.empty?
          raise Error.new('54000', 'number of array dimensions exceeds the maximum allowed') if value.dimensions.length >= ArrayValue::MAX_DIMENSIONS
          @groups.store(@index, [true, *shape_of(value)])
        elsif shape != shape_of(value)
          raise Error.new('2202E', 'cannot accumulate arrays of differing dimensions')
        end
      else
        seen!
      end
      @groups.retain(@index, [value])
    end

    private

    def arrays? = @call.args.first.type.end_with?('[]')
    def shape_of(value) = [value.dimensions.length, *value.dimensions.zip(value.lower_bounds).flatten]

    def build(state)
      values = retained(state).map(&:first)
      return ArrayValue.new(values, element_type: @call.args.first.type.delete_suffix('[]')) if arrays?
      @engine.cast_value(values, @call.type)
    end
  end

  class SpilledString < SpilledRetained
    def add(values)
      return if values.first.nil?
      seen!
      @groups.retain(@index, values)
    end

    private

    # Each value after the first is preceded by its own row's delimiter.
    def build(state)
      output = nil
      retained(state) { |value, delimiter| output ? output << delimiter.to_s << value.to_s : output = value.to_s.dup }
      @call.type == 'bytea' ? Bytea.new(output) : output
    end
  end

  class SpilledJsonArray < SpilledRetained
    def add((value))
      seen!
      return if strict? && value.nil?
      @engine.charge_checked(1 + @engine.zone_render_count(value))
      @breaks ||= value.is_a?(ArrayValue) || value.is_a?(CompositeValue)
      @groups.retain(@index, [json_image(value, @call.args.first)])
    end

    private

    def build(state)
      data, text = [], +''
      retained(state) do |(image)|
        # PostgreSQL starts a new line before an array or composite element.
        text << (data.empty? ? '' : @breaks && image ? ", \n " : ', ') << (image || 'null').to_s unless binary?
        data << image&.value
      end
      JsonValue.new(data, binary: binary?, source: binary? ? nil : "[#{text}]")
    end
  end

  class SpilledJsonObject < SpilledRetained
    def add((key, value))
      seen!
      skipped = strict? && value.nil?
      @engine.charge_checked(1 + @engine.zone_render_count(key) + @engine.zone_render_count(value)) unless skipped
      raise Error.new(binary? ? '22023' : '22004', 'JSON object key must not be null') if key.nil?
      raise Error.new('22023', 'JSON object key must be scalar') if key.is_a?(Array) || key.is_a?(JsonValue)
      key = @engine.json_key_text(key, @call.args[0].type)
      raise Error.new('22030', 'duplicate JSON object key') if @call.value.include?('_unique') && !@groups.unique?(@index, key)
      return if skipped
      @groups.retain(@index, [key, json_image(value, @call.args[1])])
    end

    private

    def build(state)
      return build_binary(state) if binary?
      data, pairs = {}, []
      retained(state) do |key, image|
        data[key] = image&.value
        pairs << "#{JsonValue.escape(key)} : #{image || 'null'}"
      end
      JsonValue.new(data, binary: false, source: "{ #{pairs.join(', ')} }")
    end

    # The members in the canonical order of their keys, the last of equal ones.
    def build_binary(state)
      sorter = ExternalSorter.new(@engine) { |left, right| (left.first(2) <=> right.first(2)) }
      retained(state) { |key, image| sorter.push([key.bytesize, key, image]) }
      data = {}
      sorter.each { |_, key, image| data[key] = image.value }
      JsonValue.new(data, binary: true)
    ensure
      sorter&.close
    end
  end

  # An aggregate with its own ORDER BY folds once its inputs are sorted. An
  # input is its sort keys, then its argument.
  class SpilledOrderedInputs < SpilledAggregate
    def start = []
    def add((values, keys)) = retain_sorted(keys, values)

    def finish(state)
      sorted(state) do |rows|
        fold = SortedFold.new(@engine, @call)
        rows.each { |row| fold.fold(@many ? row.last : [row.last]) }
        fold.result
      ensure
        fold&.close
      end
    end

    private

    # Several arguments are one row value.
    def retain_sorted(keys, values)
      @many = values.length != 1
      @groups.retain(@index, [*images(keys), @many ? values : values.first])
    end

    def orders = @orders ||= @call.extra[:aggregate_order].map(&:last)

    def images(keys)
      @labels ||= @engine.expression_labels(@call.extra[:aggregate_order].map(&:first))
      @engine.sort_key_images(keys, @labels)
    end

    def sorted(state)
      sorter = ExternalSorter.new(@engine) { |left, right| @engine.compare_order_keys(left, right, orders) }
      retained(state) { |row| sorter.push(row) }
      yield sorter
    ensure
      sorter&.close
    end
  end

  # An ordered-set aggregate reads its sorted values against the arguments its
  # group evaluates once.
  class SpilledOrderedSet < SpilledOrderedInputs
    def take
      @take ||= host? ? super : @engine.within_group_intake(@call, method(:add_keys))
    end

    def add((_, keys)) = retain_sorted(keys, keys)

    def add_keys(keys)
      return @groups.retain(@index, images(keys)) if hypothetical?
      return if keys.first.nil?
      keys = [keys.first.to_f] if @call.value == 'percentile_cont' && !keys.first.is_a?(IntervalValue)
      @groups.retain(@index, keys)
    end

    def finish(state)
      return super if host?
      return rank(state) if hypothetical?
      # The fraction is computed before its inputs are sorted.
      fraction = @engine.direct_arguments(@call, @call.args, []).first unless @call.value == 'mode'
      sorter = ExternalSorter.new(@engine) { |left, right| @engine.order_compare(left.last, right.last, orders.first) }
      retained(state) do |values|
        image = images(values)
        sorter.push(image.first.equal?(values.first) ? values : values + image)
      end
      @call.value == 'mode' ? mode(sorter) : percentiles(sorter, fraction)
    ensure
      sorter&.close
    end

    private

    def host? = !@call.extra[:host_aggregate].nil?
    def hypothetical? = !host? && AggregateExecution::HYPOTHETICAL.include?(@call.value)

    # Where the arguments would stand among the group's keys.
    def rank(state)
      wrapped = @engine.direct_arguments(@call, @call.args, []).zip(@call.extra[:aggregate_order]).map do |value, (key, _)|
        CollationRules.label(value) ? value : CollationRules.wrap(value, key.instance_variable_get(:@native_collation))
      end
      direct = images(wrapped)
      count = before = equal = 0
      distinct = SpillStateMap.new(@engine) if @call.value == 'dense_rank'
      retained(state) do |keys|
        count += 1
        comparison = @engine.compare_order_keys(keys, direct, orders)
        if comparison.zero? then equal += 1
        elsif comparison.negative? && (distinct.nil? || distinct.insert(@engine.grouping_key(keys))) then before += 1
        end
      end
      case @call.value
      when 'rank', 'dense_rank' then before + 1
      when 'percent_rank' then count.zero? ? 0.0 : before.to_f / count
      when 'cume_dist' then (before + equal + 1).to_f / (count + 1)
      end
    ensure
      distinct&.close
    end

    def mode(rows)
      winner = first = nil
      count = best = 0
      rows.each do |row|
        count = first && Types.compare(first.last, row.last).zero? ? count + 1 : 1
        first = row if count == 1
        winner, best = first.first, count if count > best
      end
      winner
    end

    def percentiles(rows, fraction)
      sorted = RowSpool.new(@engine)
      rows.each { |row| sorted.push(row) }
      return if sorted.empty? || fraction.nil?
      return percentile(sorted, fraction) unless fraction.is_a?(Array)
      shape = { dimensions: fraction.dimensions, lower_bounds: fraction.lower_bounds } if fraction.is_a?(ArrayValue)
      ArrayValue.new(fraction.map { |part| percentile(sorted, part) }, element_type: @call.type.delete_suffix('[]'), **shape.to_h)
    ensure
      sorted&.close
    end

    def percentile(sorted, fraction)
      return if fraction.nil?
      fraction = fraction.to_f
      raise Error.new('22003', 'percentile fraction must be between zero and one') if fraction.nan? || fraction.negative? || fraction > 1
      return value_at(sorted, [(fraction * sorted.length).ceil - 1, 0].max) if @call.value == 'percentile_disc'
      position = fraction * (sorted.length - 1)
      @engine.aggregate_percentile(@call.value, position - position.floor, [value_at(sorted, position.floor), value_at(sorted, position.ceil)])
    end

    def value_at(sorted, position)
      sorted.each_with_index { |(value), index| return value if index == position }
    end
  end
end
