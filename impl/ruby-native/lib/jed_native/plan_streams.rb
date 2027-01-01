# frozen_string_literal: true

module JedNative
  # Lanes over one base table that never hold its rows: a scan that stops with
  # the result, a walk in index order, and a sort that keeps what it returns.
  module PlanStreams
    def streaming_block?(plan)
      return plan.streams unless plan.streams.nil?
      planner = QueryPlanner.new(self, @params)
      plan.streams = planner.streaming_scan?(plan) || !plan.physical.index_order.nil?
    end

    # Whether the lane finishes the block before its first row leaves it: only a
    # walk of the primary tree hands each row to the host (memory.md §5.4). What
    # a cursor has shown and paid for when it stops depends on it.
    def collects_output?(plan)
      return false if plan.contradiction?
      return !plan.physical.index_order.nil? || !%i[full primary].include?((plan.physical.accesses.first || PlanAccess::FULL).kind) if streaming_block?(plan)
      # A join that may spill holds its result in a spool instead.
      plan.physical.join_primary_order && !spills_block?(plan)
    end

    # Rows arrive in the order the block returns them, so OFFSET, LIMIT,
    # DISTINCT and DISTINCT ON act on one row at a time.
    def stream_block(plan, output)
      filter = plan.residual_filter
      covered = covered_gin_rows?(plan)
      filter = nil if covered
      profile = @plan_run.profile
      profile&.at(:scan)
      if plan.limit&.zero?
        open_stream(plan)
        stream_counts(plan, 0, 0, 0) if profile
        return true
      end
      return true if stream_columns(plan, output, covered)
      if output.code.pipeline
        source = PlanKernels::UnpaidRows.new(self, plan)
        output.code.pipeline.call(self, source, @params, output.rows, plan.offset || 0, plan.limit)
        @paths&.filter(source.read) if plan.residual_filter
        return true
      end
      test = output.code.filter unless covered
      source = Enumerator.new { |rows| each_stream_row(plan, filtered: !filter.nil?, covered: covered) { |row| rows << row } }
      seen = StreamedDistinct.new(self, plan) if plan.distinct
      run = PlanExecution::DistinctRun.new(self, plan) if plan.distinct_on
      skip = plan.offset || 0
      read = kept = unique = taken = 0
      limit = plan.limit
      remaining = limit && -> { skip + limit - taken }
      host_batch_rows(source, [filter, *plan.projections], pulled: true, remaining: remaining).each do |row|
        read += 1
        if filter
          profile&.at(:filter)
          accepted = test.call(self, row, @params) == true
          profile&.at(:scan)
          next unless accepted
        end
        kept += 1
        next if run && !run.first?(row)
        if seen
          profile&.at(:distinct)
          values = seen.admit(row)
          profile&.at(:scan)
          next unless values
        end
        unique += 1
        if skip.positive?
          skip -= 1
          next
        end
        profile&.at_root
        if seen
          charge
          output.emit(values)
        else
          output.project(row)
        end
        taken += 1
        break if taken == limit
        profile&.at(:scan)
      end
      stream_counts(plan, read, kept, unique) if profile
      if @paths
        @paths.filter(read) if filter
        @paths.project(kept) if seen
      end
      true
    ensure
      seen&.close
    end

    # A host set function hands over its rows one at a time, so a LIMIT leaves
    # the rest of them unasked for (streaming.md §4).
    def streaming_set?(plan)
      relation = plan.relations.first
      plan.relations.length == 1 && relation.kind == :function && !relation.function.signature.nil? &&
        !plan.aggregate && plan.windows.empty? && !plan.sorted? && !plan.distinct && !plan.distinct_on
    end

    def stream_set(plan, output)
      profile = @plan_run.profile
      filter = plan.residual_filter
      test = output.code.filter
      source = plan.relations.first.source
      profile&.at(:scan)
      signature, columns, arguments = bind_set(source, set_candidates(source[:expr]))
      skip = plan.offset || 0
      read = kept = taken = 0
      each_set_row(signature, columns, arguments, source[:expr], limit: plan.limit) do |row|
        read += 1
        if filter
          profile&.at(:filter)
          accepted = test.call(self, row, @params) == true
          profile&.at(:scan)
          next unless accepted
        end
        kept += 1
        next if kept <= skip
        profile&.at_root
        output.project(row)
        taken += 1
        break if taken == plan.limit
        profile&.at(:scan)
      end
      stream_counts(plan, read, kept, 0) if profile
      @paths&.filter(read) if filter
      true
    end

    # What a stream read from its one relation, kept by WHERE and found to be the
    # first of its DISTINCT key.
    def stream_counts(plan, read, kept, unique)
      profile = @plan_run.profile
      profile.scan(0, read, read)
      profile.output(:filter, kept) if plan.residual_filter
      profile.output(:distinct, unique) if plan.distinct
      profile.output(:distinct_on, unique) if plan.distinct_on
    end

    def each_stream_row(plan, filtered:, covered:, &block)
      order = plan.physical.index_order
      access = plan.physical.accesses.first
      if covered
        observed_scan('scan/covering') do |count|
          covered_gin_rows(plan.relations.first.stored, access.bound, reverse: plan.physical.reverse?).each { |row| charge; count.call; block.call(row) }
        end
      elsif order && !(access&.index? && access.name == order.name)
        each_ordered_index_row(plan, order, filtered: filtered, &block)
      else
        each_base_row(plan, 0, filtered: filtered, reverse: plan.physical.reverse?, &block)
      end
    end

    # LIMIT 0 opens one interval and reads nothing from it; an interval set
    # opens none (cost.md §3).
    def open_stream(plan)
      stored = plan.relations.first.stored
      order = plan.physical.index_order
      access = plan.physical.accesses.first || PlanAccess::FULL
      if order && !(access.index? && access.name == order.name)
        debit(secondary_page_count(stored, order.name, nil, nil))
      elsif access.interval_set? then return
      elsif access.index?
        index_ranges(stored, access).each { |range| debit(secondary_page_count(stored, access.name, range.lower, range.upper)) }
      elsif %i[gin gist].include?(access.kind)
        opclass_keys(stored, access.bound) || charge_primary_range(stored, ScanBounds::KeyBound.new, touched_ordinals(plan, 0))
      else
        primary_ranges(stored, access).each { |range| charge_primary_range(stored, range, touched_ordinals(plan, 0)) }
      end
    end

    # Whether the block only narrows the rows of one scan, whose read columns
    # are then gathered instead of whole rows (memory.md §6.5).
    def projects_columns?(plan)
      projects_scan?(plan) && (!cost_limited? || plan.filter.nil? || discard_safe?(plan.filter))
    end

    def projects_scan?(plan) = scans_range?(plan) && projects_slots?(plan)

    # The same of a block that reads its table in any way.
    def projects_slots?(plan)
      return false if plan.aggregate || plan.sorted? || plan.distinct || plan.limit || plan.offset || !plan.windows.empty?
      plan.relations.length == 1 && plan.relations.first.base? && plan.projections.all? { |expression| uncollated(expression).kind == :column }
    end

    # COLLATE names the comparison of a value it leaves alone.
    def uncollated(expression)
      expression = expression.args.first while expression.kind == :collate
      expression
    end

    def project_columns(plan, output)
      projected = column_projection(plan, output)
      return projected unless projected == :declined
      return project_checked_columns(plan, output) if cost_limited?
      if output.code.pipeline && !reads_late?(plan, output)
        rows = []
        PlanKernels::UnpaidRows.new(self, plan, path: 'scan/row').each { |row| rows << row }
        charge_each(rows.length)
        @paths&.filter(rows.length) if plan.residual_filter
        kept = output.cursor? ? [] : output.rows
        output.code.pipeline.call(self, rows, @params, kept)
        output.settle(kept)
        return true
      end
      emit_gathered_rows(output, *gathered_rows(plan, scanned_rows(plan, output.code.filter)))
    end

    # A cursor reads a large value as its row leaves. Till then the rows stay in storage.
    def reads_late?(plan, output)
      rows = plan.relations.first.stored[:rows]
      output.cursor? && rows.is_a?(PagedRows) && rows.scan_units(nil, touched_ordinals(plan, 0)).any?(&:positive?)
    end

    def emit_gathered_rows(output, rows, gathered)
      @plan_run.profile&.at_root
      rows.each { |row| output.project(row) }
      query_memory_release(gathered) if gathered
      true
    end

    # Columnar projection under a ceiling (cost.md §6.1). What the scan owes is settled at the end,
    # and what its rows owe is tested before every 256th. Only charges made live can stop it between.
    # An error leaves the block to the stages, whose own checks decide it.
    def project_checked_columns(plan, output)
      if output.code.pipeline && !reads_late?(plan, output)
        kept = output.cursor? ? [] : output.rows
        done = lane_attempt(plan) do
          each_unsettled_slice(plan) { |rows| output.code.pipeline.call(self, rows, @params, kept) }
          true
        end
        kept.clear unless done
        output.settle(kept)
        return !!done
      end
      rows, gathered = lane_attempt(plan) { gathered_rows(plan, unsettled_rows(plan, output.code.filter)) }
      rows ? emit_gathered_rows(output, rows, gathered) : false
    end

    def unsettled_rows(plan, test)
      profile = @plan_run.profile
      profile&.at(:scan)
      kept = []
      read = each_unsettled_slice(plan) do |rows|
        next kept.concat(rows) unless test
        profile&.at(:filter)
        rows.each { |row| kept << row if test.call(self, row, @params) == true }
        profile&.at(:scan)
      end
      stream_counts(plan, read, kept.length, 0) if profile
      kept
    end

    # The rows of a scan, as many at a time as run between two checkpoints. Answers how many it read.
    # `begun` is a pass of the column lane, whose rows so far are not settled.
    def each_unsettled_slice(plan, begun = nil, &block)
      stored, columns = plan.relations.first.stored, touched_ordinals(plan, 0)
      units = read = owed = 0
      units, read, owed = begun.units, begun.visited, begun.visited if begun
      slice = []
      take = lambda do
        if (read % FoldOrder::CHECKPOINT_ROWS).zero?
          guard
          charge_checked(owed) if owed.positive? && owed >= cost_headroom
        end
        block.call(slice)
        read += slice.length
        owed += slice.length + primary_scan_units(stored, slice, columns).sum
        slice = []
      end
      add = lambda do |row|
        slice << row
        take.call if ((read + slice.length) % FoldOrder::CHECKPOINT_ROWS).zero?
      end
      if begun
        trace_scan(plan, begun.source)
        begun.source.rows(begun.visited).each(&add)
      else
        primary_ranges(stored, plan.physical.accesses.first || PlanAccess::FULL).each do |range|
          units += primary_range_units(stored, range, columns)
          each_primary_row(stored, range, false, &add)
        end
      end
      take.call unless slice.empty?
      debit(units + read)
      @paths&.filter(read) if plan.residual_filter
      read
    end

    # The rows that columnar projection reads, reserved once all are gathered
    # (memory.md §6.5).
    def gathered_rows(plan, rows)
      return [rows, nil] unless @query_memory
      gathered = query_memory_owner
      columns = plan.projections.map { |expression| uncollated(expression).value }.uniq
      query_memory_add(gathered, rows.sum { |row| query_memory_key_bytes(row.values_at(*columns)) })
      [rows, gathered]
    end

    # The rows of a block's one base relation that pass its WHERE, unreserved.
    def scanned_rows(plan, test)
      profile = @plan_run.profile
      profile&.at(:scan)
      read, rows, failure = 0, [], nil
      each_base_row(plan, 0, filtered: !test.nil?, eager: true) do |row|
        next if failure
        read += 1
        profile&.at(:filter) if test
        rows << row if test.nil? || test.call(self, row, @params) == true
        profile&.at(:scan) if test
      rescue Error => error
        failure = scan_failure(error)
      end
      raise failure if failure
      stream_counts(plan, read, rows.length, 0) if profile
      @paths&.filter(read) if test
      rows
    end

    # A filter fails once every row of its scan has been read (cost.md §6.2), so the scan goes on to
    # pay for the rest. A ceiling ends it at once.
    def scan_failure(error)
      raise error if FoldLane::ENDING_STATES.include?(error.sqlstate)
      error
    end

    def covered_gin_rows?(plan)
      access = plan.physical.accesses.first
      access&.kind == :gin && !plan.filter.nil? && QueryPlanner.new(self, @params).gin_covers?(plan, access, @params)
    end

    # DISTINCT over a stream: projects every row, and answers the values of a
    # first occurrence.
    class StreamedDistinct
      def initialize(engine, plan)
        @engine, @plan = engine, plan
        @seen = engine.spill_available? ? SpillStateMap.new(engine) : {}
        @owner = engine.query_memory_owner if engine.accounts_memory? && @seen.is_a?(Hash)
      end

      def admit(row)
        values = @plan.projections.map { |expression| @engine.evaluate(expression, row) }
        @engine.charge_hash_keys(values)
        key = @engine.grouping_key(values)
        if @seen.is_a?(Hash)
          return if @seen.key?(key)
          @engine.query_memory_add(@owner, MemorySchedule::ENTRY + @engine.query_memory_key_bytes(values)) if @owner
          @seen[key] = true
        else
          return unless @seen.insert(key)
        end
        values
      end

      def close
        @seen.close unless @seen.is_a?(Hash)
        @engine.query_memory_release(@owner) if @owner
      end
    end

    # Windows computed from the rows before each row need only the first rows of
    # the scan (window.md §5.2).
    def streaming_windows?(plan)
      !plan.windows.empty? && QueryPlanner.new(self, @params).streaming_windows?(plan)
    end

    def stream_windows(plan, output)
      profile = @plan_run.profile
      profile&.at(:scan)
      stored = plan.relations.first.stored
      filter = plan.residual_filter
      test = output.code.filter
      ranges = primary_ranges(stored, plan.physical.accesses.first || PlanAccess::FULL)
      ranges.each { |range| charge_primary_range(stored, range, touched_ordinals(plan, 0)) }
      read, rows = 0, input_buffer(plan)
      last = (plan.offset || 0) + plan.limit
      unless plan.limit.zero?
        catch(rows) do
          ranges.each do |range|
            each_primary_row(stored, range, plan.physical.reverse?, path: 'scan/stream') do |row|
              filter ? charge_checked : charge
              read += 1
              if filter
                profile&.at(:filter)
                accepted = test.call(self, row, @params) == true
                profile&.at(:scan)
                next unless accepted
              end
              rows << row
              throw(rows) if rows.length == last
            end
          end
        end
      end
      stream_counts(plan, read, rows.length, 0) if profile
      @paths&.filter(read) if filter
      profile&.at(:window)
      append_windows(plan, rows)
      profile&.at_root
      emit_rows(plan, rows.rows, output)
      true
    end

    # A sort over a scan reads row by row into a heap of the rows it returns,
    # or into a buffer when it returns them all (spill.md §4.1).
    def streaming_sort?(plan)
      return false unless plan.sorted? && plan.order_expressions.empty? && plan.relations.length == 1 && plan.relations.first.base?
      return false if plan.aggregate || !plan.windows.empty? || plan.distinct || plan.distinct_on
      %i[full primary].include?((plan.physical.accesses.first || PlanAccess::FULL).kind)
    end

    def stream_sort(plan, output)
      profile = @plan_run.profile
      profile&.at(:scan)
      read = kept = 0
      stored = plan.relations.first.stored
      filter = plan.residual_filter
      test = output.code.filter
      facts = block_facts(plan)
      keep = plan.physical.top_k
      labels = plan.order.any?(&:collation)
      # Such a scan ends when the ceiling does: large values pay as they come.
      counted = !labels && filter.nil? && !keep.nil? && keep.positive?
      columns = touched_ordinals(plan, 0)
      units = order_units(keep) * CostSchedule::ORDER_WORK
      sorter = labels || heap_fits?(plan) ? StreamedSort.new(self, facts, labels ? nil : keep, output.code.ordering) : spilling_sort(plan, output.code.ordering)
      primary_ranges(stored, plan.physical.accesses.first || PlanAccess::FULL).each do |range|
        charge_primary_range(stored, range, counted ? [] : columns)
        each_primary_row(stored, range, false, path: 'scan/stream') do |row|
          filter ? charge_checked : charge
          debit(primary_scan_units(stored, [row], columns).sum) if counted
          read += 1
          if filter
            profile&.at(:filter)
            accepted = test.call(self, row, @params) == true
            profile&.at(:scan)
            next unless accepted
          end
          kept += 1
          profile&.at(:sort)
          debit(units)
          keys = sort_keys(plan, facts, row)
          charge_sort_keys(keys, facts.labels) unless labels
          sorter.push(row, keys)
          profile&.at(:scan)
        end
      end
      stream_counts(plan, read, kept, 0) if profile
      if @paths
        @paths.filter(read) if filter
        @paths.sort(keep, kept)
      end
      profile&.at(:sort)
      rows = labels ? sorter.labeled_rows(keep) : sorter.rows
      profile&.at_root
      host_batch_rows(row_window(plan, rows), plan.projections, pulled: true).each { |row| output.project(row) }
      sorter.close
      true
    end

    HEAP_ROW = 8
    HEAP_VALUE = 40

    # Whether the rows a LIMIT keeps stay within work_mem whatever they hold. A
    # sort that keeps every row does only where nothing can spill (spill.md §4.1).
    def heap_fits?(plan)
      keep = plan.physical.top_k
      return true if !spill_available? || keep&.zero?
      return false unless keep
      relation = plan.relations.first
      decimals = 0
      relation.columns.each_with_index do |column, index|
        next unless plan.touched.first[index]
        definition = relation.stored[:columns][index]
        modifier = definition[:type_mod] if column[:type] == 'decimal'
        if modifier&.fetch(:precision)
          digits = modifier[:precision] + [0, -modifier[:scale].to_i].max
          decimals += MemorySchedule::DECIMAL_GROUP * ((digits + 3) / 4)
        elsif statistics_codec.fixed_width(column[:type]).nil?
          return false
        end
      end
      keep <= work_mem / (HEAP_ROW + HEAP_VALUE * relation.width + decimals)
    end

    # A sort that may move to scratch. One with a LIMIT starts in a heap of rows
    # no wider than an equal share of the memory there is (spill.md §4.1).
    def spilling_sort(plan, ordering)
      widest = heap_width(plan)
      return scratch(SpooledSort, plan, ordering) unless widest
      scratch(HandoverSort, plan, ordering, widest)
    end

    # nil where no row would be that narrow.
    def heap_width(plan)
      keep = plan.physical.top_k or return
      widest = work_mem / keep
      widest = [widest, (@query_memory.limit - @query_memory.used) / (keep + 1)].min if @query_memory && widest.positive?
      widest if widest >= HEAP_ROW + HEAP_VALUE * plan.relations.first.width
    end

    # A heap that a sorter takes over from at the first wide row it would keep.
    class HandoverSort
      def initialize(engine, plan, ordering, widest)
        @engine, @plan, @ordering, @widest = engine, plan, ordering, widest
        @mask = plan.touched.first
        @sort = StreamedSort.new(engine, engine.block_facts(plan), plan.physical.top_k, ordering)
      end

      def push(row, keys)
        hand_over if @sort.is_a?(StreamedSort) && @engine.query_memory_row_bytes(row, nil, @mask) > @widest && @sort.keeps?(row, keys)
        @sort.push(row, keys)
      end

      def rows = @sort.rows
      def close = @sort.close

      private

      # Every row the heap let go had enough rows before it.
      def hand_over
        entries = @sort.entries
        @sort.close
        @sort = SpooledSort.new(@engine, @plan, @ordering)
        entries.each { |row, keys, _| @sort.push(row, keys) }
      end
    end

    # A sort whose rows may move to scratch.
    class SpooledSort
      def initialize(engine, plan, ordering)
        orders = engine.block_facts(plan).orders
        @mask = plan.touched.first
        @arrival = 0
        ordering ||= ->(left, right) { engine.compare_order_keys(left[1], right[1], orders) }
        @sorter = ExternalSorter.new(engine, measure: ->((row, _)) { LogicalMemory.row_bytes(row) }, &ordering)
      end

      def push(row, keys)
        @sorter.push([Array.new(row.length) { |index| row[index] if @mask[index] }, keys, @arrival])
        @arrival += 1
      end

      def rows = @sorter.lazy.map(&:first)
      def close = @sorter.close
    end

    # Entries are [row, keys, arrival].
    class StreamedSort
      def initialize(engine, facts, keep, ordering)
        @engine, @labels, @mask, @keep = engine, facts.labels, facts.mask, keep
        @entries = []
        @arrival = 0
        @owner = engine.query_memory_owner if engine.accounts_memory?
        @compare = ordering || engine.arrival_order(facts.orders)
      end

      def push(row, keys)
        entry = [row, keys, @arrival]
        @arrival += 1
        return if @keep&.zero?
        if @keep.nil? || @entries.length < @keep
          reserve(row)
          @entries << entry
          @engine.sort_heap_up(@entries, @entries.length - 1, @compare) if @keep
        elsif @compare.call(entry, @entries.first).negative?
          reserve(row)
          @engine.query_memory_release(@owner, @engine.query_memory_row_bytes(@entries.first[0], nil, @mask)) if @owner
          @entries[0] = entry
          @engine.sort_heap_down(@entries, 0, @compare)
        end
      end

      # Whether the next row would enter the heap, where a tie loses.
      def keeps?(row, keys) = @entries.length < @keep || @compare.call([row, keys, @arrival], @entries.first).negative?

      def entries = @entries.sort(&@compare)
      def rows = entries.map(&:first)

      # Collated keys are paid for and decorated once every row is here; a LIMIT selects first.
      def labeled_rows(keep)
        if keep
          @engine.query_memory_release(@owner) if @owner
          @entries = @engine.select_labeled(@entries, keep, @labels, @compare)
          @entries.each { |entry| reserve(entry[0]) }
        else
          @engine.decorate_labeled(@entries, @labels)
        end
        rows
      end

      def close
        @engine.query_memory_release(@owner) if @owner
      end

      private

      def reserve(row)
        @engine.query_memory_add_row(@owner, row, nil, @mask) if @owner
      end
    end

    # Pays for the sort keys of entries [row, keys, arrival], each just before it
    # is decorated with its collated ones (memory.md §6.8). Answers their owner.
    def decorate_labeled(entries, labels)
      decorations = query_memory_owner if accounts_memory? && labeled_collations?
      entries.each do |_, keys,|
        charge_sort_keys(keys, labels)
        query_memory_add(decorations, query_memory_collation_bytes(keys, labels)) if decorations
      end
      decorations
    end

    # The first `keep` of the same entries, in heap order. Only those the heap
    # holds are decorated meanwhile.
    def select_labeled(entries, keep, labels, order)
      decorations = query_memory_owner if accounts_memory?
      heap = []
      entries.each do |entry|
        charge_sort_keys(entry[1], labels)
        full = heap.length >= keep
        next if full && !(keep.positive? && order.call(entry, heap.first).negative?)
        if decorations
          entry[3] = query_memory_collation_bytes(entry[1], labels)
          query_memory_add(decorations, entry[3])
          query_memory_release(decorations, heap.first[3]) if full
        end
        if full
          heap[0] = entry
          sort_heap_down(heap, 0, order)
        else
          heap << entry
          sort_heap_up(heap, heap.length - 1, order)
        end
      end
      query_memory_release(decorations) if decorations
      heap
    end
  end
  Engine.include(PlanStreams)
end
