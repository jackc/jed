# frozen_string_literal: true

module JedNative
  module RangeConstructors
    # Whether an argument's type fits its slot (range-functions.md RF1): an integer bound fits any
    # integer range and numrange, char(n) fits the text of the bounds, and a string literal is read
    # only as a date or a timestamp.
    def self.fits?(arg, type, slot)
      return %w[text date timestamp timestamptz].include?(slot) if Types.untyped_string?(arg)
      return true if type.nil? || %w[null unknown].include?(type) || type == slot
      return slot == 'text' if type == 'bpchar'
      Types::INTEGER_BITS.key?(type) && (slot == 'decimal' || Types::INTEGER_BITS.key?(slot))
    end

    def self.check(name, args, types, element)
      return if args.length.between?(2, 3) && args.each_index.all? { |index| fits?(args[index], types[index], index < 2 ? element : 'text') }
      raise Error.new('42883', "no #{name} function for those argument types")
    end

    def compile(node, columns)
      if node[:kind] == :range_bound
        # An integer bound of a numrange is a decimal without a conversion node.
        bound = compile(node[:expr], columns)
        return Types::INTEGER_BITS.key?(bound.type) ? Expression.new(kind: :numeric_context, type: 'decimal', args: [bound]) : bound
      end
      if node[:kind] == :call && (element = Types::RANGES[Types.normalize(node[:name])])
        args = node[:args].map { |arg| arg[:kind] == :literal ? arg : { kind: :resolved_expression, expression: compile(arg, columns) } }
        types = args.map { |arg| arg[:kind] == :literal ? (arg[:type] unless arg[:value].nil?) : arg[:expression].type }
        RangeConstructors.check(node[:name], args, types, element)
        args = args.each_with_index.map do |arg, index|
          target = index < 2 ? element : 'text'
          if arg[:kind] == :literal && (arg[:untyped] || arg[:value].nil?)
            if (bounds = Types::INTEGER_BOUNDS[target]) && arg[:value].is_a?(Integer) && !arg[:value].between?(bounds[0], bounds[1] - 1)
              # The call refuses it when it runs.
              arg
            elsif arg[:value].is_a?(Numeric) || arg[:type] == 'decimal' || arg[:value].nil?
              { kind: :literal, value: cast_value(arg[:value], target), type: target }
            else
              SourcePosition.keep(arg, { kind: :cast, type: target, expr: arg })
            end
          elsif types[index] == 'bpchar' then { kind: :cast, type: 'text', expr: arg }
          else index < 2 && element == 'decimal' ? { kind: :range_bound, expr: arg } : arg
          end
        end
        return super(node.merge(args: args), columns)
      end
      super
    end
  end
  Engine.prepend(RangeConstructors)

  module RangeBinding
    def function(node, scope, wanted)
      if (element = Types::RANGES[Types.normalize(node[:name])])
        args = node[:args] || []
        types = args.each_with_index.map { |arg, index| known?(type = expression(arg, scope, index < 2 ? element : 'text')) ? type : nil }
        RangeConstructors.check(node[:name], args, types, element)
        return Types.normalize(node[:name])
      end
      super
    end
  end
  ParameterBindings.prepend(RangeBinding)
end
