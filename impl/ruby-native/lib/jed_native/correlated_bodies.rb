# frozen_string_literal: true

module JedNative
  # Runs the body of a correlated subquery for one enclosing row after another. A body over one base table
  # that filters, projects or folds without groups needs none of the setup of a block: its rows are looked
  # up, one program runs over them (column_program.rb), and what they owe is paid at once. Where a block does
  # more than that with its rows, such as grouping them, the program finds the rows and the later stages of
  # the block take them from memory, if they are few. Anything else, and any run that meets an error or a
  # ceiling, goes through the ordinary block (plan_execution.rb).
  #
  # Under a query-memory limit, what the block of a body with one program would hold at once follows from the
  # rows that are read and kept, and is held for a moment instead. Where later stages take the rows, those
  # that an index finds are reserved for them, and the stages reserve the rest themselves.
  class CorrelatedBody
    # The most rows a program takes in one call.
    RUN = FoldOrder::CHECKPOINT_ROWS
    # No unit of cost reads more bytes than this.
    PAGE = 8192

    # A block this can run, or nil.
    def self.open(engine, plan, staged: false)
      return unless plan.is_a?(QueryPlan::SelectPlan) && plan.relations.length == 1 && !plan.contradiction?
      return if plan.physical.ordered? || !plan.physical.existence.empty?
      staged ||= !whole?(engine, plan)
      return if staged && !gathers?(engine, plan)
      return if expressions(engine, plan).any? { |expression| ColumnProgram.uncalled?(expression) }
      lookup = Lookup.open(engine, plan) or return
      body = new(engine, plan, lookup, staged)
      body if body.runs?
    end

    # Whether one program does all that the block does.
    def self.whole?(engine, plan)
      return false if plan.distinct || plan.distinct_on || plan.having
      return false unless plan.windows.empty? && plan.group_keys.empty? && plan.groupings.empty?
      # A sort carries finished rows.
      return !plan.aggregate && plan.order.none?(&:collation) && engine.bare_projections?(plan) if plan.sorted?
      return false if plan.limit || plan.offset
      !plan.aggregate || plan.group_sets == [[]] && !plan.aggregates.empty? && plan.aggregates.all? { |call| engine.lane_aggregate?(call) }
    end

    # Whether the later stages can take its rows from memory, and can run again after an error.
    def self.gathers?(engine, plan)
      return false unless plan.relations.first.base?
      access = plan.physical.accesses.first || PlanAccess::FULL
      return false if access.count_only || access.fold_column || access.kind == :full && plan.relations.first.stored[:rows].length > RUN
      return false if plan.distinct_on || plan.physical.nearest || !plan.windows.empty? || !(plan.aggregate || plan.sorted? || plan.distinct && plan.limit.nil?)
      plan.aggregates.none? { |call| call.extra[:within_group] || call.extra[:host_aggregate] } &&
        expressions(engine, plan).none? { |expression| engine.volatile_expression?(expression) }
    end

    # What a block evaluates for its rows and groups.
    def self.expressions(engine, plan)
      [plan.filter, plan.having, *plan.projections, *plan.order_expressions, *plan.group_expressions, *engine.fold_inputs(plan.aggregates)].compact
    end

    def initialize(engine, plan, lookup, staged)
      @plan, @lookup, @staged = plan, lookup, staged
      access = plan.physical.accesses.first || PlanAccess::FULL
      # The rows an exact range finds are not tested again (plan_aggregates.rb).
      @counts, @folds_entries = access.count_only, access.fold_column
      @exact = @counts || @folds_entries
      @filter = plan.residual_filter unless @exact
      @width = engine.fold_width(plan.aggregates) if plan.aggregate && !staged
      @outputs = if staged then input_columns(plan)
                 # The keys of a sort leave after the columns of a row.
                 elsif plan.sorted? then plan.projections + engine.sort_key_expressions(plan)
                 else plan.projections
                 end
      @slots = @outputs.map(&:value) if @outputs.all? { |expression| expression.kind == :column }
      @asked = @failures = 0
      @reads = Recall.reads(engine, plan)
      @footprint = if staged then GatheredFootprint.open(plan, access)
                   elsif !plan.relations.first.base? then WorkingFootprint.open(plan)
                   else (@width ? BodyFootprint : RowsFootprint).open(plan, access, @exact)
                   end
      # Bare columns need no program.
      @bare = (staged || !plan.aggregate) && @filter.nil? && !@slots.nil?
    end

    # A row of the relation, with NULL for each column that the block does not read.
    def input_columns(plan)
      touched = plan.touched.first
      plan.relations.first.stored[:columns].each_with_index.map do |column, ordinal|
        touched[ordinal] ? Expression.new(kind: :column, type: column[:type], value: ordinal) : Expression.new(kind: :literal, type: 'boolean', value: nil)
      end
    end

    # The nodes whose values a run depends on (Recall).
    attr_reader :reads

    # An index range that is counted or folded widens at an end that no key equals.
    def runs?
      return true unless @exact
      access = @plan.physical.accesses.first
      @plan.aggregate && access.range.nil? && @lookup.is_a?(IndexLookup) && (!@counts || @plan.aggregates.all? { |call| call.args.first.kind == :star })
    end

    # Whether `held` tells what the block would hold.
    def accountable? = !@footprint.nil?

    # The body under a query-memory limit. Where one program cannot tell what the block would hold, or only
    # within bounds that keep being too wide, the later stages of the block take the rows and reserve it.
    def accounted(engine)
      return self if @staged || accountable? && !hopeless?
      @accounted = CorrelatedBody.open(engine, @plan, staged: true) || self if @accounted.nil?
      @accounted
    end

    # The most that the block would have held at once in the last run, or more where that is not `exact`.
    attr_reader :held

    def exact? = @footprint.nil? || @footprint.exact

    # The rows of the body for the enclosing row, paid for. Throws where the block has to run.
    def rows(engine)
      # The body stays with its plan, and the statement before may have run under a query-memory limit.
      @held = nil
      @footprint.begin(engine.cost_limited?) if @footprint && engine.accounts_memory?
      return count_entries(engine) if @counts
      return copy(engine) if @bare
      compute(engine, @columnar)
    end

    # Whether the body can run now. Its program is made once it was asked for so many rows that it pays.
    def ready?(engine)
      return true if @bare || @counts
      @asked += 1
      return false if @asked < WORTHWHILE && !engine.compiles_at_once?
      @columnar ||= BodyProgram.new(engine, @plan, @filter, @outputs, folds: !@width.nil?)
      ready = @columnar.ready?(engine) { true }
      @failures = MAX_FAILURES if @columnar.unsupported?
      ready
    end
    WORTHWHILE = 8

    # Notes how a run ended.
    def ran(finished) = @failures = finished ? 0 : @failures + 1

    # A body that keeps failing, or has no program, is left to its block.
    def hopeless? = @failures >= MAX_FAILURES
    MAX_FAILURES = 8

    private

    # Pays what a run owes. A ceiling it would reach is left to the row lanes.
    def settle(engine, owed)
      JoinFrames.decline if engine.cost_limited? && owed >= engine.cost_headroom
      engine.debit(owed)
    end

    def copy(engine)
      rows = []
      owed = scan(engine) do |side, first, last|
        slots = (first...last).to_a
        columns = @slots.map { |slot| side.values(slot, slots) }
        columns.length == 1 ? columns[0].each { |value| rows << [value] } : rows.concat(columns.transpose)
      end
      leave(engine, rows, owed)
    end

    def compute(engine, columnar)
      inputs = engine.column_inputs(columnar) or JoinFrames.decline
      state, rows = columnar.state, []
      owed = scan(engine) { |side, first, last| run(columnar, side, first, last, inputs, state, rows) }
      owed += state[ColumnProgram::FILTERING]
      return leave(engine, rows, owed) unless @width
      JoinFrames.decline if engine.unbounded_sum?(columnar, state)
      owed += state[ColumnProgram::FOLDING] + state[ColumnProgram::KEPT] * @width
      finish(engine, columnar.folds.map { |fold| engine.fold_result(fold, state) }, owed, state[ColumnProgram::KEPT])
    end

    # Yields the rows of the body in parts, and answers what reading them owes.
    def scan(engine)
      room = engine.cost_headroom if engine.cost_limited?
      total = found = 0
      @lookup.each(engine) do |side, first, last, owed|
        total += owed
        JoinFrames.decline if room && total >= room
        JoinFrames.decline if @staged && ((found += last - first) > RUN || engine.spill_available? && total * PAGE > engine.work_mem)
        next if first >= last
        @footprint.read(side, first, last) if @footprint && engine.accounts_memory?
        yield side, first, last
      end
      total
    rescue Error
      # The block runs again and reports it.
      JoinFrames.decline
    end

    def run(columnar, side, first, last, inputs, state, rows)
      columns = columnar.layout(false).ordinals.map { |ordinal| side.column(ordinal) }
      JoinFrames.decline if columns.include?(nil)
      dense = !inputs.include?(nil) && columns.all?(&:dense)
      values = columnar.layout(dense).ordinals.map { |ordinal| side.column(ordinal).values }
      kernel = columnar.kernel(dense)
      while first < last
        stop = [first + RUN, last].min
        kernel.call(values, first, stop, inputs, state, nil, rows) or JoinFrames.decline
        first = stop
      end
    end

    # Orders the rows of a projection, and pays for them with what reading them owes.
    def leave(engine, rows, owed)
      return stages(engine, rows, owed) if @staged
      found = rows.length
      if @plan.sorted?
        keep, width = @plan.physical.top_k, @plan.projections.length
        owed += rows.length * engine.order_units(keep) * CostSchedule::ORDER_WORK
        keys = @plan.order.each_with_index.map do |order, index|
          values = rows.map { |row| row[width + index] }
          owed += KeyOrder.key_units(values)
          KeyOrder::Key.new(KeyOrder.codes(values) || JoinFrames.decline, order.descending, order.nulls_first)
        end
        chosen = engine.row_window(@plan, KeyOrder.permutation(keys, keep))
        replaced = chosen.any? { |number| number >= chosen.length }
        rows = chosen.map { |number| rows[number].first(width) }
      end
      if engine.accounts_memory?
        JoinFrames.decline unless @footprint.fits_heap?(engine)
        taken = engine.query_memory_rows_bytes(rows, @plan.columns)
        @held = @footprint.most(found, rows.length, replaced, taken, engine.spill_available? && engine.work_mem, engine.query_memory_free)
        JoinFrames.decline unless engine.query_memory_room?(@held)
      end
      settle(engine, owed + rows.length)
      rows
    end

    # What the later stages of the block make of its rows.
    def stages(engine, rows, owed)
      settle(engine, owed)
      if engine.accounts_memory? then rows, @held = engine.reserved_stages(@plan, rows, @footprint.found)
      else rows = engine.gathered_stages(@plan, rows)
      end
      JoinFrames.decline if engine.cost_limited? && engine.cost_headroom <= 0
      rows
    rescue Error
      JoinFrames.decline
    end

    # The one row of a fold.
    def finish(engine, results, owed, kept = 0)
      row = if @slots then results.values_at(*@slots)
            else @plan.projections.map { |expression| engine.evaluate_apart(expression, results).tap { owed += engine.apart } }
            end
      if engine.accounts_memory?
        @held = @footprint.most(kept, results, row, engine.spill_available? && engine.work_mem, engine.query_memory_free)
        JoinFrames.decline unless engine.query_memory_room?(@held)
      end
      settle(engine, owed + 1)
      [row]
    rescue Error
      JoinFrames.decline
    end

    # Entries that are only counted share the read of a block (cost.md §3).
    def count_entries(engine)
      pages, entries = @lookup.count(engine)
      owed = pages ? pages + (entries + PlanAggregates::INDEX_ENTRY_BLOCK - 1) / PlanAggregates::INDEX_ENTRY_BLOCK * (1 + @width) : 0
      finish(engine, Array.new(@width, entries || 0), owed)
    end

    # The bytes of the rows that a body finds.
    class FoundRows
      # Whether the last answer had no bounds.
      attr_reader :exact

      # A block that `scans` its table gathers the rows as well once it can meet a ceiling, since a filter that
      # reads the row around it is not on the allowlist of the column lanes (cost.md §6.1).
      def initialize(plan, gathers:, scans:)
        @indexed, @scans = gathers, scans
        relation, touched = plan.relations.first, plan.touched.first
        @row = MemorySchedule::ROW + relation.width * MemorySchedule::VALUE
        @sized = relation.columns.each_index.select { |slot| touched[slot] && !JoinFootprint::SIZELESS.include?(relation.columns[slot][:type]) }
      end

      def begin(limited)
        @gathers = @indexed || @scans && limited
        @found = @largest = @read = 0
      end

      def read(side, first, last)
        return unless measures?
        @read += last - first
        @found += (last - first) * @row
        return if @sized.empty?
        columns = @sized.map do |slot|
          next side.sizes(slot) if side.is_a?(JoinFrames::FoundRows)
          side.values(slot, (first...last).to_a).map { |value| value.nil? ? 0 : LogicalMemory.payload(value) }
        end
        sizes = columns.length == 1 ? columns[0] : columns.transpose.map(&:sum)
        @found += sizes.sum
        @largest = [@largest, sizes.max].max
      end

      def fits_heap?(_engine) = true

      private

      # The least and the most that `count` of the rows hold.
      def some(count)
        count == @read ? [@found, @found] : [count * @row, [@found, count * (@row + @largest)].min]
      end

      # The most of two bounds. Between them it does not matter below `free`, what the statement has held
      # before beside what it holds now, and is declined above it.
      def bounded(least, most, free)
        @exact = most == least
        JoinFrames.decline unless @exact || most <= free
        most
      end
    end

    # What a block holds that gathers the rows an index finds, for later stages.
    class GatheredFootprint < FoundRows
      def self.open(plan, access) = (new(plan, gathers: true, scans: false) if access.kind == :secondary)

      attr_reader :found

      # The stages reserve what they hold as they hold it.
      def exact = true

      private

      def measures? = true
    end

    # What a block holds at once that projects the rows it finds, and may sort them. Rows found through an
    # index are gathered first. Those that pass the filter wait beside the finished ones, as whole rows, or
    # as the values that leave where a scan is not sorted. Constants need no row.
    class RowsFootprint < FoundRows
      def self.open(plan, access, exact)
        projections = plan.projections
        constant = projections.all? { |expression| expression.kind == :literal }
        # Computed sort keys are held beside every row.
        return if exact || plan.offset || plan.sorted? && (constant || !plan.order_expressions.empty?)
        columns = projections.all? { |expression| expression.kind == :column }
        return if columns && projections.map(&:value).uniq.length != projections.length
        new(plan, constant, columns, access.kind == :secondary)
      end

      def initialize(plan, constant, columns, indexed)
        super(plan, gathers: indexed, scans: !plan.sorted? && !plan.filter.nil?)
        @plan, @constant, @columns, @sorted = plan, constant, columns, plan.sorted?
      end

      # Whether a sort with a LIMIT keeps its rows in a heap. One wider than a share of the memory there is goes to
      # a sorter, which holds all rows that follow and may then leave no room for the result (spill.md §4.1).
      def fits_heap?(engine)
        return true if @gathers || !@sorted || @plan.physical.top_k.nil? || engine.heap_fits?(@plan)
        widest = engine.heap_width(@plan)
        !widest.nil? && @row + @largest <= widest
      end

      # `kept` rows passed the filter, `left` of them leave, and those take `taken` bytes. A sort that keeps
      # the first few has `replaced` one of them if a later row is among those that leave.
      def most(kept, left, replaced, taken, budget, free)
        @exact = true
        # Computed values leave as they are made, for one row after another.
        return taken if @constant || !@columns && !@sorted
        return 2 * taken - left * MemorySchedule::ROW unless @gathers || @sorted
        least, most = some(left)
        JoinFrames.decline if budget && @found + most + taken > budget
        if @gathers
          least, most = [least, most].map { |rows| [@found, rows + taken].max }
        else
          # A row that is replaced goes once the next one is there.
          most = [most + taken, replaced ? (left + 1) * (@row + @largest) : 0].max
          least = [least + taken, replaced ? (left + 1) * @row : 0].max
        end
        bounded(least, most, free)
      end

      private

      def measures? = @sorted || @columns && @gathers
    end

    # What a block holds at once that projects the rows of a common table: a reference to each of them, and
    # then those that pass the filter beside the finished rows.
    class WorkingFootprint < FoundRows
      def self.open(plan) = (new(plan) unless plan.aggregate || plan.sorted?)

      def initialize(plan) = super(plan, gathers: false, scans: false)

      def most(kept, _left, _replaced, taken, _budget, free)
        least, most = some(kept)
        bounded([@found, least + taken].max, [@found, most + taken].max, free)
      end

      private

      def measures? = true
    end

    # What the block of a fold without groups holds at once. One that folds a range of the table, or the
    # entries of an index, holds its group and then the row it makes of it. One that looks rows up through an
    # index gathers them first, and keeps those that pass the filter, which are copied in a statement that
    # may spill.
    class BodyFootprint < FoundRows
      # What the state of a fold may take in such a statement, and the group beside its folds.
      STATE, GROUP = 256, 128

      def self.open(plan, access, exact)
        arguments = plan.aggregates.map { |call| call.args.first }.reject { |argument| argument.kind == :star }
        # A text could be held in the group while an index is folded.
        return if exact && arguments.any? { |argument| !JoinFootprint::SIZELESS.include?(argument.type) }
        # Rows whose arguments or FILTER are computed are gathered as well.
        gathers = access.kind == :secondary || !arguments.all? { |argument| argument.kind == :column } || plan.aggregates.any? { |call| call.extra[:filter_expr] }
        new(plan, scans: !exact && !gathers, gathers: !exact && gathers)
      end

      def initialize(plan, scans:, gathers:)
        super(plan, gathers: gathers, scans: scans)
        # The running values have one size where they are neither decimals nor texts, of columns.
        @fixed = plan.aggregates.all? { |call| JoinFootprint::SIZELESS.include?(call.type) && %i[column star].include?(call.args.first.kind) }
        @states = @fixed ? MemorySchedule::ENTRY + MemorySchedule::VALUE + MemorySchedule::ROW + plan.aggregates.sum { |call| GroupFootprint.state(call) } : GROUP + plan.aggregates.length * STATE
      end

      # `budget` is what one owner holds before it moves to scratch, if any does. The answer has bounds where
      # the sizes of the kept rows or of the states would tell.
      def most(kept, results, row, budget, free)
        group = LogicalMemory.row_bytes(results)
        finished = group + LogicalMemory.row_bytes(row)
        @exact = true
        return finished unless @gathers
        least, most = some(kept)
        if budget
          JoinFrames.decline if @found + most > budget
          folded = [@found, @states + group].max
          least, most = (@fixed ? folded : @found) + least, folded + most
        else
          least, most = [least, most].map { |rows| [@found, rows + group].max }
        end
        bounded([least, finished].max, [most, finished].max, free)
      end

      private

      def measures? = @gathers
    end

    # The filter, projections and folds of a body as a column program.
    class BodyProgram < PlanColumns::ColumnPlan
      def initialize(engine, plan, filter, outputs, folds:, priced: false)
        relation = plan.relations.first
        prepare(engine, relation.base? ? relation.stored[:columns] : relation.columns, filter)
        @reads_outer, @priced = true, priced
        folds ? describe_folds(engine, plan) : (@outputs, @openings = outputs, [])
      end
    end

    # How a body finds its rows. `each` yields them in parts: a side that answers columns and values, the
    # rows of it, and what reading them owes.
    module Lookup
      def self.open(engine, plan)
        relation = plan.relations.first
        return (WorkingLookup.new(relation) if relation.kind == :cte && plan.relation_filter(0).nil?) unless relation.base?
        stored, access = relation.stored, plan.physical.accesses.first || PlanAccess::FULL
        touched = plan.touched.first
        return unless stored[:rows].is_a?(ResidentRows) || stored[:rows].is_a?(PagedRows)
        if access.kind == :secondary
          reader = IndexReader.open(engine, stored, access, touched, large: access.fold_column.nil?)
          return reader && IndexLookup.new(reader)
        end
        return unless %i[full primary].include?(access.kind)
        PointLookup.open(engine, stored, access, touched) || RangeLookup.new(engine, stored, access, touched)
      end
    end

    # The rows of an index key.
    class IndexLookup
      def initialize(reader)
        @reader = reader
      end

      def each(engine)
        @reader.find(engine, nil, @reader.found) do |found, owed|
          yield found, 0, found.length, owed
          found.length.zero? ? found : @reader.found
        end
      end

      def count(engine) = @reader.count(engine, nil)
    end

    # The row of a whole primary key.
    class PointLookup
      def self.open(engine, stored, access, touched)
        return unless JoinSteps::PointReader.finds?(stored, access)
        equality = access.equalities.first
        source = equality.sources.first.expression
        return unless source.kind == :outer && JoinSteps::PointReader.comparable?(source.type, equality.type)
        new(engine, stored, source, touched)
      end

      def initialize(engine, stored, source, touched)
        @stored, @source, @ordinals = stored, source, engine.flagged_columns(touched)
        @reader = JoinSteps::PointReader.new(stored)
        height = stored[:native_primary_metadata][:height]
        @fetch = height + (height > 1 ? CostSchedule::INDEX_FETCH : 0)
      end

      def each(engine)
        batches, slots = [], []
        asked = @reader.read([engine.evaluate(@source, IndexReader::EMPTY)], batches, slots, [])
        return yield(nil, 0, 0, asked * @fetch) if slots.empty?
        yield batches[0], slots[0], slots[0] + 1, asked * @fetch + 1 + LargeValues.units(@stored, JoinFrames::FoundRows.new(batches, slots), 0, @ordinals)
      end
    end

    # The rows of a common table that is held, such as those a recursive term added last.
    class WorkingLookup
      def initialize(relation)
        @relation = relation
      end

      def each(engine)
        rows = engine.common_rows(@relation) or JoinFrames.decline
        yield RowBatch.new(@relation.columns, rows), 0, rows.length, rows.length * CostSchedule::CTE_SCAN_ROW
      end
    end

    # A range of the primary key, or the whole table.
    class RangeLookup
      def initialize(engine, stored, access, touched)
        @stored, @access, @ordinals = stored, access, engine.flagged_columns(touched)
      end

      def each(engine)
        ranges = engine.primary_ranges(@stored, @access)
        yield nil, 0, 0, ranges.sum { |range| engine.primary_range_units(@stored, range, @ordinals) }
        ColumnSource.new(@stored, ranges).each { |batch, first, last| yield batch, first, last, last - first }
      end
    end
  end

  # What a body answered in one statement for the last values it read from the rows around it. Its table
  # stays as it is till the statement ends, so equal values find the same rows and owe the same.
  class Recall
    MAX_ENTRIES, MAX_ROWS, MAX_BYTES = 1024, 4, 256
    # Runs without an answer at hand that each one with an answer makes up for. Past that and the first
    # MAX_ENTRIES, since equal values may come back only after all others, it is not asked again.
    MISSES = 8
    KEY_TYPES = %w[i16 i32 i64 boolean text uuid date].freeze

    # What tells two runs of a body apart. nil when its table can change, or the values make no key.
    def self.reads(engine, plan)
      return if !plan.relations.first.base? || plan.filter && !engine.discard_safe?(plan.filter, outer: true)
      nodes = CorrelatedBody.expressions(engine, plan).flat_map { |expression| ColumnProgram.nodes(expression) }
      reads = nodes.select { |node| node.kind == :outer }.uniq(&:value)
      reads if !reads.empty? && reads.all? { |read| KEY_TYPES.include?(read.type) }
    end

    def initialize(reads)
      @reads, @held = reads, {}
      @hits = @misses = 0
    end

    def useful? = !@reads.nil? && @misses <= MAX_ENTRIES + @hits * MISSES

    # nil for a lone NULL, which finds nothing.
    def key(engine)
      return engine.evaluate(@reads[0], IndexReader::EMPTY) if @reads.length == 1
      @reads.map { |read| engine.evaluate(read, IndexReader::EMPTY) }
    end

    # The rows for a key, paid for as if they had been read again. nil where they are not known, or would
    # reach a ceiling. What the run held has to fit, and where only its bounds are known must not matter.
    def rows(engine, key)
      rows, owed, held, exact = @held[key]
      @misses += 1 unless rows
      return if rows.nil? || held && held > (exact ? engine.query_memory_room : engine.query_memory_free)
      return if engine.cost_limited? && owed >= engine.cost_headroom
      @hits += 1
      engine.debit(owed)
      [rows, held]
    end

    def keep(key, rows, owed, held, exact)
      return if rows.length > MAX_ROWS || rows.sum { |row| row.length * 8 + LogicalMemory.payloads(row) } + LogicalMemory.payloads([*key]) > MAX_BYTES
      @held.shift if @held.length >= MAX_ENTRIES
      @held[key] = [rows, owed, held, exact]
    end
  end

  module CorrelatedBodies
    def common_rows(relation) = @plan_run.common[relation.cte]&.rows

    # The rows of a block whose input rows are at hand.
    def gathered_stages(plan, rows)
      spilling, @spilling = @spilling, false
      output = SelectOutput.new(self, plan, false, block_code(plan))
      rows = RowBuffer.new(self, rows: rows)
      finish_stages(plan, plan.aggregate ? kept_groups(plan, grouped_rows(plan, rows)) : rows, output)
      output.rows
    ensure
      @spilling = spilling
    end

    # The same under a memory limit, where a block has first held all the rows an index `found` for it, and in
    # a statement that may spill copied those that pass its filter. Also answers the most it held at once.
    def reserved_stages(plan, rows, found)
      before, held = @query_memory.peak, @query_memory.used
      @query_memory.peak = held
      relation = in_memory_scope(plan) do
        with_scratch(plan) do
          output = SelectOutput.new(self, plan, false, block_code(plan))
          rows = reserved_input(plan, rows, found)
          finish_stages(plan, plan.aggregate ? kept_groups(plan, grouped_rows(plan, rows)) : rows, output)
          output.relation
        end
      end
      query_memory_release(relation)
      [relation.rows, @query_memory.peak - held]
    ensure
      @query_memory.peak = [@query_memory.peak, before].max
    end

    def reserved_input(plan, rows, found)
      kept = plan.residual_filter ? query_memory_rows_bytes(rows, plan.relations.first.columns, plan.touched.first) : found
      most = @spilling ? found + kept : found
      # Such rows would go to scratch.
      JoinFrames.decline if !query_memory_room?(most) || @spilling && most > work_mem
      owner = query_memory_owner
      query_memory_add(owner, most)
      query_memory_release(owner)
      @spilling ? input_buffer(plan).hold(rows, kept) : input_buffer(plan).append(rows, kept)
    end

    # Whether a program may run over rows that belong to one enclosing row.
    def correlated_programs?
      !(@native_compilation_disabled || @native_columns_disabled || @native_text_compilation_disabled || @paths || @host_batch_source_charges ||
        @underway.direct_argument_meter || @plan_run.nil? || @plan_run.profile || labeled_collations?)
    end

    # What a correlated body answers for the row on top of the enclosing ones, or nil when its block has to run.
    def correlated_result(plan)
      return unless correlated_programs?
      body = plan.instance_variable_get(:@native_correlated_body)
      if body.nil?
        # How a filter runs depends on what the facts of a block mark in it.
        block_facts(plan) if plan.is_a?(QueryPlan::SelectPlan)
        body = plan.instance_variable_set(:@native_correlated_body, CorrelatedBody.open(self, plan) || false)
      end
      body = body.accounted(self) if body && @query_memory
      return if !body || body.hopeless? || @query_memory && !body.accountable? || !body.ready?(self)
      recall = (@plan_run.recalls ||= {}.compare_by_identity)[body] ||= Recall.new(body.reads)
      key = recall.key(self) if recall.useful?
      if key && (rows, held = recall.rows(self, key))
        return body_result(plan, rows, held)
      end
      spent, lifetime, mark = @cost, @session_cost.total, values_mark
      rows = catch(JoinFrames::DECLINED) { body.rows(self) }
      # What bounds cost to evaluate is charged as they are.
      unless rows
        @cost, @session_cost.total = spent, lifetime
        rewind_values(mark)
      end
      body.ran(!rows.nil?)
      return unless rows
      # What it allocated, or paid for a pattern, is not owed again in the same way.
      recall.keep(key, rows, @cost - spent, body.held, body.exact?) if key && values_mark == mark
      body_result(plan, rows, body.held)
    end

    # The rows as the result of a query, which holds them under a memory limit once `held` is given back.
    def body_result(plan, rows, held)
      result = Relation.new(columns: plan.columns, rows: rows.dup)
      return result unless @query_memory
      owner = query_memory_owner
      query_memory_add(owner, held)
      query_memory_release(owner, held - query_memory_rows_bytes(rows, plan.columns))
      query_memory_attach(result, owner)
    end
  end
  Engine.include(CorrelatedBodies)
end
