# frozen_string_literal: true

module JedNative
  # The engine's `time` rules (spec/design/time.md): a string literal adapts to the sibling of a time
  # operand (an interval for +, a time for −), the arithmetic result types (§6, everything else 42883),
  # the session-zone timestamptz → time cast (§7) and time(p) rounding (§4).
  module TimeEngine
    def contextual_binary(op, left, right)
      if %w[+ -].include?(op)
        [[left, right], [right, left]].each do |literal, other|
          next unless literal.kind == :literal && literal.extra&.dig(:untyped) && literal.value.is_a?(String)
          next unless other.type == 'time'

          target = op == '+' ? 'interval' : 'time'
          literal.value = cast_value(literal.value, target)
          literal.type = target
        end
      end
      super
    end

    # EXTRACT's field is checked against its source type while resolving (grammar.md §50); date_part's
    # unit is a value, read per row.
    EXTRACT_SAMPLES = {
      'date' => DateValue.new(0), 'time' => TimeValue.new(0), 'interval' => IntervalValue.new(0, 0, 0), 'timestamp' => TimestampValue.new(0),
      'timestamptz' => Types.from_storage_value('timestamptz', 0)
    }.freeze

    def validate_extract_field(args)
      field, source = args
      sample = EXTRACT_SAMPLES[source.type]
      return unless sample && field.kind == :literal
      # The zone fields are a timestamptz's alone, and read the session's zone.
      return if source.type == 'timestamptz' && field.value.to_s.downcase.match?(/\Atimezone(\z|_h|_m)/)
      Functions.call('extract', [field.value, sample])
    end

    def binary_type(op, left, right)
      if [left, right].none? { |type| %w[unknown null].include?(type) } && %w[+ - * / %].include?(op) && [left, right].include?('time')
        return 'interval' if op == '-' && left == 'time' && right == 'time'
        return 'time' if %w[+ -].include?(op) && left == 'time' && right == 'interval'
        return 'time' if op == '+' && left == 'interval' && right == 'time'
        return 'timestamp' if op == '+' && [left, right].sort == %w[date time]

        raise Error.new('42883', "operator does not exist: #{left} #{op} #{right}")
      end
      super
    end

    def cast_value(value, type, source_type: nil)
      if value.is_a?(TimestampValue) && value.zoned && !value.micros.is_a?(Float) && Types.base(type) == 'time'
        charge_checked
        return TimeValue.new(resolve_timezone.instant_to_local(value.micros) % TimeValue::DAY)
      end
      super
    end

    private

    def explicit_modifier(value, type, modifier)
      if type == 'time' && value.is_a?(TimeValue)
        precision = modifier.is_a?(Hash) ? modifier[:precision] : Array(modifier).first
        return precision ? TimeValue.new(TimeValue.round(value.micros, [precision, 6].min)) : value
      end
      super
    end
  end
  Engine.prepend(TimeEngine)
end
