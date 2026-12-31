# frozen_string_literal: true

module JedNative
  module Resolution
    COMPARISONS = %w[= <> != < <= > >= is\ distinct\ from is\ not\ distinct\ from].freeze
    FLOAT_OPERATORS = (COMPARISONS + %w[+ - * / % ^]).freeze
    # Numeric and boolean targets keep a run-time cast node over the typed
    # parameter; these targets type the parameter with no node (api.md §5).
    PARAMETER_CAST_TYPES = %w[text bytea uuid json jsonb date time timestamp timestamptz interval bpchar].freeze
    # NULL::type is the NULL itself for these; a number's or a boolean's cast stays a node.
    NULL_CAST_TYPES = (PARAMETER_CAST_TYPES + %w[jsonpath]).freeze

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
      elsif node[:kind] == :cast
        reject_range_array(Types.normalize(node[:type]))
      end
      expression = super
      case expression.kind
      when :array
        expression.type = expression.type.sub(/(?:\[\])+\z/, '') + '[]'
        # An element of a flat float ARRAY[…] is wrapped in an ordinary charged
        # cast, as a COALESCE arm is (array.md §1, cost.md).
        element = expression.type.delete_suffix('[]')
        expression.args = expression.args.map do |arg|
          if arg.type.to_s.end_with?('[]') then convert_to_common(arg, expression.type)
          else %w[f32 f64].include?(element) ? float_cast(arg, element) : arg
          end
        end
      when :cast
        arg = expression.args.first
        validate_explicit_cast(arg, expression.type)
        # A subquery whose column has no type is NULL in the type it is cast to; only a number or a
        # boolean keeps the cast.
        if arg.type == 'unknown' && %i[initplan query_value].include?(arg.kind) && expression.type != 'boolean' && !NUMERIC_CAST_TYPES.include?(expression.type)
          arg.type = expression.type
          return arg
        end
        # An array cast with the same element type is the identity (array.md
        # §7), including a constructor whose elements already have that type.
        if (expression.type.end_with?('[]') || Types::RANGES.key?(expression.type) || expression.type == 'jsonpath') && expression.type == arg.type && !expression.extra&.dig(:type_mod)
          # The cast fixes the type of a parameter, which what stands beside it does not change then.
          arg.extra = (arg.extra || {}).merge(explicit_cast: true, bare_identity: true) if arg.kind == :param
          return arg
        end
        # So is the cast of a constant that already has the type, but for a number, a boolean and JSON.
        return arg if arg.kind == :literal && arg.type == expression.type && !expression.extra&.dig(:type_mod) &&
                      bare_identity_type?(arg.type) && !arg.extra&.dig(:untyped)
        if arg.kind == :literal && arg.value.nil? && %w[unknown null].include?(arg.type) &&
           (expression.type.end_with?('[]') || NULL_CAST_TYPES.include?(expression.type) || Types::RANGES.key?(expression.type) || @types.key?(expression.type) || enum_type(expression.type))
          return Expression.new(kind: :literal, type: expression.type, value: nil)
        end
        if expression.type == 'jsonpath' && arg.kind == :cast && arg.args.first.kind == :literal && arg.args.first.value.nil?
          expression.args = [arg.args.first]
        end
        if expression.type == 'jsonpath' && !%w[text bpchar jsonpath null unknown].include?(arg.type)
          raise Error.new('42846', 'cannot cast source type to jsonpath')
        end
        # A bare parameter cast to a scalar, composite or enum type takes that type (api.md §5):
        # the bound value converts once at bind, so no cast node runs per row.
        if arg.kind == :param && node[:expr].is_a?(Hash) && node[:expr][:kind] == :param &&
           (PARAMETER_CAST_TYPES.include?(expression.type) || @types.key?(expression.type) || enum_type(expression.type)) && !expression.extra&.dig(:type_mod) &&
           arg.value.is_a?(Integer) && @params && arg.value < @params.length
          cast_value(@params[arg.value], expression.type)
          extra = { context_type: true, explicit_cast: true, bare_identity: %w[json jsonb].include?(expression.type) || bare_identity_type?(expression.type) }
          return Expression.new(kind: :param, type: expression.type, value: arg.value, extra: extra)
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
              if %w[text unknown null].include?(arg.type)
                arg
              else
                Expression.new(kind: :cast, type: 'text', args: [arg])
              end
            end
          end
        end
        if COMPARISONS.include?(expression.value) || %w[@> <@ &&].include?(expression.value) && left.type == 'record[]' && right.type == 'record[]'
          validate_comparison(left, right)
        end
        if FLOAT_OPERATORS.include?(expression.value)
          # Float pairs widen in the operator. Crossing into the float
          # family and interval scaling need an explicit float8 operand.
          if %w[* /].include?(expression.value) && [left.type, right.type].include?('interval')
            expression.args = expression.args.map { |arg| float_cast(arg, 'f64') }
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
          validate_comparison(left, compared_element(:element, right.type[0...-2], right.instance_variable_get(:@record_fields)))
        end
      end
      expression
    end

    def evaluate_jsonpath_cast(expression, row, group = nil)
      charge_checked
      value = evaluate(expression.args.first, row, group)
      return nil if value.nil?
      charge_checked(value.bytesize)
      path = cast_value(value, 'jsonpath')
      charge_checked(path.regex_instructions)
      path
    end

    def evaluate_modified_cast(expression, row, group = nil)
      charge_checked
      source = expression.args.first.type
      value = runtime_cast(evaluate(expression.args.first, row, group), expression.type, source)
      if expression.type == 'text' && (source.end_with?('[]') || %w[bytea jsonb].include?(source)) && !growth_constant?(expression)
        charge_checked(LogicalMemory.payload(value, expression.type))
      end
      explicit_modifier(value, expression.type, expression.extra[:type_mod])
    end

    def evaluate_bytea_concat(expression, row, group = nil)
      charge_checked
      left = evaluate(expression.args[0], row, group)
      right = evaluate(expression.args[1], row, group)
      left.nil? || right.nil? ? nil : Bytea.new(left + right)
    end

    def evaluate_record_comparison(expression, row, group = nil)
      charge_checked
      a, b = expression.args
      types = [a.args.map(&:type), b.args.map(&:type)] if a.kind == :row && b.kind == :row
      left = evaluate(a, row, group)
      left = float_fields(left, *types) if types
      right = evaluate(b, row, group)
      right = float_fields(right, *types.reverse) if types
      compare_sql_rows(expression.value, left, right)
    end

    private

    def record_operands?(operands)
      operands.any? { |operand| operand.type == 'record' } && operands.all? { |operand| operand.type == 'record' || @types.key?(operand.type) }
    end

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

    # A row's fields as the comparison reads them against fields of `others`.
    def float_fields(values, types, others)
      converted = nil
      types.each_index do |i|
        next unless values && float_crossing?(types[i], others[i])
        converted ||= values.dup
        converted[i] = cast_value(values[i], 'f64', source_type: types[i])
      end
      converted || values
    end

    # A numeric constant beside a float is read as that float; any other exact
    # value converts per row.
    def float_argument(arg, target)
      return arg unless FunctionCatalog::CAST_MODES[[arg.type, target]] == 'implicit'
      return float_cast(arg, target) unless arg.kind == :literal && arg.extra.is_a?(Hash) && arg.extra[:untyped]

      Expression.new(kind: :literal, type: target, value: cast_value(arg.value, target, source_type: arg.type))
    end

    def float_cast(arg, target)
      return arg unless FunctionCatalog::CAST_MODES[[arg.type, target]] == 'implicit'
      Expression.new(kind: :cast, type: target, args: [arg])
    end

    # An input of a common-type site as that type. A float takes an ordinary
    # charged cast, an array whose elements change a free one, and any other
    # value converts with the result (types.md §4, cost.md §3).
    def convert_to_common(expression, type)
      return float_cast(expression, type) if %w[f32 f64].include?(type)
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
      validate_cast_types(arg.type, target) unless arg.type == 'text' && arg.kind == :literal && arg.extra&.dig(:untyped)
    end

    def validate_cast_types(source, target)
      return if source == target || %w[unknown null record].include?(source)

      from, to = source.delete_suffix('[]'), target.delete_suffix('[]')
      return unless [from, to].all? { |type| TypeDirectory::PRELOADED.key?(type) || Types::RANGES.key?(type) || type == 'record' || composite_type?(type) }

      arrays = source.end_with?('[]') && target.end_with?('[]')
      if arrays
        return if from == to || from != 'record' && element_castable?(from, to)

        deferred = from == 'record' || composite_type?(from) || composite_type?(to) || FunctionCatalog::CAST_MODES.key?([from, to])
      elsif source.end_with?('[]')
        return if STRING_CAST_TYPES.include?(target)
      elsif target.end_with?('[]')
        return if source == 'text'
      elsif composite_type?(from) || composite_type?(to)
        return if source == 'text' || STRING_CAST_TYPES.include?(target)
      else
        return if FunctionCatalog::CAST_MODES.key?([from, to])
      end
      source, target = from, to if arrays
      if deferred || postgresql_cast_unbuilt?(source, target)
        raise Error.new('0A000', "casting #{source}#{'[]' if arrays} to #{expression_type_name(target, arrays)} is not supported yet")
      end
      raise Error.new('42846', "cannot cast type #{source}#{'[]' if arrays} to #{expression_type_name(target, arrays)}")
    end
    public :validate_cast_types

    # A range type has no array type.
    def reject_range_array(type)
      return unless type.end_with?('[]') && Types::RANGES.key?(type.delete_suffix('[]'))

      raise Error.new('42704', "type does not exist: #{type.delete_suffix('[]')}")
    end

    STRING_CAST_TYPES = %w[text bpchar].freeze
    NUMERIC_CAST_TYPES = %w[i16 i32 i64 decimal f32 f64].freeze
    JSON_CAST_TYPES = %w[json jsonb jsonpath].freeze

    def composite_type?(type) = @types.key?(type) && !@enums.key?(type) && !host_type(type)

    def expression_type_name(type, array) = array ? "#{type}[]" : type

    # The element pairs an array cast runs (array.md §7); any other pair with a scalar cast is a
    # deferral.
    def element_castable?(from, to)
      return false if composite_type?(from) || composite_type?(to) || Types::RANGES.key?(from) || Types::RANGES.key?(to)
      return !JSON_CAST_TYPES.include?(from) if STRING_CAST_TYPES.include?(to)
      return true if NUMERIC_CAST_TYPES.include?(from) && NUMERIC_CAST_TYPES.include?(to)
      return NUMERIC_CAST_TYPES.include?(to) || %w[boolean uuid].include?(to) if STRING_CAST_TYPES.include?(from)

      [%w[boolean i32], %w[i32 boolean], %w[uuid bytea], %w[bytea uuid]].include?([from, to])
    end

    # PostgreSQL has these casts and jed has not built them: 0A000, not a missing cast.
    def postgresql_cast_unbuilt?(source, target)
      STRING_CAST_TYPES.include?(source) && !composite_type?(target) || STRING_CAST_TYPES.include?(target) ||
        source == 'bytea' && Types::INTEGER_BITS.key?(target) || target == 'bytea' && Types::INTEGER_BITS.key?(source) ||
        source == 'jsonb' && (target == 'boolean' || NUMERIC_CAST_TYPES.include?(target))
    end

    def validate_row_field(left, right) = validate_comparison(left, right)

    def validate_comparison(left, right)
      ensure_comparable_type(left.type)
      ensure_comparable_type(right.type)
      return if left.type == 'unknown' || right.type == 'unknown'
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
            validate_row_field(a, b)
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
      raise Error.new('42883', "type #{type} has no comparison operator", subject: type) if %w[json jsonpath].include?(type)
      return ensure_comparable_type(type[0...-2], seen) if type.end_with?('[]')
      return if seen[type]
      seen[type] = true
      (@types[type] || []).each { |field| ensure_comparable_type(field[:type], seen) }
    end
    public :ensure_comparable_type

    # Values are told apart by their type's equality operator and sorted by its ordering operator, and
    # a type that is not comparable has neither (host-types.md §2.3). `record_fields` are an anonymous
    # record's.
    def require_equality(type, record_fields = nil, **fields) = require_operator('equality', type, record_fields, fields)

    def require_ordering(type, record_fields = nil, **fields)
      require_operator('ordering', type, record_fields, { hint: KeyLocation::ORDERING_HINT, **fields })
    end

    def require_operator(operator, type, record_fields, fields)
      [type, *record_fields&.map { |field| field[:type] }].each { |part| ensure_comparable_type(part) }
    rescue Error
      raise Error.new('42883', "could not identify an #{operator} operator for type #{type}", subject: type, **fields)
    end
    public :require_equality, :require_ordering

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
      Types.compare_composites(operator, left, right)
    end
  end
  Engine.prepend(Resolution)
end
