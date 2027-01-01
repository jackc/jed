# frozen_string_literal: true

module JedNative
  # Grouping and the window stage of a plan. A grouped row holds the grouping
  # keys, the aggregate results and the GROUPING masks; a window appends its
  # keys and then its results to the row it reads.
  # A subquery of a grouped row names the slots of the row that was grouped.
  module GroupedScopes
    def correlated(columns, row)
      slots = columns.instance_variable_get(:@native_group_slots)
      row = slots.map { |index| index && row[index] } if slots
      super(columns, row) { yield }
    end
  end

  module PlanGroups
    def grouped_rows(plan, input, columnar: false)
      @plan_run.profile&.at(:aggregate)
      @paths&.aggregate(plan, input.length)
      rows = grouped_columns(plan, input, together: columnar)
      if rows
        input.is_a?(SpooledRows) ? discard(input) : input.close
        return rows.each_with_object(stage_rows) { |row, output| output << row }
      end
      if input.is_a?(SpooledRows)
        rows = input.resident if input.length <= FEW_ROWS && !@query_memory
        return spooled_groups(plan, input) unless rows
        discard(input)
        input = RowBuffer.new(self, rows: rows)
      end
      append_group_keys(plan, input)
      output = RowBuffer.new(self)
      folded = []
      plan.group_sets.each do |set|
        owners = {} if @query_memory
        groups, runs = fold_groups(input.rows, group_key_reader(set), plan.aggregates, whole: set.empty?, owners: owners)
        finish_plan_groups(plan, set, groups, runs, owners, output, held: (folded if columnar))
      end
      release_folded(folded, output)
      input.close
      output
    end

    # As many rows are grouped in memory also where a statement may spill.
    FEW_ROWS = 1024

    def append_group_keys(plan, input)
      return if plan.group_expressions.empty?
      return input.append_values(plan.group_expressions) if @query_memory
      kernel = native_compiled_relation_keys(plan.group_expressions)
      keys = kernel.call(self, input.rows, @params).each if kernel
      input.extend_rows { |row| keys ? keys.next : plan.group_expressions.map { |expression| evaluate(expression, row) } }
    end

    def group_key_reader(set)
      set.empty? ? AggregateExecution::EMPTY_GROUP_KEYS : ->(row, _) { set.map { |slot| row[slot] } }
    end

    # Where each grouping key of the plan is in the keys of `set`, and the
    # GROUPING masks of its rows.
    def group_set_shape(plan, set)
      positions = plan.group_keys.map { |slot| set.index(slot) }
      masks = plan.groupings.map do |keys|
        keys.reduce(0) { |mask, key| (mask << 1) | (positions[key] ? 0 : 1) }
      end
      [positions, masks]
    end

    # Reduces each group to its row, in creation order. A columnar fold keeps
    # its groups reserved until the last one is finished.
    def finish_plan_groups(plan, set, groups, runs, owners, output, held: nil)
      positions, masks = group_set_shape(plan, set)
      settled = 0
      groups.each do |values, group|
        keys = positions.map { |position| position && values[position] }
        results = with_group_row(keys) do
          with_fold_owner(owners && owners[values]) do
            next runs.fetch(values).map { |run| run.finish.call } if runs
            plan.aggregates.map do |call|
              settled += 1
              compute_aggregate(call, group)
            end
          end
        end
        row = keys + results + masks
        if held
          held << [owners && owners[values], row]
        else
          query_memory_release(owners[values]) if owners
          output << row
        end
      end
    rescue Error => error
      charge_folds(groups, plan.aggregates, settled: settled) unless runs || FoldLane::ENDING_STATES.include?(error.sqlstate)
      raise
    end

    def release_folded(folded, output)
      folded.each { |owner, _| query_memory_release(owner) if owner }
      folded.each { |_, row| output << row }
    end

    # The grouped row an ordered-set aggregate's direct arguments read.
    def with_group_row(row)
      enclosing, @underway.group_row = @underway.group_row, row
      yield
    ensure
      @underway.group_row = enclosing
    end

    # Subqueries of a grouped row's expressions still name input columns.
    def map_grouped_subqueries(plan)
      return unless plan.aggregate
      mapping = Array.new(plan.input_width) { |slot| plan.group_keys.index(slot) }
      expressions = [*plan.projections, plan.having, *plan.order_expressions, *plan.window_keys,
                     *plan.windows.flat_map { |window| [*window.arguments, window.filter] },
                     *plan.aggregates.flat_map { |call| call.extra.is_a?(Hash) && call.extra[:native_group_arguments] || [] }].compact
      expressions.each do |expression|
        expression_nodes(expression).each do |node|
          next unless node.extra.is_a?(Hash) && node.extra[:scope] && node.extra[:native_subplan]
          scope = node.extra[:scope].dup
          scope.instance_variable_set(:@native_group_slots, mapping)
          node.extra = node.extra.merge(scope: scope)
        end
      end
    end

    # Columnar folds ------------------------------------------------------

    # Whether the aggregates fold straight from a scan, whose rows are then
    # never reserved (cost.md §6.1, memory.md §5.4).
    def columnar_fold?(plan)
      plan.columnar = plan_folds_columns?(plan) if plan.columnar.nil?
      plan.columnar && !plan.contradiction? && (!fold_attempt?(plan) || discardable_fold?(plan))
    end

    def plan_folds_columns?(plan)
      plan.windows.empty? && !plan.distinct && !plan.distinct_on && scans_range?(plan) && folds_one_scan?(plan)
    end

    def scans_range?(plan) = %i[full primary].include?((plan.physical.accesses.first || PlanAccess::FULL).kind)

    def folds_one_scan?(plan, aggregates = plan.aggregates)
      return false unless plan.aggregate && plan.relations.length == 1 && plan.relations.first.base?
      return false if plan.aggregates.empty? || plan.group_sets.length != 1 || !plan.groupings.empty?
      return false unless plan.group_sets.first == plan.group_keys && aggregates.all? { |call| lane_aggregate?(call) }
      types = plan.relations.first.columns.map { |column| column[:type] } + plan.group_expressions.map(&:type)
      plan.group_keys.all? { |slot| lane_key_type?(types[slot]) } && plan.group_expressions.all? { |key| discard_safe?(key) }
    end

    # The groups of such a scan for a later stage, or where a subquery of the filter keeps the lanes above
    # away. The row operators read the whole input first, which a memory limit can tell (InputFootprint), and
    # they report what stops them where it is. So does a fold under a ceiling whose HAVING or order may not be
    # given up half way (cost.md §6.1).
    def staged_groups(plan)
      return if plan.contradiction? || !folds_one_scan?(plan) || !scans_range?(plan) && !reads_index?(plan)
      columnar = column_plan(plan) or return
      if @query_memory
        input = scanned_input(plan) or return
        tracked = :rows if @spilling && columnar.shrinks?
        columnar = columnar.variant(slots: !input.slots.nil?, tracked: tracked) || return if input.slots || tracked
      end
      staged_columns(plan, columnar, input, before: :scan)
    end

    def staged_columns(plan, columnar, input, before: nil)
      attempt = meter_mark
      finished = catch(JoinFrames::DECLINED) do
        run, groups = column_run(plan, columnar, width: fold_width(plan.aggregates), before: before, input: input)
        [fold_columns(plan, columnar, run, groups, attempt, input: input) { discard_column_run(attempt) }]
      end
      return discard_column_run(attempt) unless finished
      rows, = finished
      # At the ceiling it depends on the order of the work whether the block can go on.
      return rows if rows.nil? || !(cost_limited? && cost_headroom <= 0)
      discard(rows) if rows.is_a?(SpooledRows)
      discard_column_run(attempt)
    rescue Error => error
      raise if attempt.nil? || error.sqlstate == '57014'
      discard_column_run(attempt)
    end

    # Whether the rows come from one range of an ordered index that a pass can read.
    def reads_index?(plan) = !@paths && IndexReader.reads?(plan.relations.first.stored, plan.physical.accesses.first)

    # A run that evaluates an expression or a FILTER, or runs under a ceiling, may be
    # discarded, so everything it evaluates must be safe to run again.
    def fold_attempt?(plan)
      cost_limited? || !plan.group_expressions.empty? || plan.aggregates.any? do |call|
        next true if call.extra[:filter_expr]
        operand = call.args.first
        # Neither names another value than the column's: one picks a comparison, the other reads a host value's carrier.
        operand = operand.args.first while %i[collate aggregate_lane].include?(operand.kind)
        !%i[column star].include?(operand.kind)
      end
    end

    def discardable_fold?(plan)
      (plan.filter.nil? || discard_safe?(plan.filter)) && (plan.having.nil? || discard_safe?(plan.having, groups: true)) &&
        plan.order_expressions.all? { |expression| discard_safe?(expression, groups: true) }
    end

    # The finished groups of a columnar fold, kept by HAVING and sorted. When it
    # evaluates an expression or runs under a ceiling, an error discards what it
    # did: the answer is nil, and the ordinary stages report their own error.
    def columnar_groups(plan, code)
      return finished_groups(plan, folded_columns(plan), code) unless fold_attempt?(plan) && (cost_limited? || @query_memory || @spilling)
      lane_attempt(plan) { finished_groups(plan, folded_columns(plan), code) }
    end

    # Runs a columnar lane that the ordinary stages may replace (cost.md §6.1).
    # The answer is nil after a SQL error, which discards all the lane did.
    def lane_attempt(plan)
      attempt, opened = meter_mark, @scratch&.keys
      profile = @plan_run.profile
      recorded = profile&.snapshot
      begin
        yield
      rescue Error => error
        raise if FoldLane::ENDING_STATES.include?(error.sqlstate)
        (@scratch.keys - opened).each { |owner| discard(owner) } if opened
        meter_rewind(attempt)
        profile&.restore(recorded)
        @paths&.fallback(plan)
        nil
      end
    end

    def finished_groups(plan, rows, code)
      rows = kept_groups(plan, rows)
      plan.sorted? ? sort_rows(plan, rows, code) : rows
    end

    def folded_columns(plan)
      rows = column_groups(plan) and return rows
      whole = plan.group_keys.empty?
      filter = plan.residual_filter
      rows = held_groups(plan) and return rows if cost_limited? || @spilling || @query_memory && !whole
      return streamed_groups(plan, filter) if cost_limited?
      return scanned_groups(plan) if @spilling
      free = [filter, *plan.group_expressions, *fold_inputs(plan.aggregates)].compact.all? { |expression| trap_free?(expression) }
      # A group can be refused once the scan is under way: the rows after it are never read.
      return free ? gathered_groups(plan, filter) : streamed_groups(plan, filter) if @query_memory && !whole
      if whole && @query_memory
        # The one group is open before the scan reads a row, or a subquery of the filter runs.
        group = query_memory_owner
        query_memory_add(group, MemorySchedule::ENTRY)
      end
      rows = scanned_rows(plan, filter && row_test(filter))
      query_memory_release(group)
      grouped_rows(plan, RowBuffer.adopt(self, rows, nil), columnar: true)
    end

    # Folds by column the rows of a scan that would all fit within the limits, or answers nil. The account is
    # of the groups alone, as if each row had been folded when it was read.
    def held_groups(plan)
      return if !typed_operators? || !groups_by_column?(plan)
      stored = plan.relations.first.stored
      room = [(work_mem if @spilling), (query_memory_room if @query_memory)].compact.min
      return if room && stored[:rows].length * (MemorySchedule::ROW + stored[:columns].length * MemorySchedule::VALUE) > room
      attempt, peak = meter_mark, @query_memory&.peak
      rows = column_rows(plan, 0, nil, plan.residual_filter, residual: true) or return
      held = rows.resident or return discard_rows(rows, attempt)
      rows.is_a?(SpooledRows) ? discard(rows) : rows.close
      @query_memory.peak = peak if @query_memory
      groups = grouped_columns(plan, RowBuffer.adopt(self, held, nil), together: true, streamed: true) or return discard_column_run(attempt)
      @paths&.aggregate(plan, held.length)
      return RowBuffer.adopt(self, groups, nil) unless @query_memory || @spilling
      groups.each_with_object(stage_rows) { |row, output| output << row }
    end

    # The rows of a lane's scan and what they owe beside the rows themselves.
    def lane_rows(plan)
      stored = plan.relations.first.stored
      ranges = primary_ranges(stored, plan.physical.accesses.first || PlanAccess::FULL)
      units = ranges.sum { |range| primary_range_units(stored, range, touched_ordinals(plan, 0)) }
      [Enumerator.new { |output| ranges.each { |range| each_primary_row(stored, range, false, path: 'scan/stream') { |row| output << row } } }, units]
    end

    def lane_keys(plan)
      return AggregateExecution::EMPTY_GROUP_KEYS if plan.group_keys.empty?
      width = plan.input_width
      ->(row, _) { plan.group_keys.map { |slot| slot < width ? row[slot] : evaluate(plan.group_expressions[slot - width], row) } }
    end

    # Each row is folded before the next is read. `resumed` is a fold the column lane began.
    def streamed_groups(plan, filter, resumed = nil)
      rows, units = resumed ? [resumed.rows, resumed.units] : lane_rows(plan)
      groups = resumed ? resumed.groups : lane_groups(plan, charged: false)
      read, folded = with_fold_owner(nil) do
        fold_lane(rows, filter && row_test(filter), lane_keys(plan), groups, width: fold_width(plan.aggregates), scan_units: units, resumed: resumed)
      end
      charge_state_entry(groups.length) unless plan.group_keys.empty?
      if @paths
        @paths.filter(read) if filter
        @paths.aggregate(plan, folded)
      end
      finish_lane_groups(plan, groups)
    end

    # The same fold where no expression can fail: a group keeps its rows, and its
    # aggregates reduce them when the scan is over.
    def gathered_groups(plan, filter)
      profile = @plan_run.profile
      rows, units = lane_rows(plan)
      test, keys = filter && row_test(filter), lane_keys(plan)
      groups, owners = {}, {}
      read = kept = 0
      begin
        rows.each do |row|
          read += 1
          if test
            profile&.at(:filter)
            next unless test.call(self, row, @params) == true
          end
          kept += 1
          profile&.at(:aggregate)
          key = keys.call(row, nil)
          charge_hash_keys(key)
          key = grouping_key(key)
          open_fold_entry(key, owners) unless groups.key?(key)
          (groups[key] ||= []) << row
        end
      rescue Error => error
        # What the scan and the folds owe by the row is settled only when the scan completes (cost.md §6.1).
        charge_folds(groups, plan.aggregates, charged: false) if error.sqlstate == '54P05'
        raise
      end
      profile&.at(:scan)
      debit(units + read)
      stream_counts(plan, read, kept, 0) if profile
      @paths&.filter(read) if filter
      @paths&.aggregate(plan, kept)
      profile&.at(:aggregate)
      charge_state_entry(groups.length)
      output, folded = RowBuffer.new(self), []
      finish_plan_groups(plan, plan.group_keys, groups, nil, owners, output, held: folded)
      release_folded(folded, output)
      output
    end

    # Windows -------------------------------------------------------------

    # The rows with their window results, in the order the block returns them.
    # A window reads its whole input from memory.
    def windowed_rows(plan, rows)
      input = rows
      rows = resident_rows(plan, input) if input.is_a?(SpooledRows)
      append_windows(plan, rows)
      rows.arrange(rows.rows.reverse) if plan.physical.primary_order == :reverse
      return rows if input.equal?(rows)
      output = scratch(SpooledRows).take(rows)
      discard(input)
      output
    end

    # Computes the window calls over every row and appends their results.
    def append_windows(plan, rows)
      return if rows.empty?
      facts = block_facts(plan)
      facts.windows ||= plan.windows.map { |window| resolved_plan_window(plan, window) }
      rows.append_values(plan.window_keys, row_places(plan))
      enclosing = [@underway.query_memory_window_partition_owner]
      @underway.query_memory_window_partition_owner = query_memory_owner if @query_memory
      # What the entry operators evaluate over. The rows stay the same objects for every call.
      contexts = nil
      shared = {}
      # Equal definitions partition and sort once, before any call is computed.
      facts.windows.each_with_index do |window, index|
        shared[window.definition] ||= typed_window_order(rows.rows, plan.windows[index], window) ||
                                      window_partitions(contexts ||= rows.map { |row| [row, nil] }, window.partition, window.order, window.spec[:order_by])
      end
      results = plan.windows.each_with_index.map do |window, index|
        resolved = facts.windows[index]
        order = shared[resolved.definition]
        typed = typed_window_values(rows.rows, order, resolved) if order.is_a?(TypedWindows::WindowOrder)
        (typed || entry_window_values(resolved, order, contexts ||= rows.map { |row| [row, nil] })).tap do |values|
          query_memory_add_values(rows.owner, values, resolved.call.type) if @query_memory
        end
      end
      position = -1
      if results.length == 1
        # A row of a file loads its values when asked, which a splat does not.
        return rows.arrange(rows.map { |row| row.instance_of?(Array) ? [*row, results[0][position += 1]] : row + [results[0][position += 1]] })
      end
      results = results.transpose
      rows.arrange(rows.map { |row| row + results[position += 1] })
    ensure
      if enclosing
        query_memory_release(@underway.query_memory_window_partition_owner) if @query_memory && @underway.query_memory_window_partition_owner
        @underway.query_memory_window_partition_owner = enclosing[0]
      end
    end

    # The values of a call computed from the entries of its partitions.
    def entry_window_values(resolved, order, contexts)
      partitions = order.is_a?(TypedWindows::WindowOrder) ? order.partitions(contexts) : order
      enclosing, @window_values = @window_values, Array.new(contexts.length)
      partitions.each { |partition| evaluate_window_partition(resolved.call, resolved.spec, resolved.frame, partition) }
      @window_values
    ensure
      @window_values = enclosing
    end

    ResolvedPlanWindow = Struct.new(:definition, :call, :spec, :partition, :order, :frame, :places)

    def resolved_plan_window(plan, window)
      call = window.call.dup
      call.args = window.arguments unless window.arguments.empty?
      call.extra = call.extra.merge(filter_expr: window.filter) if window.filter
      order = window.order.map do |slot|
        key = Expression.new(kind: :column, type: window_slot_type(plan, slot.slot), value: slot.slot)
        key.collation = slot_label(slot) if labeled_collations? && collatable_type?(key.type)
        key
      end
      partition = window.partition.map { |slot| Expression.new(kind: :column, type: window_slot_type(plan, slot), value: slot) }
      spec = { partition_by: window.partition, order_by: window.order.map { |slot| order_hash(slot) }, frame: window.frame }
      ResolvedPlanWindow.new([window.partition, window.order], call, spec, partition, order, prepare_window_frame(spec, [], order), row_places(plan))
    end

    # The type of a slot of the row windows read.
    def window_slot_type(plan, slot)
      return plan.window_keys[slot - plan.window_base].type if slot >= plan.window_base
      return input_slot_type(plan, slot) unless plan.aggregate
      return input_slot_type(plan, plan.group_keys[slot]) if slot < plan.group_keys.length
      plan.aggregates[slot - plan.group_keys.length]&.type || 'i32'
    end

    # The type of an input slot, or of a grouping expression after them.
    def input_slot_type(plan, slot)
      return plan.group_expressions[slot - plan.input_width].type if slot >= plan.input_width
      relation = plan.relations[plan.relation_of(slot)]
      relation.columns[slot - relation.offset][:type]
    end
  end
  Engine.include(PlanGroups)
  Engine.prepend(GroupedScopes)
end
