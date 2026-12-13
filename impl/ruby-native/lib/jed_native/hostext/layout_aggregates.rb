# frozen_string_literal: true

module JedNative
  module HostExt
    module Layouts
      module_function

      def register_transition_aggregates(env)
        entries = env.host.aggregates.dup
        add = lambda do |name, args, state, result = state, direct: nil, initial: nil, strict: true,
                         retains: false, final: nil, moving: nil, collation: nil, &step|
          kernel = lambda do |block, cost, output|
            HostFunction.new(name, args: [], returns: output, registration: block, component_id: COMPONENT_ID,
                             strict: strict, cost: cost, volatility: :immutable, &block)
          end
          agg = TransitionAggregate.new(name: name, args: args, state: state, result: result,
            definition: { direct: direct, flags: 0, collation: collation }, initial: initial, retains: retains,
            step: kernel.call(step, 1, state), final: final && kernel.call(final, 0, result))
          if moving
            impl = agg.dup
            impl.step = kernel.call(moving.first, 1, state)
            impl.inverse = kernel.call(moving.last, 1, state)
            agg.moving = impl.freeze
          end
          entries[name] = [agg.freeze].freeze
        end
        plus = ->(a, b) { Types.check_integer(a + b) }
        minus = ->(a, b) { Types.check_integer(a - b) }
        add.call('win_sum', ['i64'], 'i64', moving: [plus, ->(a, b) { minus.call(a, b) unless b == 3 }], &plus)
        add.call('null_moving', ['i64'], 'i64', moving: [->(a, b) { plus.call(a, b) unless b.negative? }, minus], &plus)
        add.call('nn_count', ['i64'], 'i64', initial: 0, strict: false) { |a, _| a + 1 }
        add.call('collect', ['anycompatible'], 'anycompatiblearray', strict: false, retains: true) do |a, b|
          ArrayValue.new(a.to_a + [b], element_type: Types.infer(b))
        end
        add.call('coll_of', ['text'], 'text', collation: :stable) { |a, _| a }
        add.call('coll_of_imm', ['text'], 'text', collation: :immutable) { |a, _| a }
        add.call('sorted_first', ['anyelement'], 'anyelement', direct: 0) { |a, _| a }
        collect = ->(state, value) { state + [value] }
        percentile = lambda do |state, fraction|
          raise Error.new('22003', 'fraction outside [0,1]') unless fraction.between?(0, 1)
          state[[(fraction * state.size).ceil, 1].max - 1]
        end
        add.call('pct_disc', %w[f64 i64], 'i64[]', 'i64', direct: 1, initial: [], retains: true, final: percentile, &collect)
        add.call('ordered_join', %w[text text], 'text[]', 'text', direct: 1, initial: [], retains: true,
                 final: ->(state, delim) { state.join(delim) unless state.empty? }, &collect)
        add.call('hypo_rank', %w[i64 i64], 'i64[]', 'i64', direct: 1, initial: [], retains: true,
                 final: ->(state, x) { 1 + state.count { |n| n < x } }, &collect)
        add.call('key_pairs', %w[i64 text], 'text', direct: 0, initial: '', strict: false) do |state, x, s|
          "#{state}#{',' unless state.empty?}#{x || 'NULL'}:#{s || 'NULL'}"
        end
        env.with(host: env.host.with(aggregates: entries))
      end
    end
  end
end
