# frozen_string_literal: true

require_relative 'float_format'
require_relative 'interval_parse'

module JedNative
  # Exact decimal: the coefficient uses Ruby's built-in integer representation.
  # Scale belongs to the value, so equal numbers can retain distinct displays.
  class Decimal < Numeric
    include Comparable
    attr_reader :coefficient, :scale
    MAX_SCALE = 16_383
    MAX_DIGITS = 131_072
    # A coefficient of this many bits always has fewer than MAX_DIGITS digits.
    SAFE_BITS = 435_000
    POWERS = Array.new(64) { |exponent| 10**exponent }.freeze
    # The digits of the smallest number of each bit length; the next power of ten decides the rest.
    DIGITS = Array.new(201) { |bits| bits.zero? ? 1 : (1 << bits - 1).to_s.length }.freeze

    def self.power(exponent) = POWERS[exponent] || 10**exponent

    # How many decimal digits an integer has.
    def self.digits(number)
      number = -number if number < 0
      count = DIGITS[number.bit_length]
      return number.to_s.length unless count && count < 64
      number >= POWERS[count] ? count + 1 : count
    end

    def initialize(coefficient, scale = 0, check: true)
      @coefficient, @scale = coefficient, scale
      if scale < 0
        @coefficient *= 10**-scale
        @scale = 0
      end
      if check && (@scale > MAX_SCALE || @coefficient.bit_length > SAFE_BITS && Decimal.digits(@coefficient) - @scale > MAX_DIGITS)
        Types.out_of_range('decimal')
      end
      freeze
    end

    # The exact decimal of a finite float (float.md §6). Its denominator is a power of two, so an odd
    # numerator times that power of five has no trailing zero to trim.
    def self.from_float(value)
      ratio = value.to_r
      scale = ratio.denominator.bit_length - 1
      new(ratio.numerator * 5**scale, scale)
    end

    def self.parse(value)
      return value if value.is_a?(self)
      return new(value) if value.is_a?(Integer)
      return from_float(value) if value.is_a?(Float)
      plain = parse_plain(value)
      return plain if plain
      text = value.to_s.strip
      return new(Types.parse_integer_text(text)) if /\A[+-]?0[xXoObB]/.match?(text)
      text = text.gsub(/(?<=\d)_(?=\d)/, '')
      match = /\A\s*([+-]?)(?:(\d+)(?:\.(\d*))?|\.(\d+))(?:[eE]([+-]?\d+))?\s*\z/.match(text)
      raise Error.new('22P02', 'invalid input syntax for decimal') unless match
      fraction = match[3] || match[4] || ''
      digits = (match[2] || '0') + fraction
      exponent = (match[5] || '0').to_i
      Types.out_of_range('decimal') if exponent.abs > MAX_DIGITS + MAX_SCALE
      coefficient = digits.to_i
      coefficient = -coefficient if match[1] == '-'
      new(coefficient, fraction.length - exponent)
    end

    # The value of digits, perhaps with a decimal point between them and a minus sign, nil for other text.
    def self.parse_plain(text)
      return unless text.instance_of?(String) && text.match?(/\A-?\d+(?:\.\d+)?\z/)
      point = text.index('.')
      point ? new(text.delete('.').to_i, text.length - point - 1) : new(text.to_i)
    end

    def to_s
      sign = @coefficient.negative? ? '-' : ''
      digits = @coefficient.abs.to_s
      return sign + digits if @scale.zero?
      digits = digits.rjust(@scale + 1, '0')
      "#{sign}#{digits[0...-@scale]}.#{digits[-@scale..]}"
    end
    def inspect = "Decimal(#{to_s})"
    def to_r = Rational(@coefficient, 10**@scale)
    def to_f = to_s.to_f
    def to_i = @coefficient.negative? ? -(-@coefficient / 10**@scale) : @coefficient / 10**@scale
    def zero? = @coefficient.zero?
    def negative? = @coefficient.negative?
    def positive? = @coefficient.positive?
    def abs = negative? ? self.class.new(-@coefficient, @scale) : self
    def -@ = self.class.new(-@coefficient, @scale)
    def +@ = self
    def coerce(other) = [self.class.parse(other), self]
    def <=>(other)
      return nil unless other.is_a?(Decimal) || other.is_a?(Integer)
      other = Decimal.new(other) if other.is_a?(Integer)
      gap = @scale - other.scale
      return @coefficient <=> other.coefficient if gap.zero?
      gap.positive? ? @coefficient <=> other.coefficient * Decimal.power(gap) : @coefficient * Decimal.power(-gap) <=> other.coefficient
    end
    def +(other)
      other = Decimal.parse(other)
      gap = @scale - other.scale
      return Decimal.new(@coefficient + other.coefficient, @scale) if gap.zero?
      return Decimal.new(@coefficient + other.coefficient * Decimal.power(gap), @scale) if gap.positive?
      Decimal.new(@coefficient * Decimal.power(-gap) + other.coefficient, other.scale)
    end
    # A running SUM may pass the result range and come back (cost.md §3
    # "Aggregate folds"), so only #in_range tests it.
    def accumulate(other)
      gap = @scale - other.scale
      return Decimal.new(@coefficient + other.coefficient, @scale, check: false) if gap.zero?
      return Decimal.new(@coefficient + other.coefficient * Decimal.power(gap), @scale, check: false) if gap.positive?
      Decimal.new(@coefficient * Decimal.power(-gap) + other.coefficient, other.scale, check: false)
    end
    def in_range = self.class.new(@coefficient, @scale)
    # The product at its full scale and any size.
    def multiply_exact(other) = self.class.new(@coefficient * other.coefficient, @scale + other.scale, check: false)
    def -(other) = self + -self.class.parse(other)
    def *(other)
      other = self.class.parse(other)
      value = multiply_exact(other)
      value.scale > MAX_SCALE ? value.round(MAX_SCALE) : value.in_range
    end
    def division_scale(other)
      a_weight, a_first = leading_group
      b_weight, b_first = other.leading_group
      scale = 16 - 4 * (a_weight - b_weight - (a_first <= b_first ? 1 : 0))
      scale = @scale if scale < @scale
      scale = other.scale if scale < other.scale
      scale > 1000 ? 1000 : scale
    end
    def leading_group
      coefficient = @coefficient
      return [0, 0] if coefficient == 0
      coefficient = -coefficient if coefficient < 0
      Decimal.first_group(coefficient, Decimal.digits(coefficient), @scale)
    end
    def /(other)
      other = self.class.parse(other)
      divide(other, division_scale(other))
    end
    def divide(other, scale, check: true)
      other = self.class.parse(other)
      raise Error.new('22012', 'division by zero') if other.zero?
      shift = scale + other.scale - @scale
      numerator, denominator = @coefficient, other.coefficient
      negative = (numerator < 0) != (denominator < 0)
      numerator = -numerator if numerator < 0
      denominator = -denominator if denominator < 0
      shift >= 0 ? numerator *= Decimal.power(shift) : denominator *= Decimal.power(-shift)
      # Twice the quotient and one more, halved, rounds half away from zero.
      quotient = (2 * numerator + denominator) / (2 * denominator)
      self.class.new(negative ? -quotient : quotient, scale, check: check)
    end
    # The quotient of two decimals given by their coefficients and scales, as `/` gives it, and the products of
    # digit groups that `ScalarWork.division_units` counts for it.
    def self.quotient(left, left_scale, right, right_scale)
      negative = (left < 0) != (right < 0)
      left = -left if left < 0
      right = -right if right < 0
      left_digits, right_digits = left == 0 ? 0 : digits(left), digits(right)
      left_weight, left_first = left == 0 ? [0, 0] : first_group(left, left_digits, left_scale)
      right_weight, right_first = first_group(right, right_digits, right_scale)
      scale = 16 - 4 * (left_weight - right_weight - (left_first <= right_first ? 1 : 0))
      scale = left_scale if scale < left_scale
      scale = right_scale if scale < right_scale
      scale = 1000 if scale > 1000
      shift = scale + right_scale - left_scale
      if shift >= 0
        left *= power(shift)
        left_digits += shift
      else
        right *= power(-shift)
        right_digits -= shift
      end
      units = (left_digits > 4 ? (left_digits + 3) / 4 : 1) * (right_digits > 4 ? (right_digits + 3) / 4 : 1)
      # Twice the quotient and one more, halved, rounds half away from zero.
      quotient = (2 * left + right) / (2 * right)
      [new(negative ? -quotient : quotient, scale), units]
    end

    # The weight and the value of the first base-10000 digit of a coefficient that is not zero.
    def self.first_group(coefficient, digits, scale)
      weight = (digits - 1 - scale) / 4
      shift = 4 * weight + scale
      [weight, shift < 0 ? coefficient * power(-shift) : coefficient / power(shift)]
    end

    # The whole quotient, truncated toward zero.
    def quotient(other)
      raise Error.new('22012', 'division by zero') if other.zero?
      whole = (@coefficient.abs * 10**other.scale) / (other.coefficient.abs * 10**@scale)
      self.class.new(negative? == other.negative? ? whole : -whole)
    end
    def %(other)
      other = self.class.parse(other)
      raise Error.new('22012', 'division by zero') if other.zero?
      s = [@scale, other.scale].max
      a = @coefficient * 10**(s - @scale)
      b = other.coefficient * 10**(s - other.scale)
      self.class.new(a.remainder(b), s)
    end
    def round(scale = 0)
      scale = [[scale, MAX_SCALE].min, -MAX_DIGITS].max
      shift = @scale - scale
      return self.class.new(@coefficient * 10**-shift, scale) if shift <= 0
      divisor = 10**shift
      q, r = @coefficient.abs.divmod(divisor)
      q += 1 if 2 * r >= divisor
      self.class.new(negative? ? -q : q, scale)
    end
    def trunc(scale = 0)
      scale = [[scale, MAX_SCALE].min, -MAX_DIGITS].max
      shift = @scale - scale
      return self.class.new(@coefficient * 10**-shift, scale) if shift <= 0
      q = @coefficient.abs / 10**shift
      self.class.new(negative? ? -q : q, scale)
    end
    def floor = self.class.new(@coefficient.div(10**@scale))
    def ceil = self.class.new(-(-@coefficient).div(10**@scale))
    def trim_scale
      n, s = @coefficient, @scale
      while s.positive? && (n % 10).zero?
        n /= 10
        s -= 1
      end
      self.class.new(n, s)
    end
    def eql?(other) = other.is_a?(Decimal) && self == other
    def hash = to_r.hash
  end

  class Bytea < String; end
  class UUID < String; end

  # Proleptic Gregorian dates, with days counted from the Unix civil epoch.
  # The algorithms use only integer arithmetic, including dates before 1 AD.
  # The shared text form of a date, a timestamp and a timestamptz (timestamp.md
  # §3): a date, an optional time, an optional offset and a trailing era.
  class DatetimeText
    FORM = /\A\s*(\d+)-(\d+)-(\d+)(?:[ T](\d+):(\d+)(?::(\d+)(\.\d+)?)?)?(?:(Z)|([+-])(\d+)(?::(\d+)(?::(\d+))?)?)?(?:\s+(BC|AD))?\s*\z/i
    # The text up to its offset, which is checked as it is read: before anything that follows it.
    OFFSET = /\A\s*\d+-\d+-\d++(?:[ T]\d+:\d++(?::\d++(?:\.\d++)?)?)?[+-](\d++)(?::(\d++)(?::(\d++)|(?!:))|(?!:))/i
    attr_reader :date, :time_micros, :offset

    # offset is the seconds east of UTC the text names, or nil when it names none.
    def initialize(text, type)
      m = FORM.match(text)
      unless m
        read = OFFSET.match(text)
        offset_seconds(read[1], read[2], read[3]) if read
        raise Error.new('22008', 'year out of range') if text[/\A\s*(\d+)/, 1].to_i >= 2**63
        raise Error.new('22007', "invalid input syntax for type #{type}")
      end
      year = m[1].to_i
      raise Error.new('22008', 'year out of range') if year.zero? || year > 999_999 && type != 'date'
      @date = DateValue.from_parts(m[13]&.casecmp?('BC') ? 1 - year : year, m[2].to_i, m[3].to_i)
      hour, minute, second = m[4].to_i, m[5].to_i, m[6].to_i
      fraction = m[7] ? Decimal.parse(m[7]) : nil
      if hour > 24 || minute > 59 || second > 59 || hour == 24 && (minute != 0 || second != 0 || fraction && !fraction.round(6).zero?)
        raise Error.new('22008', "#{type} time field out of range")
      end
      @time_micros = (hour * 3600 + minute * 60 + second) * 1_000_000 + (fraction ? fraction.round(6).coefficient : 0)
      if m[8]
        @offset = 0
      elsif m[9]
        @offset = offset_seconds(m[10], m[11], m[12]) * (m[9] == '-' ? -1 : 1)
      end
    end

    private

    def offset_seconds(hours, minutes, seconds)
      hours, minutes, seconds = hours.to_i, minutes.to_i, seconds.to_i
      raise Error.new('22008', 'time zone offset out of range') if hours > 15 || minutes > 59 || seconds > 59
      hours * 3600 + minutes * 60 + seconds
    end
  end

  class DateValue
    include Comparable
    attr_reader :days
    def initialize(days)
      raise Error.new('22008', 'date out of range') unless days.is_a?(Float) || days.between?(-2_147_483_647, 2_147_483_646)
      @days = days
      freeze
    end
    # What a record keeps for an infinite date.
    PAST, FUTURE = -(1 << 31), (1 << 31) - 1
    def self.stored(days) = new(days == PAST ? -Float::INFINITY : days == FUTURE ? Float::INFINITY : days)
    def self.from_parts(year, month, day)
      raise Error.new('22008', 'date field value out of range') unless (1..12).cover?(month)
      leap = (year % 4).zero? && (!(year % 100).zero? || (year % 400).zero?)
      count = [31, leap ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31][month - 1]
      raise Error.new('22008', 'date field value out of range') unless (1..count).cover?(day)
      year -= 1 if month <= 2
      era = year.div(400)
      yoe = year - era * 400
      doy = (153 * (month + (month > 2 ? -3 : 9)) + 2).div(5) + day - 1
      new(era * 146_097 + yoe * 365 + yoe.div(4) - yoe.div(100) + doy - 719_468)
    end
    def self.parse(text)
      return text if text.is_a?(self)
      return new(0) if text.to_s.strip.downcase == 'epoch'
      return new(Float::INFINITY) if text == 'infinity'
      return new(-Float::INFINITY) if text == '-infinity'
      source = text.to_s.strip
      return new(Float::INFINITY) if %w[infinity +infinity].include?(source.downcase)
      return new(-Float::INFINITY) if source.downcase == '-infinity'
      DatetimeText.new(source, 'date').date
    end
    def parts = DateValue.civil(@days)

    # The year, month and day of a number of days since 1970.
    def self.civil(days)
      z = days + 719_468
      era = z.div(146_097)
      doe = z - era * 146_097
      yoe = (doe - doe.div(1460) + doe.div(36_524) - doe.div(146_096)).div(365)
      year = yoe + era * 400
      doy = doe - (365 * yoe + yoe.div(4) - yoe.div(100))
      mp = (5 * doy + 2).div(153)
      day = doy - (153 * mp + 2).div(5) + 1
      month = mp + (mp < 10 ? 3 : -9)
      year += 1 if month <= 2
      [year, month, day]
    end
    def to_s
      return @days.positive? ? 'infinity' : '-infinity' if @days.is_a?(Float)
      year, month, day = parts
      "#{(year <= 0 ? 1 - year : year).to_s.rjust(4, '0')}-#{TWO_DIGITS[month]}-#{TWO_DIGITS[day]}#{' BC' if year <= 0}"
    end
    TWO_DIGITS = Array.new(60) { |number| number.to_s.rjust(2, '0').freeze }.freeze
    def <=>(other) = other.is_a?(DateValue) ? @days <=> other.days : nil
    def +(days) = self.class.new(@days + days)
    def -(other) = other.is_a?(DateValue) ? @days - other.days : self.class.new(@days - other)
    def eql?(other) = other.is_a?(DateValue) && @days == other.days
    def hash = @days.hash
  end

  class TimestampValue
    include Comparable
    DAY = 86_400_000_000
    attr_reader :micros, :zoned
    def initialize(micros, zoned: false) = (@micros = micros; @zoned = zoned; freeze)
    # What a record keeps for an infinite timestamp.
    PAST, FUTURE = -(1 << 63), (1 << 63) - 1
    def self.stored(micros, zoned) = new(micros == PAST ? -Float::INFINITY : micros == FUTURE ? Float::INFINITY : micros, zoned: zoned)
    def self.parse(text, zoned: false)
      return new(text.micros, zoned: zoned) if text.is_a?(self)
      return new(text.days.is_a?(Float) ? text.days : TimeZoneData.finite(text.days * DAY), zoned: zoned) if text.is_a?(DateValue)
      special = text.is_a?(String) ? text.strip.downcase : nil
      return new(special == '-infinity' ? -Float::INFINITY : Float::INFINITY, zoned: zoned) if %w[infinity +infinity -infinity].include?(special)
      text = DatetimeText.new(text.to_s, zoned ? 'timestamptz' : 'timestamp') unless text.is_a?(DatetimeText)
      value = text.date.days * DAY + text.time_micros
      # A zoneless timestamp checks an offset and drops it.
      value -= (text.offset || 0) * 1_000_000 if zoned
      raise Error.new('22008', 'timestamp out of range') unless value.between?(-(1 << 63) + 1, (1 << 63) - 2)
      new(value, zoned: zoned)
    end
    def to_s
      return @micros.positive? ? 'infinity' : '-infinity' if @micros.is_a?(Float)
      days, time = @micros.divmod(DAY)
      seconds, micro = time.divmod(1_000_000)
      hour, rest = seconds.divmod(3600)
      minute, second = rest.divmod(60)
      fraction = '.' + micro.to_s.rjust(6, '0').sub(/0+\z/, '') unless micro.zero?
      date = DateValue.new(days).to_s
      if date.end_with?(' BC')
        era = ' BC'
        date = date.delete_suffix(era)
      end
      two = DateValue::TWO_DIGITS
      "#{date} #{two[hour]}:#{two[minute]}:#{two[second]}#{fraction}#{'+00' if @zoned}#{era}"
    end
    def <=>(other) = other.is_a?(TimestampValue) ? @micros <=> other.micros : nil
    def eql?(other) = other.is_a?(TimestampValue) && @micros == other.micros
    def hash = @micros.hash
  end

  class IntervalValue
    include Comparable
    attr_reader :months, :days, :micros
    def initialize(months = 0, days = 0, micros = 0)
      IntervalParser.validate(months, days, micros)
      @months, @days, @micros = months, days, micros
      freeze
    end
    def self.parse(text) = IntervalParser.parse(text)
    def span = (@months * 30 + @days) * TimestampValue::DAY + @micros
    def <=>(other) = other.is_a?(IntervalValue) ? span <=> other.span : nil
    def +(other) = self.class.new(@months + other.months, @days + other.days, @micros + other.micros)
    def -@ = self.class.new(-@months, -@days, -@micros)
    def -(other) = self.class.new(@months - other.months, @days - other.days, @micros - other.micros)
    def *(factor) = scale(factor.to_f, false)

    # PostgreSQL interval_mul / interval_div (interval.md §5). Each field
    # divides independently. The two TSROUND operations use ties to even.
    def scale(factor, divide)
      raise Error.new('22012', 'division by zero') if divide && factor.zero?
      raise Error.new('22008', 'interval out of range') if factor.nan? || !divide && factor.infinite?
      months = divide ? @months / factor : @months * factor
      days = divide ? @days / factor : @days * factor
      micros = divide ? @micros / factor : @micros * factor
      raise Error.new('22008', 'interval out of range') unless months.finite? && days.finite? && micros.finite?
      m, d = months.to_i, days.to_i
      IntervalParser.validate(m, d, 0)
      month_days = ((months - m) * 30 * 1_000_000).round(half: :even) / 1_000_000.0
      seconds = ((days - d + month_days - month_days.to_i) * 86_400 * 1_000_000).round(half: :even) / 1_000_000.0
      carry = (seconds / 86_400).to_i
      IntervalParser.validate(m, d + carry, 0)
      us = (micros + (seconds - carry * 86_400) * 1_000_000).round(half: :even)
      d += carry + month_days.to_i
      raise Error.new('22008', 'interval out of range') if m == -(1 << 31) && d == -(1 << 31) && us == -(1 << 63)
      self.class.new(m, d, us)
    end
    def to_s
      pieces = []
      years = @months.negative? ? -(-@months / 12) : @months / 12
      months = @months - years * 12
      pieces << "#{years} #{years == 1 ? 'year' : 'years'}" unless years.zero?
      pieces << "#{months.positive? && years.negative? ? '+' : ''}#{months} #{months == 1 ? 'mon' : 'mons'}" unless months.zero?
      pieces << "#{@days.positive? && @months.negative? ? '+' : ''}#{@days} #{@days == 1 ? 'day' : 'days'}" unless @days.zero?
      if !@micros.zero? || pieces.empty?
        seconds, fraction = @micros.abs.divmod(1_000_000)
        hours, rest = seconds.divmod(3600)
        minute, second = rest.divmod(60)
        frac = fraction.zero? ? '' : '.' + fraction.to_s.rjust(6, '0').sub(/0+\z/, '')
        pieces << "#{@micros.negative? ? '-' : (@days.negative? || @days.zero? && @months.negative?) ? '+' : ''}#{format('%02d:%02d:%02d', hours, minute, second)}#{frac}"
      end
      pieces.join(' ')
    end
    def eql?(other) = other.is_a?(IntervalValue) && span == other.span
    def hash = span.hash
  end

  class ArrayValue < Array
    attr_accessor :element_type, :dimensions, :lower_bounds
    MAX_DIMENSIONS = 6
    MAX_ELEMENTS = 134_217_727
    # The last subscript of a new array stays below the i32 maximum; one that
    # exists may reach it (array.md §4).
    NEW_UPPER = 2**31 - 2
    EXISTING_UPPER = 2**31 - 1

    # Validates shape metadata against the element count (array.md §4, §12).
    def self.check_shape(dimensions, lower_bounds, count, max_upper = NEW_UPPER)
      if dimensions.length > MAX_DIMENSIONS
        raise Error.new('54000', "number of array dimensions (#{dimensions.length}) exceeds the maximum allowed (#{MAX_DIMENSIONS})")
      end
      raise Error.new('2202E', 'array dimensions and lower bounds do not match') unless lower_bounds.length == dimensions.length
      return if dimensions.empty? && count.zero?
      unless !dimensions.empty? && dimensions.all?(&:positive?) && dimensions.inject(:*) == count
        raise Error.new('2202E', 'array dimensions and element count do not match')
      end
      raise Error.new('54000', "array size exceeds the maximum allowed (#{MAX_ELEMENTS})") if count > MAX_ELEMENTS
      dimensions.each_with_index do |length, i|
        next if lower_bounds[i] + length - 1 <= max_upper
        raise Error.new('54000', "array lower bound is too large: #{lower_bounds[i]}")
      end
    end

    def initialize(values = [], element_type: nil, lower_bound: 1, dimensions: nil, lower_bounds: nil)
      if dimensions.nil? && values.any?(ArrayValue)
        raise Error.new('42804', 'cannot mix array and scalar elements') unless values.all? { |v| v.nil? || v.is_a?(ArrayValue) }
        # A NULL sub-array leaves the result non-rectangular (array.md §11).
        raise Error.new('2202E', 'multidimensional arrays must have matching dimensions') if values.any?(&:nil?)
        shape = values.first.dimensions
        raise Error.new('2202E', 'multidimensional arrays must have matching dimensions') unless values.all? { |v| v.dimensions == shape && v.lower_bounds == values.first.lower_bounds }
        dimensions = shape.empty? ? [] : [values.length] + shape
        lower_bounds = shape.empty? ? [] : [lower_bound] + values.first.lower_bounds
        ArrayValue.check_shape(dimensions, lower_bounds, values.length * values.first.length)
        values = values.flat_map(&:to_a)
        element_type = element_type&.sub(/(?:\[\])+\z/, '')
      end
      super(values)
      @element_type = element_type
      @dimensions = dimensions || (empty? ? [] : [length])
      @lower_bounds = lower_bounds || [lower_bound] * @dimensions.length
      raise Error.new('54000', "number of array dimensions (#{@dimensions.length}) exceeds the maximum allowed (6)") if @dimensions.length > 6
    end
    # Arrays of the same elements in another shape are not equal (array.md §5). The hash may be the
    # same for them.
    def ==(other) = super && same_shape?(other)
    def eql?(other) = super && same_shape?(other)
    def same_shape?(other) = !other.is_a?(ArrayValue) || @dimensions == other.dimensions && @lower_bounds == other.lower_bounds
    def lower_bound = @lower_bounds.first || 1
    def lower_bound=(value)
      @lower_bounds[0] = value
    end
    def to_s
      prefix = @lower_bounds.any? { |v| v != 1 } ? @dimensions.each_with_index.map { |d, i| "[#{@lower_bounds[i]}:#{@lower_bounds[i] + d - 1}]" }.join + '=' : ''
      offset = 0
      render = lambda do |depth|
        count = @dimensions[depth] || 0
        values = Array.new(count) do
          if depth + 1 < @dimensions.length
            render.call(depth + 1)
          else
            value = self[offset]
            offset += 1
            text = value == true ? 't' : value == false ? 'f' : Types.format(value, @element_type)
            value.nil? ? 'NULL' : Types.container_quote(text, /[{},"\\\s]|\ANULL\z/i)
          end
        end
        '{' + values.join(',') + '}'
      end
      prefix + render.call(0)
    end
  end

  class CompositeValue < Array
    attr_accessor :type_name, :field_names, :field_types

    # A value of the named type whose catalog fields are given.
    def self.of(type, fields, values)
      new(values, type_name: type, field_names: fields.map { |field| field[:name] }, field_types: fields.map { |field| field[:type] })
    end

    # The row constructors this value takes: its own and each nested one's.
    def constructors = 1 + sum { |field| field.is_a?(CompositeValue) ? field.constructors : 0 }

    def initialize(values = [], type_name: 'record', field_names: nil, field_types: nil)
      super(values)
      @type_name, @field_names, @field_types = type_name, field_names, field_types
    end

    def to_s
      '(' + each_with_index.map do |v, i|
        v.nil? ? '' : Types.record_quote(v == true ? 't' : v == false ? 'f' : v.is_a?(Float) ? Types.format(v, @field_types&.[](i)) : Types.format(v))
      end.join(',') + ')'
    end
  end

  class RangeValue
    include Comparable
    attr_reader :lower, :upper, :lower_inc, :upper_inc, :element_type, :empty
    def initialize(lower, upper, bounds = '[)', element_type: 'i32', empty: false)
      raise Error.new('22000', 'invalid range bound flags') unless %w[[] [) (] ()].include?(bounds)
      @element_type = element_type
      @lower = lower.nil? ? nil : Types.cast(lower, element_type)
      @upper = upper.nil? ? nil : Types.cast(upper, element_type)
      @lower_inc = !@lower.nil? && bounds[0] == '['
      @upper_inc = !@upper.nil? && bounds[1] == ']'
      @empty = empty
      if !@lower.nil? && !@upper.nil?
        comparison = Types.compare(@lower, @upper)
        raise Error.new('22000', 'range lower bound must be less than or equal to upper bound') if comparison.positive?
        @empty ||= comparison.zero? && !(@lower_inc && @upper_inc)
      end
      if %w[i32 i64 date].include?(element_type) && !@empty
        lower_finite = !(@lower.is_a?(DateValue) && @lower.days.is_a?(Float))
        upper_finite = !(@upper.is_a?(DateValue) && @upper.days.is_a?(Float))
        @lower += 1 if @lower && !@lower_inc && lower_finite
        @upper += 1 if @upper && @upper_inc && upper_finite
        Types.check_integer(@lower, element_type) if @lower && Types::INTEGER_BITS.key?(element_type)
        Types.check_integer(@upper, element_type) if @upper && Types::INTEGER_BITS.key?(element_type)
        @lower_inc = !@lower.nil? if lower_finite
        @upper_inc = false if upper_finite
        @empty = !@lower.nil? && !@upper.nil? && (Types.compare(@lower, @upper) > 0 || Types.compare(@lower, @upper).zero? && !(@lower_inc && @upper_inc))
      end
      if @empty then @lower = @upper = nil; @lower_inc = @upper_inc = false end
      freeze
    end
    RANGE_SPACE = [' ', "\t", "\n", "\r", "\v", "\f"].freeze

    # PostgreSQL's range_parse, step for step (ranges.md §5, error-fields.md §9.9.1). Each bound's
    # text goes to the element input unchanged, after the whole literal scanned. The block converts a
    # bound whose input depends on the session.
    def self.parse(text, element_type: 'i32', &convert)
      return text if text.is_a?(self) && text.element_type == element_type
      malformed = ->(detail) { raise Error.new('22P02', "malformed range literal: \"#{text}\"", detail: detail) }
      raise Error.new('42804', 'cannot cast this value to a range') unless text.is_a?(String)
      length, index = text.length, 0
      skip_space = -> { index += 1 while index < length && RANGE_SPACE.include?(text[index]) }
      skip_space.call
      if text[index, 5]&.casecmp?('empty')
        index += 5
        skip_space.call
        malformed.call('Junk after "empty" key word.') if index < length
        return new(nil, nil, element_type: element_type, empty: true)
      end
      malformed.call('Missing left parenthesis or bracket.') unless ['[', '('].include?(text[index])
      open = text[index]
      index += 1
      read_bound = lambda do
        next nil if [',', ')', ']'].include?(text[index])
        value, quoted = +'', false
        loop do
          malformed.call('Unexpected end of input.') if index >= length
          char = text[index]
          break if !quoted && [',', ')', ']'].include?(char)
          index += 1
          if char == '\\'
            malformed.call('Unexpected end of input.') if index >= length
            value << text[index]
            index += 1
          elsif char == '"'
            if quoted && text[index] == '"'
              value << '"'
              index += 1
            else
              quoted = !quoted
            end
          else
            value << char
          end
        end
        value
      end
      lower = read_bound.call
      malformed.call('Missing comma after lower bound.') unless text[index] == ','
      index += 1
      upper = read_bound.call
      malformed.call('Too many commas.') unless [']', ')'].include?(text[index])
      close = text[index]
      index += 1
      skip_space.call
      malformed.call('Junk after right parenthesis or bracket.') if index < length
      lower, upper = [lower, upper].map { |bound| bound && convert.call(bound) } if convert
      new(lower, upper, open + close, element_type: element_type)
    end
    def to_s
      return 'empty' if @empty
      lo = @lower.nil? ? '' : Types.container_quote(Types.format(@lower), /[,()\[\]"\\\s]/)
      hi = @upper.nil? ? '' : Types.container_quote(Types.format(@upper), /[,()\[\]"\\\s]/)
      "#{@lower_inc ? '[' : '('}#{lo},#{hi}#{@upper_inc ? ']' : ')'}"
    end
    def <=>(other)
      return nil unless other.is_a?(RangeValue)
      return @empty ? (other.empty ? 0 : -1) : 1 if @empty || other.empty
      lowers = compare_lower(other)
      lowers.zero? ? compare_upper(other) : lowers
    end

    # Order of the two lower bounds: an unbounded one is first, and an inclusive one is before an
    # exclusive one of the same value.
    def compare_lower(other)
      return @lower.nil? ? (other.lower.nil? ? 0 : -1) : 1 if @lower.nil? || other.lower.nil?
      order = Types.compare(@lower, other.lower)
      return order unless order.zero? && @lower_inc != other.lower_inc
      @lower_inc ? -1 : 1
    end

    def compare_upper(other)
      return @upper.nil? ? (other.upper.nil? ? 0 : 1) : -1 if @upper.nil? || other.upper.nil?
      order = Types.compare(@upper, other.upper)
      return order unless order.zero? && @upper_inc != other.upper_inc
      @upper_inc ? 1 : -1
    end

    # The range from one range's lower bound to another's upper bound; empty without them.
    def with_bounds(low, high)
      return self.class.new(nil, nil, element_type: @element_type, empty: true) unless low
      spanning(low.lower, low.lower_inc, high.upper, high.upper_inc)
    end

    # What this range holds before, or after, another that overlaps it.
    def before(other) = spanning(@lower, @lower_inc, other.lower, !other.lower_inc)
    def after(other) = spanning(other.upper, !other.upper_inc, @upper, @upper_inc)

    def spanning(lower, lower_inc, upper, upper_inc)
      self.class.new(lower, upper, "#{lower_inc ? '[' : '('}#{upper_inc ? ']' : ')'}", element_type: @element_type)
    end
    private :spanning

    # An integer element is assigned to a narrower element type here, after the NULL
    # check, so an operand beside a NULL is never refused (range-functions.md §3).
    def contains?(value)
      Types.check_integer(value, @element_type) if value.is_a?(Integer) && Types::INTEGER_BITS.key?(@element_type)
      return true if value.is_a?(RangeValue) && value.empty
      return false if @empty
      return value.empty || (contains_bound?(value.lower, value.lower_inc, true) && contains_bound?(value.upper, value.upper_inc, false)) if value.is_a?(RangeValue)
      (@lower.nil? || Types.compare(value, @lower).positive? || (@lower_inc && Types.compare(value, @lower).zero?)) &&
        (@upper.nil? || Types.compare(value, @upper).negative? || (@upper_inc && Types.compare(value, @upper).zero?))
    end
    def contains_bound?(value, inclusive, lower)
      own, own_inc = lower ? [@lower, @lower_inc] : [@upper, @upper_inc]
      return true if own.nil?
      return false if value.nil?
      cmp = Types.compare(value, own) * (lower ? 1 : -1)
      cmp.positive? || (cmp.zero? && (!inclusive || own_inc))
    end
    def strictly_left?(other)
      return false if @empty || other.empty || @upper.nil? || other.lower.nil?
      cmp = Types.compare(@upper, other.lower)
      cmp.negative? || (cmp.zero? && !(@upper_inc && other.lower_inc))
    end
    def overlaps?(other) = !@empty && !other.empty && !strictly_left?(other) && !other.strictly_left?(self)
    def adjacent?(other)
      return false if @empty || other.empty
      (!@upper.nil? && !other.lower.nil? && Types.compare(@upper, other.lower).zero? && @upper_inc != other.lower_inc) ||
        (!@lower.nil? && !other.upper.nil? && Types.compare(@lower, other.upper).zero? && @lower_inc != other.upper_inc)
    end
    def eql?(other) = other.is_a?(RangeValue) && self == other
    def hash = [@lower, @upper, @lower_inc, @upper_inc, @empty].hash
  end

  module Types
    FLOAT_TEXT = /\A[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?\z/
    ALIASES = {
      'smallint' => 'i16', 'int2' => 'i16', 'integer' => 'i32', 'int' => 'i32', 'int4' => 'i32',
      'bigint' => 'i64', 'int8' => 'i64', 'bool' => 'boolean', 'varchar' => 'text', 'string' => 'text',
      'character varying' => 'text', 'numeric' => 'decimal', 'dec' => 'decimal', 'real' => 'f32',
      'float4' => 'f32', 'float8' => 'f64', 'float' => 'f64', 'double precision' => 'f64',
      'timestamp without time zone' => 'timestamp', 'timestamp with time zone' => 'timestamptz',
      'time without time zone' => 'time',
      'int4range' => 'i32range', 'int8range' => 'i64range'
    }.freeze
    INTEGER_BITS = {'i16' => 16, 'i32' => 32, 'i64' => 64}.freeze
    INTEGER_BOUNDS = INTEGER_BITS.transform_values { |bits| [-(1 << (bits - 1)), 1 << (bits - 1)].freeze }.freeze
    RANGES = {'i32range' => 'i32', 'i64range' => 'i64', 'numrange' => 'decimal', 'tsrange' => 'timestamp', 'tstzrange' => 'timestamptz', 'daterange' => 'date'}.freeze
    BUILTIN_NAMES = (ALIASES.keys + ALIASES.values + RANGES.keys + %w[unknown null record date time interval bytea uuid json jsonb jsonpath boolean decimal i16 i32 i64 f32 f64 text bpchar timestamp timestamptz]).uniq.freeze
    CANONICAL_NAMES = (BUILTIN_NAMES - ALIASES.keys - ['null']).flat_map { |name| [name, "#{name}[]"] }.to_h { |name| [name, name] }.freeze
    module_function
    # The name of a result column's type; a bare NULL's is "unknown".
    def result_name(type) = type == 'null' ? 'unknown' : type.dup

    def normalize(type)
      # Execution already carries canonical scalar names. Parsing them again
      # for every value allocates strings and regex captures; only external
      # spellings, modifiers, arrays, and open types need the general path.
      if type.instance_of?(String) && (canonical = CANONICAL_NAMES[type])
        return canonical
      end
      text = type.to_s.strip.gsub(/\s+/, ' ')
      base_name = text.sub(/(?:\[\d*\])+\z/, '').sub(/\(.*\)\z/, '')
      text = BUILTIN_NAMES.include?(base_name) ? text : type.to_s
      return 'unknown' if text == 'null'
      return normalize(text.sub(/(?:\[\d*\])+\z/, '')) + '[]' if /\[\d*\]\z/.match?(text)
      match = /\A([^()]+)(\(.*\))?\z/.match(text)
      return text unless match
      base = ALIASES.fetch(match[1].strip, match[1].strip)
      base + (match[2] || '').delete(' ')
    end
    def base(type)
      if type.instance_of?(String) && (canonical = CANONICAL_NAMES[type])
        return canonical
      end
      normalize(type).sub(/\(.*\)\z/, '')
    end
    def infer(value)
      case value
      when nil then 'unknown'
      when true, false then 'boolean'
      when Integer then 'i64'
      when Float then 'f64'
      when Decimal then 'decimal'
      when Bytea then 'bytea'
      when UUID then 'uuid'
      when EnumValue then value.type_name
      when String then 'text'
      when DateValue then 'date'
      when TimestampValue then value.zoned ? 'timestamptz' : 'timestamp'
      when IntervalValue then 'interval'
      when CompositeValue then value.type_name
      when ArrayValue then (value.element_type || infer(value.find { |v| !v.nil? })) + '[]'
      when Array then infer(value.find { |v| !v.nil? }) + '[]'
      when RangeValue then RANGES.key(value.element_type)
      else value.respond_to?(:sql_type) ? value.sql_type : 'unknown'
      end
    end
    # The escape form of bytea: a backslash starts another backslash or three octal digits.
    def escaped_bytes(text)
      bytes = text.b.gsub(/\\(?:\\|[0-3][0-7]{2})?/n) do |escape|
        raise Error.new('22P02', 'invalid input syntax for type bytea') if escape.length == 1
        escape.length == 2 ? '\\' : escape[1..].to_i(8).chr
      end
      Bytea.new(bytes)
    end

    def cast(value, type, source_type: nil)
      return nil if value.nil?
      type = normalize(type)
      if type.end_with?('[]')
        elem = type[0...-2]
        if value.is_a?(String)
          return parse_array(value, elem)
        end
        raise Error.new('42804', 'cannot cast value to array') unless value.is_a?(Array)
        if value.any? { |v| v.is_a?(ArrayValue) }
          value = ArrayValue.new(value, element_type: elem)
        end
        return ArrayValue.new(value.map { |v| cast(v, elem) }, element_type: elem,
                              dimensions: value.respond_to?(:dimensions) ? value.dimensions : nil,
                              lower_bounds: value.respond_to?(:lower_bounds) ? value.lower_bounds : nil)
      end
      return RangeValue.parse(value, element_type: RANGES[type]) if RANGES.key?(type)
      cast_builtin(value, type, source_type)
    end

    # The conversion of a present value to a built-in scalar, whose name is canonical.
    def cast_builtin(value, type, source_type)
      case base(type)
      when 'i16', 'i32', 'i64'
        if value.is_a?(Decimal) then number = value.round.coefficient
        elsif value.is_a?(Float)
          out_of_range(type) unless value.finite?
          number = value.round(half: :up)
        elsif value == true then number = 1
        elsif value == false then number = 0
        elsif value.is_a?(Integer) then number = value
        elsif value.instance_of?(String) && value.match?(/\A-?[0-9]{1,18}\z/) then number = value.to_i
        else
          prefix = /\A[+-]?[0-9](?:[0-9_]*[0-9])?/.match(value.to_s.strip)
          if prefix && prefix[0].delete('_').to_i.abs > (1 << (INTEGER_BITS[type] - 1))
            out_of_range(type)
          end
          number = parse_integer_text(value.to_s)
        end
        check_integer(number, type)
      when 'decimal'
        if value.is_a?(Float) && !value.finite?
          raise Error.new('22003', 'cannot convert a non-finite float to decimal', data_type_name: 'decimal')
        end
        number = Decimal.parse(value)
        if (mod = /\((-?\d+)(?:,(-?\d+))?\)/.match(type))
          number = coerce_decimal(number, mod[1].to_i, mod[2].to_i)
        end
        number
      when 'f32', 'f64'
        number = if value.is_a?(Numeric) then value.to_f else
          text = value.to_s.strip
          case text.downcase
          when 'nan', '+nan', '-nan' then Float::NAN
          when 'infinity', '+infinity', 'inf', '+inf' then Float::INFINITY
          when '-infinity', '-inf' then -Float::INFINITY
          else
            raise Error.new('22P02', "invalid input syntax for type #{type}: \"#{value}\"") unless FLOAT_TEXT.match?(text)
            text = text.sub(/\.(?![0-9])/, '')
            text.to_f
          end
        end
        if number.infinite? && !value.is_a?(Float) && !/\A[+-]?(?:inf|infinity)\z/i.match?(value.to_s.strip)
          out_of_range(type)
        end
        narrowed =         if type == 'f32' && number.finite? && number.abs > 3.4028234663852886e38 && number.abs < (2**128 - 2**103)
                  number.negative? ? -3.4028234663852886e38 : 3.4028234663852886e38
                else
                  type == 'f32' ? [number].pack('f').unpack1('f') : number
                end
        if type == 'f32' && number.finite? && !value.is_a?(Float)
          exact = value.is_a?(Decimal) ? value.to_r : value.is_a?(Integer) ? value.to_r : Rational(text)
          out_of_range(type) if exact.abs >= (2**128 - 2**103)
          bits = [narrowed.abs].pack('g').unpack1('N')
          candidates = ([bits - 1, 0].max..[bits + 1, 0x7f7fffff].min).map do |u|
            f = [u].pack('N').unpack1('g')
            [(f.to_r - exact.abs).abs, u & 1, f]
          end
          narrowed = candidates.min[2] * (exact.negative? ? -1 : 1) unless candidates.empty? || exact.zero?
        end
        nonzero = if value.is_a?(Float) then !value.zero?
                  elsif value.is_a?(Decimal) then !value.coefficient.zero?
                  elsif value.is_a?(Integer) then !value.zero?
                  else value.to_s[/\A[^eE]*/].match?(/[1-9]/)
                  end
        raise Error.new('22003', "value out of range for type #{type}", data_type_name: (type if value.is_a?(String))) if narrowed.zero? && nonzero
        out_of_range(type) if narrowed.infinite? && number.finite?
        narrowed
      when 'boolean'
        return value if value == true || value == false
        return !value.zero? if value.is_a?(Integer)
        text = value.to_s.strip.downcase
        return true if %w[true t tr tru yes y ye on 1].include?(text)
        return false if %w[false f fa fal fals no n off of 0].include?(text)
        raise Error.new('22P02', 'invalid input syntax for boolean')
      when 'text'
        format(value, source_type)
      when 'bytea'
        return value if value.is_a?(Bytea)
        return Bytea.new([value.delete('-')].pack('H*')) if value.is_a?(UUID)
        text = value.to_s
        if text.start_with?('\\x')
          body = text[2..]
          raise Error.new('22P02', 'invalid hexadecimal bytea') unless /\A(?:[ \t\n\r]*[0-9a-fA-F]{2})*[ \t\n\r]*\z/.match?(body)
          hex = body.delete(" \t\n\r")
          raise Error.new('22P02', 'invalid hexadecimal bytea') unless hex.length.even? && /\A[0-9a-f]*\z/i.match?(hex)
          Bytea.new([hex].pack('H*'))
        else
          escaped_bytes(text)
        end
      when 'uuid'
        return value if value.is_a?(UUID)
        if value.is_a?(Bytea)
          raise Error.new('22P02', "invalid length for type uuid: #{value.bytesize} bytes (expected 16)") unless value.bytesize == 16
          return UUID.new(value.unpack('H8H4H4H4H12').join('-'))
        end
        text = value.to_s
        if text.start_with?('{')
          raise Error.new('22P02', 'invalid input syntax for uuid') unless text.end_with?('}')
          text = text[1...-1]
        end
        raise Error.new('22P02', 'invalid input syntax for uuid') unless /\A[0-9a-f]{4}(?:[0-9a-f]{4}|-[0-9a-f]{4})*\z/i.match?(text)
        hex = text.delete('-')
        raise Error.new('22P02', 'invalid input syntax for uuid') unless /\A[0-9a-f]{32}\z/i.match?(hex)
        UUID.new([hex[0, 8], hex[8, 4], hex[12, 4], hex[16, 4], hex[20, 12]].join('-').downcase)
      when 'date'
        value.is_a?(TimestampValue) ? DateValue.new(value.micros.div(TimestampValue::DAY)) : DateValue.parse(value)
      when 'timestamp', 'timestamptz' then TimestampValue.parse(value, zoned: type == 'timestamptz')
      when 'interval'
        raise Error.new('42804', 'cannot cast this value to interval') unless value.is_a?(String) || value.is_a?(IntervalValue)
        IntervalValue.parse(value)
      when 'json', 'jsonb' then JsonValue.parse(value, binary: type == 'jsonb')
      when 'jsonpath' then JsonPathValue.parse(value)
      when 'record' then value.is_a?(CompositeValue) ? value : CompositeValue.new(value)
      else
        return value if value.is_a?(CompositeValue) && value.type_name == type
        raise Error.new('42704', "type #{type} does not exist in experimental Ruby core")
      end
    end
    # numeric(p,s): 1 <= p <= 1000, -1000 <= s <= 1000 (decimal.md §2, PostgreSQL 15+).
    def check_decimal_typmod(precision, scale)
      unless precision.is_a?(Integer) && precision.between?(1, 1000)
        raise Error.new('22023', "NUMERIC precision #{precision} must be between 1 and 1000", placed: true)
      end
      scale ||= 0
      raise Error.new('22023', "NUMERIC scale #{scale} must be between -1000 and 1000", placed: true) unless scale.between?(-1000, 1000)
    end
    # Store a value into numeric(p,s): round to s (half away from zero; a negative s rounds left of
    # the point and displays at scale 0), then |value x 10^s| < 10^p (decimal.md §2).
    def coerce_decimal(number, precision, scale)
      scale ||= 0
      check_decimal_typmod(precision, scale)
      number = number.round(scale)
      unscaled = scale >= number.scale ? number.coefficient * 10**(scale - number.scale) : number.coefficient / 10**(number.scale - scale)
      numeric_overflow(precision, scale) if unscaled.abs >= 10**precision
      number
    end
    def numeric_overflow(precision, scale)
      bound = precision == scale ? '1' : "10^#{precision - scale}"
      raise Error.new('22003', 'numeric field overflow',
                      detail: "A field with precision #{precision}, scale #{scale} must round to an absolute value less than #{bound}.")
    end
    def out_of_range(type) = raise(Error.new('22003', "value out of range for type #{type}", data_type_name: type))
    def check_integer(value, type = 'i64')
      bounds = INTEGER_BOUNDS[type] || INTEGER_BOUNDS.fetch(base(type), INTEGER_BOUNDS['i64'])
      out_of_range(type) if value < bounds[0] || value >= bounds[1]
      value
    end
    def parse_integer_text(value)
      text = value.strip
      sign = text.start_with?('-') ? -1 : 1
      text = text[1..] if text.start_with?('+', '-')
      radix = { 'x' => [16, /\A_?[0-9a-fA-F](?:_?[0-9a-fA-F])*\z/], 'o' => [8, /\A_?[0-7](?:_?[0-7])*\z/], 'b' => [2, /\A_?[01](?:_?[01])*\z/] }
      if text.start_with?('0') && (rule = radix[text[1]&.downcase])
        base, pattern = rule
        text = text[2..]
      else
        base, pattern = 10, /\A[0-9](?:_?[0-9])*\z/
      end
      raise Error.new('22P02', 'invalid input syntax for integer') unless pattern.match?(text)
      sign * Integer(text.delete('_'), base)
    end
    # An untyped quoted literal node. A numeric literal's node carries its spelling too.
    def untyped_string?(node)
      node.is_a?(Hash) && node[:kind] == :literal && node[:untyped] && node[:value].is_a?(String) && node[:type] != 'decimal'
    end

    def promote(left, right)
      left, right = normalize(left), normalize(right)
      return right if left == 'unknown'
      return left if right == 'unknown'
      return left if left == right
      if INTEGER_BITS.key?(left) && INTEGER_BITS.key?(right)
        return INTEGER_BITS[left] >= INTEGER_BITS[right] ? left : right
      end
      return 'decimal' if (left == 'decimal' && INTEGER_BITS.key?(right)) || (right == 'decimal' && INTEGER_BITS.key?(left))
      return 'f64' if %w[f32 f64].include?(left) && %w[f32 f64].include?(right)
      return left if %w[f32 f64].include?(left) && FunctionCatalog::CAST_MODES[[right, left]] == 'implicit'
      return right if %w[f32 f64].include?(right) && FunctionCatalog::CAST_MODES[[left, right]] == 'implicit'
      raise Error.new('42804', "types #{left} and #{right} cannot be matched")
    end
    def compare(a, b)
      return a <=> b if a.is_a?(Integer) && b.is_a?(Integer)
      return 0 if a.nil? && b.nil?
      return 1 if a.nil?
      return -1 if b.nil?
      if a.is_a?(Float) || b.is_a?(Float)
        return a.is_a?(Float) && a.nan? ? (b.is_a?(Float) && b.nan? ? 0 : 1) : -1 if (a.is_a?(Float) && a.nan?) || (b.is_a?(Float) && b.nan?)
      end
      return (a ? 1 : 0) <=> (b ? 1 : 0) if (a == true || a == false) && (b == true || b == false)
      if a.is_a?(Array) && b.is_a?(Array)
        [a.length, b.length].min.times do |i|
          cmp = compare(a[i], b[i])
          return cmp unless cmp.zero?
        end
        cmp = a.length <=> b.length
        return cmp unless cmp.zero?
        if a.is_a?(ArrayValue) && b.is_a?(ArrayValue)
          cmp = a.dimensions.length <=> b.dimensions.length
          return cmp unless cmp.zero?
          cmp = a.dimensions <=> b.dimensions
          return cmp unless cmp.zero?
          return a.lower_bounds <=> b.lower_bounds
        end
        return 0
      end
      comparison = a <=> b
      raise Error.new('42804', "cannot compare #{infer(a)} and #{infer(b)}") if comparison.nil?
      comparison
    end
    # A composite, or a query's row.
    def row_value?(value) = value.is_a?(Array) && !value.is_a?(ArrayValue)

    # A composite `=` is element-wise in three-valued logic (composite.md §5): nil when a field is
    # NULL and none differs.
    def sql_equal?(a, b)
      return nil if a.nil? || b.nil?
      return compare(a, b).zero? unless row_value?(a) && row_value?(b)
      equal = true
      a.each_index do |index|
        field = sql_equal?(a[index], b[index])
        return false if field == false
        equal = nil if field.nil?
      end
      equal
    end

    # The first field that is not equal decides, and a NULL there leaves the order unknown.
    def sql_order(a, b)
      return nil if a.nil? || b.nil?
      return compare(a, b) unless row_value?(a) && row_value?(b)
      a.each_index do |index|
        order = sql_order(a[index], b[index])
        return order unless order == 0
      end
      0
    end

    # ANY and ALL over an array compare composite elements in their total order (array-functions.md §13).
    def element_compare(op, a, b)
      return binary(op, a, b, type: 'boolean') unless a.is_a?(CompositeValue) && b.is_a?(CompositeValue)
      order = compare(a, b)
      return order != 0 if %w[<> !=].include?(op)
      op == '=' ? order.zero? : order.public_send(op, 0)
    end

    def compare_composites(op, a, b)
      return sql_equal?(a, b) if op == '='
      if %w[<> !=].include?(op)
        equal = sql_equal?(a, b)
        return equal.nil? ? nil : !equal
      end
      order = sql_order(a, b)
      order && order.public_send(op, 0)
    end

    def unary(op, value, type: nil)
      return nil if value.nil?
      case op.to_s.downcase
      when 'not' then return !value
      when '-', 'neg' then result = -value
      when '~' then return ~value
      else raise Error.new('0A000', "unsupported unary operator #{op}")
      end
      result.is_a?(Integer) ? check_integer(result, type || 'i64') : result
    end
    def binary(op, a, b, type: nil)
      # Integer folds already carry canonical operands. Keep the same result
      # range check without normalizing their symbolic operator on every row.
      if (op == '+' || op == :+) && a.is_a?(Integer) && b.is_a?(Integer)
        return check_integer(a + b, type || 'i64')
      end
      op = op.to_s.downcase
      return false if op == 'and' && (a == false || b == false)
      return true if op == 'or' && (a == true || b == true)
      return compare(a, b) != 0 if ['is distinct from', 'is_distinct_from'].include?(op)
      return compare(a, b) == 0 if ['is not distinct from', 'is_not_distinct_from'].include?(op)
      return nil if a.nil? || b.nil?
      return compare_composites(op, a, b) if a.is_a?(CompositeValue) && %w[= <> != < <= > >=].include?(op)
      case op
      when 'and' then return a && b
      when 'or' then return a || b
      when '=', 'eq' then return compare(a, b).zero?
      when '<>', '!=', 'ne' then return !compare(a, b).zero?
      when '<', 'lt' then return compare(a, b).negative?
      when '>', 'gt' then return compare(a, b).positive?
      when '<=', 'le' then return compare(a, b) <= 0
      when '>=', 'ge' then return compare(a, b) >= 0
      when '||'
        return ArrayValue.new(a + b, element_type: a.element_type) if a.is_a?(ArrayValue) && b.is_a?(ArrayValue)
        return ArrayValue.new(a.to_a + [b], element_type: a.element_type) if a.is_a?(ArrayValue)
        return ArrayValue.new([a] + b.to_a, element_type: b.element_type) if b.is_a?(ArrayValue)
        return a.concat_json(b) if a.respond_to?(:concat_json)
        return a.to_s + b.to_s
      when '@>' then return a.respond_to?(:contains?) ? a.contains?(b) : b.all? { |v| !v.nil? && a.any? { |item| !item.nil? && compare(item, v).zero? } }
      when '<@' then return binary('@>', b, a)
      when '&&' then return a.is_a?(RangeValue) ? a.overlaps?(b) : a.any? { |v| !v.nil? && b.any? { |item| !item.nil? && compare(item, v).zero? } }
      when '-|-' then return a.adjacent?(b)
      when '<<', '>>'
        return Bitwise.shift(op, a, b, type) unless a.is_a?(RangeValue)
        return op == '<<' ? a.strictly_left?(b) : b.strictly_left?(a)
      when '&' then return a & b
      when '|' then return a | b
      when '#' then return a ^ b
      when '&<', '&>'
        return false if a.empty || b.empty
        if op == '&<'
          return true if b.upper.nil?
          return false if a.upper.nil?
          comparison = compare(a.upper, b.upper)
          return comparison.negative? || comparison.zero? && (!a.upper_inc || b.upper_inc)
        else
          return true if b.lower.nil?
          return false if a.lower.nil?
          comparison = compare(a.lower, b.lower)
          return comparison.positive? || comparison.zero? && (!a.lower_inc || b.lower_inc)
        end
      when 'like', 'ilike', 'not like', 'not ilike'
        result = Functions.like(a, b, insensitive: op.include?('ilike'))
        return op.start_with?('not ') ? !result : result
      when '~', '~*', '!~', '!~*'
        result = Functions.regex(b, op.end_with?('*') ? 'i' : '').match?(a)
        return op.start_with?('!') ? !result : result
      when '->', '->>', '#>', '#>>', '?', '?|', '?&' then return a.operator(op, b)
      end
      if a.is_a?(TimestampValue) || a.is_a?(DateValue) || a.is_a?(IntervalValue) || b.is_a?(IntervalValue) || b.is_a?(DateValue) || b.is_a?(TimestampValue)
        return datetime_binary(op, a, b)
      end
      if a.is_a?(RangeValue) && %w[+ - *].include?(op)
        return Functions.range_set(op, a, b)
      end
      if a.is_a?(Decimal) || b.is_a?(Decimal)
        a, b = Decimal.parse(a), Decimal.parse(b)
      end
      case op
      when '+', 'add' then result = a + b
      when '-', 'sub' then result = a - b
      when '*', 'mul' then result = a * b
      when '/', 'div'
        raise Error.new('22012', 'division by zero') if b.zero? && !(a.is_a?(Float) && a.nan?)
        result = a.is_a?(Integer) && b.is_a?(Integer) ? (a.abs / b.abs) * (a.negative? != b.negative? ? -1 : 1) : a / b
      when '%', 'mod'
        raise Error.new('22012', 'division by zero') if b.zero? && !(a.is_a?(Float) && a.nan?)
        result = if a.is_a?(Integer) then a.remainder(b)
                 elsif a.is_a?(Float) && a.nan? then a
                 # The result has the dividend's sign, a zero included.
                 elsif a.is_a?(Float) then a.negative? || a.zero? && (1.0 / a).negative? ? -(a.abs % b.abs) : a % b.abs
                 else a % b
                 end
      when '^' then result = a**b
      else raise Error.new('0A000', "unsupported binary operator #{op}")
      end
      if result.is_a?(Float)
        result = [result].pack('f').unpack1('f') if type == 'f32'
        underflow = result.zero? && ((%w[* mul].include?(op) && !a.zero? && !b.zero?) ||
          (%w[/ div].include?(op) && !a.zero? && b.finite?))
        raise Error.new('22003', 'float underflow') if underflow
        out_of_range(type || 'f64') if result.infinite? && a.respond_to?(:finite?) && b.respond_to?(:finite?) && a.finite? && b.finite?
      end
      result.is_a?(Integer) ? check_integer(result, type || 'i64') : result
    end
    def datetime_binary(op, a, b)
      return a + b if a.is_a?(DateValue) && b.is_a?(Integer) && op == '+'
      return a - b if a.is_a?(DateValue) && (b.is_a?(Integer) || b.is_a?(DateValue)) && op == '-'
      return IntervalValue.new(0, 0, a.micros - b.micros) if a.is_a?(TimestampValue) && b.is_a?(TimestampValue) && op == '-'
      if b.is_a?(IntervalValue) && (a.is_a?(TimestampValue) || a.is_a?(DateValue))
        sign = op == '-' ? -1 : 1
        micros = a.is_a?(DateValue) ? a.days * TimestampValue::DAY : a.micros
        day, time = micros.divmod(TimestampValue::DAY)
        y, m, d = DateValue.new(day).parts
        month = y * 12 + m - 1 + sign * b.months
        y, m = month.divmod(12)
        m += 1
        begin
          date = DateValue.from_parts(y, m, d)
        rescue Error
          d -= 1
          retry
        end
        micros = TimeZoneData.finite(date.days * TimestampValue::DAY + time)
        micros = TimeZoneData.finite(micros + sign * b.days * TimestampValue::DAY)
        return TimestampValue.new(TimeZoneData.finite(micros + sign * b.micros), zoned: a.is_a?(TimestampValue) && a.zoned)
      end
      return a + b if a.is_a?(IntervalValue) && b.is_a?(IntervalValue) && op == '+'
      return a - b if a.is_a?(IntervalValue) && b.is_a?(IntervalValue) && op == '-'
      raise Error.new('42883', "unsupported date/time operator #{op}")
    end
    def format(value, type = nil)
      return 'NULL' if value.nil?
      return cast(value, type).to_s if type && %w[date timestamp timestamptz interval].include?(normalize(type)) && value.is_a?(String)
      case value
      when true then 'true'
      when false then 'false'
      when Bytea then '\\x' + value.unpack1('H*')
      when Float then FloatFormat.render(value, type == 'f32' ? 32 : 64)
      when ArrayValue, CompositeValue then value.to_s
      when Array then ArrayValue.new(value).to_s
      else value.to_s
      end
    end
    def container_quote(text, pattern)
      return text unless text.empty? || pattern.match?(text)
      '"' + text.gsub(/["\\]/) { |char| '\\' + char } + '"'
    end
    def record_quote(text)
      return text unless text.empty? || /[(),"\\\s]/.match?(text)
      '"' + text.gsub(/["\\]/) { |char| char + char } + '"'
    end
    # The fields of a composite's text form, as PostgreSQL's record_in reads them: blanks inside the
    # parentheses belong to a field, and an empty field without quotes is NULL. Nil when malformed.
    def split_record(text)
      text = text.gsub(/\A[ \t\n\r\v\f]+|[ \t\n\r\v\f]+\z/, '')
      return unless text.start_with?('(')
      values, current, quoted, present = [], +'', false, false
      position = 1
      while (char = text[position])
        position += 1
        if char == '\\'
          current << (text[position] || return)
          position += 1
          present = true
        elsif char == '"'
          if quoted && text[position] == '"'
            current << '"'
            position += 1
          else
            quoted = !quoted
          end
          present = true
        elsif !quoted && (char == ',' || char == ')')
          values << (current if present)
          return (values if position == text.length) if char == ')'
          current, present = +'', false
        else
          current << char
          present = true
        end
      end
    end
  end
end

module JedNative
  module Types
    module_function
    def storage_value(type, value, composites = {})
      return nil if value.nil?
      return value if (value.instance_of?(Integer) && INTEGER_BITS.key?(type) || type == 'text' && value.instance_of?(String)) && !composites.key?(type)
      type = normalize(type)
      if type.end_with?('[]')
        elem = type[0...-2]
        elements = value.map { |v| storage_value(elem, v, composites) }
        return elements unless value.respond_to?(:dimensions) && (value.dimensions.length > 1 || value.lower_bound != 1)
        return {dims: value.dimensions, lbounds: value.lower_bounds, elements: elements}
      end
      if RANGES.key?(type)
        return :empty if value.empty
        return {lower: storage_value(value.element_type, value.lower, composites), upper: storage_value(value.element_type, value.upper, composites), lower_inc: value.lower_inc, upper_inc: value.upper_inc}
      end
      if (fields = composites[type])
        return value.to_s if fields.is_a?(EnumType)
        return fields.each_with_index.map { |field, index| storage_value(field[:type], value[index], composites) }
      end
      case base(type)
      when 'decimal' then value.to_s
      when 'date'
        value.days.infinite? ? (value.days.positive? ? (1 << 31) - 1 : -(1 << 31)) : value.days
      when 'timestamp', 'timestamptz'
        value.micros.infinite? ? (value.micros.positive? ? (1 << 63) - 1 : -(1 << 63)) : value.micros
      when 'interval' then [value.months, value.days, value.micros]
      when 'json', 'jsonpath' then value.to_s
      when 'jsonb' then json_storage_node(value.value)
      else value.is_a?(CompositeValue) ? value.to_a : value
      end
    end
    STORED_AS_IS = %w[i16 i32 i64 boolean text f32 f64].freeze
    private_constant :STORED_AS_IS
    def from_storage_value(type, value, composites = {})
      return nil if value.nil?
      # These canonical storage scalars already use the engine's value form.
      # Retain nominal-type precedence for callers supplying a type registry.
      case type
      when *STORED_AS_IS
        return value unless composites.key?(type)
      end
      type = normalize(type)
      if type.end_with?('[]')
        elem = type[0...-2]
        elements = value.is_a?(Hash) ? value.fetch(:elements) : value
        lower = value.is_a?(Hash) ? value.fetch(:lbounds, [1])[0] : 1
        elements = elements.map { |v| from_storage_value(elem, v, composites) } unless STORED_AS_IS.include?(elem) && !composites.key?(elem)
        return ArrayValue.new(elements, element_type: elem, lower_bound: lower, dimensions: value.is_a?(Hash) ? value[:dims] : nil, lower_bounds: value.is_a?(Hash) ? value[:lbounds] : nil)
      end
      if RANGES.key?(type)
        return RangeValue.new(nil, nil, element_type: RANGES[type], empty: true) if value == :empty
        return RangeValue.new(from_storage_value(RANGES[type], value[:lower], composites), from_storage_value(RANGES[type], value[:upper], composites), (value[:lower_inc] ? '[' : '(') + (value[:upper_inc] ? ']' : ')'), element_type: RANGES[type])
      end
      if (fields = composites[type])
        return fields.value(value) || raise(Error.new('XX001', "a stored value names no label of enum #{type}")) if fields.is_a?(EnumType)
        return CompositeValue.of(type, fields, fields.each_with_index.map { |field, index| from_storage_value(field[:type], value[index], composites) })
      end
      case base(type)
      when 'decimal' then Decimal.parse(value)
      when 'date' then DateValue.stored(value)
      when 'timestamp', 'timestamptz' then TimestampValue.stored(value, type == 'timestamptz')
      when 'interval' then IntervalValue.new(*value)
      when 'bytea' then Bytea.new(value)
      when 'uuid' then UUID.new(value)
      when 'json' then JsonValue.stored(value)
      when 'jsonb' then JsonValue.new(json_from_storage_node(value))
      when 'jsonpath' then JsonPathValue.parse(value)
      else value
      end
    end
    def json_storage_node(value)
      case value
      when nil then [:null]
      when true, false then [:bool, value]
      when Integer, Decimal then [:num, value.to_s]
      when String then [:str, value]
      when Array then [:arr, value.map { |v| json_storage_node(v) }]
      when Hash then [:obj, JsonValue.ordered_keys(value).map { |key| [key, json_storage_node(value[key])] }]
      end
    end
    def json_from_storage_node(node)
      case node[0]
      when :null then nil
      when :bool, :str then node[1]
      when :num then Decimal.parse(node[1])
      when :arr then node[1].map { |v| json_from_storage_node(v) }
      when :obj then node[1].to_h { |k, v| [k, json_from_storage_node(v)] }
      end
    end
  end
end

module JedNative
  module Types
    module_function
    ARRAY_SPACE = [' ', "\t", "\n", "\r", "\v", "\f"].freeze

    # PostgreSQL 18's array_in, step for step (array.md §7, error-fields.md §9.9.2): an optional
    # dimension decoration, then a token loop converting each element as it is read.
    def parse_array(source, element_type)
      text = source.to_s
      length = text.length
      index = 0
      malformed = ->(detail) { raise Error.new('22P02', "malformed array literal: \"#{text}\"", detail: detail) }
      skip_space = -> { index += 1 while index < length && ARRAY_SPACE.include?(text[index]) }
      read_bound = lambda do
        start = index
        index += 1 if ['+', '-'].include?(text[index])
        digits = index
        index += 1 while index < length && text[index].between?('0', '9')
        if index == digits
          index = start
          next nil
        end
        value = text[start...index].to_i
        raise Error.new('54000', 'array bound is out of integer range') unless value.between?(-2**31, 2**31 - 1)
        value
      end
      dimensions, lower_bounds = [], []
      loop do
        skip_space.call
        break unless text[index] == '['
        index += 1
        first = read_bound.call
        malformed.call('"[" must introduce explicitly-specified array dimensions.') unless first
        if text[index] == ':'
          index += 1
          upper = read_bound.call
          malformed.call('Missing array dimension value.') unless upper
          lower = first
        else
          lower, upper = 1, first
        end
        malformed.call('Missing "]" after array dimensions.') unless text[index] == ']'
        index += 1
        raise Error.new('2202E', 'upper bound cannot be less than lower bound') if upper < lower
        raise Error.new('54000', 'array upper bound is too large: 2147483647') if upper == 2**31 - 1
        raise Error.new('54000', 'array size exceeds the maximum allowed') if upper - lower + 1 > 2**31 - 1
        raise Error.new('22P02', 'number of array dimensions exceeds six') if dimensions.length >= 6
        dimensions << upper - lower + 1
        lower_bounds << lower
      end
      if dimensions.empty?
        malformed.call('Array value must start with "{" or dimension information.') unless text[index] == '{'
      else
        malformed.call('Missing "=" after array dimensions.') unless text[index] == '='
        index += 1
        skip_space.call
        malformed.call('Array contents must start with "{".') unless text[index] == '{'
      end
      declared = !dimensions.empty?
      dimension_error = lambda do
        malformed.call(declared ? 'Specified array dimensions do not match array contents.' : 'Multidimensional arrays must have sub-arrays with matching dimensions.')
      end
      # One token: :open, :close, :comma, or [:element, text, null].
      next_token = lambda do
        skip_space.call
        malformed.call('Unexpected end of input.') if index >= length
        char = text[index]
        case char
        when '{' then index += 1; next :open
        when '}' then index += 1; next :close
        when ',' then index += 1; next :comma
        end
        value = +''
        if char == '"'
          index += 1
          loop do
            malformed.call('Unexpected end of input.') if index >= length
            char = text[index]
            index += 1
            if char == '\\'
              malformed.call('Unexpected end of input.') if index >= length
              value << text[index]
              index += 1
            elsif char == '"'
              break
            else
              value << char
            end
          end
          skip_space.call
          malformed.call('Unexpected end of input.') if index >= length
          malformed.call('Incorrectly quoted array element.') unless [',', '{', '}'].include?(text[index])
          next [:element, value, false]
        end
        escaped_any, kept = false, 0
        loop do
          malformed.call('Unexpected end of input.') if index >= length
          char = text[index]
          break if char == ',' || char == '}'
          malformed.call('Unexpected "{" character.') if char == '{'
          malformed.call('Incorrectly quoted array element.') if char == '"'
          index += 1
          if char == '\\'
            malformed.call('Unexpected end of input.') if index >= length
            value << text[index]
            index += 1
            escaped_any = true
            kept = value.length
          else
            value << char
          end
        end
        value = value[0, kept] + value[kept..].sub(/[ \t\n\r\v\f]+\z/, '')
        [:element, value, !escaped_any && value.casecmp?('NULL')]
      end
      level, dimension_count = 0, dimensions.length
      lengths = dimensions.dup
      counts = []
      frozen, expect_delimiter = declared, false
      values = []
      loop do
        token = next_token.call
        case token
        when :open
          malformed.call('Unexpected "{" character.') if expect_delimiter
          raise Error.new('22P02', 'number of array dimensions exceeds six') if level >= 6
          level += 1
          counts[level - 1] = 0
          if level > dimension_count
            dimension_error.call if frozen
            dimension_count = level
          end
        when :close
          malformed.call('Unexpected "}" character.') if counts[level - 1].positive? && !expect_delimiter
          closed = counts[level - 1]
          level -= 1
          counts[level - 1] += 1 if level.positive?
          if lengths[level].nil?
            lengths[level] = closed
          elsif lengths[level] != closed
            dimension_error.call
          end
          expect_delimiter = true
          break if level.zero?
        when :comma
          malformed.call('Unexpected "," character.') unless expect_delimiter
          expect_delimiter = false
        else
          malformed.call('Unexpected array element.') if expect_delimiter
          _, value, null = token
          values << (null ? nil : block_given? ? yield(value) : cast(value, element_type))
          frozen = true
          dimension_error.call if level != dimension_count
          counts[level - 1] += 1
          expect_delimiter = true
        end
      end
      skip_space.call
      malformed.call('Junk after closing right brace.') if index < length
      return ArrayValue.new([], element_type: element_type, dimensions: [], lower_bounds: []) if values.empty?
      lower_bounds = [1] * lengths.length unless declared
      ArrayValue.new(values, element_type: element_type, dimensions: lengths, lower_bounds: lower_bounds)
    end
  end
end
