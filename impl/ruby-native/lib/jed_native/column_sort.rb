# frozen_string_literal: true

module JedNative
  # A sort over one base table, by column. A program tests the filter, pays for the keys and hands over
  # the slots and keys of the rows that may still matter; with a LIMIT that is only those before the last
  # row the sort would keep so far. The rows stay as their projection makes them, and the keys of all
  # sort as one Integer each (key_order.rb). It pays what stream_sort and sort_rows pay for the same rows.
  module ColumnSort
    # How many rows a sort with a LIMIT holds, for each it keeps, before it drops the others.
    SLACK = 2
    LEAST_HELD = 64

    # The part of a program that hands rows to a sort.
    module SortKeys
      # `late` are the keys no program has a form for, by their place in the order: decimals of any scale,
      # whose values are taken from the rows the program lets through. Every row pays for them.
      attr_reader :key_forms, :late

      def cutoff? = @sort.cutoff

      # The payload of all keys follows the rest.
      def state = @sort ? [*super, 0] : super

      private

      def describe_sort(engine, plan, keep)
        @openings, @folds, @bulk = [], [], false
        keys = engine.sort_key_expressions(plan)
        @key_forms = keys.map { |key| ColumnForms.of_type(key.type) }
        @late = keys.each_with_index.filter_map { |key, index| [index, key.value] if key.kind == :column && ColumnForms.free_decimal?(@definitions[key.value]) }.to_h
        first = plan.order.first
        @sort = ColumnProgram::Sort.new(keys: keys.reject.with_index { |_, index| @late.key?(index) }, holds: true,
                                        cutoff: !keep.nil? && @late.empty? && %i[integer decimal text float].include?(@key_forms.first),
                                        descending: first.descending, equal: keys.length > 1)
      end
    end

    # What the scan of a sort compiles to.
    class SortPlan < PlanColumns::ColumnPlan
      include SortKeys

      def initialize(engine, plan, keep)
        prepare(engine, plan.relations.first.stored[:columns], plan.residual_filter, existence: ColumnLookups.existence(plan), scales: true)
        describe_sort(engine, plan, keep)
      end
    end

    # What each of the rows `slots` takes up with its `fixed` bytes. A large value that is not at hand leaves the
    # block to the row sort.
    def self.row_sizes(payload, fixed, batch, slots)
      sizes = catch(JoinFrames::DECLINED) { payload.each(JoinFrames::ScanFrame.new(batch, 0, slots.length, slots, 0), fixed) }
      throw(:wide, :full) if sizes.nil?
      sizes.is_a?(Array) ? sizes : Array.new(slots.length, sizes)
    end

    # What the row sort would hold of the rows that HeldRows is given, under a query-memory limit. A row that
    # takes the place of another is held beside it for a moment (memory.md §6.4).
    class SortFootprint
      # The bytes held at the end, and the most that were.
      attr_reader :level, :most

      # `payload` measures a row beside its `fixed` bytes. The sort goes to scratch with a row it would keep
      # that is over `widest`, or with more than `budget` in all.
      def initialize(payload, fixed, keep, room, widest: nil, budget: nil)
        @payload, @fixed, @keep = payload, fixed, keep
        @widest = widest || Float::INFINITY
        @room = [room, budget].compact.min
        @sizes = []
        # How many of the first sizes belong to rows that were kept so far.
        @kept = @level = @most = 0
      end

      # Whether it needs the place of every row in the order.
      def ranks? = true

      def take(batch, slots)
        sizes = ColumnSort.row_sizes(@payload, @fixed, batch, slots)
        @sizes.concat(sizes)
        return if @keep
        hold(@level + sizes.sum)
        @sizes.clear
      end

      # Lets the rows come one by one that have come since the last time. `order` are the numbers of all rows
      # held in the order of the sort.
      def pass(order)
        return if @keep.nil? || @keep.zero?
        ranks = Array.new(order.length)
        order.each_with_index { |number, rank| ranks[number] = rank }
        kept = ranks.first(@kept).sort!
        number = @kept
        count = ranks.length
        while number < count
          rank = ranks[number]
          if kept.length < @keep then enter(@sizes[number])
          elsif rank < kept.last
            enter(@sizes[number])
            @level -= @sizes[order[kept.pop]]
          else
            number += 1
            next
          end
          place = KeySearch.from(kept, rank)
          kept.insert(place, rank)
          number += 1
        end
      end

      # Goes on with the rows `numbers` only, all of which were kept.
      def keep(numbers)
        @sizes = KeyOrder.gather(@sizes, numbers)
        @kept = numbers.length
      end

      private

      def enter(size)
        throw(:wide, :full) if size > @widest
        hold(@level + size)
      end

      def hold(level)
        throw(:wide, :full) if level > @room
        @level = level
        @most = level if level > @most
      end
    end

    # What a sort holds that has read all of its input before it computes the keys: every row of the scan, then
    # those that pass the filter with the values of the key expressions, and at the end the rows it returns.
    class StagedFootprint
      attr_reader :level, :most

      # `row` are the fixed bytes of a row with its keys, and `payload` measures the row. `forms` are the forms
      # of the key expressions by their place in the order. `thins` says that the sort drops rows.
      def initialize(payload, row, forms, room, thins)
        @payload, @row, @room, @thins = payload, row, room, thins
        @forms = forms.select { |_, form| %i[text decimal late].include?(form) }
        @scanned = @total = @passed = 0
        @sizes = []
      end

      def ranks? = false

      # Whether a row holds as much as any other, so that a count of them is enough.
      def even? = @payload.none? && @forms.empty?

      def scan(bytes)
        @scanned += bytes
        throw(:wide, :full) if @scanned > @room
      end

      def take(batch, slots, keys)
        return if even?
        sizes = ColumnSort.row_sizes(@payload, @row, batch, slots)
        @passed += sizes.sum
        @forms.each do |place, form|
          index = -1
          keys[place].last(slots.length).each do |value|
            index += 1
            sizes[index] += form == :text ? value.bytesize : form == :late ? LogicalMemory.payload(value) : ColumnProgram.payload(value) unless value.nil?
          end
        end
        @total += sizes.sum
        throw(:wide, :full) if @total > @room
        @sizes.concat(sizes) if @thins
      end

      def keep(numbers) = even? || @sizes = KeyOrder.gather(@sizes, numbers)

      # The sort is over: `count` rows passed the filter, and those numbered in `order` are left.
      def finish(count, order)
        @total = count * @row if even?
        @most = [@scanned, @total].max
        throw(:wide, :full) if @most > @room
        @level = if order.length == count then @total
                 else even? ? order.length * @row : order.sum { |number| @sizes[number] }
                 end
      end
    end

    # The same where the statement may spill (memory.md §6.6). The rows that pass the filter are a copy, a row
    # takes its sort keys along, and all of those rows are held twice as they leave the sort. `keys` are what a
    # row has more than the copy, and `budget` is what stays in memory.
    class SpooledFootprint < StagedFootprint
      def initialize(payload, row, forms, room, keys, budget)
        super(payload, row, forms, room, true)
        @keys, @budget = keys * MemorySchedule::VALUE, budget
      end

      def finish(count, order)
        super
        throw(:wide, :full) if @most > @budget
        @passed = count * @row if even?
        @most = [@scanned + @passed - count * @keys, 2 * @total].max
        throw(:wide, :full) if @most > @room
      end
    end

    # The rows a sort holds, and their keys: in the order they came until `sorted` answers.
    class HeldRows
      # `units` are what the keys owe that the program does not pay for.
      attr_reader :rows, :output, :cutoff, :units

      def initialize(columnar, order, keep, footprint = nil)
        @columnar, @order, @keep, @footprint = columnar, order, keep, footprint
        @rows, @slots = [], []
        @keys = order.map { [] }
        @output = [@slots, *@keys.reject.with_index { |_, index| columnar.late.key?(index) }]
        @units = 0
        # Every row goes on: whether NULL does, whether the other values do, and the bound.
        @cutoff = [true, true, nil]
      end

      # Takes the rows of `batch` whose slots the program has put out, as the block makes them.
      def take(batch)
        return if @slots.empty?
        @rows.concat(yield(@slots))
        @columnar.late.each do |index, ordinal|
          values = batch.values(ordinal, @slots)
          @units += KeyOrder.key_units(values)
          @keys[index].concat(values)
        end
        @footprint.is_a?(StagedFootprint) ? @footprint.take(batch, @slots, @keys) : @footprint&.take(batch, @slots)
        @slots.clear
        narrow if @keep && @rows.length >= SLACK * @keep && @rows.length >= LEAST_HELD
      end

      # The numbers of the rows in the order of the sort, or of the first the sort keeps.
      def sorted
        keys = @order.each_with_index.map { |slot, index| KeyOrder::Key.new(codes(index), slot.descending, slot.nulls_first) }
        order = KeyOrder.permutation(keys, (@keep unless @footprint&.ranks?))
        if @footprint&.ranks?
          @footprint.pass(order)
          order = order.first(@keep) if @keep
        end
        # The rows held are the first to come until one after them takes a place.
        @replaced ||= !@keep.nil? && order.any? { |number| number >= @keep }
        order
      end

      # The first of each run of rows in `order` that agree on the leading `count` keys.
      def leaders(order, count)
        leading = Array.new(count) { |index| codes(index) }
        previous = nil
        order.select do |number|
          leader = previous.nil? || leading.any? { |values| values[number] != values[previous] }
          previous = number
          leader
        end
      end

      # What the keys of the rows `numbers` hold beside their slots.
      def key_payload(numbers)
        @keys.each_with_index.sum do |values, index|
          form = @columnar.key_forms[index]
          next 0 unless form.nil? || form == :text || form == :decimal
          values.values_at(*numbers).sum { |value| form == :decimal ? BatchColumn.decimal_payload(value) : value.nil? ? 0 : LogicalMemory.payload(value) }
        end
      end

      # Whether a row ever took the place of another.
      def replaced? = @replaced

      private

      # The scales of decimals may lie too far apart for Integers.
      def codes(index)
        return KeyOrder.raw_codes(@columnar.key_forms[index], @keys[index]) unless @columnar.late.key?(index)
        KeyOrder.codes(@keys[index]) || throw(:wide, :full)
      end

      # Drops the rows the sort no longer keeps. Those left stay in the order they came, which decides ties.
      def narrow
        order = @keep.zero? ? [] : sorted
        last = @keys.first[order.last] if @keep.positive?
        order.sort!
        @footprint&.keep(order)
        [@rows, *@keys].each { |values| values.replace(KeyOrder.gather(values, order)) }
        return @cutoff.replace([false, false, nil]) if @keep.zero? && !(@footprint.is_a?(StagedFootprint) && !@footprint.even?)
        # Rows that do not hold as much as each other are all measured.
        return if !@columnar.cutoff? || @footprint.is_a?(StagedFootprint) && !@footprint.even?
        ties = @order.length > 1
        first = @order.first.nulls_first
        # No value comes after NaN, and nothing compares with it.
        last = nil if (endless = last.is_a?(Float) && last.nan?)
        @cutoff.replace(endless ? [first, true, nil] : last.nil? ? [ties, !first, nil] : [first, nil, last])
      end
    end

    def sorts_scan?(plan)
      return false unless plan.sorted? && plan.relations.length == 1 && plan.relations.first.base?
      return false if plan.aggregate || !plan.windows.empty? || plan.distinct || plan.distinct_on && plan.physical.top_k
      %i[full primary].include?((plan.physical.accesses.first || PlanAccess::FULL).kind)
    end

    # Runs the whole block. nil when the row operators have to: a part of it has no program, or a limit
    # would be reached, which they then report where it is.
    def column_sort(plan, output)
      columnar = sort_plan(plan) or return
      keep = plan.physical.top_k
      held = sort_reservation(plan)
      return if held == :unknown
      attempt = meter_mark
      before = streaming_sort?(plan) ? ->(units) { [units + 1, 0] } : :scan
      run, = column_run(plan, columnar, width: order_units(keep) * CostSchedule::ORDER_WORK, before: before)
      return unless run
      # A subquery of the filter keeps its rows beside those of the sort.
      held = sort_reservation(plan) if held
      return discard_column_run(attempt) if held == :unknown
      staged = held if held.is_a?(StagedFootprint)
      footprint = staged || (held if held.is_a?(SortFootprint))
      taken = HeldRows.new(columnar, plan.order, keep, footprint)
      run.groups = taken.cutoff
      reader = SortedRowReader.new(self, plan)
      outcome = catch(:wide) do
        run.call(output: taken.output) do |batch, first, count|
          staged&.scan(scanned_bytes(plan, 0, batch, first, count) || throw(:wide, :full))
          taken.take(batch) { |slots| reader.read(batch, slots) }
          throw(:wide, :full) if spill_available? && taken.rows.length * reader.widest > work_mem
        end
      end
      if outcome == :ceiling && streaming_sort?(plan) && !held
        # Rows are left, so the scan cannot end within the ceiling. A sort that starts after its scan is
        # tested only where a row leaves it.
        debit(run.owed)
        guard
      end
      order = catch(:wide) { taken.sorted } if outcome == :done
      return discard_column_run(attempt) if outcome != :done || order == :full || cost_limited? && run.owed + taken.units >= cost_headroom
      order = taken.leaders(order, plan.distinct_on) if plan.distinct_on
      return discard_column_run(attempt) if staged && catch(:wide) { staged.finish(run.folded, order) } == :full
      if held
        owner = footprint ? footprint_owner(footprint) : sort_owner(held, run.folded, keep, taken.replaced?)
        return discard_column_run(attempt) unless owner
      end
      debit(run.owed + taken.units)
      trace_column_sort(plan, run, keep)
      rows = KeyOrder.gather(taken.rows, row_window(plan, order))
      if reader.projected? then output.pass_all(rows)
      else project_rows(plan, rows, output, pulled: true)
      end
      query_memory_release(owner) if owner
      true
    end

    # Makes the rows a sort holds: finished ones where every projection names a column.
    class SortedRowReader
      # The most bytes a row of the batches read so far takes.
      attr_reader :widest

      def initialize(engine, plan)
        @projected = plan.projections.map(&:value) if engine.bare_projections?(plan)
        definitions = plan.relations.first.stored[:columns]
        @ordinals = @projected&.uniq || engine.touched_ordinals(plan, 0)
        @texts = @ordinals.select { |ordinal| ColumnForms.of(definitions[ordinal]) == :text }
        decimals = @ordinals.count { |ordinal| definitions[ordinal][:type] == 'decimal' }
        @fixed = PlanStreams::HEAP_ROW + PlanStreams::HEAP_VALUE * @ordinals.length + DECIMAL_BYTES * decimals
        @unformed, others = @ordinals.reject { |ordinal| ColumnForms.of(definitions[ordinal]) }.partition { |ordinal| ColumnForms.engine_values?(definitions[ordinal]) }
        @fixed = Float::INFINITY unless others.empty?
        @bounded = engine.spill_available?
        @widest = 0
        @rows = ColumnScans::BatchRows.new(plan, 0, @ordinals, nil) unless @projected
        @stored = 0
      end
      # The digits of a decimal that has a typed form.
      DECIMAL_BYTES = MemorySchedule::DECIMAL_GROUP * (ColumnProgram::MAX_DIGITS / ColumnProgram::GROUP_DIGITS + 1)

      def projected? = !@projected.nil?

      def read(batch, slots)
        width = @fixed + @texts.sum { |ordinal| batch.column(ordinal)&.widest || 0 }
        width += @unformed.sum { |ordinal| batch.values(ordinal, slots).map { |value| LogicalMemory.payload(value) }.max || 0 } if @bounded
        @widest = width if width > @widest
        return @rows.read(batch, slots) || throw(:wide, :full) unless @projected
        if batch.is_a?(LeafBatch)
          throw(:wide, :full) if (@stored += @texts.sum { |ordinal| batch.large_bytes(ordinal, slots) }) > PlanColumns::RUN_VALUES
          return @projected.map { |ordinal| batch.values(ordinal, slots) }.transpose
        end
        slots.map { |slot| batch.row(slot).values_at(*@projected) }
      end
    end

    # The keys of a block's order as expressions over its input.
    def sort_key_expressions(plan)
      plan.order.map do |slot|
        next plan.order_expressions[slot.slot - plan.order_base] if slot.slot >= plan.order_base
        Expression.new(kind: :column, type: input_slot_type(plan, slot.slot), value: slot.slot)
      end
    end

    # Whether every projection is a column whose value leaves as it is.
    def bare_projections?(plan)
      !plan.projections.empty? && plan.projections.all? { |expression| expression.kind == :column && (expression.collation.nil? || expression.collation.lone) }
    end

    private

    def sort_plan(plan)
      return if !typed_operators? || @plan_run.profile || @host_batch_source_charges || plan.order.any?(&:collation)
      columnar = plan.instance_variable_get(:@native_sort_plan)
      return if columnar == false
      columnar ||= plan.instance_variable_set(:@native_sort_plan, SortPlan.new(self, plan, plan.physical.top_k))
      if columnar.ready?(self) { long_scan?(plan) }
        # Collated text takes its collation with it, which a typed column does not hold.
        return columnar unless (labeled_collations? || @native_text_compilation_disabled) && (columnar.text? || plan.projections.any? { |expression| collatable_type?(expression.type) })
      elsif columnar.unsupported? then plan.instance_variable_set(:@native_sort_plan, false)
      end
      nil
    end

    # The bytes that the row sort reserves for each row it holds, or a SortFootprint where they differ by
    # row. nil without a memory limit, and :unknown where the rows would move to scratch or another stage
    # holds them.
    def sort_reservation(plan)
      return unless accounts_memory?
      return staged_footprint(plan) unless streaming_sort?(plan)
      definitions = plan.relations.first.stored[:columns]
      fixed = MemorySchedule::ROW + definitions.length * MemorySchedule::VALUE
      payload = JoinFootprint::Payload.new(definitions, touched_ordinals(plan, 0))
      keep = plan.physical.top_k
      room = @query_memory.limit - @query_memory.used
      if heap_fits?(plan) then payload.none? ? fixed : SortFootprint.new(payload, fixed, keep, room)
      elsif keep.nil? then SortFootprint.new(payload, fixed, keep, room, budget: work_mem)
      else
        widest = heap_width(plan)
        widest ? SortFootprint.new(payload, fixed, keep, room, widest: widest) : :unknown
      end
    end

    # For a block that reads its input before it sorts, or :unknown where only the rows would tell.
    def staged_footprint(plan)
      places = plan.order_expressions.each_index.map { |index| plan.order.index { |slot| slot.slot == plan.order_base + index } }
      return :unknown if places.include?(nil)
      definitions = plan.relations.first.stored[:columns]
      forms = places.zip(plan.order_expressions).to_h { |place, expression| [place, ColumnForms.of_type(expression.type)] }
      payload = JoinFootprint::Payload.new(definitions, touched_ordinals(plan, 0))
      row = MemorySchedule::ROW + (definitions.length + forms.length) * MemorySchedule::VALUE
      return StagedFootprint.new(payload, row, forms, query_memory_room, !plan.physical.top_k.nil? || !plan.distinct_on.nil?) unless spills_block?(plan)
      columnar = plan.instance_variable_get(:@native_sort_plan)
      keys = columnar.key_forms.each_with_index.map { |form, place| [place, columnar.late.key?(place) ? :late : form] }
      SpooledFootprint.new(payload, row + keys.length * MemorySchedule::VALUE, [*forms, *keys], query_memory_room, forms.length + keys.length, work_mem)
    end

    def footprint_owner(footprint)
      # The table of an EXISTS may have taken the room since.
      return unless query_memory_room?(footprint.most)
      query_memory_owner.tap do |owner|
        query_memory_add(owner, footprint.most)
        query_memory_release(owner, footprint.most - footprint.level)
      end
    end

    # Reserves the most that the row sort holds at once, and keeps what it holds at the end. It holds one
    # row more than it keeps while it replaces one.
    def sort_owner(bytes, count, keep, replaced)
      count = keep if keep && keep < count
      peak = (count + (replaced ? 1 : 0)) * bytes
      return if peak > @query_memory.limit - @query_memory.used
      query_memory_owner.tap do |owner|
        query_memory_add(owner, peak)
        query_memory_release(owner, bytes) if replaced
      end
    end

    def trace_column_sort(plan, run, keep)
      return unless @paths
      trace_scan(plan, run.source, stream: streaming_sort?(plan))
      @paths.filter(run.visited) if plan.residual_filter
      @paths.sort(keep, run.folded)
    end
  end
  Engine.include(ColumnSort)
end
