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

    DISCARD_SAFE_TYPES = %w[i16 i32 i64 boolean text bpchar decimal f32 f64 bytea uuid timestamp timestamptz date time interval null unknown].freeze
    DISCARD_SAFE_CASTS = [*DISCARD_SAFE_TYPES, 'json', 'jsonb', 'jsonpath'].freeze
    DISCARD_SAFE_UNARY = ['not', '-', '~', 'is null', 'is not null'].freeze
    DISCARD_SAFE_BINARY = ['and', 'or', '+', '-', '*', '/', '%', '=', '<>', '!=', '<', '<=', '>', '>=', 'is distinct from',
                           'is not distinct from', 'like', 'ilike', 'not like', 'not ilike', '||', *Bitwise::OPERATORS].freeze
    # Resolved without a catalog row of their own.
    DISCARD_SAFE_CALLS = %w[coalesce nullif greatest least extract date_trunc timezone gcd lcm mod div width_bucket cardinality].freeze
    # Calls whose nodes the allowlist does not name.
    DISCARD_UNSAFE_CALLS = [*Types::RANGES.keys, 'int4range', 'int8range', 'range_merge', 'isempty', 'lower_inc', 'upper_inc', 'lower_inf',
                            'upper_inf', 'string_to_array', 'num_nulls', 'num_nonnulls'].freeze

    # The safe-to-discard allowlist of resolved nodes (cost.md §6.1). With
    # +groups+ the expression runs over a finished group, where an aggregate call
    # reads its result, and with +outer+ it may read the rows around its block.
    # A column +program+ that is discarded also gives back its scalar bytes and pattern charges, so it may
    # evaluate whatever is pure.
    def discard_safe?(expression, groups: false, outer: false, program: false)
      pending = [expression]
      until pending.empty?
        node = pending.pop
        next if node.nil?
        next pending.concat(node) if node.is_a?(Array)
        next if node.kind == :star || outer && node.kind == :outer || groups && node.kind == :call && Functions.aggregate?(node.value)
        return false unless discard_safe_node?(node) || program && pure_node?(node)
        case node.kind
        # An uncorrelated subquery runs once; a discarded attempt forgets that it ran.
        when :initplan, :query_value then next
        when :query_membership then pending << node.args[0]
        else pending.concat(node.args) if node.args
        end
      end
      true
    end

    # The operands of these nodes are all among their arguments.
    PURE_KINDS = %i[regex_operator regex_function json_image json_operator json_mutator is_json jsonpath_function array subscript
                    field row between quantified text_builder enum_function width_bucket_array variadic_count binary unary].freeze

    # Whether a node has no effect but its value, its charges and what it allocates.
    def pure_node?(node)
      return true if PURE_KINDS.include?(node.kind)
      args = node.args || []
      case node.kind
      when :literal then true
      when :in then !node.extra[:query]
      when :cast then [node.type, args[0].type].none? { |type| host_type(type.delete_suffix('[]')) } && !node.extra&.dig(:unify)
      when :call
        entries = FunctionCatalog::VOLATILITY[node.value]
        !node.extra&.dig(:over) && !Functions.aggregate?(node.value) &&
          (DISCARD_UNSAFE_CALLS.include?(node.value) || !entries.nil? && entries.none? { |_, volatility| volatility == 'volatile' })
      else false
      end
    end

    def discard_safe_node?(node)
      args = node.args || []
      case node.kind
      when :column, :param, :date_clock, :case, :collate, :numeric_context, :host_conversion, :aggregate_lane, :datetime_format, :number_format then true
      when :initplan then !stateful_query?(node.value)
      when :query_value then !node.extra[:correlated] && node.extra[:native_subplan] && !stateful_query?(node.value)
      when :query_membership
        data = node.extra
        !data[:correlated] && !data[:quantified] && !data[:row_value] && !data[:member_cast] && !stateful_query?(node.value) &&
          !point_source_types?(args[0].type, data[:field_types][0])
      when :literal
        DISCARD_SAFE_TYPES.include?(node.type) || node.value.is_a?(ArrayValue) || node.value.is_a?(EnumValue) || !host_type(node.type).nil?
      when :unary then DISCARD_SAFE_UNARY.include?(node.value)
      when :binary
        return args.all? { |arg| arg.type.end_with?('[]') } if ScalarWork::ARRAY_MATCHES.include?(node.value)
        return true if %w[= <> != < <= > >=].include?(node.value)
        DISCARD_SAFE_BINARY.include?(node.value) && args.none? { |arg| container_type?(arg.type) || %w[json jsonb].include?(arg.type) }
      when :cast
        source, target = args[0].type, node.type
        return true if %w[text bpchar].include?(target) && host_scalar_type?(source)
        DISCARD_SAFE_CASTS.include?(target) && DISCARD_SAFE_CASTS.include?(source) &&
          !(%w[text bpchar unknown].include?(source) && %w[bytea uuid].include?(target))
      when :array then args.none? { |arg| arg.type.to_s.end_with?('[]') }
      when :host_cast then node.value.volatility != :volatile && !node.extra[:array]
      when :host_call
        function = node.value
        function.volatility != :volatile && (!function.is_a?(InternalFunction) || function.builtin.nil? || discard_safe?(kernel_expression(function)))
      when :call
        name = node.value
        return false if node.extra&.dig(:over) || Functions.aggregate?(name) || name.start_with?('regexp_', 'array_') || DISCARD_UNSAFE_CALLS.include?(name) ||
                        %w[lower upper].include?(name) && Types::RANGES.key?(args[0].type)
        entries = FunctionCatalog::VOLATILITY[name]
        DISCARD_SAFE_CALLS.include?(name) || !entries.nil? && entries.none? { |_, volatility| volatility == 'volatile' }
      else false
      end
    end

    # memory.md §5.4 "Folded membership lists": the same base scalar type, or
    # both in the integer and decimal family without both being decimal. An
    # integer or decimal value meets a float operand as an f64 (float.md §6).
    def point_source_types?(left, right)
      left, right = Types.normalize(left.to_s), Types.normalize(right.to_s)
      scalar = ->(type) { !%w[null unknown record].include?(type) && !type.end_with?('[]') && !Types::RANGES.key?(type) && !@types.key?(type) }
      return false unless scalar.call(left) && scalar.call(right)
      return true if left == right || [left, right].sort == %w[f32 f64] || %w[f32 f64].include?(left) && float_crossing?(left, right)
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
