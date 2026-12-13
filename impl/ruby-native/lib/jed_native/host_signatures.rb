# frozen_string_literal: true

module JedNative
  # A registration owns the argument pattern. The compiled expression and
  # result use concrete types. Persisted dependencies name the registration.
  class HostSignature
    attr_reader :name, :args, :result, :names, :defaults, :variadic, :component_id, :strict, :kernel, :prepare

    def initialize(name, args:, returns:, component_id:, names: [], defaults: [], variadic: false, strict: true, prepare: nil, &kernel)
      @prepare = prepare
      @name, @args, @result = name.freeze, args.map(&:freeze).freeze, returns.freeze
      @names, @defaults, @variadic = names.map(&:freeze).freeze, defaults.map(&:freeze).freeze, variadic
      @component_id, @strict, @kernel = component_id.freeze, strict, kernel
      raise Error.new('22023', 'invalid signature') if !kernel || defaults.length > args.length ||
        (!names.empty? && (names.length != args.length || names.uniq.length != names.length))
      freeze
    end

    def dependency
      { name: name, arg_types: args, result: result, component_id: component_id, semantic_version: 0 }
    end

    def arrange(node, inputs)
      named = node[:arg_names] || []
      return if node[:variadic] && !@variadic
      return if @variadic && named.any? && !node[:variadic]
      if @variadic && !node[:variadic]
        return if inputs.length < args.length
        return [inputs, true]
      end
      return unless inputs.length.between?(args.length - defaults.length, args.length)
      ordered = Array.new(args.size)
      inputs.each_with_index do |input, i|
        pos = named[i] ? names.index(named[i]) : i
        return if !pos || ordered[pos]
        ordered[pos] = input
      end
      ordered.each_index do |i|
        next if ordered[i]
        offset = defaults.length - args.length + i
        return if offset.negative?
        ordered[i] = Expression.new(kind: :literal, type: args[i], value: defaults[offset])
      end
      [ordered, false]
    end
  end

  class Environment
    def register_signature(name, **opts, &block)
      signature = HostSignature.new(name, **opts, &block)
      old = @host.signatures.fetch(name, [])
      raise Error.new('42723', 'duplicate signature') if old.any? { |sig| sig.args == signature.args }
      with(host: @host.with(signatures: @host.signatures.merge(name => (old + [signature]).freeze)))
    end
  end

  module HostSignatures
    def host_function_name?(name) = host_registry.signatures.key?(name) || super

    def describe_host_argument(arg)
      type = arg.type
      if type.end_with?('[]')
        "#{type}<#{type.delete_suffix('[]')}>"
      elsif (element = Types::RANGES[type])
        "#{type}<#{element}>"
      elsif (enum = enum_type(type))
        "#{type}{#{enum.labels.map(&:first).join(',')}}"
      elsif (host = host_type(type))
        "#{type}@#{host.component_id}"
      else
        fields = if type == 'record'
                   arg.instance_variable_get(:@record_fields) ||
                     Array(arg.args).each_with_index.map { |a, i| { name: "f#{i + 1}", type: a.type } }
                 else
                   @types[type] || @tables.dig(type, :columns)
                 end
        return type unless fields.is_a?(Array)
        "#{type}(#{fields.map { |f| "#{f[:name]} #{f[:type]}" }.join(', ')})"
      end
    end

    def bind_host_signature(node, inputs, candidates = nil)
      name = node[:name]
      candidates ||= host_registry.signatures.fetch(name, [])
      matches = candidates.filter_map do |sig|
        arranged = sig.arrange(node, inputs)
        next unless arranged
        ordered, spread = arranged
        slots = sig.args.dup
        if spread
          slot = slots.pop
          element = { 'anyarray' => 'anyelement', 'anycompatiblearray' => 'anycompatible' }[slot] || slot.delete_suffix('[]')
          slots += [element] * (ordered.length - slots.length)
        end
        actual = ordered.map { |e| %i[string null].include?(host_argument_kind(e)) ? nil : e.type }
        generic = slots.any? { |slot| slot.start_with?('any', 'family:') }
        compatible = slots.each_index.filter_map do |i|
          next unless slots[i].start_with?('anycompatible')
          slots[i] == 'anycompatiblearray' ? actual[i]&.delete_suffix('[]') : actual[i]
        end
        begin
          common = compatible.reduce { |a, b| common_type(a, b) } || 'text'
        rescue Error
          next
        end
        related = slots.each_index.filter_map do |i|
          type = actual[i]
          next unless type
          case slots[i]
          when 'anyelement', 'anyenum' then type
          when 'anyarray' then type.delete_suffix('[]')
          when 'anyrange' then Types::RANGES[type]
          end
        end.uniq
        next if related.size > 1
        element = related.first
        score = 0
        targets = slots.each_with_index.map do |slot, i|
          type = actual[i]
          case slot
          when 'family:integer'
            type if Types::INTEGER_BITS.key?(type)
          when 'any'
            if node[:variadic] && i == slots.size - 1
              raise Error.new('42804', 'VARIADIC requires an array') unless type&.end_with?('[]')
            end
            type || 'text'
          when 'anycompatible' then common
          when 'anycompatiblearray' then "#{common}[]" if !type || type.end_with?('[]')
          when 'anyelement', 'anyenum', 'anyrange', 'anyarray'
            next if type && slot == 'anyarray' && !type.end_with?('[]')
            next if type && slot == 'anyrange' && !Types::RANGES.key?(type)
            next if type && slot == 'anyenum' && !enum_type(type)
            raise Error.new('42804', 'could not determine polymorphic type') unless element
            case slot
            when 'anyarray' then "#{element}[]"
            when 'anyrange' then Types::RANGES.key(element)
            else element
            end
          else
            next if !type && host_argument_kind(ordered[i]) == :string && Types::INTEGER_BITS.key?(slot) && !sig.variadic
            if type && type != slot
              next unless implicitly_reaches?(type, slot) && (!slot.end_with?('[]') || type.end_with?('[]'))
              score += FunctionCatalog::ARG_COERCIONS.fetch([type, slot], 1)
            end
            slot
          end
        end
        next if targets.include?(nil)
        result = case sig.result
                 when 'anyelement', 'anyenum' then element
                 when 'anycompatible' then common
                 when 'anycompatiblearray' then "#{common}[]"
                 when 'same_as_input' then targets.first
                 when 'promoted' then targets.reduce { |a, b| common_type(a, b) }
                 else sig.result
                 end
        [[spread ? 1 : 0, score, generic ? 1 : 0], sig, ordered, targets, result, spread]
      end
      raise Error.new('42883', "no matching signature of #{name}") if matches.empty?
      matches.sort_by!(&:first)
      raise Error.new('42725', "function #{name} is ambiguous") if matches.size > 1 && matches[0].first == matches[1].first
      _, sig, ordered, targets, result, spread = matches.first
      [sig, ordered, targets, result, spread]
    end

    def resolve_host_function(name, types)
      registration = host_registry.signatures[name]&.find { |sig| sig.args == types }
      registration || super
    end

    def prepare_host_argument(key, prepare, value)
      @host_prepared ||= {}.compare_by_identity
      return @host_prepared[key] if key && @host_prepared.key?(key)
      state = prepare.call(self, value)
      @host_prepared[key] = state if key
      state
    end

    def convert_signature_arguments(sig, ordered, targets, spread)
      converted = ordered.zip(targets).map do |arg, target|
        next arg if arg.type == target
        if arg.kind == :literal
          Expression.new(kind: :literal, type: target, value: cast_value(arg.value, target, source_type: arg.type))
        elsif registered_cast(arg.type, target)
          host_unify_conversion(arg, target)
        else
          Expression.new(kind: :host_conversion, type: target, args: [arg])
        end
      end
      if spread && sig.args.last != 'any'
        first = sig.args.size - 1
        type = "#{targets[first]}[]"
        converted = converted.take(first) + [Expression.new(kind: :array, type: type, args: converted.drop(first))]
      end
      converted
    end

    def compile_signature_call(node, inputs)
      sig, ordered, targets, result, spread = bind_host_signature(node, inputs)
      converted = convert_signature_arguments(sig, ordered, targets, spread)
      types = converted.map(&:type)
      descriptions = converted.map { |arg| describe_host_argument(arg) }
      explicit = !!node[:variadic]
      prepare_key = Object.new if sig.prepare && converted.last.kind == :literal
      fn = HostFunction.new(sig.name, args: types, returns: result, volatility: :immutable, cross_core: true,
                            component_id: sig.component_id, strict: sig.strict, registration: sig) do |*values|
        prepared = HostRegistry.engine.prepare_host_argument(prepare_key, sig.prepare, values.last) if sig.prepare
        sig.kernel.call(values, types, descriptions, explicit, prepared)
      end
      Expression.new(kind: :host_call, type: result, value: fn, args: converted)
    end

    def evaluate(expression, row, group = nil)
      if expression.kind == :host_conversion
        return cast_value(evaluate(expression.args.first, row, group), expression.type, source_type: expression.args.first.type)
      end
      super
    end

    def compile(node, columns)
      return super unless node[:kind] == :call && host_registry.signatures.key?(node[:name])
      args = (node[:args] || []).map { |arg| compile(arg, columns) }
      if internal_functions.fetch(node[:name], []).any? { |fn| fn.args == args.map(&:type) }
        return super
      end
      call = compile_signature_call(node, args)
      if node[:over] || node[:filter] || node[:within_group] || node[:distinct] || !Array(node[:order_by]).empty?
        raise Error.new('42809', 'scalar function cannot use aggregate clauses')
      end
      call
    end
  end

  module SignatureBindings
    def resolve_expression(node, scope, wanted = nil)
      return super unless node.is_a?(Hash) && node[:kind] == :call
      unless @engine.host_registry.signatures.key?(node[:name])
        if (fn = @engine.special_function(node))
          inputs = node[:args].map { |arg| binding_operand(arg, scope) }
          return @engine.special_function_arguments(node, fn, inputs)[3]
        end
        return super
      end
      inputs = (node[:args] || []).map { |arg| binding_operand(arg, scope) }
      return super if @engine.internal_functions.fetch(node[:name], []).any? { |f| f.args == inputs.map(&:type) }
      sig, ordered, targets, result, = @engine.bind_host_signature(node, inputs)
      node[:args].each_with_index do |arg, i|
        next unless arg[:kind] == :param
        next if sig.args[i] == 'any'
        index = ordered.index { |operand| operand.equal?(inputs[i]) }
        constrain(arg, targets[index])
      end
      result
    end
  end
end
