# frozen_string_literal: true

module JedNative
  # SQL's nesting limit is independent of the host VM stack. Resolver layers
  # can use many Ruby frames for one SQL node, so long legal expressions resume
  # on another VM stack while retaining the exact recursive evaluation order.
  module DeepStack
    STACK_SLICE = 12

    # Whether evaluating it nests deeper than one slice of a stack. A long run of ORs does not
    # (value_lists.rb).
    def self.deep?(expression)
      pending = [[expression, 1]]
      while (node, depth = pending.pop)
        return true if depth > STACK_SLICE || !SHALLOW_KINDS.include?(node.kind)
        (ValueList.arms(node) || node.args.to_a.flatten.compact).each { |child| pending << [child, depth + 1] }
      end
      false
    end
    SHALLOW_KINDS = %i[column outer literal param collate cast unary binary call case quantified].freeze

    # Whether the block holds for some node of a written statement. A list of
    # the parts still to visit, since a statement nests deeper than the stack.
    def self.any_node?(root)
      pending = [root]
      while (part = pending.pop)
        return true if part.is_a?(Hash) && yield(part)
        (part.is_a?(Hash) ? part.each_value : part).each { |child| pending << child if child.is_a?(Hash) || child.is_a?(Array) }
      end
      false
    end

    # Whether two trees of arrays and hashes are equal. Array#== would recurse
    # as deeply as the statement nests.
    def self.same?(left, right)
      pending = [left, right]
      until pending.empty?
        right, left = pending.pop, pending.pop
        next if left.equal?(right)
        if left.instance_of?(Array) && right.instance_of?(Array)
          return false unless left.length == right.length
          left.each_with_index { |item, index| pending << item << right[index] }
        elsif left.instance_of?(Hash) && right.instance_of?(Hash)
          return false unless left.length == right.length && left.each_key.all? { |key| right.key?(key) }
          left.each { |key, item| pending << item << right[key] }
        elsif left != right
          return false
        end
      end
      true
    end

    def compile(node, columns)
      depth = @underway.compile_depth || 0
      if depth >= STACK_SLICE
        @underway.compile_depth = 0
        nested, @underway.compile_nested = @underway.compile_nested, true
        expression = begin
          HostRegistry.on_new_stack { compile(node, columns) }
        ensure
          @underway.compile_nested = nested
        end
        # The child stack's depth-zero ensure resets the flag. Propagate its
        # need for sliced evaluation back to the complete outer expression.
        @underway.deep_compilation = true
        return expression
      end
      @underway.compile_depth = depth + 1
      expression = super
      expression.deep_evaluation! if depth.zero? && @underway.deep_compilation && (@underway.compile_nested || DeepStack.deep?(expression))
      expression
    ensure
      @underway.compile_depth = depth
      @underway.deep_compilation = false if depth.zero?
    end

    def constant_expression?(expression)
      depth = @underway.constant_depth || 0
      if depth >= STACK_SLICE
        @underway.constant_depth = 0
        return HostRegistry.on_new_stack { constant_expression?(expression) }
      end
      @underway.constant_depth = depth + 1
      super
    ensure
      @underway.constant_depth = depth
    end

    def expression_work(expression)
      depth = @underway.expression_work_depth || 0
      if depth >= STACK_SLICE
        @underway.expression_work_depth = 0
        return HostRegistry.on_new_stack { expression_work(expression) }
      end
      @underway.expression_work_depth = depth + 1
      super
    ensure
      @underway.expression_work_depth = depth
    end

    def pushdown_safe?(expression)
      depth = @underway.pushdown_depth || 0
      if depth >= STACK_SLICE
        @underway.pushdown_depth = 0
        return HostRegistry.on_new_stack { pushdown_safe?(expression) }
      end
      @underway.pushdown_depth = depth + 1
      super
    ensure
      @underway.pushdown_depth = depth
    end

    def non_trapping?(expression)
      depth = @underway.pushdown_depth || 0
      if depth >= STACK_SLICE
        @underway.pushdown_depth = 0
        return HostRegistry.on_new_stack { non_trapping?(expression) }
      end
      @underway.pushdown_depth = depth + 1
      super
    ensure
      @underway.pushdown_depth = depth
    end

    def reduce_intervals(expression, key, encoder)
      depth = @underway.interval_reduce_depth || 0
      if depth >= STACK_SLICE
        @underway.interval_reduce_depth = 0
        return HostRegistry.on_new_stack { reduce_intervals(expression, key, encoder) }
      end
      @underway.interval_reduce_depth = depth + 1
      super
    ensure
      @underway.interval_reduce_depth = depth
    end
  end
  Engine.prepend(DeepStack)
end
