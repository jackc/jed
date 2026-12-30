# frozen_string_literal: true

module JedNative
  # Every expression node tests the meter where it starts (cost.md §6). The
  # evaluator leaves the test out for a column or a constant, since what ran just
  # before has made it. A subquery is the exception: its body runs under its own
  # ceiling, and adding what it cost can exhaust the statement. So a subquery
  # knows whether its row evaluates another node after it, and tests for it.
  module NestedCheckpoints
    NESTED_KINDS = %i[query_value initplan query_membership].freeze
    COMPARISONS = ['=', '<>', '!=', '<', '<=', '>', '>=', 'is distinct from', 'is not distinct from'].freeze

    private

    # Marks the subqueries of expressions evaluated one after another. `after` is
    # whether a node follows the last of them: true, false, or the value
    # (:null, :true, :false) for which one does.
    def mark_nested_checkpoints(expressions, after = false)
      expressions.each_with_index do |expression, index|
        mark_nested_checkpoint(expression, index + 1 < expressions.length || after)
      end
    end

    def mark_nested_checkpoint(node, after)
      return mark_nested_checkpoints(node, after) if node.is_a?(Array)
      return unless node.is_a?(Expression) && node.args && !node.args.empty? || nested_kind?(node)
      return node.extra = node.extra.merge(native_followed: after) if nested_kind?(node)
      case
      when node.kind == :case then mark_case(node.args, after == true)
      when node.kind == :binary && %w[and or].include?(node.value)
        mark_nested_checkpoint(node.args[0], after == true || (node.value == 'and' ? :not_false : :not_true))
        mark_nested_checkpoint(node.args[1], after == true)
      when node.kind == :call && node.value == 'coalesce'
        *earlier, last = node.args
        earlier.each { |argument| mark_nested_checkpoint(argument, after == true || :null) }
        mark_nested_checkpoint(last, after == true)
      else mark_nested_checkpoints(node.args, after == true || compares_operands?(node))
      end
    end

    # A comparison pays for its operands' sizes and tests the meter once it has both.
    def compares_operands?(node)
      %i[in row_query_compare].include?(node.kind) || node.kind == :binary && COMPARISONS.include?(node.value) || node.kind == :call && node.value == 'nullif'
    end

    def nested_kind?(node) = node.is_a?(Expression) && NESTED_KINDS.include?(node.kind) && node.extra.is_a?(Hash)

    # A CASE without ELSE evaluates nothing once its last condition fails.
    def mark_case((operand, branches, fallback), after)
      open = after || !(fallback.kind == :literal && fallback.value.nil?)
      mark_nested_checkpoint(operand, true) if operand
      branches.each_with_index do |(condition, result), index|
        mark_nested_checkpoint(condition, open || !operand.nil? || index + 1 < branches.length || :true)
        mark_nested_checkpoint(result, after)
      end
      mark_nested_checkpoint(fallback, after)
    end

    # A write evaluates each value it stores and each condition by itself.
    def mark_mutation_checkpoints(plan)
      merge = plan.merge
      clauses = merge ? merge[:clauses] : []
      single = [plan.on, plan.target&.filter, plan.conflict_filter, *plan.assignments.to_a.map(&:last)]
      clauses.each { |clause| single.push(clause[:condition], *clause[:assignments].to_a.map(&:last), *clause.dig(:insert, :provided)) }
      single.compact.each { |expression| mark_nested_checkpoint(expression, false) }
      plan
    end

    # The test of the node after a subquery that answered `value`.
    def nested_checkpoint(expression, value)
      return unless cost_limited?
      case expression.extra[:native_followed]
      when true then guard
      when :null then guard if value.nil?
      when :true then guard if value == true
      when :not_true then guard if value != true
      when :not_false then guard if value != false
      end
    end
  end
  Engine.include(NestedCheckpoints)
end
