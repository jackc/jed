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
end
