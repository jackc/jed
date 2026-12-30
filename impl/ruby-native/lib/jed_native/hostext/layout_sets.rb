# frozen_string_literal: true

module JedNative
  module HostExt
    module Layouts
      module_function

      def register_sets(env)
        add = lambda do |name, args, result = '', **opts, &kernel|
          env = env.register_set(name, args: args, returns: result, component_id: component_of(name, args), **opts, &kernel)
        end
        series = proc { |args, &emit| args.first.upto(args.last) { |n| emit.call([n]) } }
        pairs = proc { |args, &emit| 1.upto(args.first) { |n| emit.call([n, "##{n}"]) } }
        fields = [%w[n i64], %w[label text]]
        add.call('series', %w[i64 i64], 'i64', cost: 2, &series)
        add.call('pairs', %w[i64], columns: fields, rows: 5, &pairs)
        add.call('squares', %w[i32], columns: [%w[sq i64]]) do |args, &emit|
          1.upto(args.first) { |i| emit.call([i * i]) }
        end
        add.call('rows_of', %w[i64], 'record') do |args, columns, &emit|
          1.upto(args.first) do |i|
            emit.call(columns.each_with_index.map do |column, j|
              case column[:type]
              when 'i16', 'i32', 'i64' then i * 10 + j
              when 'text' then "r#{i}c#{j}"
              when 'boolean' then i.even?
              end
            end)
          end
        end
        add.call('nullable_series', %w[i64], 'text', strict: false) do |args, &emit|
          args.first ? 1.upto(args.first) { |i| emit.call(["v#{i}"]) } : emit.call(['null'])
        end
        add.call('repeat_elem', %w[anyelement i64], 'anyelement') do |args, &emit|
          args.last.times { emit.call([args.first]) }
        end
        checked = lambda do |separator|
          raise Error.new('22023', 'split_on: the separator is empty') if separator.empty?
          separator
        end
        prepare = lambda do |ctx|
          separator, constant = ctx.constant(1)
          next unless constant && separator
          ctx.charge(5)
          checked.call(separator)
        end
        add.call('split_on', %w[text text], 'text', prepare: prepare) do |args, _, separator, &emit|
          text = args.first
          separator ||= checked.call(args.last)
          start = 0
          while (pos = text.index(separator, start))
            emit.call([text[start...pos]])
            start = pos + separator.size
          end
          emit.call([text[start..]])
        end
        add.call('bad_rows', %w[i64], 'i32') do |args, &emit|
          case args.first
          when 1 then emit.call([1, 2])
          when 2 then emit.call([1 << 40])
          when 3 then emit.call(['text'])
          when 4
            emit.call([1])
            raise Error.new('22012', 'division by zero')
          end
        end
        kernels = {
          "#{COMPONENT_ID}.series" => HostSetFunction.new('series', args: %w[i64 i64], returns: 'i64',
                                                           cost: 2, rows: 10, component_id: COMPONENT_ID, &series),
          "#{COMPONENT_ID}.pairs" => HostSetFunction.new('pairs', args: %w[i64], returns: '',
                                                          columns: fields, component_id: COMPONENT_ID, &pairs),
          "#{COMPONENT_ID}.rows_of" => env.host.sets['rows_of'].first
        }
        env.with(host: env.host.with(kernels: env.host.kernels.merge(kernels)))
      end
    end
  end
end
