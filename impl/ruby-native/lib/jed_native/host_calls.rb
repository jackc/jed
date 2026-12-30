# frozen_string_literal: true

module JedNative
  # An argument of a call as resolution reads it. The kind is :unknown for a NULL or a parameter
  # without a type, :string, :integer or :decimal for a bare constant, and :typed otherwise.
  HostArgument = Struct.new(:type, :kind, :value) do
    def unknown? = kind == :unknown
    def string? = kind == :string
    def numeric? = kind == :integer || kind == :decimal

    def source
      case kind
      when :integer then [:integer_literal, value]
      when :decimal then [:decimal_literal]
      else [:typed, Types.base(type)]
      end
    end
  end

  # One candidate in the form a call gives it: its slots in the order of the call's arguments.
  # `params` names each argument's parameter, or is nil where they are the same; `spread` counts the
  # arguments that a VARIADIC parameter gathers.
  class HostCallForm
    attr_reader :entry, :slots, :params, :spread, :tier, :exact
    attr_accessor :ambiguous

    def initialize(entry, slots, tier:, params: nil, spread: 0)
      @entry, @slots, @tier, @params, @spread = entry, slots, tier, params, spread
      # Only a form of plain types takes part in the exact step; every other one is scored.
      @exact = spread.zero? && slots.all? { |slot| HostSlots.concrete_scalar?(slot) } &&
               entry.fixed_result? && HostSlots.concrete_scalar?(entry.result)
    end

    def parameter(index) = params ? params[index] : index

    # The form that `count` arguments give the routine, or nil when it does not take them so.
    def self.of(entry, count, names, variadic_keyword, tier)
      slots, arity = entry.args, entry.args.length
      if names&.any?
        return if entry.variadic || entry.names.empty? || count > arity || count + entry.defaults.length < arity
        params = names.each_with_index.map { |name, index| name ? entry.names.index(name) : index }
        return if params.include?(nil) || params.uniq.length != count
        return if (0...arity - entry.defaults.length).any? { |param| !params.include?(param) }
        return new(entry, params.map { |param| slots[param] }, tier: tier, params: params)
      end
      if variadic_keyword
        return unless entry.variadic && count == arity
        return new(entry, slots, tier: tier)
      end
      if entry.variadic && count >= arity
        element = HostSlots.spread_element(slots.last)
        spread = count - arity + 1
        return new(entry, slots[0...-1] + [element] * spread, tier: tier, spread: spread)
      end
      return new(entry, slots, tier: tier) if count == arity
      new(entry, slots.take(count), tier: tier) if count < arity && count + entry.defaults.length >= arity
    end

    # The forms of a call. Of two with the same slots the earlier component's stays, then the one
    # that takes the arguments as declared; two alike are ambiguous when chosen.
    def self.all(entries, count, names, variadic_keyword, tiers)
      forms = []
      entries.each do |entry|
        form = of(entry, count, names, variadic_keyword, tiers.fetch(entry.component)) or next
        index = forms.index { |other| other.slots == form.slots }
        if index.nil?
          forms << form
          next
        end
        other = forms[index]
        order = [form.tier, form.spread.zero? ? 0 : 1] <=> [other.tier, other.spread.zero? ? 0 : 1]
        if order.negative? then forms[index] = form
        elsif order.zero? then other.ambiguous = true
        end
      end
      forms
    end
  end

  # A candidate bound to a call's arguments: each argument's type after conversion (nil where the
  # call leaves it open), the registered cast that converts it, and the type variables.
  class HostBinding
    attr_reader :form, :targets, :casts, :unknown
    attr_accessor :score, :exact, :element, :range, :common, :literal

    # `literal` marks a choice of the unknown-argument pass, which has no cost to rank.
    def initialize(form, unknown)
      @form, @unknown, @literal = form, unknown, false
      @targets, @casts = Array.new(unknown.length), Array.new(unknown.length)
      @score = @exact = 0
    end
  end

  # How a call selects among host routines (arg-coercion.md §4, host-types.md §6.2): an exact
  # signature, then the cheapest conversions, then every bare string constant read as unknown.
  module HostCallResolution
    def host_call_argument(expression)
      type = expression.type
      return HostArgument.new(type, :unknown) if type.nil? || %w[unknown null].include?(type)
      if expression.kind == :literal && expression.extra.is_a?(Hash) && expression.extra[:untyped]
        value = expression.value
        return HostArgument.new(type, :decimal, value) if type == 'decimal'
        return HostArgument.new(type, :string, value) if value.is_a?(String)
        return HostArgument.new(type, :integer, value) if value.is_a?(Integer)
      end
      HostArgument.new(type, :typed)
    end

    # The binding a call selects, or nil when no candidate takes it.
    def select_host_call(name, forms, arguments, operator: nil)
      return if forms.empty?
      types = arguments.map(&:type)
      exact = forms.find { |form| form.exact && form.slots == types }
      binding = exact ? exact_host_binding(exact, types) : cheapest_host_call(name, forms, arguments, operator)
      if binding.nil? && arguments.any?(&:string?)
        binding = literal_host_call(name, forms, arguments, operator)
        binding&.literal = true
      end
      ambiguous_host_call(name) if binding&.form&.ambiguous
      binding
    end

    def exact_host_binding(form, types)
      binding = HostBinding.new(form, Array.new(types.length, false))
      types.each_with_index { |type, index| binding.targets[index] = type }
      binding
    end

    def cheapest_host_call(name, forms, arguments, operator = nil)
      bindings = forms.filter_map { |form| bind_host_form(form, arguments, false) }
      return if bindings.empty?
      low = bindings.map(&:score).min
      kept = bindings.select { |binding| binding.score == low }
      tier = kept.map { |binding| binding.form.tier }.min
      kept.select! { |binding| binding.form.tier == tier }
      narrow_host_calls(name, kept, arguments.map(&:unknown?), operator)
    end

    def literal_host_call(name, forms, arguments, operator = nil)
      unknown = arguments.map { |argument| argument.unknown? || argument.string? }
      forms.map(&:tier).uniq.sort.each do |tier|
        kept = forms.select { |form| form.tier == tier }.filter_map { |form| bind_host_form(form, arguments, true) }
        return narrow_host_calls(name, kept, unknown, operator) unless kept.empty?
      end
      nil
    end

    # PostgreSQL's func_select_candidate over tied candidates: the most exact matches where one is
    # generic, then the unknown positions by category and preferred type. An operator whose every
    # operand is unknown weighs the built-in operators of its symbol too.
    def narrow_host_calls(name, kept, unknown, operator)
      if kept.length > 1 && kept.any? { |binding| !binding.form.exact }
        most = kept.map(&:exact).max
        kept = kept.select { |binding| binding.exact == most }
      end
      rivals = operator && unknown.all? ? builtin_operator_slots(operator, unknown.length) : []
      return kept.first if kept.length == 1 && rivals.empty?
      rows = kept.map { |binding| binding.form.slots.map { |slot| host_slot_category(slot) } } + rivals
      index = pick_host_category(rows, unknown)
      ambiguous_host_call(name) if index.nil? || index >= kept.length
      kept[index]
    end

    def pick_host_category(rows, unknown)
      wanted = unknown.each_index.select { |index| unknown[index] }.to_h do |index|
        column = rows.map { |row| row[index] }
        names = column.map(&:first).uniq
        category = names.include?('S') ? 'S' : names.first
        return if names.length > 1 && category != 'S'
        [index, [category, column.any? { |name, preferred| name == category && preferred }]]
      end
      kept = rows.each_index.select do |row|
        wanted.all? { |index, (category, preferred)| rows[row][index][0] == category && (!preferred || rows[row][index][1]) }
      end
      kept.first if kept.length == 1
    end

    def host_slot_category(slot)
      return ['P', false] if HostSlots.polymorphic?(slot)
      family = HostSlots.family(slot)
      type_category(family ? HostSlots::FAMILY_DEFAULTS.fetch(family) : slot)
    end

    def builtin_operator_slots(symbol, count)
      (FunctionCatalog::OPERATOR_SLOTS[symbol] || []).select { |slots| slots.length == count }.map do |slots|
        slots.map { |slot| slot.start_with?('any') ? ['P', false] : type_category(HostSlots::FAMILY_DEFAULTS.fetch(slot, slot)) }
      end
    end

    def ambiguous_host_call(name)
      raise Error.new('42725', "function #{name} is not unique",
                      hint: 'Could not choose a best candidate function. You might need to add explicit type casts.')
    end

    # Binds a form to the arguments, or nil. In the constant retry every typed argument fills its
    # slot as it is.
    def bind_host_form(form, arguments, retrying)
      slots = form.slots
      unknown = arguments.each_with_index.map do |argument, index|
        argument.unknown? || argument.string? && (retrying || HostSlots.polymorphic?(slots[index]) && slots[index] != 'any')
      end
      binding = HostBinding.new(form, unknown)
      fits = arguments.each_with_index.all? do |argument, index|
        slot = slots[index]
        next true if HostSlots.polymorphic?(slot) && slot != 'any'
        if unknown[index]
          next !argument.string? || host_literal_fits?(slot)
        end
        if slot == 'any'
          binding.targets[index] = argument.type
          next true
        end
        cost, target, cast = host_slot_conversion(slot, argument)
        next false if cost.nil? || retrying && cost.positive? && !(argument.numeric? && form.exact)
        binding.score += cost
        binding.targets[index], binding.casts[index] = target, cast
        binding.exact += 1 if cost.zero? && cast.nil?
        true
      end
      binding if fits && bind_exact_family(binding, arguments) && bind_common_family(binding, arguments, retrying)
    end

    # Whether a bare string constant can be read as a value of the slot.
    def host_literal_fits?(slot)
      !HostSlots.family(slot) && !Types::INTEGER_BITS.key?(slot) && !%w[f32 f64 decimal boolean].include?(slot)
    end

    # What a typed argument costs in a slot, the type it takes there, and the registered cast that
    # converts it; nil when nothing does.
    def host_slot_conversion(slot, argument)
      type = argument.type
      if (family = HostSlots.family(slot))
        members = HostSlots::FAMILY_MEMBERS.fetch(family)
        return [0, type] if members.include?(type)
        if host_type?(type)
          casts = members.filter_map { |member| implicit_host_cast(type, member) }
          return casts.length == 1 ? [casts.first.cost, casts.first.target, casts.first] : nil
        end
        return ArgCoercion.cheapest(argument.source) { |to| members.include?(to) }
      end
      return [0, slot] if type == slot
      cast = implicit_host_cast(type, slot)
      return [cast.cost, slot, cast] if cast
      return if host_type?(type) || host_type?(slot)
      if slot.end_with?('[]')
        return unless type.end_with?('[]')
        element = slot.delete_suffix('[]')
        found = ArgCoercion.cheapest([:typed, type.delete_suffix('[]')]) { |to| to == element }
        return found && [found.first, slot]
      end
      ArgCoercion.cheapest(argument.source) { |to| to == slot }
    end

    def implicit_host_cast(source, target)
      cast = registered_cast(source, target)
      cast if cast&.context == :implicit
    end

    # PostgreSQL's check_generic_type_consistency. A numeric constant beside a typed argument takes
    # that argument's type.
    def bind_exact_family(binding, arguments)
      slots, constants, enum = binding.form.slots, [], false
      slots.each_with_index do |slot, index|
        next unless HostSlots::EXACT_FAMILY.include?(slot)
        enum ||= slot == 'anyenum'
        next if binding.unknown[index]
        type = arguments[index].type
        element = case slot
                  when 'anyarray' then type.end_with?('[]') ? type.delete_suffix('[]') : nil
                  when 'anyrange' then Types::RANGES[type]
                  else type
                  end
        return false unless element
        if arguments[index].numeric? && %w[anyelement anyenum].include?(slot)
          constants << index
          next
        end
        return false if binding.element && binding.element != element || slot == 'anyrange' && binding.range && binding.range != type
        binding.element = element
        binding.range = type if slot == 'anyrange'
        binding.targets[index] = type
      end
      constants.each do |index|
        binding.element ||= arguments[index].type
        cost = host_constant_cost(arguments[index], binding.element) or return false
        binding.score += cost
        binding.targets[index] = binding.element
      end
      !enum || binding.element.nil? || !enum_type(binding.element).nil?
    end

    def host_constant_cost(argument, type)
      return 0 if argument.type == type
      ArgCoercion.cheapest(argument.source) { |to| to == type }&.first
    end

    def bind_common_family(binding, arguments, retrying)
      slots = binding.form.slots
      positions = slots.each_index.select { |index| HostSlots::COMMON_FAMILY.include?(slots[index]) && !binding.unknown[index] }
      return true if positions.empty?
      return false if positions.any? { |index| slots[index] == 'anycompatiblearray' && !arguments[index].type.end_with?('[]') }
      constants, typed = positions.partition { |index| slots[index] == 'anycompatible' && arguments[index].numeric? }
      own = ->(index) { slots[index] == 'anycompatiblearray' ? arguments[index].type.delete_suffix('[]') : arguments[index].type }
      common = typed.map(&own).reduce { |left, right| common_type(left, right) }
      constants.each do |index|
        common ||= arguments[index].type
        common = common_type(common, arguments[index].type) unless host_constant_cost(arguments[index], common)
      end
      binding.common = common
      positions.each do |index|
        cost = common_conversion_cost(arguments[index], own.call(index), common)
        return false if cost.nil? || retrying && cost.positive?
        binding.score += cost
        binding.targets[index] = slots[index] == 'anycompatiblearray' ? "#{common}[]" : common
      end
      true
    rescue Error => error
      raise unless %w[42804 42846].include?(error.sqlstate)
      false
    end

    def common_conversion_cost(argument, from, to)
      return 0 if from == to
      return implicit_host_cast(from, to)&.cost if host_type?(from) || host_type?(to)
      source = from == argument.type ? argument.source : [:typed, Types.base(from)]
      ArgCoercion.cheapest(source) { |type| type == to }&.first || 0
    end

    # The types a call's open positions adopt, and its result. A parameter in an "any" slot stays
    # open; `parameters` marks those positions.
    def settle_host_binding(binding, parameters = [])
      slots = binding.form.slots
      if binding.element.nil? && (slots & HostSlots::EXACT_FAMILY).any?
        raise Error.new('42804', 'could not determine polymorphic type because input has type unknown')
      end
      binding.common ||= 'text' if (slots & HostSlots::COMMON_FAMILY).any?
      slots.each_with_index do |slot, index|
        next if binding.targets[index]
        binding.targets[index] = case slot
                                 when 'anyelement', 'anyenum' then binding.element
                                 when 'anyarray' then host_array_type(binding.element)
                                 when 'anycompatible' then binding.common
                                 when 'anycompatiblearray' then host_array_type(binding.common)
                                 when 'anyrange'
                                   binding.range || raise(Error.new('42804', 'could not determine polymorphic type anyrange because input has type unknown'))
                                 when 'any' then parameters[index] ? nil : 'text'
                                 else
                                   family = HostSlots.family(slot)
                                   family ? HostSlots::FAMILY_DEFAULTS.fetch(family) : slot
                                 end
      end
      host_result_type(binding)
    end

    def host_array_type(element)
      raise Error.new('42704', "could not find array type for data type #{element}") if element.end_with?('[]')
      "#{element}[]"
    end

    def host_result_type(binding)
      entry = binding.form.entry
      if (position = HostSlots.input_position(entry.result))
        return host_parameter_types(binding)[position]
      end
      # array_agg stacks an array argument.
      if entry.is_a?(AggregateDefinitions::KernelAggregate) && entry.result == 'anyarray' && binding.element.end_with?('[]')
        return binding.element
      end
      return host_slot_type(binding, entry.result) unless entry.result == 'promoted'
      slots = binding.form.slots
      slots.each_index.select { |index| HostSlots.family(slots[index]) }.map { |index| binding.targets[index] }.reduce { |a, b| common_type(a, b) }
    end

    # A result's or an aggregate state's type under the call's type variables.
    def host_slot_type(binding, slot)
      case slot
      when 'anyelement', 'anyenum' then binding.element
      when 'anyarray' then host_array_type(binding.element)
      when 'anyrange' then binding.range
      when 'anycompatible' then binding.common
      when 'anycompatiblearray' then host_array_type(binding.common)
      else slot
      end
    end

    # The type of each parameter, a VARIADIC one's array included. A VARIADIC "any" parameter has a
    # type for each of its arguments.
    def host_parameter_types(binding)
      form, targets = binding.form, binding.targets
      if form.spread.positive?
        return targets.dup if form.entry.args.last == 'any'
        fixed = targets.length - form.spread
        return targets.take(fixed) + [host_array_type(targets[fixed])]
      end
      types = form.entry.args.map { |slot| HostSlots.generic?(slot) ? nil : slot }
      targets.each_with_index { |type, index| types[form.parameter(index)] = type }
      types
    end

    # The call's arguments in parameter order, converted, with a VARIADIC parameter's gathered into
    # its array and omitted parameters at their defaults.
    def convert_host_arguments(binding, arguments)
      form = binding.form
      converted = arguments.each_with_index.map { |argument, index| convert_host_argument(argument, binding, index) }
      if form.spread.positive?
        return converted if form.entry.args.last == 'any'
        fixed = converted.length - form.spread
        type = host_array_type(binding.targets[fixed])
        return converted.take(fixed) + [Expression.new(kind: :array, type: type, args: converted.drop(fixed))]
      end
      ordered = Array.new(form.entry.args.length)
      converted.each_with_index { |argument, index| ordered[form.parameter(index)] = argument }
      offset = ordered.length - form.entry.defaults.length
      ordered.each_index { |param| ordered[param] ||= form.entry.default_expression(self, param - offset, form.entry.args[param]) }
      ordered
    end

    def convert_host_argument(argument, binding, index)
      target = binding.targets[index]
      if binding.unknown[index]
        return argument if target.nil?
        return host_constant(argument, target) if argument.kind == :literal && !argument.value.nil?
        argument.type = target
        return argument
      end
      convert_host_value(argument, target, binding.casts[index], scalar: binding.form.exact)
    end

    # A typed argument as its parameter's type. In a form of plain types a conversion to float is a
    # cast node; elsewhere the call converts the value itself (arg-coercion.md §4).
    def convert_host_value(argument, target, cast, scalar:)
      return argument if argument.type == target
      return host_cast_expression(cast, argument, target, false, nil) if cast
      if argument.kind == :literal && argument.extra.is_a?(Hash) && argument.extra[:untyped] && target != 'decimal'
        return host_constant(argument, target)
      end
      source = Types.base(argument.type)
      if target == 'text' && source == 'bpchar' ||
         %w[f32 f64].include?(target) && scalar && (Types::INTEGER_BITS.key?(source) || source == 'decimal')
        return Expression.new(kind: :cast, type: target, args: [argument], extra: { kind: :cast, type: target, implicit: true })
      end
      return host_unify_conversion(argument, target) if host_involved?(argument.type) || host_involved?(target)
      conversion = Expression.new(kind: :host_conversion, type: target, args: [argument])
      if argument.kind == :literal && !array_conversion?(conversion)
        value = cast_value(argument.value, target, source_type: argument.type)
        return Expression.new(kind: :literal, type: target, value: value, extra: { kind: :literal })
      end
      conversion
    end

    # A conversion of an array's elements is an array cast, which never folds and charges nothing.
    # Integers of another width are the same values.
    def array_conversion?(conversion)
      type = conversion.type.to_s
      type.end_with?('[]') && !Types::INTEGER_BITS.key?(type.delete_suffix('[]'))
    end

    def host_constant(argument, target)
      host = host_type(target)
      value = argument.value
      raise Error.new('42804', "cannot read an untyped literal as type #{target}") if value.is_a?(String) && target == 'record'
      if value.is_a?(String) && host&.session_read&.call(value)
        return Expression.new(kind: :literal, type: target, value: host.parse(value), extra: { kind: :literal, session_input: true })
      end
      Expression.new(kind: :literal, type: target, value: cast_value(value, target, source_type: argument.type), extra: { kind: :literal })
    end

    # --- scalar calls ---------------------------------------------------------------------------

    def host_function_name?(name) = !host_functions_named(name).empty?

    def host_call_forms(name, count, names, variadic_keyword)
      entries = host_functions_named(name)
      HostCallForm.all(entries, count, names, variadic_keyword, host_registry.tiers)
    end

    # The parse checks of named notation (42601), and the clauses only an aggregate takes (42809).
    def check_host_call_clauses(node)
      name, names = node[:name], node[:arg_names] || []
      seen = []
      names.each do |given|
        raise Error.new('42601', 'positional argument cannot follow named argument') if given.nil? && seen.any?
        next if given.nil?
        raise Error.new('42601', "argument name \"#{given}\" used more than once") if seen.include?(given)
        seen << given
      end
      clause = if node[:distinct] then 'DISTINCT'
               elsif !(node[:order_by] || []).empty? then 'ORDER BY'
               elsif node[:filter] then 'FILTER'
               end
      raise Error.new('42809', "#{clause} specified, but #{name} is not an aggregate function") if clause
    end

    # f(*) is a call of f(): 42883 where no function of the name takes no argument.
    def refuse_star_call(name)
      if host_call_forms(name, 0, nil, false).empty?
        raise Error.new('42883', "function #{name}() does not exist", hint: FUNCTION_NO_MATCH_HINT)
      end
      raise Error.new('42809', "#{name}(*) specified, but #{name} is not an aggregate function")
    end

    FUNCTION_NO_MATCH_HINT = 'No function matches the given name and argument types. You might need to add explicit type casts.'

    # The host function a call selects, or nil where the built-in functions of the name keep it
    # (arg-coercion.md §4). A name with its own resolver is tried there first, by the caller.
    def host_function_binding(node, arguments)
      name, types = node[:name], arguments.map(&:type)
      forms = host_call_forms(name, arguments.length, node[:arg_names], node[:variadic])
      return if forms.empty?
      if FunctionCatalog::SIGNATURES.key?(name) && !node[:variadic] && !node[:arg_names]&.any?
        return if builtin_function_signature?(name, types)
        exact = forms.find { |form| form.exact && form.slots == types }
        return select_host_call(name, [exact], arguments) if exact
        builtin = builtin_coercion(node, arguments, types)
        host = cheapest_host_call(name, forms, arguments)
        return if builtin && (host.nil? || builtin.score <= host.score)
        if host.nil?
          return if builtin_literal_match?(node, types)
          host = literal_host_call(name, forms, arguments)
        end
        ambiguous_host_call(name) if host&.form&.ambiguous
        return host
      end
      select_host_call(name, forms, arguments)
    end

    def builtin_coercion(node, arguments, types)
      return unless ArgCoercion.eligible?(node)
      sources = arguments.map { |argument| argument.unknown? ? [:unknown] : argument.source }
      ArgCoercion.select(node[:name], sources, types)
    end

    def builtin_literal_match?(node, types)
      return false unless FunctionResolution.needed?(node)
      FunctionResolution.targets(node, types)
      true
    rescue Error => error
      error.sqlstate != '42883'
    end

    def missing_host_function(node, types, candidates = host_functions_named(node[:name]))
      name = node[:name]
      known = candidates.flat_map(&:names)
      unknown = (node[:arg_names] || []).compact.find { |given| !known.include?(given) }
      raise Error.new('42883', "function #{name} has no parameter named \"#{unknown}\"", hint: FUNCTION_NO_MATCH_HINT) if unknown
      raise Error.new('42883', "function #{name}(#{types.join(', ')}) does not exist", hint: FUNCTION_NO_MATCH_HINT)
    end

    # Names a built-in resolver of its own types: it runs first, and the host functions of the name
    # take the calls it declines (extensibility.md §4.2).
    def resolver_routed?(name) = FunctionCatalog::HAND_RESOLVED.include?(name) || ArgCoercion::ROUTED.include?(name) || !FunctionCatalog::SIGNATURES.key?(name) && builtin_function_name?(name)

    DECLINED_STATES = %w[42883 42804 42725].freeze

    def compile(node, columns)
      unless node.is_a?(Hash) && node[:kind] == :call && host_function_name?(node[:name]) && !Functions.aggregate_call?(node)
        return super
      end
      name, args = node[:name], node[:args] || []
      check_host_call_clauses(node)
      builtin = builtin_function_name?(name)
      if args.first&.dig(:kind) == :star
        return super if builtin
        refuse_star_call(name)
      end
      compiled = args.map { |arg| compile(arg, columns) }
      # Resolution can compile a call again: anything but a leaf passes on compiled.
      kept = args.each_with_index.map do |arg, index|
        host_resolve_operand?(arg) ? { kind: :resolved_expression, expression: compiled[index] } : arg
      end
      routed = resolver_routed?(name)
      if routed
        begin
          return super(node.merge(args: kept), columns)
        rescue Error => error
          raise unless DECLINED_STATES.include?(error.sqlstate)
          declined = error
        end
      end
      binding = host_function_binding(node, compiled.map { |expression| host_call_argument(expression) })
      unless binding
        raise declined if declined
        return super(node.merge(args: kept), columns) if builtin
        missing_host_function(node, compiled.map(&:type))
      end
      raise Error.new('42809', "OVER specified, but #{name} is not a window function nor an aggregate function") if node[:over]
      raise Error.new('42809', "WITHIN GROUP specified, but #{name} is not an ordered-set aggregate function") if node[:within_group]
      build_host_call(binding, compiled, variadic: node[:variadic])
    end

    # The window function or set-returning function that a call selects.
    def bind_host_routine(node, inputs, candidates)
      arguments = inputs.map { |input| host_call_argument(input) }
      forms = HostCallForm.all(candidates, arguments.length, node[:arg_names], node[:variadic], host_registry.tiers)
      select_host_call(node[:name], forms, arguments) || missing_host_function(node, inputs.map(&:type), candidates)
    end

    # The call expression of a selected binding: its converted arguments, and the function as this
    # call binds it.
    def build_host_call(binding, arguments, variadic: false, operator: nil)
      entry = binding.form.entry
      result = settle_host_binding(binding)
      if variadic && entry.args.last == 'any' && !binding.targets.last&.end_with?('[]')
        raise Error.new('42804', 'VARIADIC argument must be an array')
      end
      inputs = arguments.map { |argument| argument.instance_variable_get(:@native_collation) }
      collation = CollationRules.combine(inputs)
      converted = coerce_domain_arguments(entry, convert_host_arguments(binding, arguments))
      function = bind_host_entry(entry, converted, result, variadic, collation)
      extra = operator && { operator: operator }
      if extra && entry.is_a?(HostOperator)
        extra.merge!(operator_left: entry.left, operator_right: entry.right, commutator: entry.commutator, restrict: entry.restrict)
      end
      call = Expression.new(kind: :host_call, type: result, value: function, args: converted, extra: extra)
      call.instance_variable_set(:@native_collation, collation) if collation
      call
    end

    # An argument of a domain-typed parameter is coerced to the domain: its base type and modifier,
    # then its checks (builtin-registration.md D12).
    def coerce_domain_arguments(entry, arguments)
      return arguments if @domains.empty?
      types = case entry = entry.is_a?(HostOperator) ? entry.function : entry
              when InternalFunction, TransitionAggregate then entry.definition[:args]
              when AggregateDefinitions::KernelAggregate then aggregate_definitions.find { |d| d[:key] == entry.key }[:args]
              else return arguments
              end
      arguments.each_with_index.map do |argument, index|
        type, modifier, use = domain_erase(types[index])
        next argument if use.nil? || argument.kind == :domain_check && argument.extra[:parameter_default]
        column = { type: type, type_mod: modifier, nullable: true }
        Expression.new(kind: :domain_check, type: argument.type, value: use, args: [argument], extra: { charge: false, assign: column })
      end
    end

    def bind_host_entry(entry, arguments, result, variadic, collation)
      prepares = (entry.is_a?(HostOperator) ? entry.function : entry).prepare
      constants = arguments.map { |argument| argument.kind == :literal ? [argument.value, true] : nil } if prepares
      bind_host_types(entry, arguments.map(&:type), result, variadic: variadic, collation: collation, constants: constants, arguments: arguments)
    end

    def bind_host_types(entry, types, result, collation: nil, variadic: false, constants: nil, arguments: [])
      entry = entry.function if entry.is_a?(HostOperator)
      return entry.for_types(self, types, result) if entry.is_a?(InternalFunction)
      return entry unless entry.context || entry.generic?
      collation ||= 'C' if types.any? { |type| COLLATABLE_SLOTS.include?(type) }
      infos = types.each_with_index.map { |type, index| host_type_info(type, arguments[index] && argument_record_fields(arguments[index])) } if entry.context
      entry.for_call(HostCall.new(types, result, infos: infos, result_info: infos && host_type_info(result), variadic: !!variadic,
                                  collation: collation, constants: constants))
    end
    COLLATABLE_SLOTS = %w[text bpchar text[] bpchar[]].freeze

    # `fields`: a record's, which its type does not name.
    def host_type_info(type, fields = nil)
      if type.end_with?('[]')
        return HostTypeInfo.new(name: type, element: host_type_info(type.delete_suffix('[]'), fields))
      end
      element = Types::RANGES[type]
      host = host_type(type)
      fields = @types[type] || @tables.dig(type, :columns) unless type == 'record'
      described = fields.map { |field| [field[:name], host_type_info(field[:type], field[:record_fields])] } if fields.is_a?(Array) && !host && !element
      HostTypeInfo.new(name: type, element: element && host_type_info(element), labels: enum_type(type)&.labels&.map(&:first),
                       fields: described, component_id: host&.component_id)
    end

    def argument_record_fields(argument)
      known = argument.instance_variable_get(:@record_fields)
      return known if known || !%i[row array].include?(argument.kind)
      return argument.args.filter_map { |element| argument_record_fields(element) }.first if argument.kind == :array
      argument.args.each_with_index.map { |value, index| { name: "f#{index + 1}", type: value.type, record_fields: argument_record_fields(value) } }
    end
  end

  # The typing pass over the same resolution.
  module HostCallBindings
    def resolve_expression(node, scope, wanted = nil)
      unless node.is_a?(Hash) && node[:kind] == :call && @engine.host_function_name?(node[:name]) && !Functions.aggregate_call?(node)
        return super
      end
      name, args = node[:name], node[:args] || []
      @engine.check_host_call_clauses(node)
      builtin = @engine.builtin_function_name?(name)
      if args.first&.dig(:kind) == :star
        return super if builtin
        @engine.refuse_star_call(name)
      end
      if @engine.resolver_routed?(name)
        begin
          return super
        rescue Error => error
          raise unless HostCallResolution::DECLINED_STATES.include?(error.sqlstate)
          declined = error
        end
      end
      arguments = args.map { |arg| @engine.host_call_argument(binding_operand(arg, scope)) }
      binding = @engine.host_function_binding(node, arguments)
      unless binding
        raise declined if declined
        return super if builtin
        @engine.missing_host_function(node, arguments.map(&:type))
      end
      settle_host_call(binding, args)
    end

    # Constrains the call's parameters to the types their slots take; answers the result type.
    def settle_host_call(binding, args)
      open = args.map { |arg| arg[:kind] == :param }
      result = @engine.settle_host_binding(binding, open)
      args.each_with_index do |arg, index|
        constrain(arg, binding.targets[index]) if open[index] && binding.unknown[index] && binding.targets[index]
      end
      result
    end
  end

  # The call notation of a stored definition's parameters.
  module DefinitionNotation
    def self.read(definition)
      params = definition[:params]
      names = params.map { |param| param[:name] }
      [names.any? ? names.freeze : [].freeze, params.select { |param| param[:default] }.freeze, !!params.last&.dig(:variadic)]
    end
  end

  # A window function or a set-returning function that a host registers.
  class HostSignature
    include HostRoutine

    attr_reader :name, :args, :result, :names, :defaults, :variadic, :component, :component_id, :strict, :kernel, :prepare

    def initialize(name, args:, returns:, component_id: nil, names: [], defaults: [], variadic: false, strict: true, prepare: nil, &kernel)
      @name = String(name).dup.freeze
      normalize_signature(args, returns, names, defaults, variadic)
      @component, @component_id, @strict, @prepare, @kernel = '', component_id.freeze, strict, prepare, kernel
      raise Error.new('22023', 'a host routine needs a kernel') unless kernel
      freeze
    end

    # The routine under a definition's name and call notation (CREATE FUNCTION).
    def for_definition(definition)
      copy = dup
      copy.adopt_definition(definition)
      copy
    end

    def default_expression(engine, index, type)
      @definition ? engine.compile_parameter_default(defaults[index]) : super
    end

    protected

    def adopt_component(component)
      @component = component
      freeze
    end

    def adopt_definition(definition)
      @definition, @name, @component = definition, definition[:name], :database
      @names, @defaults, @variadic = DefinitionNotation.read(definition)
      freeze
    end
  end
end
