# frozen_string_literal: true

module JedNative
  module ArraySemantics
    def compile(node, columns)
      if node[:kind] == :call
        if node[:variadic]
          return super if node[:name].start_with?('json') || %w[concat concat_ws format].include?(node[:name])
          raise Error.new('42883', 'function has no variadic overload') unless %w[num_nulls num_nonnulls].include?(node[:name])
          argument = compile(node[:args].first, columns)
          raise Error.new('42804', 'VARIADIC argument must be an array') unless argument.type.end_with?('[]')
          return Expression.new(kind: :variadic_count, type: 'i32', value: node[:name], args: [argument])
        end
        if %w[num_nulls num_nonnulls].include?(node[:name]) && node[:args].empty?
          raise Error.new('42883', 'function needs at least one argument')
        end
        if node[:name] == 'array_to_string' && node[:args].length.between?(2, 3)
          argument = compile(node[:args].first, columns)
          unless argument.type.end_with?('[]')
            rest = node[:args].drop(1).map { |arg| compile(arg, columns) }
            polymorphic = [argument, *rest].all? { |arg| %w[text null unknown].include?(arg.type) }
            raise Error.new(polymorphic ? '42804' : '42883', 'array_to_string requires an array')
          end
          node = node.merge(args: [{ kind: :resolved_expression, expression: argument }] + node[:args].drop(1))
        end
      elsif node[:kind] == :quantified && node[:right][:kind] != :subquery
        left = compile(node[:left], columns)
        values = node[:right]
        values = float_array_elements(values, left.type) if values[:kind] == :array && %w[f32 f64].include?(left.type)
        right = compile(values, columns)
        if right.kind == :literal && right.extra&.dig(:untyped) && right.value.is_a?(String) && !%w[null unknown record].include?(left.type) && !left.type.end_with?('[]') && !Types::RANGES.key?(left.type)
          right.type = left.type + '[]'
          right.value = cast_value(right.value, right.type)
        end
        # A bare ARRAY[...] of string literals reads them as x's type
        # (array-functions.md §11.5 item 15, a ledgered divergence).
        if right.kind == :array && !right.args.empty? && right.args.all? { |arg| site_bare_literal?(arg) } &&
            !left.type.end_with?('[]') && !@enums.key?(left.type) && !Types::RANGES.key?(left.type) && site_literal_target?(left.type)
          right.args.each { |arg| adapt_site_literal(arg, left.type) }
          right.type = "#{Types.normalize(left.type)}[]"
        end
        raise Error.new('42P18', 'could not determine the array element type of a NULL ANY/ALL operand') if %w[null unknown].include?(right.type)
        raise Error.new('42809', 'op ANY/ALL (array) requires array on right side') unless right.type.end_with?('[]')
        element = compared_element(:element, right.type.delete_suffix('[]'), right.instance_variable_get(:@record_fields))
        if left.kind == :row && right.kind == :array && element.type == 'record'
          right.args.each do |record|
            validate_record_fields(left, record_field_types(record)) if record.kind == :row
          end
        end
        if %w[f32 f64].include?(left.type) && float_crossing?(left.type, element.type)
          right = convert_to_common(right, 'f64[]')
          element.type = 'f64'
        end
        if %w[f32 f64].include?(element.type) && float_crossing?(left.type, element.type)
          left = widen_float(left)
        end
        begin
          contextual_binary(node[:op], left, element)
          validate_comparison(left, element)
        rescue Error => error
          raise if error.sqlstate == '42804' && record_type?(left.type) && record_type?(element.type) || error.sqlstate.start_with?('22')
          raise Error.new('42883', error.message)
        end
        return Expression.new(kind: :quantified, type: 'boolean', args: [left, right], extra: node)
      end
      expression = super(node, columns)
      if expression.kind == :binary && expression.value == '||' && expression.type.end_with?('[]')
        left, right = expression.args
        left.type = expression.type if %w[null unknown].include?(left.type)
        right.type = expression.type if %w[null unknown].include?(right.type)
        enum_check_concatenation(left, right)
        name = left.type.end_with?('[]') ? (right.type.end_with?('[]') ? 'array_cat' : 'array_append') : 'array_prepend'
        expression.kind, expression.value, expression.extra = :call, name, { array_operator: true }
      end
      unknown_polymorphic_arguments(expression) if expression.kind == :call && node[:kind] == :call
      widen_polymorphic_arguments(expression) if expression.kind == :call && !expression.extra&.dig(:over)
      expression
    end

    # array-functions.md §2 "Applying the widening": an argument whose values
    # change on the way to the common element type is cast, an array element by
    # element. Integer widths share one representation.
    # The numbers written bare in an ARRAY beside a float `x` take x's type (array-functions.md §11.3).
    def float_array_elements(node, type)
      args = node[:args].map do |arg|
        if arg[:kind] == :array then float_array_elements(arg, type)
        elsif arg[:kind] == :literal && arg[:untyped] && (arg[:type] == 'decimal' || Types::INTEGER_BITS.key?(arg[:type]))
          { kind: :resolved_expression, expression: float_argument(compile(arg, []), type) }
        else arg
        end
      end
      node.merge(args: args)
    end

    def widen_polymorphic_arguments(expression)
      slots = FunctionCatalog::SIGNATURES[expression.value]&.find { |entry| entry[0].length == expression.args.length }&.first
      return unless slots&.include?('anycompatiblearray')

      positions = slots.each_index.select { |index| slots[index].start_with?('anycompatible') }
      elements = positions.map { |index| expression.args[index].type.to_s.delete_suffix('[]') }.reject { |type| %w[null unknown].include?(type) }
      return unless elements.uniq.length > 1 && elements.all? { |type| Types::INTEGER_BITS.key?(type) || %w[decimal f32 f64].include?(type) }

      common = elements.reduce { |left, right| common_type(left, right) }
      return if Types::INTEGER_BITS.key?(common)

      expression.args = expression.args.each_with_index.map do |argument, index|
        element = argument.type.to_s.delete_suffix('[]')
        next argument if !positions.include?(index) || element == common || %w[null unknown].include?(element)
        next Expression.new(kind: :literal, type: common, value: cast_value(argument.value, common)) if argument.kind == :literal && argument.extra&.dig(:untyped)

        Expression.new(kind: :cast, type: argument.type.to_s.end_with?('[]') ? "#{common}[]" : common, args: [argument])
      end
    end

    # functions.md §9.1 "Functions with their own resolvers": when every
    # polymorphic argument is unknown, an anycompatible family is text and a
    # strict anyarray/anyrange family is 42804; otherwise an unknown range
    # slot takes the range another argument fixes.
    POLY_COMPATIBLE_ARRAY = %w[array_append array_prepend array_cat array_remove].freeze
    POLY_STRICT_ARRAY = %w[array_ndims array_length cardinality array_dims array_lower array_upper].freeze
    POLY_STRICT_RANGE = %w[range_merge isempty lower_inc upper_inc lower_inf upper_inf].freeze

    def unknown_polymorphic_arguments(expression)
      name = expression.value
      unknown = ->(arg) { arg.is_a?(Expression) && %w[null unknown].include?(arg.type) }
      if POLY_COMPATIBLE_ARRAY.include?(name)
        expression.type = 'text[]' if expression.type == 'unknown[]'
      elsif POLY_STRICT_ARRAY.include?(name)
        raise Error.new('42804', "could not determine polymorphic type for #{name}") if expression.args.first && unknown.call(expression.args.first)
      elsif POLY_STRICT_RANGE.include?(name)
        slots = name == 'range_merge' ? expression.args.first(2) : expression.args.first(1)
        if slots.all?(&unknown)
          raise Error.new('42804', "could not determine polymorphic type for #{name}")
        end
        if name == 'range_merge' && %w[null unknown].include?(expression.type)
          expression.type = slots.find { |arg| !unknown.call(arg) }.type
        end
      end
    end

    def contextual_binary(operator, left, right)
      if %w[+ - * / %].include?(operator) && [left, right].any? { |operand| operand.type.end_with?('[]') }
        raise Error.new('42883', "operator does not exist: #{left.type} #{operator} #{right.type}")
      end
      [[left, right], [right, left]].each do |value, sibling|
        if value.kind == :literal && value.extra&.dig(:untyped) && value.value.is_a?(String) &&
            (sibling.type.end_with?('[]') && sibling.type != 'record[]' || operator != '||' && Types::RANGES.key?(sibling.type))
          value.value = cast_value(value.value, sibling.type)
          value.type = sibling.type
        end
      end
      if %w[|| @> <@ &&].include?(operator)
        # Beside a float array, a decimal or integer constant reads as a float;
        # any other pair keeps its own types. The left array of a containment
        # operator is typed by itself.
        [[left, right], [right, left]].first(operator == '||' ? 2 : 1).each do |sibling, value|
          target = sibling.type.delete_suffix('[]')
          next unless sibling.type.end_with?('[]') && %w[f32 f64].include?(target)
          elements = value.kind == :array ? value.args : [value]
          next if value.kind != :array && operator != '||'
          next unless elements.any? { |child| float_constant?(child) } &&
                      elements.all? { |child| float_constant?(child) || child.type == target || child.kind == :literal && child.value.nil? }
          elements.each do |child|
            next unless float_constant?(child)
            child.value, child.type = cast_value(child.value, target), target
          end
          value.type = sibling.type if value.kind == :array
        end
      end
      super
    end

    def float_constant?(expression)
      expression.kind == :literal && expression.extra&.dig(:untyped) && !expression.value.nil? && !expression.value.is_a?(String)
    end

    def binary_type(operator, left, right)
      if [left, right].any? { |type| type.end_with?('[]') }
        if %w[@> <@ &&].include?(operator)
          unless left == right || %w[unknown null].include?(left) || %w[unknown null].include?(right)
            raise Error.new('42883', 'array operands must have the same element type')
          end
          return 'boolean'
        elsif operator == '||'
          begin
            return super
          rescue Error
            raise Error.new('42883', 'array concatenation has incompatible operands')
          end
        end
      end
      super
    end

    def evaluate(expression, row, group = nil)
      if expression.kind == :variadic_count
        charge_checked
        values = evaluate(expression.args.first, row, group)
        return nil unless values
        nulls = values.count(nil)
        return expression.value == 'num_nulls' ? nulls : values.length - nulls
      elsif expression.kind == :subscript && expression.extra[:specs].any? { |spec| spec[:slice] }
        charge_checked
        value = evaluate(expression.args.first, row, group)
        return nil unless value
        ranges = expression.extra[:specs].each_with_index.map do |spec, index|
          base = value.lower_bounds[index] || 1
          last = base + (value.dimensions[index] || 0) - 1
          low = spec[:slice] ? (spec[:low] ? evaluate(expression.args[spec[:low]], row, group) : base) : 1
          high = spec[:slice] ? (spec[:high] ? evaluate(expression.args[spec[:high]], row, group) : last) : evaluate(expression.args[spec[:index]], row, group)
          return nil if low.nil? || high.nil?
          [[low, base].max - base, [high, last].min - base]
        end
        empty = ranges.length > value.dimensions.length || ranges.any? { |low, high| low > high }
        return ArrayValue.new([], element_type: value.element_type) if empty || value.empty?
        value.dimensions.each_with_index { |length, index| ranges[index] ||= [0, length - 1] }
        dimensions = ranges.map { |low, high| high - low + 1 }
        offsets = [0]
        ranges.each_with_index do |(low, high), index|
          offsets = offsets.flat_map { |offset| (low..high).map { |coordinate| offset * value.dimensions[index] + coordinate } }
        end
        return ArrayValue.new(offsets.map { |offset| value[offset] }, element_type: value.element_type, dimensions: dimensions)
      end
      super
    end
  end
  Engine.prepend(ArraySemantics)

  module ArrayFunctionRules
    def call(name, args, context: nil, arg_types: nil)
      if %w[array_position array_positions array_remove].include?(name)
        raise Error.new('0A000', 'function requires a one-dimensional array') if args[0] && args[0].dimensions.length > 1
        raise Error.new('22004', 'initial subscript must not be NULL') if name == 'array_position' && args.length == 3 && args[0] && args[2].nil?
      end
      super(name, args, context: context, arg_types: arg_types)
    end
  end
  Functions.singleton_class.prepend(ArrayFunctionRules)

  module ArrayBindingRules
    def function(node, scope, wanted)
      if node[:name] == 'array_to_string' && node[:args].length.between?(2, 3)
        type = expression(node[:args].first, scope)
        raise Error.new(%w[text null unknown].include?(type) ? '42804' : '42883', 'array_to_string requires an array') unless type.end_with?('[]')
      end
      super
    end
  end
  ParameterBindings.prepend(ArrayBindingRules)
end
