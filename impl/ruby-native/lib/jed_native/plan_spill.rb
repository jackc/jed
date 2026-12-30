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

    # The rows of a spool in memory, for a stage that needs all of them.
    def resident_rows(plan, spooled)
      rows = RowBuffer.new(self, mask: (block_facts(plan).mask unless plan.aggregate))
      spooled.each { |row| rows << row }
      discard(spooled)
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

    def finish_spilled_groups(plan, set, groups, output)
      positions, masks = group_set_shape(plan, set)
      groups.finish(output) do |key, state|
        keys = positions.map { |position| position && key[position] }
        keys + with_group_row(keys) { groups.results(state) } + masks
      end
      discard(groups)
      output
    end

    # Groups straight from the scan of one table. A fold that can fail runs once
    # every row has passed the filter.
    def scanned_groups(plan)
      return grouped_rows(plan, filtered_rows(plan)) unless [*plan.group_expressions, *fold_inputs(plan.aggregates)].all? { |expression| trap_free?(expression) }
      profile = @plan_run.profile
      filter = plan.residual_filter
      groups = scratch(HandoverGroups, plan.aggregates)
      groups.open_whole if plan.group_keys.empty?
      width = plan.input_width
      read = kept = folded = 0
      failure = nil
      profile&.at(:scan)
      with_fold_owner(nil) do
        each_base_row(plan, 0, filtered: !filter.nil?, eager: true) do |row|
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
      profile&.at(:aggregate)
      finish_spilled_groups(plan, plan.group_keys, groups, stage_rows)
    end

    # Sorting -------------------------------------------------------------

    # Sort keys as scratch holds them: a collated value as the bytes it sorts by.
    def sort_key_images(keys)
      keys.map do |key|
        label = CollationRules.label(key)
        next key unless key && label&.table
        next Bytea.new(label.table.sort_key(key)) unless key.is_a?(ArrayValue)
        ArrayValue.new(key.map { |item| item && Bytea.new(label.table.sort_key(item)) }, element_type: 'bytea',
                                                                                        dimensions: key.dimensions, lower_bounds: key.lower_bounds)
      end
    end

    def key_sorter(plan)
      orders = block_facts(plan).orders
      measure = ->((row, keys)) { LogicalMemory.row_bytes(row + keys) }
      scratch(ExternalSorter, measure: measure) { |left, right| compare_order_keys(left[1], right[1], orders) }
    end

    # Every sort expression is evaluated before a collation can refuse a key.
    def sort_spooled(plan, rows, code)
      charge_order_work(rows.length, row_number_sort?(plan) ? 0 : order_units(plan.physical.top_k))
      rows.extend_rows { |row| code.keys.call(self, row, @params) } unless plan.order_expressions.empty?
      facts, sorter = block_facts(plan), key_sorter(plan)
      rows.each do |row|
        keys = sort_keys(plan, facts, row)
        charge_sort_keys(keys)
        sorter.push([row, sort_key_images(keys)])
      end
      sorted_spool(rows, sorter)
    end

    def sorted_spool(input, sorter)
      discard(input)
      output = stage_rows
      sorter.each { |row, _| output << row }
      discard(sorter)
      output
    end

    def sort_projected_spool(plan, rows, positions)
      charge_order_work(rows.length, OrderUnits::FULL_SORT)
      orders = block_facts(plan).orders
      sorter = scratch(ExternalSorter) { |left, right| compare_order_keys(left.values_at(*positions), right.values_at(*positions), orders) }
      rows.each do |row|
        charge_sort_keys(row.values_at(*positions))
        sorter.push(row)
      end
      discard(rows)
      output = stage_rows
      sorter.each { |row| output << row }
      discard(sorter)
      output
    end

    # DISTINCT ------------------------------------------------------------

    def distinct_spooled(plan, rows)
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
