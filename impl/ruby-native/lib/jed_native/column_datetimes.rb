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

    private

    def finite(code, range) = line("return if #{code} < #{constant(range[0])} || #{code} > #{constant(range[1])}")

    # A date or timestamp and a whole number of days or an interval without months, or two dates.
    def datetime_arithmetic(expression, depth)
      operator, (left, right) = expression.value, expression.args
      raise Unsupported unless %w[+ -].include?(operator)
      left, right = right, left if operator == '+' && !%w[date timestamp].include?(left.type)
      raise Unsupported unless %w[date timestamp].include?(left.type)
      return interval_shift(operator, left, right, depth) if right.type == 'interval' && expression.type == 'timestamp'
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
            line("#{code} #{operator}= #{step}#{" * #{DAY}" if size == DAY}")
          else
            line("#{code} #{operator}= #{constant(amount * size)}")
          end
          finite(code, MICROS)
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
      raise Unsupported unless expression.type == 'decimal' && %w[date timestamp].include?(source.type)
      unit = unit_of(unit)
      raise Unsupported unless DAY_PARTS.key?(unit) || unit == 'year' || source.type == 'timestamp' && TIME_PARTS.key?(unit)
      read = loaded(source, depth + 1)
      name = strict(read) do |result|
        finite(read.code, source.type == 'date' ? DAYS : MICROS)
        next assign(result, format(TIME_PARTS[unit], local("#{read.code} % #{DAY}"))) if TIME_PARTS.key?(unit)
        days = source.type == 'date' ? read.code : local("#{read.code}.div(#{DAY})")
        next assign(result, format(DAY_PARTS[unit], days)) unless unit == 'year'
        # There is no year zero.
        assign(result, "::JedNative::DateValue.civil(#{days})[0]").tap { |year| line("#{year} -= 1 if #{year} <= 0") }
      end
      Value.new(code: name, form: :decimal, scale: 0, digits: PART_DIGITS, nullable: read.nullable)
    end

    def date_trunc(expression, depth)
      unit, source = expression.args
      raise Unsupported unless expression.args.length == 2 && expression.type == 'timestamp' && source.type == 'timestamp'
      unit = unit_of(unit, truncate: true)
      raise Unsupported unless TRUNCATIONS.key?(unit) || unit == 'month'
      read = loaded(source, depth + 1)
      name = strict(read) do |result|
        finite(read.code, MICROS)
        if unit == 'month'
          days = local("#{read.code}.div(#{DAY})")
          code = assign(result, "(#{days} - ::JedNative::DateValue.civil(#{days})[2] + 1) * #{DAY}")
        else
          code = assign(result, "#{read.code} - #{read.code} % #{TRUNCATIONS[unit]}")
        end
        code.tap { finite(code, MICROS) }
      end
      Value.new(code: name, form: :integer, scale: 0, nullable: read.nullable)
    end

    # Between a date and a timestamp.
    def datetime_cast(operand, source, target)
      raise Unsupported unless [source, target].sort == %w[date timestamp]
      name = strict(operand) do |result|
        finite(operand.code, source == 'date' ? DAYS : MICROS)
        next assign(result, "#{operand.code}.div(#{DAY})") if target == 'date'
        assign(result, "#{operand.code} * #{DAY}").tap { |code| finite(code, MICROS) }
      end
      Value.new(code: name, form: :integer, scale: 0, nullable: operand.nullable)
    end
  end
end
