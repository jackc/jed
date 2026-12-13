# frozen_string_literal: true

module JedNative
  module HostExt
    module Layouts
      module_function

      def register_wordset(env)
        env = env.register_type(HostType.new('wordset', COMPONENT_ID, layout: 'varbytes',
          input: ->(text) { text.b }, output: ->(body) { body.dup.force_encoding('UTF-8') }))
        words = ->(body) { body.b.split(',').reject(&:empty?) }
        operators = { '@>' => 'wordset_contains', '&&' => 'wordset_overlap',
                      '&#' => 'wordset_nullable_overlap', '&%' => 'wordset_volatile_overlap' }
        operators.each do |symbol, name|
          env = env.register_function(name: name, args: %w[wordset wordset], returns: 'boolean',
            volatility: symbol == '&%' ? :volatile : :immutable, strict: symbol != '&#',
            component_id: COMPONENT_ID, cross_core: true) do |left, right|
            next true if !left || !right
            a, b = words.call(left.body), words.call(right.body)
            symbol == '@>' ? (b - a).empty? : a.intersect?(b)
          end
          env = env.register_operator(symbol, name, 'wordset', 'wordset', commutator: symbol == '@>' ? nil : symbol)
        end
        env.register_gin_opclass('wordset', HostGinOpclass.new(name: 'wordset_ops',
          operators: operators.keys.map { |symbol| [symbol, 'wordset'] }, extract_value: words,
          extract_query: ->(symbol, value) { [words.call(value), symbol == '@>' ? :all : :any] }))
      end
    end
  end
end
