# frozen_string_literal: true

module JedNative
  # Groups rows that are in memory by column, for the blocks that the fold programs (column_program.rb)
  # leave to rows: several grouping sets, and aggregates that filter, order or keep their inputs. Each
  # value of a key gets a number, the keys of a set together give a row the number of its group, and an
  # aggregate is one pass over a column of values beside a column of group numbers.
  #
  # Nothing here decides an error or a stopping point. After an error, or where what is owed would reach a
  # ceiling, the meter goes back and the row operators run the block (fold_order.rb).
  module GroupedColumns
    # What cannot run here, or not twice.
    class Declined < StandardError; end

    # What an aggregate reads of the rows that pass its FILTER. `rows` are their numbers, or nil for all.
    # `order` lists places in `rows` in the order of its ORDER BY, and `distinct` tells values apart. A set
    # owes `units` for it whatever its groups, and `held` is what the footprint knows of those rows.
    Operands = Struct.new(:rows, :values, :order, :distinct, :units, :held)

    # The rows of the groups of every set, or nil. Where they take the place of the groups `together`, that
    # is what they are accounted for, and where the input is `streamed` it holds nothing.
    def grouped_columns(plan, input, together: false, streamed: false)
      rows = input.resident
      return unless rows && by_column?(rows, @query_memory) && groups_by_column?(plan)
      return if @query_memory && !GroupFootprint.measures?(self, plan, @spilling, values: true)
      footprint = GroupFootprint.new(self, plan, @spilling ? input.reserved : 0, (work_mem if @spilling), streamed) if @query_memory
      groups = paid_together do
        grouping = Grouping.new(self, plan, rows, footprint, together)
        found = grouping.rows
        raise Declined unless footprint.nil? || footprint.fits?
        [found, grouping.owed]
      end
      footprint.account if groups && footprint
      groups
    end

    # The rows that DISTINCT leaves, and what they take up: as its output, and in the entries that tell them
    # apart.
    KeptRows = Struct.new(:columns, :rows) do
      def bytes = values + rows.length * MemorySchedule::ROW
      def entries = values + rows.length * MemorySchedule::ENTRY

      private

      def values = @values ||= columns.sum { |values| LogicalMemory.payloads(values) } + rows.length * columns.length * MemorySchedule::VALUE
    end

    # The rows DISTINCT leaves of a block's projections, the first of equal ones, or nil. Under a
    # query-memory limit there has to be room for them and for an entry of each beside the input.
    def distinct_by_column(plan, rows)
      return unless by_column?(rows, @query_memory) && plan.projections.all? { |expression| repeatable?(expression) }
      paid_together do
        columns = expression_columns(plan, plan.projections, rows)
        units = columns.sum { |values| RowNumbers.hash_units(values) }
        numbers = columns.map { |values| RowNumbers.of(RowNumbers.comparable(values, self)) }
        firsts = numbers.reduce { |left, right| RowNumbers.of(RowNumbers.pairs(left, right)) }.last
        columns.map! { |values| values.values_at(*firsts) }
        kept = KeptRows.new(columns, columns.transpose)
        raise Declined if @query_memory && !distinct_fits?(kept)
        [kept, units + firsts.length * CostSchedule::STATE_ENTRY]
      end
    end

    def distinct_fits?(kept)
      query_memory_room?(kept.entries + kept.bytes) && !(@spilling && [kept.entries, kept.bytes].max > work_mem)
    end

    # Hands them on beside the entries of all of them, which are reserved for as long as that takes.
    def hold_distinct(kept, output = nil)
      if @query_memory
        owner = query_memory_owner
        query_memory_add(owner, kept.entries)
      end
      if output then (output.reserve(kept.bytes) if owner)
      else keep_batch(output = stage_rows, kept.rows, kept.bytes)
      end
      query_memory_release(owner) if owner
      output
    end

    # `measured` says that the caller accounts for what it would hold.
    def by_column?(rows, measured = false)
      typed_operators? && (measured || !@query_memory) && !@host_batch_source_charges && rows.length >= ColumnScans::MIN_ROWS && !labeled_collations?
    end

    # The result of a block that answers it with what it owes beside the charges of its expressions. After
    # an error, or too close to a ceiling, the meter goes back and the result is nil.
    def paid_together
      spent, lifetime, mark = @cost, @session_cost.total, values_mark
      @columns_room = values_room(false)
      begin
        result, owed = yield
        unless cost_limited? && owed >= cost_headroom
          debit(owed)
          return result
        end
      rescue Declined, Error
        nil
      end
      @cost, @session_cost.total = spent, lifetime
      rewind_values(mark)
      nil
    end

    def groups_by_column?(plan)
      known = plan.instance_variable_get(:@native_grouped_columns)
      return known unless known.nil?
      fits = plan.aggregates.all? { |call| grouped_call?(call) } && plan.group_expressions.all? { |expression| repeatable?(expression) }
      plan.instance_variable_set(:@native_grouped_columns, fits)
    end

    def grouped_call?(call)
      extra = call.extra
      return false if extra[:host_aggregate] || AggregateExecution::HYPOTHETICAL.include?(call.value)
      return false if extra[:distinct] && call.args.length > 1
      return false unless (extra[:aggregate_order] || []).all? { |key, _| repeatable?(key) } && (extra[:filter_expr].nil? || repeatable?(extra[:filter_expr]))
      # The fraction of a percentile has one value for the statement.
      return call.args.all? { |fraction| %i[literal param].include?(fraction.kind) } if extra[:within_group]
      call.args.all? { |argument| argument.kind == :star || repeatable?(argument) }
    end

    # Whether evaluating the expression again does and costs the same, with no code of the host's and no
    # query.
    def repeatable?(expression)
      !volatile_expression?(expression) && ColumnProgram.nodes(expression).none? { |node| ColumnProgram::UNCALLED_KINDS.include?(node.kind) }
    end

    # The values of expressions over each of the rows, one Array for each expression. All that a block computes
    # so has to find room together, before the footprint tells what the row operators would hold of it.
    def expression_columns(plan, expressions, rows)
      expressions.map do |expression|
        next rows.map { |row| row[expression.value] } if expression.kind == :column
        values = computed_values(row_places(plan), expression, rows, @columns_room)
        @columns_room -= LogicalMemory.payloads(values, expression.type) if values && @columns_room
        values || rows.map do |row|
          value = evaluate(expression, row)
          raise Declined if @columns_room && (@columns_room -= value_size(value)).negative?
          value
        end
      end
    end

    # One run of a block's grouping.
    class Grouping
      # What is owed beside the charges of the expressions, which were paid as they ran.
      attr_reader :owed

      def initialize(engine, plan, rows, footprint, together)
        @engine, @plan, @input, @footprint, @together = engine, plan, rows, footprint, together
        @columns, @numbers, @hashed = {}, {}, {}
        @owed = 0
      end

      # The row of each group, set after set, each in the order its rows open them.
      def rows
        @footprint&.computed(Array.new(@plan.group_expressions.length) { |index| column(@plan.input_width + index) })
        @operands = @plan.aggregates.map { |call| operands(call) }
        @plan.group_sets.each_with_index.flat_map { |set, index| set_rows(set, index.zero?) }
      end

      private

      def set_rows(set, first)
        numbers, firsts = numbers(set)
        kept = set.to_h { |slot| [slot, column(slot).values_at(*firsts)] }
        # A group notes a key once for each time that the set names it.
        @footprint&.open(kept.values_at(*set), set.map { |slot| @engine.input_slot_type(@plan, slot) }, firsts.length, numbers)
        @owed += set.sum { |slot| hashed(slot) } + (set.empty? ? 0 : firsts.length * CostSchedule::STATE_ENTRY)
        results = @plan.aggregates.each_with_index.map { |call, index| results(call, @operands[index], numbers, firsts.length, first) }
        positions, masks = @engine.group_set_shape(@plan, set)
        keys = @plan.group_keys.each_with_index.map { |slot, index| positions[index] ? kept[slot] : Array.new(firsts.length) }
        rows = [*keys, *results, *masks.map { |mask| Array.new(firsts.length, mask) }].transpose
        @footprint&.close(rows, @together)
        test
        rows
      end

      # There may be thousands of sets, and as many aggregates, so none goes on once a limit is reached.
      def test
        raise Declined if @engine.cost_limited? && @owed >= @engine.cost_headroom || @footprint && !@footprint.fits?
      end

      # Input columns ------------------------------------------------------

      def column(slot)
        return @columns[slot] ||= @input.map { |row| row[slot] } if slot < @plan.input_width
        @expressions ||= @engine.expression_columns(@plan, @plan.group_expressions, @input)
        @expressions[slot - @plan.input_width]
      end

      SIZELESS = %w[i16 i32 i64 boolean date time timestamp timestamptz f32 f64].freeze

      # What hashing a key of every row costs.
      def hashed(slot)
        @hashed[slot] ||= SIZELESS.include?(@engine.input_slot_type(@plan, slot)) ? 0 : RowNumbers.hash_units(column(slot))
      end

      # The number of each row's group, and the first row of each group. A set starts from the numbers of
      # the longest prefix of its keys that is known; only those of its own prefixes are kept.
      def numbers(set)
        return [Array.new(@input.length, 0), [0]] if set.empty?
        @numbers.select! { |known, _| known == set.first(known.length) }
        @numbers[set] ||= begin
          last = RowNumbers.of(RowNumbers.comparable(column(set.last), @engine))
          set.length > 1 ? RowNumbers.of(RowNumbers.pairs(numbers(set[0...-1]), last)) : last
        end
      end

      # Aggregates ---------------------------------------------------------

      def operands(call)
        extra, taken, rows = call.extra, @input, nil
        paid = @engine.instance_variable_get(:@cost)
        allocated, patterns = @engine.values_mark
        if (filter = extra[:filter_expr])
          accepted = values_of(filter, nil)
          rows = accepted.each_index.select { |index| accepted[index] == true }
          taken = KeyOrder.gather(@input, rows)
        end
        arguments = extra[:within_group] ? [] : call.args
        values = arguments.map { |argument| values_of(argument, rows, taken) unless argument.kind == :star }
        keys = (extra[:aggregate_order] || []).map { |key, _| values_of(key, rows, taken) }
        # Every set evaluates them again, but only the first pays for a pattern.
        repeated = @plan.group_sets.length - 1
        raise Declined if repeated.positive? && @engine.values_mark.last != patterns
        @owed += repeated * (@engine.instance_variable_get(:@cost) - paid)
        @engine.consume_scalar_bytes(repeated * (@engine.scalar_bytes - allocated)) if repeated.positive? && @engine.scalar_bytes > allocated
        units = taken.length * (@engine.row_operand?(call) ? 2 : 1)
        unless keys.empty?
          order = key_order(call, keys)
          # A numeric percentile_cont sorts its values as floats, which have no size.
          units += keys.sum { |key| KeyOrder.key_units(key) } unless call.value == 'percentile_cont' && %w[i16 i32 i64 decimal f32 f64].include?(extra[:aggregate_order][0][0].type)
          values = keys if extra[:within_group]
        end
        distinct = RowNumbers.comparable(values.first, @engine) if extra[:distinct]
        held = @footprint&.inputs(call, values, keys)
        values = values.map { |column| column && KeyOrder.gather(column, order) } if order && !distinct
        Operands.new(rows, values, order, distinct, units, held)
      end

      # An expression's values over the rows `rows` numbers, which are `taken`.
      def values_of(expression, rows, taken = @input)
        case expression.kind
        when :column
          values = column(expression.value)
          rows ? KeyOrder.gather(values, rows) : values
        when :literal, :param then Array.new(taken.length, @engine.evaluate(expression, []))
        else @engine.expression_columns(@plan, [expression], taken).first
        end
      end

      def key_order(call, keys)
        keys = call.extra[:aggregate_order].each_with_index.map do |(_, order), index|
          codes = KeyOrder.codes(keys[index]) or raise Declined
          KeyOrder::Key.new(codes, @engine.descending_order?(order), @engine.nulls_first_order?(order))
        end
        KeyOrder.permutation(keys)
      end

      # The result of an aggregate in each of `count` groups. `numbers` are the groups of all rows.
      def results(call, operands, numbers, count, first)
        rows = operands.rows
        numbers = KeyOrder.gather(numbers, rows) if rows
        values, held, groups = operands.values, operands.held, numbers
        if operands.distinct
          order = fresh(call, operands, numbers)
          values = values.map { |column| KeyOrder.gather(column, order) }
          numbers = groups = KeyOrder.gather(numbers, order)
          held = held&.at(order)
          rows = rows ? KeyOrder.gather(rows, order) : order
          @footprint&.distinct(call, values.first, numbers)
        elsif operands.order then numbers = KeyOrder.gather(numbers, operands.order)
        end
        @owed += operands.units
        test
        @totals = @packed = nil
        results = fold(call, values, numbers, count)
        @footprint&.states(call, values.first, @totals, results, rows: rows, packed: @packed)
        @footprint&.keep(call, held, groups, values.first, results, numbers) if held
        results
      end

      # The places of the values that are new to their group, in the order of the aggregate.
      def fresh(call, operands, numbers)
        kept, seen = Array.new(numbers.length), {}
        keeps_null = @engine.distinct_keeps_null?(call)
        index = -1
        operands.distinct.each do |value|
          index += 1
          next if value.nil? && !keeps_null
          held = (seen[numbers[index]] ||= {})
          next if held.key?(value)
          held[value] = kept[index] = true
        end
        @owed += RowNumbers.hash_units(operands.values.first)
        @owed += seen.each_value.sum(&:length) * CostSchedule::STATE_ENTRY
        (operands.order || (0...numbers.length).to_a).select { |place| kept[place] }
      end

      def fold(call, values, numbers, count)
        operand = values.first
        case call.value
        when 'count' then return GroupFolds.counts(operand, numbers, count)
        when 'sum', 'avg' then results = sums(call, operand, numbers, count)
        when 'min', 'max' then results = extremes(call, operand, numbers, count)
        when 'string_agg' then results = joined(call, values, numbers, count)
        when 'array_agg' then results = arrays(call, operand, numbers, count)
        when 'percentile_cont', 'percentile_disc' then results = percentiles(call, operand, numbers, count)
        when 'mode' then results = modes(operand, numbers, count)
        end
        results || folded(call, values, numbers, count)
      end

      # Any other aggregate folds the values of one group after another.
      def folded(call, values, numbers, count)
        raise Declined if call.extra[:within_group]
        tuples = values.length == 1 ? values.first.map { |value| [value] } : values.transpose
        @packed = 0 if @footprint
        GroupFolds.lists(tuples, numbers, count).map do |list|
          state = @engine.aggregate_state(call)
          list&.each { |tuple| state.add.call(tuple) }
          @packed += state.pack.call.sum { |value| LogicalMemory.value_bytes(value) } if @footprint && state.pack
          state.result.call
        end
      end

      def sums(call, values, numbers, count)
        case call.type
        when 'f64'
          return unless values.all? { |value| value.nil? || value.instance_of?(Float) && value.finite? }
          totals, counts = GroupFolds.sums(values, numbers, count, 0.0)
          raise Declined unless totals.all? { |total| total.nil? || total.finite? }
          return totals if call.value == 'sum'
          totals.each_with_index.map { |total, group| total && Types.binary('/', total, counts[group].to_f, type: 'f64') }
        when 'i64'
          return unless values.all? { |value| value.nil? || value.instance_of?(Integer) }
          totals, = GroupFolds.sums(values, numbers, count, 0)
          raise Declined if totals.any? { |total| total && total.bit_length > 63 }
          totals
        when 'decimal' then decimal_sums(call, values, numbers, count)
        end
      end

      def decimal_sums(call, values, numbers, count)
        scales = nil
        case values.find { |value| !value.nil? }
        when nil then return Array.new(count)
        when Integer then return unless values.all? { |value| value.nil? || value.instance_of?(Integer) }
        when Decimal
          return unless values.all? { |value| value.nil? || value.instance_of?(Decimal) }
          scales = values.map { |value| value&.scale }
          values = values.map { |value| value&.coefficient }
        else return
        end
        fixed = scales.nil? ? 0 : scales.find { |scale| !scale.nil? }
        fixed = nil if scales && scales.any? { |scale| scale && scale != fixed }
        totals, held, counts, work = GroupFolds.decimal_sums(values, scales, fixed, numbers, count)
        @owed += work
        @totals = totals.each_with_index.map { |total, group| total && Decimal.new(total, fixed || held[group], check: false) }
        @totals.each_with_index.map { |total, group| total && @engine.sum_result(call, total, counts[group]) }
      end

      def extremes(call, values, numbers, count)
        least = call.value == 'min'
        if values.find { |value| !value.nil? }.is_a?(String)
          return unless values.all? { |value| value.nil? || value.instance_of?(String) }
          results, work = GroupFolds.text_extremes(values, numbers, count, least)
          @owed += work
          return results
        end
        codes = KeyOrder.codes(values) or return
        GroupFolds.extremes(values, codes, numbers, count, least)
      end

      # Each value after the first of a group comes after its own row's delimiter.
      def joined(call, (values, delimiters), numbers, count)
        return unless call.type == 'text' && call.args[1].kind == :literal && [*values, delimiters.first].all? { |value| value.nil? || value.instance_of?(String) }
        delimiter = delimiters.first.to_s
        GroupFolds.lists(values, numbers, count, nulls: false).map { |list| list&.join(delimiter) }
      end

      def arrays(call, values, numbers, count)
        element = call.args.first.type
        return if element.end_with?('[]')
        lists = GroupFolds.lists(values, numbers, count)
        return lists.map { |list| list && @engine.cast_value(list, call.type) } unless call.type == "#{element}[]" && (element == 'text' || HostValues::PLAIN_TYPES.include?(element))
        lists.map { |list| list && ArrayValue.new(list, element_type: element) }
      end

      def percentiles(call, values, numbers, count)
        # A fraction outside its range is an error of the first group.
        fraction = call.args.first && @engine.evaluate(call.args.first, [])
        raise Declined if fraction.is_a?(Array)
        GroupFolds.lists(values, numbers, count, nulls: false).map { |list| @engine.aggregate_percentile(call.value, fraction, list || []) }
      end

      # The most frequent value, and the first of several in the order of the aggregate, whose equal
      # values are side by side.
      def modes(values, numbers, count)
        GroupFolds.lists(values, numbers, count, nulls: false).map do |list|
          next unless list
          best = most = held = nil
          run = 0
          list.each do |value|
            run = run.positive? && Types.compare(held, value).zero? ? run + 1 : 1
            held = value if run == 1
            best, most = held, run if most.nil? || run > most
          end
          best
        end
      end
    end

    # Numbers for the values of a column, in the order they appear.
    module RowNumbers
      module_function

      # The number of each value, and the first place of each number.
      def of(values)
        places = {}
        numbers = values.map { |value| places[value] ||= places.length }
        firsts, row = [], 0
        count = places.length
        while firsts.length < count
          firsts << row if numbers[row] == firsts.length
          row += 1
        end
        [numbers, firsts]
      end

      # One value for each two numbers of a row.
      def pairs(left, right)
        width, (others, _), index = right.last.length, right, -1
        left.first.map { |number| number * width + others[index += 1] }
      end

      # Values that a Hash tells apart as grouping does.
      def comparable(values, engine)
        case values.find { |value| !value.nil? }
        when nil, Integer, String, true, false then values
        when Decimal then KeyOrder.codes(values) || values
        else values.map { |value| engine.shared_nan(value) }
        end
      end

      # What charging each value as a hash key adds up to.
      def hash_units(values)
        values.sum { |value| value.nil? || value.is_a?(Integer) ? 0 : ColumnProgram.hash_work(LogicalMemory.payload(value)) }
      end
    end

    # Folds of a column beside the numbers of its rows' groups. A pass goes over a run of rows at a time,
    # since the JITs compile a method that is called often and not a loop that runs long.
    module GroupFolds
      RUN = 512

      module_function

      def each_run(length)
        first = 0
        while first < length
          last = first + RUN
          last = length if last > length
          yield first, last
          first = last
        end
      end

      def counts(values, numbers, count)
        counts = Array.new(count, 0)
        each_run(numbers.length) { |first, last| values ? count_values(values, numbers, counts, first, last) : count_rows(numbers, counts, first, last) }
        counts
      end

      def count_rows(numbers, counts, first, last)
        while first < last
          counts[numbers[first]] += 1
          first += 1
        end
      end

      def count_values(values, numbers, counts, first, last)
        while first < last
          counts[numbers[first]] += 1 unless values[first].nil?
          first += 1
        end
      end

      # The values of each group, or nil for a group without one.
      def lists(values, numbers, count, nulls: true)
        lists = Array.new(count)
        each_run(numbers.length) { |first, last| list_run(values, numbers, lists, nulls, first, last) }
        lists
      end

      def list_run(values, numbers, lists, nulls, first, last)
        while first < last
          value = values[first]
          if nulls || !value.nil?
            group = numbers[first]
            list = lists[group]
            list ? list << value : lists[group] = [value]
          end
          first += 1
        end
      end

      # Adds the values, none of which is NULL, to the `totals` of their groups.
      def add(values, numbers, totals)
        each_run(numbers.length) { |first, last| add_run(values, numbers, totals, first, last) }
      end

      def add_run(values, numbers, totals, first, last)
        while first < last
          totals[numbers[first]] += values[first]
          first += 1
        end
      end

      def sums(values, numbers, count, zero)
        totals, counts = Array.new(count), Array.new(count, 0)
        each_run(numbers.length) { |first, last| sum_run(values, numbers, totals, counts, zero, first, last) }
        [totals, counts]
      end

      def sum_run(values, numbers, totals, counts, zero, first, last)
        while first < last
          value = values[first]
          unless value.nil?
            group = numbers[first]
            totals[group] = (totals[group] || zero) + value
            counts[group] += 1
          end
          first += 1
        end
      end

      # The sums of coefficients at the scale `fixed`, or at the largest scale each group has met, and what
      # the additions cost (cost.md §3 "Aggregate folds").
      def decimal_sums(values, scales, fixed, numbers, count)
        totals, counts, held, work = Array.new(count), Array.new(count, 0), Array.new(count, 0), 0
        each_run(numbers.length) do |first, last|
          work += if fixed then fixed_run(values, fixed, numbers, totals, counts, first, last)
                  else scaled_run(values, scales, held, numbers, totals, counts, first, last)
                  end
        end
        [totals, held, counts, work]
      end

      def fixed_run(values, scale, numbers, totals, counts, first, last)
        work, opening = 0, (scale + 3) / 4
        while first < last
          value = values[first]
          unless value.nil?
            group = numbers[first]
            counts[group] += 1
            total = totals[group]
            size = value < 0 ? -value : value
            if total.nil?
              # The sum starts as a zero of scale zero, whose digits at the operand's scale count.
              groups = ColumnProgram.groups(size)
              work += (groups > opening ? groups : opening) - 1 if groups > 1 || opening > 1
              totals[group] = value
            else
              other = total < 0 ? -total : total
              size = other if other > size
              work += size < 100_000_000 ? 1 : ColumnProgram.groups(size) - 1 if size >= 10_000
              totals[group] = total + value
            end
          end
          first += 1
        end
        work
      end

      def scaled_run(values, scales, held, numbers, totals, counts, first, last)
        work = 0
        while first < last
          value = values[first]
          unless value.nil?
            group, scale = numbers[first], scales[first]
            counts[group] += 1
            total, gap = totals[group] || 0, scale - held[group]
            work += addition_work(total, value, gap)
            if gap > 0
              total *= Decimal.power(gap)
              held[group] = scale
            elsif gap < 0 then value *= Decimal.power(-gap)
            end
            totals[group] = total + value
          end
          first += 1
        end
        work
      end

      # The work of adding `value`, whose scale is `gap` more than the sum's: the digit groups of the longer
      # one at the larger scale, less one. A zero gains digits as well.
      def addition_work(total, value, gap)
        total = -total if total < 0
        value = -value if value < 0
        if gap != 0
          moved = gap > 0 ? total : value
          digits = (moved == 0 ? 0 : Decimal.digits(moved)) + (gap > 0 ? gap : -gap)
          other = gap > 0 ? value : total
          other = other == 0 ? 0 : Decimal.digits(other)
          digits = other if other > digits
          return digits > 4 ? (digits + 3) / 4 - 1 : 0
        end
        size = total > value ? total : value
        size < 10_000 ? 0 : size < 100_000_000 ? 1 : ColumnProgram.groups(size) - 1
      end

      # The least or greatest value of each group, by the Integers the values compare as.
      def extremes(values, codes, numbers, count, least)
        best, results = Array.new(count), Array.new(count)
        each_run(numbers.length) { |first, last| extreme_run(values, codes, numbers, best, results, least, first, last) }
        results
      end

      def extreme_run(values, codes, numbers, best, results, least, first, last)
        while first < last
          code = codes[first]
          unless code.nil?
            group = numbers[first]
            held = best[group]
            if held.nil? || (least ? code < held : code > held)
              best[group] = code
              results[group] = values[first]
            end
          end
          first += 1
        end
      end

      # The same for text, where a comparison costs the characters of the shorter value, less one.
      def text_extremes(values, numbers, count, least)
        results, work = Array.new(count), 0
        each_run(numbers.length) { |first, last| work += text_run(values, numbers, results, least, first, last) }
        [results, work]
      end

      def text_run(values, numbers, results, least, first, last)
        work = 0
        while first < last
          value = values[first]
          unless value.nil?
            group = numbers[first]
            held = results[group]
            if held.nil? then results[group] = value
            else
              size, other = held.length, value.length
              size = other if other < size
              work += size - 1 if size > 1
              results[group] = value if least ? (value <=> held) < 0 : (value <=> held) > 0
            end
          end
          first += 1
        end
        work
      end
    end
  end
  Engine.include(GroupedColumns)
end
