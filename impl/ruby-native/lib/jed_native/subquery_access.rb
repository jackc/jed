# frozen_string_literal: true

module JedNative
  module SubqueryAccess
    private

    def reduce_intervals(expression, key, encoder)
      return [[nil, nil]] if expression.kind == :query_membership && expression.extra[:native_unfolded] && interval_set_source?(expression) && same_key_expression?(key, expression.args.first)
      super
    end

    def interval_set_source?(expression)
      return super unless expression.kind == :query_membership
      return false unless super
      data = expression.extra
      left = expression.args.first
      label = left.instance_variable_get(:@native_collation)
      return false if !data[:quantified] && label && label.name != 'C'
      type = data[:element_type]
      !type || point_source_types?(left.type, type)
    end

    def expression_work(expression)
      work = super
      if !@underway.estimate_membership && expression.is_a?(Expression) && expression.kind == :query_membership && !expression.extra[:correlated] && expression.extra[:rows]
        work += expression.extra[:rows].length
      end
      work
    end

  end
  Engine.prepend(SubqueryAccess)
end
