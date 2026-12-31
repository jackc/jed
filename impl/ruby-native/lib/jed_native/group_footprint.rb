# frozen_string_literal: true

module JedNative
  # What the row operators would hold to group rows that are in memory, under a query-memory limit: an entry
  # for each group, what its aggregates keep, and the rows of the groups (memory.md §5, §6.3, §6.6.1). The
  # grouping by column (grouped_columns.rb) adds it up set by set and reserves the most at the end.
  class GroupFootprint
    # What the running value of these holds follows from its type, and for a decimal from the total.
    SUMS = %w[decimal i64 f64].freeze
    SLACK = 256

    # Whether it knows what the block would hold. A `spilling` one measures the running values as well,
    # where the least or greatest value so far may shrink. The greatest decimal does not if none is negative.
    def self.measures?(engine, plan, spilling)
      plan.aggregates.all? do |call|
        next false if call.extra[:within_group] || (call.extra[:aggregate_order] || []).any? || engine.aggregate_retention(call)
        next true unless spilling
        case call.value
        when 'count' then true
        when 'sum', 'avg' then SUMS.include?(call.type)
        when 'min', 'max' then JoinFootprint::SIZELESS.include?(call.args.first.type) || call.value == 'max' && call.args.first.type == 'decimal'
        else false
        end
      end
    end

    # `held` are the bytes of the input, and `budget` what one owner may hold before it moves to scratch, or
    # nil where none does.
    def initialize(engine, plan, held, budget)
      @engine, @plan, @held, @budget = engine, plan, held, budget
      @level = @most = @output = 0
    end

    # Takes the columns of the computed keys, which are appended to each row. A spool is copied for that.
    def computed(columns)
      return if columns.empty?
      bytes = columns.each_with_index.sum { |values, index| payload(values, @plan.group_expressions[index].type) + values.length * MemorySchedule::VALUE }
      within(@held + bytes)
      reach(@budget ? @held + bytes : bytes)
      @level = bytes
    end

    # Begins the groups of a set, whose keys are `keys`.
    def open(keys)
      @entries = keys.map { |key| MemorySchedule::ENTRY + @engine.query_memory_key_bytes(@engine.grouping_key(key)) }
      @seen = @states = 0
      @spooled = keys.sum { |key| LogicalMemory.row_bytes(key) } if @budget
    end

    # The values that were new to the `groups` they came to.
    def distinct(values, groups)
      # Scratch notes the group and the aggregate with each.
      if @budget
        @seen += values.length * (MemorySchedule::ENTRY + 3 * MemorySchedule::VALUE) + payload(values)
      else
        values.zip(groups) { |value, group| @entries[group] += MemorySchedule::ENTRY + LogicalMemory.value_bytes(value) }
      end
    end

    # The running values of an aggregate that folded `taken` to `results`, whose decimal sums are `totals`.
    def states(call, taken, totals, results)
      return unless @budget
      if call.type == 'decimal' && call.value == 'max'
        raise GroupedColumns::Declined if taken.any? { |value| !value.instance_of?(Decimal) && !value.nil? || value&.coefficient&.negative? }
        @states += payload(results)
      elsif call.type == 'decimal' && call.value != 'min' && totals.nil? && results.any? then raise GroupedColumns::Declined
      end
      values = case call.value
               when 'count', 'min', 'max' then 1
               else call.type == 'f64' ? 5 : 2
               end
      @states += @entries.length * (1 + values) * MemorySchedule::VALUE + (totals ? payload(totals) : 0)
      @varies = true if totals
    end

    # The rows of the set take the place of its groups: one after another, or where `together` or in scratch
    # all at once.
    def close(rows, together)
      held = @entries.sum
      if @budget
        states = held + @entries.length * MemorySchedule::VALUE + @states
        # Totals that shrink may have been larger before.
        within(states + (@varies ? @entries.length * SLACK : 0))
        within(@seen)
        within(@spooled)
        held = states + @seen + @spooled
      end
      reach(@level + held)
      sizes = rows.map { |row| LogicalMemory.row_bytes(row) }
      @output += sizes.sum
      if @budget
        within(@output)
        reach(@level + held + sizes.sum)
      elsif !together
        level = @level + held
        sizes.each_with_index { |size, group| reach(level += size - @entries[group]) }
      end
      @level += sizes.sum
      reach(@level)
    end

    def fits? = @engine.query_memory_room?(@most + (@varies ? SLACK : 0))

    # Reserves the most that was held, and gives it back.
    def account
      owner = @engine.query_memory_owner
      @engine.query_memory_add(owner, @most)
      @engine.query_memory_release(owner)
    end

    private

    def reach(level) = (@most = level if level > @most)

    def within(bytes) = (raise GroupedColumns::Declined if @budget && bytes > @budget)

    # What the values hold beside their slots.
    def payload(values, type = nil)
      return 0 if values.all? { |value| value.nil? || value.instance_of?(Integer) }
      values.sum { |value| value.nil? ? 0 : LogicalMemory.payload(value, type) }
    end
  end
end
