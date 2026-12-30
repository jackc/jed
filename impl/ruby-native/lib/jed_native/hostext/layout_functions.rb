# frozen_string_literal: true

module JedNative
  module HostExt
    module Layouts
      module_function

      def register_context_functions(env)
        add = lambda do |name, args, result, **opts, &kernel|
          env = env.register_function(name: name, args: args, returns: result, volatility: :immutable,
                                      component_id: component_of(name, args), cross_core: true, **opts, &kernel)
        end
        add.call('ord_or_zero', %w[ord64], 'ord64', strict: false) { |v| v || HostValue.int('ord64', 0) }
        add.call('ctx_burn', %w[i64], 'i64', context: true) do |ctx, n|
          n.times { ctx.charge }
          n
        end
        add.call('ctx_reserve', %w[i64], 'i64', context: true) do |ctx, n|
          ctx.reserve(n)
          n
        end
        add.call('zone_offset', %w[timestamptz], 'i64', context: true, volatility: :stable) { |ctx, v| ctx.timezone_offset(v) }
        add.call('zone_offset_immutable', %w[timestamptz], 'i64', context: true) { |ctx, v| ctx.timezone_offset(v) }
        add.call('random_i64', [], 'i64', context: true, volatility: :volatile) { |ctx| ctx.random(8).unpack1('q>') }
        add.call('sized_len', %w[text], 'i64', size_cost: 1) { |s| s.bytesize }
        counter = SessionKey.new { [0] }
        add.call('ctx_session_count', [], 'i64', context: true, volatility: :volatile) { |ctx| counter.get(ctx).first[0] += 1 }
        add.call('ctx_session_immutable', [], 'i64', context: true) { |ctx| counter.get(ctx) && 0 }
        env
      end

      def register_kernel_aggregates(env)
        defs = [['ksum', %w[ord64], 'int64_sum'], ['kspread', %w[ord64], 'integer_var_pop'],
                ['kcount', [], 'star_count'], ['kcount', %w[any], 'any_count'],
                ['kmin', %w[anyelement], 'any_min'], ['kgather', %w[anyelement], 'any_array_agg'],
                ['kglue', %w[text text], 'text_string_agg'], ['count_rows', [], 'star_count']]
        aggregates = env.host.aggregates.dup
        defs.each do |name, args, kernel|
          facts = FunctionCatalog::KERNELS.fetch(kernel)
          builtin = facts['builtin'] == 'count_star' ? 'count' : facts['builtin']
          entry = AggregateDefinitions::KernelAggregate.new(name: name, args: args.freeze, builtin: builtin,
            result: facts.dig('result', 'types', 0) || facts.dig('result', 'polymorphic'), key: kernel).freeze
          aggregates[name] = (aggregates.fetch(name, []) + [entry]).freeze
        end
        env.with(host: env.host.with(aggregates: aggregates))
      end

      def register_widths(env)
        %w[wide16 wide32 wide64 twin16].each do |name|
          env = env.register_type(HostType.new(name, COMPONENT_ID, layout: "int#{name[-2..]}",
                                               input: method(:ord_input), output: method(:ord_output)))
        end
        [['wide16', 'wide32', 1], ['wide32', 'wide64', 1], ['wide16', 'wide64', 2],
         ['wide64', 'wide16', nil], ['twin16', 'i32', 10], ['twin16', 'i64', 10]].each do |src, dst, grade|
          name = "int#{src[-2..]}_to_int#{dst[-2..]}"
          env = env.register_kernel_cast(src, dst, name, grade ? :implicit : :assignment, cost: grade)
        end
        env
      end

      def scalar_overloads(add)
        %w[wide32 wide64].permutation.each do |a, b|
          add.call('widest', [a], 'text', ->(_) { a })
          add.call('rung', [a, b], 'text', ->(_, _) { "#{a},#{b}" })
        end
        add.call('lower', %w[icase], 'icase', ->(a) { HostValue.new('icase', icase_key(a.body)) })
        add.call('mod', %w[ord64 ord64], 'ord64', ->(a, b) { HostValue.int('ord64', Types.binary('%', a.int, b.int, type: 'i64')) })
        add.call('twice', %w[text], 'text', ->(s) { s * 2 })
        add.call('ord_negate', %w[ord64], 'ord64', ->(a) { HostValue.int('ord64', -a.int) })
        add.call('ord_magnitude', %w[ord64], 'ord64', ->(a) { HostValue.int('ord64', a.int.abs) })
        add.call('ord_from_sum', %w[i64 i64], 'ord64', ->(a, b) { HostValue.int('ord64', a + b) })
        add.call('ord_plus_restated', %w[ord64 ord64], 'ord64', ->(a, b) { HostValue.int('ord64', a.int + b.int) })
        add.call('i64_plus', %w[i64 i64], 'i64', ->(a, b) { Types.binary('+', a, b, type: 'i64') })
        add.call('shout', %w[text], 'text', ->(s) { Functions.call('upper', [s], context: HostRegistry.engine, arg_types: ['text']) })
        add.call('clip', %w[text], 'text', ->(s) { Functions.call('btrim', [s], context: HostRegistry.engine, arg_types: ['text']) })
        add.call('glue', %w[text text], 'text', lambda do |a, b|
          HostRegistry.engine.charge_checked(a.bytesize + b.bytesize)
          a + b
        end)
        %w[f32 f64].each { |type| add.call('magnitude', [type], type, ->(v) { v.abs }) }
      end
    end
  end
end
