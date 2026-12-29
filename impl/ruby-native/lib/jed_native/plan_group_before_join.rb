# frozen_string_literal: true

module JedNative
  # Groups the one large input of a star join before the join, when the whole
  # plan is estimated cheaper (planner.md §4, "Costed grouping before
  # primary-key joins"). The alternative is an ordinary statement whose fact
  # table became a grouped derived table, planned like any other.
  module PlanGroupBeforeJoin
    PARTIAL_COUNT = '__jed_partial_count'
    PARTIAL_SUM = '__jed_partial_sum'
    MINIMUM_FACT_ROWS = 256

    # The amount and category columns the sums of one statement share.
    PartialSums = Struct.new(:amount, :category)

    def group_before_join(plan, statement)
      return plan unless group_before_join_candidate?(plan, statement)

      kind = partial_aggregate(plan.aggregates.first)
      return plan unless kind && plan.aggregates.all? { |aggregate| partial_aggregate(aggregate) == kind }

      fact = dominant_relation(plan)
      keys = fact && fact_join_keys(plan, statement, fact)
      return plan if keys.nil? || keys.empty?

      rewritten = grouped_fact_statement(plan, statement, fact, keys, kind)
      return plan unless rewritten

      alternative = plan_select(rewritten)
      return plan unless alternative.columns == plan.columns
      return plan unless estimate_select(alternative).root.cost < estimate_select(plan).root.cost

      alternative.group_before_join = true
      alternative
    end

    def group_before_join_candidate?(plan, statement)
      plan.aggregate && !statement.equal?(@requested_statement) && plan.relations.length.between?(2, 3) && plan.statement.equal?(statement) &&
        @engine.planning_outer.empty? && @engine.planning_ctes.empty? &&
        !statement[:group_by].to_a.empty? && !statement[:having] && !statement[:distinct] && !statement[:distinct_on] &&
        statement[:windows].to_a.empty? && plan.windows.empty? && !statement[:native_join_group] &&
        statement[:from].length == 1 && statement[:joins].length + 1 == plan.relations.length &&
        %i[limit offset].none? { |clause| statement[clause] && statement[clause][:kind] != :literal } &&
        !plan.aggregates.empty? && plan.relations.all? { |relation| relation.kind == :table && relation.source[:kind] == :table && !relation.source[:columns] }
    end

    # The built-in aggregate a partial result can stand for, or nil.
    def partial_aggregate(aggregate)
      return nil if aggregate.extra.is_a?(Hash) && aggregate.extra[:host_aggregate]
      return 'count' if aggregate.value == 'count' && aggregate.args.first&.kind == :star

      'sum' if aggregate.value == 'sum' && aggregate.type == 'decimal' && integer_type?(aggregate.args.first.type)
    end

    # The relation with strictly the most rows, if it has enough to matter.
    def dominant_relation(plan)
      counts = plan.relations.map { |relation| base_table(relation).rows }
      largest = counts.max
      counts.index(largest) if largest >= MINIMUM_FACT_ROWS && counts.count(largest) == 1
    end

    # The fact column each dimension's whole primary key is joined to, in
    # join order. nil when the FROM or WHERE clause has another form.
    def fact_join_keys(plan, statement, fact)
      relation = plan.relations[fact]
      return nil unless statement[:where].nil? || fact_filter?(statement[:where], relation)

      seen = []
      statement[:joins].map do |join|
        on = join[:on]
        return nil unless join_kind(join[:kind]) == :inner && !join[:using] && !join[:natural] && equality?(on)

        key, other = on[:left], on[:right]
        key, other = other, key if other[:table] == relation.label
        return nil unless qualified?(key) && qualified?(other) && key[:table] == relation.label && other[:table] != relation.label

        position = plan.relations.index { |candidate| candidate.label == other[:table] }
        return nil if position.nil? || seen.any? { |prior, name| prior == position || name == key[:name] }

        seen << [position, key[:name]]
        dimension = base_table(plan.relations[position])
        column = stored_integer_column(relation, key[:name])
        primary = dimension.primary_key
        return nil unless column && primary.length == 1 && dimension.columns[primary.first][:name] == other[:name]
        return nil unless dimension.column_type(primary.first) == column[:type]

        key
      end
    end

    def fact_filter?(where, relation)
      equality?(where) && qualified?(where[:left]) && where[:left][:table] == relation.label &&
        integer_literal?(where[:right]) && !stored_integer_column(relation, where[:left][:name]).nil?
    end

    def equality?(node) = node.is_a?(Hash) && node[:kind] == :binary && node[:op] == '='
    def qualified?(node) = node[:kind] == :column && !node[:table].nil?
    def integer_literal?(node) = node[:kind] == :literal && node[:value].is_a?(Integer)

    # A virtual column expands to an expression that may raise.
    def stored_integer_column(relation, name)
      column = relation.stored[:columns].find { |candidate| candidate[:name] == name }
      column if column && !column[:virtual] && integer_type?(column[:type])
    end

    def grouped_fact_statement(plan, statement, fact, keys, kind)
      relation = plan.relations[fact]
      sums = PartialSums.new
      items = statement[:columns].map do |item|
        node = item[:expr]
        next item if qualified?(node) && node[:table] != relation.label
        return nil unless item[:alias]
        next item.merge(expr: rewritten_sum(node, relation, sums) || (return nil)) if kind == 'sum'
        return nil unless plain_aggregate?(node, 'count') && node[:args].first[:kind] == :star

        item
      end
      name, partial = kind == 'sum' ? [PARTIAL_SUM, partial_sum(relation, sums)] : [PARTIAL_COUNT, count_call]
      return nil if partial.nil? || kind == 'count' && items.count { |item| item[:expr][:kind] == :call } != 1

      keys += [fact_column(relation, sums.category)] if sums.category && keys.none? { |key| key[:name] == sums.category }
      return nil if keys.length > 2 || relation.stored[:columns].any? { |column| column[:name] == name }
      return nil unless dimension_order?(statement, relation)

      grouped = grouped_dimensions(plan, statement, fact)
      return nil unless grouped

      inner = { kind: :select, from: [relation.source], joins: [], group_by: keys, order_by: [], windows: {}, distinct: false, where: statement[:where],
                columns: keys.map { |key| { expr: key } } + [{ expr: partial, alias: name, alias_explicit: true }] }.compact
      outer = replace_fact(statement.merge(columns: items).reject { |key, _| key == :where }, fact,
                           { kind: :subquery, query: inner, alias: relation.label, alias_explicit: true })
      return outer if kind == 'sum'

      final_count(outer, relation, grouped.length == plan.relations.length)
    end

    # Partial counts over every dimension key are final; others are summed.
    def final_count(outer, relation, final)
      value = fact_column(relation, PARTIAL_COUNT)
      value = { kind: :cast, expr: sum_call(value), type: 'i64', type_mod: nil, cast_syntax: true, type_text: 'bigint' } unless final
      columns = outer[:columns].map { |item| item[:expr][:kind] == :call ? item.merge(expr: value) : item }
      outer.merge(columns: columns, group_by: final ? [] : outer[:group_by])
    end

    def replace_fact(statement, fact, derived)
      return statement.merge(from: [derived]) if fact.zero?

      joins = statement[:joins].dup
      joins[fact - 1] = joins[fact - 1].merge(relation: derived)
      statement.merge(joins: joins)
    end

    def fact_column(relation, name) = { kind: :column, name: name, table: relation.label, quoted: true, table_quoted: true }
    def sum_call(argument) = { kind: :call, name: 'sum', args: [argument], distinct: false }
    def count_call = { kind: :call, name: 'count', args: [{ kind: :star }], distinct: false }
    def partial_sum(relation, sums) = sums.amount && sum_call(fact_column(relation, sums.amount))

    def plain_aggregate?(node, name)
      node[:kind] == :call && node[:name] == name && node[:args].length == 1 && !node[:distinct] &&
        %i[filter over within_group variadic].none? { |clause| node[clause] } && node[:order_by].to_a.empty?
    end

    # ORDER BY an output alias, an ordinal or a dimension column.
    def dimension_order?(statement, relation)
      statement[:order_by].to_a.all? do |item|
        node = item[:expr]
        next true if integer_literal?(node)
        next false unless node[:kind] == :column && node[:table] != relation.label

        node[:table] || statement[:columns].any? { |output| output[:alias] == node[:name] }
      end
    end

    # The relations whose primary key the GROUP BY holds, counting the fact.
    # nil unless every key is a plain dimension column.
    def grouped_dimensions(plan, statement, fact)
      grouped = [fact]
      statement[:group_by].each do |node|
        return nil unless qualified?(node) && node[:table] != plan.relations[fact].label

        plan.relations.each_with_index do |relation, index|
          table = base_table(relation)
          grouped |= [index] if node[:table] == relation.label && table.columns[table.primary_key.first][:name] == node[:name]
        end
      end
      grouped
    end

    # SUM(amount) or SUM(CASE WHEN category = n THEN amount ELSE 0 END), with
    # an optional bigint cast, over the partial sums instead of the amounts.
    def rewritten_sum(node, relation, sums)
      if node[:kind] == :cast
        return nil unless node[:type] == 'i64' && node[:type_mod].nil?

        inner = rewritten_sum_call(node[:expr], relation, sums)
        return inner && node.merge(expr: inner)
      end
      rewritten_sum_call(node, relation, sums)
    end

    def rewritten_sum_call(node, relation, sums)
      return nil unless plain_aggregate?(node, 'sum')

      argument = node[:args].first
      amount = argument
      if argument[:kind] == :case
        test, amount = argument[:branches].first
        other = argument[:else]
        return nil unless argument[:operand].nil? && argument[:branches].length == 1
        return nil unless other.nil? || other[:kind] == :literal && [nil, 0].include?(other[:value])
        return nil unless equality?(test) && integer_literal?(test[:right])
        return nil unless shared_column?(test[:left], relation, sums, :category)
      end
      return nil unless shared_column?(amount, relation, sums, :amount)

      partial = fact_column(relation, PARTIAL_SUM)
      sum_call(argument.equal?(amount) ? partial : argument.merge(branches: [[test, partial]]))
    end

    # Every sum reads the same amount, a bigint, and tests the same category.
    def shared_column?(node, relation, sums, role)
      return false unless node[:kind] == :column && [nil, relation.label].include?(node[:table])
      return false unless sums[role].nil? || sums[role] == node[:name]

      column = stored_integer_column(relation, node[:name])
      return false if column.nil? || role == :amount && column[:type] != 'i64'

      sums[role] = node[:name]
      true
    end
  end
end
