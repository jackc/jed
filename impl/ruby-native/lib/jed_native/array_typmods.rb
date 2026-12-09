# frozen_string_literal: true

module JedNative
  # Array element typmods (array.md §13): `numeric(p,s)[]`, `varchar(n)[]`, `timestamp(p)[]`, … The
  # typmod belongs to the declaration and applies to every non-NULL element wherever a value is
  # assigned or cast to the type; the value's shape is unchanged.
  module ArrayTypmods
    TYPMOD_ELEMENTS = %w[decimal text bpchar timestamp timestamptz time interval].freeze

    def self.map_elements(value, &block)
      return value unless value.is_a?(Array)

      values = value.map { |item| item.nil? ? nil : block.call(item) }
      return values unless value.is_a?(ArrayValue)

      ArrayValue.new(values, element_type: value.element_type, dimensions: value.dimensions, lower_bounds: value.lower_bounds)
    end

    def assign(value, column, source = nil)
      type = column[:type]
      mod = column[:type_mod] || column[:typmod]
      return super unless mod && type.is_a?(String) && type.end_with?('[]')

      result = super(value, column.merge(type_mod: nil, typmod: nil), source)
      # The array's domain checks the rounded elements once, after this (domains.md §3).
      element = column.merge(type: type[0...-2], type_mod: mod, typmod: nil, nullable: true, domain: nil)
      ArrayTypmods.map_elements(result) { |item| assign(item, element) }
    end

    def validate_type(type, modifier = nil)
      if modifier && type.end_with?('[]')
        element = type[0...-2]
        validate_type(type)
        if element.end_with?('[]') || !TYPMOD_ELEMENTS.include?(element)
          raise Error.new('0A000', "type modifiers are not supported for #{element}[]")
        end
        return validate_type(element, modifier)
      end
      super
    end

    private

    def explicit_modifier(value, type, modifier)
      if modifier && type.is_a?(String) && type.end_with?('[]')
        element = type[0...-2]
        return ArrayTypmods.map_elements(value) { |item| explicit_modifier(item, element, modifier) }
      end
      super
    end
  end
  Engine.prepend(ArrayTypmods)
end
