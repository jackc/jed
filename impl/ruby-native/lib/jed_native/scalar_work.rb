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

    def evaluate(expression, row, group = nil)
      if expression.kind == :binary && OPERATORS.include?(expression.value) && expression.args.any? { |arg| %w[decimal text bpchar bytea].include?(Types.base(arg.type)) }
        charge_checked
        left, right = expression.args.map { |arg| evaluate(arg, row, group) }
        scalar_work(expression.value, left, right)
        return Types.binary(expression.value, left, right, type: expression.type)
      end
      super
    end

    # The size-scaled decimal_work of one operator over two decimals (cost.md §3).
    def self.decimal_units(operator, left, right)
      first = left.zero? ? 0 : left.coefficient.abs.to_s.length
      second = right.zero? ? 0 : right.coefficient.abs.to_s.length
      scale = [left.scale, right.scale].max
      aligned_first, aligned_second = first + scale - left.scale, second + scale - right.scale
      groups = ->(digits) { [1, (digits + 3).div(4)].max }
      case operator
      when '*' then groups.call(first) * groups.call(second)
      when '/'
        shift = left.division_scale(right) + right.scale - left.scale
        groups.call(first + [shift, 0].max) * groups.call(second + [-shift, 0].max)
      when '%' then groups.call(aligned_first) * groups.call(aligned_second)
      else [groups.call(aligned_first), groups.call(aligned_second)].max
      end
    end

    # What a comparison of two members charges beyond its own unit: only decimals scale it.
    def decimal_work(operator, left, right)
      scalar_work(operator, left, right) if left.is_a?(Decimal) || right.is_a?(Decimal)
    end

    def scalar_work(operator, left, right)
      return if left.nil? || right.nil? || left.is_a?(EnumValue) || left.is_a?(UUID)
      if (left.is_a?(Decimal) || right.is_a?(Decimal)) && [left, right].all? { |value| value.is_a?(Decimal) || value.is_a?(Integer) }
        left, right = Decimal.parse(left), Decimal.parse(right)
        return if %w[/ %].include?(operator) && right.zero?
        units = ScalarWork.decimal_units(operator, left, right)
        charge_checked(units - 1) if units > 1
      elsif operator.start_with?('is ')
        # IS [NOT] DISTINCT FROM charges no varlen_compare (cost.md).
      elsif left.is_a?(Bpchar) && right.is_a?(Bpchar)
        # As the texts it compares, whose padding is stripped (bpchar.md §11).
        scalar_work(operator, left.stripped, right.stripped)
      elsif Resolution::COMPARISONS.include?(operator) && left.is_a?(String) && right.is_a?(String)
        length = [left.is_a?(Bytea) ? left.bytesize : left.length, right.is_a?(Bytea) ? right.bytesize : right.length].min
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
    def call(name, args, context: nil, arg_types: nil)
      if context && %w[greatest least nullif].include?(name)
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
      super(name, args, context: context, arg_types: arg_types)
    end
  end
  Functions.singleton_class.prepend(FoldComparisonWork)
end
