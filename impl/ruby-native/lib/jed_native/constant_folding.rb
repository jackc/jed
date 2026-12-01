# frozen_string_literal: true

module JedNative
  # Plan-time constant folding (planner.md §3.7). A resolved expression's
  # admitted interior node whose every operand is already a constant of the
  # fold domain is evaluated once by the ordinary evaluator, under a fresh
  # 10000-unit meter that is not charged to the statement, and replaced by a
  # literal. A failing evaluation leaves the node as written. AND/OR then drop
  # a constant operand that cannot change the value.
  module ConstantFolding
    FOLD_COST_LIMIT = 10_000
    FOLD_SCALARS = %w[i16 i32 i64 decimal f32 f64 boolean text bytea uuid].freeze
    FOLD_ARITHMETIC = %w[+ - * / %].freeze
    FOLD_COMPARISONS = %w[= <> != < <= > >= is\ distinct\ from is\ not\ distinct\ from].freeze
    FOLD_UNARY = ['-', 'not', 'is null', 'is not null'].freeze
    FOLD_CALLS = %w[coalesce greatest least].freeze
    FOLD_STACK_SLICE = 32

    def fold_constants(expression)
      return expression unless expression.is_a?(Expression)
      fold_node(expression)
    end

    private

    # Long legal trees fold on fresh VM stacks, as compile does (DeepStack).
    def fold_node(expression)
      depth = @native_fold_depth || 0
      if depth >= FOLD_STACK_SLICE
        @native_fold_depth = 0
        return Fiber.new { fold_node(expression) }.resume
      end
      @native_fold_depth = depth + 1
      fold_tree(expression)
    ensure
      @native_fold_depth = depth
    end

    def fold_tree(expression)
      case expression.kind
      when :subquery, :exists, :literal, :column, :param, :outer
        return expression
      when :call
        # Aggregate and window inputs are evaluated by their own operators.
        return expression if expression.extra&.dig(:over) || Functions.aggregate?(expression.value)
      end
      return fold_json(expression) if expression.kind == :json_sql
      fold_children(expression)
      if fold_admitted?(expression) && fold_operands_constant?(expression)
        folded = fold_evaluate(expression)
        return folded if folded
      end
      fold_connective(expression)
    end

    def fold_children(expression)
      args = expression.args
      return unless args.is_a?(Array)
      if expression.kind == :case
        operand, branches, fallback = args
        args[0] = fold_node(operand) if operand.is_a?(Expression)
        if branches.is_a?(Array)
          branches.each_with_index do |branch, index|
            next unless branch.is_a?(Array)
            branches[index] = branch.map { |part| part.is_a?(Expression) ? fold_node(part) : part }
          end
        end
        args[2] = fold_node(fallback) if fallback.is_a?(Expression)
        return
      end
      args.each_with_index do |argument, index|
        args[index] = fold_node(argument) if argument.is_a?(Expression)
      end
    end

    # A SQL/JSON function's operands and DEFAULT behaviors live in its spec;
    # its args mirror the context, path and PASSING expressions.
    def fold_json(expression)
      spec = expression.extra
      return expression unless spec.is_a?(Hash)
      spec[:context] = fold_node(spec[:context]) if spec[:context].is_a?(Expression)
      spec[:path] = fold_node(spec[:path]) if spec[:path].is_a?(Expression)
      (spec[:passing] || []).each { |binding| binding[:expression] = fold_node(binding[:expression]) if binding[:expression].is_a?(Expression) }
      [spec[:on_empty], spec[:on_error]].each do |behavior|
        behavior[:expression] = fold_node(behavior[:expression]) if behavior.is_a?(Hash) && behavior[:expression].is_a?(Expression)
      end
      expression.args = [spec[:context], spec[:path]] + (spec[:passing] || []).map { |binding| binding[:expression] }
      expression
    end

    def fold_admitted?(expression)
      case expression.kind
      when :cast
        type = expression.type.to_s
        source = expression.args&.first&.type.to_s
        !type.end_with?(']') && !Types::RANGES.key?(type) && !@types.key?(type) && !source.end_with?(']')
      when :unary then FOLD_UNARY.include?(expression.value)
      when :binary
        FOLD_ARITHMETIC.include?(expression.value) || FOLD_COMPARISONS.include?(expression.value) ||
          expression.value == 'and' || expression.value == 'or'
      when :case, :array then true
      when :call then FOLD_CALLS.include?(expression.value)
      else false
      end
    end

    def fold_operands_constant?(expression)
      if expression.kind == :case
        operand, branches, fallback = expression.args
        return false if operand && !fold_constant?(operand)
        return false unless branches.all? { |condition, value| fold_constant?(condition) && fold_constant?(value) }
        return fold_constant?(fallback)
      end
      (expression.args || []).all? { |argument| fold_constant?(argument) }
    end

    # An independent subquery's value is a literal only to execution; it is
    # never a plan-time constant (planner.md §3.7).
    def fold_constant?(expression)
      expression.is_a?(Expression) && expression.kind == :literal && !expression.extra&.dig(:subquery_origin) &&
        fold_value?(expression.value, expression.type)
    end

    def fold_value?(value, type)
      return true if value.nil?
      type = type.to_s
      return value.is_a?(String) if type == 'unknown'
      return FOLD_SCALARS.include?(type) unless type.end_with?('[]')
      element = type[0...-2]
      FOLD_SCALARS.include?(element) && value.is_a?(Array) && value.none? { |item| item.is_a?(Array) }
    end

    def fold_evaluate(expression)
      saved = [@cost, @lifetime_cost, @max_cost, @lifetime_max_cost, @scalar_bytes, @cursor_session, @host_batch_source_charges]
      # The plan-time meter is private: no cursor session or host batch sees it.
      @cursor_session = @host_batch_source_charges = nil
      @cost = 0
      @lifetime_cost = 0
      @max_cost = FOLD_COST_LIMIT
      @lifetime_max_cost = 0
      value = evaluate(expression, nil)
      return nil unless fold_value?(value, expression.type)
      Expression.new(kind: :literal, type: expression.type, value: value, extra: { folded: true })
    rescue StandardError
      nil
    ensure
      @cost, @lifetime_cost, @max_cost, @lifetime_max_cost, @scalar_bytes, @cursor_session, @host_batch_source_charges = saved
    end

    # TRUE decides OR and FALSE decides AND. A deciding left operand replaces
    # the connective; a non-deciding left operand leaves the right one; a right
    # operand that is the identity leaves the left one.
    def fold_connective(expression)
      return expression unless expression.kind == :binary && (expression.value == 'and' || expression.value == 'or')
      decides = expression.value == 'or'
      left, right = expression.args
      if fold_boolean_constant?(left)
        if left.value == decides
          fold_refund_subqueries(right)
          return Expression.new(kind: :literal, type: 'boolean', value: decides, extra: { folded: true })
        end
        return right
      end
      return left if fold_boolean_constant?(right) && right.value != decides
      expression
    end

    # An independent subquery in a dropped operand would not have run (§3.7);
    # this core hoists it while resolving, so its charge is returned.
    def fold_refund_subqueries(expression)
      pending = [expression]
      until pending.empty?
        current = pending.pop
        case current
        when Array then pending.concat(current)
        when Expression
          if current.kind == :literal && (cost = current.extra&.dig(:subquery_cost)).to_i.positive?
            @cost -= cost
            @lifetime_cost -= cost
            current.extra[:subquery_cost] = 0
          end
          pending.concat(current.args) if current.args.is_a?(Array)
        end
      end
    end

    def fold_boolean_constant?(expression)
      expression.kind == :literal && !expression.extra&.dig(:subquery_origin) && (expression.value == true || expression.value == false)
    end
  end
  Engine.include(ConstantFolding)
end
