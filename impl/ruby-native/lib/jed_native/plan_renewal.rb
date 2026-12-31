# frozen_string_literal: true

module JedNative
  # A write replaces the version of its table that kept plans read. The planner sees of a table only its
  # definition and the numbers below, so a plan of base tables stays the one it would choose while they
  # are the same, as they mostly are after an UPDATE of a few rows. Until its statement runs again such a
  # plan rests: it refers to its tables by name, since the older version would keep its rows alive.
  module PlanRenewal
    RestedTable = Struct.new(:definition, :rows, :height, :nodes, :statistics, :indexes) do
      def ==(other) = definition.zip(other.definition).all? { |own, its| own.equal?(its) || own == its } && to_a.drop(1) == other.to_a.drop(1)
    end
    DEFINITION = %i[columns name local_name constraints database temporary shadowed_main collation_skew].freeze
    INDEX_FACTS = %i[types columns collations orders node_count height].freeze

    # nil for a table with an index whose choice reads more than these.
    def planning_facts(table)
      return unless table[:native_auxiliary_indexes].to_h.empty? && table[:columns].frozen?
      primary = table[:native_primary_metadata]
      indexes = table[:native_secondary_metadata].to_h.transform_values do |index|
        return if index[:predicate] || index[:expressions].any? { |key| key.kind != :column }
        [!!index[:definition][:unique], *index.values_at(*INDEX_FACTS)]
      end
      RestedTable.new(table.values_at(*DEFINITION), table[:rows].length, primary && primary[:height], primary && primary[:node_count], table[:storage_statistics], indexes)
    end

    # Puts the plans of a statement to rest over a table that was replaced. False when one of them has to be
    # made again.
    def rest_plans(cached, name)
      table = cached.tables[name]
      return true if table.is_a?(RestedTable)
      return false unless cached.reads && (facts = planning_facts(table)) && cached.plans.all? { |custom| renewable?(custom) }
      cached.plans.map! do |custom|
        plan = custom.plan.unread
        plan.relations.each { |relation| relation.stored = name if relation.stored.equal?(table) }
        PlanExecution::CustomPlan.new(custom.planner.rested, plan, [])
      end
      cached.tables[name] = facts
      true
    end

    # Gives rested plans the current version of their tables. False when that calls for another plan.
    def wake_plans(cached)
      rested = cached.tables.select { |_, table| table.is_a?(RestedTable) }
      return true if rested.empty?
      return false unless rested.all? { |name, facts| (table = @tables[name]) && (now = planning_facts(table)) && facts == now }
      cached.plans.each do |custom|
        custom.planner.serve(self)
        custom.plan.relations.each { |relation| relation.stored = @tables.fetch(relation.stored) if relation.stored.is_a?(String) }
      end
      rested.each_key { |name| cached.tables[name] = @tables[name] }
      true
    end

    private

    def renewable?(custom)
      plan = custom.plan
      plan.is_a?(QueryPlan::SelectPlan) && !plan.statement[:plan_request] && plan.relations.all?(&:base?) &&
        plan.physical.existence.empty? && plan.group_before_join.nil? && custom.planner.tables_unread? && !nested_query?(plan.statement)
    end

    def nested_query?(statement)
      pending = [statement]
      while (node = pending.pop)
        return true if node.is_a?(Hash) && !node.equal?(statement) && CursorExecution::CURSOR_KINDS.include?(node[:kind])
        (node.is_a?(Hash) ? node.each_value : node.each).each { |value| pending << value if value.is_a?(Hash) || value.is_a?(Array) }
      end
      false
    end
  end
  Engine.include(PlanRenewal)
end
