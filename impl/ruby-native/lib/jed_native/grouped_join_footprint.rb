# frozen_string_literal: true

module JedNative
  # What the grouped join of the row lanes would hold (plan_grouped_join.rb), for a fold by column in a
  # statement that may spill under a query-memory limit. That join keeps no joined rows. It builds its tables
  # one after another, then keeps the matches of keys it has seen, or where only keys are read counts equal
  # ones before it looks them up. Its groups grow beside that (memory.md §6.6).
  class GroupedJoinFootprint < JoinFootprint
    # The rows of a relation that something matched, in the order of their first match.
    class Matches
      attr_reader :side, :positions

      def initialize
        @seen, @positions = [], []
      end

      def marks? = false

      def take(_frame, side, positions, _picks, _fresh)
        @side = side
        positions.each do |position|
          next if @seen[position]
          @positions << position
          @seen[position] = true
        end
      end
    end

    # `counted` says how many keys may wait to be looked up, or is zero where each row does that by itself.
    def initialize(engine, plan, definitions, account, budget, probes, counted)
      super(engine, plan, definitions, probes.map { true }, probes.map { false }, account, budget)
      @probes, @counted = probes, counted
      @keys, @read = {}, 0
    end

    def begin(inputs)
      super
      @stages = @probes.map { Matches.new }
    end

    # The first relation is not kept.
    def scan(index, frame, offset)
      return super unless index == @order[0]
      @read += frame.length
      frame.column(@probes[0].key.left).values.each { |key| @keys[key] = true } if @counted.positive?
    end

    def scanned(index, count, payload)
      return super unless index == @order[0]
      JoinFrames.decline if @counted.positive?
    end

    def leave(_frame) = nil
    def lookups? = true

    def fold_peak(rows, _keys, states, entries, shrunk)
      output = rows.sum { |row| LogicalMemory.row_bytes(row) }
      inputs = @order.drop(1).map { |index| @scanned[index] }
      JoinFrames.decline if [*inputs, *@tables, states + shrunk, entries, output].max > @budget
      level = most = 0
      @tables.each_with_index do |table, step|
        most = [most, level + inputs[step] + table].max
        level += table
      end
      level += @counted.positive? ? counted(level, states + entries) : lookups
      most = [most, level + states + entries, states + entries + output].max
      # How many matches were kept when the groups held the most is not known.
      JoinFrames.decline if most > @room || shrunk.positive? && level + states + entries + shrunk > most
      most
    end

    private

    # What the kept matches hold, which must all find room.
    def lookups
      bytes = @stages.each_with_index.sum do |stage, step|
        next 0 if stage.positions.empty?
        sizes = matched_sizes(stage, step)
        stage.positions.length * PlanGroupedJoin::JoinLookups::ENTRY + sizes.sum
      end
      JoinFrames.decline if bytes > [PlanGroupedJoin::JoinLookups::LIMIT, @budget].min
      bytes
    end

    def matched_sizes(stage, step)
      index = @order[step + 1]
      sizes = payload(index, 0).each(stage.side, row(@plan.relations[index].width))
      sizes.is_a?(Array) ? sizes.values_at(*stage.positions) : Array.new(stage.positions.length, sizes)
    end

    # What the waiting keys hold, all of which are looked up at once. The row that a key finds is held for a
    # moment before its group may grow, so that counts where `groups` are complete.
    def counted(level, groups)
      held = @counted * PlanGroupedJoin::PARTIAL_BYTES
      JoinFrames.decline if @probes.length > 1 || @keys.length >= @counted && @read > @counted || level + held > @room
      stage = @stages[0]
      return held if stage.positions.empty?
      relation = @plan.relations[@order[1]]
      columns = @plan.group_sets.first.map do |slot|
        slot = @probes[0].key.right unless relation.range.cover?(slot)
        stage.side.values(slot - relation.offset, stage.positions)
      end
      known, grown, most = {}, 0, 0
      matched_sizes(stage, 0).zip(columns.transpose) do |size, key|
        most = [most, grown + size].max
        next if known.key?(key)
        known[key] = true
        grown += MemorySchedule::ENTRY + key.sum { |value| LogicalMemory.value_bytes(value) } + LogicalMemory.row_bytes(key) +
                 MemorySchedule::VALUE * (1 + 2 * @plan.aggregates.length)
      end
      JoinFrames.decline unless grown == groups
      held + [most - groups, 0].max
    end
  end
end
