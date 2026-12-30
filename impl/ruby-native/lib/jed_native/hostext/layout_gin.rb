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
            component_id: component_of(name, %w[wordset wordset]), cross_core: true) do |left, right|
            next true if !left || !right
            a, b = words.call(left.body), words.call(right.body)
            symbol == '@>' ? (b - a).empty? : a.intersect?(b)
          end
          env = env.register_operator(symbol, name, 'wordset', 'wordset', commutator: symbol == '@>' ? nil : symbol)
        end
        # The query terms of a text[] operand: its elements that a set can hold.
        terms = ->(array) { array.compact.map(&:b).reject(&:empty?) }
        routine = lambda do |name, args, returns, &kernel|
          env = env.register_function(name: name, args: args, returns: returns, volatility: :immutable,
                                      component_id: component_of(name, args), cross_core: true, &kernel)
        end
        routine.call('wordset_any', %w[wordset text[]], 'boolean') { |set, array| words.call(set.body).intersect?(terms.call(array)) }
        routine.call('wordset_any_rev', %w[text[] wordset], 'boolean') { |array, set| words.call(set.body).intersect?(terms.call(array)) }
        env = env.register_operator('?|', 'wordset_any', 'wordset', 'text[]')
        env = env.register_operator('|?', 'wordset_any_rev', 'text[]', 'wordset', commutator: '?|')
        text = ->(word) { word.dup.force_encoding('UTF-8') }
        routine.call('wordset_words', %w[wordset], 'text[]') { |set| ArrayValue.new(words.call(set.body).map(&text), element_type: 'text') }
        env = env.register_prefix_operator('%%', 'wordset_words', 'wordset')
        routine.call('wordset_matrix', %w[wordset], 'text[]') do |set|
          list = words.call(set.body).map(&text)
          pairs = list.each_with_index.flat_map { |word, i| [word, list[i + 1]] }
          next ArrayValue.new([], element_type: 'text') if list.empty?
          ArrayValue.new(pairs, element_type: 'text', dimensions: [list.length, 2], lower_bounds: [0, -1])
        end
        env.register_gin_opclass('wordset', HostGinOpclass.new(name: 'wordset_ops',
          operators: operators.keys.map { |symbol| [symbol, 'wordset'] } + [['?|', 'text[]']], extract_value: words,
          extract_query: ->(symbol, value) { [symbol == '?|' ? terms.call(value) : words.call(value), symbol == '@>' ? :all : :any] }))
      end
    end
  end
end
