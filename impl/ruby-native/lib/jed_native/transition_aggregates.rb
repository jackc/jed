# frozen_string_literal: true

module JedNative
  # Catalog type names govern dependency checks. The execution slots have
  # domain names erased, with the same checks on inputs as for a scalar call.
  TransitionAggregate = Struct.new(:name, :args, :state, :result, :step, :initial, :final, :moving, :inverse,
                                   :definition, :retains, keyword_init: true) do
    def order_dependent? = true
    def cost = step.cost
    def direct = definition[:direct]
    def extra? = definition[:flags].anybits?(64)
    def key = definition[:key]
  end

  module TransitionAggregates
    def aggregate_functions(d)
      return {} if d[:kernel]
      n = d[:direct].to_i
      args, state = d.values_at(:args, :state)
      inputs = args.drop(n)
      {
        step: [state, *inputs], final: [state, *(d[:flags].anybits?(64) ? args : args.take(n))],
        moving_step: [d[:moving_state], *inputs], inverse: [d[:moving_state], *inputs],
        moving_final: [d[:moving_state]], combine: [state, state]
      }.select { |k, _| d[k] && !d[k].empty? }
    end

    def aggregate_depends_on?(d, fn)
      aggregate_functions(d).any? { |key, types| d[key] == fn[:name] && types == fn[:args] }
    end

    def transition_function(registry, name, types)
      candidates = host_functions_named(name)
      fn = candidates.find { |f| (f.is_a?(InternalFunction) ? f.definition[:args] : f.args) == types }
      return fn if fn
      sig = registry.signatures.fetch(name, []).find { |s| s.args == types }
      raise Error.new('42883', "missing aggregate function #{name}(#{types.join(', ')})") unless sig
      raise Error.new('0A000', 'aggregate function with prepare hook') if sig.prepare
      HostFunction.new(name, args: sig.args, returns: sig.result, strict: sig.strict, registration: sig,
                       component_id: sig.component_id, volatility: :immutable) { |*values| sig.kernel.call(values, types) }
    end

    def aggregate_initial(text, state, registry)
      return if !text || state.start_with?('any')
      return registry.type(state).parse(text) if registry.type?(state)
      return enum_cast(text, enum_type(state)) if enum_type(state)
      Types.cast(text, state)
    end

    def bind_transition_aggregate(d, registry)
      if d[:args].include?('any')
        raise Error.new('0A000', 'any aggregate parameter')
      end
      if d[:state].start_with?('any') && d[:args].none? { |t| t.start_with?('any') }
        raise Error.new('42P13', 'cannot determine transition data type')
      end
      functions = {}
      aggregate_functions(d).each do |key, types|
        f = transition_function(registry, d[key], types)
        if !%i[final moving_final].include?(key) && f.result != domain_param_type(types.first)
          raise Error.new('42804', 'transition function must return state type')
        end
        functions[key] = f
      end
      if d[:flags].anybits?(64) && (!functions[:final] || functions[:final].strict)
        raise Error.new('42P13', 'FINALFUNC_EXTRA needs a non-strict final function')
      end
      args = d[:args].map { |type| domain_param_type(type) }
      build = lambda do |prefix|
        step = functions.fetch(:"#{prefix}step")
        final = functions[:"#{prefix}final"]
        state = domain_param_type(d[:"#{prefix}state"])
        initial = aggregate_initial(d[:"#{prefix}initial"], state, registry)
        if step.strict && !d[:"#{prefix}initial"] && state != args.first
          raise Error.new('42P13', 'must not omit initial value')
        end
        TransitionAggregate.new(name: d[:name], definition: d, args: args, state: state, step: step,
                                final: final, result: final ? final.result : state, initial: initial,
                                retains: step.result.end_with?('[]') || step.result == 'anycompatiblearray' ||
                                  (step.is_a?(InternalFunction) && step.definition[:kernel] == 'text_concat'))
      end
      aggregate = build.call('')
      if d[:moving_step]
        moving = build.call('moving_')
        moving.inverse = functions[:inverse]
        if moving.inverse.strict != moving.step.strict || moving.result != aggregate.result
          raise Error.new('42P13', 'incompatible moving aggregate')
        end
        aggregate.moving = moving.freeze
      end
      aggregate.freeze
    end

    def transition_catalog_row(d)
      args = d[:args].join(', ')
      args = '*' if args.empty?
      if (n = d[:direct])
        args = [d[:args].take(n).join(', '), "ORDER BY #{d[:args].drop(n).join(', ')}"].reject(&:empty?).join(' ')
      end
      options = []
      names = Parser::AGG_OPTIONS.invert
      %i[step state final extra initial moving_step inverse moving_state moving_final moving_initial combine hypothetical].each do |key|
        name = names[key]
        next if key == :kernel
        if %i[extra hypothetical].include?(key)
          options << name.upcase if d[:flags].anybits?(key == :extra ? 64 : 32)
          next
        end
        next unless d[key]
        value = if %i[initial moving_initial].include?(key)
                  SQLRender.string(d[key])
                else
                  next if d[key].empty?
                  d[key]
                end
        options << "#{name.upcase} = #{value}"
      end
      sql = "CREATE AGGREGATE #{catalog_identifier(d[:name])}(#{args}) (#{options.join(', ')})"
      [d[:name], args, d[:step], d[:state], d[:final].empty? ? nil : d[:final], d[:initial], nil, sql]
    end

    def concrete_transition(agg, types)
      return agg unless agg.args.any? { |t| t.start_with?('any') }
      common = types.reject { |t| %w[unknown null].include?(t) }.reduce { |a, b| common_type(a, b) } || 'text'
      substitute = lambda do |type|
        case type
        when 'anyelement', 'anycompatible' then common
        when 'anyarray', 'anycompatiblearray' then "#{common}[]"
        else type
        end
      end
      bound = agg.dup
      bound.args = agg.args.map(&substitute)
      bound.state, bound.result = [agg.state, agg.result].map(&substitute)
      bound.initial = aggregate_initial(agg.definition[:initial], bound.state, host_registry)
      bound
    end

    def select_host_aggregate(name, types)
      found = super
      return concrete_transition(found, types) if found.is_a?(TransitionAggregate)
      return found if found
      generic = host_registry.aggregates.fetch(name, []).find do |agg|
        agg.is_a?(TransitionAggregate) && agg.args.size == types.size && agg.args.any? { |t| t.start_with?('any') }
      end
      concrete_transition(generic, types) if generic
    end

    def compile_host_aggregate(node, columns, &block)
      entries = host_registry.aggregates.fetch(node[:name], [])
      ordered = entries.select { |e| e.is_a?(TransitionAggregate) && e.direct }
      unless ordered.empty?
        direct = node[:args].reject { |a| a[:kind] == :star }
        unless node[:within_group]
          code = ordered.any? { |e| e.args.size == direct.size } ? '42809' : '42883'
          raise Error.new(code, 'ordered aggregate needs WITHIN GROUP')
        end
        raise Error.new('0A000', 'ordered window function') if node[:over]
        raise Error.new('42601', 'DISTINCT with WITHIN GROUP') if node[:distinct]
        keys = node[:within_group].map { |order| order[:expr] }
        if (direct + keys).any? { |arg| local_aggregate?(arg) }
          raise Error.new('42803', 'nested aggregate')
        end
        inputs = (direct + keys).map { |arg| compile(arg, columns) }
        agg = ordered.find do |entry|
          next unless entry.direct == direct.size && inputs.size == entry.args.size
          inputs.zip(entry.args).all? do |expr, type|
            type.start_with?('any') || host_slot_cost(expr, host_argument_kind(expr), type) ||
              (type == 'f64' && %w[i32 i64 decimal].include?(expr.type))
          end
        end
        raise Error.new('42883', 'ordered aggregate mismatch') unless agg
        agg = concrete_transition(agg, inputs.map(&:type))
        converted = inputs.zip(agg.args).map do |expr, type|
          next expr if expr.type == type
          Expression.new(kind: :host_conversion, type: type, args: [expr])
        end
        keys = converted.drop(direct.size)
        info = node.merge(aggregate_cache_id: node.object_id, host_aggregate: agg, direct_args: converted.take(direct.size),
                          aggregate_order: keys.zip(node[:within_group]), filter_expr: compile_boolean_value(node[:filter], columns))
        return Expression.new(kind: :call, type: agg.result, value: agg.name, args: keys, extra: info)
      end
      zero = entries.find { |e| e.is_a?(TransitionAggregate) && e.args.empty? }
      if zero && (node[:args].empty? || node[:args].first[:kind] == :star)
        raise Error.new('42809', 'use star for zero argument aggregate') if node[:args].empty? && !node[:star]
        expr = yield(node.merge(name: 'count'))
        expr.args, expr.type, expr.value = [], zero.result, zero.name
        expr.extra = expr.extra.merge(host_aggregate: zero, aggregate_cache_id: node.object_id, window_id: node.object_id)
        return expr
      end
      super
    end

    def call_transition(fn, values)
      charge_checked(fn.cost) unless fn.self_charged?
      if fn.is_a?(InternalFunction)
        fn.definition[:args].each_with_index do |type, i|
          domain_check(values[i], type) if domain_erase(type)
        end
      end
      value = fn.call(values)
      host_bind_lane(fn.result, value)
    end

    def host_fold_aggregate(expression, group)
      agg = expression.extra[:host_aggregate]
      return super unless agg.is_a?(TransitionAggregate)
      fold_transition_rows(expression, group, agg, aggregate_inputs(expression, group))
    end

    def fold_transition_rows(expression, group, agg, rows)
      state = agg.initial
      started = !state.nil?
      rows.each do |values|
        if agg.step.strict
          next if values.any?(&:nil?) || (started && state.nil?)
          unless started
            state, started = values.first, true
            next
          end
        end
        state = call_transition(agg.step, [state, *values])
        raise Error.new('22004', 'NULL moving transition result') if state.nil? && agg.inverse
      end
      finish_transition(expression, group, agg, state)
    end

    def moving_transition_allowed?(expr)
      nodes = expression_nodes(expr.args + [expr.extra[:filter_expr]].compact)
      nodes.none? do |node|
        %i[subquery exists array_query].include?(node.kind) ||
          node.kind == :call && PreparedSelect::STATEFUL_FUNCTIONS.include?(node.value) ||
          node.kind == :host_call && node.value.volatility == :volatile
      end
    end

    # Slide a contiguous frame. The inverse is not called for the final
    # contributing row. A refused inverse restarts the entire current frame.
    def slide_transition(expression, buffer, indices, values_at)
      agg = expression.extra.fetch(:host_aggregate)
      low = indices.first || 0
      high = indices.empty? ? low : indices.last + 1
      state, count, left, right = buffer.values_at(:state, :count, :left, :right)
      reset = !left || low < left || high < right || low > right
      unless reset
        left.upto(low - 1) do |i|
          charge_checked
          args = values_at.call(i)
          next if agg.inverse.strict && args.any?(&:nil?)
          count -= 1
          if count.zero?
            state = agg.initial
          else
            state = call_transition(agg.inverse, [state, *args])
            if state.nil?
              reset = true
              break
            end
          end
        end
      end
      state, count, right = agg.initial, 0, low if reset
      right.upto(high - 1) do |i|
        charge_checked
        args = values_at.call(i)
        next if agg.step.strict && args.any?(&:nil?)
        state = if agg.step.strict && count.zero? && state.nil?
                  args.first
                else
                  call_transition(agg.step, [state, *args])
                end
        raise Error.new('22004', 'NULL moving transition result') if state.nil?
        count += 1
      end
      buffer.merge!(state: state, count: count, left: low, right: high)
      finish_transition(expression, [], agg, state)
    end

    def finish_transition(expression, group, agg, state)
      if state.is_a?(ArrayValue) && agg.state.end_with?('[]') && state.element_type != agg.state.delete_suffix('[]')
        state = ArrayValue.new(state.to_a, element_type: agg.state.delete_suffix('[]'))
      end
      if (collation = agg.definition[:collation])
        raise Error.new('38004', 'immutable function cannot read collation') if collation == :immutable
        return expression.args.first.instance_variable_get(:@native_collation)&.name || 'C'
      end
      return host_bind_lane(agg.result, state) unless agg.final
      direct = Array(expression.extra[:direct_args]).map { |arg| evaluate(arg, group.first || [], group) }
      inputs = [state, *direct]
      inputs.concat(Array.new(agg.args.size - direct.length)) if agg.extra?
      return nil if agg.final.strict && inputs.any?(&:nil?)
      call_transition(agg.final, inputs)
    end
  end
end

module JedNative
  module TransitionBindings
    def resolve_expression(node, scope, wanted = nil)
      return super unless node.is_a?(Hash) && node[:kind] == :call
      entries = @engine.host_registry.aggregates[node[:name]]
      return super unless entries && entries.any? { |e| e.is_a?(TransitionAggregate) }
      nodes = node[:args].reject { |arg| arg[:kind] == :star } + Array(node[:within_group]).map { |order| order[:expr] }
      types = nodes.map { |arg| expression(arg, scope) }
      agg = @engine.select_host_aggregate(node[:name], types)
      agg ||= entries.find { |entry| entry.is_a?(TransitionAggregate) && entry.args.length == types.length }
      return super unless agg.is_a?(TransitionAggregate)
      expression(node[:filter], scope, 'boolean') if node[:filter]
      Array(node[:order_by]).each { |order| expression(order[:expr], scope) }
      window_expressions(node[:over], scope) if node[:over].is_a?(Hash)
      agg.result
    end
  end
end
