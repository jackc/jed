# frozen_string_literal: true

require 'strscan'

module JedNative
  # PostgreSQL's interval_in (spec/design/interval.md §3): the text is split into fields, the fields
  # are read right to left, and only text that this finds malformed is read as ISO 8601. A field's
  # fraction is an integer numerator over FRACTION, so no result depends on a float.
  module IntervalParser
    I32 = (-(1 << 31)..(1 << 31) - 1).freeze
    I64 = (-(1 << 63)..(1 << 63) - 1).freeze
    FRACTION_DIGITS = 25
    FRACTION = 10**FRACTION_DIGITS
    SECOND = 1_000_000
    MINUTE = 60 * SECOND
    HOUR = 60 * MINUTE
    DAY = 24 * HOUR
    MAX_FIELDS = 25
    MAX_FIELD_BYTES = 256
    ISO_LIMIT = 10**15

    UNITS = {
      millennium: %w[mil millennia millennium mils], century: %w[c cent centuries century],
      decade: %w[dec decade decades decs], year: %w[y year years yr yrs],
      month: %w[mon mons month months], week: %w[w week weeks], day: %w[d day days],
      hour: %w[h hour hours hr hrs], minute: %w[min mins minute minutes mm],
      second: %w[s sec second seconds secs], millisecond: %w[ms msec msecond mseconds msecs],
      microsecond: %w[us usec usecond useconds usecs],
      # units of other datetime functions, which no number may precede
      unusable: %w[qtr quarter timezone dow doy isodow isoyear j jd julian]
    }.flat_map { |unit, words| words.map { |word| [word, unit] } }.to_h.freeze
    # PostgreSQL compares at most ten letters of a word.
    LONG_UNITS = { 'millennium' => :millennium, 'millisecon' => :millisecond, 'microsecon' => :microsecond }.freeze
    # The date keywords: a word that is one of these does not run on into a following digit or '+'.
    DATE_KEYWORDS = %w[
      at on infinity allballs epoch now today tomorrow yesterday d dow doy h isodow isoyear j jd julian
      m mm s y ad am apr april aug august bc dec december dst feb february fri friday jan january jul july jun june
      mar march may mon monday nov november oct october pm sat saturday sep sept september sun sunday t
      thu thur thurs thursday tue tues tuesday wed wednesday weds
    ].to_h { |word| [word, true] }.freeze

    YEAR_SCALES = { year: 1, decade: 10, century: 100, millennium: 1000 }.freeze
    MICRO_SCALES = { microsecond: 1, millisecond: 1000, second: SECOND, minute: MINUTE, hour: HOUR }.freeze
    DATE_FIELDS = %i[year month day].freeze
    TIME_FIELDS = %i[hour minute second millisecond microsecond].freeze
    SECOND_FIELDS = %i[second millisecond microsecond].freeze

    # The running totals of the fields. Each addition is checked, so the first field out of range in
    # reading order is the one reported.
    class Totals
      attr_reader :micros

      def initialize
        @years = @months = @days = @micros = 0
      end

      def add_years(value, scale, fraction)
        @years = i32(@years + i32(i32(value) * scale))
        whole, rest = (fraction * scale * 12).abs.divmod(FRACTION)
        whole += 1 if rest * 2 > FRACTION || rest * 2 == FRACTION && whole.odd?
        @months = i32(@months + (fraction.negative? ? -whole : whole))
      end

      def add_months(value, fraction)
        @months = i32(@months + i32(value))
        add_day_fraction(fraction * 30)
      end

      def add_days(value, scale, fraction)
        @days = i32(@days + i32(i32(value) * scale))
        add_day_fraction(fraction * scale)
      end

      def add_micros(value, scale, fraction)
        @micros = i64(@micros + i64(value * scale))
        add_micro_fraction(fraction * scale)
      end

      # A time replaces the micros of the fields to its right, as in PostgreSQL.
      def micros=(value)
        @micros = i64(value)
      end

      def negate
        [@years, @months, @days].each { |value| i32(-value) }
        i64(-@micros)
        @years, @months, @days, @micros = -@years, -@months, -@days, -@micros
      end

      def interval = IntervalValue.new(@years * 12 + @months, @days, @micros)

      private

      def add_day_fraction(numerator)
        whole = numerator.abs / FRACTION
        whole = -whole if numerator.negative?
        @days = i32(@days + whole)
        add_micro_fraction((numerator - whole * FRACTION) * DAY)
      end

      def add_micro_fraction(numerator)
        micros = (numerator.abs * 2 + FRACTION) / (FRACTION * 2)
        @micros = i64(@micros + (numerator.negative? ? -micros : micros))
      end

      def i32(value) = I32.cover?(value) ? value : IntervalParser.out_of_range
      def i64(value) = I64.cover?(value) ? value : IntervalParser.out_of_range
    end

    module_function

    # `fields` names the qualifier the text is read under (interval.md §6.1).
    def parse(input, fields: nil)
      return input if input.is_a?(IntervalValue)
      bytes = input.to_s.b
      begin
        read_fields(split(bytes), fields)
      rescue Error => error
        raise unless error.sqlstate == '22007'
        read_iso(bytes)
      end.interval
    end

    def validate(months, days, micros)
      raise Error.new('22008', 'interval out of range') if months < I32.begin || months > I32.end || days < I32.begin || days > I32.end || micros < I64.begin || micros > I64.end
    end

    def malformed = raise(Error.new('22007', 'invalid input syntax for type interval'))
    def out_of_range = raise(Error.new('22008', 'interval field value out of range'))

    # PostgreSQL's ParseDateTime: the text as [kind, text] fields.
    def split(bytes)
      scanner = StringScanner.new(bytes)
      fields = []
      used = 0
      until scanner.eos?
        next if scanner.skip(/\s+/)
        malformed if fields.length == MAX_FIELDS
        field = next_field(scanner)
        unless field
          # any other punctuation only separates fields
          scanner.skip(/[[:punct:]]/) || malformed
          next
        end
        used += field[1].length + 1
        malformed if used > MAX_FIELD_BYTES
        fields << field
      end
      fields
    end

    def next_field(scanner)
      if (text = scanner.scan(/\d+:[\d:.]*/)) then [:time, text]
      elsif (text = scanner.scan(%r{\d+([-/.])\d+(?:\1(?:\d|\1)*)?}))
        [text.count('.') == 1 && !text.match?(%r{[-/]}) ? :number : :date, text]
      elsif (text = scanner.scan(%r{\d+([-/.])(?:[a-zA-Z0-9]|\1)*})) then [:date, text.downcase]
      elsif (text = scanner.scan(/\d+|\.\d*/)) then [:number, text]
      elsif (text = scanner.scan(/[a-zA-Z]+/))
        text = text.downcase
        runs_on = scanner.match?(%r{[-/.]}) || scanner.match?(/[+\d]/) && !DATE_KEYWORDS.key?(text)
        runs_on ? [:date, text + scanner.scan(%r{[-+/_.:a-zA-Z0-9]+}).downcase] : [:word, text]
      elsif (sign = scanner.scan(/[-+]/))
        scanner.skip(/\s+/)
        if (text = scanner.scan(/\d[-\d:.]*/)) then [:signed, sign + text]
        elsif (text = scanner.scan(/[a-zA-Z]+/)) then [:word, sign + text.downcase]
        else malformed
        end
      end
    end

    # PostgreSQL's DecodeInterval. `unit` is what a number takes when no unit word was met since.
    def read_fields(fields, qualifier)
      totals = Totals.new
      least = qualifier ? qualifier.split.last.to_sym : :second
      minutes_first = qualifier == 'minute to second'
      seen = {}
      unit = nil
      unit_waits = ago = infinite = false
      (fields.length - 1).downto(0) do |index|
        kind, text = fields[index]
        claimed = []
        if (micros = time_field(kind, text, minutes_first))
          totals.micros = micros
          claimed = TIME_FIELDS
          unit = :day
          unit_waits = false
        elsif kind == :word
          malformed if unit_waits
          if text == 'ago'
            malformed unless index == fields.length - 1
            ago = true
            unit = :unusable
          elsif %w[at on].include?(text)
            unit = nil
          elsif text.end_with?('infinity') && index == fields.length - 1
            # No interval is infinite here, but a field to the left may be out of range first.
            infinite = true
            claimed = DATE_FIELDS + TIME_FIELDS
          else
            unit = LONG_UNITS[text[0, 10]] || UNITS[text] || malformed
            unit_waits = true
          end
        else
          unit, claimed = number_field(text, unit || least, totals)
          unit_waits = false
        end
        malformed if claimed.any? { |field| seen[field] }
        claimed.each { |field| seen[field] = true }
      end
      malformed if seen.empty? || unit_waits || infinite
      totals.negate if ago
      totals
    end

    # The micros of a time field, nil when the field is not a time. A signed field that does not read
    # as a time is a number.
    def time_field(kind, text, minutes_first)
      return clock(text, minutes_first) if kind == :time
      return unless kind == :signed && text.include?(':')
      begin
        micros = clock(text[1..], minutes_first)
      rescue Error
        return
      end
      text.start_with?('-') ? -micros : micros
    end

    # PostgreSQL's DecodeTimeForInterval: H:M, H:M:S[.f] or M:S.f.
    def clock(text, minutes_first)
      hour, rest = leading_integer(text)
      malformed unless rest.start_with?(':')
      minute, rest = leading_integer(rest[1..], I32)
      second = micros = 0
      if rest.empty? ? minutes_first : rest.start_with?('.')
        micros = second_fraction(rest) unless rest.empty?
        out_of_range unless I32.cover?(hour)
        hour, minute, second = 0, hour, minute
      elsif rest.start_with?(':')
        second, rest = leading_integer(rest[1..], I32)
        micros = second_fraction(rest) unless rest.empty?
      elsif !rest.empty?
        malformed
      end
      out_of_range unless hour >= 0 && minute.between?(0, 59) && second.between?(0, 60)
      total = hour * HOUR + minute * MINUTE + second * SECOND + micros
      I64.cover?(total) ? total : out_of_range
    end

    def second_fraction(text)
      malformed unless text.match?(/\A\.\d*\z/)
      digits = text[1..]
      digits.ljust(6, '0')[0, 6].to_i + (digits.length > 6 && digits[6] >= '5' ? 1 : 0)
    end

    # C's strtol: the integer the text starts with (0 without one) and what follows it.
    def leading_integer(text, range = I64)
      match = /\A[-+]?\d+/.match(text)
      return [0, text] unless match
      value = match[0].to_i
      [range.cover?(value) ? value : out_of_range, match.post_match]
    end

    # Adds a number in `unit` to the totals; returns the unit of a unitless number to its left and
    # the fields it claims.
    def number_field(text, unit, totals)
      value, rest = leading_integer(text)
      fraction = 0
      if rest.start_with?('-')
        months, rest = leading_integer(rest[1..], I32)
        out_of_range unless months.between?(0, 11)
        malformed unless rest.empty?
        unit = :month
        value = value * 12 + (text.start_with?('-') ? -months : months)
        out_of_range unless I64.cover?(value)
      elsif rest.start_with?('.')
        malformed unless rest.match?(/\A\.\d*\z/)
        fraction = fraction_of(rest[1..])
        fraction = -fraction if text.start_with?('-')
      elsif !rest.empty?
        malformed
      end
      add(totals, unit, value, fraction)
      [unit == :hour ? :day : unit, unit == :second && fraction != 0 ? SECOND_FIELDS : [unit]]
    end

    def add(totals, unit, value, fraction)
      if (scale = MICRO_SCALES[unit]) then totals.add_micros(value, scale, fraction)
      elsif (scale = YEAR_SCALES[unit]) then totals.add_years(value, scale, fraction)
      elsif unit == :month then totals.add_months(value, fraction)
      elsif unit == :week then totals.add_days(value, 7, fraction)
      elsif unit == :day then totals.add_days(value, 1, fraction)
      else malformed
      end
    end

    # A fraction whose nonzero digits all lie past the last one kept is still a fraction: it decides
    # which fields the seconds claim.
    def fraction_of(digits)
      numerator = digits.ljust(FRACTION_DIGITS, '0')[0, FRACTION_DIGITS].to_i
      numerator.zero? && digits.match?(/[1-9]/) ? 1 : numerator
    end

    ISO_DATE_UNITS = { 'Y' => :year, 'M' => :month, 'W' => :week, 'D' => :day }.freeze
    ISO_TIME_UNITS = { 'H' => :hour, 'M' => :minute, 'S' => :second }.freeze

    # PostgreSQL's DecodeISO8601Interval over the whole, untrimmed text.
    def read_iso(bytes)
      malformed unless bytes.length > 1 && bytes.start_with?('P')
      scanner = StringScanner.new(bytes)
      scanner.skip(/P/)
      totals = Totals.new
      date = true
      designated = false
      until scanner.eos?
        if scanner.skip(/T/)
          date = designated = false
          next
        end
        width = scanner.check(/-?\d*/).delete('-').length
        value, fraction = iso_number(scanner)
        designator = scanner.getch
        if (unit = (date ? ISO_DATE_UNITS : ISO_TIME_UNITS)[designator])
          add(totals, unit, value, fraction)
          designated = true
        else
          malformed if designated
          return totals if date ? iso_date(scanner, totals, value, fraction, width, designator) : iso_time(scanner, totals, value, fraction, width, designator)
          date = designated = false
        end
      end
      totals
    end

    # The alternative format's date, whose first number is read: true at the end of the text, false
    # when a time follows.
    def iso_date(scanner, totals, value, fraction, width, designator)
      malformed unless [nil, 'T', '-'].include?(designator)
      if designator != '-' && width == 8
        totals.add_years(value.quo(10_000).truncate, 1, 0)
        totals.add_months(value.quo(100).truncate.remainder(100), 0)
        totals.add_days(value.remainder(100), 1, fraction)
        return designator.nil?
      end
      totals.add_years(value, 1, fraction)
      return designator.nil? unless designator == '-'
      totals.add_months(*iso_number(scanner))
      return true if scanner.eos?
      return false if scanner.skip(/T/)
      malformed unless scanner.skip(/-/)
      day, fraction = iso_number(scanner)
      totals.add_days(day, 1, fraction)
      return true if scanner.eos?
      scanner.skip(/T/) ? false : malformed
    end

    # The alternative format's time, which is always the end of the text.
    def iso_time(scanner, totals, value, fraction, width, designator)
      malformed unless [nil, ':'].include?(designator)
      if designator.nil? && width == 6
        totals.add_micros(value.quo(10_000).truncate, HOUR, 0)
        totals.add_micros(value.quo(100).truncate.remainder(100), MINUTE, 0)
        totals.add_micros(value.remainder(100), SECOND, 0)
        # PostgreSQL adds the fraction of the basic format as microseconds.
        totals.add_micros(0, 1, fraction)
        return true
      end
      totals.add_micros(value, HOUR, fraction)
      return true unless designator
      value, fraction = iso_number(scanner)
      totals.add_micros(value, MINUTE, fraction)
      return true if scanner.eos?
      malformed unless scanner.skip(/:/)
      value, fraction = iso_number(scanner)
      totals.add_micros(value, SECOND, fraction)
      scanner.eos? || malformed
    end

    # PostgreSQL's ParseISO8601Number, a number as C's strtod reads it: [integer part, fraction].
    def iso_number(scanner)
      malformed unless scanner.check(/[-.\d]/)
      negative = scanner.skip(/-/)
      out_of_range if scanner.check(/inf|nan/i)
      value, fraction = scanner.check(/0x\.?\h/i) ? iso_hexadecimal(scanner) : iso_decimal(scanner)
      negative ? [-value, -fraction] : [value, fraction]
    end

    def iso_decimal(scanner)
      mantissa = scanner.scan(/\d+(?:\.\d*)?|\.\d+/) || malformed
      exponent = scanner.scan(/e[-+]?\d+/i)
      whole, fraction = mantissa.split('.')
      digits = "#{whole}#{fraction}".sub(/\A0+/, '')
      return [0, 0] if digits.empty?
      scale = (exponent ? exponent[1..].to_i : 0) - fraction.to_s.length
      lead = digits.length - 1 + scale
      # beyond the range of a double, which strtod reports; bounded before any power of ten is formed
      malformed if lead > 308 || lead < -308
      value = digits.to_i * 10r**scale
      malformed if value >= 2**1024 - 2**970 || value <= 2r**-1022 - 2r**-1076
      out_of_range if value > ISO_LIMIT
      point = digits.length + scale
      point.negative? ? [0, fraction_of('0' * [-point, FRACTION_DIGITS].min + digits)] : [value.truncate, fraction_of(digits[point..].to_s)]
    end

    def iso_hexadecimal(scanner)
      scanner.skip(/0x/i)
      whole = scanner.scan(/\h*/)
      fraction = scanner.skip(/\./) ? scanner.scan(/\h*/) : ''
      exponent = scanner.scan(/p[-+]?\d+/i)
      bits = "#{whole}#{fraction}".to_i(16)
      return [0, 0] if bits.zero?
      scale = (exponent ? exponent[1..].to_i : 0) - 4 * fraction.length
      lead = bits.bit_length - 1 + scale
      malformed if lead > 1023 || lead < -1075
      value = bits * 2r**scale
      exact = (value * 2**1074).denominator == 1
      malformed if value >= 2**1024 - 2**970 || !exact && value < 2r**-1022 - 2r**-1076
      out_of_range if value > ISO_LIMIT
      whole = value.truncate
      # the fraction to 64 bits
      [whole, ((value - whole) * 2**64).truncate * FRACTION >> 64]
    end
  end
end
