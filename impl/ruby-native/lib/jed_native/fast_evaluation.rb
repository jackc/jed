# frozen_string_literal: true

module JedNative
  module FastEvaluation
    # Canonical integer values only need a range check. Avoid forwarding through
    # temporal/composite/collation keyword wrappers for every row in a numeric
    # filter or aggregate; nominal types keep their registry precedence.
    def cast_value(value, type, source_type: nil)
      if value.is_a?(Integer) && Types::INTEGER_BITS.key?(type) && !@types.key?(type)
        return Types.check_integer(value, type)
      end
      super(value, type, source_type: source_type)
    end
  end
  Engine.prepend(FastEvaluation)
end
