# frozen_string_literal: true

module JedNative
  # Half-open byte intervals share the storage key's order. Canonical unions
  # avoid reading or mutating a row twice, including adjacent point sources.
  module IntervalScans
    private

    def interval_set_source?(expression)
      expression.kind == :binary && expression.value == 'or' ||
        expression.kind == :quantified && expression.extra[:op] == '=' && expression.extra[:quantifier] != 'all' ||
        expression.kind == :query_membership && !expression.extra[:correlated] && !expression.extra[:negated] && expression.extra[:op] == '=' && expression.extra[:quantifier] != 'all'
    end

    def reduce_intervals(expression, key, encoder)
      if expression.kind == :binary && %w[and or].include?(expression.value)
        return nil if expression.value == 'and' && conjunctions(expression).count { |term| term.kind == :quantified } > 1
        left = reduce_intervals(expression.args[0], key, encoder)
        right = reduce_intervals(expression.args[1], key, encoder)
        return nil if left.nil? || right.nil?
        return expression.value == 'or' ? merge_intervals(left + right) : intersect_intervals(left, right)
      end
      if expression.kind == :quantified
        return nil unless expression.extra[:op] == '=' && expression.extra[:quantifier] != 'all' && same_key_expression?(key, expression.args[0])
        source = expression.args[1]
        exact = source.type == key.type + '[]'
        # A float point must be exactly representable at the key's width.
        float_pair = [key.type, source.type.delete_suffix('[]')].sort == %w[f32 f64]
        permitted = exact || float_pair || Types::INTEGER_BITS.key?(key.type) && (Types::INTEGER_BITS.key?(source.type.delete_suffix('[]')) || source.type == 'decimal[]') || key.type == 'decimal' && Types::INTEGER_BITS.key?(source.type.delete_suffix('[]'))
        return nil unless permitted
        if %i[literal param outer].include?(source.kind)
          values = evaluate(source, []) || []
        elsif source.kind == :array && source.args.all? { |arg| %i[literal param outer].include?(arg.kind) } && (exact || float_pair && source.args.all? { |arg| arg.kind == :literal } || source.args.all? { |arg| %i[param outer].include?(arg.kind) || arg.kind == :literal && (arg.value.nil? || arg.value.is_a?(Integer) && arg.extra&.dig(:untyped)) })
          values = source.args.map { |arg| evaluate(arg, []) }
        else
          return nil
        end
        return merge_intervals(values.flat_map { |value| point_interval(value, key.type, encoder) })
      end
      if expression.kind == :query_membership
        data = expression.extra
        return nil unless interval_set_source?(expression) && !data[:row_value] && same_key_expression?(key, expression.args[0])
        return merge_intervals(data[:rows].flat_map { |row| point_interval(row.first, key.type, encoder) })
      end
      comparison = key_comparisons(key, [expression]).first
      return nil unless comparison
      operator, source = comparison
      return [] if operator == 'is null'
      value = evaluate(source, [])
      return [] if value.nil?
      return point_interval(value, key.type, encoder) if operator == '='
      if (bits = Types::INTEGER_BITS[key.type])
        minimum, maximum = -(1 << (bits - 1)), (1 << (bits - 1)) - 1
        return %w[> >=].include?(operator) ? [[nil, nil]] : [] if value < minimum
        return %w[< <=].include?(operator) ? [[nil, nil]] : [] if value > maximum
      end
      encoded = encoder.call(value)
      case operator
      when '<' then [[nil, encoded]]
      when '<=' then [[nil, prefix_successor(encoded)]]
      when '>=' then [[encoded, nil]]
      when '>'
        successor = prefix_successor(encoded)
        successor ? [[successor, nil]] : []
      end
    end

    def point_interval(value, type, encoder)
      return [] if value.nil?
      if Types::INTEGER_BITS.key?(type)
        if value.is_a?(Decimal)
          return [] unless value == value.trunc
          value = value.to_i
        end
        return [] unless value.is_a?(Integer)
        bits = Types::INTEGER_BITS[type]
        return [] unless value.between?(-(1 << (bits - 1)), (1 << (bits - 1)) - 1)
      elsif type == 'decimal' && value.is_a?(Integer)
        value = Decimal.new(value)
      elsif type == 'f32' && value.is_a?(Float) && !value.nan?
        # An f64 element is an f32 key point only when exact.
        return [] unless [value].pack('f').unpack1('f') == value
      end
      encoded = encoder.call(value)
      [[encoded, prefix_successor(encoded)]]
    end

    def intersect_intervals(left, right)
      result = []
      left.each do |a, b|
        right.each do |c, d|
          lower = a.nil? ? c : c.nil? ? a : [a, c].max
          upper = b.nil? ? d : d.nil? ? b : [b, d].min
          result << [lower, upper] unless lower && upper && lower >= upper
        end
      end
      merge_intervals(result)
    end

    def merge_intervals(intervals)
      sorted = intervals.sort { |a, b| a[0].nil? ? (b[0].nil? ? 0 : -1) : b[0].nil? ? 1 : a[0] <=> b[0] }
      result = []
      sorted.each do |lower, upper|
        next if lower && upper && lower >= upper
        previous = result.last
        if previous && (previous[1].nil? || lower.nil? || lower <= previous[1])
          previous[1] = previous[1].nil? || upper.nil? ? nil : [previous[1], upper].max
        else
          result << [lower, upper]
        end
      end
      result
    end
  end
  Engine.prepend(IntervalScans)
end
