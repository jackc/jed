# frozen_string_literal: true

module JedNative
  module HostExt
    module Layouts
      module_function

      def register_band_gist(env)
        add = lambda do |name, args, result = 'boolean', **opts, &kernel|
          env = env.register_function(name: name, args: args, returns: result, component_id: component_of(name, args),
            cross_core: true, volatility: opts.delete(:volatility) || :immutable, **opts, &kernel)
        end
        env = env.register_kernel_function('band_lt', %w[band64 band64], 'boolean', 'integer_lt', component_id: component_of('band_lt', %w[band64 band64]))
        add.call('band_or_null', %w[band64 i64], strict: false) { |v, q| !v || !q || v.int.div(10) == q }
        add.call('band_volatile', %w[i64 band64], volatility: :volatile) { |q, v| v.int.div(10) == q }
        bands = ->(q) { q.is_a?(Array) ? q.compact : [q] }
        add.call('band_has', %w[band64 i64[]]) { |v, q| bands.call(q).include?(v.int.div(10)) }
        env = env.register_operator('~=', 'band_has', 'band64', 'i64[]')
        distance = ->(a, b) { (a.int.to_f - b.int.to_f).abs }
        add.call('band_near', %w[band64 band64 f64], traps: false) { |a, b, r| distance.call(a, b) <= r }
        add.call('band_distance', %w[band64 band64], 'f64', traps: false, &distance)
        add.call('band_nullable_distance', %w[band64 band64], 'f64', traps: false) { |a, b| distance.call(a, b) unless a.int.zero? || b.int.zero? }
        env = env.register_operator('~#', 'band_or_null', 'band64', 'i64')
        env = env.register_operator('~%', 'band_volatile', 'i64', 'band64', commutator: '~=')
        env = env.register_operator('<^>', 'band_distance', 'band64', 'band64', commutator: '<^>')
        env = env.register_operator('<#>', 'band_nullable_distance', 'band64', 'band64', commutator: '<#>')
        # Bounds consist of the two sortable int64 keys. Query values stay on their SQL lanes.
        endpoints = ->(raw) { raw.unpack('Q>Q>').map { |x| x - (1 << 63) } }
        consistent = lambda do |bound, symbol, query|
          low, high = endpoints.call(bound)
          case symbol
          when '=' then query.int.between?(low, high)
          when 'band_lt' then low < query.int
          when 'band_near'
            q, radius = query
            low.to_f - q.int.to_f <= radius + 1 && q.int.to_f - high.to_f <= radius + 1
          else bands.call(query).any? { |q| q.between?(low.div(10), high.div(10)) }
          end
        end
        distance_lower = lambda do |bound, probe|
          low, high = endpoints.call(bound)
          [low.to_f - probe.int.to_f, probe.int.to_f - high.to_f, 0.0].max
        end
        ops = %w[~= ~ ~~ ~#].map { |symbol| [symbol, 'i64'] } + [['~=', 'i64[]'], ['=', 'band64']]
        env = env.register_gist_opclass('band64', HostGistOpclass.new(name: 'band_ops', operators: ops,
          leaf_key: ->(key) { key * 2 }, consistent: consistent, canonical_union: true,
          predicates: { 'band_near' => [0, 1], 'band_lt' => [0] }, ordering: { '<^>' => distance_lower, '<#>' => distance_lower },
          union: ->(a, b) { [a[0, 8], b[0, 8]].min + [a[8, 8], b[8, 8]].max }))
        env.register_named_gist_opclass('band64', HostGistOpclass.new(name: 'band_eq_ops', operators: [['=', 'band64']],
          leaf_key: ->(key) { "\x01".b + key }, union: ->(_, _) { "\x00".b },
          ordering: { '<^>' => nil },
          consistent: ->(bound, _, q) { bound.getbyte(0).zero? || bound[1, 8].unpack1('Q>') - (1 << 63) == q.int }))
      end
    end
  end
end
