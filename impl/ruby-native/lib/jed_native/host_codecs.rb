# frozen_string_literal: true

module JedNative
  # Named type codecs share the built-in readers, writers and canonical lanes.
  # The registration retains its identity for SQL resolution and storage.
  class HostType
    CODECS = {
      'date_io' => %w[int32 date], 'timestamp_io' => %w[int64 timestamp],
      'timestamptz_io' => %w[int64 timestamptz], 'time_io' => %w[int64 time],
      'float32_io' => %w[float32 f32], 'float64_io' => %w[float64 f64],
      'bytea_io' => %w[varbytes bytea], 'decimal_io' => %w[decimal decimal],
      'interval_io' => %w[interval interval], 'jsonb_io' => %w[jsonb jsonb]
    }.freeze
    attr_reader :codec, :typmod_input, :session_read, :text_modifiers

    def self.codec_options(codec)
      layout, type = CODECS.fetch(codec) { raise Error.new('22023', "unknown type codec #{codec}") }
      options = { layout: layout, codec: codec }
      case type
      when 'date', 'timestamp', 'timestamptz'
        options[:input] = lambda do |text|
          engine = HostRegistry.engine
          value = engine ? engine.cast_value(text, type) : Types.cast(text, type)
          Types.storage_value(type, value)
        end
        options[:output] = lambda do |v|
          value = Types.from_storage_value(type, v)
          engine = HostRegistry.engine
          type == 'timestamptz' && engine ? engine.render_timestamp(value) : value.to_s
        end
        if type == 'timestamptz'
          options[:session_read] = lambda do |text|
            !text.match?(/\A\s*[+-]?infinity\s*\z/i) &&
              !(text.match?(/[T ]\d{1,2}:\d{2}/) && text.match?(/(?:Z|UTC|[+-]\d{1,2}(?::?\d{2})?)\s*(?:BC|AD)?\s*\z/i))
          end
        end
      when 'time'
        options.merge!(input: ->(t) { TimeValue.parse(t).micros }, output: ->(v) { TimeValue.new(v).to_s },
                       stored_range: 0..TimeValue::DAY)
      else
        options.merge!(input: ->(t) { Types.cast(t, type) },
                       output: ->(v) { Types.format(type == 'bytea' ? Bytea.new(v) : v, type) })
      end
      if type == 'decimal'
        options[:typmod] = {
          in: lambda do |mods|
            raise Error.new('42601', 'a numeric type takes at most a precision and a scale') if mods.length > 2
            Types.check_decimal_typmod(mods[0], mods[1])
            TypeDirectory.pack_typmod(type, precision: mods[0], scale: mods[1])
          end,
          out: ->(m) { '(%d,%d)' % TypeDirectory.unpack_typmod(type, m).values_at(:precision, :scale) },
          apply: ->(v, m, _) { Types.coerce_decimal(v, *TypeDirectory.unpack_typmod(type, m).values_at(:precision, :scale)) }
        }
      elsif %w[timestamp timestamptz interval time].include?(type)
        options[:typmod] = {
          in: lambda do |mods|
            raise Error.new('42601', 'expected one precision') unless mods.length == 1
            raise Error.new('22023', 'negative precision') if mods.first.negative?
            [mods.first, 6].min
          end,
          out: ->(p) { "(#{p})" },
          apply: ->(v, p, _) { temporal_precision(type, v, p) }
        }
        # A string is read under the declared precision (interval.md §6.1).
        options[:typmod][:input] = ->(text, p) { temporal_precision(type, Types.cast(text, type), p) } if type == 'interval'
      end
      options
    end

    def self.temporal_precision(type, value, precision)
      return TimeValue.round(value, precision) if type == 'time'
      return value if type != 'interval' && [-(1 << 63), (1 << 63) - 1].include?(value)
      epoch = 946_684_800_000_000
      micros = type == 'interval' ? value.micros : value - epoch
      step = 10**(6 - precision)
      rounded = (micros.negative? ? -1 : 1) * ((micros.abs + step / 2) / step) * step
      return IntervalValue.new(value.months, value.days, rounded) if type == 'interval'
      TimeZoneData.finite(rounded + epoch)
    end

    def self.with_codec(name, component, codec, **options)
      attrs = codec_options(codec)
      raise Error.new('22023', 'codec already supplies a modifier') if attrs[:typmod] && options[:typmod]
      raise Error.new('22023', 'codec already supplies input and output') if (options.keys & %i[input output session_read layout]).any? || options.dig(:typmod, :input)
      new(name, component, **attrs.merge(options))
    end
  end
end
