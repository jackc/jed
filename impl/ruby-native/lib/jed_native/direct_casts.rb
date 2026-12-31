# frozen_string_literal: true

module JedNative
  # The casts that no extension type, session setting or container takes part in, answered before
  # the layers that look for those. A value that already has the type is returned as it is.
  module DirectCasts
    # Built-in scalars whose conversion depends on the value alone.
    SCALARS = %w[i16 i32 i64 decimal f32 f64 boolean text uuid bytea].to_h { |type| [type, true] }.freeze

    # The element type of an array of one of them.
    ELEMENTS = SCALARS.keys.to_h { |type| ["#{type}[]", type] }.freeze

    def cast_value(value, type, source_type: nil)
      case value
      when nil then return nil
      when Integer
        return Types.check_integer(value, type) if Types::INTEGER_BITS.key?(type) && !@types.key?(type)
        return Types.cast_builtin(value, type, source_type) if SCALARS.key?(type)
      when String
        if type == 'text' && (source_type.nil? || source_type == 'text')
          return value if value.instance_of?(String) || value.instance_of?(CollatedText)
        elsif value.instance_of?(String) && SCALARS.key?(type) && type != 'text'
          begin
            return Types.cast_builtin(value, type, source_type)
          rescue Error => error
            error.subject = value
            raise
          end
        end
      when Decimal
        return value if type == 'decimal'
        return Types.cast_builtin(value, type, source_type) if SCALARS.key?(type)
      when true, false
        return value if type == 'boolean'
      when Float
        return Types.cast_builtin(value, type, source_type) if SCALARS.key?(type)
      when Array
        # The elements of an array constructor.
        if value.instance_of?(Array) && (element = ELEMENTS[type]) && value.none?(ArrayValue)
          return ArrayValue.new(value.map { |item| Types.cast_builtin(item, element, nil) unless item.nil? }, element_type: element)
        end
      end
      super
    end
  end
  Engine.prepend(DirectCasts)
end
