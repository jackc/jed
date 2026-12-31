# frozen_string_literal: true

module JedNative
  # The running value of one aggregate over one group or window frame. Grouped
  # queries and window frames fold through the same states, so a row costs the
  # same work in both.
  module AggregateStates
    # +add+ folds the argument values of one row. +result+ reads the value so
    # far and leaves the state ready for more rows. +remove+, where the aggregate
    # has an exact inverse, takes the oldest row back out and answers false when
    # the frame must be folded again. +pack+ answers the running value as a list
    # of values and +load+ takes one back; an aggregate that keeps its inputs
    # has neither.
    AggregateState = Struct.new(:add, :result, :remove, :pack, :load)

    def aggregate_state(expression, _group = [])
      name = expression.value
      case name
      when 'count', 'count_star' then count_state
      when 'sum', 'avg' then sum_state(expression)
      when 'min', 'max' then extreme_state(name)
      when 'bool_and', 'every' then reducing_state { |state, value| state && value }
      when 'bool_or' then reducing_state { |state, value| state || value }
      when 'bit_and' then reducing_state { |state, value| state & value }
      when 'bit_or' then reducing_state { |state, value| state | value }
      when 'bit_xor' then reducing_state { |state, value| state ^ value }
      when 'array_agg' then array_state(expression)
      when 'string_agg' then string_state(expression)
      when *AggregateExecution::MOMENTS
        expression.type == 'decimal' ? decimal_moment_state(name) : float_moment_state(name)
      when *AggregateExecution::PAIRS then pair_moment_state(name)
      when /\Ajsonb?_agg/ then json_array_state(expression)
      when /\Ajsonb?_object_agg/ then json_object_state(expression)
      else raise Error.new('0A000', "aggregate #{name} is not implemented")
      end
    end

    private

    def count_state
      count = 0
      AggregateState.new(->(values) { count += 1 unless values[0].nil? }, -> { count },
                         ->(values) { count -= 1 unless values[0].nil?; true },
                         -> { [count] }, ->(packed) { count = packed[0] })
    end

    def sum_state(expression)
      type = expression.type
      return float_sum_state(expression) if %w[f32 f64].include?(type)
      total = nil
      count = 0
      add = lambda do |values|
        value = values[0]
        next if value.nil?
        count += 1
        if value.is_a?(IntervalValue)
          total = (total || IntervalValue.new) + value
        else
          total = sum_fold(total || cast_value(0, type), cast_value(value, type), type)
        end
      end
      result = lambda do
        next if total.nil?
        next expression.value == 'sum' ? total : total * (1.0 / count) if total.is_a?(IntervalValue)
        sum_result(expression, total, count)
      end
      average = expression.value == 'avg'
      pack = -> { [total, average ? count : count.positive?] }
      load = lambda do |packed|
        total, count = packed
        count = count ? 1 : 0 unless average
      end
      AggregateState.new(add, result, nil, pack, load)
    end

    FLOAT_SUM_START = [0.0, 0, false, false, false].freeze

    def float_sum_state(expression)
      state = FLOAT_SUM_START.dup
      add = ->(values) { float_sum_add(state, values[0].to_f, expression.type) unless values[0].nil? }
      AggregateState.new(add, -> { float_sum_result(state, expression) }, nil, -> { state.dup }, ->(packed) { state = packed.to_a.dup })
    end

    # +state+ is the finite total, the row count and whether NaN, Infinity and
    # -Infinity were seen (float.md §7).
    def float_sum_add(state, value, type)
      state[1] += 1
      if value.finite?
        total = state[0] + value
        state[0] = type == 'f32' ? [total].pack('e').unpack1('e') : total
      else
        state[value.nan? ? 2 : value.positive? ? 3 : 4] = true
      end
    end

    # A special value decides the result before an overflow of the finite total.
    def float_sum_result(state, expression)
      total, count, nan, positive, negative = state
      return if count.zero?
      return Float::NAN if nan || positive && negative
      return positive ? Float::INFINITY : -Float::INFINITY if positive || negative
      Types.out_of_range(expression.type) if total.infinite?
      expression.value == 'sum' ? total : Types.binary('/', total, count.to_f, type: expression.type)
    end

    def extreme_state(name, &work)
      work ||= method(:minmax_fold_work)
      extreme = nil
      add = lambda do |values|
        value = values[0]
        next if value.nil?
        next extreme = value if extreme.nil?
        work.call(extreme, value)
        comparison = Types.compare(value, extreme)
        extreme = value if name == 'min' ? comparison.negative? : comparison.positive?
      end
      AggregateState.new(add, -> { extreme }, nil, -> { [extreme] }, ->(packed) { extreme = packed[0] })
    end

    def reducing_state
      state = nil
      add = lambda do |values|
        value = values[0]
        state = state.nil? ? value : yield(state, value) unless value.nil?
      end
      AggregateState.new(add, -> { state }, nil, -> { [state] }, ->(packed) { state = packed[0] })
    end

    def array_state(expression)
      input = expression.args.first.type
      elements = []
      return AggregateState.new(->(values) { elements << values[0] }, -> { cast_value(elements.dup, expression.type) unless elements.empty? }) unless input.end_with?('[]')
      add = lambda do |values|
        value = values[0]
        raise Error.new('22004', 'cannot accumulate null arrays') if value.nil?
        first = elements.first
        if first.nil?
          raise Error.new('2202E', 'cannot accumulate empty arrays') if value.empty?
          raise Error.new('54000', 'number of array dimensions exceeds the maximum allowed') if value.dimensions.length >= ArrayValue::MAX_DIMENSIONS
        elsif value.dimensions != first.dimensions || value.lower_bounds != first.lower_bounds
          raise Error.new('2202E', 'cannot accumulate arrays of differing dimensions')
        end
        elements << value
      end
      AggregateState.new(add, -> { ArrayValue.new(elements.dup, element_type: input.delete_suffix('[]')) unless elements.empty? })
    end

    # Each value after the first is preceded by its own row's delimiter.
    def string_state(expression)
      output = nil
      add = lambda do |values|
        value, delimiter = values
        next if value.nil?
        value = value.to_s if value.is_a?(Bytea)
        next output = value.dup if output.nil?
        output << delimiter.to_s << value
      end
      AggregateState.new(add, -> { expression.type == 'bytea' && output ? Bytea.new(output.dup) : output&.dup })
    end

    def json_array_state(expression)
      argument = expression.args[0]
      binary = expression.value.start_with?('jsonb')
      strict = expression.value.end_with?('_strict')
      seen = false
      data = []
      texts = []
      add = lambda do |values|
        value = values[0]
        seen = true
        next if strict && value.nil?
        charge_checked(1 + zone_render_count(value))
        next data << json_image_node(value, argument.type, argument) if binary
        converted = json_image_value(value, argument.type, argument, binary: false)
        data << converted.value
        # PostgreSQL starts a new line before an array or composite element.
        texts << (value.is_a?(ArrayValue) || value.is_a?(CompositeValue) ? ", \n " : ', ') unless texts.empty?
        texts << converted.to_s
      end
      AggregateState.new(add, -> { JsonValue.new(data.dup, binary: binary, source: binary ? nil : "[#{texts.join}]") if seen })
    end

    def json_object_state(expression)
      name = expression.value
      binary = name.start_with?('jsonb')
      strict = name.end_with?('_strict')
      unique = name.include?('_unique')
      seen = false
      keys = {}
      data = {}
      pairs = []
      add = lambda do |(key, value)|
        seen = true
        skipped = strict && value.nil?
        charge_checked(1 + zone_render_count(key) + zone_render_count(value)) unless skipped
        raise Error.new(binary ? '22023' : '22004', 'JSON object key must not be null') if key.nil?
        raise Error.new('22023', 'JSON object key must be scalar') if key.is_a?(Array) || key.is_a?(JsonValue)
        key = json_key_text(key, expression.args[0].type)
        raise Error.new('22030', 'duplicate JSON object key') if unique && keys[key]
        keys[key] = true
        next if skipped
        next data[key] = json_image_node(value, expression.args[1].type, expression.args[1]) if binary
        converted = json_image_value(value, expression.args[1].type, expression.args[1], binary: false)
        data[key] = converted.value
        pairs << "#{JsonValue.escape(key)} : #{converted}"
      end
      AggregateState.new(add, -> { JsonValue.new(data.dup, binary: binary, source: binary ? nil : "{ #{pairs.join(', ')} }") if seen })
    end

    def sample_moment?(name) = %w[var_samp variance stddev_samp stddev].include?(name)

    # The sums keep every digit. Only the result has a range.
    def decimal_moment_state(name)
      count = 0
      sum = square_sum = Decimal.new(0)
      add = lambda do |values|
        next if values[0].nil?
        value = Decimal.parse(values[0])
        decimal_aggregate_work(value, value, :*)
        square = value.multiply_exact(value)
        decimal_aggregate_work(sum, value, :+)
        sum = sum.accumulate(value)
        decimal_aggregate_work(square_sum, square, :+)
        square_sum = square_sum.accumulate(square)
        count += 1
      end
      result = lambda do
        sample = sample_moment?(name)
        next if count.zero? || sample && count < 2
        size = Decimal.new(count)
        squared = sum.multiply_exact(sum)
        numerator = size.multiply_exact(square_sum).accumulate(Decimal.new(-squared.coefficient, squared.scale, check: false))
        next Decimal.new(0) unless numerator.positive?
        divisor = Decimal.new(count * (sample ? count - 1 : count))
        root = name.start_with?('stddev')
        variance = numerator.divide(divisor, numerator.division_scale(divisor), check: !root)
        root ? aggregate_decimal_sqrt(variance, variance.scale) : variance
      end
      AggregateState.new(add, result, nil, -> { [count, sum, square_sum] }, ->(packed) { count, sum, square_sum = packed })
    end

    # PostgreSQL's Youngs-Cramer transition (float.md §7).
    def float_moment_state(name)
      n = sum = squares = 0.0
      add = lambda do |values|
        next if values[0].nil?
        number = values[0].to_f
        old_sum = sum
        next_n = n + 1.0
        sum += number
        if n.positive?
          delta = number * next_n - sum
          squares += delta * delta / (next_n * n)
          if sum.infinite? || squares.infinite?
            Types.out_of_range('f64') if old_sum.finite? && number.finite?
            squares = Float::NAN
          end
        elsif !number.finite?
          squares = Float::NAN
        end
        n = next_n
      end
      result = lambda do
        sample = sample_moment?(name)
        next if n.zero? || sample && n < 2
        variance = squares / (sample ? n - 1 : n)
        name.start_with?('stddev') ? Math.sqrt(variance) : variance
      end
      AggregateState.new(add, result, nil, -> { [n, sum, squares] }, ->(packed) { n, sum, squares = packed })
    end

    def pair_moment_state(name)
      count = sx = sy = sxx = syy = sxy = 0.0
      add = lambda do |(y, x)|
        next if x.nil? || y.nil?
        x, y = x.to_f, y.to_f
        old_x, old_y = sx, sy
        n = count + 1.0
        sx += x
        sy += y
        if count.positive?
          tx = x * n - sx
          ty = y * n - sy
          factor = 1.0 / (n * count)
          sxx += tx * tx * factor
          syy += ty * ty * factor
          sxy += tx * ty * factor
          if sx.infinite? || sxx.infinite?
            Types.out_of_range('f64') if old_x.finite? && x.finite?
            sxx = Float::NAN
          end
          if sy.infinite? || syy.infinite?
            Types.out_of_range('f64') if old_y.finite? && y.finite?
            syy = Float::NAN
          end
          if sxy.infinite?
            Types.out_of_range('f64') if old_x.finite? && x.finite? && old_y.finite? && y.finite?
            sxy = Float::NAN
          end
        else
          sxx = sxy = Float::NAN unless x.finite?
          syy = sxy = Float::NAN unless y.finite?
        end
        count = n
      end
      result = lambda do
        next count.to_i if name == 'regr_count'
        next if count.zero?
        case name
        when 'covar_pop' then sxy / count
        when 'covar_samp' then count < 2 ? nil : sxy / (count - 1)
        when 'corr' then sxx.zero? || syy.zero? ? nil : sxy / Math.sqrt(sxx * syy)
        when 'regr_avgx' then sx / count
        when 'regr_avgy' then sy / count
        when 'regr_sxx' then sxx
        when 'regr_syy' then syy
        when 'regr_sxy' then sxy
        when 'regr_slope' then sxx.zero? ? nil : sxy / sxx
        when 'regr_intercept' then sxx.zero? ? nil : (sy - sx * sxy / sxx) / count
        when 'regr_r2' then sxx.zero? ? nil : syy.zero? ? 1.0 : (sxy * sxy) / (sxx * syy)
        end
      end
      pack = -> { name == 'regr_count' ? [count] : [count, sx, sxx, sy, syy, sxy] }
      load = ->(packed) { name == 'regr_count' ? count = packed[0] : (count, sx, sxx, sy, syy, sxy = packed) }
      AggregateState.new(add, result, nil, pack, load)
    end
  end
  Engine.include(AggregateStates)
end
