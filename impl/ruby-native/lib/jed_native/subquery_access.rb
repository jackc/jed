# frozen_string_literal: true

module JedNative
  module SubqueryAccess
    private

    # Whether the members of `IN` or `= ANY` over a subquery can be points of a key.
    def interval_set_source?(expression)
      type = expression.extra[:element_type]
      !type || point_source_types?(expression.args.first.type, type)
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
