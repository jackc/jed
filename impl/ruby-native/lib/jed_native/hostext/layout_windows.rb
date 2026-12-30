# frozen_string_literal: true

module JedNative
  module HostExt
    module Layouts
      module_function

      def register_windows(env)
        windows = {}
        add = lambda do |name, args = [], result = 'i64', **opts, &kernel|
          sig = HostWindowFunction.new(name, args: args, returns: result, component_id: component_of(name, args), **opts, &kernel)
          windows[name] = [sig].freeze
        end
        add.call('win_row_number') { |w| w.position + 1 }
        add.call('win_pos', [], 'text') { |w| "#{w.position}/#{w.size}" }
        add.call('win_rank', cost: 3) { |w| w.peer_group.first + 1 }
        add.call('win_dense_rank') do |w|
          w.state = w.state.to_i + 1 if w.position == w.peer_group.first
          w.state
        end
        add.call('win_lag', %w[anyelement i64], 'anyelement', names: %w[value offset], defaults: [1]) do |w|
          offset, = w.in_partition(1)
          w.in_partition(0, -offset)&.first if offset
        end
        add.call('win_tail', %w[anyelement], 'anyelement') { |w| w.in_partition(0, 0, :tail).first }
        add.call('frame_sum', %w[i64], cost: 2, frame_sensitive: true) do |w|
          sum = nil
          i = 0
          while (read = w.in_frame(0, i, :head))
            sum = Types.check_integer(sum.to_i + read.first) if read.first
            i += 1
          end
          sum
        end
        add.call('frame_last', %w[anyelement], 'anyelement', frame_sensitive: true) { |w| w.in_frame(0, 0, :tail)&.first }
        add.call('frame_bounds', [], 'text', frame_sensitive: true) { |w| w.frame_bounds.join('..') }
        add.call('frame_peek', [], 'text') { |w| w.frame_bounds.join('..') }
        add.call('bad_window', %w[i64], 'i32', frame_sensitive: true) do |w|
          case w.in_partition(0).first
          when 1 then 1 << 40
          when 2 then 'wrong type'
          when 3 then w.in_partition(1)
          when 4 then w.in_frame(0, 0, :current)
          when 5 then w.peers?(0, w.size)
          when 6
            raise Error.new('22012', 'division by zero') if w.position.positive?
            1
          when 7
            begin
              w.in_partition(1)
            rescue Error
              1
            end
          end
        end
        kernels = %w[win_row_number win_lag frame_sum].to_h do |name|
          ["#{COMPONENT_ID}.#{name.delete_prefix('win_')}", windows[name].first]
        end
        env.with(host: env.host.with(windows: env.host.windows.merge(windows), kernels: env.host.kernels.merge(kernels)))
      end
    end
  end
end
