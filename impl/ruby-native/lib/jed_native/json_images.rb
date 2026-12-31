# frozen_string_literal: true

module JedNative
  # PostgreSQL's JSON image depends on the static source type, most visibly for
  # f32 and named records. Keep that metadata through the call's evaluation.
  module JsonImages
    JSON_IMAGES = %w[to_json to_jsonb array_to_json row_to_json json_scalar json_build_array jsonb_build_array json_build_object jsonb_build_object json_object jsonb_object].freeze

    def compile(node, columns)
      return super unless node[:kind] == :call && JSON_IMAGES.include?(node[:name])
      args = node[:args].map { |arg| compile(arg, columns) }
      name = node[:name]
      if %w[json_object jsonb_object].include?(name)
        raise Error.new('42883', 'JSON object requires one or two text arrays') unless args.length.between?(1, 2)
        args = args.map { |arg| arg.type == 'bpchar[]' ? Expression.new(kind: :cast, type: 'text[]', args: [arg]) : arg }
        args = json_adapt_arguments(args, ['text[]'] * args.length)
      elsif !name.include?('_build_')
        maximum = %w[array_to_json row_to_json].include?(name) ? 2 : 1
        raise Error.new('42883', 'invalid JSON function arity') unless args.length.between?(1, maximum)
        raise Error.new('42883', 'array_to_json requires an array') if name == 'array_to_json' && !args[0].type.end_with?('[]') && !%w[null unknown].include?(args[0].type)
        if name == 'row_to_json' && !%w[record unknown null].include?(args[0].type) && !@types.key?(args[0].type)
          code = args[0].kind == :literal && args[0].extra&.dig(:untyped) && args[0].type == 'text' ? '0A000' : '42883'
          raise Error.new(code, 'row_to_json requires a record')
        end
        if args.length == 2
          argument = args[1]
          if argument.kind == :literal && (argument.value.nil? || argument.value.is_a?(String) && argument.extra&.dig(:untyped))
            args[1] = Expression.new(kind: :literal, type: 'boolean', value: cast_value(argument.value, 'boolean'))
          elsif argument.type != 'boolean'
            raise Error.new('42883', 'JSON pretty flag requires boolean')
          end
        end
      end
      Expression.new(kind: :json_image, value: name, args: args, type: name.start_with?('jsonb') || name == 'to_jsonb' ? 'jsonb' : 'json', extra: node)
    end

    def json_image_text(value, type, expression = nil, pretty: false)
      case value
      when nil then return 'null'
      when JsonValue, Integer, Decimal then return value.to_s
      when String then return JsonValue.escape(value) if value.instance_of?(String)
      when Float
        text = Types.format(value, type)
        return value.finite? ? text : JsonValue.escape(text)
      end
      if json_record?(value, type)
        elements = []
        each_json_field(value, type, expression) { |name, item, item_type, child| elements << "#{JsonValue.escape(name)}:#{json_image_text(item, item_type, child)}" }
        return "{#{elements.join(pretty ? ",\n " : ',')}}"
      elsif value.is_a?(ArrayValue) || type.end_with?('[]')
        element_type = type.end_with?('[]') ? type[0...-2] : value.element_type
        dimensions = value.is_a?(ArrayValue) ? value.dimensions : [value.length]
        return '[]' if dimensions.empty? || value.empty?
        position = 0
        build = lambda do |depth|
          items = Array.new(dimensions[depth]) do
            if depth + 1 < dimensions.length
              build.call(depth + 1)
            else
              item = value[position]
              position += 1
              json_image_text(item, element_type)
            end
          end
          '[' + items.join(pretty && depth.zero? ? ",\n " : ',') + ']'
        end
        return build.call(0)
      elsif value.is_a?(TimestampValue)
        text = Types.format(value, type).sub(' ', 'T')
        text += ':00' if type == 'timestamptz' && /[+-]\d\d\z/.match?(text)
        return JsonValue.escape(text)
      elsif value.is_a?(DateValue) || value.is_a?(TimeValue) || value.is_a?(Bpchar) || value.is_a?(IntervalValue) || value.is_a?(UUID) || value.is_a?(Bytea) || value.is_a?(RangeValue) || value.is_a?(JsonPathValue)
        return JsonValue.escape(Types.format(value, type))
      end
      JsonValue.render(value, spaces: false)
    end

    def json_record?(value, type) = value.is_a?(CompositeValue) || type == 'record' || @types.key?(type)

    # The name and value of each field of a record, its type, and the expression that it comes from.
    def each_json_field(value, type, expression)
      fields = @types[type]
      names = value.field_names if value.is_a?(CompositeValue)
      value.each_with_index do |item, i|
        child = expression.args[i] if expression&.kind == :row
        yield (fields ? fields[i][:name] : names ? names[i] : "f#{i + 1}"), item, fields&.[](i)&.dig(:type) || child&.type || Types.infer(item), child
      end
    end

    def json_image_value(value, type, expression = nil, binary: true)
      return JsonValue.new(json_image_node(value, type, expression)) if binary
      JsonValue.written(json_image_text(value, type, expression))
    end

    # What reading the image's text gives, without the text where the value shows it.
    def json_image_node(value, type, expression = nil)
      case value
      when nil, true, false, Decimal then return value
      when Integer then return Decimal.new(value)
      when String then return value if value.instance_of?(String)
      when JsonValue then return value.value if value.binary
      when CompositeValue
        node = {}
        each_json_field(value, type, expression) { |name, item, item_type, child| node[name] = json_image_node(item, item_type, child) }
        return node
      end
      JsonValue.parse(json_image_text(value, type, expression), binary: true).value
    end

    def json_key_text(value, type)
      if value.is_a?(TimestampValue) || value.is_a?(DateValue) || value.is_a?(TimeValue) || value.is_a?(IntervalValue)
        JsonValue.parse(json_image_text(value, type)).value
      else
        Types.format(value, type)
      end
    end

    def evaluate_json_image(expression, row, group = nil)
      charge_checked
      values = expression.args.map { |arg| evaluate(arg, row, group) }
      args = expression.args
      name = expression.value
      binary = expression.type == 'jsonb'
      if expression.extra[:variadic]
        return nil if values.last.nil?
        array = values.pop
        expr = args.last
        type = expr.type.delete_suffix('[]')
        args = args[0...-1] + array.map { Expression.new(kind: :literal, type: type) }
        values.concat(array)
      end
      result = case name
               when 'json_build_object', 'jsonb_build_object' then built_json_object(values, args, binary)
               when 'json_build_array', 'jsonb_build_array' then built_json_array(values, args, binary)
               when 'json_object', 'jsonb_object' then paired_json_object(values, binary)
               else
                 return nil if values[0].nil? || values.length > 1 && values[1].nil?
                 charge_zone_renders(values[0])
                 if values[1] == true then JsonValue.parse(json_image_text(values[0], args[0].type, args[0], pretty: true), binary: binary)
                 else json_image_value(values[0], args[0].type, args[0], binary: binary)
                 end
               end
      return if result.nil?
      charge_checked(LogicalMemory.payload(result, expression.type)) unless growth_constant?(expression)
      result
    end

    def built_json_array(values, args, binary)
      charge_checked(values.length + zone_render_count(values))
      return JsonValue.written("[#{values.each_with_index.map { |value, i| json_image_text(value, args[i].type, args[i]) }.join(', ')}]") unless binary
      JsonValue.new(values.each_with_index.map { |value, i| json_image_node(value, args[i].type, args[i]) })
    end

    def built_json_object(values, args, binary)
      charge_checked(values.length + zone_render_count(values))
      raise Error.new('22023', 'argument list must have even number of elements') unless values.length.even?
      0.step(values.length - 1, 2) do |i|
        key = values[i]
        raise Error.new(binary ? '22023' : '22004', 'JSON object key must not be null') if key.nil?
        raise Error.new('22023', 'JSON object key must be scalar') if key.is_a?(Array) || key.is_a?(JsonValue)
      end
      object, members = {}, []
      0.step(values.length - 1, 2) do |i|
        key, value, argument = json_key_text(values[i], args[i].type), values[i + 1], args[i + 1]
        key = String.new(key) unless key.instance_of?(String)
        next object[key] = json_image_node(value, argument.type, argument) if binary
        members << "#{JsonValue.escape(key)} : #{json_image_text(value, argument.type, argument)}"
      end
      binary ? JsonValue.new(object) : JsonValue.written("{#{members.join(', ')}}")
    end

    # An object of the texts in one or two arrays, or nil when one of them is NULL.
    def paired_json_object(values, binary)
      return if values.any?(&:nil?)
      if values.length == 2
        raise Error.new('2202E', 'arrays must be one-dimensional') if values.any? { |v| v.dimensions.length > 1 }
        raise Error.new('2202E', 'mismatched array dimensions') unless values[0].length == values[1].length
        pairs = values[0].zip(values[1])
      else
        dims = values[0].dimensions
        raise Error.new('2202E', 'array must have two columns') if dims.length > 2 || dims.length == 2 && dims[1] != 2
        raise Error.new('2202E', 'array must have an even number of elements') unless values[0].length.even?
        pairs = values[0].each_slice(2).to_a
      end
      charge_checked(pairs.length)
      raise Error.new('22004', 'null JSON object key') if pairs.any? { |key, _| key.nil? }
      text = "{#{pairs.map { |key, value| "#{JsonValue.escape(key)} : #{value.nil? ? 'null' : JsonValue.escape(value)}" }.join(', ')}}"
      JsonValue.parse(text, binary: binary)
    end
  end
  Engine.prepend(JsonImages)
end
