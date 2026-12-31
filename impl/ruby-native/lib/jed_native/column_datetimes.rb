# frozen_string_literal: true

module JedNative
  # The dates and timestamps of a column program, as days and microseconds in Integers. An infinite value
  # is stored outside the finite range, so a run that meets one is left to the row lanes.
  class ColumnProgram
    DAY = TimestampValue::DAY
    DAYS = [-2_147_483_647, 2_147_483_646].freeze
    MICROS = [TimeZoneData::FIRST_MICROS, TimeZoneData::LAST_MICROS].freeze
    # Integers up to here are exact as an f64, which is what an interval is multiplied by.
    EXACT = (1 << 53) - 1

    # The parts whose value is a whole number, from `days` since 1970, or from `time` within the day.
    DAY_PARTS = {
      'day' => '::JedNative::DateValue.civil(%s)[2]', 'month' => '::JedNative::DateValue.civil(%s)[1]',
      'quarter' => '(::JedNative::DateValue.civil(%s)[1] - 1) / 3 + 1', 'dow' => '(%s + 4) %% 7', 'isodow' => '(%s + 3) %% 7 + 1'
    }.freeze
    TIME_PARTS = { 'hour' => '%s / 3600000000', 'minute' => '%s / 60000000 %% 60', 'microseconds' => '%s %% 60000000' }.freeze
    PART_DIGITS = 8
    TRUNCATIONS = { 'day' => DAY, 'hour' => 3_600_000_000, 'minute' => 60_000_000, 'second' => 1_000_000, 'milliseconds' => 1000 }.freeze

    # The first day of the span of `months` months that a day is in.
    def self.first_day(days, months)
      year, month = DateValue.civil(days)
      DateValue.from_parts(year, (month - 1).div(months) * months + 1, 1).days
    end
    SPANS = { 'month' => 1, 'quarter' => 3, 'year' => 12 }.freeze

    private

    # Replaces an instant by the wall time in the session's zone or a named one, or that by its instant,
    # for one unit.
    def zoned(code, to:, zone: nil)
      raise Unsupported unless @calls
      line("#{@work} += 1")
      line("#{code} = #{engine_call("#{to == :wall ? 'wall_micros' : 'instant_micros'}(#{[code, *zone].join(', ')})")}")
    end

    # AT TIME ZONE with a constant zone.
    def at_time_zone(expression, depth)
      zone, source = expression.args
      raise Unsupported unless zone.kind == :literal && zone.type == 'text' && zone.value.is_a?(String) && %w[timestamp timestamptz].include?(source.type)
      operand = loaded(source, depth + 1)
      name = strict(operand) do |result|
        finite(operand.code, MICROS)
        assign(result, operand.code).tap { |code| zoned(code, to: source.type == 'timestamptz' ? :wall : :instant, zone: constant(zone.value)) }
      end
      Value.new(code: name, form: :integer, scale: 0, nullable: operand.nullable)
    end

    def finite(code, range) = line("return if #{code} < #{constant(range[0])} || #{code} > #{constant(range[1])}")

    # A date or timestamp and a whole number of days or an interval without months, or two dates.
    def datetime_arithmetic(expression, depth)
      operator, (left, right) = expression.value, expression.args
      raise Unsupported unless %w[+ -].include?(operator)
      instants = %w[date timestamp timestamptz]
      left, right = right, left if operator == '+' && !instants.include?(left.type)
      raise Unsupported unless instants.include?(left.type)
      return interval_shift(operator, left, right, depth) if right.type == 'interval' && %w[timestamp timestamptz].include?(expression.type)
      dates = right.type == 'date' && operator == '-' && expression.type == 'i32'
      raise Unsupported unless left.type == 'date' && (dates || INTEGER_DIGITS.key?(right.type) && expression.type == 'date')
      day, other = loaded(left, depth + 1), loaded(right, depth + 1)
      name = strict(day, other) do |result|
        finite(day.code, DAYS)
        finite(other.code, DAYS) if dates
        assign(result, "#{day.code} #{operator} #{other.code}").tap { |code| dates ? in_range(code, 'i32') : finite(code, DAYS) }
      end
      Value.new(code: name, form: :integer, scale: 0, digits: (INTEGER_DIGITS['i32'] if dates), nullable: nullable?(day, other))
    end

    def interval_shift(operator, left, right, depth)
      base = loaded(left, depth + 1)
      unit, factor = interval_product(right, depth + 1)
      operands = [base, factor].compact
      by_wall = left.type == 'timestamptz'
      name = strict(*operands) do |result|
        start = left.type == 'date' ? "#{base.code} * #{DAY}" : base.code
        code = assign(result, start)
        finite(code, MICROS)
        [[unit.days, DAY], [unit.micros, 1]].each do |amount, size|
          next if amount.zero?
          if factor
            step = local("#{factor.code} * #{constant(amount)}")
            line("return if #{step} > #{EXACT} || #{step} < -#{EXACT}")
            in_range(step, 'i32') if size == DAY
          end
          # Days are added to the wall time, and none cost nothing.
          line("if #{step} != 0") if by_wall && size == DAY && factor
          zoned(code, to: :wall) if by_wall && size == DAY
          line("#{code} #{operator}= #{factor ? "#{step}#{" * #{DAY}" if size == DAY}" : constant(amount * size)}")
          finite(code, MICROS)
          next unless by_wall && size == DAY
          line("#{code} = #{engine_call("instant_micros(#{code})")}")
          line('end') if factor
        end
        code
      end
      Value.new(code: name, form: :integer, scale: 0, nullable: nullable?(*operands))
    end

    # A literal interval, or one times an integer.
    def interval_product(expression, depth)
      return [whole_interval(expression), nil] if expression.kind == :literal
      raise Unsupported unless expression.kind == :binary && expression.value == '*'
      visit(expression, depth)
      owe
      unit, factor = expression.args.partition { |argument| argument.type == 'interval' }.map(&:first)
      raise Unsupported unless unit&.kind == :literal && factor
      if factor.kind == :cast && factor.type == 'f64' && !factor.extra&.dig(:type_mod)
        visit(factor, depth)
        owe
        factor = factor.args.first
      end
      raise Unsupported unless INTEGER_DIGITS.key?(factor.type)
      value = loaded(factor, depth + 1)
      guarded(value) { line("return if #{value.code} > #{EXACT} || #{value.code} < -#{EXACT}") } if factor.type == 'i64'
      [whole_interval(unit), value]
    end

    def whole_interval(literal)
      value = literal.value
      raise Unsupported unless value.instance_of?(IntervalValue) && value.months.zero? && value.micros.abs <= EXACT
      value
    end

    def unit_of(argument, truncate: false)
      raise Unsupported unless argument.kind == :literal && argument.value.is_a?(String)
      Functions.datetime_unit(argument.value, truncate: truncate)
    rescue Error
      raise Unsupported
    end

    def date_part(expression, depth)
      unit, source = expression.args
      raise Unsupported unless expression.type == 'decimal' && %w[date timestamp timestamptz].include?(source.type)
      unit = unit_of(unit)
      raise Unsupported unless DAY_PARTS.key?(unit) || unit == 'year' || source.type != 'date' && TIME_PARTS.key?(unit)
      read = loaded(source, depth + 1)
      name = strict(read) do |result|
        finite(read.code, source.type == 'date' ? DAYS : MICROS)
        time = read.code
        zoned(time = local(time), to: :wall) if source.type == 'timestamptz'
        next assign(result, format(TIME_PARTS[unit], local("#{time} % #{DAY}"))) if TIME_PARTS.key?(unit)
        days = source.type == 'date' ? time : local("#{time}.div(#{DAY})")
        next assign(result, format(DAY_PARTS[unit], days)) unless unit == 'year'
        # There is no year zero.
        assign(result, "::JedNative::DateValue.civil(#{days})[0]").tap { |year| line("#{year} -= 1 if #{year} <= 0") }
      end
      Value.new(code: name, form: :decimal, scale: 0, digits: PART_DIGITS, nullable: read.nullable)
    end

    def date_trunc(expression, depth)
      unit, source = expression.args
      raise Unsupported unless expression.args.length == 2 && expression.type == source.type && %w[timestamp timestamptz].include?(source.type)
      unit = unit_of(unit, truncate: true)
      raise Unsupported unless TRUNCATIONS.key?(unit) || SPANS.key?(unit) || unit == 'week'
      read = loaded(source, depth + 1)
      name = strict(read) do |result|
        finite(read.code, MICROS)
        time = read.code
        zoned(time = local(time), to: :wall) if source.type == 'timestamptz'
        if TRUNCATIONS.key?(unit)
          code = assign(result, "#{time} - #{time} % #{TRUNCATIONS[unit]}")
        else
          days = local("#{time}.div(#{DAY})")
          first = case unit
                  when 'week' then "#{days} - (#{days} + 3) % 7"
                  when 'month' then "#{days} - ::JedNative::DateValue.civil(#{days})[2] + 1"
                  else "::JedNative::ColumnProgram.first_day(#{days}, #{SPANS[unit]})"
                  end
          code = assign(result, "(#{first}) * #{DAY}")
        end
        finite(code, MICROS)
        line("#{code} = #{engine_call("instant_micros(#{code})")}") if source.type == 'timestamptz'
        code
      end
      Value.new(code: name, form: :integer, scale: 0, nullable: read.nullable)
    end

    # Between a date and a timestamp, or from either to the other kind of timestamp.
    def datetime_cast(operand, source, target)
      raise Unsupported unless [source, target].all? { |type| %w[date timestamp timestamptz].include?(type) } && source != target
      name = strict(operand) do |result|
        finite(operand.code, source == 'date' ? DAYS : MICROS)
        time = source == 'date' ? local("#{operand.code} * #{DAY}") : operand.code
        finite(time, MICROS) if source == 'date'
        zoned(time = local(time), to: source == 'timestamptz' ? :wall : :instant) if [source, target].include?('timestamptz')
        assign(result, target == 'date' ? "#{time}.div(#{DAY})" : time)
      end
      Value.new(code: name, form: :integer, scale: 0, nullable: operand.nullable)
    end
  end
end
