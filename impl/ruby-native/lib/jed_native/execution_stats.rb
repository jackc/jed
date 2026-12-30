# frozen_string_literal: true

module JedNative
  # One operator of a captured plan, in EXPLAIN preorder (api.md "Native
  # execution statistics"). A count that is not known is -1.
  PlanNode = Struct.new(:depth, :node, :detail, :estimated_rows, :estimated_cost, :actual_cost,
                        :actual_rows, :input_rows, :rows_removed, :loops, :hash_build_rows, :hash_probe_rows)
  ExecutionStats = Struct.new(:actual_rows, :actual_cost, :complete, :plan, :plan_choices)

  # The plan a cursor captured and the request that reproduces it.
  CapturedPlan = Struct.new(:nodes, :choices)

  module PlanCapture
    attr_accessor :capture_plan

    def initialize(capture_plan: false, **options)
      super(**options)
      @capture_plan = capture_plan
    end

    # Plans a read before its cursor opens: a request that cannot be met fails
    # here, having run nothing. nil unless the session captures plans.
    def cursor_plan(statement, params) = with_host_registry { plan_cursor(statement, params) }

    private

    def plan_cursor(statement, params)
      ast, binding, = cursor_metadata(statement)
      raise Error.new('42601', 'bind parameter count mismatch') unless params.length == binding.count
      authorize_node(ast, {}, true, []) unless unrestricted_capabilities?
      saved = [@params, @native_binding_types, @native_binding_active]
      @params = binding.count.zero? ? params : binding.bind(params)
      @native_binding_types, @native_binding_active = binding.types, true
      planner = QueryPlanner.new(self, @params)
      plan, lines = planner.explain(ast)
      return unless @capture_plan

      CapturedPlan.new(lines.map { |line| captured_node(line) }, planner.plan_choices(plan) || [])
    ensure
      @params, @native_binding_types, @native_binding_active = saved if saved
    end

    def captured_node(line)
      PlanNode.new(line.depth, line.node, line.detail, line.estimate.rows, line.estimate.cost, 0, -1, -1, -1, -1, -1, -1)
    end
  end
  Engine.prepend(PlanCapture)

  class Rows
    attr_writer :captured_plan

    # What this execution did so far. The snapshot is the caller's own.
    def stats
      ExecutionStats.new(@delivered || 0, cost, !!@complete, @captured_plan ? @captured_plan.nodes.map(&:dup) : [],
                         @captured_plan ? @captured_plan.choices.map(&:dup) : [])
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
