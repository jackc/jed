# frozen_string_literal: true

module JedNative
  # What the row operators would hold to group rows that are in memory, under a query-memory limit: an entry
  # for each group, what its aggregates keep, and the rows of the groups (memory.md §5, §6.3, §6.6.1). The
  # grouping by column (grouped_columns.rb) adds it up set by set and reserves the most at the end.
  class GroupFootprint
    # What the running value of these holds follows from its type, and for a decimal from the total.
    SUMS = %w[decimal i64 f64].freeze
    SLACK = 256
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
    def self.measures?(engine, plan, spilling)
      !spilling || plan.aggregates.all? do |call|
        next !call.value.include?('_object_agg') && plain_elements?(engine, call.args.first.type) if call.value.match?(RETAINING)
        next true if arranged?(call)
        case call.value
        when 'count' then true
        when 'sum', 'avg' then SUMS.include?(call.type)
        when 'min', 'max' then JoinFootprint::SIZELESS.include?(call.args.first.type) || call.value == 'max' && call.args.first.type == 'decimal'
        else false
        end
      end
    end

    # Whether an aggregate over inputs of that type keeps no shape, and its result shows what they hold.
    def self.plain_elements?(engine, type) = !type.end_with?('[]') && type != 'record' && !engine.send(:composite_type?, type)

    # Whether an aggregate sorts its inputs when its group is finished.
    def self.arranged?(call) = !(call.extra[:aggregate_order] || []).empty?

    # `held` are the bytes of the input, and `budget` what one owner may hold before it moves to scratch, or
    # nil where none does.
    def initialize(engine, plan, held, budget)
      @engine, @plan, @held, @budget = engine, plan, held, budget
      @level = @most = @output = 0
    end

    # Takes the columns of the computed keys, which are appended to each row. A spool is copied for that.
    def computed(columns)
      return if columns.empty?
      bytes = columns.each_with_index.sum { |values, index| payload(values, @plan.group_expressions[index].type) + values.length * VALUE }
      within(@held + bytes)
      reach(@budget ? @held + bytes : bytes)
      @level = bytes
    end

    # Begins the `count` groups of a set, whose keys are `columns`.
    def open(columns, types, count)
      sizes = sizes_of(columns, types, ENTRY + columns.length * VALUE)
      @entries = sizes.is_a?(Array) ? sizes : Array.new(count, sizes)
      @finishing = nil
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
    def states(call, taken, totals, results)
      return unless @budget
      # One that sorts its inputs has none, and one that keeps them notes whether it has any.
      return @states += @entries.length * VALUE if GroupFootprint.arranged?(call)
      return @states += @entries.length * 2 * VALUE if call.value.match?(RETAINING)
      if call.type == 'decimal' && call.value == 'max'
        raise GroupedColumns::Declined if taken.any? { |value| !value.instance_of?(Decimal) && !value.nil? || value&.coefficient&.negative? }
        @states += payload(results)
      elsif call.type == 'decimal' && call.value != 'min' && totals.nil? && results.any? then raise GroupedColumns::Declined
      end
      values = case call.value
               when 'count', 'min', 'max' then 1
               else call.type == 'f64' ? 5 : 2
               end
      @states += @entries.length * (1 + values) * VALUE + (totals ? payload(totals) : 0)
      @varies = true if totals
    end

    # The rows of the set take the place of its groups: one after another, or where `together` or in scratch
    # all at once. Aggregates that keep something till then have no groups `together`.
    def close(rows, together)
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

    # What the values hold beside their slots.
    def payload(values, type = nil)
      return 0 if JoinFootprint::SIZELESS.include?(type) || values.all? { |value| value.nil? || value.instance_of?(Integer) }
      values.sum { |value| value.nil? ? 0 : LogicalMemory.payload(value, type) }
    end
  end
end
