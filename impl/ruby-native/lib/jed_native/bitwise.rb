# frozen_string_literal: true

module JedNative
  # The integer operators & | # ~ << >> (functions.md §2.1). They work on two's
  # complement values and never fail; << and >> on ranges stay range operators.
  module Bitwise
    PAIRS = %w[& | #].freeze
    SHIFTS = %w[<< >>].freeze
    OPERATORS = (PAIRS + SHIFTS).freeze

    module_function

    def shift(op, value, count, type)
      return wrap(op == '<<' ? value << (count & 63) : value >> (count & 63), 64) if type == 'i64'
      # i16 shifts in 32 bits and then truncates.
      wrap(wrap(op == '<<' ? value << (count & 31) : value >> (count & 31), 32), type == 'i16' ? 16 : 32)
    end

    def wrap(value, bits)
      half = 1 << (bits - 1)
      return value if value < half && value >= -half
      value &= (1 << bits) - 1
      value >= half ? value - (1 << bits) : value
    end
  end

  module BitwiseOperators
    # The built-in operator over two compiled operands, or nil when a range
    # operand makes it a range operator.
    def compile_bitwise(op, left, right)
      shift = Bitwise::SHIFTS.include?(op)
      return nil if shift && [left, right].any? { |operand| Types::RANGES.key?(operand.type) }
      names = [left, right].map { |operand| bitwise_operand_name(operand) }
      # A subquery without a type is not a literal, so a string beside it is text.
      literals = [left, right].count { |operand| operand.kind == :literal }
      if names.all?('unknown') && (literals != 1 || [left, right].none? { |operand| string_literal?(operand) })
        raise Error.new('42725', "operator is not unique: unknown #{op} unknown")
      end
      # Beside a typed operand, & | # name a string literal by its text type.
      names = names.each_with_index.map { |name, i| string_literal?([left, right][i]) ? 'text' : name } unless shift
      unless names.all? { |name| name == 'unknown' || Types::INTEGER_BITS.key?(name) }
        raise Error.new('42883', "operator does not exist: #{names[0]} #{op} #{names[1]}")
      end
      type = shift ? bitwise_shift_type(op, names) : bitwise_pair_type(names)
      if [left, right].any? { |operand| string_literal?(operand) }
        raise Error.new('42883', "operator does not exist: #{names[0]} #{op} #{names[1]}")
      end
      Expression.new(kind: :binary, type: type, value: op, args: [left, right])
    end

    def compile_bitwise_not(operand)
      name = bitwise_operand_name(operand)
      raise Error.new('42725', 'operator is not unique: ~ unknown') if name == 'unknown'
      raise Error.new('42883', "operator does not exist: ~ #{name}") unless Types::INTEGER_BITS.key?(name)
      Expression.new(kind: :unary, type: name, value: '~', args: [operand])
    end

    private

    def bitwise_operand_name(operand)
      type = Types.normalize(operand.type)
      %w[unknown null].include?(type) || string_literal?(operand) ? 'unknown' : type
    end

    def string_literal?(operand)
      operand.kind == :literal && operand.value.is_a?(String) && operand.extra&.dig(:untyped)
    end

    def bitwise_pair_type(names)
      known = names - ['unknown']
      known.max_by { |name| Types::INTEGER_BITS.fetch(name) }
    end

    # A count is an i32 or i16. An untyped left side is read as the count's
    # type, which only an i32 count makes one operator of.
    def bitwise_shift_type(op, names)
      left, count = names
      if count == 'i64'
        raise Error.new('42883', "operator does not exist: #{left} #{op} #{count}")
      elsif left == 'unknown'
        raise Error.new('42725', "operator is not unique: unknown #{op} #{count}") unless count == 'i32'
        return 'i32'
      end
      left
    end
  end
  Engine.include(BitwiseOperators)

  module BitwiseBindings
    def binary(node, scope, wanted)
      op = node[:op]
      return super unless Bitwise::OPERATORS.include?(op)
      left, right = node.values_at(:left, :right)
      types = [expression(left, scope), expression(right, scope)]
      return super if types.any? { |type| known?(type) && !Types::INTEGER_BITS.key?(type) }
      lt, rt = types
      # NULL gives a parameter no type.
      if [left, right].any? { |arg| arg[:kind] == :param } && [left, right].any? { |arg| null_literal?(arg) } && !known?(lt) && !known?(rt)
        raise Error.new('42725', "operator is not unique: unknown #{op} unknown") if @final
        return ParameterBindings::UNKNOWN
      end
      if Bitwise::SHIFTS.include?(op)
        if !known?(lt) && !known?(rt)
          raise Error.new('42725', "operator is not unique: unknown #{op} unknown") if @final
          return ParameterBindings::UNKNOWN
        end
        expression(right, scope, 'i32') if right[:kind] == :param && known?(lt)
        lt = expression(left, scope, 'i32') if left[:kind] == :param && !known?(lt) && rt == 'i32'
        return lt
      end
      lt = expression(left, scope, known?(rt) ? rt : 'i64') if left[:kind] == :param
      rt = expression(right, scope, known?(lt) ? lt : 'i64') if right[:kind] == :param
      return ParameterBindings::UNKNOWN unless known?(lt) || known?(rt)
      return known?(lt) ? lt : rt unless known?(lt) && known?(rt)
      Types.promote(lt, rt)
    end
  end
  ParameterBindings.prepend(BitwiseBindings)
end
