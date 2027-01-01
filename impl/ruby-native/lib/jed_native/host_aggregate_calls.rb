# frozen_string_literal: true

module JedNative
  # An aggregate that a host or a database defines: how its state starts, steps and finishes, and,
  # for a moving frame, gives a row back (extensibility.md §4.2.3, builtin-registration.md §3.4).
  # Catalog type names govern dependency checks. The execution slots have domain names erased, with
  # the same checks on inputs as for a scalar call.
  TransitionAggregate = Struct.new(:name, :args, :state, :result, :step, :initial, :final, :moving, :inverse,
                                   :definition, :retains, keyword_init: true) do
    include HostPlainRoutine

    def cost = step.cost
    def direct = definition[:direct]
    def ordered_set? = !direct.nil?
    def extra? = definition[:flags].anybits?(64)
    def key = definition[:key]
    def component_id = step.component_id
    def component = definition[:group] ? :database : definition[:component]

    # The aggregate of a host registration.
    def self.of(host, component)
      inputs = host.args.drop(host.direct.to_i)
      routine = lambda do |kernel, args, returns, cost, strict|
        next unless kernel
        positional = host.context ? ->(ctx, state, *values) { kernel.call(ctx, state, values) } : ->(state, *values) { kernel.call(state, values) }
        HostFunction.new(host.name, args: args, returns: returns, cost: cost, strict: strict, volatility: host.volatility,
                         context: host.context, component_id: host.component_id, cross_core: true, kernel: positional)
      end
      finish = lambda do |kernel, state|
        next unless kernel
        args = [state, *host.args.take(host.direct.to_i)]
        positional = host.context ? ->(ctx, *values) { kernel.call(ctx, *values) } : ->(*values) { kernel.call(*values) }
        HostFunction.new(host.name, args: args, returns: host.result, cost: 0, strict: host.strict, volatility: host.volatility,
                         context: host.context, component_id: host.component_id, cross_core: true, kernel: positional)
      end
      definition = { direct: host.direct, flags: host.hypothetical ? 32 : 0, component: component }.freeze
      step = host.step || lane_step(host.lane_step)
      aggregate = new(name: host.name, args: host.args, state: host.state, result: host.result, definition: definition,
                      initial: host.initial, retains: host.keeps_inputs, final: finish.call(host.final, host.state),
                      step: routine.call(step, [host.state, *inputs], host.state, host.cost, host.strict))
      if (moving = host.moving)
        state = moving[:state]
        aggregate.moving = new(name: host.name, args: host.args, state: state, result: host.result, definition: definition,
                               initial: moving[:initial], retains: host.keeps_inputs, final: finish.call(moving[:final], state),
                               step: routine.call(moving[:step], [state, *inputs], state, host.cost, host.strict),
                               inverse: routine.call(moving[:inverse], [state, *inputs], state, host.cost, host.strict)).freeze
      end
      aggregate.freeze
    end

    # A lane step over one row at a time.
    def self.lane_step(kernel)
      lambda do |state, values|
        kernel.call(state, values.map { |value| [HostFunction.lane_of(value)] })
      rescue HostLaneError => failure
        raise failure.error.is_a?(Error) ? failure.error : Error.new('22000', failure.message)
      end
    end
  end

  # Selects the aggregate of a call as a host function's is selected (extensibility.md §4.2.3
  # "Resolution"). A built-in aggregate of the name comes first.
  module HostAggregateCalls
    # The built-in aggregates that take an argument of any type as it is.
    POLYMORPHIC_BUILTINS = FunctionCatalog::KERNELS.each_value.filter_map do |kernel|
      kernel['builtin'] if kernel['aggregate'] && kernel['args'].any? { |slot| slot['polymorphic'] }
    end.uniq.freeze

    NUMERIC_SLOTS = %w[i16 i32 i64 decimal f32 f64].freeze
    # The argument types of the built-in aggregates that take a host value by its implicit cast.
    AGGREGATE_SLOTS = (%w[sum avg] + AggregateExecution::MOMENTS).to_h { |name| [name, NUMERIC_SLOTS] }
                      .merge(AggregateExecution::PAIRS.to_h { |name| [name, %w[f64]] })
                      .merge(%w[bool_and bool_or every].to_h { |name| [name, %w[boolean]] })
                      .merge(%w[bit_and bit_or bit_xor].to_h { |name| [name, %w[i16 i32 i64]] }).freeze

    # A built-in aggregate that declines a host argument takes it through its cheapest implicit cast.
    def compile_cast_aggregate(node, columns)
      yield node
    rescue Error => error
      raise unless error.sqlstate == '42883' && node[:args]&.none? { |arg| arg[:kind] == :star }
      compiled = node[:args].map { |arg| compile(arg, columns) }
      raise unless compiled.any? { |argument| host_type?(argument.type) }
      yield node.merge(args: cast_aggregate_inputs(node, compiled) || raise)
    end

    def cast_aggregate_inputs(node, compiled)
      slots = AGGREGATE_SLOTS[node[:name]] or return
      compiled.each_with_index.map do |argument, index|
        next node[:args][index] unless host_type?(argument.type)
        casts = slots.filter_map { |slot| implicit_host_cast(argument.type, slot) }
        return if casts.empty?
        casts = casts.select { |cast| cast.cost == casts.map(&:cost).min }
        ambiguous_host_call(node[:name]) if casts.length > 1
        { kind: :resolved_expression, expression: host_unify_conversion(argument, casts.first.target) }
      end
    end

    def host_aggregate_forms(name, count, node)
      entries = host_registry.aggregates.fetch(name, [])
      HostCallForm.all(entries, count, node[:arg_names], node[:variadic], host_registry.tiers)
    end

    def missing_host_aggregate(name, types)
      raise Error.new('42883', "function #{name}(#{types.join(', ')}) does not exist", hint: HostCallResolution::FUNCTION_NO_MATCH_HINT)
    end

    # The aggregate that a plain call selects; nil leaves a call to a built-in one.
    def host_aggregate_binding(node, arguments)
      name = node[:name]
      forms = host_aggregate_forms(name, arguments.length, node)
      if arguments.empty? && !host_star_call?(node)
        return if forms.empty? && preloaded_aggregate?(name)
        raise Error.new('42809', "#{name}(*) must be used to call a parameterless aggregate function") unless forms.empty?
      end
      binding = select_host_call(name, forms, arguments) or return
      if binding.form.entry.ordered_set?
        raise Error.new('42809', "WITHIN GROUP is required for ordered-set aggregate #{name}")
      end
      binding
    end

    # One name has one kind, so its first registration tells an ordered-set aggregate.
    def host_ordered_set_name?(name) = host_registry.aggregates.fetch(name, []).first&.ordered_set? || false

    def host_star_call?(node) = node[:star] || node[:args]&.first&.dig(:kind) == :star

    # An ordered-set call resolves its direct arguments and its keys as one list.
    def host_ordered_set_binding(node, arguments, direct)
      name = node[:name]
      raise Error.new('42601', 'cannot use DISTINCT with WITHIN GROUP') if node[:distinct]
      binding = select_host_call(name, host_aggregate_forms(name, arguments.length, node), arguments)
      if binding.nil? && !select_host_call(name, host_call_forms(name, arguments.length, nil, false), arguments)
        missing_host_aggregate(name, arguments.map(&:type))
      end
      entry = binding&.form&.entry
      unless entry&.ordered_set?
        raise Error.new('42809', "#{name} is not an ordered-set aggregate, so it cannot have WITHIN GROUP")
      end
      missing_host_aggregate(name, arguments.map(&:type)) unless entry.direct == direct
      raise Error.new('0A000', "OVER is not supported for ordered-set aggregate #{name}") if node[:over]
      binding
    end

    # Whether the types of a call name a host aggregate as they stand, where no built-in row takes
    # an argument of any type.
    def exact_host_aggregate?(name, types)
      return false if POLYMORPHIC_BUILTINS.include?(name)
      types.any? { |type| host_involved?(type) } && host_registry.aggregates.fetch(name, []).any? { |entry| entry.args == types }
    end

    # The block compiles a built-in aggregate call: a host aggregate takes the clauses that count
    # takes (FILTER, DISTINCT, ORDER BY, OVER).
    def compile_host_aggregate(node, columns, &builtin)
      name, args = node[:name], node[:args] || []
      return compile_host_ordered_set(node, columns) if node[:within_group]
      args = [] if host_star_call?(node)
      compiled = args.map { |arg| compile(arg, columns) }
      distinct_window = -> { raise Error.new('0A000', 'DISTINCT is not implemented for window functions') if node[:over] && node[:distinct] }
      distinct_window.call unless host_ordered_set_name?(name)
      if preloaded_aggregate?(name) && !exact_host_aggregate?(name, compiled.map(&:type))
        begin
          return yield(node)
        rescue Error => error
          raise unless HostCallResolution::DECLINED_STATES.include?(error.sqlstate)
          declined = error
        end
      end
      raise declined if declined&.sqlstate == '42725'
      binding = host_aggregate_binding(node, compiled.map { |expression| host_call_argument(expression) })
      if !binding && declined
        inputs = cast_aggregate_inputs(node, compiled) if compiled.any? { |argument| host_type?(argument.type) }
        return yield(node.merge(args: inputs)) if inputs
        raise declined
      end
      missing_host_aggregate(name, compiled.map(&:type)) unless binding
      distinct_window.call
      result = settle_host_binding(binding)
      converted = coerce_domain_arguments(binding.form.entry, convert_host_arguments(binding, compiled))
      refuse_distinct_types(converted) if node[:distinct]
      inputs = converted.each_with_index.map do |expression, index|
        expression.equal?(compiled[index]) && !host_subquery_node?(args[index]) ? args[index] : { kind: :resolved_expression, expression: expression }
      end
      entry = binding.form.entry
      expression = if entry.is_a?(AggregateDefinitions::KernelAggregate)
                     compile_kernel_aggregate(node, entry, inputs, converted, &builtin)
                   else
                     aggregate = bind_transition_call(binding, converted.map(&:type), result, converted)
                     compile_transition_aggregate(node, aggregate, inputs.first, converted, &builtin)
                   end
      # Spill and window execution find a call by the identity of its own node.
      expression.extra = (expression.extra || {}).dup
      expression.extra[:aggregate_cache_id] = node.object_id if expression.extra.key?(:aggregate_cache_id)
      expression.extra[:window_id] = node.object_id if expression.extra.key?(:window_id)
      expression
    end

    def refuse_distinct_types(arguments)
      argument = arguments.find { |value| %w[json jsonpath].include?(value.type) || host_type(value.type)&.comparable? == false } or return
      raise Error.new('42883', "could not identify an equality operator for type #{argument.type}")
    end

    # A kernel definition selects the same aggregate node as the built-in: its accumulator, window
    # frame and FILTER keep their cost schedules, and no function call is added for each row. A host
    # value of an integer class is read as its carrier.
    def compile_kernel_aggregate(node, entry, inputs, converted)
      lanes = inputs.each_with_index.map do |input, index|
        carrier = HostType::INT_NAMES[host_registry.type(converted[index].type)&.cls]
        next input unless carrier && entry.args[index] != 'anyelement'
        { kind: :resolved_expression, expression: Expression.new(kind: :aggregate_lane, type: carrier, args: [converted[index]]) }
      end
      call = node.merge(name: entry.builtin)
      call[:args] = lanes unless lanes.empty?
      yield call
    end

    def compile_transition_aggregate(node, aggregate, first, converted)
      expression = yield(first ? node.merge(name: 'count', args: [first]) : node.merge(name: 'count'))
      expression.value, expression.type, expression.args = node[:name], aggregate.result, converted
      expression.extra = expression.extra.merge(host_aggregate: aggregate)
      expression
    end

    def compile_host_ordered_set(node, columns)
      direct = host_star_call?(node) ? [] : node[:args]
      nodes = direct + node[:within_group].map { |order| order[:expr] }
      refuse_aggregate(nodes, columns, 'aggregate function calls cannot be nested')
      if nodes.any? { |arg| window_nodes(arg).any? }
        raise Error.new('42803', 'aggregate function calls cannot contain window function calls')
      end
      compiled = nodes.map { |arg| compile(arg, columns) }
      binding = host_ordered_set_binding(node, compiled.map { |expression| host_call_argument(expression) }, direct.length)
      result = settle_host_binding(binding)
      converted = convert_host_arguments(binding, compiled)
      aggregate = bind_transition_call(binding, converted.map(&:type), result, converted)
      keys = converted.drop(direct.length)
      refuse_distinct_types(keys)
      extra = node.merge(aggregate_cache_id: node.object_id, host_aggregate: aggregate, direct_args: converted.take(direct.length),
                         aggregate_order: keys.zip(node[:within_group]), filter_expr: compile_boolean_value(node[:filter], columns))
      Expression.new(kind: :call, type: result, value: node[:name], args: keys, extra: extra)
    end

    # The aggregate over one call's types. Each of its functions is bound as a call of it would be.
    def bind_transition_call(binding, types, result, arguments)
      entry = binding.form.entry
      generic = entry.generic? || HostSlots.polymorphic?(entry.state)
      return entry unless generic || [entry.step, entry.final].compact.any?(&:context)
      label = CollationRules.combine(arguments.map { |argument| argument.instance_variable_get(:@native_collation) })
      bound = bind_transition_types(binding, entry, types, result, label)
      bound.moving = bind_transition_types(binding, entry.moving, types, result, label) if entry.moving
      bound
    end

    def bind_transition_types(binding, entry, types, result, label)
      state = host_slot_type(binding, entry.state)
      inputs = types.drop(entry.direct.to_i)
      bound = entry.dup
      bound.args, bound.state, bound.result = types, state, result
      bound.initial = aggregate_initial(entry.definition[:initial], state, host_registry) if entry.definition[:initial]
      bound.step = bind_host_types(entry.step, [state, *inputs], state, collation: label)
      bound.inverse = bind_host_types(entry.inverse, [state, *inputs], state, collation: label) if entry.inverse
      if entry.final
        final = entry.extra? ? [state, *types] : [state, *types.take(entry.direct.to_i)]
        bound.final = bind_host_types(entry.final, final, result, collation: label)
      end
      bound
    end
  end

  module HostAggregateBindings
    def resolve_expression(node, scope, wanted = nil)
      unless node.is_a?(Hash) && node[:kind] == :call && @engine.host_aggregate_name?(node[:name]) && Functions.aggregate_call?(node)
        return super
      end
      args = @engine.host_star_call?(node) ? [] : node[:args] || []
      keys = Array(node[:within_group]).map { |order| order[:expr] }
      if @engine.preloaded_aggregate?(node[:name]) && keys.empty?
        begin
          return super
        rescue Error => error
          raise unless HostCallResolution::DECLINED_STATES.include?(error.sqlstate)
          declined = error
        end
      end
      nodes = args + keys
      arguments = nodes.map { |arg| @engine.host_call_argument(binding_operand(arg, scope)) }
      raise declined if declined&.sqlstate == '42725'
      binding = if node[:within_group] then @engine.host_ordered_set_binding(node, arguments, args.length)
                else @engine.host_aggregate_binding(node, arguments)
                end
      raise declined if !binding && declined
      @engine.missing_host_aggregate(node[:name], arguments.map(&:type)) unless binding
      result = settle_host_call(binding, nodes)
      entry = binding.form.entry
      if entry.is_a?(AggregateDefinitions::KernelAggregate)
        return super(node.merge(name: entry.builtin), scope, wanted) if HostSlots.generic?(entry.result)
        result = entry.result
      end
      expression(node[:filter], scope, 'boolean') if node[:filter]
      Array(node[:order_by]).each { |order| expression(order[:expr], scope) }
      window_expressions(node[:over], scope) if node[:over].is_a?(Hash)
      result
    end
  end
end
