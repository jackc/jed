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
        joined = expression.value == '||' && %w[text bytea].include?(expression.type)
        (array || joined || DISCARD_SAFE_BINARY.include?(expression.value)) && args.all?(&safe)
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

    ENDING_STATES = %w[54P01 54P02 57014].freeze
  end
  Engine.include(FoldLane)
end
