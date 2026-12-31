# frozen_string_literal: true

module JedNative
  # The stages of a block whose rows and keyed state may move to scratch
  # (spill.md §5, memory.md §6.6). A joined, grouped or deduplicated block of a
  # file database runs through these; the others hold their rows in memory.
  module PlanSpill
    # Whether the block takes the bounded stages (memory.md §5.4).
    def spills_block?(plan)
      return false if !spill_available? || plan.contradiction? || streaming_block?(plan)
      return true if plan.aggregate || plan.distinct || plan.distinct_on
      plan.relations.length > 1 && (!plan.physical.hash_keys.nil? || !plan.physical.steps.empty?)
    end

    # Runs a block, then closes the scratch it left open.
    def with_scratch(plan)
      enclosing = [@spilling, @scratch]
      @spilling, @scratch = spills_block?(plan), {}.compare_by_identity
      yield
    ensure
      @scratch.each_key(&:close)
      @spilling, @scratch = enclosing
    end

    # A structure that the block closes when it ends.
    def scratch(type, *arguments, **options, &)
      type.new(self, *arguments, **options, &).tap { |owner| @scratch[owner] = true }
    end

    def discard(owner)
      @scratch.delete(owner)
      owner.close
    end

    # A buffer for the rows of one stage; `mask` marks the columns that count.
    def stage_rows(mask = nil)
      @spilling ? scratch(SpooledRows, mask: mask) : RowBuffer.new(self, mask: mask)
    end

    # A copy of a spool's rows in memory, for a stage that needs all of them.
    def resident_rows(plan, spooled)
      rows = RowBuffer.new(self, mask: (block_facts(plan).mask unless plan.aggregate))
      spooled.each { |row| rows << row }
      rows
    end

    # The positions of a build side's rows that some row matched.
    class SpilledPositions
      def initialize(engine)
        @positions = SpillStateMap.new(engine)
      end

      def add(position) = @positions.insert([position])
      def include?(position) = @positions.get([position]).first
      def close = @positions.close
    end

    # Grouping ------------------------------------------------------------

    def spooled_groups(plan, input)
      input.extend_rows { |row| plan.group_expressions.map { |expression| evaluate(expression, row) } } unless plan.group_expressions.empty?
      output = stage_rows
      plan.group_sets.each do |set|
        groups = scratch(SpilledGroups, plan.aggregates)
        groups.open_whole if set.empty?
        with_fold_owner(nil) do
          input.each do |row|
            guard
            groups.fold(set.map { |slot| row[slot] }.tap { |key| charge_hash_keys(key) }, row)
          end
        end
        finish_spilled_groups(plan, set, groups, output)
      end
      discard(input)
      output
    end

    # `unpaid` groups are paid for as each is finished.
    def finish_spilled_groups(plan, set, groups, output, unpaid: false)
      positions, masks = group_set_shape(plan, set)
      groups.finish(output) do |key, state|
        charge_state_entry if unpaid
        keys = positions.map { |position| position && key[position] }
        keys + with_group_row(keys) { groups.results(state) } + masks
      end
      discard(groups)
      output
    end

    # The rows a resumed fold has left, each after its row read is paid.
    def each_resumed_row(resumed, filtered)
      resumed.rows.each do |row|
        filtered ? charge_checked : charge
        yield row
      end
    end

    # Groups straight from the scan of one table. `resumed` is a fold the column lane began, whose rows
    # and groups so far are still to be paid for.
    def scanned_groups(plan, resumed = nil)
      profile = @plan_run.profile
      filter = plan.residual_filter
      whole = plan.group_keys.empty?
      groups = resumed ? resumed.groups : scratch(whole ? WholeGroup : HandoverGroups, plan.aggregates)
      groups.open_whole if whole
      width = plan.input_width
      read = kept = folded = 0
      if resumed
        read, kept = resumed.visited, resumed.folded
        settled = kept * plan.aggregates.length + groups.length * CostSchedule::STATE_ENTRY
        folded = resumed.folding + settled
        debit(resumed.units + read + settled)
      end
      failure = nil
      profile&.at(:scan)
      with_fold_owner(nil) do
        source = resumed ? ->(&block) { each_resumed_row(resumed, !filter.nil?, &block) } : ->(&block) { each_base_row(plan, 0, filtered: !filter.nil?, eager: true, &block) }
        source.call do |row|
          next if failure
          read += 1
          if filter
            profile&.at(:filter)
            accepted = begin
              evaluate(filter, row) == true
            rescue Error => error
              failure = scan_failure(error)
              next
            end
            profile&.at(:scan)
            next unless accepted
          end
          kept += 1
          profile&.at(:aggregate)
          paid = @cost
          key = plan.group_keys.map { |slot| slot < width ? row[slot] : evaluate(plan.group_expressions[slot - width], row) }
          charge_hash_keys(key)
          groups.fold(key, row)
          folded += @cost - paid
          profile&.at(:scan)
        end
      end
      if failure
        # Nothing is folded until every row has passed the filter.
        debit(-folded)
        raise failure
      end
      stream_counts(plan, read, kept, 0) if profile
      if @paths
        @paths.filter(read) if filter
        @paths.aggregate(plan, kept)
      end
      profile&.at(:aggregate)
      finish_spilled_groups(plan, plan.group_keys, groups, whole ? RowBuffer.new(self) : stage_rows)
    end

    # Sorting -------------------------------------------------------------

    # Sort keys as scratch holds them: a collated value as the bytes it sorts by.
    def sort_key_images(keys, labels)
      keys.each_with_index.map do |key, index|
        table = collation_table(key, labels[index])
        table ? Bytea.new(collated_key_bytes(table, key)) : key
      end
    end

    # Every sort expression is evaluated before a collation can refuse a key. A
    # row carries its sort keys from here on, as scratch holds them.
    def sort_spooled(plan, rows, code)
      charge_order_work(rows.length, row_number_sort?(plan) ? 0 : order_units(plan.physical.top_k))
      sorted = sort_resident(plan, rows) and return sorted
      # The rows are copied with their sort expressions even when there are none.
      rows.extend_rows { |row| plan.order_expressions.empty? ? [] : code.keys.call(self, row, @params) }
      facts, count = block_facts(plan), plan.order.length
      width = nil
      order = typed_order(plan) { |sorted, key| sorted.map { |row| row[(width ||= row.length - count) + key] } }
      sorter = scratch(ExternalSorter, order: order) { |left, right| compare_order_keys(left.last(count), right.last(count), facts.orders) }
      rows.each do |row|
        keys = sort_keys(plan, facts, row)
        charge_sort_keys(keys, facts.labels)
        sorter.push(row + sort_key_images(keys, facts.labels))
      end
      sorted_spool(rows, sorter)
    end

    # The same where all of that stays in memory: the copy of the rows, the rows with their keys, and those
    # once more as they come from the sort. Under a LIMIT that leaves only the first. nil, with nothing
    # reserved, where something of it might move to scratch.
    def sort_resident(plan, rows)
      facts, held = block_facts(plan), rows.resident
      return if !typed_operators? || held.nil? || held.empty? || !plan.order_expressions.empty? || facts.labels.any? { |label| label&.table }
      columns = plan.order.map { |slot| held.map { |row| row[slot.slot] } }
      codes = columns.map { |values| KeyOrder.codes(values) or return }
      # A key owes its payload.
      units = columns.sum { |values| KeyOrder.key_units(values) }
      return if units.positive? && cost_limited? && units >= cost_headroom
      bytes = rows.reserved
      keyed = bytes + held.length * columns.length * MemorySchedule::VALUE + units
      return if keyed > work_mem || @query_memory && !query_memory_room?(2 * keyed - bytes)
      debit(units)
      if @query_memory
        owner = query_memory_owner
        query_memory_add(owner, 2 * keyed - bytes)
        query_memory_release(owner)
      end
      discard(rows)
      keys = codes.each_with_index.map { |values, index| KeyOrder::Key.new(values, plan.order[index].descending, plan.order[index].nulls_first) }
      stage_rows.hold(KeyOrder.gather(held, KeyOrder.permutation(keys, (plan.physical.top_k unless plan.distinct || plan.distinct_on))), keyed)
    end

    # Sorts rows by the Integers of their keys (key_order.rb), each a column the block picks from the rows.
    def typed_order(plan)
      return unless typed_operators?
      lambda do |rows|
        keys = plan.order.each_with_index.map do |slot, index|
          codes = KeyOrder.codes(yield(rows, index)) or break
          KeyOrder::Key.new(codes, slot.descending, slot.nulls_first)
        end
        KeyOrder.permutation(keys) if keys
      end
    end

    def sorted_spool(input, sorter)
      discard(input)
      output = stage_rows
      sorter.each { |row| output << row }
      discard(sorter)
      output
    end

    def sort_projected_spool(plan, rows, positions)
      charge_order_work(rows.length, OrderUnits::FULL_SORT)
      facts = block_facts(plan)
      order = typed_order(plan) { |sorted, key| sorted.map { |row| row[positions[key]] } }
      sorter = scratch(ExternalSorter, order: order) { |left, right| compare_order_keys(left.values_at(*positions), right.values_at(*positions), facts.orders) }
      rows.each do |row|
        charge_sort_keys(row.values_at(*positions), facts.labels)
        sorter.push(row)
      end
      sorted_spool(rows, sorter)
    end

    # DISTINCT ------------------------------------------------------------

    def distinct_spooled(plan, rows)
      if (held = rows.resident) && (kept = distinct_by_column(plan, held))
        output = stage_rows
        if @query_memory
          owner = query_memory_owner
          query_memory_add(owner, distinct_entries(plan, kept))
        end
        kept.each { |row| output << row }
        query_memory_release(owner) if owner
        discard(rows)
        return output
      end
      seen, kept = scratch(SpillStateMap), stage_rows
      rows.each do |row|
        guard
        values = plan.projections.map { |expression| evaluate(expression, row) }
        charge_hash_keys(values)
        next unless seen.insert(grouping_key(values))
        charge_state_entry
        kept << values
      end
      discard(rows)
      discard(seen)
      kept
    end
  end
  Engine.include(PlanSpill)
end
