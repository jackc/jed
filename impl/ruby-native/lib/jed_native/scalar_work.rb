# frozen_string_literal: true

module JedNative
  # Work scales with logical values, independent of Ruby's integer limb size.
  module ScalarWork
    OPERATORS = (Resolution::COMPARISONS + %w[+ - * / %]).freeze
    ARRAY_MATCHES = %w[@> <@ &&].freeze
    CHARACTER_COUNTS = %w[length char_length character_length].freeze

    # Traversing every pair is priced before matching starts, NULL elements
    # included, so no element is walked just to measure it (cost.md §Calibration).
    def array_traversal_work(left, right)
      debit(4 * (left.length + right.length) + left.length * right.length)
      guard
    end

    # A character count pays by its operand's UTF-8 size and, for each multibyte
    # scalar, by its continuation bytes. Padding a bpchar count drops is still
    # size (cost.md §Calibration). A binary length is stored, not counted.
    def character_work(value, count)
      return if value.is_a?(Bytea)
      count = value.length if value.is_a?(Bpchar)
      bytes = value.bytesize
      debit(bytes / CharacterWork::BYTES_PER_BLOCK + (bytes - count) / CharacterWork::CONTINUATIONS_PER_BLOCK)
    end

    # A comparison or an arithmetic operator whose work grows with its operands.
    def evaluate_sized_binary(expression, row, group = nil)
      charge_checked
      left = evaluate(expression.args[0], row, group)
      right = evaluate(expression.args[1], row, group)
      operator = expression.value
      if left.instance_of?(Integer) && right.instance_of?(Decimal) then left = Decimal.new(left)
      elsif right.instance_of?(Integer) && left.instance_of?(Decimal) then right = Decimal.new(right)
      end
      unless left.instance_of?(Decimal) && right.instance_of?(Decimal)
        scalar_work(operator, left, right)
        return Types.binary(operator, left, right, type: expression.type)
      end
      return divide_decimals(left, right) if operator == '/'
      raise Error.new('22012', 'division by zero') if operator == '%' && right.zero?
      units = ScalarWork.decimal_units(operator, left, right)
      charge_checked(units - 1) if units > 1
      case operator
      when '+' then left + right
      when '-' then left - right
      when '*' then left * right
      when '%' then left % right
      when 'is distinct from', 'is not distinct from' then Types.binary(operator, left, right, type: expression.type)
      else ordered?(operator, left <=> right)
      end
    end

    def divide_decimals(left, right)
      raise Error.new('22012', 'division by zero') if right.zero?
      scale = left.division_scale(right)
      units = ScalarWork.division_units(left, right, scale)
      charge_checked(units - 1) if units > 1
      left.divide(right, scale)
    end

    # The size-scaled decimal_work of one operator over two decimals (cost.md §3).
    def self.decimal_units(operator, left, right)
      return division_units(left, right, left.division_scale(right)) if operator == '/'
      first = left.zero? ? 0 : Decimal.digits(left.coefficient)
      second = right.zero? ? 0 : Decimal.digits(right.coefficient)
      return digit_groups(first) * digit_groups(second) if operator == '*'
      # Both operands at the larger scale.
      gap = left.scale - right.scale
      gap.positive? ? second += gap : first -= gap
      operator == '%' ? digit_groups(first) * digit_groups(second) : digit_groups(first > second ? first : second)
    end

    # The same for a quotient of `scale` places.
    def self.division_units(left, right, scale)
      first = left.zero? ? 0 : Decimal.digits(left.coefficient)
      second = Decimal.digits(right.coefficient)
      shift = scale + right.scale - left.scale
      shift.positive? ? digit_groups(first + shift) * digit_groups(second) : digit_groups(first) * digit_groups(second - shift)
    end

    # The base-10000 groups that many digits fill, at least one.
    def self.digit_groups(digits) = digits > 4 ? (digits + 3) / 4 : 1

    # What a comparison of two members charges beyond its own unit: only decimals scale it.
    def decimal_work(operator, left, right)
      scalar_work(operator, left, right) if left.is_a?(Decimal) || right.is_a?(Decimal)
    end

    def scalar_work(operator, left, right)
      return if left.nil? || right.nil? || left.is_a?(EnumValue) || left.is_a?(UUID)
      if left.is_a?(Decimal) && (right.is_a?(Decimal) || right.is_a?(Integer)) || right.is_a?(Decimal) && left.is_a?(Integer)
        left, right = Decimal.parse(left), Decimal.parse(right)
        return if %w[/ %].include?(operator) && right.zero?
        units = ScalarWork.decimal_units(operator, left, right)
        charge_checked(units - 1) if units > 1
      elsif operator == 'is distinct from' || operator == 'is not distinct from'
        # IS [NOT] DISTINCT FROM charges no varlen_compare (cost.md).
      elsif left.is_a?(Bpchar) && right.is_a?(Bpchar)
        # As the texts it compares, whose padding is stripped (bpchar.md §11).
        scalar_work(operator, left.stripped, right.stripped)
      elsif left.is_a?(String) && right.is_a?(String) && Resolution::COMPARISONS.include?(operator)
        length = left.is_a?(Bytea) ? left.bytesize : left.length
        other = right.is_a?(Bytea) ? right.bytesize : right.length
        length = other if other < length
        charge_checked(length - 1) if length > 1
      end
    end
  end
  Engine.prepend(ScalarWork)

  # A MIN/MAX fold over text or bytea meters each comparison after the
  # group's first non-NULL input as GREATEST/LEAST do (cost.md "Aggregate folds").
  module MinMaxFoldWork
    def minmax_fold_work(running, value)
      if running.is_a?(Bpchar) && value.is_a?(Bpchar)
        running, value = Bpchar.as_text(running), Bpchar.as_text(value)
      end
      return unless running.is_a?(String) && value.is_a?(String) && !running.is_a?(EnumValue) && !running.is_a?(UUID)
      label = CollationRules.combine([CollationRules.label(running), CollationRules.label(value)])
      if label&.table
        charge_checked(collation_comparison_points(running, value))
      else
        scalar_work('<', running, value)
      end
    end

    def minmax_fold(values, name)
      result = nil
      values.each do |value|
        next if value.nil?
        if result.nil?
          result = value
          next
        end
        minmax_fold_work(result, value)
        comparison = Types.compare(value, result)
        result = value if name == 'min' ? comparison.negative? : comparison.positive?
      end
      result
    end
  end
  Engine.prepend(MinMaxFoldWork)

  module FoldComparisonWork
    def call_comparison_fold(name, args, context, types)
      if context
        if name == 'nullif'
          context.scalar_work('=', *args)
        else
          accumulator = nil
          args.each do |value|
            next if value.nil?
            if accumulator
              context.scalar_work('<', accumulator, value) unless context.charge_collated_ordering(accumulator, value)
              comparison = Types.compare(accumulator, value)
              accumulator = value if name == 'greatest' ? comparison.negative? : comparison.positive?
            else
              accumulator = value
            end
          end
        end
      end
      call_builtin(name, args, context, types)
    end
  end
  Functions.singleton_class.prepend(FoldComparisonWork)
end
