# frozen_string_literal: true

module JedNative
  module ScalarEdges
    # `mod(a, b)` is the `%` operator.
    # mod(a, b) is resolved as a % b. An error of the call itself is still a function's.
    def self.modulo(call)
      left, right = call[:args]
      yield SourcePosition.keep(call, { kind: :binary, op: '%', left: left, right: right })
    rescue Error => error
      own = error.sqlstate == '42883' && error.position && error.position == SourcePosition.of(call)
      error.hint = ErrorPositions::FUNCTION_HINT if own
      raise
    end

    def compile(node, columns)
      if node[:kind] == :call && node[:name] != node[:name].downcase && FunctionCatalog::SIGNATURES.key?(node[:name].downcase)
        raise Error.new('42883', "function #{node[:name]} does not exist")
      elsif node[:kind] == :call && node[:name] == 'mod' && node[:args].length == 2 && !node[:arg_names]
        return ScalarEdges.modulo(node) { |operation| compile(operation, columns) }
      elsif node[:kind] == :literal && Types::INTEGER_BITS.key?(node[:type])
        Types.check_integer(node[:value], node[:type]) unless node[:value].nil?
      elsif node[:kind] == :call && node[:name] == 'nullif'
        arguments = node[:args].map { |arg| compile(arg, columns) }
        left, right = arguments
        contextual_binary('=', left, right)
        left.type = right.type if %w[unknown null].include?(left.type)
        left.type = 'text' if %w[unknown null].include?(left.type)
        if Types::INTEGER_BITS.key?(left.type) && right.type == 'decimal'
          left = Expression.new(kind: :numeric_context, type: 'decimal', args: [left])
          arguments[0] = left
        end
        node = node.merge(args: arguments.map { |argument| { kind: :resolved_expression, expression: argument } })
      elsif node[:kind] == :call && node[:name] == 'width_bucket' && node[:args].length == 4
        arguments = node[:args].map { |arg| compile(arg, columns) }
        if arguments.first(3).any? { |arg| %w[f32 f64].include?(arg.type) }
          arguments[0, 3] = arguments.first(3).map { |arg| arg.type == 'f32' ? arg : widen_float(arg) }
          arguments.first(3).each do |arg|
            raise Error.new('42883', 'width_bucket arguments have incompatible types') unless %w[f32 f64 null unknown].include?(arg.type)
          end
        else
          raise Error.new('42883', 'width_bucket arguments must be numeric') unless arguments.first(3).all? { |arg| %w[i16 i32 i64 decimal null unknown].include?(arg.type) }
        end
        raise Error.new('42883', 'width_bucket count must be an integer') unless %w[i16 i32 i64 null unknown].include?(arguments.last.type)
        node = node.merge(args: arguments.map { |argument| { kind: :resolved_expression, expression: argument } })
      end
      expression = super(node, columns)
      if expression.kind == :call && %w[coalesce greatest least].include?(expression.value)
        expression.type = 'text' if %w[null unknown].include?(expression.type)
        if %w[greatest least].include?(expression.value)
          begin
            ensure_comparable_type(expression.type)
          rescue Error => error
            # The arguments have one type, so no operand is at fault (error-fields.md §10.2).
            error.placed = true
            raise
          end
        end
      end
      expression
    end

    def evaluate_numeric_context(expression, row, group = nil)
      value = evaluate(expression.args.first, row, group)
      return value && Decimal.parse(value)
    end

    def contextual_binary(operator, left, right)
      if Resolution::COMPARISONS.include?(operator)
        [[left, right], [right, left]].each do |literal, other|
          next unless literal.kind == :literal && literal.extra&.dig(:untyped) && literal.type == 'text' && literal.value.is_a?(String)
          # A string is not read as a composite value, by a constant of the type as by a column.
          next unless other.kind == :literal && !@types.key?(other.type) && !other.extra&.dig(:untyped) && !%w[date f32 f64].include?(other.type) && literal_adapts?(literal, other.type)
          literal.value = cast_value(literal.value, other.type)
          literal.type = other.type
        end
      end
      super
    end

    def binary_type(operator, left, right)
      if %w[&< &> -|-].include?(operator) && [left, right].all? { |type| %w[null unknown].include?(type) }
        raise Error.new('42883', "operator does not exist: unknown #{operator} unknown")
      elsif %w[/ %].include?(operator) && (Types::RANGES.key?(left) || Types::RANGES.key?(right))
        raise Error.new('42883', "operator does not exist: #{left} #{operator} #{right}")
      elsif operator == '||' && (Types::RANGES.key?(left) || Types::RANGES.key?(right)) && [left, right].any? { |type| %w[text bpchar null unknown].include?(type) }
        raise Error.new('0A000', 'casting a range to text is not supported yet')
      elsif %w[+ - *].include?(operator) && (Types::RANGES.key?(left) || Types::RANGES.key?(right))
        raise Error.new('42883', 'range operators require identical range types') unless left == right || [left, right].intersect?(%w[null unknown])
        return Types::RANGES.key?(left) ? left : right
      elsif operator == '||' && !left.end_with?('[]') && !right.end_with?('[]')
        return 'bytea' if [left, right].include?('bytea') && [left, right].all? { |type| %w[bytea null unknown].include?(type) }
        if [left, right].include?('bpchar') && %w[bytea jsonb].intersect?([left, right])
          raise Error.new('42883', "operator does not exist: #{left} || #{right}")
        end
        return 'text' if [left, right].any? { |type| %w[text bpchar null unknown].include?(type) }
        return 'bytea' if left == 'bytea' && right == 'bytea'
        return 'jsonb' if left == 'jsonb' && right == 'jsonb'
        raise Error.new('42883', "operator does not exist: #{left} || #{right}")
      end
      super
    end

    def validate_type(type, modifier = nil)
      raise Error.new('0A000', 'integer display widths are not supported') if modifier && Types::INTEGER_BITS.key?(type)
      super
    end
  end
  Engine.prepend(ScalarEdges)

  module ScalarBindingEdges
    def function(node, scope, wanted)
      if node[:name] == 'nullif'
        left, right = node[:args]
        # A parameter operand is typed as beside `=`.
        binary({ kind: :binary, op: '=', left: left, right: right }, scope, nil) if [left, right].any? { |arg| arg[:kind] == :param }
        types = [expression(left, scope), expression(right, scope)]
        [0, 1].each do |index|
          argument = node[:args][index]
          other = types[1 - index]
          if argument[:kind] == :literal && argument[:untyped] && types[index] == 'text' && (StrictContext::STRING_NATIVE.include?(other) || @engine.enum_type(other))
            types[index] = other
          end
        end
        common(*types, comparison: true)
        type = known?(types[0]) ? types[0] : types[1]
        type = 'decimal' if Types::INTEGER_BITS.key?(type) && types[1] == 'decimal'
        type = 'f64' if (Types::INTEGER_BITS.key?(type) || type == 'decimal') && %w[f32 f64].include?(types[1])
        return known?(type) ? type : 'text'
      end
      result = super
      %w[coalesce greatest least].include?(node[:name]) && !known?(result) ? 'text' : result
    end
  end
  ParameterBindings.prepend(ScalarBindingEdges)
end
