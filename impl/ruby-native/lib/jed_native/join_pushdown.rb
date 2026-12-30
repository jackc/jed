# frozen_string_literal: true

module JedNative
  # Preserve authored predicates for access planning, while evaluating their
  # non-trapping, relation-local conjuncts as rows enter the join.
  module JoinPushdown
    private

    def pushdown_safe?(expression)
      args = expression.args || []
      case expression.kind
      when :column, :literal, :param then true
      when :cast
        FunctionCatalog::SAFE_CASTS.include?([args.first.type, expression.type]) && pushdown_safe?(args.first)
      when :host_cast, :host_call
        expression.value.traps == false && expression.value.volatility != :volatile && args.all? { |arg| pushdown_safe?(arg) }
      when :call
        if %w[substr substring].include?(expression.value)
          length = plan_constant(args.last) if args.size == 3
          return (length.nil? || length.is_a?(Integer) && length >= 0) && args.all? { |arg| pushdown_safe?(arg) }
        end
        signatures = FunctionCatalog::SAFE_FUNCTIONS[expression.value] || []
        signatures.any? { |families| families.length == args.length && families.zip(args).all? { |family, arg| family == arg.type || family == Functions.family(arg.type) || family == 'anyrange' && Types::RANGES.key?(arg.type) } } && args.all? { |arg| pushdown_safe?(arg) }
      when :unary
        %w[not is\ null is\ not\ null].include?(expression.value) && args.all? { |arg| pushdown_safe?(arg) }
      when :binary
        if %w[like ilike not\ like not\ ilike].include?(expression.value)
          pattern = plan_constant(args.last)
          return false unless pattern.nil? || pattern.is_a?(String)
          return false if pattern && (pattern[/\\+\z/] || '').length.odd?
        elsif %w[/ %].include?(expression.value)
          return false unless pushdown_integer_divisor?(expression)
        elsif !%w[and or = != <> < <= > >= is\ distinct\ from is\ not\ distinct\ from].include?(expression.value)
          return false
        end
        if %w[< <= > >=].include?(expression.value)
          label = expression.instance_variable_get(:@native_collation)
          return false if label && label.name != 'C'
        end
        args.all? { |arg| pushdown_safe?(arg) }
      when :regex_function
        expression.value == 'regexp_like' && args.all? { |arg| pushdown_safe?(arg) } && pushdown_regex_pattern?(expression)
      when :regex_operator
        pushdown_safe?(args.first) && pushdown_regex_pattern?(expression)
      else false
      end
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
