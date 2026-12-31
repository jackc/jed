# frozen_string_literal: true

module JedNative
  # Runs the body of a correlated subquery for one enclosing row after another. A body over one base table
  # that filters, projects or folds without groups needs none of the setup of a block: its rows are looked
  # up, one program runs over them (column_program.rb), and what they owe is paid at once. Anything else,
  # and any run that meets an error or a ceiling, goes through the ordinary block (plan_execution.rb).
  class CorrelatedBody
    # The most rows a program takes in one call.
    RUN = FoldOrder::CHECKPOINT_ROWS

    # A block this can run, or nil.
    def self.open(engine, plan)
      return unless plan.is_a?(QueryPlan::SelectPlan) && plan.relations.length == 1 && !plan.contradiction?
      return if plan.physical.ordered? || plan.distinct || plan.distinct_on || plan.having
      if plan.sorted?
        # A sort carries finished rows.
        return if plan.aggregate || plan.order.any?(&:collation) || !engine.bare_projections?(plan)
      elsif plan.limit || plan.offset then return
      end
      return unless plan.windows.empty? && plan.group_keys.empty? && plan.groupings.empty? && plan.physical.existence.empty?
      return if plan.aggregate && (plan.group_sets != [[]] || plan.aggregates.empty? || !plan.aggregates.all? { |call| engine.lane_aggregate?(call) })
      return if [plan.filter, *plan.projections, *plan.order_expressions, *plan.aggregates.flat_map(&:args)].compact.any? { |expression| ColumnProgram.uncalled?(expression) }
      lookup = Lookup.open(engine, plan) or return
      body = new(engine, plan, lookup)
      body if body.runs?
    end

    def initialize(engine, plan, lookup)
      @plan, @lookup = plan, lookup
      access = plan.physical.accesses.first || PlanAccess::FULL
      # The rows an exact range finds are not tested again (plan_aggregates.rb).
      @counts, @folds_entries = access.count_only, access.fold_column
      @exact = @counts || @folds_entries
      @filter = plan.residual_filter unless @exact
      @width = plan.aggregates.length if plan.aggregate
      # The keys of a sort leave after the columns of a row.
      @outputs = plan.sorted? ? plan.projections + engine.sort_key_expressions(plan) : plan.projections
      @slots = @outputs.map(&:value) if @outputs.all? { |expression| expression.kind == :column }
      @asked = @failures = 0
      @reads = Recall.reads(engine, plan)
      # Bare columns need no program.
      @bare = !plan.aggregate && @filter.nil? && !@slots.nil?
    end

    # The nodes whose values a run depends on (Recall).
    attr_reader :reads

    # An index range that is counted or folded widens at an end that no key equals.
    def runs?
      return true unless @exact
      access = @plan.physical.accesses.first
      @plan.aggregate && access.range.nil? && @lookup.is_a?(IndexLookup) && (!@counts || @plan.aggregates.all? { |call| call.args.first.kind == :star })
    end

    # The rows of the body for the enclosing row, paid for. Throws where the block has to run.
    def rows(engine)
      return count_entries(engine) if @counts
      return copy(engine) if @bare
      compute(engine, @columnar)
    end

    # Whether the body can run now. Its program is made once it was asked for so many rows that it pays.
    def ready?(engine)
      return true if @bare || @counts
      @asked += 1
      return false if @asked < WORTHWHILE && !engine.compiles_at_once?
      @columnar ||= BodyProgram.new(engine, @plan, @filter, @outputs)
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
      finish(engine, columnar.folds.map { |fold| engine.fold_result(fold, state) }, owed)
    end

    # Yields the rows of the body in parts, and answers what reading them owes.
    def scan(engine)
      room = engine.cost_headroom if engine.cost_limited?
      total = 0
      @lookup.each(engine) do |side, first, last, owed|
        total += owed
        JoinFrames.decline if room && total >= room
        yield side, first, last if first < last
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
      if @plan.sorted?
        keep, width = @plan.physical.top_k, @plan.projections.length
        owed += rows.length * engine.order_units(keep) * CostSchedule::ORDER_WORK
        keys = @plan.order.each_with_index.map do |order, index|
          values = rows.map { |row| row[width + index] }
          owed += KeyOrder.key_units(values)
          KeyOrder::Key.new(KeyOrder.codes(values) || JoinFrames.decline, order.descending, order.nulls_first)
        end
        chosen = engine.row_window(@plan, KeyOrder.permutation(keys, keep))
        rows = chosen.map { |number| rows[number].first(width) }
      end
      settle(engine, owed + rows.length)
      rows
    end

    # The one row of a fold.
    def finish(engine, results, owed)
      if @slots
        settle(engine, owed + 1)
        return [results.values_at(*@slots)]
      end
      row = @plan.projections.map { |expression| engine.evaluate_apart(expression, results).tap { owed += engine.apart } }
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

    # The filter, projections and folds of a body as a column program.
    class BodyProgram < PlanColumns::ColumnPlan
      def initialize(engine, plan, filter, outputs)
        relation = plan.relations.first
        prepare(engine, relation.base? ? relation.stored[:columns] : relation.columns, filter)
        @reads_outer = true
        plan.aggregate ? describe_folds(engine, plan) : (@outputs, @openings = outputs, [])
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

    # The row of a whole integer primary key.
    class PointLookup
      def self.open(engine, stored, access, touched)
        return unless access.point? && access.key_count == 1 && !stored[:rows].empty?
        equality = access.equalities.first
        source = equality.sources.first.expression
        return unless equality.sources.length == 1 && equality.ranges.empty? && Types::INTEGER_BITS.key?(equality.type) && stored[:columns][equality.column][:type] == equality.type
        return unless source.kind == :outer && Types::INTEGER_BITS.key?(source.type) && !ColumnForms.of(stored[:columns][equality.column]).nil?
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
        asked, = @reader.read([engine.evaluate(@source, IndexReader::EMPTY)], batches, slots, [])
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
    # Runs without an answer at hand, for each that had one, after which it is not asked again.
    MISSES = 8
    KEY_TYPES = %w[i16 i32 i64 boolean text date].freeze

    # What tells two runs of a body apart. nil when its table can change, or the values make no key.
    def self.reads(engine, plan)
      return if !plan.relations.first.base? || plan.filter && !engine.discard_safe?(plan.filter, outer: true)
      nodes = [plan.filter, *plan.projections, *plan.order_expressions, *plan.aggregates].compact.flat_map { |expression| ColumnProgram.nodes(expression) }
      reads = nodes.select { |node| node.kind == :outer }.uniq(&:value)
      reads if !reads.empty? && reads.all? { |read| KEY_TYPES.include?(read.type) }
    end

    def initialize(reads)
      @reads, @held = reads, {}
      @hits = @misses = 0
    end

    def useful? = !@reads.nil? && @misses <= (@hits + MISSES) * MISSES

    # nil for a lone NULL, which finds nothing.
    def key(engine)
      return engine.evaluate(@reads[0], IndexReader::EMPTY) if @reads.length == 1
      @reads.map { |read| engine.evaluate(read, IndexReader::EMPTY) }
    end

    # The rows for a key, paid for as if they had been read again. nil where they are not known, or would
    # reach a ceiling.
    def rows(engine, key)
      rows, owed = @held[key]
      @misses += 1 unless rows
      return unless rows
      return if engine.cost_limited? && owed >= engine.cost_headroom
      @hits += 1
      engine.debit(owed)
      rows
    end

    def keep(key, rows, owed)
      return if rows.length > MAX_ROWS || rows.sum { |row| row.length * 8 + row.sum { |value| LogicalMemory.payload(value) } } > MAX_BYTES
      @held.shift if @held.length >= MAX_ENTRIES
      @held[key] = [rows, owed]
    end
  end

  module CorrelatedBodies
    def common_rows(relation) = @plan_run.common[relation.cte]&.rows

    # The rows of a correlated body for the row on top of the enclosing ones, or nil when its block has to run.
    def correlated_rows(plan)
      return if @native_compilation_disabled || @native_columns_disabled || @native_text_compilation_disabled || @query_memory || @paths || @host_batch_source_charges ||
                @direct_argument_meter || @plan_run.nil? || @plan_run.profile || labeled_collations?
      body = plan.instance_variable_get(:@native_correlated_body)
      if body.nil?
        # How a filter runs depends on what the facts of a block mark in it.
        block_facts(plan) if plan.is_a?(QueryPlan::SelectPlan)
        body = plan.instance_variable_set(:@native_correlated_body, CorrelatedBody.open(self, plan) || false)
      end
      return if !body || body.hopeless? || !body.ready?(self)
      recall = (@plan_run.recalls ||= {}.compare_by_identity)[body] ||= Recall.new(body.reads)
      key = recall.key(self) if recall.useful?
      if key && (rows = recall.rows(self, key))
        return rows
      end
      spent, lifetime, allocated = @cost, @session_cost.total, @scalar_bytes
      rows = catch(JoinFrames::DECLINED) { body.rows(self) }
      # What bounds cost to evaluate is charged as they are.
      @cost, @session_cost.total, @scalar_bytes = spent, lifetime, allocated unless rows
      body.ran(!rows.nil?)
      recall.keep(key, rows, @cost - spent) if key && rows && @scalar_bytes == allocated
      rows
    end
  end
  Engine.include(CorrelatedBodies)
end
