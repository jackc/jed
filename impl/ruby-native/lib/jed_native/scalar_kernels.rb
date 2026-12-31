# frozen_string_literal: true

module JedNative
  # Amplifiers size their result before allocating it. Input scanning consumes
  # work, while only the output consumes the statement's allocation allowance.
  module ScalarKernels
    MAX_RESULT_BYTES = 0x3fffffff

    def call_kernel(name, args, context, types)
      types ||= args.map { |value| Types.infer(value) }
      resolve_signature(name, types)
      return nil if !Functions::NULL_TOLERANT.include?(name) && args.any?(&:nil?)
      run_kernel(name, args, context, types)
    end

    # The kernels of text that are NULL for a NULL.
    TEXT = %w[repeat lpad rpad replace].freeze

    # Runs a kernel whose arguments are resolved, none of them NULL where the function is strict.
    def run_kernel(name, args, context, types)
      a, b, c, d = args
      case name
      when 'jsonb_pretty'
        context&.charge_checked(LogicalMemory.payload(a))
        reserve(context, json_pretty_bytes(a.value))
        a.pretty
      when 'repeat'
        return '' if b <= 0 || a.empty?
        raise Error.new('54000', 'requested length too large') if b > MAX_RESULT_BYTES / a.bytesize
        context&.charge_checked(a.bytesize)
        reserve(context, a.bytesize * b)
        a * b
      when 'lpad', 'rpad'
        raise Error.new('54000', 'requested length too large') if b > MAX_RESULT_BYTES
        return '' if b <= 0
        fill = c || ' '
        context&.charge_checked(a.bytesize + fill.bytesize)
        if b <= a.length || fill.empty?
          result = a[0, b]
          reserve(context, result.bytesize)
          return result
        end
        copies, remainder = (b - a.length).divmod(fill.length)
        suffix = fill[0, remainder]
        reserve(context, a.bytesize + copies * fill.bytesize + suffix.bytesize)
        padding = fill * copies + suffix
        name == 'lpad' ? padding + a : a + padding
      when 'replace'
        context&.charge_checked(a.bytesize)
        count, position, first = 0, 0, nil
        unless b.empty?
          while (found = a.index(b, position))
            count += 1
            first ||= found
            position = found + b.length
          end
        end
        reserve(context, a.bytesize + count * (c.bytesize - b.bytesize))
        return a if count.zero?
        return "#{a[0, first]}#{c}#{a[first + b.length, a.length]}" if count == 1
        # A replacement String gives a backslash a meaning, which SQL does not.
        c.include?('\\') ? a.gsub(b) { c } : a.gsub(b, c)
      when 'array_replace'
        return nil if a.nil?
        input_size = LogicalMemory.payload(a)
        context&.charge_checked(input_size)
        new_size = LogicalMemory.value_bytes(c, a.element_type)
        output_size = input_size
        a.each { |value| output_size += new_size - LogicalMemory.value_bytes(value, a.element_type) if Types.compare(value, b).zero? }
        reserve_array(context, output_size)
        array(a.map { |value| Types.compare(value, b).zero? ? c : value }, a)
      when 'array_to_string'
        return nil if a.nil? || b.nil?
        context&.charge_checked(LogicalMemory.payload(a))
        context&.charge_zone_renders(a)
        items = a.filter_map { |value| value.nil? ? c : scalar_text(value, a.element_type, context) }
        reserve(context, items.sum(&:bytesize) + [items.length - 1, 0].max * b.bytesize)
        items.join(b)
      when 'concat'
        output_texts(args, types, 0, context).join
      when 'concat_ws'
        return nil if a.nil?
        items = output_texts(args, types, 1, context)
        reserve(context, items.sum(&:bytesize) + [items.length - 1, 0].max * a.bytesize)
        items.join(a)
      when 'format'
        return nil if a.nil?
        format_parts(a, args[1..], types[1..], context)
      when 'overlay'
        raise Error.new('22011', 'negative substring length not allowed') if c <= 0
        tail = Types.check_integer(c + (d || b.length), 'i32')
        result = (a[0, c - 1] || a) + b + (a[[tail - 1, 0].max..] || '')
        a.is_a?(Bytea) ? Bytea.new(result) : result
      end
    end

    def reserve_array(context, bytes)
      if context
        context.charge_checked(bytes)
        context.consume_scalar_bytes(bytes)
      elsif bytes > 64 * 1024 * 1024
        raise Error.new('54P04', 'scalar allocation limit exceeded')
      end
    end

    # The texts of the arguments from `first` on that are not NULL.
    def output_texts(args, types, first, context)
      texts, count = [], args.length
      while first < count
        value = args[first]
        texts << scalar_output_text(value, types[first], context) unless value.nil?
        first += 1
      end
      texts
    end

    def scalar_output_text(value, type, context)
      return value if type == 'text' && value.instance_of?(String)
      return value.to_s if value.instance_of?(Integer) && Types::INTEGER_BITS.key?(type)
      context&.charge_zone_renders(value)
      scalar_text(value, type, context)
    end

    def scalar_text(value, type, context)
      return 't' if value == true
      return 'f' if value == false
      context ? context.render_value(value, type) : Types.format(value, type)
    end

    def json_pretty_bytes(value, level = 0)
      case value
      when Array
        return 3 + 4 * level if value.empty?
        4 + 4 * level + (2 + 4 * (level + 1)) * value.length - 2 + value.sum { |item| json_pretty_bytes(item, level + 1) }
      when Hash
        return 3 + 4 * level if value.empty?
        4 + 4 * level + (2 + 4 * (level + 1)) * value.length - 2 + value.sum { |key, item| JsonValue.escape(key).bytesize + 2 + json_pretty_bytes(item, level + 1) }
      else
        JsonValue.render(value).bytesize
      end
    end

    # Store literal/rendered pieces and integer padding lengths, never padding
    # buffers. This also reports malformed later specifiers before admission.
    FORMAT_HINT = 'For a single "%" use "%%".'

    def format_parts(template, values, types, context)
      context&.charge_checked(template.bytesize)
      parts, size, position, next_argument = [], 0, 0, 0
      while position < template.length
        percent = template.index('%', position)
        unless percent
          text = template[position..]
          parts << [text, 0, false]
          size += text.bytesize
          break
        end
        if percent > position
          text = template[position...percent]
          parts << [text, 0, false]
          size += text.bytesize
        end
        position = percent + 1
        if template[position] == '%'
          parts << ['%', 0, false]
          size += 1
          position += 1
          next
        end
        argument = nil
        number, after = format_number(template, position)
        if number && template[after] == '$'
          raise Error.new('22023', 'format specifies argument 0') if number.zero?
          argument, position = number - 1, after + 1
        end
        left = false
        while template[position] == '-'
          left = true
          position += 1
        end
        width = 0
        if template[position] == '*'
          position += 1
          number, after = format_number(template, position)
          if number
            raise Error.new('22023', 'width argument position must be ended by "$"') unless template[after] == '$'
            raise Error.new('22023', 'format specifies argument 0') if number.zero?
            width_index, position = number - 1, after + 1
          else
            width_index = next_argument
          end
          raise Error.new('22023', 'too few arguments for format()') unless width_index < values.length
          value = values[width_index]
          width = value.nil? ? 0 : Types.cast(value.is_a?(Integer) ? value : scalar_output_text(value, types[width_index], context), 'i32')
          raise Error.new('22003', 'number is out of range') if width == -2147483648
          left ||= width.negative?
          width = width.abs
          next_argument = width_index + 1
        else
          number, after = format_number(template, position)
          width, position = number, after if number
        end
        conversion = template[position]
        raise Error.new('22023', 'unterminated format() type specifier', hint: FORMAT_HINT) unless conversion
        raise Error.new('22023', "unrecognized format() type specifier #{conversion.inspect}", hint: FORMAT_HINT) unless %w[s I L].include?(conversion)
        position += 1
        argument ||= next_argument
        raise Error.new('22023', 'too few arguments for format()') unless argument < values.length
        next_argument = argument + 1
        value = values[argument]
        text = value.nil? ? nil : scalar_output_text(value, types[argument], context)
        rendered = case conversion
        when 's' then text || ''
        when 'L' then text.nil? ? 'NULL' : quote_literal(text)
        when 'I'
          raise Error.new('22004', 'null values cannot be formatted as an SQL identifier') if text.nil?
          call('quote_ident', [text])
        end
        padding = [width - rendered.length, 0].max
        size += rendered.bytesize + padding
        parts << [rendered, padding, left]
      end
      reserve(context, size)
      result = +''
      parts.each do |text, padding, left|
        result << (' ' * padding) unless left
        result << text
        result << (' ' * padding) if left
      end
      result
    end

    def format_number(template, position)
      start = position
      position += 1 while (char = template[position]) && char >= '0' && char <= '9'
      return [nil, start] if position == start
      number = template[start...position].to_i
      raise Error.new('22003', 'number is out of range') if number > 2147483647
      [number, position]
    end
  end
  Functions.singleton_class.prepend(ScalarKernels)

  module TextBuilders
    BUILDERS = %w[concat concat_ws format].freeze
    def compile(node, columns)
      return super unless node[:kind] == :call && BUILDERS.include?(node[:name])
      args = node[:args].map { |arg| compile(arg, columns) }
      name = node[:name]
      minimum = name == 'concat_ws' ? 2 : 1
      raise Error.new('42883', 'too few text builder arguments') if args.length < minimum
      if node[:variadic]
        raise Error.new('42804', 'VARIADIC argument must be an array') unless args.last.type.end_with?('[]') || args.last.type == 'unknown'
      end
      if name != 'concat'
        first = args.first
        if first.type == 'unknown'
          first.type = 'text'
        elsif first.type == 'bpchar'
          args[0] = Expression.new(kind: :cast, type: 'text', args: [first])
        elsif first.type != 'text'
          raise Error.new('42883', 'text builder requires text first argument')
        end
      end
      Expression.new(kind: :text_builder, type: 'text', value: name, args: args, extra: node)
    end

    def evaluate_text_builder(expression, row, group = nil)
      charge_checked
      values = expression.args.map { |arg| evaluate(arg, row, group) }
      types = argument_types(expression)
      if expression.extra[:variadic]
        array = values.pop
        types = types.to_a
        type = types.pop.delete_suffix('[]')
        return nil if array.nil? && expression.value != 'format'
        values.concat(array || [])
        types.concat(Array.new((array || []).length, type))
      end
      result = Functions.call(expression.value, values, context: self, arg_types: types)
      charge_checked(result.bytesize) if expression.value == 'concat' && result && !growth_constant?(expression)
      result
    end
  end
  Engine.prepend(TextBuilders)
end
