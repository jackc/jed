# frozen_string_literal: true

module JedNative
  module ViewSourceBindings
    private

    def statement(node, outer = [], targets = nil)
      return super unless node[:kind] == :view_source
      statement(node[:query], outer, targets) + node[:defaults].map do |name, value|
        { name: name, type: expression(value, []) }
      end
    end
  end
  ParameterBindings.prepend(ViewSourceBindings)

  module ViewMutationPlanning
    def explain_query(statement)
      inner = statement[:statement]
      if %i[insert update delete].include?(inner[:kind]) && plain_view?(inner[:table])
        rewrite_view_mutation(inner, inner[:kind]) do |rewritten|
          super(statement.merge(statement: rewritten))
        end
      else
        super
      end
    end
  end
  Engine.prepend(ViewMutationPlanning)
end
