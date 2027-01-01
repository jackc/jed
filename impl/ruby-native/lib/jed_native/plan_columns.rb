# frozen_string_literal: true

module JedNative
  # The column lane: a filter with a projection, a whole-table fold or a grouped fold over one base
  # table, run by compiled programs over typed columns (column_program.rb). It takes the place of the
  # columnar lanes in plan_streams.rb and plan_groups.rb and settles to the same charges. Where a value
  # would raise a SQL error it hands the block, or the rest of its input, to those lanes.
  module PlanColumns
    # What a plan compiles to, kept with the plan.
    class ColumnPlan
      attr_reader :folds, :keys, :openings

      # `priced` is for a projection that streams (column_stream.rb).
      def initialize(engine, plan, priced: false)
        prepare(engine, plan.relations.first.stored[:columns], plan.residual_filter, existence: ColumnLookups.existence(plan), scales: true)
        @parts = ColumnPlan.parts(plan)
        if plan.aggregate
          describe_folds(engine, plan)
        else
          @outputs, @openings, @priced = plan.projections, [], priced
        end
      end

      def grouped? = !@keys.nil?
      def reverse? = @reverse || false

      # Whether `plan` has the block this was made for, and streams it or not as that one did.
      def runs?(plan, priced)
        (plan.aggregate || priced == @priced) && plan.relations.first.stored[:columns].equal?(@stored) && ColumnPlan.same?(@parts, ColumnPlan.parts(plan))
      end

      # What a block computes, whichever way it reads its table.
      def self.parts(plan)
        [plan.residual_filter, plan.aggregate, plan.projections, plan.aggregates, plan.group_keys, plan.group_expressions]
      end

      # A list of the pairs still to compare, since expressions nest as deeply as the statement. `met`
      # holds the expressions already on it: a call keeps its arguments twice, and comparing both each
      # time would double the work with every nested call.
      def self.same?(left, right)
        pending = [left, right]
        met = nil
        until pending.empty?
          right, left = pending.pop, pending.pop
          next if left.equal?(right)
          return false unless left.instance_of?(right.class)
          case left
          when Array
            return false unless left.length == right.length
            left.each_with_index { |item, index| pending << item << right[index] }
          when Hash
            return false unless left.length == right.length && left.each_key.all? { |name| right.key?(name) }
            left.each { |name, value| pending << value << right[name] }
          when Expression
            met ||= {}.compare_by_identity
            next if met[left].equal?(right)
            return false unless left.kind == right.kind && left.type == right.type && MARKS.all? { |mark| left.instance_variable_get(mark).equal?(right.instance_variable_get(mark)) }
            met[left] = right
            pending << left.extra << right.extra << left.args << right.args << left.value << right.value
          when Integer, Float, String, Symbol, Decimal, DateValue then return false unless left.eql?(right)
          else return false
          end
        end
        true
      end
      MARKS = %i[@native_filter_conjunction @native_in_list @native_collation @native_deep_evaluation @native_iterative_arithmetic].freeze

      # The program for columns with NULLs or, if `dense`, without them; nil when the block has a part
      # that no program runs.
      def layout(dense)
        @layouts.fetch(dense) do
          @layouts[dense] = agreed(dense) do
            ColumnProgram.prepare(@definitions, types: @types, dense: dense, filter: @filter, outputs: @outputs, keys: @keys, folds: @folds, priced: @priced, sort: @sort, existence: @existence, stages: @stages || [], measured: @measured, tracked: @tracked || false, calls: @calls, reverse: @reverse || false)
          end
        end
      end

      # The same block, whose program does more: with `slots` it also tells which rows pass the filter, and a
      # `tracked` one follows what its groups hold, by :folds or by :rows. nil where it has no program.
      def variant(slots: false, tracked: false)
        @variants ||= {}
        plan = @variants[[slots, tracked]] ||= dup.tap { |copy| copy.vary(slots, tracked) }
        plan if plan.layout(false)
      end

      def vary(slots, tracked)
        @variants = nil
        @outputs, @tracked = (:slots if slots), tracked
        @bulk = false if tracked
        @layouts, @kernels = {}, {}
      end

      # Both programs of a block are given the same inputs, and those of a fold work on one state. Without
      # NULLs a COALESCE can lose a branch that read an input or made its scale vary, and such a block
      # keeps to the program for NULLs.
      def agreed(dense)
        return yield unless dense
        general = layout(false)
        forms = @folds&.map { |fold| [fold.form, fold.scale] }
        layout = yield
        return layout if layout && (general.engine || !layout.engine) && ColumnPlan.same?(layout.inputs, general.inputs) &&
                         (!@folds || layout.key_scales == general.key_scales && @folds.map { |fold| [fold.form, fold.scale] } == forms)
        @folds&.zip(forms) { |fold, (form, scale)| fold.form, fold.scale = form, scale }
        general
      end

      # Compiles a program for the second run of the plan, or for the first where the block says that it
      # reads enough rows.
      def ready?(engine)
        @uses += 1 if @uses < 2
        return false unless @uses > 1 || engine.compiles_at_once? || yield
        @calls = engine.callable_block?(self, outer: @reads_outer) if @calls.nil?
        !layout(false).nil?
      end

      # The expressions a program would compute.
      def expressions = [@filter, @outputs, @keys, @sort&.keys, @folds&.flat_map { |fold| [fold.filter, fold.argument] }, @stages&.map(&:to_a)].flatten.grep(Expression)

      def kernel(dense)
        @kernels[dense] ||= layout(dense).program.materialize
      end

      # A fold without a filter or groups, each of whose inputs is a column that folds as a whole.
      def bulk?
        return @bulk unless @bulk.nil?
        @bulk = !@folds.nil? && @keys.nil? && @filter.nil? && @folds.all? { |fold| describe_bulk(fold) }
      end

      # What a run starts from: a value for each slot of a whole-table fold, an array for a grouped one.
      def state = [*([0] * ColumnProgram::SLOTS), *(grouped? ? @openings.map { [] } : @openings)]

      # The most a new group of up to `widest` bytes of text reserves.
      def key_bytes(widest)
        MemorySchedule::ENTRY + @keys.sum do |key|
          next MemorySchedule::VALUE + widest if key.type == 'text'
          next MemorySchedule::VALUE unless key.type == 'decimal'
          MemorySchedule::VALUE + MemorySchedule::DECIMAL_GROUP * (ColumnProgram::MAX_DIGITS / ColumnProgram::GROUP_DIGITS)
        end
      end

      def text_keys = @text_keys ||= @keys.select { |key| key.type == 'text' }.map { |key| layout(false).ordinals.index(key.value) }

      def key_scales = layout(false).key_scales

      # The program was asked for, and some part of the block has none.
      def unsupported? = @layouts.key?(false) && @layouts[false].nil?

      # Whether a value of the block compares or leaves as text.
      def text?
        ordinals = bulk? ? @folds.filter_map { |fold| fold.argument.value if fold.argument.kind == :column } : layout(false).ordinals
        ordinals.any? { |ordinal| @definitions[ordinal][:type] == 'text' }
      end

      # The most the running values of a group hold as scratch would keep them (memory.md §6.6.1).
      def state_bytes(widest)
        values = MemorySchedule::VALUE
        @folds.sum do |fold|
          number = number_bytes(fold)
          values + case fold.op
                   when :count_star, :count then values
                   when :sum, :average then (fold.form == :float ? 5 : 2) * values + number
                   else values + (fold.form == :text ? widest : number)
                   end
        end
      end

      # Whether a group may once have held so much more than when it is finished that its row, which is made
      # beside it, does not take up as much.
      def shrinks?
        return true unless layout(false)
        payloads = @folds.sum { |fold| %i[text varying].include?(fold.form) ? Float::INFINITY : number_bytes(fold) }
        payloads > MemorySchedule::ROW + (@keys.to_a.length + @folds.length) * MemorySchedule::VALUE
      end

      def text_folds
        @text_folds ||= @folds.select { |fold| fold.form == :text }.map { |fold| layout(false).ordinals.index(fold.argument.value) }
      end

      private

      # The most that the digits of a running value hold.
      def number_bytes(fold)
        fold.form == :decimal ? MemorySchedule::DECIMAL_GROUP * ((fold.digits + ColumnProgram::SUM_DIGITS) / ColumnProgram::GROUP_DIGITS + 1) : 0
      end

      # With `scales` the program takes a column without a typed form, as a decimal that may have several scales, as the
      # evaluator reads it.
      def prepare(engine, definitions, filter, existence: nil, scales: false)
        @types, @existence = engine.instance_variable_get(:@types), existence
        @stored, @filter = definitions, filter
        @definitions = scales ? definitions.map { |column| column && ColumnForms.engine_values?(column) ? column.merge(plain: true) : column } : definitions
        @uses = 0
        @layouts, @kernels = {}, {}
      end

      OPERATIONS = { 'sum' => :sum, 'avg' => :average, 'min' => :minimum, 'max' => :maximum }.freeze

      def describe_folds(engine, plan)
        slot = ColumnProgram::SLOTS
        @folds = plan.aggregates.map do |call|
          argument = call.args.first
          op = OPERATIONS.fetch(call.value) { argument.kind == :star ? :count_star : :count }
          counted = op == :average || op == :sum && call.type == 'f64'
          slots = counted ? [slot, slot + 1] : [slot]
          slot += slots.length
          ColumnProgram::Fold.new(op: op, slots: slots, type: call.type, call: call, argument: argument, filter: call.extra[:filter_expr])
        end
        @openings = @folds.flat_map(&:openings)
        return if plan.group_keys.empty?
        @keys = plan.group_keys.map do |key|
          next plan.group_expressions[key - plan.input_width] if key >= plan.input_width
          Expression.new(kind: :column, type: engine.input_slot_type(plan, key), value: key)
        end
      end

      def describe_bulk(fold)
        return false if fold.filter
        return true if fold.op == :count_star
        argument = fold.argument
        return false unless argument.kind == :column && (definition = @definitions[argument.value])
        form = ColumnForms.of(definition)
        return !form.nil? if fold.op == :count
        return false unless %i[integer decimal].include?(form)
        fold.form = fold.type == 'decimal' ? :decimal : form
        fold.scale = form == :decimal ? ColumnForms.fixed_scale(definition) : 0
        true
      end
    end

    # The groups of a fold: the number of each key, in the order the rows open them.
    class ColumnGroups
      # `single` numbers the values of a lone key. Several keys number their own values in `ids` and
      # each pair of numbers in `pairs`, and leave the keys of each group in `opened`.
      attr_reader :single, :ids, :pairs, :opened

      def initialize(width)
        @width = width
        @single, @opened = {}, []
        @ids, @pairs = Array.new(width) { {} }, Array.new(width) { {} }
        @measured = @bytes = 0
      end

      def length = @width == 1 ? @single.length : @opened.length

      # The values of each key, one for every group.
      def columns = @width == 1 ? [@single.keys] : @opened.empty? ? Array.new(@width) { [] } : @opened.transpose

      # What the entries of the groups reserve (memory.md §6.2).
      def bytes(types)
        return @bytes if @measured == length
        added = columns.each_with_index.sum do |values, index|
          fresh = values.drop(@measured)
          fresh.length * MemorySchedule::VALUE + (%w[text decimal].include?(types[index]) ? fresh.sum { |value| ColumnGroups.payload(types[index], value) } : 0)
        end
        @bytes += added + (length - @measured) * MemorySchedule::ENTRY
        @measured = length
        @bytes
      end

      def self.payload(type, value)
        case type
        when 'text' then value ? value.bytesize : 0
        when 'decimal' then value.nil? || value.zero? ? 0 : MemorySchedule::DECIMAL_GROUP * ColumnProgram.groups(value.abs)
        else 0
        end
      end
    end

    # One pass of a plan's programs over a source. `visited` rows were consumed; the state holds what
    # they left.
    class ColumnRun
      attr_reader :visited, :state, :folding, :source
      # What a sort keeps a row by (column_sort.rb), in the place of the groups.
      attr_writer :groups

      # `units` are the pages and large values of the scan, or nil where the source tells them as it goes.
      # `width` is what each kept row owes, and `read` what each row of the source does. A run that has
      # `begun` was tested before its first row, whose subqueries have been paid since.
      def initialize(engine, columnar, source, inputs, state:, units:, width: 0, read: 1, groups: nil, begun: false)
        @begun = begun
        @engine, @columnar, @source, @inputs = engine, columnar, source, inputs
        @state, @units, @width, @read, @groups = state, units, width, read, groups
        @limited = engine.cost_limited?
        @absent = inputs.include?(nil)
        @visited = @folding = 0
      end

      def units = @units || @source.units
      def folded = @state[ColumnProgram::KEPT]

      # How much more the groups held at some time than they do now, of a `tracked` program.
      def shrunk = @state[ColumnProgram::MOST] - @state[ColumnProgram::HELD]

      # How many rows of the scan come before one of the batch at hand.
      def reached(row) = @visited + row - @first

      # What the scan and the folds owe by the row, settled at the end. A projection owes its pages only
      # then: they do not count at its checkpoints.
      def owed = (@columnar.folds ? units : 0) + @visited * @read + folded * @width

      # Runs over the source, and pays for the filter and the values of each run of rows. `output` takes
      # the projected rows, and the block hands them on. `fits` says whether so many more rows of a batch
      # may be folded. Answers :done, :trap where a value raises, :full when `fits` refused, or :ceiling
      # when a limit is reached: before a run, or for a projection within the next one. `input` takes the
      # slots of the rows that pass. A `limited` chain goes on until the block with the LIMIT has handed on
      # that many rows, and never reads more at once than it may still hand on.
      def call(output: nil, fits: nil, input: nil, limited: nil)
        @source.each do |batch, first, last|
          next if first == last
          if @columnar.bulk?
            return :ceiling if @limited && overdrawn?(last - first)
            next if bulk(batch, first, last)
            return :trap
          end
          columns = @columnar.layout(false).ordinals.map { |ordinal| batch.column(ordinal) }
          return :trap if columns.include?(nil)
          dense = !@absent && columns.all?(&:dense)
          kernel = @columnar.kernel(dense)
          values = @columnar.layout(dense).ordinals.map { |ordinal| batch.column(ordinal).values }
          while first < last
            return :ceiling if exhausted?
            count = FoldOrder::CHECKPOINT_ROWS
            count -= @visited % count if @limited
            count = last - first if count > last - first
            if limited
              left = limited - @state[ColumnProgram::PASSED]
              return :done if left.zero?
              count = left if count > left
            end
            # The end of the batch comes first where the program runs backwards.
            from = @columnar.reverse? ? last - count : first
            return :full if fits && !fits.call(columns, count)
            kept = folded
            @first = from
            mark = @engine.values_mark
            begin
              return :trap unless (finished = kernel.call(values, from, from + count, @inputs, @state, @groups, output || input&.slots))
            rescue Error
              # The row lanes run these rows again and report it.
              return :trap
            ensure
              @engine.rewind_values(mark) unless finished
            end
            unless pay(output)
              @engine.rewind_values(mark)
              @state[ColumnProgram::KEPT] = kept
              return :ceiling
            end
            input&.pass(batch)
            @columnar.reverse? ? last -= count : first += count
            @visited += count
            yield batch, from, count if output
          end
        end
        :done
      end

      private

      # Every 256 rows of the scan, whether what is owed reaches a ceiling.
      def exhausted?
        @limited && (@visited % FoldOrder::CHECKPOINT_ROWS).zero? && owed >= @engine.cost_headroom && !(@begun && @visited.zero?)
      end

      # Whether the rows before the last checkpoint within `count` more reach a ceiling, which then count
      # as read. A batch folded whole passes several.
      def overdrawn?(count)
        reached = (@visited + count - 1) / FoldOrder::CHECKPOINT_ROWS * FoldOrder::CHECKPOINT_ROWS
        return false if reached < @visited || units + reached * (@read + @width) < @engine.cost_headroom
        @visited = @state[ColumnProgram::KEPT] = reached
        true
      end

      # Pays for the filter and the folds of the last run. A projection that reaches a ceiling pays
      # nothing, so that its rows can go out one by one.
      def pay(output)
        filtering, folding = @state[ColumnProgram::FILTERING], @state[ColumnProgram::FOLDING]
        @state[ColumnProgram::FILTERING] = @state[ColumnProgram::FOLDING] = 0
        return false if output && @limited && filtering + folding >= @engine.cost_headroom
        @folding += folding
        filtering += folding
        return true if filtering.zero?
        @limited ? @engine.charge_checked(filtering) : @engine.debit(filtering)
        true
      end

      # Folds a part of a batch without a filter, column by column. False when a column has no typed form.
      def bulk(batch, first, last)
        return false if @columnar.folds.any? { |fold| fold.op != :count_star && batch.column(fold.argument.value).nil? }
        @state[ColumnProgram::KEPT] += last - first
        @visited += last - first
        whole = first.zero? && last == batch.length
        @columnar.folds.each do |fold|
          slot, count = fold.slots
          next @state[slot] += last - first if fold.op == :count_star
          column = batch.column(fold.argument.value)
          if fold.op == :count
            values = column.values
            values = values[first...last] unless whole
            next @state[slot] += column.dense ? last - first : values.length - values.count(nil)
          end
          values = nil
          summary = whole ? column.summary : BatchColumn.summarize(values = part(column, first, last))
          present, total, least, greatest = summary
          next if present.zero?
          case fold.op
          when :sum, :average
            if fold.form == :decimal
              running = @state[slot]
              @engine.charge_checked(DecimalFold.work(running, values || (column.present unless DecimalFold.steady?(running, summary)), summary, fold.scale))
            end
            @state[slot] = (@state[slot] || 0) + total
            @state[count] += present if count
          when :minimum then @state[slot] = least if @state[slot].nil? || least < @state[slot]
          when :maximum then @state[slot] = greatest if @state[slot].nil? || greatest > @state[slot]
          end
        end
        true
      end

      def part(column, first, last)
        values = column.values[first...last]
        column.dense ? values : values.compact
      end
    end

    # What adding values to a decimal sum costs one by one (cost.md §3 "Aggregate folds").
    module DecimalFold
      module_function

      # Whether every prefix of the sum has as many digit groups as the first, and no value has more.
      def steady?(running, summary)
        return false if running.nil?
        present, _, least, greatest = summary
        low, high = running + present * [least, 0].min, running + present * [greatest, 0].max
        return low > -10_000 && high < 10_000 && least > -10_000 && greatest < 10_000 if low <= 0 && high >= 0
        low, high = -high, -low if high.negative?
        groups = ColumnProgram.groups(low)
        groups == ColumnProgram.groups(high) && ColumnProgram.groups([least.abs, greatest.abs].max) <= groups
      end

      def work(running, values, summary, scale)
        return summary[0] * (ColumnProgram.groups(running.abs) - 1) if steady?(running, summary)
        index = work = 0
        if running.nil?
          # The sum starts as a zero of scale zero, whose digits at the input's scale count.
          running = values[0]
          work = [ColumnProgram.groups(running.abs), (scale + 3) / 4].max - 1
          index = 1
        end
        count = values.length
        while index < count
          value = values[index]
          index += 1
          size, other = running < 0 ? -running : running, value < 0 ? -value : value
          size = other if other > size
          work += size < 100_000_000 ? 1 : ColumnProgram.groups(size) - 1 if size >= 10_000
          running += value
        end
        work
      end
    end

    # The part of a fold the row lanes take over: its rows, and what the rows before them left.
    ResumedFold = Struct.new(:rows, :visited, :folded, :folding, :units, :groups)

    # The compiled form of a block, or nil when its statement or its columns need another lane.
    def column_plan(plan)
      return if @native_compilation_disabled || @native_columns_disabled || @plan_run.profile || @host_batch_source_charges
      columnar = plan.instance_variable_get(:@native_column_plan)
      return if columnar == false
      unless columnar
        # A statement planned anew for other parameters mostly has the same block again.
        known = plan.programs&.first
        priced = !plan.aggregate && streaming_block?(plan)
        columnar = known&.runs?(plan, priced) ? known : ColumnPlan.new(self, plan, priced: priced)
        plan.programs&.replace([columnar])
        plan.instance_variable_set(:@native_column_plan, columnar)
      end
      # Collated text takes its collation with it, which a typed column does not hold.
      return (columnar unless (labeled_collations? || @native_text_compilation_disabled) && columnar.text?) if columnar.bulk? || columnar.ready?(self) { long_scan?(plan) }
      plan.instance_variable_set(:@native_column_plan, false) if columnar.unsupported?
      nil
    end

    def compiles_at_once? = @native_compilation_immediate

    # A scan of this many rows takes longer row by row than its program takes to make.
    FIRST_RUN_ROWS = 128

    # Whether the scan of a relation reads so many rows that already its first run is worth a program. It
    # looks at no more of the table than that many rows.
    def long_scan?(plan, index = 0)
      stored = plan.relations[index].stored
      return false if stored[:rows].length < FIRST_RUN_ROWS
      return false if plan.limit && !plan.aggregate && plan.windows.empty? && !plan.distinct && !plan.sorted? && plan.limit + (plan.offset || 0) < FIRST_RUN_ROWS
      access = plan.physical.accesses[index] || PlanAccess::FULL
      access.full? || access.kind != :secondary && !!ColumnSource.open(stored, primary_ranges(stored, access))&.reaches?(FIRST_RUN_ROWS)
    end

    # Whether a program may leave parts of a block to the evaluator: a pass that is discarded leaves nothing
    # behind.
    # A run that is given back also gives back what it paid for a pattern (`rewind_values`).
    def callable_block?(columnar, outer: false) = !labeled_collations? && columnar.expressions.all? { |expression| discard_safe?(expression, outer: outer, program: true) }

    # What a run of rows changes beside the cost: the bytes its values allocated, and the patterns it was the
    # first to pay for.
    def values_mark = [@scalar_bytes, @underway.regex_charged&.length || 0]

    def rewind_values(mark)
      @scalar_bytes, patterns = mark
      charged = @underway.regex_charged
      charged.keys.drop(patterns).each { |key| charged.delete(key) } if charged && charged.length > patterns
    end

    # The same for a part of a run, which other work may follow before it is given back.
    def values_since(mark) = [@scalar_bytes - mark.first, (@underway.regex_charged || {}).keys.drop(mark.last)]

    def forget_values(since)
      bytes, patterns = since
      @scalar_bytes -= bytes
      patterns.each { |key| @underway.regex_charged.delete(key) }
    end

    # The bytes of values that a program may build before the rows of a run leave. Rows that leave one by one
    # are nowhere in the account, so the values of a run beside them stay few. Others are reserved after the run.
    # nil where nothing limits them.
    RUN_VALUES = 4 << 20
    def values_room(streamed)
      return (query_memory_room if @query_memory) unless streamed
      @query_memory ? [query_memory_room, RUN_VALUES].min : RUN_VALUES
    end

    # What a value that a program built takes up beside its slot.
    def value_size(value)
      case value
      when nil, Integer, Float, true, false then 0
      when String then value.bytesize
      else LogicalMemory.payload(value)
      end
    end

    # What the last expression evaluated apart would have charged.
    attr_reader :apart

    # Evaluates an expression for a compiled program, which owes its charges with those of its own.
    def evaluate_apart(expression, cells)
      spent, lifetime = @cost, @session_cost.total
      evaluate(expression, cells)
    rescue Error
      raise
    rescue StandardError => error
      # What a host function raised is for the row lanes to report, as an error of the engine is.
      raise Error.new('38000', error.message)
    ensure
      @apart = @cost - spent
      @cost, @session_cost.total = spent, lifetime
    end

    # The values of an expression for `count` rows, which the block finds, and what they owe, or nil once they
    # reach a ceiling or take up more than there is room for.
    def evaluate_all_apart(expression, count)
      owed = taken = 0
      room, space = cost_headroom, values_room(false)
      values = Array.new(count) do |index|
        value = evaluate_apart(expression, yield(index))
        return if (owed += @apart) >= room || space && (taken += value_size(value)) > space
        value
      end
      [values, owed]
    end

    # Matches a text with a constant pattern.
    def regex_apart(expression, text)
      spent, lifetime = @cost, @session_cost.total
      program = expression.extra[:program]
      charge_regex_program(expression.extra[:charge_key] || expression, program)
      program.match?(text, context: self) != expression.value.start_with?('!')
    ensure
      @apart = @cost - spent
      @cost, @session_cost.total = spent, lifetime
    end

    def kernel_apart(name, args)
      spent, lifetime = @cost, @session_cost.total
      Functions.run_kernel(name, args, self, nil)
    ensure
      @apart = @cost - spent
      @cost, @session_cost.total = spent, lifetime
    end

    # The quotient of two decimals, given by their coefficients and scales.
    def quotient_apart(left, left_scale, right, right_scale)
      quotient, units = Decimal.quotient(left, left_scale, right, right_scale)
      @apart = units - 1
      quotient
    end

    # Opens the pass of a relation of a block, or nil. `width` is what each kept row owes. `before` tells what
    # the row lanes have spent and hold when they test the first row: units and bytes, from the pages of the
    # scan, or :scan where they have read all of it. Under a memory limit `input` then measures that.
    def column_run(plan, columnar, width: 0, index: 0, before: nil, input: nil)
      stored = plan.relations[index].stored
      columns = touched_ordinals(plan, index)
      access = plan.physical.accesses[index] || PlanAccess::FULL
      if access.kind == :secondary
        reader = IndexReader.open(self, stored, access, plan.touched[index]) or return
        source = IndexSource.new(self, reader)
        # The rows of a statement that holds its input are found first. Only so is it known what they cost
        # before a subquery that the first of them asks for.
        if before == :scan && @query_memory
          most = [query_memory_room, *(work_mem if @spilling)].min / slots_bytes(plan, index)
          return unless source.hold([most, *(cost_headroom if cost_limited?)].min)
        elsif cost_limited? && !columnar.bulk? && waiting_subqueries(plan, columnar).any?
          return
        end
      else
        ranges = primary_ranges(stored, access)
        source = ColumnSource.open(stored, columnar.reverse? ? ranges.reverse : ranges, reverse: columnar.reverse?) or return
        units = ranges.sum { |range| primary_range_units(stored, range, columns) }
        # A projection under a ceiling tests the large values of the rows it has reached.
        return if !plan.aggregate && cost_limited? && !primary_scan_units(stored, nil, columns).sum.zero?
      end
      return if before == :scan && @query_memory && !(input ||= InputFootprint.new(self, plan, @spilling)).open(source)
      if before && (cost_limited? || @query_memory) && !columnar.bulk? && (subqueries = waiting_subqueries(plan, columnar)).any? && source.length.positive?
        spent, held = before == :scan ? [(units || source.units) + source.length, input&.scanned] : before.call(units)
        return unless held || !@query_memory
        run_first_subqueries(plan.residual_filter, subqueries, source.rows(0), spent, held.to_i, input) or return
        input&.begun
        begun = plan.aggregate
      end
      inputs = columnar.bulk? ? [] : column_inputs(columnar) or return
      state = columnar.state
      groups = ColumnGroups.new(columnar.keys.length) if columnar.grouped?
      run = ColumnRun.new(self, columnar, source, inputs, state: state, units: units, width: width, groups: groups, begun: begun)
      input&.follow(run)
      [run, groups]
    end

    # The values that stay the same for every row, or nil when one needs a collation or fails.
    def column_inputs(columnar)
      layout = columnar.layout(false)
      inputs = layout.inputs.map do |expression|
        next column_lookup(expression) || return if ColumnLookups.node?(expression)
        value = evaluate(expression, [])
        return if CollationRules.label(value)&.table
        ColumnForms.raw(expression.type, value)
      end
      layout.engine ? inputs << self : inputs
    rescue Error
      nil
    end

    # Folds --------------------------------------------------------------------

    # The finished groups of a columnar fold, or nil.
    def column_groups(plan)
      columnar = column_plan(plan) or return
      columnar = columnar.variant(tracked: :folds) || return if columnar.grouped? && @spilling && @query_memory
      attempt = meter_mark
      # The row lanes test a row before they pay for it, with the one group open where there are no keys.
      run, groups = column_run(plan, columnar, width: fold_width(plan.aggregates), before: ->(_) { [0, columnar.grouped? ? 0 : MemorySchedule::ENTRY] })
      fold_columns(plan, columnar, run, groups, attempt) do
        # The run has paid for the rows that a FILTER took, which the row lane owes until it next tests the ceiling.
        next discard_column_run(attempt) if cost_limited? && fold_width(plan.aggregates) < plan.aggregates.length
        resumed_groups(plan, columnar, run, groups)
      end
    end

    # Runs a pass to its groups, or answers nil with the meter at `attempt`. The block finishes a fold
    # whose groups may not fit the limits. `input` is for one whose input counts too.
    def fold_columns(plan, columnar, run, groups, attempt, input: nil, limited: nil)
      return unless run
      if !groups && @query_memory && input.nil?
        # The row lanes tell whether a ceiling comes before a limit that has no room for the one group.
        return discard_column_run(attempt) unless query_memory_room?(MemorySchedule::ENTRY)
        owner = query_memory_owner
        query_memory_add(owner, MemorySchedule::ENTRY)
      end
      before = @query_memory&.used
      outcome = run.call(fits: groups && group_allowance(columnar, groups), input: input, limited: limited)
      # What stops a stage of the row operators is left to them.
      return discard_column_run(attempt) if outcome == :ceiling && input
      # A sum that is not finite holds an infinite input or has overflowed, which the row lanes tell apart.
      return discard_column_run(attempt) if outcome != :ceiling && unbounded_sum?(columnar, run.state)
      case outcome
      when :trap then return discard_column_run(attempt)
      when :ceiling then charge_checked(run.owed)
      end
      # A lookup that the run made has taken room from the groups.
      if groups && before != @query_memory&.used
        bytes = @spilling ? run.state[ColumnProgram::HELD] : groups.bytes(columnar.keys.map(&:type))
        return discard_column_run(attempt) unless query_memory_room?(bytes)
      end
      if outcome == :full
        # The groups may have held more than they do now.
        query_memory_release(query_memory_owner.tap { |held| query_memory_add(held, run.state[ColumnProgram::MOST]) }) if @query_memory
        return yield
      end
      debit(run.owed)
      charge_state_entry(groups.length) if groups
      trace_columns(plan, run)
      return finish_column_groups(plan, columnar, run, groups, input) || discard_column_run(attempt) if groups
      row = columnar.folds.map { |fold| fold_result(fold, run.state) }
      query_memory_release(owner) if owner
      return discard_column_run(attempt) if input && !scanned_groups_fit?(plan, input, run.folded, [row], totals: columnar.folds.map { |fold| decimal_totals(fold, run.state, nil) }, shrunk: run.shrunk)
      RowBuffer.new(self).push(row)
    end

    def unbounded_sum?(columnar, state)
      columnar.folds.any? do |fold|
        next unless fold.form == :float && %i[sum average].include?(fold.op)
        [*state[fold.slots.first]].any? { |total| total && !total.finite? }
      end
    end

    def discard_column_run(attempt)
      meter_rewind(attempt)
      nil
    end

    # nil where they do not fit beside the input.
    def finish_column_groups(plan, columnar, run, groups, input = nil)
      types = columnar.keys.map(&:type)
      held = if input then nil
             elsif @spilling then SpillOwner.new(self).tap { |owner| owner.reserve(run.state[ColumnProgram::MOST]) }
             elsif @query_memory then query_memory_owner.tap { |owner| query_memory_add(owner, groups.bytes(types)) }
             end
      rows = [*group_key_columns(columnar, groups), *columnar.folds.map { |fold| fold_results(fold, run.state) }].transpose
      if input
        totals = columnar.folds.map { |fold| decimal_totals(fold, run.state, groups) }
        return unless scanned_groups_fit?(plan, input, run.folded, rows, totals: totals, shrunk: run.shrunk)
      elsif @spilling then held.release
      elsif held then query_memory_release(held)
      else return RowBuffer.adopt(self, rows, nil)
      end
      output = stage_rows
      rows.each { |row| output << row }
      output
    end

    # What a decimal sum or average has added up in each group, or nil for another fold.
    def decimal_totals(fold, state, grouped)
      return unless fold.form == :decimal && %i[sum average].include?(fold.op)
      totals = state[fold.slots.first]
      (grouped ? totals : [totals]).map { |total| total && Decimal.new(total, fold.scale, check: false) }
    end

    # The engine's values of each key of the groups.
    def group_key_columns(columnar, groups)
      groups.columns.each_with_index.map do |values, index|
        type = columnar.keys[index].type
        next values if ENGINE_TYPES.include?(type)
        values.map { |value| ColumnForms.engine_value(type, value, columnar.key_scales[index]) }
      end
    end

    # Types whose typed values are the engine's own.
    ENGINE_TYPES = %w[i16 i32 i64 boolean text uuid f64].freeze

    # The result of a fold in each group.
    def fold_results(fold, state)
      values = state[fold.slots.first]
      case fold.op
      when :count, :count_star then return values
      when :minimum, :maximum then return values if ENGINE_TYPES.include?(fold.argument.type)
      when :sum then return values if fold.form == :integer
        return values.map { |total| total && Decimal.new(total, fold.scale) } if fold.form == :decimal
      end
      Array.new(values.length) { |group| fold_result(fold, state, group) }
    end

    # The running values of a group as scratch would hold them, behind its number (memory.md §6.6.1).
    def group_state_bytes(columnar, run, group = nil)
      LogicalMemory.value_bytes(0) + columnar.folds.sum { |fold| MemorySchedule::VALUE + packed_fold(fold, run.state, group).sum { |value| LogicalMemory.value_bytes(value) } }
    end

    def fold_result(fold, state, group = nil)
      value, count = fold.slots.map { |slot| group ? state[slot][group] : state[slot] }
      return value if value.nil?
      case fold.op
      when :count_star, :count then value
      when :minimum, :maximum then ColumnForms.engine_value(fold.argument.type, value, fold.scale)
      else
        case fold.form
        when :integer then value
        when :float then float_sum_result([value, count, false, false, false], fold.call)
        when :varying then sum_result(fold.call, value, count)
        else sum_result(fold.call, Decimal.new(value, fold.scale, check: false), count)
        end
      end
    end

    # The running value of a fold as its aggregate state packs it (aggregate_state.rb).
    def packed_fold(fold, state, group)
      value, count = fold.slots.map { |slot| group ? state[slot][group] : state[slot] }
      case fold.op
      when :count_star, :count then [value]
      when :minimum, :maximum then [value && ColumnForms.engine_value(fold.argument.type, value, fold.scale)]
      else
        return [value || 0.0, count, false, false, false] if fold.form == :float
        total = fold.form == :decimal && value ? Decimal.new(value, fold.scale, check: false) : value
        [total, fold.op == :average ? count : !value.nil?]
      end
    end

    # Says whether a run of rows can open that many groups within the limits, or nil where there are
    # none. Past them the row lanes test each group as it opens.
    def group_allowance(columnar, groups)
      return unless @query_memory || @spilling
      types = columnar.keys.map(&:type)
      widest = 0
      lambda do |columns, count|
        entry = columnar.key_bytes(columnar.text_keys.map { |slot| columns[slot].widest }.max || 0)
        held = groups.bytes(types)
        if @spilling
          widest = [widest, *columnar.text_folds.map { |slot| columns[slot].widest }].max
          state = LogicalMemory.value_bytes(0) + columnar.state_bytes(widest)
          held += groups.length * state
          entry += state
        end
        held += count * entry
        (!@query_memory || query_memory_room?(held)) && (!@spilling || held <= work_mem)
      end
    end

    # Hands the groups so far and the rows left to the row lane that would have run.
    def resumed_groups(plan, columnar, run, groups)
      scanned = @spilling && !cost_limited?
      rows = scanned ? scratch(HandoverGroups, plan.aggregates) : lane_groups(plan, charged: false)
      group_key_columns(columnar, groups).transpose.each_with_index do |key, group|
        rows.adopt(key, columnar.folds.map { |fold| packed_fold(fold, run.state, group) })
      end
      resumed = ResumedFold.new(run.source.rows(run.visited), run.visited, run.folded, run.folding, run.units, rows)
      trace_scan(plan, run.source)
      scanned ? scanned_groups(plan, resumed) : streamed_groups(plan, plan.residual_filter, resumed)
    end

    # Projections ----------------------------------------------------------------

    # Runs a projection of bare columns as project_columns does, whose answer it gives; :declined when
    # that lane has to run instead.
    def column_projection(plan, output)
      columnar = column_plan(plan) or return :declined
      return project_held_columns(plan, columnar, output) if output.cursor? || !output.code.pipeline
      run, = column_run(plan, columnar, before: ->(_) { [0, 0] })
      return :declined unless run
      return project_limited_columns(plan, output, run) if cost_limited?
      # The whole scan is paid for before a row leaves it.
      debit(run.units)
      read = run.source.length
      charge_each(read)
      trace_scan(plan, run.source)
      @paths&.filter(read) if plan.residual_filter
      rows = []
      done = run.call(output: rows) { output.pass_on(rows) }
      if done == :trap
        run.source.rows(run.visited).each_slice(FoldOrder::CHECKPOINT_ROWS) { |slice| output.code.pipeline.call(self, slice, @params, output.rows) }
      end
      charge_checked(output.rows.length) unless output.rows.empty?
      true
    end

    # As column_projection under a ceiling, where what is owed is tested as the scan goes.
    def project_limited_columns(plan, output, run)
      done = lane_attempt(plan) do
        rows = []
        outcome = run.call(output: rows) { output.pass_on(rows) }
        if outcome == :done
          debit(run.units + run.visited)
          trace_scan(plan, run.source)
          @paths&.filter(run.visited) if plan.residual_filter
        else
          each_unsettled_slice(plan, run) { |slice| output.code.pipeline.call(self, slice, @params, output.rows) }
        end
        true
      end
      output.rows.clear unless done
      charge_checked(output.rows.length) unless output.rows.empty?
      !!done
    end

    # Rows that must all pass the filter before the first is projected are held until then. So are those of
    # a cursor: its host may close it after any row, and has by then paid for the scan and what it took.
    def project_held_columns(plan, columnar, output)
      attempt = meter_mark
      run, = column_run(plan, columnar, before: ->(_) { [0, 0] })
      return :declined unless run
      rows = []
      outcome = run.call(output: rows) { break if run.state[ColumnProgram::HELD] > RUN_VALUES }
      if outcome == :ceiling
        debit([cost_headroom, 0].max)
        guard
      end
      return discard_column_run(attempt) || :declined unless outcome == :done
      debit(run.units + run.visited)
      if @query_memory
        gathered = query_memory_owner
        slots = plan.projections.map { |expression| uncollated(expression).value }
        positions = slots.each_index.uniq { |index| slots[index] }
        types = plan.projections.values_at(*positions).map(&:type)
        begin
          query_memory_add(gathered, query_memory_values_bytes(rows, positions, types))
        rescue Error => error
          raise unless cost_limited? && !FoldLane::ENDING_STATES.include?(error.sqlstate)
          return discard_column_run(attempt) || :declined
        end
      end
      trace_scan(plan, run.source)
      @paths&.filter(run.visited) if plan.residual_filter
      output.pass_all(rows)
      query_memory_release(gathered) if gathered
      true
    end

    # The same under a ceiling for a filter that makes the row operators hold all rows of the scan first. nil where
    # they have to run.
    def project_scan(plan, output)
      return if @paths
      columnar = column_plan(plan) or return
      slots = plan.projections.map { |expression| uncollated(expression).value }
      input = InputFootprint.new(self, plan, @spilling) if @query_memory
      return unless input.nil? || input.shown?(slots)
      attempt = meter_mark
      rows = []
      run = outcome = nil
      catch(JoinFrames::DECLINED) do
        run, = column_run(plan, columnar, before: :scan, input: input)
        return unless run
        outcome = run.call(output: rows) { break if run.state[ColumnProgram::HELD] > RUN_VALUES }
      end
      return discard_column_run(attempt) if outcome != :done || (owed = run.units + run.visited) >= cost_headroom
      owner = input.hold(input.kept(rows.length) + input.shown(rows, slots)) || (return discard_column_run(attempt)) if input
      debit(owed)
      output.pass_all(rows)
      query_memory_release(owner) if owner
      true
    end

    # Reports a finished pass as the lane it stands for does (execution_paths.rb).
    def trace_columns(plan, run)
      return unless @paths && plan.relations.first.base?
      trace_scan(plan, run.source)
      @paths.filter(run.visited) if plan.residual_filter
      @paths.aggregate(plan, run.folded)
    end

    def trace_scan(plan, source, index = 0, stream: false)
      return unless @paths
      built = PathCapture.built(plan.relations[index].stored)
      stream ||= plan.aggregate && (cost_limited? || @query_memory && !@spilling && !plan.group_keys.empty?)
      source.each_range do |range, length|
        @paths.add(range.low || range.high ? 'scan/range' : stream ? 'scan/stream' : 'scan/row', length, built)
      end
    end
  end
  Engine.include(PlanColumns)
end
