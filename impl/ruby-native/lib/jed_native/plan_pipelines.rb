# frozen_string_literal: true

module JedNative
  # Nested single-relation blocks run as one pull over their base table
  # (cost.md §3 "Chains"). No block's rows are collected, and the pull stops
  # with the first LIMIT of any of them that fills.
  module PlanPipelines
    # One producer. `left` is nil without a LIMIT; `outer` is the scope the
    # block was planned in.
    class PipelineStage
      attr_reader :plan, :outer
      attr_accessor :skip, :left, :read, :passed, :produced

      def initialize(plan, outer)
        @plan, @outer = plan, outer
        @read = @passed = @produced = 0
        @skip = plan.offset || 0
        @left = plan.limit
      end

      def full? = @left == 0

      # Counts a row that passed the block's WHERE; false while OFFSET drops it.
      def take?
        if @skip.positive?
          @skip -= 1
          return false
        end
        @left -= 1 if @left
        @produced += 1
        true
      end
    end

    # `stages` run from the base's block outward; the consumer comes last.
    Pipeline = Struct.new(:stages, :ranges)

    def stream_pipeline(plan, output)
      return if plan.aggregate || plan.limit.nil? || !plan.order.empty?
      pipeline = open_pipeline(plan) or return
      consumer = pipeline.stages.last
      profile = @plan_run.profile
      if pipeline.ranges
        each_pipeline_row(pipeline) do |row|
          next unless consumer.take?
          profile&.at_root
          output.project(row)
        end
      end
      profile_pipeline(pipeline) if profile
      trace_pipeline(pipeline) if @paths
      true
    end

    # The pipeline a block heads, with its scan paid for, or nil when some block
    # below needs all of its input or could fail on a row never asked for.
    def open_pipeline(plan)
      stages = pipeline_stages(plan) or return
      stages.first.skip, stages.first.left = 0, nil if plan.aggregate
      base = stages.last.plan
      return unless pipeline_base?(base)
      access = base.physical.accesses.first || PlanAccess::FULL
      return Pipeline.new(stages) if !plan.aggregate && plan.limit.zero?
      profile = @plan_run.profile
      stages.drop(1).each do |stage|
        profile&.focus(stage.plan)
        within(stage.outer) { block_facts(stage.plan); run_block_sources(stage.plan) }
      end
      stored = base.relations.first.stored
      profile&.at(:scan)
      ranges = within(stages.last.outer) { primary_ranges(stored, access) }
      ranges.each { |range| charge_primary_range(stored, range, touched_ordinals(base, 0)) }
      Pipeline.new(stages.reverse, ranges)
    end

    # The blocks from `plan` down to the one that reads a base table, or nil. `consumer` says that `plan`
    # asks for its rows one at a time as well.
    def pipeline_stages(plan, consumer: true)
      return unless plan.relations.length == 1 && !plan.relations.first.base? && (!consumer || pipeline_block?(plan))
      stages = [PipelineStage.new(plan, @outer)]
      loop do
        relation = stages.last.plan.relations.first
        return stages if relation.base?
        body = producer_body(relation) or return
        return if body.aggregate || !pipeline_block?(body)
        stages << PipelineStage.new(body, within(stages.last.outer) { body_outer(relation, nil) })
        return if !body.relations.first.base? && !body.order.empty?
      end
    end

    # The plan a computed relation reads, if this block is its only reader.
    def producer_body(relation)
      return if relation.lateral
      case relation.kind
      when :derived then relation.body if relation.body.is_a?(QueryPlan::SelectPlan)
      when :cte
        table = relation.cte
        return if table.recursive || table.modifying || table.references != 1 || @plan_run.common.key?(table)
        body = relation.body || table.plan
        body if table.mode == :inline && body.is_a?(QueryPlan::SelectPlan)
      end
    end

    def pipeline_base?(plan)
      plan.relations.first.base? && %i[full primary].include?((plan.physical.accesses.first || PlanAccess::FULL).kind) &&
        (plan.order.empty? || !plan.physical.primary_order.nil?)
    end

    # A block whose rows may be asked for one at a time.
    def pipeline_block?(plan)
      return plan.pipelined unless plan.pipelined.nil?
      plan.pipelined = pulls_rows?(plan)
    end

    def pulls_rows?(plan)
      return false unless plan.relations.length == 1 && plan.windows.empty? && !plan.distinct && plan.distinct_on.nil? && !plan.contradiction?
      return false if plan.physical.nearest || plan.relation_filter(0) || plan.filter && !discard_safe?(plan.filter)
      return false if QueryPlanner.new(self, @params).calls_host_function?(plan)
      return plan.projections.all? { |expression| discard_safe?(expression) } unless plan.aggregate
      folds_by_row?(plan)
    end

    # Whether each row can be folded as it comes, into groups of one set of keys.
    def folds_by_row?(plan)
      return false if plan.aggregates.empty? || plan.group_sets != [plan.group_keys] || !plan.groupings.empty?
      plan.aggregates.all? { |call| lane_aggregate?(call) && call.args.none? { |argument| host_expression?(argument) } } &&
        plan.group_keys.all? { |slot| lane_key_type?(input_slot_type(plan, slot)) } && plan.group_expressions.all? { |key| discard_safe?(key) }
    end

    # Whether a group key is of bytes. Groups of a computed relation by such a key hold its rows, which
    # an account charges (memory.md §5.4).
    def holds_byte_keys?(plan)
      return false if plan.group_keys.empty? || plan.relations.length != 1 || plan.relations.first.base?
      plan.group_keys.any? do |slot|
        type = Types.normalize(input_slot_type(plan, slot).to_s)
        host = host_type(type)
        host ? !TypeDirectory::HOST_INT_CLASSES.key?(host.cls) : %w[bytea uuid].include?(type)
      end
    end

    def host_expression?(expression)
      expression_nodes(expression).any? { |node| %i[host_call host_cast].include?(node.kind) }
    end

    # Reports each block of a finished pipeline as if it had run alone.
    def profile_pipeline(pipeline)
      profile = @plan_run.profile
      pipeline.stages.each_with_index do |stage, position|
        profile.focus(stage.plan)
        profile.nest(pipeline.stages[position - 1].plan, stage.plan) if position.positive?
        profile.scan(0, stage.read, stage.read)
        profile.output(:filter, stage.passed) if stage.plan.residual_filter
        profile.output(:limit, stage.produced) if (stage.plan.limit || stage.plan.offset) && position < pipeline.stages.length - 1
      end
    end

    # The filters of a finished pipeline and the projections between its blocks.
    def trace_pipeline(pipeline)
      pipeline.stages.each_with_index do |stage, position|
        @paths.filter(stage.read) if stage.plan.residual_filter
        @paths.project(stage.produced) if position < pipeline.stages.length - 1
      end
    end

    # Yields the consumer's rows that pass its WHERE.
    def each_pipeline_row(pipeline)
      stages = pipeline.stages
      base = stages.first.plan
      return if stages.any?(&:full?)
      stored = base.relations.first.stored
      profile = @plan_run.profile
      pipeline.ranges.each do |range|
        each_primary_row(stored, range, base.physical.reverse?, path: 'scan/stream') do |row|
          charge
          row = pipeline_row(stages, row)
          yield row if row
          return if stages.any?(&:full?)
          next unless profile
          profile.focus(base)
          profile.at(:scan)
        end
      end
    end

    # The base row as the consumer reads it, or nil when a block drops it.
    def pipeline_row(stages, row)
      last = stages.length - 1
      profile = @plan_run.profile
      stages.each_with_index do |stage, position|
        plan = stage.plan
        row = within(stage.outer) do
          filter = plan.residual_filter
          stage.read += 1
          profile&.focus(plan)
          profile&.at(:filter) if filter
          next if filter && evaluate(filter, row) != true
          stage.passed += 1
          profile&.at_root
          next row if position == last
          next unless stage.take?
          charge
          plan.projections.map { |expression| evaluate(expression, row) }
        end
        return unless row
      end
      row
    end

    # The groups an aggregating consumer folds its rows into.
    def pipeline_groups(plan, pipeline)
      whole = plan.group_keys.empty?
      width = plan.input_width
      groups = lane_groups(plan, charged: true)
      with_fold_owner(nil) do
        each_pipeline_row(pipeline) do |row|
          @plan_run.profile&.at(:aggregate)
          guard
          next groups.fold([], row) if whole
          key = plan.group_keys.map { |slot| slot < width ? row[slot] : evaluate(plan.group_expressions[slot - width], row) }
          charge_hash_keys(key)
          groups.fold(key, row)
        end
      end
      if @plan_run.profile
        profile_pipeline(pipeline)
        @plan_run.profile.at(:aggregate)
      end
      charge_state_entry(groups.length) unless whole
      if @paths
        trace_pipeline(pipeline)
        @paths.aggregate(plan, pipeline.stages.last.passed)
      end
      finish_lane_groups(plan, groups)
    end

    # The grouped rows of a finished fold, whose groups stay reserved until the
    # last is reduced.
    def folded_groups(plan, runs, owners)
      output = RowBuffer.new(self)
      folded = []
      finish_plan_groups(plan, plan.group_keys, runs.transform_values { [] }, runs, owners, output, held: folded)
      release_folded(folded, output)
      output
    end
  end
  Engine.include(PlanPipelines)
end
