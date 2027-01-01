# frozen_string_literal: true

module JedNative
  # A block over a derived table, a view or a CTE that is read once, fused with the blocks below it down
  # to their base table: one program filters and projects for every block and then folds, or hands over
  # the rows that the outermost block goes on with. It pays what the pipeline of plan_pipelines.rb and
  # what one block after another pay for the same rows.
  module ColumnPipelines
    # What the chain compiles to. `bodies` are the blocks below `plan`, from the base table outward. A
    # `measured` one without folds tells what the rows of the first body hold.
    class FusedPlan < PlanColumns::ColumnPlan
      def initialize(engine, plan, bodies, measured)
        @measured = measured && !plan.aggregate
        prepare(engine, bodies.first.relations.first.stored[:columns], plan.residual_filter)
        @stages = bodies.map { |body| ColumnProgram::Stage.new(body.residual_filter, body.projections, !body.limit.nil?, !body.offset.nil?) }
        @reverse = bodies.first.physical.reverse?
        if plan.aggregate then describe_folds(engine, plan)
        else
          @openings, @folds = [], []
          @outputs = plan.relations.first.columns.each_with_index.map do |column, ordinal|
            Expression.new(kind: :column, type: column[:type], value: ordinal) if plan.touched.first[ordinal]
          end
        end
        arguments = @folds.reject { |fold| %i[count count_star].include?(fold.op) }.map(&:argument)
        texts = [*@keys, *arguments.select { |argument| argument.kind == :column }].select { |expression| expression.type == 'text' }
        # Limits on groups go by the widest text of a stored column.
        @refused = texts.any? { |expression| expression.kind != :column || stored_ordinal(expression.value).nil? }
      end

      def layout(dense) = (super unless @refused)
      def state = @measured ? [*super, 0, 0] : super
      def bulk? = false
      def text_keys = @text_keys ||= @keys.select { |key| key.type == 'text' }.map { |key| slot_of(key) }

      def text_folds
        @text_folds ||= @folds.select { |fold| fold.form == :text }.map { |fold| slot_of(fold.argument) }
      end

      private

      def slot_of(expression) = layout(false).ordinals.index(stored_ordinal(expression.value))

      # The column of the table that column `ordinal` of the outermost block's input is, or nil.
      def stored_ordinal(ordinal)
        @stages.reverse_each do |stage|
          projection = stage.projections[ordinal]
          return unless projection.kind == :column
          ordinal = projection.value
        end
        ordinal
      end
    end

    # What a fold over rows in memory compiles to. `modifiers` are those of the decimal columns it was made for.
    class BufferPlan < PlanColumns::ColumnPlan
      attr_reader :definitions, :modifiers

      def initialize(engine, plan, definitions, modifiers)
        @modifiers = modifiers
        prepare(engine, definitions, plan.residual_filter)
        describe_folds(engine, plan)
      end
    end

    # The rows of a computed relation, as a pass reads those of a table.
    class BufferSource
      def initialize(rows, definitions) = (@rows, @definitions = rows, definitions)
      def length = @rows.length

      def each
        (0...@rows.length).step(BATCH_ROWS) do |first|
          batch = RowBatch.new(@definitions, @rows[first, BATCH_ROWS])
          yield batch, 0, batch.length
        end
      end
      BATCH_ROWS = 4096
    end

    # The groups of a block whose only relation is computed first: a CTE that is kept, or a body that
    # groups, sorts or combines. The row operators go on with the same rows when no program can.
    def buffered_groups(plan)
      return if !typed_operators? || @plan_run.profile || @paths || @host_batch_source_charges || plan.contradiction?
      relation = plan.relations.first
      return unless plan.relations.length == 1 && %i[cte derived].include?(relation.kind) && !relation.lateral && block_facts(plan).filters.first.nil?
      columnar = plan.instance_variable_get(:@native_buffer_plan)
      return if columnar == false || !folds_by_row?(plan)
      input = computed_rows(plan, 0, nil)
      fold_buffer(plan, relation, input) || begin
        kept = @spilling && passing_copy(plan, input)
        input = stage_rows(plan.touched.first).take(input) if @spilling
        grouped_rows(plan, kept ? input : tested_input(plan, input))
      end
    end

    # Narrows a buffer to the rows that pass the filter, as a spool that stays in memory is copied: they are held
    # beside all the rows. False where the spool has to do it.
    def passing_copy(plan, input)
      return false unless @query_memory && plan.residual_filter && input.reserved <= work_mem
      attempt = meter_mark
      passed = passing_rows(row_places(plan), plan.residual_filter, input.rows) or return false
      held = input.reserved
      copy = input.rows.values_at(*passed).sum { |row| query_memory_row_bytes(row, nil, input.mask) }
      return !!discard_column_run(attempt) unless query_memory_room?(copy)
      input.pick(passed)
      query_memory_release(query_memory_owner.tap { |owner| query_memory_add(owner, held) })
      true
    end

    def fold_buffer(plan, relation, input)
      return if input.length < ColumnScans::MIN_ROWS || @query_memory && !measured_buffer?(plan, input)
      modifiers = buffer_modifiers(plan, relation, input.rows) or return
      columnar = plan.instance_variable_get(:@native_buffer_plan)
      unless columnar && columnar.modifiers == modifiers
        definitions = relation.columns.each_with_index.map do |column, ordinal|
          { name: column[:name], type: column[:type], type_mod: modifiers[ordinal] }
        end
        columnar = plan.instance_variable_set(:@native_buffer_plan, BufferPlan.new(self, plan, definitions, modifiers))
      end
      unless columnar.bulk? || columnar.ready?(self) { input.length >= PlanColumns::FIRST_RUN_ROWS }
        plan.instance_variable_set(:@native_buffer_plan, false) if columnar.unsupported?
        return
      end
      # Collated text takes its collation with it, which a typed column does not hold.
      return if (labeled_collations? || @native_text_compilation_disabled) && columnar.text?
      return unless columnar.bulk? || first_subqueries_ran?(plan.residual_filter, columnar, input.rows, held: (input unless @spilling))
      columnar = columnar.variant(tracked: :rows) || return if @spilling && @query_memory && columnar.shrinks?
      inputs = columnar.bulk? ? [] : column_inputs(columnar) or return
      groups = PlanColumns::ColumnGroups.new(columnar.keys.length) if columnar.grouped?
      run = PlanColumns::ColumnRun.new(self, columnar, BufferSource.new(input.rows, columnar.definitions), inputs,
                                       state: columnar.state, units: 0, width: fold_width(plan.aggregates), read: 0, groups: groups)
      return buffer_fold(plan, columnar, run, groups, input) if @query_memory
      attempt = meter_mark
      fold_columns(plan, columnar, run, groups, attempt) { discard_column_run(attempt) }
    end

    # Whether what the row operators would hold to fold `input` follows from how many rows pass the filter.
    def measured_buffer?(plan, input)
      return false unless plan.group_expressions.empty? && GroupFootprint.measures?(self, plan, @spilling)
      return false if @spilling && input.reserved > work_mem
      plan.residual_filter.nil? || JoinFootprint::Payload.new(plan.relations.first.columns, touched_ordinals(plan, 0)).none?
    end

    # The same groups under a query-memory limit. The rows of `input` are held while a filter tests them, beside
    # the copy it makes of those that pass where a statement may spill, and then only the latter.
    def buffer_fold(plan, columnar, run, groups, input)
      attempt = meter_mark
      return discard_column_run(attempt) if run.call != :done || unbounded_sum?(columnar, run.state)
      count = groups ? groups.length : 1
      owed = run.owed + (groups ? count * CostSchedule::STATE_ENTRY : 0)
      return discard_column_run(attempt) if cost_limited? && owed >= cost_headroom
      keys = groups ? group_key_columns(columnar, groups) : []
      results = columnar.folds.map { |fold| groups ? fold_results(fold, run.state) : [fold_result(fold, run.state)] }
      rows = [*keys, *results].transpose
      kept = plan.residual_filter ? run.folded * (MemorySchedule::ROW + plan.input_width * MemorySchedule::VALUE) : input.reserved
      footprint = GroupFootprint.new(self, plan, @spilling ? kept : 0, (work_mem if @spilling))
      footprint.open(keys, columnar.keys.to_a.map(&:type), count)
      columnar.folds.zip(results) { |fold, values| footprint.states(fold.call, [], decimal_totals(fold, run.state, groups), values) }
      footprint.close(rows, false, shrunk: run.shrunk)
      dropped = input.reserved - kept
      return discard_column_run(attempt) unless footprint.fits?(dropped) && (!@spilling || query_memory_room?(kept))
      debit(owed)
      query_memory_release(query_memory_owner.tap { |owner| query_memory_add(owner, kept) }) if @spilling
      query_memory_release(input.owner, dropped)
      footprint.account
      input.close
      rows.each_with_object(stage_rows) { |row, output| output << row }
    rescue GroupedColumns::Declined
      discard_column_run(attempt)
    end

    # The digits a decimal column is taken to have: the first of these that holds its values.
    PRECISIONS = [9, 18, 27, 38].freeze

    # The modifier of each decimal column the block reads, or nil where one has several scales, or a value
    # that no program holds.
    def buffer_modifiers(plan, relation, rows)
      relation.columns.each_with_index.map do |column, ordinal|
        next unless column[:type] == 'decimal' && plan.touched.first[ordinal]
        scale, widest = nil, 0
        rows.each do |row|
          value = row[ordinal]
          next if value.nil?
          return unless value.scale == (scale ||= value.scale)
          size = value.coefficient.abs
          widest = size if size > widest
        end
        precision = PRECISIONS.find { |digits| digits >= scale.to_i && widest < 10**digits } or return
        { precision: precision, scale: scale || 0 }
      end
    end

    # The finished groups of a block that folds the output of the blocks below it, or nil.
    def fused_groups(plan)
      with_fused_plan(plan) do |columnar, base, limit, skip|
        columnar = columnar.variant(tracked: :folds) || next if columnar.grouped? && @spilling && @query_memory
        attempt = meter_mark
        run, groups = column_run(base, columnar, width: fold_width(plan.aggregates))
        run.state[ColumnProgram::SKIP] = skip if run
        # The row pipeline folds everything itself where the groups may not fit.
        rows = fold_columns(plan, columnar, run, groups, attempt, limited: limit) { discard_column_run(attempt) }
        # Without a group no row of the result tests the ceiling after the last row read.
        next discard_column_run(attempt) if rows&.empty? && cost_limited? && cost_headroom < 1
        rows
      end
    end

    # The rows of a block's derived input that pass its filter, or nil.
    def fused_rows(plan)
      return if @spilling || plan.aggregate
      with_fused_plan(plan) do |columnar, base|
        next if @query_memory && !measured_chain?(plan, base, columnar)
        attempt = meter_mark
        run, = column_run(base, columnar)
        next unless run
        rows = []
        outcome = run.call(output: rows) {}
        next discard_column_run(attempt) if outcome != :done || cost_limited? && run.owed >= cost_headroom
        owner = fused_owner(run, base, rows, plan.touched.first) or next discard_column_run(attempt) if @query_memory
        debit(run.owed)
        RowBuffer.adopt(self, rows, owner, mask: plan.touched.first)
      end
    end

    # Whether the block reads one that streams its table, and no subquery holds its rows beside theirs.
    def measured_chain?(plan, base, columnar)
      producer_body(plan.relations.first).equal?(base) && streaming_block?(base) &&
        columnar.layout(false).inputs.none? { |input| %i[initplan query_membership].include?(input.kind) }
    end

    # Holds the rows that passed the filter of a block, after those of the one body below it, all of which would
    # be in memory before the filter ran. nil when they do not fit.
    def fused_owner(run, base, rows, mask)
      count, payload = run.state.last(2)
      most = count * (MemorySchedule::ROW + base.projections.length * MemorySchedule::VALUE) + payload
      return unless query_memory_room?(most)
      query_memory_owner.tap do |owner|
        query_memory_add(owner, most)
        query_memory_release(owner, most - rows.sum { |row| query_memory_row_bytes(row, nil, mask) })
      end
    end

    private

    # Yields the program of the chain below `plan`, the block that reads the base table, and the LIMIT
    # and the OFFSET of the chain. Whoever asks for profiles or paths gets them from the blocks one by one.
    def with_fused_plan(plan)
      return if !typed_operators? || @plan_run.profile || @paths || @host_batch_source_charges || plan.contradiction?
      name = @query_memory ? :@native_measured_fused_plan : :@native_fused_plan
      columnar = plan.instance_variable_get(name)
      return if columnar == false
      stages = pipeline_stages(plan, consumer: plan.aggregate)
      # What a CTE's reader may do depends on the statement around it, so nothing is kept for a chain that ends here.
      return unless stages && fusable?(plan, stages)
      stages.each { |stage| block_facts(stage.plan) }
      columnar ||= plan.instance_variable_set(name, FusedPlan.new(self, plan, stages.drop(1).reverse.map(&:plan), !@query_memory.nil?))
      if columnar.ready?(self) { long_scan?(stages.last.plan) }
        # Collated text takes its collation with it, which a typed column does not hold.
        return if (labeled_collations? || @native_text_compilation_disabled) && columnar.text?
        # The scan's bounds are those of its own block.
        producers = stages.drop(1)
        return within(stages.last.outer) { yield(columnar, stages.last.plan, producers.filter_map(&:left).first, producers.sum(&:skip)) }
      end
      plan.instance_variable_set(name, false) if columnar.unsupported?
      nil
    end

    def fusable?(plan, stages)
      base, producers = stages.last.plan, stages.drop(1)
      return false unless producers.any? && pipeline_base?(base) && block_facts(plan).filters.first.nil?
      bounds = [producers.count(&:left), producers.count { |stage| stage.plan.offset }]
      # Only a fold stops at a LIMIT or reads backwards, and a program counts for one block.
      plan.aggregate ? bounds.max <= 1 : bounds.sum.zero? && !base.physical.reverse?
    end
  end
  Engine.include(ColumnPipelines)
end
