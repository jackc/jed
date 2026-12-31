# frozen_string_literal: true

module JedNative
  # A column-only integer-key read needs a retained table root and its ordinary
  # point operator, not a copy of every executor subsystem. The general Rows
  # cursor still owns expressions. In a transaction the table is its pending version, which a later
  # statement replaces rather than changes.
  module PointCursorPlanning
    PointRead = Struct.new(:expression, :index, :minimum, :maximum, :pages, keyword_init: true)
    PointCursorPlan = Struct.new(:table, :binding, :filter, :point, :scan_columns, :names, :types, :ordinals,
      :labels, :schema_types, :environment, :timezone, :collation, keyword_init: true) do
      # What a plan for another version of its table can start from. An open cursor may still read this one.
      def without_rows = dup.tap { |plan| plan.table, plan.point = table.slice(:columns, :constraints), nil }
    end

    def point_cursor_plan(statement)
      return unless @outer.empty? && @ctes.empty?
      return unless statement[:kind] == :select
      source = statement[:from]&.first
      return unless source && source[:kind] == :table && !source[:database]
      stored = @tables[source[:name]]
      return unless stored && !stored[:temporary] && !stored[:database]
      @kept.point_cursor_plans ||= {}.compare_by_identity
      cached = @kept.point_cursor_plans[statement]
      if cached && same_objects?(cached.schema_types, @types) && cached.environment.equal?(@environment) && cached.timezone == timezone && cached.collation == default_collation
        cached = @kept.point_cursor_plans[statement] = point_after_write(cached, stored) || cached unless cached.table.equal?(stored)
        return (cached if cached.point) if cached.table.equal?(stored)
      end

      plan = PointCursorPlan.new(table: stored, schema_types: @types, environment: @environment,
                                 timezone: timezone, collation: default_collation)
      if point_cursor_syntax?(statement)
        ast, binding, metadata = point_cursor_binding(statement)
        # Only the integer predicate can bind parameters in this shape. The
        # nil placeholders allow resolution without reading or coercing a host
        # value; actual bindings are validated below before cursor admission.
        previous_params, previous_types = @params, @native_binding_types
        begin
          @params, @native_binding_types = Array.new(binding.count), binding.types
          source = ast[:from].first
          scope = table_columns(stored, source[:alias] || source[:name])
          items = expand_stars(ast[:columns], scope)
          expressions = items.map { |item| compile(item[:expr], scope) }
          filter = compile_filter(ast[:where], scope)
          point = point_read(stored, filter)
        rescue Error
          # The metadata names the error that a statement reports first.
          cursor_metadata(statement) unless metadata
          raise
        ensure
          @params, @native_binding_types = previous_params, previous_types
        end
        if point && binding.types.all? { |type| Types::INTEGER_BITS.key?(type) } &&
           expressions.all? { |expression| expression.kind == :column }
          plan.binding, plan.filter, plan.point, plan.scan_columns = binding, filter, point, scan_column_inventory(ast)
          names = metadata ? metadata.map { |column| column[:name] } : items.map { |item| item[:alias] || item[:expr][:name] }
          plan.names = names.map { |name| name.dup.freeze }.freeze
          plan.types = (metadata ? metadata.map { |column| column[:type] } : expressions.map(&:type)).map { |type| type.dup.freeze }.freeze
          plan.ordinals = expressions.map(&:value).freeze
          plan.labels = expressions.map { |expression| expression.instance_variable_get(:@native_collation) }.freeze
        end
      end
      StatementMemory.make_room(@kept.point_cursor_plans, statement)
      @kept.point_cursor_plans[statement] = plan
      plan if plan.point
    end

    private

    # The plan for a table that only a write has replaced: it keeps the published columns, and nothing else
    # of the table shapes this plan but its key.
    def point_after_write(plan, stored)
      return unless plan.filter && stored[:columns].frozen? && stored[:columns].equal?(plan.table[:columns]) && stored[:constraints].equal?(plan.table[:constraints])
      point = point_read(stored, plan.filter) or return
      plan.dup.tap { |kept| kept.table, kept.point = stored, point }
    end

    # The statement, its parameters and its output columns. Without parameters the columns are left to
    # the compiled expressions, which here are the columns themselves.
    def point_cursor_binding(statement)
      ast = bind_relation_fields(route_domains(statement))
      binding = ParameterBindings.new(self, ast)
      return cursor_metadata(statement) unless binding.count.zero?
      binding.resolve
      [ast, binding, nil]
    end

    def point_cursor_syntax?(statement)
      return false unless statement[:from].length == 1 && single_table_syntax?(statement)
      return false if statement[:into] || statement[:distinct] || statement[:distinct_on] || statement[:limit] || statement[:offset] ||
                      !(statement[:order_by] || []).empty?
      return false unless statement[:columns].all? { |item| %i[column star].include?(item[:expr][:kind]) }
      predicate = statement[:where]
      return false unless predicate && predicate[:kind] == :binary && predicate[:op] == '='
      left, right = predicate[:left], predicate[:right]
      left, right = right, left if right[:kind] == :column
      return false unless left[:kind] == :column
      right[:kind] == :param || right[:kind] == :literal && (right[:value].nil? || right[:value].is_a?(Integer))
    end

    def single_table_syntax?(statement)
      return false if statement[:with] || statement[:having] || (statement[:windows] || {}).any?
      return false unless (statement[:joins] || []).empty? && (statement[:group_by] || []).empty?
      source = statement[:from].first
      source[:kind] == :table && !source[:columns] && !source[:column_aliases]
    end

    # A single exact integer key has only a full scan and equivalent primary
    # bounds when no index can answer it. The primary bound always wins that
    # comparison, independent of the binding or statistics. Everything else
    # uses the cost planner.
    def point_read(stored, predicate)
      return unless stored[:native_primary_index] && stored[:collation_skew].to_a.empty?
      return unless predicate&.kind == :binary && predicate.value == '='
      left, right = predicate.args
      left, right = right, left if right.kind == :column
      return unless left.kind == :column && left.value == stored[:native_primary_ordinal]
      return unless %i[literal param].include?(right.kind) && Types::INTEGER_BITS.key?(right.type) && !right.extra&.dig(:subquery_origin)
      return unless (stored[:native_secondary_metadata] || {}).each_value.none? { |index| index[:predicate] || same_key_expression?(index[:expressions].first, left) }
      return unless auxiliary_scan_bounds(stored, predicate).empty?
      bits = Types::INTEGER_BITS.fetch(stored[:columns][stored[:native_primary_ordinal]][:type])
      PointRead.new(expression: right, index: stored[:native_primary_index],
        minimum: -(1 << (bits - 1)), maximum: (1 << (bits - 1)) - 1,
        pages: stored[:rows].empty? ? 0 : (stored.dig(:native_primary_metadata, :height) || 1) + primary_point_fetch(stored))
    end
  end
  Engine.prepend(PointCursorPlanning)

  class PointRows < Rows
    include Meter
    private(*Meter.instance_methods(false))

    def self.build(session, statement, params)
      engine = session.engine
      plan = engine.point_cursor_plan(statement.tree)
      return unless plan
      binding = plan.binding
      bound = binding.admit(params)
      engine.send(:authorize_node, statement.tree, {}, true, []) unless engine.unrestricted_capabilities?
      expression = plan.point.expression
      key = expression.kind == :param ? bound[expression.value] : expression.value
      new(session, plan, key)
    end

    def initialize(session, plan, key)
      @session, @database, @plan, @key = session, session.database, plan, key
      @meter = session.engine
      @max_cost, @lifetime_max_cost = @meter.max_cost, @meter.lifetime_max_cost
      @session_cost = @meter.instance_variable_get(:@session_cost)
      limit = @meter.max_query_memory_bytes
      @account = QueryMemoryAccount.new(limit, @meter.instance_variable_get(:@query_memory_pending)) if limit.positive?
      @columns, @column_types = plan.names.map(&:dup), plan.types.map { |type| Types.result_name(type) }
      @service_roles = session.engine.instance_variable_get(:@service_roles)&.dup
      @cost = 0
      @closed = @started = @collecting = false
      @block_bound = @meter.transaction_open?
      @database.shared_cursor_pin(self, session)
      session.register_cursor(self)
    end

    def cost = @cost
    def close = finish

    def finish
      return if @closed
      @closed = true
      begin
        @database.shared_unpin(self)
      ensure
        @session.unregister_cursor(self)
        @session.close if @owns_session
      end
      nil
    ensure
      @plan = @key = @service_roles = @session = @database = @meter = nil if @closed
    end

    private

    def pull
      return nil if @closed
      return finish if @started
      @started = true
      profile = @captured_plan&.profile
      profile&.enter(@captured_plan.plan)
      profile&.at(:scan)
      # Cached pages must not conceal a poisoned/closed file or a page-service
      # role change. This is the same admission guard as Engine#run.
      @service_roles&.each do |storage, generation|
        storage.send(:ensure_open)
        raise Error.new('08006', 'transaction belongs to an earlier page-service role') unless storage.service_generation == generation
      end
      cost_exhausted if @lifetime_max_cost.positive? && @session_cost.total >= @lifetime_max_cost
      point = @plan.point
      return observed(0) || finish if @key.nil? || !@key.between?(point.minimum, point.maximum)
      debit(point.pages) unless point.pages.zero?
      row = point.index[@key]
      return observed(0) || finish unless row
      stored = @plan.table
      if stored[:native_primary_metadata]
        selected = @plan.scan_columns[stored[:name]]
        units = if row.is_a?(PagedRow) && stored[:rows].is_a?(PagedRows)
                  row.storage_leaf.units(row.storage_slot, selected)
                else
                  @meter.primary_scan_units(stored, [row], selected)
                end
        payload_cost = units.sum
        charge_checked(payload_cost) unless payload_cost.zero?
      end
      charge_checked(1) # storage_row_read
      profile&.at(:filter)
      charge_checked(1) # the original integer equality residual
      return observed(1) || finish unless row[stored[:native_primary_ordinal]] == @key
      profile&.at_root
      gather(row) if @account
      charge_checked(1) # row_produced, before projection/decode
      observed(1, 1)
      values = Array.new(@plan.ordinals.length) do |index|
        column = @plan.ordinals[index]
        HostValues.copy(CollationRules.wrap(row[column], @plan.labels[index]))
      end
      refuse_memory if @account && @collecting && !@account.reserve(LogicalMemory.row_bytes(values))
      Row.of(@plan.names)[*values]
    rescue Exception
      fail_block
      finish
      raise
    end

    # A projection of columns holds the values it reads (memory.md §6.5). Under a ceiling a refusal sends
    # the general lanes to the row, which has no room either, before its key is compared (cost.md §6.1).
    def gather(row)
      return if @account.reserve(@plan.ordinals.uniq.sum { |ordinal| LogicalMemory.value_bytes(row[ordinal]) })
      guard
      if @max_cost.positive? || @lifetime_max_cost.positive?
        @cost -= 1
        @session_cost.total -= 1
      end
      refuse_memory
    end

    def refuse_memory
      guard
      raise QueryMemoryAccount.exceeded(@account.limit)
    end

    # Reports the read for `stats` to show: the rows it found and those it returns.
    def observed(read, kept = 0)
      if @paths
        @paths.add('scan/point', read, PathCapture.built(@plan.table))
        @paths.filter(read)
        @paths.project(kept)
      end
      return unless @captured_plan
      profile = @captured_plan.profile
      unless @captured_plan.plan.contradiction?
        profile.scan(0, read, read)
        profile.output(:filter, kept)
      end
      profile.leave(kept)
      nil
    end
  end
end
