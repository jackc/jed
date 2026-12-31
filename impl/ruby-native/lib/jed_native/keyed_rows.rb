# frozen_string_literal: true

module JedNative
  # A SELECT whose plan can find only one row: a table read by its whole key or a unique index, and any
  # others joined by theirs. Once such a statement has run (CachedPlans#admitted), a cursor runs its plan
  # here, on a copy of the engine that shares the catalogs and has no Fiber. It pays what the general lanes pay,
  # in their order.
  module KeyedReads
    # One table read by key. `source` is a parameter's or a slot's number or the key itself, as `kind`
    # says. A key of another type or of several columns is a `:tuple` and that of an index `:unique`, both
    # encoded from the access, which is the `source`; only a lone integer has an `index` of its own.
    # `filter` is what the read tests, over the table's own columns, and `tests` the conditions of
    # its join, over the joined row. A test that only repeats the key is `true`: it holds, at the price of
    # its one operator. `sized` are the columns whose values may hold bytes beside their slots.
    Lookup = Struct.new(:stored, :index, :kind, :source, :minimum, :maximum, :pages, :columns, :sized, :offset, :filter, :tests, :outer, keyword_init: true)
    # `stages` answers keyed_stage with a cost ceiling and without.
    KeyedRead = Struct.new(:lookups, :width, :residual, :slots, :sort, :stages)

    # Whether a kept plan of the statement may read by key.
    def keyed_statement?(statement)
      ast = @native_domain_routes&.[](statement)&.first
      kept = ast && @native_execution_plans&.[](ast)
      kept&.admitted && (kept.rested || kept.plans.any? { |custom| keyed_program(custom.plan, ast) })
    end

    # The read a kept plan of this statement makes, with the statement's names, types and parameters.
    def keyed_read(statement, params)
      return unless @outer.empty? && @ctes.empty?
      return unless keyed_statement?(statement)
      ast, binding, metadata = cursor_metadata(statement)
      return unless binding.reusable_bound_values?(params)
      bound = binding.admit(params)
      kept = current_plans(ast, binding.types) if @native_execution_plans.key?(ast)
      custom = kept&.serving(bound)
      return unless custom && keyed_program(custom.plan, ast)
      return if @max_query_memory_bytes.positive? && !KeyedFootprint.known?(self, custom.plan)
      authorize_node(ast, {}, true, []) unless unrestricted_capabilities?
      [custom.plan, metadata, binding.types, bound]
    end

    # How a plan is run here, or false when it may find more rows or needs more of the engine.
    def keyed_program(plan, statement)
      return false unless plan.is_a?(QueryPlan::SelectPlan)
      plan.keyed = keyed_lookups(plan, statement) || false if plan.keyed.nil?
      plan.keyed
    end

    def keyed_values(plan, params)
      cost_exhausted if @lifetime_max_cost.positive? && @session_cost.total >= @lifetime_max_cost
      read = plan.keyed
      row = nil
      held = KeyedFootprint.new(self, plan, @query_memory) if @query_memory
      if cost_limited? && read.lookups.length == 1 && (held || read.residual != true) && keyed_stage(plan).is_a?(Array)
        attempt = meter_mark
        begin
          return keyed_columns(plan, params, held)
        rescue Error => error
          raise if FoldLane::ENDING_STATES.include?(error.sqlstate)
          meter_rewind(attempt)
          held&.hold_row
        end
      end
      read.lookups.each do |lookup|
        found = keyed_row(lookup, row, params)
        if row.nil?
          return unless found
          held&.driver(lookup, found)
          row = read.lookups.length == 1 ? found : place_row(Array.new(read.width), lookup.offset, found, lookup.columns)
          next
        end
        held&.found(lookup, found) if found
        joined = keyed_match(lookup, row, found) if found
        return unless joined || lookup.outer
        held&.joined(lookup, !joined.nil?)
        row = joined || row
      end
      return unless read.residual.nil? || keyed_test(read.residual, row)
      held&.tested
      keyed_output(plan, row, params, held)
    end

    # How the general lanes hold the row of a block over one table: not at all where they stream it, as
    # its result, in a sort, as a row, or as the values of the columns they gather, which they name.
    def keyed_stage(plan)
      stages = plan.keyed.stages
      stages.fetch(cost_limited?) do |limited|
        stages[limited] = if streaming_block?(plan) then (:result if collects_output?(plan))
                          elsif plan.sorted? then :sort
                          elsif projects_columns?(plan) then plan.projections.map { |expression| uncollated(expression).value }.uniq
                          else :row
                          end
      end
    end

    # The result row of what the read found.
    def keyed_output(plan, row, params, held)
      read = plan.keyed
      if read.sort
        charge_order_work(1, order_units(plan.physical.top_k))
        facts = block_facts(plan)
        charge_sort_keys(sort_keys(plan, facts, row), facts.labels)
      end
      held&.gathered(row)
      charge_checked
      if read.slots
        values = row.instance_of?(Array) ? row.values_at(*read.slots) : read.slots.map { |slot| row[slot] }
        held&.projected(values)
        return values
      end
      @plan_run = new_plan_run(plan, nil)
      block_code(plan).projection.call(self, row, params).tap { |values| held&.projected(values) }
    end

    private

    # A projection of columns under a ceiling, which settles its scan once the row is tested (cost.md §6.1).
    # So a row that WHERE rejects may end the statement on the ceiling.
    def keyed_columns(plan, params, held)
      read = plan.keyed
      lookup = read.lookups.first
      key = keyed_key(lookup, nil, params) or return
      row = keyed_point(lookup, key)
      return debit(lookup.pages) && nil unless row
      guard
      kept = [lookup.filter, read.residual].all? { |test| test.nil? || keyed_test(test, row) }
      debit(lookup.pages + primary_scan_units(lookup.stored, [row], lookup.columns).sum + CostSchedule::STORAGE_ROW_READ)
      return unless kept
      held&.driver(lookup, row)
      keyed_output(plan, row, params, held)
    end

    # The key that a lookup looks for, or nil when the table can have no such row.
    def keyed_key(lookup, left, params)
      return primary_ranges(lookup.stored, lookup.source, left).first&.low unless lookup.index
      key = case lookup.kind
            when :param then params[lookup.source]
            when :slot then left[lookup.source]
            else lookup.source
            end
      key unless key.nil? || !key.between?(lookup.minimum, lookup.maximum)
    end

    def keyed_point(lookup, key) = (index = lookup.index) ? index[key] : stored_point(lookup.stored, key)

    # The row a lookup finds and its filter accepts, or nil.
    def keyed_row(lookup, left, params)
      return keyed_index_row(lookup, left) if lookup.kind == :unique
      # A join opens a read for the row on its left even when it finds nothing in it (plan_relations.rb).
      guard if left
      key = keyed_key(lookup, left, params) or return
      debit(lookup.pages)
      row = keyed_point(lookup, key) or return
      debit(primary_scan_units(lookup.stored, [row], lookup.columns).sum)
      lookup.filter ? charge_checked : charge
      row if lookup.filter.nil? || keyed_test(lookup.filter, row)
    end

    # The same by a unique index, whose key names one row at most.
    def keyed_index_row(lookup, left)
      stored, access = lookup.stored, lookup.source
      range = index_ranges(stored, access, left).first or return
      debit(secondary_page_count(stored, access.name, range.lower, range.upper))
      _, row = secondary_walk_entries(stored, access.name, range.lower, range.upper).first
      return unless row
      charge(point_fetch_units(stored, row, lookup.columns) + 1)
      guard if lookup.filter
      row if lookup.filter.nil? || keyed_test(lookup.filter, row)
    end

    # The row joined with the one a lookup found, or nil when a condition of the join rejects it.
    def keyed_match(lookup, left, found)
      joined = place_row(left.dup, lookup.offset, found, lookup.columns)
      guard
      joined if lookup.tests.all? { |test| keyed_test(test, joined) }
    end

    def keyed_test(test, row)
      return evaluate(test, row) == true unless test == true
      charge_checked
      true
    end

    def keyed_lookups(plan, statement)
      return unless keyed_syntax?(statement) && keyed_shape?(plan)
      order = plan.physical.relation_order || plan.relations.each_index.to_a
      facts = block_facts(plan)
      lookups = order.each_with_index.map do |index, position|
        access = position.zero? ? plan.physical.accesses[index] : plan.physical.probes[index]
        lookup = keyed_lookup(plan, index, access) or return
        filter = facts.filters[index]
        lookup.filter = filter && (keyed_repeat?(filter, lookup, 0) || filter)
        next lookup if position.zero?
        shape = join_shape(plan, position - 1, index)
        return unless %i[inner cross left].include?(shape.kind) && shape.hash_keys.nil?
        # A condition without an operator tests the meter as well (plan_relations.rb).
        return if shape.predicates.any? { |predicate| %i[literal param column outer].include?(predicate.kind) }
        lookup.tests = shape.predicates.map { |predicate| keyed_repeat?(predicate, lookup, lookup.offset) || predicate }
        lookup.outer = shape.kind == :left
        lookup
      end
      # The stages hold a row found by index otherwise when they sort it.
      return if plan.sorted? && lookups.length == 1 && lookups.first.kind == :unique
      residual = plan.residual_filter
      residual = keyed_repeat?(residual, lookups.first, 0) || residual if residual && lookups.length == 1
      slots = plan.projections.map(&:value) if plan.projections.all? { |expression| expression.kind == :column && (expression.collation.nil? || expression.collation.lone) }
      KeyedRead.new(lookups, plan.input_width, residual, slots, plan.sorted?, {})
    end

    # No subquery, host function or function with a state, and no part that shapes more than one row.
    def keyed_syntax?(statement)
      return false if statement[:kind] != :select || %i[with into having distinct distinct_on offset plan_request].any? { |clause| statement[clause] }
      return false if statement[:limit] && !(statement[:limit][:kind] == :literal && statement[:limit][:value].is_a?(Integer) && statement[:limit][:value].positive?)
      return false unless (statement[:group_by] || []).empty? && (statement[:windows] || {}).empty?
      [*statement[:columns].map { |item| item[:expr] }, statement[:where], *(statement[:joins] || []).map { |join| join[:on] },
       *(statement[:order_by] || []).map { |item| item[:expr] }].all? { |node| cacheable_expression?(node) }
    end

    def keyed_shape?(plan)
      physical = plan.physical
      plan.relations.length.between?(1, 8) && plan.relations.all? { |relation| relation.base? && !relation.lateral && relation.stored[:native_primary_metadata] } &&
        !plan.contradiction? && !plan.aggregate && plan.windows.empty? && !plan.distinct && !plan.distinct_on && plan.having.nil? &&
        plan.order_expressions.empty? && physical.nearest.nil? && physical.hash_keys.nil? && physical.index_order.nil? && physical.existence.empty?
    end

    def keyed_lookup(plan, index, access)
      stored = plan.relations[index].stored
      kind, value, bits = keyed_source(access, stored) if access&.point?
      kind, value = :unique, access if access && keyed_index?(plan, index, access)
      return unless kind
      columns = touched_ordinals(plan, index)
      Lookup.new(stored: stored, index: (stored[:native_primary_index] if bits), kind: kind, source: value, minimum: bits && -(1 << (bits - 1)), maximum: bits && (1 << (bits - 1)) - 1,
                 pages: stored[:rows].empty? ? 0 : (stored[:native_primary_metadata][:height] || 1) + primary_point_fetch(stored),
                 columns: columns, sized: columns.reject { |column| JoinFootprint::SIZELESS.include?(plan.relations[index].columns[column][:type]) },
                 offset: plan.relations[index].offset)
    end

    # Where the key of an access comes from, and the width of a lone integer key.
    def keyed_source(access, stored)
      return unless keyed_equalities?(access)
      source = access.equalities.first.sources.first.expression
      bits = Types::INTEGER_BITS[access.equalities.first.type]
      return [:tuple, access] unless access.key_count == 1 && bits && Types::INTEGER_BITS.key?(source.type) && stored[:native_primary_index]
      case source.kind
      when :param then [:param, source.value, bits]
      when :outer then [:slot, source.value[1], bits]
      else [:literal, source.value, bits] if source.value.nil? || source.value.is_a?(Integer)
      end
    end

    # Whether an access fixes every column of a unique index, which does not hold all that the plan reads.
    def keyed_index?(plan, index, access)
      stored = plan.relations[index].stored
      access.kind == :secondary && access.unique && access.endpoint.nil? && access.range.nil? && !access.interval_set? &&
        access.equalities.length == stored[:native_secondary_metadata][access.name][:expressions].length &&
        keyed_equalities?(access) && covering_parts(stored, access.name, plan.touched[index]).nil?
    end

    def keyed_equalities?(access)
      access.equalities.all? do |equality|
        !PlanFacts::FLOAT_TYPES.include?(equality.type) && equality.ranges.empty? && equality.sources.length == 1 && keyed_operand?(equality.sources.first.expression)
      end
    end

    def keyed_operand?(source)
      %i[param literal].include?(source.kind) || source.kind == :outer && source.extra.is_a?(Hash) && source.extra[:native_sibling] ? true : false
    end

    # Whether a predicate only says that the key, at `offset` in its row, is the value it was found by.
    def keyed_repeat?(predicate, lookup, offset)
      return false unless %i[param slot literal].include?(lookup.kind) && predicate.kind == :binary && predicate.value == '=' && predicate.type == 'boolean'
      key, other = predicate.args
      ordinal = offset + lookup.stored[:native_primary_ordinal]
      key, other = other, key unless key.kind == :column && key.value == ordinal
      return false unless key.kind == :column && key.value == ordinal && key.extra.nil? && other.extra.nil?
      return false unless [key, other].all? { |side| Types::INTEGER_BITS.key?(side.type) }
      case lookup.kind
      when :slot then other.kind == :column && other.value == lookup.source
      else other.kind == lookup.kind && other.value == lookup.source
      end
    end
  end
  Engine.include(KeyedReads)

  class KeyedRows < Rows
    def self.build(session, statement, params)
      plan, metadata, types, bound = session.engine.keyed_read(statement.tree, params)
      new(session, plan, metadata, types, bound) if plan
    end

    def initialize(session, plan, metadata, types, params)
      @session, @database, @plan, @params = session, session.database, plan, params
      # A cast from text may read the clock, which in autocommit starts with the statement.
      session.engine.native_transaction_clock
      @engine = session.engine.dup.prepare_light_cursor(self, types, params)
      %i[@types @enums @domains].each do |name|
        catalog = @engine.instance_variable_get(name)
        @engine.instance_variable_set(name, catalog.dup) unless catalog.nil? || catalog.empty?
      end
      @metadata = metadata
      @columns = metadata.map { |column| column[:name].dup }
      @column_types = metadata.map { |column| Types.result_name(column[:type]) }
      @closed = @started = @collecting = false
      @block_bound = session.engine.transaction_open?
      @database.shared_cursor_pin(self, session)
      session.register_cursor(self)
    end

    def close = finish

    def finish
      super
      nil
    ensure
      @plan = @params = nil if @closed
    end

    private

    def pull
      return nil if @closed
      return finish if @started
      @started = true
      @engine.check_service_roles
      values = @engine.with_host_registry { @engine.keyed_values(@plan, @params) }
      return finish unless values
      collect(values, @metadata) if @collecting && @engine.keyed_stage(@plan) != :result
      describe(@metadata)
      detach(values)
    rescue Exception => error
      fail_block
      @engine&.complete_error(error, @plan.statement) if error.is_a?(Error)
      finish
      raise
    end
  end
end
