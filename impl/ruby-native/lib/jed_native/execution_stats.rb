# frozen_string_literal: true

module JedNative
  # One operator of a captured plan, in EXPLAIN preorder (api.md "Native
  # execution statistics"). A count that is not known is -1.
  PlanNode = Struct.new(:depth, :node, :detail, :estimated_rows, :estimated_cost, :actual_cost,
                        :actual_rows, :input_rows, :rows_removed, :loops, :hash_build_rows, :hash_probe_rows)
  ExecutionStats = Struct.new(:actual_rows, :actual_cost, :complete, :plan, :plan_choices, :paths)

  # The plan a cursor captured, which is the one it runs, and the request that
  # reproduces it.
  class CapturedPlan
    attr_reader :plan, :profile, :choices

    def initialize(plan, lines, choices, profile)
      @plan, @lines, @choices, @profile = plan, lines, choices, profile
      @nodes = lines.map do |line|
        PlanNode.new(line.depth, line.node, line.detail, line.estimate.rows, line.estimate.cost, 0, -1, -1, -1, -1, -1, -1)
      end
    end

    def nodes = @nodes.map(&:dup)

    # Fills in what the run did, once it has returned its last row.
    def finish(cost, delivered)
      return unless @profile.ran?(@plan)

      @profile.measure(@lines, cost, delivered).each_with_index do |measured, index|
        node = @nodes[index]
        node.actual_cost, node.actual_rows, node.input_rows, node.rows_removed, node.loops, node.hash_build_rows, node.hash_probe_rows = *measured
      end
    end
  end

  module PlanCapture
    attr_accessor :capture_plan, :capture_paths
    attr_accessor :paths
    attr_writer :captured_read

    def initialize(capture_plan: false, capture_paths: false, **options)
      super(**options)
      @capture_plan, @capture_paths = capture_plan, capture_paths
    end

    # Plans a read before its cursor opens: a request that cannot be met fails
    # here, having run nothing. nil unless the session captures plans.
    def cursor_plan(statement, params) = with_host_registry { plan_cursor(statement, params) }

    private

    def plan_cursor(statement, params)
      ast, binding, = cursor_metadata(statement)
      authorize_node(ast, {}, true, []) unless unrestricted_capabilities?
      saved = [@params, @native_binding_types, @native_binding_active]
      @params = binding.admit(params)
      @native_binding_types, @native_binding_active = binding.types, true
      custom = custom_plan(ast)
      return unless @capture_plan

      rendering = plan_rendering(custom)
      CapturedPlan.new(custom.plan, rendering.lines, rendering.choices, PlanProfile.new { @session_cost.total })
    ensure
      @params, @native_binding_types, @native_binding_active = saved if saved
    end
  end
  Engine.prepend(PlanCapture)

  class Rows
    # Attaches what this cursor reports about its run: the captured plan it is
    # to follow, and the paths it takes.
    def observe(captured, paths)
      @captured_plan, @paths = captured, paths
      return unless @engine
      @engine.captured_read, @engine.paths = captured, paths
    end

    # What this execution did so far. The snapshot is the caller's own.
    def stats
      ExecutionStats.new(@delivered || 0, cost, !!@complete, @captured_plan ? @captured_plan.nodes : [],
                         @captured_plan ? @captured_plan.choices.map(&:dup) : [], @paths && @complete ? @paths.entries : [])
    end

    private

    # A read of a closed cursor reaches no end of its rows.
    def deliver
      closed = @closed
      row = pull
      if row
        @delivered = (@delivered || 0) + 1
      elsif !closed
        @complete = true
        @captured_plan&.finish(cost, @delivered || 0)
      end
      row
    end
  end

  class Session
    # Prepares one read SELECT whose plan must make the choices `request` names
    # (plan-replay.md): the `plan_choices` of a captured read, or an edit of them.
    def prepare_with_plan(sql, request)
      statement = prepare(sql)
      ast = statement.ast
      if ast[:kind] != :select || ast[:with] || statement_writes?(ast)
        raise Error.new('0A000', 'plan replay requires a supported base-table SELECT')
      end

      PlanReplay.new(request)
      statement.requesting(request.map { |entry| entry.dup.freeze }.freeze)
    rescue Error
      @engine.instance_variable_set(:@failed, true) if @engine.transaction_open?
      raise
    end
  end
end
