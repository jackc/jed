# frozen_string_literal: true

module JedNative
  module HostExt
    module Layouts
      module_function

      def register_transition_aggregates(env)
        add = lambda do |name, args, state, result = state, **options, &step|
          env = env.register_aggregate(HostAggregate.new(name: name, args: args, state: state, result: result, step: step,
                                                         component_id: component_of(name, args), **options))
        end
        plus = ->(state, (value)) { Types.check_integer(state + value) }
        minus = ->(state, (value)) { Types.check_integer(state - value) }
        add.call('count_rows', [], 'i64', initial: 0,
                 moving: { state: 'i64', initial: 0, step: ->(count, _) { count + 1 }, inverse: ->(count, _) { count - 1 } }) { |count, _| count + 1 }
        add.call('win_sum', ['i64'], 'i64',
                 moving: { state: 'i64', step: plus, inverse: ->(state, (value)) { minus.call(state, [value]) unless value == 3 } }, &plus)
        add.call('null_moving', ['i64'], 'i64',
                 moving: { state: 'i64', step: ->(state, (value)) { plus.call(state, [value]) unless value.negative? }, inverse: minus }, &plus)
        add.call('nn_count', ['i64'], 'i64', initial: 0, strict: false) { |count, _| count + 1 }
        add.call('collect', ['anycompatible'], 'anycompatiblearray', strict: false, keeps_inputs: true) do |state, (value)|
          ArrayValue.new(state.to_a + [value], element_type: state&.element_type || value && Types.infer(value))
        end
        keep = ->(_ctx, state, _) { state }
        collation = ->(ctx, _state) { ctx.collation }
        add.call('coll_of', ['text'], 'text', context: true, volatility: :stable, final: collation, &keep)
        add.call('coll_of_imm', ['text'], 'text', context: true, final: collation, &keep)
        add.call('sorted_first', ['anyelement'], 'anyelement', direct: 0) { |state, _| state }
        collect = ->(state, (value)) { state + [value] }
        percentile = lambda do |state, fraction|
          raise Error.new('22003', 'fraction outside [0,1]') unless fraction.between?(0, 1)
          state[[(fraction * state.size).ceil, 1].max - 1]
        end
        add.call('pct_disc', %w[f64 i64], 'i64[]', 'i64', direct: 1, initial: [], keeps_inputs: true, final: percentile, &collect)
        add.call('ordered_join', %w[text text], 'text[]', 'text', direct: 1, initial: [], keeps_inputs: true,
                 final: ->(state, delimiter) { state.join(delimiter) unless state.empty? }, &collect)
        add.call('hypo_rank', %w[i64 i64], 'i64[]', 'i64', direct: 1, initial: [], keeps_inputs: true,
                 final: ->(state, value) { 1 + state.count { |item| item < value } }, &collect)
        add.call('key_pairs', %w[i64 text], 'text', direct: 0, initial: '', strict: false) do |state, (number, text)|
          "#{state}#{',' unless state.empty?}#{number || 'NULL'}:#{text || 'NULL'}"
        end
        env
      end
    end
  end
end
