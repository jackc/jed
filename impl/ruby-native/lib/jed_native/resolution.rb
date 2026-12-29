# frozen_string_literal: true

module JedNative
  module Resolution
    COMPARISONS = %w[= <> != < <= > >= is\ distinct\ from is\ not\ distinct\ from].freeze
    FLOAT_OPERATORS = (COMPARISONS + %w[+ - * / % ^]).freeze
    # Numeric and boolean targets keep a run-time cast node over the typed
    # parameter; these targets type the parameter with no node (api.md §5).
    PARAMETER_CAST_TYPES = %w[text bytea uuid json jsonb date time timestamp timestamptz interval].freeze
    # NULL::type is the NULL itself for these; a number's or a boolean's cast stays a node.
    NULL_CAST_TYPES = (PARAMETER_CAST_TYPES + %w[bpchar jsonpath]).freeze

    def compile(node, columns)
      if node[:kind] == :in && !node[:query]
        left = node[:expr] || node[:left]
        comparisons = (node[:values] || node[:list] || []).map { |right| { kind: :binary, op: '=', left: left, right: right } }
        body = comparisons.reduce { |a, b| { kind: :binary, op: 'or', left: a, right: b } }
        if body && !node[:negated] && comparisons.length > 1
          # The statistics IN rule reads the chain as one list (statistics.md §6).
          expression = compile(body, columns)
          expression.instance_variable_set(:@native_in_list, true) if expression.kind == :binary && expression.value == 'or'
          return expression
        end
        return compile(node[:negated] ? { kind: :unary, op: 'not', expr: body } : body, columns) if body
      elsif node[:kind] == :between
        left = node[:expr]
        low = { kind: :binary, op: '>=', left: left, right: node[:low] || node[:lower] }
        high = { kind: :binary, op: '<=', left: left, right: node[:high] || node[:upper] }
        body = { kind: :binary, op: 'and', left: low, right: high }
        return compile(node[:negated] ? { kind: :unary, op: 'not', expr: body } : body, columns)
      end
      expression = super
      case expression.kind
      when :array
        expression.type = expression.type.sub(/(?:\[\])+\z/, '') + '[]'
        # An element of a flat float ARRAY[…] is wrapped in an ordinary charged
        # cast, as a COALESCE arm is (array.md §1, cost.md).
        element = expression.type.delete_suffix('[]')
        expression.args = expression.args.map { |arg| float_argument(arg, element) } if %w[f32 f64].include?(element)
      when :cast
        arg = expression.args.first
        validate_explicit_cast(arg, expression.type)
        # An array cast with the same element type is the identity (array.md
        # §7), including a constructor whose elements already have that type.
        return arg if (expression.type.end_with?('[]') || Types::RANGES.key?(expression.type) || expression.type == 'jsonpath') && expression.type == arg.type && !expression.extra&.dig(:type_mod)
        if arg.kind == :literal && arg.value.nil? && !arg.type.to_s.end_with?('[]') &&
           (expression.type.end_with?('[]') || NULL_CAST_TYPES.include?(expression.type) && %w[unknown null].include?(arg.type) || Types::RANGES.key?(expression.type) || @types.key?(expression.type))
          typed = Expression.new(kind: :literal, type: expression.type, value: nil)
          return typed unless temporal_precision_cast?(expression)
          expression.args = [arg = typed]
        end
        if expression.type == 'jsonpath' && arg.kind == :cast && arg.args.first.kind == :literal && arg.args.first.value.nil?
          expression.args = [arg.args.first]
        end
        if expression.type == 'jsonpath' && !%w[text bpchar jsonpath null unknown].include?(arg.type)
          raise Error.new('42846', 'cannot cast source type to jsonpath')
        end
        # A bare parameter cast to a scalar type takes that type (api.md §5):
        # the bound value converts once at bind, so no cast node runs per row.
        if arg.kind == :param && node[:expr].is_a?(Hash) && node[:expr][:kind] == :param &&
           PARAMETER_CAST_TYPES.include?(expression.type) && !expression.extra&.dig(:type_mod) &&
           arg.value.is_a?(Integer) && @params && arg.value < @params.length
          cast_value(@params[arg.value], expression.type)
          return Expression.new(kind: :param, type: expression.type, value: arg.value, extra: { context_type: true, explicit_cast: true })
        end
        if arg.kind == :literal && arg.value.is_a?(String) && (arg.extra&.dig(:untyped) || arg.type == 'unknown' || node[:expr].is_a?(Hash) && node[:expr][:kind] == :literal) && (expression.type != 'jsonpath' || node[:expr][:kind] == :literal)
          value = cast_value(arg.value, expression.type, source_type: arg.type)
          value = explicit_modifier(value, expression.type, expression.extra[:type_mod])
          return Expression.new(kind: :literal, type: expression.type, value: value)
        end
        # A precision applies after the conversion, as its own charged step.
        if arg.type != expression.type && (temporal_precision_cast?(expression) || expression.type == 'interval' && arg.type == 'time' && expression.extra&.dig(:type_mod))
          expression.args = [Expression.new(kind: :cast, type: expression.type, args: [arg])]
        end
      when :binary
        left, right = expression.args
        if expression.value == '||' && !expression.args.any? { |arg| arg.type.end_with?('[]') }
          if expression.args.any? { |arg| arg.type == 'bytea' } && expression.args.all? { |arg| %w[bytea unknown].include?(arg.type) || arg.kind == :literal && arg.extra&.dig(:untyped) }
            expression.args.each do |arg|
              if arg.type != 'bytea'
                arg.value = cast_value(arg.value, 'bytea') if arg.kind == :literal
                arg.type = 'bytea'
              end
            end
            expression.type = 'bytea'
          elsif expression.type == 'text'
            expression.args = expression.args.map do |arg|
              if %w[text unknown].include?(arg.type)
                arg
              else
                Expression.new(kind: :cast, type: 'text', args: [arg])
              end
            end
          end
        end
        if COMPARISONS.include?(expression.value)
          validate_comparison(left, right)
        end
        if FLOAT_OPERATORS.include?(expression.value)
          # Float pairs widen in the operator. Crossing into the float
          # family and interval scaling need an explicit float8 operand.
          if %w[* /].include?(expression.value) && [left.type, right.type].include?('interval')
            expression.args = expression.args.map { |arg| float_argument(arg, 'f64') }
          elsif [left.type, right.type].any? { |t| %w[f32 f64].include?(t) }
            expression.args = expression.args.map { |arg| %w[f32 f64].include?(arg.type) ? arg : float_argument(arg, 'f64') }
          end
        end
      when :call
        if expression.value == 'nullif'
          validate_comparison(*expression.args)
          if float_crossing?(*expression.args.map(&:type))
            expression.args = expression.args.map { |arg| %w[f32 f64].include?(arg.type) ? arg : widen_float(arg) }
          end
          expression.type = expression.args.first.type
        elsif %w[greatest least coalesce].include?(expression.value)
          expression.args = expression.args.map { |arg| convert_to_common(arg, expression.type) }
        elsif expression.type == 'f64' && !Functions.aggregate?(expression.value)
          expression.args = expression.args.map { |arg| arg.type == 'f32' ? widen_float(arg) : arg }
        end
      when :case
        operand, branches, fallback = expression.args
        branches = branches.map { |condition, value| [condition, convert_to_common(value, expression.type)] }
        expression.args = [operand, branches, convert_to_common(fallback, expression.type)]
      when :quantified
        left, right = expression.args
        if right.type.end_with?('[]')
          validate_comparison(left, Expression.new(type: right.type[0...-2], kind: :element))
        end
      end
      expression
    end

    def evaluate(expression, row, group = nil)
      if expression.kind == :cast && expression.type == 'jsonpath'
        value = evaluate(expression.args.first, row, group)
        charge_checked
        return nil if value.nil?
        charge_checked(value.bytesize)
        return cast_value(value, 'jsonpath')
      end
      if expression.kind == :cast && expression.extra&.dig(:type_mod)
        charge_checked
        value = cast_value(evaluate(expression.args.first, row, group), expression.type, source_type: expression.args.first.type)
        source = expression.args.first.type
        if !constant_expression?(expression) && expression.type == 'text' && (source.end_with?('[]') || %w[bytea jsonb].include?(source))
          charge_checked(LogicalMemory.payload(value, expression.type))
        end
        return explicit_modifier(value, expression.type, expression.extra[:type_mod])
      end
      if expression.kind == :binary && expression.value == '||' && expression.type == 'bytea'
        charge_checked
        left, right = expression.args.map { |arg| evaluate(arg, row, group) }
        return left.nil? || right.nil? ? nil : Bytea.new(left + right)
      end
      if expression.kind == :binary && COMPARISONS.include?(expression.value) && expression.args.all? { |arg| arg.type == 'record' }
        charge_checked
        left, right = expression.args.map { |arg| evaluate(arg, row, group) }
        a, b = expression.args
        if a.kind == :row && b.kind == :row
          left, right = comparison_fields(left, right, a.args.map(&:type), b.args.map(&:type))
        end
        return compare_sql_rows(expression.value, left, right)
      end
      super
    end

    private

    def explicit_modifier(value, type, modifier)
      return value if value.nil? || modifier.nil?
      if type == 'text'
        value[0, modifier.is_a?(Hash) ? modifier[:precision] : Array(modifier).first]
      elsif type == 'bpchar'
        Types.bpchar_explicit(value, modifier.is_a?(Hash) ? modifier[:precision] : Array(modifier).first)
      elsif type == 'decimal'
        precision, scale = modifier.is_a?(Hash) ? [modifier[:precision], modifier[:scale]] : Array(modifier)
        Types.coerce_decimal(value, precision, scale)
      else
        value
      end
    end

    # Inside row constructors and membership nodes the conversion is
    # uncharged. Convert every field before short-circuiting (float.md §6).
    def float_crossing?(a, b)
      %w[f32 f64].include?(a) && (Types::INTEGER_BITS.key?(b) || b == 'decimal') ||
        %w[f32 f64].include?(b) && (Types::INTEGER_BITS.key?(a) || a == 'decimal')
    end

    def comparison_values(left, right, a, b)
      return [left, right] unless float_crossing?(a, b)
      [cast_value(left, 'f64', source_type: a), cast_value(right, 'f64', source_type: b)]
    end

    def comparison_fields(left, right, a, b)
      return [left, right] unless left && right && a && b
      copied = false
      a.each_index do |i|
        next unless float_crossing?(a[i], b[i])
        left, right = left.dup, right.dup unless copied
        copied = true
        left[i], right[i] = comparison_values(left[i], right[i], a[i], b[i])
      end
      [left, right]
    end

    def float_argument(arg, target)
      return arg unless FunctionCatalog::CAST_MODES[[arg.type, target]] == 'implicit'
      if arg.kind == :literal && arg.extra.is_a?(Hash) && arg.extra[:untyped]
        return Expression.new(kind: :literal, type: target, value: cast_value(arg.value, target, source_type: arg.type))
      end
      Expression.new(kind: :cast, type: target, args: [arg])
    end

    # An input of a common-type site as that type. A float takes an ordinary
    # charged cast, an array whose elements change a free one, and any other
    # value converts with the result (types.md §4, cost.md §3).
    def convert_to_common(expression, type)
      return float_argument(expression, type) if %w[f32 f64].include?(type)
      return expression unless type.to_s.end_with?('[]') && expression.type.to_s.end_with?('[]')
      return expression unless element_widens?(expression.type.delete_suffix('[]'), type.delete_suffix('[]'))
      Expression.new(kind: :cast, type: type, args: [expression], extra: { kind: :cast, type: type, implicit: true, unify: true })
    end

    def element_widens?(from, to)
      exact = Types::INTEGER_BITS.key?(from) || from == 'decimal'
      from != 'decimal' && exact && to == 'decimal' || from == 'f32' && to == 'f64' || exact && %w[f32 f64].include?(to) || [from, to].sort == %w[bpchar text]
    end

    def widen_float(expression) = float_argument(expression, 'f64')

    # Missing scalar and element casts fail while resolving, including on
    # an empty table. The unsupported PostgreSQL pairs retain 0A000.
    def temporal_precision_cast?(expression)
      !!expression.extra&.dig(:type_mod) && %w[time timestamp timestamptz].include?(expression.type)
    end

    def validate_explicit_cast(arg, target)
      source = arg.type
      return if source == target || %w[unknown null record].include?(source) || arg.kind == :param
      return if source == 'text' && arg.kind == :literal && arg.extra&.dig(:untyped)
      from, to = source.delete_suffix('[]'), target.delete_suffix('[]')
      builtins = TypeDirectory::PRELOADED
      return unless (builtins.key?(from) || Types::RANGES.key?(from)) && (builtins.key?(to) || Types::RANGES.key?(to))
      if target.end_with?('[]') != source.end_with?('[]')
        return if source == 'text' || target == 'text'
      else
        return if from == to || FunctionCatalog::CAST_MODES.key?([from, to])
        return if Types::RANGES.key?(from) && to == 'text'
        deferred = from == 'bytea' && Types::INTEGER_BITS.key?(to) || to == 'bytea' && Types::INTEGER_BITS.key?(from) ||
                   from == 'jsonb' && %w[boolean i16 i32 i64 decimal f32 f64].include?(to) || from == 'text' && Types::RANGES.key?(to)
        raise Error.new('0A000', "cast from #{source} to #{target} is not implemented") if deferred
      end
      raise Error.new('42846', "cannot cast type #{source} to #{target}")
    end

    def validate_comparison(left, right)
      return if left.type == 'unknown' || right.type == 'unknown'
      ensure_comparable_type(left.type)
      ensure_comparable_type(right.type)
      if left.type == 'record' && right.type == 'record'
        if left.kind == :row && right.kind == :row
          raise Error.new('42601', 'row comparison widths differ') unless left.args.length == right.args.length
          left.args.zip(right.args).each do |a, b|
            if a.kind == :row && b.kind == :row
              validate_record_fields(a, record_field_types(b))
              next
            end
            enum_adapt_literals([a], b.type) if a.kind == :literal && a.extra&.dig(:untyped)
            enum_adapt_literals([b], a.type) if b.kind == :literal && b.extra&.dig(:untyped)
            validate_comparison(a, b)
          end
        end
      else
        begin
          common_type(left.type, right.type)
        rescue Error => error
          raise unless %w[42804 42846].include?(error.sqlstate)
          raise Error.new('42883', "operator does not exist for #{left.type} and #{right.type}")
        end
      end
    end

    def ensure_comparable_type(type, seen = {})
      raise Error.new('42883', "type #{type} has no comparison operator") if %w[json jsonpath].include?(type)
      return ensure_comparable_type(type[0...-2], seen) if type.end_with?('[]')
      return if seen[type]
      seen[type] = true
      (@types[type] || []).each { |field| ensure_comparable_type(field[:type], seen) }
    end

    def compare_sql_rows(operator, left, right)
      distinct = operator.include?('distinct')
      if left.nil? || right.nil?
        return nil unless distinct
        equal = left.nil? && right.nil?
        return operator == 'is distinct from' ? !equal : equal
      end
      if distinct
        equal = left.zip(right).all? { |a, b| a.nil? || b.nil? ? a.nil? && b.nil? : Types.compare(a, b).zero? }
        return operator == 'is distinct from' ? !equal : equal
      end
      return nil if left.nil? || right.nil?
      equality = %w[= <> !=].include?(operator)
      unknown = false
      left.zip(right).each do |a, b|
        if a.nil? || b.nil?
          return nil unless equality
          unknown = true
          next
        end
        comparison = Types.compare(a, b)
        next if comparison.zero?
        return operator != '=' if equality
        return %w[< <=].include?(operator) ? comparison.negative? : comparison.positive?
      end
      return nil if unknown
      %w[= <= >=].include?(operator)
    end
  end
  Engine.prepend(Resolution)
end
