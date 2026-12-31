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

    def metadata_expression?(node)
      case node
      when Array then node.all? { |child| metadata_expression?(child) }
      when Hash
        !%i[subquery exists array_query].include?(node[:kind]) && !node[:query] && node.each_value.all? { |child| metadata_expression?(child) }
      else true
      end
    end

    # A GiST key column bounded by `=` (the scalar opclass) rather than by matching (range_ops, a host opclass).
    def gist_equality_class?(type) = !Types::RANGES.key?(type)
  end
  Engine.prepend(AccessPlanning)
end
