# frozen_string_literal: true

module JedNative
  # Reads a block's relations and joins them (cost.md §3 "JOIN"). A joined row
  # has the input row's layout, with NULL where no relation has been read yet.
  module PlanRelations
    # The joined rows of a block, before the conjuncts of WHERE left over.
    def joined_rows(plan)
      return input_buffer(plan) if plan.contradiction?
      return input_buffer(plan).push([]) if plan.relations.empty?
      order = plan.physical.relation_order || plan.relations.each_index.to_a
      profile = @plan_run.profile
      held = held_inputs(plan)
      inputs = plan.relations.each_index.map do |index|
        next if read_per_row?(plan, index)
        next held[index] if held&.key?(index)
        profile&.at(:scan, index)
        relation_rows(plan, index)
      end
      return inputs.first if plan.relations.length == 1
      return chained_rows(plan, order, inputs[order.first]) if @spilling && indexed_chain?(plan, order)
      rows = placed_rows(plan, order.first, inputs[order.first])
      # A scan tests the meter once more at its end, before a body runs for its first row.
      guard if plan.relations[order.first].base? && plan.relations[order[1]].lateral
      order.drop(1).each_with_index { |index, step| rows = join_step(plan, step, index, rows, inputs[index]) }
      inputs.each { |input| input&.close }
      rows
    end

    # Whether every step after the first looks its rows up, and nothing can tell
    # the order the steps run in (memory.md §6.6 "indexed join chains").
    def indexed_chain?(plan, order)
      order.length.between?(3, 64) && order.drop(1).all? { |index| plan.physical.probes[index] } &&
        QueryPlanner.new(self, @params).safe_inner_chain?(plan)
    end

    # Joins depth first, so that only complete rows are kept.
    def chained_rows(plan, order, driver)
      profile = @plan_run.profile
      output = input_buffer(plan)
      steps = order.drop(1)
      shapes = steps.each_with_index.map do |index, step|
        join_shape(plan, step, index).tap { |shape| shape.tests = join_tests(plan, shape, driver, nil) }
      end
      counts = Array.new(steps.length, 0)
      walk = lambda do |step, left|
        profile&.at(:join, step)
        each_match(plan, step, steps[step], shapes[step], left, nil, nil) do |joined, _|
          counts[step] += 1
          next output << joined if step + 1 == steps.length
          walk.call(step + 1, joined)
          profile&.at(:join, step)
        end
      end
      first = plan.relations[order.first]
      driver.each { |row| walk.call(0, place_row(Array.new(joined_width(plan, first)), first.offset, row)) }
      counts.each_with_index { |count, step| profile.output(:join, count, step) } if profile
      driver.close
      output
    end

    # Read once for each row joined before it: through an index, or because it
    # depends on that row.
    def read_per_row?(plan, index)
      plan.relations[index].lateral || !plan.physical.probes[index].nil?
    end

    # Rows of the relation read first, in the input row's layout.
    def placed_rows(plan, index, input)
      relation = plan.relations[index]
      # A FROM-order loop starts from the relation's own buffer.
      return input if relation.offset.zero? && plan.physical.relation_order.nil? && !@spilling
      width = joined_width(plan, relation)
      if plan.relations.length == 2 && !@spilling
        placed = input.map { |row| place_row(joined_slots(width, row), relation.offset, row) }
        return RowBuffer.adopt(self, placed, input.owner)
      end
      rows = input_buffer(plan)
      input.each { |row| rows << place_row(joined_slots(width, row), relation.offset, row) }
      input.close if @spilling
      rows
    end

    # Joined in FROM order a row grows by each relation; a chosen order, or a
    # stage that may spill, places every relation in the whole input row
    # (memory.md §5.1, §6.6).
    def joined_width(plan, relation)
      plan.physical.relation_order || @spilling ? plan.input_width : relation.offset + relation.width
    end

    # `columns` are the ones read of a row straight from its table.
    def place_row(joined, offset, row, columns = nil)
      if row.is_a?(DeferredRow) then row.copy_to(joined, offset)
      elsif columns then columns.each { |column| joined[offset + column] = row[column] }
      else row.length.times { |column| joined[offset + column] = row[column] }
      end
      joined
    end

    # An empty joined row that can hold what `left` and `right` do.
    def joined_slots(width, left, right = nil)
      left.is_a?(DeferredRow) || right.is_a?(DeferredRow) ? DeferredRow.new(width) : Array.new(width)
    end

    JoinShape = Struct.new(:kind, :predicates, :hash_keys, :tests)

    # What step `step` of the join order evaluates.
    def join_shape(plan, step, index)
      if plan.physical.relation_order && plan.relations.length > 2
        planned = plan.physical.steps[step]
        kinds = planned.on.map { |on| plan.joins[on].kind }
        outer = kinds.reverse.find { |kind| %i[left right full].include?(kind) }
        JoinShape.new(outer || (kinds.empty? ? :cross : :inner), planned.on.filter_map { |on| plan.join_on(on) }, planned.hash_keys)
      else
        JoinShape.new(plan.joins[step].kind, [plan.join_on(step)].compact, step.zero? ? plan.physical.hash_keys : nil)
      end
    end

    def join_step(plan, step, index, left_rows, input)
      profile = @plan_run.profile
      profile&.at(:join, step)
      relation = plan.relations[index]
      width = joined_width(plan, relation)
      shape = join_shape(plan, step, index)
      output = input_buffer(plan)
      table = join_table(shape, relation, input)
      shape.tests = join_tests(plan, shape, left_rows, input)
      emit_right = %i[right full].include?(shape.kind) && input
      matched = @spilling ? scratch(PlanSpill::SpilledPositions) : Set.new if emit_right
      # The table holds a spooled build side's rows by itself.
      input.close if table && @spilling && !emit_right
      trace_join(plan, index, table, left_rows.length)
      left_rows.each do |left|
        each_match(plan, step, index, shape, left, input, table) do |joined, position|
          output << joined
          matched&.add(position) if position
        end
      end
      input.rows.each_with_index { |right, position| output << place_row(joined_slots(width, right), relation.offset, right) unless matched.include?(position) } if matched
      profile&.output(:join, output.length, step)
      left_rows.close
      table&.close
      if @spilling
        matched&.close
        input&.close
      end
      output
    end

    # How a step found the rows of relation `index` for each of its left rows.
    def trace_join(plan, index, table, probes)
      @paths&.add(table ? 'join/hash' : plan.physical.probes[index] ? 'join/index' : 'join/nested', probes)
    end

    # An indexed step tests a few rows for each left row, and any other may test
    # each pair of rows.
    def join_tests(plan, shape, left_rows, input)
      pairs = left_rows.length * (input ? input.length : 1) if left_rows.respond_to?(:length)
      return shape.predicates.map { |predicate| PlanKernels::RowValue.new(predicate) } if pairs && pairs < CompiledPlans::MIN_JOIN_PREDICATE_CANDIDATES && !@native_compilation_immediate
      shape.predicates.map { |predicate| plan_test(plan, predicate, rows: pairs) }
    end

    # The hash table of a step whose right side is read once.
    def join_table(shape, relation, input)
      return unless shape.hash_keys && input
      (@spilling ? scratch(SpilledJoinTable, shape.hash_keys, relation.offset) : JoinTable.new(self, shape.hash_keys, relation.offset)).build(input.rows)
    end

    # Yields each joined row that relation `index` gives `left`, and the
    # position of its own row among the candidates.
    # Joins one left row, whose fetched rows stay reserved until its last
    # output row is. An outer join yields an unmatched one without a position.
    def each_match(plan, step, index, shape, left, input, table)
      relation = plan.relations[index]
      unless input
        profile = @plan_run.profile
        profile&.at(:scan, index)
        fetched = relation_rows(plan, index, left: left)
        profile&.at(:join, step)
      end
      candidates = fetched ? fetched.rows : table ? table.probe(left) : input.rows
      ordinary = table.nil? && plan.physical.probes[index].nil?
      width = joined_width(plan, relation)
      # The meter is tested where a predicate starts. One of operators does that by itself.
      bare = shape.predicates.any? { |predicate| %i[literal param column outer].include?(predicate.kind) }
      found = false
      candidates.each_with_index do |right, position|
        if ordinary
          guard
          debit(CostSchedule::NESTED_PAIR)
        else
          guard
        end
        joined = join_rows(width, left, relation.offset, right)
        guard if bare
        next unless shape.tests.all? { |test| test.call(self, joined, @params) == true }
        found = true
        yield joined, position
      end
      yield join_rows(width, left, 0, []), nil if !found && %i[left full].include?(shape.kind)
    ensure
      fetched && discard(fetched)
      candidates.close if candidates.is_a?(RowSpool)
    end

    def join_rows(width, left, offset, right)
      place_row(place_row(joined_slots(width, left, right), 0, left), offset, right)
    end

    def join_key_body(codec, type, value) = codec.key_body(type, statistics_value(type, value))

    # The build side of a hash join. Its buckets keep input order, and the
    # canonical bytes of a key price both sides (cost.md §3 "hash JOIN").
    class JoinTable
      def initialize(engine, keys, offset)
        @engine, @keys, @offset, @codec = engine, keys, offset, engine.statistics_codec
        open
      end

      def build(rows)
        rows.each do |row|
          key = row_key(row, CostSchedule::HASH_BUILD) { |pair| pair.right - @offset }
          store(key, row) if key
        end
        self
      end

      # The rows whose key equals the left row's, in the order they were built.
      def probe(left)
        key = row_key(left, CostSchedule::HASH_PROBE, &:left) or return []
        matches(key, CostSchedule::HASH_PROBE * @engine.hash_key_blocks(key.bytesize))
      end

      def close
        @engine.query_memory_release(@owner) if @owner
      end

      private

      def open
        @buckets = {}
        @owner = @engine.query_memory_owner if @engine.accounts_memory?
      end

      def store(key, row)
        if @owner
          bytes = @keys.sum(MemorySchedule::ENTRY) { |pair| LogicalMemory.value_bytes(row[pair.right - @offset], pair.type) }
          @engine.query_memory_add(@owner, bytes)
        end
        (@buckets[key] ||= []) << row
      end

      # The rows under `key`, each paid for by `work`.
      def matches(key, work)
        rows = @buckets[key] or return []
        rows.each { @engine.charge(work) }
      end

      # nil when a part is NULL, which joins nothing.
      def row_key(row, unit)
        parts = +''.b
        present = true
        @keys.each do |pair|
          value = row[yield(pair)]
          if value.nil?
            @engine.charge(unit)
            present = false
          else
            body = @engine.join_key_body(@codec, pair.type, value)
            @engine.charge(unit * @engine.hash_key_blocks(body.bytesize))
            parts << [body.bytesize].pack('N') << body
          end
        end
        parts if present
      end
    end

    # A build side whose rows may move to scratch, and with them the matches of
    # one probe.
    class SpilledJoinTable < JoinTable
      def close = @entries.close

      # Yields the rows whose key equals the left row's, each paid for, until the block has seen enough.
      def each_match(left, &)
        key = row_key(left, CostSchedule::HASH_PROBE, &:left) or return
        each_entry(key, CostSchedule::HASH_PROBE * @engine.hash_key_blocks(key.bytesize), &)
      end

      private

      def open
        @entries = SpillHashRows.new(@engine)
      end

      def each_entry(key, work)
        @entries.each(key) do |_, row|
          @engine.charge(work)
          yield row
        end
      end

      def store(key, row) = @entries.push(key, [key, CompositeValue.new(row)])

      def matches(key, work)
        found = RowSpool.new(@engine)
        each_entry(key, work) { |row| found.push(row) }
        found
      rescue StandardError
        found&.close
        raise
      end
    end

    # Ordered joins ---------------------------------------------------------

    # An inner join in its driver's key order makes the result a row at a time,
    # and stops with it (cost.md §3).
    def stream_join(plan, output)
      output.buffer(scratch(SpooledRows)) if @spilling
      order = plan.physical.relation_order || plan.relations.each_index.to_a
      driver, last = order.first, order.last
      probe = QueryPlanner.new(self, @params).pulls_driver?(plan)
      profile = @plan_run.profile
      inputs = plan.relations.each_index.map do |index|
        next if read_per_row?(plan, index) || probe && index == driver
        profile&.at(:scan, index)
        relation_rows(plan, index)
      end
      step = order.length - 2
      shape = join_shape(plan, step, last)
      if probe
        profile&.at(:scan, driver)
        left_rows = pulled_driver(plan, driver)
      else
        left_rows = placed_rows(plan, driver, inputs[driver])
        order[1...-1].each_with_index { |index, position| left_rows = join_step(plan, position, index, left_rows, inputs[index]) }
      end
      shape.tests = join_tests(plan, shape, left_rows, inputs[last])
      none = plan.limit&.zero?
      profile&.at(:join, step)
      table = join_table(shape, plan.relations[last], inputs[last]) unless none && order.length == 2
      # The table holds a spooled build side's rows by itself.
      inputs[last].close if table && @spilling
      profile&.at(probe ? :scan : :join, probe ? driver : step)
      probes, joined, passed = none ? [0, 0, 0] : stream_matches(plan, step, last, shape, left_rows, inputs[last], table, output, probe && driver)
      trace_join(plan, last, table, probes)
      @paths&.filter(joined) if output.code.filter
      if profile
        profile.scan(driver, probes, probes) if probe
        profile.output(:join, joined, step)
        profile.probed(step, probes, !table.nil?) if shape.hash_keys
        profile.output(:filter, passed) if plan.residual_filter
        profile.at_root
      end
      table&.close
      [left_rows, *inputs].each { |rows| rows.close if rows.respond_to?(:close) }
      output.deliver
      true
    end

    # Answers how many left rows it read, joined and kept. `pulled` is the
    # relation the left rows are being read from, if that is still going on.
    def stream_matches(plan, step, index, shape, left_rows, input, table, output, pulled)
      filter = output.code.filter
      profile = @plan_run.profile
      skip, taken = plan.offset || 0, 0
      probes = joined_rows = passed = 0
      left_rows.each do |left|
        probes += 1
        profile&.at(:join, step)
        each_match(plan, step, index, shape, left, input, table) do |joined, _|
          joined_rows += 1
          if filter
            profile&.at(:filter)
            kept = filter.call(self, joined, @params) == true
            profile&.at(:join, step)
            next unless kept
          end
          passed += 1
          if skip.positive?
            skip -= 1
            next
          end
          profile&.at_root
          output.project(joined)
          profile&.at(:join, step)
          taken += 1
          return [probes, joined_rows, passed] if taken == plan.limit
        end
        profile&.at(:scan, pulled) if pulled
      end
      [probes, joined_rows, passed]
    end

    # The driver of a join that finds each inner row by its whole primary key.
    def pulled_driver(plan, index)
      relation = plan.relations[index]
      range = ScanBounds::KeyBound.new
      columns = touched_ordinals(plan, index)
      charge_primary_range(relation.stored, range, columns)
      Enumerator.new do |rows|
        each_primary_row(relation.stored, range, false, path: 'scan/stream') do |row|
          charge
          rows << place_row(Array.new(plan.input_width), relation.offset, row, columns)
        end
      end
    end

    # Relations -----------------------------------------------------------

    # The rows of one relation, filtered by the conjuncts moved to it. `left` is
    # the joined row a relation read per row depends on.
    def relation_rows(plan, index, left: nil)
      relation = plan.relations[index]
      filter = block_facts(plan).filters[index]
      if relation.base?
        # A join or a correlated body opens one read for each row on its left, and may find nothing in it. The
        # ranges of a plain index only test the ceiling at the entries they find.
        access = plan.physical.probes[index] || plan.physical.accesses[index] || PlanAccess::FULL
        guard unless access.kind == :secondary && access.endpoint.nil?
        return column_rows(plan, index, left, filter) || base_rows(plan, index, left, filter)
      end
      rows = computed_rows(plan, index, left)
      read = rows.length
      keep_rows(plan, rows, filter) if filter
      @plan_run.profile&.scan(index, read, rows.length)
      # A computed relation is held in memory until its filter has run.
      @spilling ? stage_rows(plan.touched[index]).take(rows) : rows
    end

    def base_rows(plan, index, left, filter)
      gathered = @spilling && !scan_spools?(plan, index)
      rows = gathered ? RowBuffer.new(self, mask: plan.touched[index]) : stage_rows(plan.touched[index])
      test = left ? PlanKernels::RowValue.new(filter) : plan_test(plan, filter) if filter
      probe = plan.physical.probes[index]
      reverse = plan.relations.length == 1 && plan.physical.reverse? && plan.windows.empty?
      # A join reads a buffered row many times and copies it whole.
      if plan.relations.length > 1 && !@spilling
        columns = touched_ordinals(plan, index)
        deferrable = left ? [] : (block_facts(plan).deferrable ||= deferrable_columns(plan))[index]
      end
      read = 0
      each_base_row(plan, index, left: probe && left, filtered: !filter.nil?, eager: true, reverse: reverse) do |row|
        read += 1
        next unless test.nil? || test.call(self, row, @params) == true
        rows << (columns && row.is_a?(PagedRow) ? row.selected(columns, deferrable) : row)
      end
      @plan_run.profile&.scan(index, read, rows.length)
      @paths&.filter(read) if test
      gathered ? stage_rows(plan.touched[index]).take(rows) : rows
    end

    # By relation, the columns whose large values a buffer of a join may keep as
    # references: none that a join or the WHERE reads, and none at all when a
    # nested query may read them into its bounds (large-values.md §16.1).
    def deferrable_columns(plan)
      expressions = [plan.filter, plan.having, *plan.joins.map(&:on), *plan.group_expressions, *plan.projections, *plan.order_expressions,
                     *plan.window_keys, *plan.windows.flat_map { |window| [*window.arguments, window.filter] }, *plan.aggregates].compact
      nested = plan.relations.any?(&:lateral) || expressions.any? do |expression|
        expression_nodes(expression).any? { |node| node.extra.is_a?(Hash) && (node.extra[:native_subplan] || node.extra[:scope] || node.extra[:query]) }
      end
      return Array.new(plan.relations.length, []) if nested
      keys = [plan.filter, *plan.joins.map(&:on)].compact.flat_map { |expression| expression_nodes(expression).filter_map { |node| node.value if node.kind == :column } }
      plan.relations.map do |relation|
        next [] unless relation.base?
        relation.columns.each_index.select do |column|
          PagedRow::DEFERRED_TYPES.include?(relation.columns[column][:type]) && !keys.include?(relation.offset + column)
        end
      end
    end

    # Whether a scan's rows go to scratch as they are read. An index gathers its
    # rows first, except one range of a plain index in a join (memory.md §6.6).
    def scan_spools?(plan, index)
      probe = plan.physical.probes[index]
      access = probe || plan.physical.accesses[index] || PlanAccess::FULL
      return plan.relations.length > 1 && access.endpoint.nil? if access.kind == :secondary
      probe.nil? && %i[full primary].include?(access.kind)
    end

    def computed_rows(plan, index, left)
      relation = plan.relations[index]
      mask = plan.touched[index]
      case relation.kind
      when :derived then body_rows(relation, relation.body, left, mask)
      when :cte
        shared = @plan_run.common[relation.cte]
        return body_rows(relation, relation.body || relation.cte.plan, nil, mask) unless shared
        rows = RowBuffer.new(self, mask: mask)
        shared.rows.length.times { charge(CostSchedule::CTE_SCAN_ROW) }
        shared.rows.each { |row| rows << row }
        rows
      else function_rows(plan, index, left, mask)
      end
    end

    # A body runs in the scope it was planned in, and its result is measured
    # again for the columns the reader touches.
    def body_rows(relation, body, left, mask)
      within(body_outer(relation, left)) do
        rows = correlated_result(body) if left && relation.lateral
        stage_result(rows || nested_execution { execute_plan(body) }, mask)
      end
    end

    # The rows of a finished query as a stage's rows.
    def stage_result(result, mask)
      rows = RowBuffer.adopt(self, result.rows, result.instance_variable_get(:@native_memory_owner), mask: mask)
      rows.remeasure(result.columns) if @query_memory
      rows
    end

    # The enclosing rows of a relation's body. A common table's are those of its
    # WITH, unless its body was planned where it is read.
    def body_outer(relation, left)
      return @plan_run.frames.fetch(relation.cte) unless relation.scope
      levels = relation.scope[:outer]
      return @outer.first(levels.length) unless relation.lateral && left
      @outer.first(levels.length - 1) + [[levels.last[0], left]]
    end

    def within(outer)
      enclosing = @outer
      @outer = outer
      yield
    ensure
      @outer = enclosing
    end

    # Functions and catalog relations still read their arguments from syntax.
    # A FROM function's call or argument, compiled once for all the rows of
    # the relations before it.
    def source_expression(node)
      return compile(node, []) unless @plan_run
      (@plan_run.source_calls ||= {}.compare_by_identity)[node] ||= compile(node, [])
    end

    def function_rows(plan, index, left, mask)
      relation = plan.relations[index]
      enclosing, @underway.relation_mask = @underway.relation_mask, mask
      result = if relation.lateral
                 scope = relation.function.left_scope ||= plan.relations.first(index).flat_map(&:columns)
                 correlated(scope, left) { source_relation(relation.source) }
               else source_relation(relation.source)
               end
      stage_result(result, mask)
    ensure
      @underway.relation_mask = enclosing
    end
  end
  Engine.include(PlanRelations)
end
