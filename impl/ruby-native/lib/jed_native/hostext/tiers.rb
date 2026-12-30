# frozen_string_literal: true

module JedNative
  module HostExt
    # Two components whose overloads tie or shadow each other (host-types.md §11.2).
    module Tiers
      COMPONENTS = {
        'early' => { 'tier_pick' => [%w[i64]], 'tier_exact' => [%w[i64]], 'tier_amb' => [%w[i32], %w[i64]],
                     'tier_tie' => [%w[i32 i64]], 'tier_lr' => [%w[i32 i64]] },
        'late' => { 'tier_pick' => [%w[text]], 'tier_exact' => [%w[i32]], 'tier_amb' => [%w[text]],
                    'tier_tie' => [%w[i64 i32]], 'tier_rl' => [%w[i64 i32]] }
      }.freeze

      module_function

      def register(env)
        COMPONENTS.reduce(env) do |outer, (label, signatures)|
          outer.component("jed.example/tiers-#{label}") { |scoped| register_component(scoped, label, signatures) }
        end
      end

      def register_component(env, label, signatures)
        signatures.each do |name, overloads|
          overloads.each do |args|
            env = env.register_function(name: name, args: args, returns: 'text', strict: false, volatility: :immutable,
                                        cross_core: true) { |*| "#{label} #{args.join(',')}" }
          end
        end
        name = label == 'early' ? 'tier_lr' : 'tier_rl'
        env.register_operator('<~>', name, *signatures.fetch(name).first)
      end
    end
  end
end
