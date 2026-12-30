# frozen_string_literal: true

module JedNative
  # The order in which a grouped query's rows and aggregates meet. A fold that
  # can fail, or that calls a volatile function, folds each row into every
  # aggregate before it reads the next row: which error wins and what a sequence
  # returns depend on it (determinism.md). Folds that cannot tell the difference
  # keep the aggregate-at-a-time kernels.
  module FoldOrder
    LIMIT_STATES = %w[54P01 54P02 54P05 54P04 57014].freeze
    CHECKPOINT_ROWS = 256
    TRAP_FREE_BINARY = ['and', 'or', '=', '<>', '!=', '<', '<=', '>', '>=', 'is distinct from', 'is not distinct from'].freeze
    TRAP_FREE_UNARY = ['not', 'is null', 'is not null'].freeze

    # One aggregate over one group. +take+ receives each row of the group.
    AggregateRun = Struct.new(:take, :finish)

    def cost_limited? = @max_cost.positive? || @lifetime_max_cost.positive?

    def trap_free?(expression)
      pending = [expression]
      until pending.empty?
        node = pending.pop
        case node.kind
        when :column, :literal, :param, :star, :outer then next
        when :unary then return false unless TRAP_FREE_UNARY.include?(node.value)
        when :binary
          return false if !TRAP_FREE_BINARY.include?(node.value) || node.args.any? { |arg| host_involved?(arg.type.to_s) }
        else return false
        end
        pending.concat(node.args)
      end
      true
    end

    # Whether an aggregate can fail on a value it takes.
    def refuses_values?(aggregate)
      return true if aggregate.extra[:host_aggregate]
      aggregate.value == 'array_agg' ? aggregate.args.first.type.end_with?('[]') : aggregate.value.include?('_object_agg')
    end

    # The expressions a fold evaluates per row.
    def fold_inputs(aggregates)
      aggregates.flat_map do |aggregate|
        extra = aggregate.extra
        aggregate.args + [extra[:filter_expr]].compact + (extra[:aggregate_order] || []).map(&:first)
      end
    end

    def volatile_expression?(expression)
      expression_nodes(expression).any? do |node|
        case node.kind
        when :call then PreparedSelect::STATEFUL_FUNCTIONS.include?(node.value)
        when :host_call then node.value.volatility == :volatile
        when :subquery, :exists, :array_query, :query_value, :query_membership, :initplan then true
        else false
        end
      end
    end

    # Folds +rows+ into their groups. Answers the rows of each group and, when
    # the fold ran in row order, each group's runs.
    def fold_groups(rows, keys, aggregates, whole:, owners:)
      inputs = fold_inputs(aggregates)
      # Groups hold what their aggregates retain at the same time.
      ordered = !inputs.all? { |input| trap_free?(input) } || aggregates.any? { |aggregate| refuses_values?(aggregate) } ||
                @query_memory && aggregates.any? { |aggregate| holds_inputs?(aggregate) }
      return [collect_groups(rows, keys, whole: whole, owners: owners), nil] unless ordered
      if cost_limited? || @query_memory || inputs.any? { |input| volatile_expression?(input) }
        return fold_groups_in_order(rows, keys, aggregates, whole: whole, owners: owners)
      end
      attempt = meter_mark
      begin
        groups = collect_groups(rows, keys, whole: whole, owners: owners)
        results = groups.transform_values { |group| aggregates.map { |aggregate| aggregate(aggregate, group) } }
        [groups, results.transform_values { |values| values.map { |value| AggregateRun.new(nil, -> { value }) } }]
      rescue Error => error
        raise if LIMIT_STATES.include?(error.sqlstate) || aggregates.length == 1 && whole
        meter_rewind(attempt)
        fold_groups_in_order(rows, keys, aggregates, whole: whole, owners: owners)
      end
    end

    def collect_groups(rows, keys, whole:, owners:)
      groups = {}
      rows.each_with_index do |row, index|
        key = keys.call(row, index)
        charge_hash_keys(key)
        key = grouping_key(key)
        open_fold_entry(key, owners) if owners && !groups.key?(key)
        (groups[key] ||= []) << row
      end
      charge_state_entry(groups.length) unless whole
      if whole && groups.empty?
        open_fold_entry([], owners) if owners
        groups[[]] = []
      end
      groups
    end

    def fold_groups_in_order(rows, keys, aggregates, whole:, owners:)
      enclosing = @query_memory_aggregate_owner
      groups, runs = {}, {}
      open = lambda do |key|
        open_fold_entry(key, owners) if owners
        charge_state_entry unless whole
        groups[key] = []
        runs[key] = with_fold_owner(owners && owners[key]) { aggregates.map { |aggregate| aggregate_run(aggregate, groups[key]) } }
      end
      open.call([]) if whole
      rows.each_with_index do |row, index|
        guard
        key = keys.call(row, index)
        charge_hash_keys(key)
        key = grouping_key(key)
        takes = runs[key] || open.call(key)
        groups[key] << row
        @query_memory_aggregate_owner = owners[key] if owners
        takes.each { |run| run.take.call(row) }
      end
      [groups, runs]
    ensure
      @query_memory_aggregate_owner = enclosing
    end

    # The groups of a fold that never holds its input rows, all in memory.
    class LaneGroups
      attr_reader :runs, :owners

      def initialize(engine, aggregates, whole:, charged:)
        @engine, @aggregates, @whole, @charged = engine, aggregates, whole, charged
        @owners = {} if engine.accounts_memory?
        @runs = {}
        open([]) if whole
      end

      def fold(key, row)
        key = @engine.grouping_key(key)
        runs = @runs[key] || open(key)
        return runs.each { |run| run.take.call(row) } unless @owners
        @engine.with_fold_owner(@owners[key]) { runs.each { |run| run.take.call(row) } }
      end

      private

      def open(key)
        @engine.open_fold_entry(key, @owners) if @owners
        @engine.charge_state_entry unless @whole
        @runs[key] = @engine.with_fold_owner(@owners && @owners[key]) do
          @aggregates.map { |aggregate| @engine.aggregate_run(aggregate, [], charged: @charged) }
        end
      end
    end

    # Where a fold of a scan or of an inline relation keeps its groups. Those of
    # a file database may move to scratch (memory.md §6.6.1).
    def lane_groups(plan, charged:)
      whole = plan.group_keys.empty?
      return scratch(HandoverGroups, plan.aggregates, charged: charged) if @spilling && !whole
      LaneGroups.new(self, plan.aggregates, whole: whole, charged: charged)
    end

    def finish_lane_groups(plan, groups)
      return finish_spilled_groups(plan, plan.group_keys, groups, stage_rows) if groups.is_a?(HandoverGroups)
      folded_groups(plan, groups.runs, groups.owners)
    end

    # The columnar aggregate lane under a cost ceiling (cost.md §6.1): scan,
    # filter and fold one row at a time, testing the work still owed before every
    # 256th row. A reached ceiling ends the statement there. Answers how many
    # rows it read and folded.
    def fold_lane(rows, predicate, keys, groups, width:, scan_units:)
      profile = @plan_run&.profile
      profile&.at(:aggregate)
      visited = folded = 0
      rows.each do |row|
        if (visited % CHECKPOINT_ROWS).zero?
          guard
          owed = scan_units + visited + folded * width
          charge_checked(owed) if owed >= cost_headroom
        end
        visited += 1
        if predicate
          profile&.at(:filter)
          kept = evaluate(predicate, row) == true
          profile&.at(:aggregate)
          next unless kept
        end
        folded += 1
        key = keys.call(row, nil)
        charge_hash_keys(key)
        groups.fold(key, row)
      end
      profile&.at(:scan)
      debit(scan_units + visited)
      profile&.at(:aggregate)
      debit(folded * width)
      if profile
        profile.scan(0, visited, visited)
        profile.output(:filter, folded) if predicate
      end
      [visited, folded]
    end

    def open_fold_entry(key, owners)
      owners[key] = query_memory_owner
      query_memory_add(owners[key], MemorySchedule::ENTRY + query_memory_key_bytes(key))
    end

    def with_fold_owner(owner)
      previous, @query_memory_aggregate_owner = @query_memory_aggregate_owner, owner
      yield
    ensure
      @query_memory_aggregate_owner = previous
    end

    # An aggregate folds its rows as they arrive, unless its own ORDER BY or
    # WITHIN GROUP must see all of them first.
    def aggregate_run(expression, group, charged: true)
      extra = expression.extra
      return deferred_run(expression, group, charged) if extra[:within_group] || !(extra[:aggregate_order] || []).empty?
      state = aggregate_state(expression, group)
      AggregateRun.new(aggregate_intake(expression, state.add, charged: charged), state.result)
    end

    def holds_inputs?(expression)
      extra = expression.extra
      extra[:distinct] || extra[:within_group] || !(extra[:aggregate_order] || []).empty? || !aggregate_retention(expression).nil?
    end

    def deferred_run(expression, group, charged)
      inputs = []
      own_order = expression.extra[:within_group] && !expression.extra[:host_aggregate]
      take = own_order ? within_group_intake(expression, inputs.method(:<<)) : aggregate_intake(expression, inputs.method(:<<), charged: charged)
      finish = lambda do
        @taken_aggregate_inputs = inputs
        begin
          compute_aggregate(expression, group)
        ensure
          @taken_aggregate_inputs = nil
        end
      end
      AggregateRun.new(take, finish)
    end

    MeterMark = Struct.new(:cost, :session, :scalar_bytes, :owners, :retained, :peak, :initplans, :hoists)

    def meter_mark
      MeterMark.new(@cost, @session_cost.total, @scalar_bytes, @query_memory_contexts&.last&.dig(:owners)&.length,
                    @query_memory_retained&.length, @query_memory&.peak,
                    copy_query_results(@initplan_values), copy_query_results(@subquery_hoists))
    end

    def copy_query_results(results)
      results&.each_with_object({}.compare_by_identity) { |(query, entries), copy| copy[query] = entries.dup }
    end

    # Forgets an attempt that a SQL error discarded, with the subqueries it ran.
    def meter_rewind(mark)
      @cost, @session_cost.total, @scalar_bytes = mark.cost, mark.session, mark.scalar_bytes
      @initplan_values, @subquery_hoists = mark.initplans, mark.hoists
      return unless mark.owners
      [*@query_memory_contexts.last[:owners].slice!(mark.owners..), *@query_memory_retained.slice!(mark.retained..)].each { |owner| query_memory_release(owner) }
      @query_memory.peak = mark.peak
    end
  end
  Engine.include(FoldOrder)
end
