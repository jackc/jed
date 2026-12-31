# frozen_string_literal: true

module JedNative
  # The safe-conjunct gate (planner.md §3.5): what may run on rows the written
  # query would not have tested it on, because it cannot raise an error there.
  module JoinPushdown
    COMPARISONS = %w[= != <> < <= > >=].freeze
    ORDERINGS = %w[< <= > >=].freeze
    LIKES = ['like', 'ilike', 'not like', 'not ilike'].freeze
    # Wrappers that add a label or a numeric reading, or convert a call's
    # argument to its parameter's type, and cannot fail.
    TRANSPARENT = %i[collate numeric_context host_conversion].freeze

    private

    def pushdown_safe?(expression)
      args = expression.args || []
      case expression.kind
      when :unary
        case expression.value
        when 'not' then pushdown_safe?(args.first)
        when 'is null', 'is not null' then non_trapping?(args.first)
        else false
        end
      when :binary
        case expression.value
        when 'and', 'or' then args.all? { |arg| pushdown_safe?(arg) }
        when 'is distinct from', 'is not distinct from' then args.all? { |arg| non_trapping?(arg) }
        when *COMPARISONS then !collated_ordering?(expression) && args.all? { |arg| non_trapping?(arg) }
        when *LIKES then non_trapping?(args.first) && planning_answer(:like_pattern_proven?, args.last)
        else non_trapping?(expression)
        end
      when :regex_operator
        non_trapping?(args.first) && planning_answer(:pushdown_regex_pattern?, expression)
      else non_trapping?(expression)
      end
    end

    # A value expression that raises no error for any row.
    def non_trapping?(expression)
      args = expression.args || []
      case expression.kind
      when :column, :literal, :param then return true
      when :outer then return sibling_column?(expression)
      when *TRANSPARENT then nil
      when :cast then return false unless non_trapping_cast?(expression)
      when :host_cast, :host_call
        return false unless expression.value.traps == false && expression.value.volatility != :volatile
      when :call then return false unless non_trapping_call?(expression)
      when :binary
        return false unless %w[/ %].include?(expression.value) && planning_answer(:pushdown_integer_divisor?, expression)
      when :regex_function
        return false unless expression.value == 'regexp_like' && planning_answer(:pushdown_regex_pattern?, expression)
      else return false
      end
      args.all? { |arg| non_trapping?(arg) }
    end

    # Rounding to a numeric(p,s) can overflow, and a conversion to a float that the statement does not
    # write is not classified. Neither reading the padding of a char(n) nor the output of a host type
    # can fail.
    def non_trapping_cast?(expression)
      return false if expression.type == 'decimal' && expression.extra.is_a?(Hash) && expression.extra[:type_mod]
      source, target = expression.args.first.type, expression.type
      # A char(n) of another type is one of its text, but the written cast is what is classified.
      rendered = expression.args.first if target == 'bpchar'
      source = rendered.args.first.type if rendered&.kind == :cast && rendered.extra.nil?
      return false if %w[f32 f64].include?(target) && expression.extra.nil?
      return true if target == 'text' && host_scalar_type?(source) || source == 'bpchar' && target == 'bpchar' && expression.extra.nil?
      FunctionCatalog::SAFE_CASTS.include?([source, target])
    end

    # The bounds of a range share their names with the case functions, but no
    # range function is classified.
    def non_trapping_call?(expression)
      args = expression.args
      if %w[substr substring].include?(expression.value)
        return args.size < 3 || planning_answer(:substring_length_proven?, args.last)
      end
      FunctionCatalog::SAFE_FUNCTIONS.include?(expression.value) && args.none? { |arg| Types::RANGES.key?(arg.type) }
    end

    # Whether equal rows can answer differently (planner.md §3.2), as when the
    # padding of a char(n) or the scale of a decimal is read.
    def equality_lossy?(expression)
      expression_nodes(expression).any? do |node|
        case node.kind
        when :cast
          pair = [node.args.first.type, node.type]
          pair == %w[bpchar bpchar] || FunctionCatalog::EQUALITY_LOSSY_CASTS.include?(pair)
        when :call then FunctionCatalog::EQUALITY_LOSSY_FUNCTIONS.include?(node.value)
        when :host_call, :host_cast then !node.value.preserves_equality
        end
      end
    end

    def collated_ordering?(expression)
      label = expression.instance_variable_get(:@native_collation)
      ORDERINGS.include?(expression.value) && label && label.name != 'C'
    end

    def substring_length_proven?(operand)
      length = plan_constant(operand)
      length.nil? || length.is_a?(Integer) && length >= 0
    end

    # A pattern that ends in an unpaired escape raises 22025.
    def like_pattern_proven?(operand)
      pattern = plan_constant(operand)
      pattern.nil? || pattern.is_a?(String) && (pattern[/\\+\z/] || '').length.even?
    end

    PUSHDOWN_INTEGER_TYPES = %w[i16 i32 i64].freeze

    # planner.md §3.5: integer / and % trap only on a zero divisor (22012) and
    # on MIN / -1 (22003); a plan-time divisor that is NULL or an integer
    # outside {0, -1} proves neither can happen.
    def pushdown_integer_divisor?(expression)
      return false unless PUSHDOWN_INTEGER_TYPES.include?(expression.type) &&
        expression.args.all? { |arg| PUSHDOWN_INTEGER_TYPES.include?(arg.type) }
      divisor = plan_constant(expression.args[1])
      divisor.nil? || (divisor.is_a?(Integer) && divisor != 0 && divisor != -1)
    end

    # planner.md §3.5: a regex match traps only when its pattern fails to
    # compile. A constant pattern compiled at resolve; a case-sensitive
    # plan-time pattern compiles now (unmetered); a NULL one never runs. A
    # case-insensitive parameter pattern is never proven (its fold reads the
    # Environment's casing table).
    def pushdown_regex_pattern?(expression)
      return true if expression.extra[:program]
      operand = expression.args[1]
      if expression.extra[:similar] && operand.kind == :call && operand.value == 'similar_to_escape'
        pattern, escape = operand.args.map { |arg| plan_constant(arg) }
        return false if pattern == :unknown || escape == :unknown
        return true if pattern.nil?
        Similar.compile(Similar.translate(pattern, escape))
        return true
      end
      pattern = plan_constant(operand)
      flags = expression.kind == :regex_function && expression.args[2] ? plan_constant(expression.args[2]) : expression.extra[:flags] || ''
      return true if pattern.nil? || flags.nil?
      return false unless pattern.is_a?(String) && flags == ''
      expression.extra[:similar] ? Similar.compile(pattern) : RegexProgram.new(pattern)
      true
    rescue Error
      false
    end

  end

  Engine.prepend(JoinPushdown)
end
