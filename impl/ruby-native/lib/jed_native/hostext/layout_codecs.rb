# frozen_string_literal: true

module JedNative
  module HostExt
    module Layouts
      module_function

      def read_seconds(text, unit = 1)
        raise input_error unless /\A-?[0-9]+\z/.match?(text)
        n = text.to_i * unit
        raise Error.new('22003', 'seconds out of range') unless n.between?(I64_MIN, I64_MAX)
        n
      end

      def stamp_input(text)
        engine = HostRegistry.engine
        return engine.clock_value('now').micros.div(1_000_000) if text == 'now'
        seconds = read_seconds(text.sub(/ (?:local|coll)\z/, ''))
        return seconds unless text.end_with?(' local')
        instant = seconds
        2.times { instant = seconds - engine.timezone_at(instant * 1_000_000).first }
        instant
      end

      def register_codecs(env)
        { 'isodate' => 'date_io', 'isots' => 'timestamp_io', 'isotstz' => 'timestamptz_io',
          'kelvin' => 'float32_io', 'money2' => 'decimal_io', 'lapse' => 'interval_io',
          'doc' => 'jsonb_io', 'tod' => 'time_io' }.each do |name, codec|
          env = env.register_type(HostType.with_codec(name, COMPONENT_ID, codec))
        end
        env = env.register_type(HostType.new('celsius', COMPONENT_ID, layout: 'float64',
          input: ->(text) { Types.cast(text.delete_suffix('C'), 'f64') }, output: ->(v) { "#{FloatFormat.render(v, 64)}C" }))
        apply_limit = lambda do |body, n, explicit|
          raise Error.new('22001', 'byte limit exceeded') if !explicit && body.bytesize > n
          body.byteslice(0, n)
        end
        env = env.register_type(HostType.with_codec('rawbytes', COMPONENT_ID, 'bytea_io',
          typmod: { in: ->(m) { one_modifier(m, 1, 1000, 'invalid length') }, out: method(:paren_typmod_out), apply: apply_limit }))
        shape = lambda do |mods|
          raise Error.new('42601', 'invalid number of type modifiers for type shape') unless [1, 2, 4].include?(mods.length)
          valid = [%w[point -12], %w[point -9223372036854775808], %w[point -12 Case axis], %w[123], %w[1 Case]]
          raise Error.new('22023', 'invalid shape') unless valid.include?(mods)
          2
        end
        env = env.register_type(HostType.with_codec('shape', COMPONENT_ID, 'bytea_io',
          typmod: { text: true, in: shape, out: ->(_) { '(point,-12)' }, apply: apply_limit }))
        # widths folds a list of signed adjustments into one character limit.
        widths = lambda do |mods|
          raise input_error unless mods.all? { |n| n.between?(-1000, 1000) } && mods.sum.between?(1, 1000)
          mods.sum
        end
        env = env.register_type(HostType.new('widths', COMPONENT_ID, input: method(:text_input), output: method(:text_output),
          typmod: { in: widths, out: method(:paren_typmod_out), apply: method(:bounded_apply) }))
        env = env.register_type(HostType.new('ticks', COMPONENT_ID, layout: 'int64',
          input: method(:read_seconds), output: ->(n) { "#{n}s" },
          typmod: { in: ->(m) { one_modifier(m, 1, 86_400, 'unit for type ticks must be between 1 and 86400') },
                    out: method(:paren_typmod_out), apply: method(:step64_apply), input: method(:read_seconds) }))
        env.register_type(HostType.new('zstamp', COMPONENT_ID, layout: 'int64',
          input: method(:stamp_input), output: ->(n) { "@#{n}" },
          session_read: ->(text) { text == 'now' || text.end_with?(' local', ' coll') }))
      end
    end
  end
end
