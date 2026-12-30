# frozen_string_literal: true

module JedNative
  # The columnar aggregate lane's contract (memory.md §5.4): which statements fold
  # straight from their scan. Such a statement reserves its groups and never its
  # input rows, and under a cost ceiling it tests its scan, filter and folds
  # together (cost.md §6.1), so the choice is observable.
  module FoldLane
    AGGREGATES = %w[count sum avg min max].freeze
    # Integer layout classes, then the float, Boolean, decimal, text and byte
    # carriers whose equality is their class's.
    KEY_TYPES = %w[i16 i32 i64 date time timestamp timestamptz f32 f64 boolean decimal text bytea uuid].freeze

    def fold_lane?(statement)
      return false unless statement[:kind] == :select && !statement[:with] && !statement[:ctes] && (statement[:joins] || []).empty?
      return false if statement[:distinct] || statement[:distinct_on]
      sources = statement[:from] || []
      return false unless sources.is_a?(Array) && sources.length == 1
      source = sources.first
      return false unless source[:kind] == :table && !source[:lateral] && !@ctes.key?(source[:name]) && (stored = @tables[source[:name]])
      windowed, nodes = spill_query_shape(statement)
      return false if windowed || nodes.empty? || !(statement[:windows] || {}).empty?
      scope = scan_source_columns(stored, source)
      aggregates = nodes.map { |node| compile(node, scope) }
      return false unless aggregates.all? { |aggregate| lane_aggregate?(aggregate) }
      groups = resolve_group_nodes(statement, scope)
      return false if groups.any? { |node| %i[grouping_sets rollup cube].include?(node[:kind]) }
      keys = groups.map { |node| fold_constants(compile(node, scope)) }
      return false unless keys.all? { |key| lane_key_type?(key.type) && (key.kind == :column || discard_safe?(key)) }
      return false if grouping_call?([statement[:columns], statement[:having], statement[:order_by]])
      predicate = compile(statement[:where], scope) if statement[:where]
      # A run that evaluates an expression, or runs under a ceiling, may be
      # discarded, so everything it evaluates must be safe to run again.
      if cost_limited? || keys.any? { |key| key.kind != :column } || aggregates.any? { |aggregate| !%i[column star].include?(aggregate.args[0].kind) }
        return false if predicate && !discard_safe?(predicate)
        return false if statement[:having] && !discard_safe?(compile(statement[:having], scope), groups: true)
        orders = (statement[:order_by] || []).map { |order| order[:expr] }.reject { |node| %i[literal column].include?(node[:kind]) }
        return false unless orders.all? { |node| discard_safe?(compile(node, scope), groups: true) }
      end
      %i[full primary].include?(scan_access_plan(stored, predicate, statement)[:kind])
    rescue Error
      # The ordinary stages report the statement's error in their own order.
      false
    end

    # A whole-table COUNT(*), or a fold of one integer column, over an index
    # interval that proves its whole WHERE holds no input rows either.
    def index_fold?(statement)
      return false unless statement[:kind] == :select && !statement[:with] && !statement[:ctes] && !statement[:distinct] && !statement[:distinct_on]
      sources = statement[:from] || []
      return false unless statement[:where] && sources.is_a?(Array) && sources.length == 1 && (statement[:joins] || []).empty? && (statement[:group_by] || []).empty?
      source = sources.first
      return false unless source[:kind] == :table && !@ctes.key?(source[:name]) && (stored = @tables[source[:name]])
      windowed, nodes = spill_query_shape(statement)
      return false if windowed || nodes.empty? || !(statement[:windows] || {}).empty?
      scope = scan_source_columns(stored, source)
      aggregates = nodes.map { |node| compile(node, scope) }
      return false unless aggregates.all? do |aggregate|
        operand = aggregate.args[0]
        lane_aggregate?(aggregate) && aggregate.value != 'avg' &&
          (operand.kind == :star || operand.kind == :column && Types::INTEGER_BITS.key?(operand.type))
      end
      return false if aggregates.map { |aggregate| aggregate.args[0] }.reject { |operand| operand.kind == :star }.map(&:value).uniq.length > 1
      predicate = compile(statement[:where], scope)
      access = scan_access_plan(stored, predicate, statement)
      access[:kind] == :secondary && !access[:partial] && access[:terms].length == conjunctions(predicate).length
    rescue Error
      false
    end

    def lane_aggregate?(aggregate)
      extra = aggregate.extra
      return false if !AGGREGATES.include?(aggregate.value) || extra[:host_aggregate] || extra[:distinct] || extra[:filter_expr] ||
                      extra[:within_group] || !(extra[:aggregate_order] || []).empty?
      return false if aggregate.type == 'interval' && %w[sum avg].include?(aggregate.value)
      aggregate.args.length == 1 && (%i[column star].include?(aggregate.args[0].kind) || discard_safe?(aggregate.args[0]))
    end

    def lane_key_type?(type)
      type = Types.normalize(type.to_s)
      return true if KEY_TYPES.include?(type)
      host = host_type(type)
      return false unless host && !type.end_with?('[]')
      !host.custom_key? && ![TypeDirectory::CLASS_INTERVAL, TypeDirectory::CLASS_JSONB].include?(host.cls)
    end

    def grouping_call?(node)
      case node
      when Array then node.any? { |child| grouping_call?(child) }
      when Hash
        return false if %i[subquery exists array_query].include?(node[:kind])
        node[:kind] == :call && node[:name] == 'grouping' || node.each_value.any? { |child| grouping_call?(child) }
      else false
      end
    end

    DISCARD_SAFE_TYPES = %w[i16 i32 i64 boolean text decimal f32 f64 bytea uuid timestamp timestamptz date interval null unknown].freeze
    DISCARD_SAFE_UNARY = ['not', '-', '~', 'is null', 'is not null'].freeze
    DISCARD_SAFE_BINARY = ['and', 'or', '+', '-', '*', '/', '%', '=', '<>', '!=', '<', '<=', '>', '>=', 'is distinct from',
                           'is not distinct from', 'like', 'ilike', 'not like', 'not ilike', *Bitwise::OPERATORS].freeze

    # The safe-to-discard allowlist of resolved nodes (cost.md §6.1). With
    # +groups+ the expression runs over a finished group, where an aggregate call
    # reads its result.
    def discard_safe?(expression, groups: false)
      args = expression.args || []
      safe = ->(arg) { arg.kind == :star || discard_safe?(arg, groups: groups) }
      case expression.kind
      when :column, :param then true
      # An uncorrelated subquery runs once; a discarded attempt forgets that it ran.
      when :initplan then !stateful_query?(expression.value)
      when :query_value then !expression.extra[:correlated] && expression.extra[:native_subplan] && !stateful_query?(expression.value)
      when :query_membership
        data = expression.extra
        !data[:correlated] && !data[:quantified] && !data[:row_value] && !stateful_query?(expression.value) &&
          !point_source_types?(args[0].type, data[:field_types][0]) && safe.call(args[0])
      when :literal
        DISCARD_SAFE_TYPES.include?(expression.type) ||
          expression.value.is_a?(ArrayValue) && DISCARD_SAFE_TYPES.include?(expression.type.delete_suffix('[]'))
      when :unary then DISCARD_SAFE_UNARY.include?(expression.value) && args.all?(&safe)
      when :binary
        array = ScalarWork::ARRAY_MATCHES.include?(expression.value) && args.all? { |arg| arg.type.to_s.end_with?('[]') }
        (array || DISCARD_SAFE_BINARY.include?(expression.value)) && args.all?(&safe)
      when :cast
        source = args.first
        DISCARD_SAFE_TYPES.include?(expression.type) && DISCARD_SAFE_TYPES.include?(source.type) && safe.call(source)
      when :case
        operand, branches, fallback = args
        (!operand || safe.call(operand)) && branches.all? { |pair| pair.all?(&safe) } && safe.call(fallback)
      when :array then args.none? { |arg| arg.type.to_s.end_with?('[]') } && args.all?(&safe)
      when :host_call then expression.value.volatility != :volatile && args.all?(&safe)
      when :call
        name = expression.value
        return groups if Functions.aggregate?(name)
        return false if expression.extra&.dig(:over) || name.start_with?('regexp_')
        entries = FunctionCatalog::VOLATILITY[name]
        known = %w[coalesce nullif greatest least].include?(name) || entries && entries.none? { |_, volatility| volatility == 'volatile' }
        known && args.all?(&safe)
      else false
      end
    end

    # memory.md §5.4 "Folded membership lists": the same base scalar type, or
    # both in the integer and decimal family without both being decimal.
    def point_source_types?(left, right)
      left, right = Types.normalize(left.to_s), Types.normalize(right.to_s)
      scalar = ->(type) { !%w[null unknown record].include?(type) && !type.end_with?('[]') && !Types::RANGES.key?(type) && !@types.key?(type) }
      return false unless scalar.call(left) && scalar.call(right)
      return true if left == right || [left, right].sort == %w[f32 f64]
      exact = ->(type) { Types::INTEGER_BITS.key?(type) || type == 'decimal' }
      exact.call(left) && exact.call(right) && !(left == 'decimal' && right == 'decimal')
    end

    def stateful_query?(node)
      case node
      when Array then node.any? { |child| stateful_query?(child) }
      when Hash
        return true if node[:kind] == :call && (PreparedSelect::STATEFUL_FUNCTIONS.include?(node[:name]) || host_function_name?(node[:name]))
        node.each_value.any? { |child| stateful_query?(child) }
      else false
      end
    end

    # The lane's rows, before any charge but the point fetches of its bound.
    def lane_scan(stored, predicate, statement)
      access = scan_access_plan(stored, predicate, statement)
      rows = execute_scan_access(stored, predicate, access)
      return [rows, 0] if rows
      units = full_scan_pages(stored)
      units += primary_scan_units(stored, nil, @native_scan_columns&.[](stored[:name])).sum if stored[:native_primary_metadata]
      ordinals = stored[:native_primary_entries]&.lazy&.map(&:last) || stored[:rows].each_index
      [scan_rows(stored, ordinals), units]
    end

    # A whole-table fold that a file database leaves to limited_fold: its state is
    # one accumulator per aggregate, so it needs no spill files.
    def limited_table_fold?(statement)
      return false unless cost_limited? && (statement[:group_by] || []).empty? && fold_lane?(statement)
      source = statement[:from].first
      scope = scan_source_columns(@tables[source[:name]], source)
      aggregates = spill_query_shape(statement).last.map { |node| compile(node, scope) }
      [compile_filter(statement[:where], scope), *fold_inputs(aggregates)].compact.any? { |expression| !trap_free?(expression) }
    end

    # Runs the lane when its checkpoints can decide which error wins: something it
    # evaluates may fail while a ceiling is armed. Answers the plan with its
    # finished groups, or nil when the ordinary stages must run.
    def limited_fold(statement, stored, scope, predicate)
      return unless cost_limited? && !spill_query_shape(statement).last.empty? && fold_lane?(statement)
      attempt = meter_mark
      nodes = physical_group_nodes(statement, resolve_group_nodes(statement, scope), scope)
      plan = aggregate_plan(statement, scope, nodes)
      return if [predicate, *plan.compiled, *fold_inputs(plan.aggregates)].compact.all? { |expression| trap_free?(expression) }
      set = plan.sets.first
      slots = set.map { |key| plan.compiled[plan.key_slots.fetch(key)] }
      keys = slots.empty? ? AggregateExecution::EMPTY_GROUP_KEYS : ->(row, _) { slots.map { |slot| evaluate(slot, row) } }
      owners = {} if @query_memory
      rows, units = lane_scan(stored, predicate, statement)
      predicate = residual_filter(stored, predicate, statement)
      groups, runs = fold_lane(rows, predicate, keys, plan.aggregates, scan_units: units, whole: set.empty?, owners: owners)
      return unless groups
      finish_groups(plan, set, groups, runs, owners, scope.length)
      finish_aggregate_memory(plan, [owners])
      plan
    rescue Error => error
      raise if ENDING_STATES.include?(error.sqlstate)
      meter_rewind(attempt)
      nil
    end
    ENDING_STATES = %w[54P01 54P02 57014].freeze
  end
  Engine.include(FoldLane)
end
