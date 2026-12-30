# frozen_string_literal: true

module JedNative
  module ExtendedExpressions
    def compile(node, columns)
      case node[:kind]
      when :subquery, :exists, :array_query
        outer = @outer.flat_map(&:first) + columns
        metadata = query_metadata(node[:query], outer)
        kind = node[:kind]
        if kind != :exists && metadata[:columns].length != 1
          raise Error.new('42601', 'subquery must return exactly one column')
        end
        type = kind == :exists ? 'boolean' : metadata[:columns][0][:type]
        type = 'text' if type == 'unknown'
        type += '[]' if kind == :array_query
        if metadata[:correlated]
          Expression.new(kind: kind, type: type, value: node[:query], extra: { scope: columns, negated: node[:negated] })
        else
          relation = select(node[:query])
          value = case kind
          when :exists then node[:negated] ? relation.rows.empty? : !relation.rows.empty?
          when :array_query then ArrayValue.new(relation.rows.map(&:first), element_type: type[0...-2])
          else
            raise Error.new('21000', 'scalar subquery returned multiple rows') if relation.rows.length > 1
            relation.rows.first&.first
          end
          Expression.new(kind: :literal, type: type, value: value)
        end
      when :collate
        raise Error.new('42704', "collation #{node[:name]} is not loaded") unless node[:name] == 'C'
        super(node[:expr], columns)
      when :subscript
        value = compile(node[:expr], columns)
        raise Error.new('42804', 'subscript needs an array') unless value.type.end_with?('[]')
        # The bounds are operands like the array: a spec holds their positions.
        operands = [value]
        specs = node[:specs].map do |spec|
          spec.transform_values do |bound|
            next bound unless bound.is_a?(Hash)
            index = compile(bound, columns)
            unless Types::INTEGER_BITS.key?(index.type) || %w[unknown null].include?(index.type)
              raise Error.new('42804', "array subscript must be an integer, not #{index.type}")
            end
            # A constant is assigned to i32, so one beyond it is an error of the statement.
            begin
              Types.check_integer(index.value, 'i32') if index.kind == :literal && index.value
            rescue Error => error
              error.position = expression_location(bound, columns)
              raise
            end
            operands << index
            operands.length - 1
          end
        end
        slice = specs.any? { |s| s[:slice] }
        Expression.new(kind: :subscript, type: slice ? value.type : value.type[0...-2], args: operands, extra: { specs: specs })
      when :quantified
        Expression.new(kind: :quantified, type: 'boolean', args: [compile(node[:left], columns), compile(node[:right], columns)], extra: node)
      when :is_json
        Expression.new(kind: :is_json, type: 'boolean', args: [compile(node[:expr], columns)], extra: node)
      when :binary
        if node[:escape] && %w[like ilike not\ like not\ ilike].include?(node[:op])
          node = node.merge(right: SourcePosition.keep(node, { kind: :call, name: 'like_escape', args: [node[:right], node[:escape]] })).reject { |key, _| key == :escape }
        end
        expression = super
        return expression if expression.type != 'boolean' && Bitwise::OPERATORS.include?(expression.value)
        left, right = expression.args
        # Untyped constants adopt the declared type at their use site; a typed
        # expression never gets this permission merely because it is constant.
        contextual_binary(expression.value, left, right)
        expression.type = binary_type(expression.value, left.type, right.type)
        if Types::INTEGER_BITS.key?(left.type) && Types::INTEGER_BITS.key?(right.type) && %w[+ - * / % = <> != < <= > >=].include?(expression.value)
          bits = Types::INTEGER_BITS[expression.type]
          expression.extra = { integer_kernel: true, minimum: bits && -(1 << (bits - 1)), maximum: bits && (1 << (bits - 1)) - 1 }
        end
        expression
      else super
      end
    end

    def contextual_binary(op, left, right)
      return if %w[-> ->> #> #>> ? ?| ?& ||].include?(op)
      if %w[+ - * / %].include?(op)
        unknown = ->(expr) { %w[unknown null].include?(expr.type) ||
                               expr.kind == :literal && expr.type == 'text' && expr.extra&.dig(:untyped) }
        if unknown.call(left) && unknown.call(right)
          # A subquery beside a string literal: neither operand chooses the other's type.
          untyped = [left, right].partition { |arg| arg.extra.is_a?(Hash) && arg.extra[:untyped] && arg.type == 'text' }
          if untyped.first.length == 1 && !%i[literal param].include?(untyped.last.first.kind)
            raise Error.new('42883', "operator does not exist: #{left.type} #{op} #{right.type}")
          end
          raise Error.new('42725', "operator is not unique: unknown #{op} unknown")
        end
        [[left, right], [right, left]].each do |arg, sibling|
          next unless arg.kind != :param && %w[unknown null].include?(arg.type)
          raise Error.new('42725', 'operator is not unique') if op == '+' && %w[time date].include?(sibling.type)
          arg.type = if op == '+' && %w[timestamp timestamptz].include?(sibling.type)
            'interval'
          elsif %w[* /].include?(op) && sibling.type == 'interval'
            'f64'
          else
            sibling.type
          end
        end
      end
      comparison = %w[= <> != < <= > >= is\ distinct\ from is\ not\ distinct\ from].include?(op)
      [[left, right], [right, left]].each do |constant, other|
        next unless constant.kind == :param && !constant.extra&.dig(:explicit_cast) || constant.kind == :literal && constant.extra&.dig(:untyped)
        if constant.kind == :literal
          # Pair operators choose a result width without narrowing literals.
          next if Types::INTEGER_BITS.key?(constant.type) && Types::INTEGER_BITS.key?(other.type)
          next if %w[f32 f64].include?(other.type) && %w[i16 i32 i64 decimal].include?(constant.type)
        end
        next if %i[literal param].include?(other.kind) || other.type == 'unknown'
        # A composite reads no bare literal (composite.md §5).
        next if (other.type == 'record[]' || @types.key?(other.type)) && constant.kind == :literal
        numeric = %w[i16 i32 i64 f32 f64 decimal]
        next unless comparison || numeric.include?(constant.type) && numeric.include?(other.type)
        if constant.kind == :literal
          if Types::INTEGER_BITS.key?(constant.type) && other.type == 'decimal'
            constant.extra = (constant.extra || {}).merge(native_integer_bound: true)
          end
          constant.value = cast_value(constant.value, other.type)
        else
          if contextual_parameter_cast?(constant, other.type)
            cast_value(@params[constant.value], other.type)
            constant.extra = { context_type: true }
          else
            constant.extra = nil
          end
        end
        constant.type = other.type
      end
    end

    def contextual_parameter_cast?(parameter, target)
      bound = @native_binding_types&.[](parameter.value) || parameter.type
      bound_width = Types::INTEGER_BITS[bound]
      target_width = Types::INTEGER_BITS[target]
      # Repeated integer contexts widen the binding, not each occurrence.
      # Comparisons may inspect a wider value; arithmetic still checks its
      # locally resolved result width, and explicit CAST remains a real cast.
      !bound_width || !target_width || bound_width <= target_width
    end

    RANGE_POSITION_OPERATORS = %w[-|- << >> &< &>].freeze
    CONTAINER_OPERATORS = (%w[@> <@ &&] + RANGE_POSITION_OPERATORS).freeze

    # A containment, overlap or position operator takes two values of one range type, a range and
    # one of its elements (@> and <@), or two jsonb values; arrays are checked before this.
    def container_operands?(op, left, right)
      types = [left, right].reject { |type| %w[unknown null].include?(type) }
      return true if types.empty?
      return types.uniq == ['jsonb'] && %w[@> <@].include?(op) if types.include?('jsonb')

      ranges = types.select { |type| Types::RANGES.key?(type) }
      return ranges.uniq.length == 1 if types.length == 1 || ranges.length == 2
      return false if ranges.empty?

      range, element = op == '@>' ? [left, right] : [right, left]
      %w[@> <@].include?(op) && Types::RANGES.key?(range) &&
        (Types::RANGES[range] == element || FunctionCatalog::CAST_MODES[[element, Types::RANGES[range]]] == 'implicit' ||
         narrowed_range_element?(range, element))
    end

    # An integer element is assigned to a narrower integer range's element type (range-functions.md §3).
    def narrowed_range_element?(range, element)
      wanted = Types::INTEGER_BITS[Types::RANGES[range]]
      actual = Types::INTEGER_BITS[element]
      !!(wanted && actual && actual > wanted)
    end

    def assign_range_element(op, left, right)
      if op == '@>' && narrowed_range_element?(left.type, right.type)
        [left, Expression.new(kind: :host_conversion, type: Types::RANGES[left.type], args: [right])]
      elsif op == '<@' && narrowed_range_element?(right.type, left.type)
        [Expression.new(kind: :host_conversion, type: Types::RANGES[right.type], args: [left]), right]
      else
        [left, right]
      end
    end

    def binary_type(op, left, right)
      if CONTAINER_OPERATORS.include?(op) && !container_operands?(op, left, right) || JsonOperations::JSON_ONLY_OPERATORS.include?(op) && !%w[unknown json jsonb].include?(left)
        raise Error.new('42883', "operator does not exist: #{left} #{op} #{right}")
      end
      return 'boolean' if %w[= <> != < <= > >= and or like ilike not\ like not\ ilike ~ ~* !~ !~* is\ distinct\ from is\ not\ distinct\ from @> <@ && ? ?| ?& -|- << >> &< &> @? @@].include?(op)
      return 'text' if %w[->> #>>].include?(op)
      return left if %w[-> #> #-].include?(op)
      if op == '||' && (left.end_with?('[]') || right.end_with?('[]'))
        a = left.end_with?('[]') ? left[0...-2] : left
        b = right.end_with?('[]') ? right[0...-2] : right
        # A string element converts to the array's element type.
        return left.end_with?('[]') ? left : right if left.end_with?('[]') != right.end_with?('[]') && [a, b].sort == %w[bpchar text]

        return "#{common_type(a, b)}[]"
      end
      return 'text' if op == '||' && (left == 'text' || right == 'text')
      return 'i32' if left == 'date' && right == 'date' && op == '-'
      return 'date' if left == 'date' && Types::INTEGER_BITS.key?(right)
      return 'interval' if %w[timestamp timestamptz].include?(left) && %w[timestamp timestamptz].include?(right) && op == '-'
      return left == 'date' ? 'timestamp' : left if %w[date timestamp timestamptz].include?(left) && right == 'interval'
      if %w[+ - * / %].include?(op)
        if [left, right].all? { |t| %w[i16 i32 i64 decimal f32 f64].include?(t) }
          return 'f64' if [left, right].any? { |t| %w[f32 f64].include?(t) } && left != right
        elsif !Types::RANGES.key?(left) && !%w[unknown null].include?(left) && !%w[unknown null].include?(right)
          raise Error.new('42883', "operator does not exist: #{left} #{op} #{right}")
        end
      end
      common_type(left, right)
    end

    def evaluate(expr, row, group = nil)
      case expr.kind
      when :field
        charge_checked
        value = evaluate(expr.args[0], row, group)
        value && value[expr.value]
      when :subscript
        charge_checked
        value = evaluate(expr.args[0], row, group)
        return nil unless value
        # Every subscript is evaluated, left to right, before any decides.
        specs = expr.extra[:specs]
        bounds = specs.map do |spec|
          if spec[:slice]
            [spec[:low] && evaluate(expr.args[spec[:low]], row, group), spec[:high] && evaluate(expr.args[spec[:high]], row, group)]
          else
            evaluate(expr.args[spec[:index]], row, group)
          end
        end
        if value.respond_to?(:dimensions) && !specs.any? { |spec| spec[:slice] }
          return nil unless value.dimensions.length == specs.length
          offset = 0
          specs.each_index do |axis|
            index = bounds[axis]
            base = value.lower_bounds[axis]
            return nil unless index && index >= base && index < base + value.dimensions[axis]
            offset = offset * value.dimensions[axis] + index - base
          end
          return value[offset]
        end
        specs.each_with_index do |spec, position|
          base = value.respond_to?(:lower_bound) ? value.lower_bound : 1
          if spec[:slice]
            low = spec[:low] ? bounds[position][0] : base
            high = spec[:high] ? bounds[position][1] : base + value.length - 1
            return nil unless low && high
            low, high = [low - base, 0].max, [high - base, value.length - 1].min
            value = ArrayValue.new(low > high ? [] : value[low..high], element_type: expr.type[0...-2])
          else
            index = bounds[position]
            return nil unless index && index >= base && index < base + value.length
            value = value[index - base]
          end
          return nil if value.nil?
        end
        value
      when :quantified
        charge_checked
        left = evaluate(expr.args[0], row, group)
        right_expr = expr.args[1]
        values = if right_expr.kind == :subquery
          correlated(right_expr.extra[:scope], row) { select(right_expr.value).rows.map(&:first) }
        else
          evaluate(right_expr, row, group)
        end
        return nil if values.nil?
        all = expr.extra[:quantifier] == 'all'
        unknown = false
        values.each do |right|
          value = Types.element_compare(expr.extra[:op], left, right)
          return !all if value == !all
          unknown ||= value.nil?
        end
        unknown ? nil : all
      when :array_query
        rel = correlated(expr.extra[:scope], row) { select(expr.value) }
        raise Error.new('42601', 'ARRAY subquery must return one column') unless rel.columns.length == 1
        ArrayValue.new(rel.rows.map(&:first), element_type: rel.columns[0][:type])
      when :is_json
        value = evaluate(expr.args[0], row, group)
        return nil if value.nil?
        begin
          json = value.is_a?(JsonValue) ? value : JsonValue.parse(value.to_s)
          kind = expr.extra[:json_kind]
          answer = kind.nil? || kind == 'value' || (kind == 'array' && json.value.is_a?(Array)) || (kind == 'object' && json.value.is_a?(Hash)) || (kind == 'scalar' && !json.value.is_a?(Array) && !json.value.is_a?(Hash))
        rescue Error
          answer = false
        end
        expr.extra[:negated] ? !answer : answer
      else super
      end
    end
  end
  Engine.prepend(ExtendedExpressions)
end
