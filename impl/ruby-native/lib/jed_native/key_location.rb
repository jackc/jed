# frozen_string_literal: true

module JedNative
  # Where a statement sorts or groups by a type that has no operator for it (error-fields.md §10.2).
  class KeyLocation < StatementWalk
    ORDERING_HINT = 'Use an explicit ordering operator or modify the query.'

    # Answers the position of the key and whether the operator it lacks is one that orders.
    def find
      catch(:found) do
        visit(@statement, [])
        nil
      end
    end

    private

    def enter_query(node, scope)
      case node[:kind]
      when :select then select_keys(node, scope)
      when :values then ordered_keys(node[:order_by], scope.map { |column| { expr: { kind: :column, name: column[:name] } } }, scope)
      when :set_operation, :setop then set_columns(node)
      end
    end

    def select_keys(node, scope)
      items = node[:columns] || []
      grouped_keys(node[:group_by] || []).each { |key| check(written_key(key, items), scope, key, false) }
      items.each { |item| check(item[:expr], scope, item[:expr], false) } if node[:distinct] && !node[:distinct_on]
      ordered_keys(node[:order_by], items, scope)
      (node[:distinct_on] || []).each { |key| check(written_key(key, items), scope, key, false) }
      windows(node, scope)
    end

    def ordered_keys(orders, items, scope)
      (orders || []).each { |order| check(written_key(order[:expr], items), scope, order[:expr], true) }
    end

    # The keys of GROUP BY, with those in its rows and its grouping sets.
    def grouped_keys(terms)
      terms.flatten.flat_map do |term|
        next grouped_keys(term[:sets]) if term[:sets]

        SourcePosition.unenclosed_row?(term) ? grouped_keys(term[:args]) : [term]
      end
    end

    # The select item that an ordinal or an output name stands for.
    def written_key(key, items)
      return items[key[:value] - 1]&.dig(:expr) if key[:kind] == :literal && key[:value].is_a?(Integer) && key[:value].positive?
      return key unless key[:kind] == :column && !key[:table]
      items.find { |item| (item[:alias] || @engine.expression_name(item[:expr])) == key[:name] }&.dig(:expr) || key
    end

    def windows(node, scope)
      case node
      when Array then node.each { |child| windows(child, scope) }
      when Hash
        return if %i[subquery exists array_query].include?(node[:kind])
        if node.key?(:partition_by)
          (node[:partition_by] || []).each { |key| check(key, scope, key, false) }
          (node[:order_by] || []).each { |order| check(order[:expr], scope, order[:expr], true) }
        end
        node.each { |name, child| windows(child, scope) if (child.is_a?(Hash) || child.is_a?(Array)) && !%i[from joins with].include?(name) }
      end
    end

    def set_columns(node)
      return if node[:op].to_s == 'union' && node[:all]
      quietly([]) { @binder.statement_columns(node[:left]) }.each_with_index do |column, index|
        next if comparable?(column[:type])
        written = @engine.output_expression(node[:left], index)
        throw :found, [written && @engine.expression_location(written, []), false]
      end
    end

    def check(key, scope, written, ordering)
      return unless key
      types = if key[:kind] == :star
                scope.select { |column| !key[:table] || column[:table] == key[:table] }.map { |column| column[:type] }
              else
                [quietly('unknown') { @binder.expression_type(key[:kind] == :field_star ? key[:expr] : key, scope) }]
              end
      return if types.all? { |type| comparable?(type) }
      throw :found, [@engine.expression_location(written, scope), ordering]
    end

    def comparable?(type)
      @engine.ensure_comparable_type(type)
      true
    rescue Error
      false
    end
  end
end
