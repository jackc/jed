# frozen_string_literal: true

module JedNative
  # generate_series over integers, numeric and timestamps (functions.md §10).
  module SeriesForms
    TEMPORAL = %w[timestamp timestamptz interval].freeze

    module_function

    # The argument types of the timestamp forms, or nil for a numeric series.
    # A nil entry of types is a string literal or an untyped parameter, which
    # the typed arguments decide.
    def temporal_slots(types)
      raise Error.new('42883', 'function generate_series does not exist', hint: HostCallResolution::FUNCTION_NO_MATCH_HINT) unless types.length.between?(2, 4)
      return if types.length == 2 || types.length == 3 && (types & TEMPORAL).empty?
      bound = types.length == 3 && types.take(2).include?('timestamp') ? 'timestamp' : 'timestamptz'
      slots = [bound, bound, 'interval', 'text'].take(types.length)
      types.zip(slots) do |type, slot|
        next if [nil, 'unknown', 'null', slot].include?(type) || slot == 'text' && type == 'bpchar'
        raise Error.new('42883', 'function generate_series does not exist', hint: HostCallResolution::FUNCTION_NO_MATCH_HINT)
      end
      slots
    end

    def deferred?(node) = Types.untyped_string?(node)

    # The exact element count of an integer series, within the estimate domain.
    def count(first, last, step)
      return 0 if step.zero? || (last - first) * step < 0
      [(last - first) / step + 1, QueryPlans::MAX_ESTIMATE].min
    end

    # The estimate for plan-time bounds; nil when some bound is not a number
    # known at planning (estimator.md §7.2).
    def estimate(values)
      return unless values.all? { |value| value.is_a?(Integer) || value.is_a?(Decimal) }
      if values.any?(Decimal)
        # The integer rule over the values at the largest scale, when each fits i64.
        decimals = values.map { |value| Decimal.parse(value) }
        scale = decimals.map(&:scale).max
        values = decimals.map { |value| value.coefficient * 10**(scale - value.scale) }
        return unless values.all? { |value| value.between?(-(1 << 63), (1 << 63) - 1) }
      end
      count(*values)
    end
  end

  module GenerateSeries
    def generate_series(call)
      nodes = call[:args] || []
      arguments = nodes.map { |node| source_expression(node) }
      types = arguments.each_with_index.map { |argument, i| argument.type unless SeriesForms.deferred?(nodes[i]) }
      if (slots = SeriesForms.temporal_slots(types))
        arguments = adopt_series_slots(arguments, slots)
        rows = method(:timestamp_series)
        type = slots.first
      else
        type = numeric_series_type(arguments.map(&:type))
        rows = type == 'decimal' ? method(:decimal_series) : method(:integer_series)
      end
      values = arguments.map { |argument| evaluate(argument, []) }
      owner = query_memory_owner if @query_memory
      output = []
      unless values.any?(&:nil?)
        rows.call(*values) do |value|
          charge
          query_memory_add_row(owner, [value]) if owner
          output << [value]
        end
      end
      relation = Relation.new(columns: [{ name: 'generate_series', type: type }], rows: output)
      query_memory_attach(relation, owner) if owner
      relation
    end

    private

    def numeric_series_type(types)
      unless types.all? { |name| Types::INTEGER_BITS.key?(name) || %w[decimal unknown null].include?(name) }
        raise Error.new('42883', 'function generate_series does not exist', hint: HostCallResolution::FUNCTION_NO_MATCH_HINT)
      end
      Functions.series_type(types)
    end

    def adopt_series_slots(arguments, slots)
      arguments.zip(slots).map do |argument, slot|
        next argument if argument.type == slot || %w[unknown null].include?(argument.type) && argument.kind != :literal
        value = argument.kind == :literal ? argument.value : (next argument)
        Expression.new(kind: :literal, type: slot, value: value.nil? ? nil : cast_value(value, slot))
      end
    end

    def integer_series(first, last, step = 1)
      raise Error.new('22023', 'step size cannot equal zero') if step.zero?
      while step.positive? ? first <= last : first >= last
        yield first
        first += step
      end
    end

    # Each element is the previous plus step; the bound comparison and the
    # addition charge decimal_work (cost.md §3).
    def decimal_series(first, last, step = 1)
      first, last, step = [first, last, step].map { |value| cast_value(value, 'decimal') }
      raise Error.new('22023', 'step size cannot equal zero') if step.zero?
      loop do
        scalar_work(step.positive? ? '<=' : '>=', first, last)
        break unless step.positive? ? Types.compare(first, last) <= 0 : Types.compare(first, last) >= 0
        yield first
        scalar_work('+', first, step)
        first = Types.binary('+', first, step, type: 'decimal')
      end
    end

    # The element after each returned one is computed at once, so its range
    # error counts even when stop would have excluded it.
    def timestamp_series(first, last, step, zone = nil)
      zone &&= named_timezone(zone)
      sign = step <=> IntervalValue.new
      raise Error.new('22023', 'step size cannot equal zero') if sign.zero?
      while sign.positive? ? first <= last : first >= last
        yield first
        first = first.zoned ? shift_zoned_timestamp(first, step, zone: zone) : Types.datetime_binary('+', first, step)
      end
    end
  end

  module SeriesBindings
    def function(node, scope, wanted)
      return super unless node[:name] == 'generate_series'
      nodes = node[:args] || []
      types = nodes.map { |argument| expression(argument, scope) unless SeriesForms.deferred?(argument) }
      slots = SeriesForms.temporal_slots(types)
      types = nodes.each_with_index.map { |argument, i| expression(argument, scope, slots ? slots[i] : 'i64') }
      slots ? slots.first : Functions.series_type(types)
    end
  end
  ParameterBindings.prepend(SeriesBindings)
end
