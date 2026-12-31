# frozen_string_literal: true

module JedNative
  # What the row operators would hold to group rows that are in memory, under a query-memory limit: an entry
  # for each group, what its aggregates keep, and the rows of the groups (memory.md §5, §6.3, §6.6.1). The
  # grouping by column (grouped_columns.rb) adds it up set by set and reserves the most at the end.
  class GroupFootprint
    # Running values that shrink held at most that much more in each group, unless a decimal of more than WIDE
    # bits is among what they fold. The row of a group takes up as much, so that the most is held at the end.
    SLACK = 256
    WIDE = 180
    ENTRY, ROW, VALUE = MemorySchedule::ENTRY, MemorySchedule::ROW, MemorySchedule::VALUE
    RETAINING = /\A(?:array_agg|string_agg|jsonb?_agg|jsonb?_object_agg)/

    # What an aggregate keeps of each of its inputs: while the groups fold, and once more as its group is
    # finished. Each part has one size for all of the inputs, or one for each.
    Inputs = Struct.new(:folding, :finishing) do
      # The same for the inputs at some places only.
      def at(places)
        pick = ->(part) { part.is_a?(Array) ? KeyOrder.gather(part, places) : part }
        Inputs.new(folding.map(&pick), finishing.map(&pick))
      end
    end

    # Whether it knows what the block would hold. A `spilling` one measures the running values as well,
    # where the least or greatest value so far may shrink. The greatest decimal does not if none is negative.
    # Of a `streamed` input it follows them row by row.
    def self.measures?(engine, plan, spilling, streamed = false)
      !spilling || plan.aggregates.all? do |call|
        next !call.value.include?('_object_agg') && plain_elements?(engine, call.args.first.type) if call.value.match?(RETAINING)
        next true if arranged?(call)
        next true unless %w[min max].include?(call.value)
        JoinFootprint::SIZELESS.include?(call.args.first.type) || streamed && %w[text decimal].include?(call.type) || call.value == 'max' && call.args.first.type == 'decimal'
      end
    end

    # Whether an aggregate over inputs of that type keeps no shape, and its result shows what they hold.
    def self.plain_elements?(engine, type) = !type.end_with?('[]') && type != 'record' && !engine.send(:composite_type?, type)

    # Whether an aggregate sorts its inputs when its group is finished.
    def self.arranged?(call) = !(call.extra[:aggregate_order] || []).empty?

    # What an aggregate that only folds notes for a group, beside the payload of its value.
    def self.state(call)
      values = case call.value
               when 'count', 'min', 'max' then 1
               else call.type == 'f64' ? 5 : 2
               end
      (1 + values) * VALUE
    end

    # `held` are the bytes of the input, and `budget` what one owner may hold before it moves to scratch, or
    # nil where none does. A `streamed` input is folded as it is read, and holds nothing.
    def initialize(engine, plan, held, budget, streamed = false)
      @engine, @plan, @held, @budget, @streamed = engine, plan, held, budget, streamed
      @level = @most = @output = 0
    end

    # Takes the columns of the computed keys, which are appended to each row. A spool is copied for that.
    def computed(columns)
      appended(columns.each_with_index.sum { |values, index| payload(values, @plan.group_expressions[index].type) + values.length * VALUE })
    end

    def appended(bytes)
      return if bytes.zero? || @streamed
      within(@held + bytes)
      reach(@budget ? @held + bytes : bytes)
      @level = bytes
    end

    # Begins the `count` groups of a set, whose keys are `columns`.
    def open(columns, types, count)
      sizes = sizes_of(columns, types, ENTRY + columns.length * VALUE)
      @entries = sizes.is_a?(Array) ? sizes : Array.new(count, sizes)
      @finishing = nil
      @running = []
      @seen = @states = @kept = 0
      @spooled = @entries.sum + count * (ROW - ENTRY)
    end

    # What an aggregate keeps of its inputs, whose arguments are `values` and whose sort keys are `keys`, or
    # nil where it only folds them.
    def inputs(call, values, keys)
      arranged = GroupFootprint.arranged?(call)
      return within_group(call, keys.first) if call.extra[:within_group]
      retained = retained(call, values) if call.value.match?(RETAINING)
      return retained && Inputs.new([retained], []) unless arranged
      types = [*call.extra[:aggregate_order].map { |key, _| key.type }, *call.args.map(&:type)]
      # Several arguments are one row value.
      row = sizes_of([*keys, *values], types, ROW + (keys.length + 1 + (values.length > 1 ? values.length : 0)) * VALUE)
      Inputs.new(@budget ? [ENTRY, row] : [row], [(row if @budget), retained].compact)
    end

    # The values of an aggregate that were new to the `groups` they came to.
    def distinct(call, values, groups)
      # Scratch notes the group and the aggregate with each.
      sizes = sizes_of([values], [call.args.first.type], ENTRY + (@budget ? 3 : 1) * VALUE)
      if @budget then @seen += total(sizes, groups)
      else add(@entries, sizes, groups)
      end
    end

    # Counts the inputs that an aggregate keeps, each of the group in `groups`. It folded `values`, of the
    # groups `folded`, to `results`.
    def keep(call, inputs, groups, values, results, folded)
      images = images(call, folded, values, results) if @budget && call.value.match?(/\Ajsonb?_agg/)
      finished = Array.new(@entries.length, 0) unless inputs.finishing.empty?
      inputs.finishing.each { |sizes| add(finished, sizes, groups) }
      if @budget
        inputs.folding.each { |sizes| @kept += total(sizes, groups) }
        within(@kept)
        if images && finished then images.each_with_index { |bytes, group| finished[group] += bytes }
        elsif images then @kept += images.sum
        end
        within(finished.max || 0) if finished
      else inputs.folding.each { |sizes| add(@entries, sizes, groups) }
      end
      return unless finished
      # In memory a group keeps what each of its aggregates has folded again until it is finished.
      @finishing = @finishing ? @finishing.zip(finished).map { |left, right| @budget ? [left, right].max : left + right } : finished
    end

    # The running values of an aggregate that folded `taken` to `results`, whose decimal sums are `totals`.
    # `groups` are those of the inputs. `packed` is what the values of an aggregate hold as its own fold state
    # packs them.
    def states(call, taken, totals, results, groups = nil, packed = nil)
      return if @budget.nil? || @streamed && @plan.group_keys.empty?
      # One that sorts its inputs has none, and one that keeps them notes whether it has any.
      return @states += @entries.length * VALUE if GroupFootprint.arranged?(call)
      return @states += @entries.length * 2 * VALUE if call.value.match?(RETAINING)
      raise GroupedColumns::Declined if taken&.any? { |value| value.instance_of?(Decimal) && value.coefficient.bit_length > WIDE }
      if packed
        raise GroupedColumns::Declined if @streamed && call.type == 'decimal'
        @varies = true
        return @states += @entries.length * VALUE + packed
      end
      if @streamed && %w[text decimal].include?(call.type)
        raise GroupedColumns::Declined unless taken.all? { |value| value.nil? || value.instance_of?(call.type == 'text' ? String : Decimal) || value.instance_of?(Integer) }
        @running << [call.value, taken, groups]
        @states += payload(results) if %w[min max].include?(call.value)
      elsif call.type == 'decimal' && call.value == 'max'
        raise GroupedColumns::Declined if taken.any? { |value| !value.instance_of?(Decimal) && !value.nil? || value&.coefficient&.negative? }
        @states += payload(results)
      elsif call.type == 'decimal' && call.value != 'min' && totals.nil? && results.any? then raise GroupedColumns::Declined
      end
      @states += @entries.length * GroupFootprint.state(call) + (totals ? payload(totals) : 0)
      @varies = true if totals
    end

    # The rows of the set take the place of its groups: one after another, or where `together` or in scratch
    # all at once. Aggregates that keep something till then have no groups `together`.
    def close(rows, together)
      return close_streamed(rows) if @streamed && @budget
      held = @entries.sum
      if @budget
        states = held + @entries.length * VALUE + @states
        # Totals that shrink may have been larger before.
        within(states + (@varies ? @entries.length * SLACK : 0))
        within(@seen)
        within(@kept)
        within(@spooled)
        held = states + @seen + @kept + @spooled
      end
      level = @level + held
      reach(level)
      sizes = rows.map { |row| LogicalMemory.row_bytes(row) }
      output = sizes.sum
      if @budget
        @output += output
        within(@output)
        reach(level + output)
        @finishing&.each_with_index { |bytes, group| reach((level += sizes[group]) - sizes[group] + bytes) }
      elsif !together
        sizes.each_with_index do |size, group|
          reach(level + @finishing[group]) if @finishing
          reach(level += size - @entries[group])
        end
      end
      @level += output
      reach(@level)
    end

    # Whether there is room for it, once `spare` bytes are given back.
    def fits?(spare = 0) = @engine.query_memory_room?(@most + (@varies ? SLACK : 0) - spare)

    # Reserves the most that was held, and gives it back.
    def account
      owner = @engine.query_memory_owner
      @engine.query_memory_add(owner, @most)
      @engine.query_memory_release(owner)
    end

    private

    # Groups over a scan leave all at once, when their running values have gone.
    def close_streamed(rows)
      whole = @plan.group_keys.empty?
      within(held = whole ? @entries.sum : most_running)
      reach(held)
      output = rows.sum { |row| LogicalMemory.row_bytes(row) }
      within(output)
      reach(output)
    end

    # The most that the entries and running values held, which may have been before the last row.
    def most_running
      fixed = @entries.length * VALUE + @states
      last = @entries.sum + fixed
      return last unless @running.any? { |name, values, _| shrinks?(name, values) }
      sizes = @running.map { |name, values, groups| RunningSizes.of(name, values, groups, @entries.length) }
      changes = sizes.reduce { |left, right| left.zip(right).map(&:sum) }
      # The part that each group has from its first row on.
      constant = (last - @entries.sum - changes.sum) / [@entries.length, 1].max
      opened = level = most = 0
      groups = @running.first.last
      changes.each_with_index do |change, row|
        if groups[row] == opened
          level += @entries[opened] + constant
          opened += 1
        end
        level += change
        most = level if level > most
      end
      most
    end

    # Whether what an aggregate keeps of these values can become shorter.
    def shrinks?(name, values)
      return true if name == 'min' || values.any?(String)
      values.any? { |value| value.instance_of?(Decimal) ? value.coefficient.negative? : value && value.negative? }
    end

    # By how much each row changes what the running value of its group holds beside its slot.
    module RunningSizes
      module_function

      def of(name, values, groups, count)
        return extremes(values, groups, count, name == 'min') if %w[min max].include?(name)
        totals, held = Array.new(count, 0), Array.new(count, 0)
        scales = Array.new(count, 0)
        values.each_with_index.map do |value, row|
          next 0 if value.nil?
          group = groups[row]
          added, scale = value.is_a?(Decimal) ? [value.coefficient, value.scale] : [value, 0]
          gap = scale - scales[group]
          if gap.positive?
            totals[group] *= Decimal.power(gap)
            scales[group] = scale
          elsif gap.negative? then added *= Decimal.power(-gap)
          end
          total = totals[group] += added
          bytes = total.zero? ? 0 : ColumnProgram.groups(total.abs) * MemorySchedule::DECIMAL_GROUP
          bytes - held[group].tap { held[group] = bytes }
        end
      end

      def extremes(values, groups, count, least)
        best, held = Array.new(count), Array.new(count, 0)
        values.each_with_index.map do |value, row|
          next 0 if value.nil?
          group = groups[row]
          other = best[group]
          next 0 unless other.nil? || (least ? (value <=> other).negative? : (value <=> other).positive?)
          best[group] = value
          bytes = LogicalMemory.payload(value)
          bytes - held[group].tap { held[group] = bytes }
        end
      end
    end

    def reach(level) = (@most = level if level > @most)

    def within(bytes) = (raise GroupedColumns::Declined if @budget && bytes > @budget)

    # The values an ordered-set aggregate sorts. Scratch holds those of a percentile a second time as they
    # leave the sort, and those of percentile_cont as floats.
    def within_group(call, values)
      type = call.extra[:aggregate_order].first.first.type
      return Inputs.new([sizes_of([values], [type], VALUE, values)], []) unless @budget
      row = sizes_of([values], [call.value == 'percentile_cont' ? 'f64' : type], ROW + VALUE, values)
      Inputs.new([needed(ENTRY, values), row], call.value == 'mode' ? [row] : [row, row])
    end

    # The arguments of an aggregate that keeps them. In scratch they are a row, and one of JSON keeps the
    # image of its argument, which its result shows.
    def retained(call, values)
      needed = if call.value == 'string_agg' then values.first
               elsif call.value.end_with?('_strict') then values.last
               end
      types = call.args.map(&:type)
      types = types.map { 'boolean' } if @budget && call.value.match?(/\Ajsonb?_agg/)
      sizes_of(values, types, (@budget ? ENTRY + ROW : 0) + values.length * VALUE, needed)
    end

    # What the images of the elements of each group's JSON array hold beside their slots.
    def images(call, groups, values, results)
      elements = GroupedColumns::GroupFolds.counts(nil, groups, results.length)
      present = GroupedColumns::GroupFolds.counts(values, groups, results.length)
      results.each_with_index.map do |result, group|
        next 0 if result.nil?
        next JsonValue.payload(result.value) - result.value.length * VALUE if call.value.start_with?('jsonb')
        nulls = call.value.end_with?('_strict') ? 0 : elements[group] - present[group]
        count = present[group] + nulls
        # Between brackets, with a comma and a space after each but the last. A NULL keeps no image.
        count.zero? ? 0 : result.to_s.bytesize - 2 * count - 4 * nulls
      end
    end

    # `fixed` and the payload of the values in each row, or `fixed` alone where all rows have the same. A row
    # whose `needed` value is NULL has none.
    def sizes_of(columns, types, fixed, needed = nil)
      sizes = nil
      columns.each_with_index do |values, index|
        next if values.nil? || JoinFootprint::SIZELESS.include?(types[index])
        next sizes = values.map { |value| value ? fixed + value.bytesize : fixed } if sizes.nil? && types[index] == 'text'
        sizes ||= Array.new(values.length, fixed)
        row = -1
        values.each do |value|
          row += 1
          sizes[row] += LogicalMemory.payload(value, types[index]) unless value.nil?
        end
      end
      needed ? needed(sizes || fixed, needed) : sizes || fixed
    end

    def needed(sizes, values)
      return sizes unless values.include?(nil)
      sizes = Array.new(values.length, sizes) unless sizes.is_a?(Array)
      sizes.each_with_index.map { |size, row| values[row].nil? ? 0 : size }
    end

    def total(sizes, groups) = sizes.is_a?(Array) ? sizes.sum : sizes * groups.length

    # Adds the sizes of the rows to the totals of their groups.
    def add(totals, sizes, groups)
      unless sizes.is_a?(Array)
        GroupedColumns::GroupFolds.counts(nil, groups, totals.length).each_with_index { |count, group| totals[group] += count * sizes }
        return
      end
      GroupedColumns::GroupFolds.add(sizes, groups, totals)
    end

    def payload(values, type = nil) = LogicalMemory.payloads(values, type)
  end
end
