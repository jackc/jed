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
      case expression.kind
      when :column, :literal, :param, :star, :outer then true
      when :unary then TRAP_FREE_UNARY.include?(expression.value) && trap_free?(expression.args[0])
      when :binary
        TRAP_FREE_BINARY.include?(expression.value) && expression.args.none? { |arg| host_involved?(arg.type.to_s) } &&
          expression.args.all? { |arg| trap_free?(arg) }
      else false
      end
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
      ordered = !inputs.all? { |input| trap_free?(input) } ||
                @query_memory && aggregates.any? { |aggregate| aggregate.extra[:distinct] || !running_fold?(aggregate) }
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

    # The columnar aggregate lane under a cost ceiling (cost.md §6.1): scan,
    # filter and fold one row at a time, testing the work still owed before every
    # 256th row. A reached ceiling ends the statement there. Any other error
    # answers nil, and the ordinary stages decide which error wins.
    def fold_lane(rows, predicate, keys, aggregates, scan_units:, whole:, owners:)
      attempt = meter_mark
      enclosing = @query_memory_aggregate_owner
      groups, runs = {}, {}
      open = lambda do |key|
        open_fold_entry(key, owners) if owners
        charge_state_entry unless whole
        groups[key] = []
        runs[key] = with_fold_owner(owners && owners[key]) { aggregates.map { |aggregate| aggregate_run(aggregate, groups[key], charged: false) } }
      end
      open.call([]) if whole
      start = @cost
      visited = folded = filter_units = 0
      rows.each do |row|
        if (visited % CHECKPOINT_ROWS).zero?
          guard
          owed = scan_units + visited + folded * aggregates.length
          charge_checked(owed) if owed >= cost_headroom
        end
        visited += 1
        if predicate
          before = @cost
          kept = evaluate(predicate, row) == true
          filter_units += @cost - before
          next unless kept
        end
        folded += 1
        key = keys.call(row, nil)
        charge_hash_keys(key)
        key = grouping_key(key)
        takes = runs[key] || open.call(key)
        groups[key] << row
        @query_memory_aggregate_owner = owners[key] if owners
        takes.each { |run| run.take.call(row) }
      end
      debit(scan_units + visited)
      profile_checkpoint(:scan, start + scan_units + visited)
      profile_checkpoint(:filter, start + scan_units + visited + filter_units)
      debit(folded * aggregates.length)
      [groups, runs]
    rescue Error => error
      raise if %w[54P01 54P02 57014].include?(error.sqlstate)
      meter_rewind(attempt)
      nil
    ensure
      @query_memory_aggregate_owner = enclosing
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

    # COUNT, SUM, AVG, MIN and MAX fold as the rows arrive. The rest keep their
    # inputs and reduce them at the end.
    def aggregate_run(expression, group, charged: true)
      return deferred_run(expression, group, charged) unless running_fold?(expression)
      name = expression.value
      state = nil
      count = 0
      fold = lambda do |values|
        value = values[0]
        next if value.nil?
        count += 1
        case name
        when 'sum', 'avg'
          state = sum_fold(state || cast_value(0, expression.type), cast_value(value, expression.type), expression.type)
        when 'min', 'max'
          unless state.nil?
            minmax_fold_work(state, value)
            comparison = Types.compare(value, state)
            next unless name == 'min' ? comparison.negative? : comparison.positive?
          end
          state = value
        end
      end
      finish = lambda do
        next count if name == 'count' || name == 'count_star'
        next nil if state.nil?
        %w[sum avg].include?(name) ? sum_result(expression, state, count) : state
      end
      AggregateRun.new(aggregate_intake(expression, fold, charged: charged), finish)
    end

    def running_fold?(expression)
      extra = expression.extra
      %w[count count_star sum avg min max].include?(expression.value) && !extra[:host_aggregate] && !extra[:within_group] &&
        (extra[:aggregate_order] || []).empty? && !(%w[sum avg].include?(expression.value) && expression.type == 'interval')
    end

    def deferred_run(expression, group, charged)
      inputs = []
      own_order = expression.extra[:within_group] && !expression.extra[:host_aggregate]
      take = own_order ? within_group_intake(expression, inputs) : aggregate_intake(expression, inputs.method(:<<), charged: charged)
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

    MeterMark = Struct.new(:cost, :session, :scalar_bytes, :owners, :initplans, :hoists)

    def meter_mark
      MeterMark.new(@cost, @session_cost.total, @scalar_bytes, @query_memory_contexts&.last&.dig(:owners)&.length,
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
      @query_memory_contexts.last[:owners].slice!(mark.owners..).each { |owner| query_memory_release(owner) }
    end
  end
  Engine.include(FoldOrder)
end
