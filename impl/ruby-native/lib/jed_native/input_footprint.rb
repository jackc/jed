# frozen_string_literal: true

module JedNative
  # What the row operators hold of a block's one table while a program reads it by column, under a query-memory
  # limit: all of its rows, before the filter tests the first, and then those that pass. Each row that fails
  # gives its bytes back, but where the statement may spill the others are copied, even without a filter. The
  # table of a hashed EXISTS joins them when the first row asks for it (memory.md §5, §6.6). The columns tell
  # all of this in totals, and the most is reserved at the end.
  class InputFootprint
    # nil where only the rows would tell what the `expressions` of each hold.
    def self.of(engine, plan, spilling, expressions)
      input = new(engine, plan, spilling)
      input if expressions.all? { |expression| input.known?(expression) }
    end

    # Where a program puts the slots of the rows that pass, if their values have sizes.
    attr_reader :slots
    # What all rows of the scan hold.
    attr_reader :scanned

    def initialize(engine, plan, spilling)
      @engine, @plan = engine, plan
      @copied, @room = spilling, engine.query_memory_room
      @room = engine.work_mem if @copied && engine.work_mem < @room
      @row = engine.slots_bytes(plan, 0)
      @ordinals = engine.touched_ordinals(plan, 0).reject { |ordinal| JoinFootprint::SIZELESS.include?(plan.relations.first.columns[ordinal][:type]) }
      # What the values of each column hold in the rows that pass, beside their slots.
      @payloads = @ordinals.to_h { |ordinal| [ordinal, 0] }
      @slots = [] if plan.residual_filter && !@ordinals.empty?
      @tables, @entries = [], 0
    end

    def known?(expression) = JoinFootprint::SIZELESS.include?(expression.type) || expression.kind == :column && expression.value < @plan.input_width

    # Measures the rows of the scan. False where a value has no typed form, or they would not all stay in memory.
    def open(source)
      @source = source
      @scanned = bytes(source.length, @room) or return false
      @scanned <= @room && tells_tables?
    end

    # Tells that all rows were reserved beside the subqueries that the first of them asked for.
    def begun = @begun = true

    # What a row that fails gives back before the next is tested.
    def given_back(row)
      return 0 if @copied
      @row + @ordinals.sum { |ordinal| LogicalMemory.payloads([row[ordinal]], @plan.relations.first.columns[ordinal][:type]) }
    end

    # Follows `run`, which is about to begin.
    def follow(run)
      @run = run
      @engine.unbuilt_probes(@plan).each_value { |probe| probe.input = self }
    end

    # Notes the table of an EXISTS that `row` of the batch at hand asked for first.
    def table(row, held)
      @entries += held
      @tables << @scanned - bytes(@run.reached(row)) + @entries unless @copied
    end

    # Takes the rows of the last run that pass.
    def pass(batch)
      return unless @slots
      @ordinals.each { |ordinal| @payloads[ordinal] += batch.column(ordinal).payload_at(@slots) }
      @slots.clear
    end

    # What the `count` rows that pass hold.
    def kept(count) = count * @row + @payloads.each_value.sum

    # Whether the columns `slots` have all the values that hold something beside their own slot.
    def shown?(slots) = (@ordinals - slots).empty?

    # What those values hold in rows of these columns.
    def shown(rows, slots)
      @ordinals.sum do |ordinal|
        place = slots.index(ordinal)
        LogicalMemory.payloads(rows.map { |row| row[place] })
      end
    end

    # What the values of expressions over those rows hold.
    def values(count, expressions)
      expressions.sum { |expression| count * MemorySchedule::VALUE + (JoinFootprint::SIZELESS.include?(expression.type) ? 0 : @payloads.fetch(expression.value)) }
    end

    # Reserves the rows for `owner`, and gives those back that do not pass: `kept` bytes are left. nil where they
    # do not fit. The tables are held already.
    def hold(kept, owner = @engine.query_memory_owner)
      most = (@copied ? @scanned + @entries + kept : [(@begun ? kept : @scanned), *@tables].max) - @entries
      return unless @engine.query_memory_room?(most)
      @engine.query_memory_add(owner, most)
      @engine.query_memory_release(owner, most - kept)
      owner
    end

    private

    # Whether it can tell what is left when a row asks for the table of an EXISTS. That is so where the EXISTS is a
    # condition of its own: the rows before the first that asks have then all failed.
    def tells_tables?
      return true if @copied || (probes = @engine.unbuilt_probes(@plan)).empty?
      steps = ColumnScans::ScanPlan.steps(@plan.residual_filter).grep(Expression)
      probes.each_key.all? { |node| steps.any? { |step| step.equal?(node) || step.kind == :unary && step.value == 'not' && step.args[0].equal?(node) } }
    end

    # What the first `count` rows of the scan take up, or nil where that is not known or more than `most`. Of the
    # whole scan it also tells the columns apart, whose rows all pass where there is no filter.
    def bytes(count, most = nil)
      total = count * @row
      return if most && total > most
      return total if @ordinals.empty?
      @source.each do |batch, first, last|
        last = first + count if last - first > count
        count -= last - first
        @ordinals.each do |ordinal|
          payload = (batch.column(ordinal) or return).payload(first, last - first)
          total += payload
          @payloads[ordinal] += payload if most && @slots.nil?
        end
        return if most && total > most
        break if count.zero?
      end
      total
    end
  end
end
