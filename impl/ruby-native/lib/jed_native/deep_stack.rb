# frozen_string_literal: true

module JedNative
  # SQL's nesting limit is independent of the host VM stack. Resolver layers
  # can use many Ruby frames for one SQL node, so long legal expressions resume
  # on another VM stack while retaining the exact recursive evaluation order.
  module DeepStack
    STACK_SLICE = 12
    # Relation wrappers consume more frames than scalar nodes. Only slice the
    # materializing source boundary: the root SELECT must yield directly to
    # its cursor's Fiber, and is deliberately not moved onto another stack.
    SOURCE_STACK_SLICE = 4
    def source_relation(source)
      depth = @native_source_depth || 0
      if depth >= SOURCE_STACK_SLICE
        @native_source_depth = 0
        return HostRegistry.on_new_stack { source_relation(source) }
      end
      @native_source_depth = depth + 1
      super
    ensure
      @native_source_depth = depth
    end

    def compile(node, columns)
      depth = @native_compile_depth || 0
      if depth >= STACK_SLICE
        @native_compile_depth = 0
        expression = HostRegistry.on_new_stack { compile(node, columns) }
        # The child stack's depth-zero ensure resets the flag. Propagate its
        # need for sliced evaluation back to the complete outer expression.
        @native_deep_compilation = true
        return expression
      end
      @native_compile_depth = depth + 1
      expression = super
      expression.instance_variable_set(:@native_deep_evaluation, true) if depth.zero? && @native_deep_compilation
      expression
    ensure
      @native_compile_depth = depth
      @native_deep_compilation = false if depth.zero?
    end

    def constant_expression?(expression)
      depth = @native_constant_depth || 0
      if depth >= STACK_SLICE
        @native_constant_depth = 0
        return HostRegistry.on_new_stack { constant_expression?(expression) }
      end
      @native_constant_depth = depth + 1
      super
    ensure
      @native_constant_depth = depth
    end

    def estimate_predicate(rows, expression)
      depth = @native_predicate_estimate_depth || 0
      if depth >= STACK_SLICE
        @native_predicate_estimate_depth = 0
        return HostRegistry.on_new_stack { estimate_predicate(rows, expression) }
      end
      # A flat IN list becomes a long OR tree without deep SQL nesting.
      # Keep all estimator layers and their table/parameter context in order.
      @native_predicate_estimate_depth = depth + 1
      super
    ensure
      @native_predicate_estimate_depth = depth
    end

    def expression_work(expression)
      depth = @native_expression_work_depth || 0
      if depth >= STACK_SLICE
        @native_expression_work_depth = 0
        return HostRegistry.on_new_stack { expression_work(expression) }
      end
      @native_expression_work_depth = depth + 1
      super
    ensure
      @native_expression_work_depth = depth
    end

    def pushdown_safe?(expression)
      depth = @native_pushdown_depth || 0
      if depth >= STACK_SLICE
        @native_pushdown_depth = 0
        return HostRegistry.on_new_stack { pushdown_safe?(expression) }
      end
      @native_pushdown_depth = depth + 1
      super
    ensure
      @native_pushdown_depth = depth
    end

    def symbolic_interval_shape(expression, names)
      depth = @native_interval_shape_depth || 0
      if depth >= STACK_SLICE
        @native_interval_shape_depth = 0
        return HostRegistry.on_new_stack { symbolic_interval_shape(expression, names) }
      end
      @native_interval_shape_depth = depth + 1
      super
    ensure
      @native_interval_shape_depth = depth
    end

    def reduce_intervals(expression, key, encoder)
      depth = @native_interval_reduce_depth || 0
      if depth >= STACK_SLICE
        @native_interval_reduce_depth = 0
        return HostRegistry.on_new_stack { reduce_intervals(expression, key, encoder) }
      end
      @native_interval_reduce_depth = depth + 1
      super
    ensure
      @native_interval_reduce_depth = depth
    end

    def evaluate(expression, row, group = nil)
      # A grouping expression of any kind reads its stored key, which ROLLUP and
      # CUBE can replace by NULL. Evaluating it again would also charge twice.
      if group && (state = @aggregate_group_states&.[](group.object_id))
        signature = aggregate_expression_key(expression)
        return state[:keys][signature] if state[:keys].key?(signature)
      end
      return super unless @native_evaluation_depth || expression.instance_variable_get(:@native_deep_evaluation)
      depth = @native_evaluation_depth
      if depth && depth >= STACK_SLICE
        @native_evaluation_depth = 0
        return HostRegistry.on_new_stack { evaluate(expression, row, group) }
      end
      @native_evaluation_depth = (depth || 0) + 1
      begin
        super
      ensure
        @native_evaluation_depth = depth
      end
    ensure
      @native_evaluation_depth = depth if defined?(depth) && depth && depth >= STACK_SLICE
    end
  end
  Engine.prepend(DeepStack)
end
