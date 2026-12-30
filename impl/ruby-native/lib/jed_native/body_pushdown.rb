# frozen_string_literal: true

module JedNative
  module BodyPushdown
    def compile(node, columns)
      expression = super
      if node[:kind] == :column && node[:native_body_type]
        expression = expression.dup
        expression.type = node[:native_body_type]
        expression.extra = (expression.extra || {}).merge(native_body_type: node[:native_body_type])
      end
      expression
    end

    private

  end
  Engine.prepend(BodyPushdown)
end
