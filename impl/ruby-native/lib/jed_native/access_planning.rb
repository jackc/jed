# frozen_string_literal: true

module JedNative
  # What the planner asks of the engine about the sources of an access path.
  module AccessPlanning
    private

    def plan_constant(expression)
      return :unknown unless expression
      if expression.kind == :array
        values = expression.args.map { |argument| plan_constant(argument) }
        return values.include?(:unknown) ? :unknown : values
      end
      super
    end

    def or_disjuncts(expression)
      result, stack = [], [expression]
      until stack.empty?
        node = stack.pop
        if node.kind == :binary && node.value == 'or'
          stack.push(node.args[1], node.args[0])
        else
          result << node
        end
      end
      result
    end

    def metadata_expression?(node)
      case node
      when Array then node.all? { |child| metadata_expression?(child) }
      when Hash
        !%i[subquery exists array_query].include?(node[:kind]) && !node[:query] && node.each_value.all? { |child| metadata_expression?(child) }
      else true
      end
    end

    # The key intervals of a primary-key set whose sources are known, unmetered, or nil.
    def pk_plan_intervals(stored, access)
      saved = [@cost, @session_cost.total]
      tuple_scan_intervals(stored, access)
    rescue Error, StandardError
      nil
    ensure
      @cost, @session_cost.total = saved
    end

    # A GiST key column bounded by `=` (the scalar opclass) rather than by matching (range_ops, a host opclass).
    def gist_equality_class?(type) = !Types::RANGES.key?(type)
  end
  Engine.prepend(AccessPlanning)
end
