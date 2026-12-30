# frozen_string_literal: true

module JedNative
  # The `time` time-of-day type (spec/design/time.md): microseconds since midnight,
  # 0 ..= 86_400_000_000. 24:00:00 is a distinct end-of-day value that orders last. Every wrap is a
  # floor modulo (Ruby's Integer#% on a positive divisor).
  class TimeValue
    include Comparable
    DAY = 86_400_000_000
    WS = " \t\n\r\f\v"
    attr_reader :micros

    def initialize(micros)
      @micros = micros
      freeze
    end

    def self.valid?(micros) = micros.is_a?(Integer) && micros.between?(0, DAY)

    # time.md §2: [date ' '] H:M[:S[.frac]] [offset] [' ' era], or allballs. 22007 malformed, 22008
    # a field out of range.
    def self.parse(input)
      return input if input.is_a?(self)

      s = strip_ws(input.to_s)
      low = s.tr('A-Z', 'a-z')
      return new(0) if low == 'allballs'

      bc = false
      body = s
      if low.end_with?(' bc')
        bc = true
        body = strip_ws(s[0...-3])
      elsif low.end_with?(' ad')
        body = strip_ws(s[0...-3])
      end
      cur = [0]
      j = 0
      j += 1 while j < body.length && digit?(body[j])
      if j.positive? && j < body.length && body[j] == '-'
        year = read_uint(body, cur)
        expect(body, cur, '-')
        month = read_uint(body, cur)
        expect(body, cur, '-')
        day = read_uint(body, cur)
        raise bad unless body[cur[0]] == ' '

        cur[0] += 1
        raise overflow('year out of range') unless year.between?(1, 999_999)
        raise overflow('month out of range') unless month.between?(1, 12)

        astro = bc ? 1 - year : year
        leap = (astro % 4).zero? && (!(astro % 100).zero? || (astro % 400).zero?)
        days = [31, leap ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31][month - 1]
        raise overflow('day out of range for month') unless day.between?(1, days)
      end
      hour = read_uint(body, cur)
      expect(body, cur, ':')
      minute = read_uint(body, cur)
      second = micro = 0
      if body[cur[0]] == ':'
        cur[0] += 1
        second = read_uint(body, cur)
        if body[cur[0]] == '.'
          cur[0] += 1
          micro = read_frac(body, cur)
        end
      end
      if cur[0] < body.length
        c = body[cur[0]]
        if c == 'Z' || c == 'z'
          cur[0] += 1
        elsif c == '+' || c == '-'
          cur[0] += 1
          oh = read_uint(body, cur)
          om = os = 0
          if body[cur[0]] == ':'
            cur[0] += 1
            om = read_uint(body, cur)
            if body[cur[0]] == ':'
              cur[0] += 1
              os = read_uint(body, cur)
            end
          end
          raise overflow('time zone offset out of range') if oh > 15 || om > 59 || os > 59
        else
          raise bad
        end
      end
      raise bad unless cur[0] == body.length

      is24 = hour == 24 && minute.zero? && second.zero? && micro.zero?
      raise overflow('date/time field value out of range') if hour > 23 && !is24
      raise overflow('date/time field value out of range') if minute > 59 || second > 59

      new(((hour * 60 + minute) * 60 + second) * 1_000_000 + micro)
    end

    def self.strip_ws(text)
      start = 0
      finish = text.length
      start += 1 while start < finish && WS.include?(text[start])
      finish -= 1 while finish > start && WS.include?(text[finish - 1])
      text[start...finish]
    end

    def self.digit?(char) = char && char >= '0' && char <= '9'
    def self.bad = Error.new('22007', 'invalid input syntax for type time')
    def self.overflow(message) = Error.new('22008', message)

    def self.read_uint(text, cur)
      start = cur[0]
      cur[0] += 1 while digit?(text[cur[0]])
      raise Error.new('22007', 'expected a number') if cur[0] == start

      value = text[start...cur[0]].to_i
      raise overflow('numeric field too large') if value > (1 << 63) - 1

      value
    end

    def self.expect(text, cur, char)
      raise Error.new('22007', "expected '#{char}'") unless text[cur[0]] == char

      cur[0] += 1
    end

    # 0–6 digits exact; 7+ round half away from zero on the 7th digit (may carry to 1_000_000).
    def self.read_frac(text, cur)
      start = cur[0]
      cur[0] += 1 while digit?(text[cur[0]])
      digits = text[start...cur[0]]
      raise Error.new('22007', "expected fractional digits after '.'") if digits.empty?

      value = digits[0, 6].ljust(6, '0').to_i
      value += 1 if digits.length > 6 && digits[6] >= '5'
      value
    end

    # time.md §4: half up from midnight; may reach 24:00:00.
    def self.round(micros, precision)
      return micros if precision.nil? || precision >= 6

      step = 10**(6 - precision)
      (micros + step / 2) / step * step
    end

    # time.md §8 make_time: hour 0..24, minute 0..59, sec rounded to µs in 0 ..= 60 s, total ≤ 24:00.
    def self.make(hour, minute, sec)
      err = Error.new('22008', 'time field value out of range')
      raise err unless hour.between?(0, 24) && minute.between?(0, 59)

      product = sec.to_f * 1_000_000
      raise err unless product.finite?

      sec_micros = product.round
      raise err unless sec_micros.between?(0, 60_000_000)

      total = (hour * 60 + minute) * 60 * 1_000_000 + sec_micros
      raise err if total > DAY

      new(total)
    end

    def to_s
      us = @micros % 1_000_000
      secs = @micros / 1_000_000
      text = format('%02d:%02d:%02d', secs / 3600, secs / 60 % 60, secs % 60)
      text << '.' << us.to_s.rjust(6, '0').sub(/0+\z/, '') unless us.zero?
      text
    end

    def inspect = "TimeValue(#{self})"
    def <=>(other) = other.is_a?(TimeValue) ? @micros <=> other.micros : nil
    def eql?(other) = other.is_a?(TimeValue) && @micros == other.micros
    def hash = [TimeValue, @micros].hash
  end

  module TimeTypes
    def infer(value)
      return 'time' if value.is_a?(TimeValue)

      super
    end

    def cast(value, type, source_type: nil)
      return nil if value.nil?

      target = normalize(type)
      if target == 'time' || target.start_with?('time(')
        return time_value(value)
      elsif value.is_a?(TimeValue)
        case base(target)
        when 'time' then return value
        when 'interval' then return IntervalValue.new(0, 0, value.micros)
        when 'text' then return value.to_s
        when 'bpchar' then return super(value.to_s, type, source_type: 'text')
        else raise Error.new('42804', "cannot cast time to #{target}") unless target.end_with?('[]')
        end
      end
      super
    end

    def time_value(value)
      case value
      when TimeValue then value
      when TimestampValue
        return nil if value.micros.is_a?(Float)

        TimeValue.new(value.micros % TimeValue::DAY)
      when IntervalValue then TimeValue.new(value.micros % TimeValue::DAY)
      when String then TimeValue.parse(value)
      else raise Error.new('42804', 'cannot cast this value to time')
      end
    end

    def storage_value(type, value, composites = {})
      return value.micros if value.is_a?(TimeValue) && base(type) == 'time'

      super
    end

    def from_storage_value(type, value, composites = {})
      if type == 'time' || (!value.nil? && !type.end_with?('[]') && base(type) == 'time')
        return nil if value.nil?
        return value if value.is_a?(TimeValue)
        raise Error.new('XX001', "stored time value #{value} is out of range") unless TimeValue.valid?(value)

        return TimeValue.new(value)
      end
      super
    end

    def binary(op, a, b, type: nil)
      if (a.is_a?(TimeValue) || b.is_a?(TimeValue)) && !a.nil? && !b.nil? && %w[+ - add sub].include?(op.to_s)
        return datetime_binary(op.to_s == 'add' ? '+' : op.to_s == 'sub' ? '-' : op.to_s, a, b)
      end
      super
    end

    def datetime_binary(op, a, b)
      if a.is_a?(TimeValue) || b.is_a?(TimeValue)
        day = TimeValue::DAY
        if a.is_a?(TimeValue) && b.is_a?(TimeValue) && op == '-'
          return IntervalValue.new(0, 0, a.micros - b.micros)
        elsif a.is_a?(TimeValue) && b.is_a?(IntervalValue) && %w[+ -].include?(op)
          span = b.micros % day
          return TimeValue.new((op == '+' ? a.micros + span : a.micros - span) % day)
        elsif a.is_a?(IntervalValue) && b.is_a?(TimeValue) && op == '+'
          return TimeValue.new((b.micros + a.micros % day) % day)
        elsif op == '+' && (a.is_a?(DateValue) || b.is_a?(DateValue))
          date, time = a.is_a?(DateValue) ? [a, b] : [b, a]
          return TimestampValue.new(date.days) if date.days.is_a?(Float)

          return TimestampValue.new(TimeZoneData.finite(date.days * day + time.micros))
        end
        raise Error.new('42804', 'incompatible time arithmetic operands')
      end
      super
    end
  end
  Types.singleton_class.prepend(TimeTypes)

  module TimeFunctions
    TIME_UNITS = %w[microseconds milliseconds second minute hour].freeze

    def return_type(name, arg_types)
      case name.to_s.downcase
      when 'make_time', 'localtime', 'localtimestamp' then return resolve_signature(name.to_s.downcase, arg_types)[1]
      end
      super
    end

    def call(name, args, context: nil, arg_types: nil)
      if %w[extract date_part].include?(name) && args[1].is_a?(TimeValue)
        return nil if args.any?(&:nil?)

        return time_part(args[0], args[1], float: name == 'date_part')
      elsif name == 'make_time'
        return nil if args.any?(&:nil?)

        return TimeValue.make(args[0], args[1], args[2])
      elsif %w[localtime localtimestamp].include?(name)
        raise Error.new('0A000', 'clock functions require an injected clock') unless context && context.respond_to?(:clock_value)

        value = context.clock_value('now')
        context.charge_checked
        local = context.resolve_timezone.instant_to_local(value.micros)
        return name == 'localtime' ? TimeValue.new(local % TimeValue::DAY) : TimestampValue.new(local)
      end
      super
    end

    # time.md §8: PostgreSQL's time_part_common.
    def time_part(unit_name, value, float: false)
      token = unit_name.tr('A-Z', 'a-z').byteslice(0, DateTimeUnits::TOKEN_MAX_LEN)
      entry = DateTimeUnits::DELTA[token] || DateTimeUnits::DATE[token]
      unit = if entry && entry[0] == 'units'
               unless TIME_UNITS.include?(entry[1])
                 raise Error.new('0A000', "unit \"#{unit_name}\" not supported for type time without time zone")
               end

               entry[1]
             elsif entry && entry[0] == 'reserv' && entry[1] == 'epoch'
               'epoch'
             else
               raise Error.new('22023', "unit \"#{unit_name}\" not recognized for type time without time zone")
             end
      t = value.micros
      result = case unit
               when 'microseconds' then t % 60_000_000
               when 'milliseconds' then Decimal.new(t % 60_000_000, 3)
               when 'second' then Decimal.new(t % 60_000_000, 6)
               when 'minute' then t / 60_000_000 % 60
               when 'hour' then t / 3_600_000_000
               when 'epoch' then Decimal.new(t, 6)
               end
      float ? result.to_f : Decimal.parse(result)
    end
  end
  Functions.singleton_class.prepend(TimeFunctions)
end
