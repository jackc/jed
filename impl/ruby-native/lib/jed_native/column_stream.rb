# frozen_string_literal: true

module JedNative
  # A one-table block whose rows leave as they are found: a computed projection, or any with a LIMIT. A
  # program prepares the output of a run of rows and says what was owed when each row left, so a cursor
  # pays exactly for the rows it has passed. Nothing of a run counts until all of it is known to fit: one
  # that a value or a ceiling would stop is read again row by row. A scan from the end hands the program the
  # values of each run turned round.
  class ColumnStream
    RUN = FoldOrder::CHECKPOINT_ROWS

    # Rows of the scan that were read.
    attr_reader :read

    # Under a limit `inputs` is nil till the `waiting` subqueries have run, each for the first row that asks for it.
    def initialize(engine, plan, columnar, output, inputs, waiting = [])
      @engine, @plan, @columnar, @output, @inputs, @waiting = engine, plan, columnar, output, inputs, waiting
      @skip = plan.offset || 0
      @window = plan.limit && @skip + plan.limit
      @limited = engine.cost_limited?
      @reverse = plan.physical.reverse?
      @read = @passed = 0
      # A LIMIT is mostly met early.
      @step = waiting.any? ? 1 : @window ? @window.clamp(1, RUN) : RUN
    end

    # Reads the batches of one range. False once the LIMIT is met.
    def read_range(source)
      source.each do |batch, first, last|
        kernel, values = program(batch)
        while first < last
          kernel, values = program(batch) if kernel.nil? && @waiting.any? && begin?
          count = [@step, last - first].min
          @step = [@step * 2, RUN].min
          start = @reverse ? last - count : first
          (kernel && run?(kernel, values, start, count)) || row_by_row(batch, start, count)
          return false if @passed == @window
          @reverse ? last = start : first += count
        end
      end
      true
    end

    private

    # Whether the subqueries have run and the program can go on from here.
    def begin?
      return false unless @waiting.all? { |subquery| @engine.subquery_ran?(subquery) }
      @waiting = []
      @inputs = @engine.column_inputs(@columnar)
    end

    def program(batch)
      return if @inputs.nil?
      columns = @columnar.layout(false).ordinals.map { |ordinal| batch.column(ordinal) }
      return if columns.include?(nil)
      dense = !@inputs.include?(nil) && columns.all?(&:dense)
      [@columnar.kernel(dense), @columnar.layout(dense).ordinals.map { |ordinal| batch.column(ordinal).values }]
    end

    def run?(kernel, values, first, count)
      return prepared?(kernel, values, first, count) unless @reverse
      turned = values.map { |column| column.instance_of?(Array) ? column[first, count].reverse! : Array.new(count) { |index| column[first + count - 1 - index] } }
      prepared?(kernel, turned, 0, count)
    end

    # A run that is read again takes back what its values allocated.
    def prepared?(kernel, values, first, count)
      mark = @engine.values_mark
      done = prepare(kernel, values, first, count, mark.first)
    ensure
      @engine.rewind_values(mark) unless done
    end

    def prepare(kernel, values, first, count, allocated)
      state, prices, rows = [0, 0, 0, 0], [], []
      begin
        return false unless kernel.call(values, first, first + count, @inputs, state, prices, rows)
      rescue Error
        return false
      end
      total, visited = state[ColumnProgram::FILTERING] + count, count
      kept = rows.length
      if @window && @passed + kept >= @window
        kept = @window - @passed
        visited = prices[2 * kept - 1] - first + 1
        total = prices[2 * kept - 2] + visited
      end
      # Values past the LIMIT are not to count.
      return false if visited < count && @engine.scalar_bytes != allocated
      dropped = (@skip - @passed).clamp(0, kept)
      total += kept - dropped
      return false if @limited && total >= @engine.cost_headroom
      @passed += kept
      @read += visited
      total -= deliver(rows, prices, first, dropped, kept)
      @engine.debit(total)
      true
    end

    # Hands over the rows past the OFFSET. Answers what they paid.
    def deliver(rows, prices, first, dropped, kept)
      return 0 if dropped == kept
      paid = 0
      owed = Array.new(kept - dropped) do |index|
        at = 2 * (dropped + index)
        spent = prices[at] + prices[at + 1] - first + 2 + index
        price = spent - paid
        paid = spent
        price
      end
      @output.stream(dropped.zero? && kept == rows.length ? rows : rows[dropped...kept], owed)
      paid
    end

    def row_by_row(batch, first, count)
      filter = @plan.residual_filter
      (@reverse ? (first + count - 1).downto(first) : first...first + count).each do |slot|
        filter ? @engine.charge_checked : @engine.charge
        @read += 1
        row = batch.row(slot)
        next if filter && @engine.evaluate(filter, row) != true
        @passed += 1
        @output.project(row) if @passed > @skip
        return if @passed == @window
      end
    end
  end

  module PlanColumns
    # Streams a block from columns, or answers nil when its rows have to be read one by one.
    def stream_columns(plan, output, covered)
      return if covered || plan.distinct || plan.distinct_on || plan.physical.index_order
      access = plan.physical.accesses.first || PlanAccess::FULL
      return unless %i[full primary primary_interval].include?(access.kind)
      # A row that OFFSET drops is not projected.
      return if plan.offset&.positive? && plan.projections.any? { |expression| uncollated(expression).kind != :column }
      columnar = column_plan(plan) or return
      stored = plan.relations.first.stored
      ranges = primary_ranges(stored, access)
      return if ranges.any?(&:point?)
      ranges = ranges.reverse if plan.physical.reverse?
      sources = ranges.map { |range| ColumnSource.open(stored, [range], reverse: plan.physical.reverse?) }
      return if sources.include?(nil)
      inputs = column_inputs(columnar)
      waiting = inputs ? [] : subqueries_to_run(columnar)
      return if inputs.nil? && waiting.empty?
      stream = ColumnStream.new(self, plan, columnar, output, inputs, waiting)
      ranges.each_with_index do |range, index|
        charge_primary_range(stored, range, touched_ordinals(plan, 0))
        read = stream.read
        open = stream.read_range(sources[index])
        @paths&.add(range.low || range.high ? 'scan/range' : 'scan/stream', stream.read - read, PathCapture.built(stored))
        break unless open
      end
      @paths&.filter(stream.read) if plan.residual_filter
      true
    end
  end
end
