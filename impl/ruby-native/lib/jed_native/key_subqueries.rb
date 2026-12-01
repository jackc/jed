# frozen_string_literal: true

module JedNative
  # cost.md "Subqueries": two written copies of an uncorrelated subquery fold
  # twice, unless the second resolves to the first by structural match. A
  # select-list, HAVING or ORDER BY expression matching a GROUP BY key reads the
  # group value (aggregates.md §15), and an ORDER BY key matching a DISTINCT ON
  # key is that key. Such a subtree is made the key's own node, so the subquery
  # it holds is hoisted once.
  module KeySubqueries
    SUBQUERY_KINDS = %i[subquery exists array_query].freeze

    def select(statement)
      share_key_subqueries(statement) if statement.is_a?(Hash) && statement[:kind] == :select
      super
    end

    private

    def share_key_subqueries(statement)
      groups = (statement[:group_by] || []).flat_map { |key| key_subquery_terms(key) }.select { |key| key_subquery?(key) }
      unless groups.empty?
        (statement[:columns] || []).each { |item| item[:expr] = share_key_subtree(item[:expr], groups) if item.is_a?(Hash) && item[:expr] }
        statement[:having] = share_key_subtree(statement[:having], groups) if statement[:having]
        (statement[:order_by] || []).each { |order| order[:expr] = share_key_subtree(order[:expr], groups) if order.is_a?(Hash) && order[:expr] }
      end
      distinct = (statement[:distinct_on] || []).select { |key| key_subquery?(key) }
      return if distinct.empty?
      (statement[:order_by] || []).each { |order| order[:expr] = share_key_subtree(order[:expr], distinct) if order.is_a?(Hash) && order[:expr] }
    end

    # A grouping set or ROLLUP/CUBE contributes its member keys.
    def key_subquery_terms(key)
      return [] unless key.is_a?(Hash)
      return [key] unless %i[grouping_sets rollup cube].include?(key[:kind])
      (key[:sets] || []).flatten.select { |item| item.is_a?(Hash) }
    end

    def key_subquery?(node)
      case node
      when Hash then SUBQUERY_KINDS.include?(node[:kind]) || node.each_value.any? { |child| key_subquery?(child) }
      when Array then node.any? { |child| key_subquery?(child) }
      else false
      end
    end

    def share_key_subtree(node, keys)
      case node
      when Hash
        return node if SUBQUERY_KINDS.include?(node[:kind]) && keys.none? { |key| key.equal?(node) || key == node }
        match = keys.find { |key| key == node }
        return match if match
        return node if node[:query]
        node.each { |name, child| node[name] = share_key_subtree(child, keys) if child.is_a?(Hash) || child.is_a?(Array) }
        node
      when Array
        node.each_index { |index| node[index] = share_key_subtree(node[index], keys) }
        node
      else node
      end
    end
  end
  Engine.prepend(KeySubqueries)
end
