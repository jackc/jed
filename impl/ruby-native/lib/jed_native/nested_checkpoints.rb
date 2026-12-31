# frozen_string_literal: true

module JedNative
  # Every expression node tests the meter where it starts (cost.md §6). The
  # evaluator leaves the test out for a column or a constant, since what ran just
  # before has made it. Two nodes are exceptions. The body of a subquery runs under
  # its own ceiling, and adding what it cost can exhaust the statement. A character
  # count pays for the text it has read. So each knows whether its row evaluates
  # another node after it, and tests for it.
  module NestedCheckpoints
    NESTED_KINDS = %i[query_value initplan query_membership].freeze
    COMPARISONS = ['=', '<>', '!=', '<', '<=', '>', '>=', 'is distinct from', 'is not distinct from'].freeze

    private

    # Marks the subqueries and character counts of expressions evaluated one after another.
    def mark_nested_checkpoints(expressions)
      expressions.each_with_index { |expression, index| mark_nested_checkpoint(expression, index + 1 < expressions.length) }
    end

    # `after` is whether a node follows the expression: true, false, or the value
    # for which one does (:null, :not_true, :not_false). A statement may
    # nest to the parser's limit, so this keeps its own stack.
    def mark_nested_checkpoint(expression, after)
      pending = [[expression, after]]
      until pending.empty?
        node, after = pending.pop
        if node.is_a?(Array) then push_operands(pending, node, after)
        elsif nested_kind?(node) then node.extra = node.extra.merge(native_followed: after)
        elsif node.is_a?(Expression) && node.args && !node.args.empty?
          node.form = :evaluate_followed_length if after == true && character_count?(node)
          push_node_operands(pending, node, after == true)
        end
      end
    end

    def push_operands(pending, operands, after)
      operands.each_with_index { |operand, index| pending << [operand, index + 1 < operands.length || after] }
    end

    def push_node_operands(pending, node, after)
      if node.kind == :case then push_case_operands(pending, node.args, after)
      elsif node.kind == :binary && %w[and or].include?(node.value)
        pending << [node.args[0], after || (node.value == 'and' ? :not_false : :not_true)] << [node.args[1], after]
      elsif node.kind == :call && node.value == 'coalesce'
        *earlier, last = node.args
        earlier.each { |argument| pending << [argument, after || :null] }
        pending << [last, after]
      else push_operands(pending, node.args, after || compares_operands?(node))
      end
    end

    # Whether a condition holds or not, a result is evaluated after it: without an ELSE, NULL.
    def push_case_operands(pending, (operand, branches, fallback), after)
      pending << [operand, true] if operand
      branches.each { |condition, result| pending << [condition, true] << [result, after] }
      pending << [fallback, after]
    end

    # A comparison pays for its operands' sizes and tests the meter once it has both.
    def compares_operands?(node)
      %i[in row_query_compare].include?(node.kind) || node.kind == :binary && COMPARISONS.include?(node.value) || node.kind == :call && node.value == 'nullif'
    end

    def character_count?(node)
      node.kind == :call && ScalarWork::CHARACTER_COUNTS.include?(node.value) && !node.extra&.dig(:over) && !node.deep_evaluation? && !node.frozen?
    end

    def nested_kind?(node) = node.is_a?(Expression) && NESTED_KINDS.include?(node.kind) && node.extra.is_a?(Hash)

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
      when :not_true then guard if value != true
      when :not_false then guard if value != false
      end
    end
  end
  Engine.include(NestedCheckpoints)
end
