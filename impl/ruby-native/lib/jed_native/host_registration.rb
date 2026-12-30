# frozen_string_literal: true

module JedNative
  # Registration of host types, casts, operators and GiST opclasses on the immutable Environment
  # (spec/design/host-types.md §2, §5.2, §6, §7). Each call returns a new Environment.
  module HostTypeRegistration
    OVERLOADABLE_OPERATORS = FunctionCatalog::OVERLOADABLE_OPERATORS
    PREDICATE_OPERATORS = FunctionCatalog::HOST_PREDICATE_OPERATORS
    CLOSED_OPERATORS = %w[= <> != < > <= >= ~* !~ !~* ~~* !~~ !~~*].freeze
    BUILTIN_SCALARS = TypeDirectory::PRELOADED.keys.freeze

    def register_type(type)
      raise Error.new('22023', 'expected HostType') unless type.is_a?(HostType)
      name = type.name
      unless name.b.match?(/\A[a-z_][a-z0-9_]*\z/) && name.bytesize <= 63
        raise Error.new('42602', "invalid host type name \"#{name}\"")
      end
      if HOST_RESERVED_TYPE_NAMES.include?(name) || Types::RANGES.key?(name) || HostSlots.polymorphic?(name)
        raise Error.new('42710', "type \"#{name}\" already exists")
      end
      raise Error.new('42710', "type \"#{name}\" already exists") if @host.type?(name)
      raise Error.new('22023', "host type #{name}: an empty component id") if type.component_id.empty?
      unless type.version.is_a?(Integer) && type.version.between?(0, 0xFFFF_FFFF)
        raise Error.new('22023', "host type #{name}: version must fit u32")
      end
      raise Error.new('22023', "host type #{name}: missing input or output") unless (type.input || type.session_input) && type.output
      category = type.category
      unless category.is_a?(String) && category.bytesize == 1 && category.ord.between?(0x20, 0x7E)
        raise Error.new('22023', "host type #{name}: invalid category #{category.inspect}")
      end
      if (type.custom_key? || !type.comparable?) && type.cls != TypeDirectory::CLASS_VARBYTES
        raise Error.new('22023', "host type #{name}: a custom key or not comparable needs class varbytes")
      end
      raise Error.new('22023', "host type #{name}: both a custom key and not comparable") if type.custom_key? && !type.comparable?
      if type.typmod_in || type.typmod_out || type.typmod_apply || type.class_rule
        if type.cls == TypeDirectory::CLASS_BOOL
          raise Error.new('22023', "host type #{name}: a bool class takes no type modifier")
        end
        unless type.typmod_in && type.typmod_out && type.typmod_apply
          raise Error.new('22023', "host type #{name}: a type modifier needs in, out and apply")
        end
        if type.class_rule && (type.custom_key? || !type.comparable?)
          raise Error.new('22023', "host type #{name}: a class rule needs the class's own equality, order and key")
        end
      end
      with(host: placed_component(@host.with(types: @host.types.merge(name => type), owners: @host.owners.merge(name => @scope))))
    end

    def host_type_known?(name)
      name = Types.normalize(name)
      BUILTIN_SCALARS.include?(name) || @host.type?(name)
    end

    # A cast or an operator class belongs to the component that registered its type.
    def owns_type?(name) = @host.owners[name] == @scope

    def check_type_owner(type)
      raise Error.new('42501', "must be owner of type #{type.name}") unless owns_type?(type.name)
    end

    def register_cast(source, target, function_name, context = :explicit, cost: nil)
      source, target = Types.normalize(source), Types.normalize(target)
      context = context.to_sym
      raise Error.new('22023', "invalid cast context #{context}") unless %i[explicit assignment implicit].include?(context)
      [source, target].each do |name|
        raise Error.new('42704', "type \"#{name}\" does not exist") unless host_type_known?(name)
      end
      unless owns_type?(source) || owns_type?(target)
        raise Error.new('42501', "must be owner of type #{source} or type #{target}")
      end
      raise Error.new('42P17', 'source and target data types are the same') if source == target
      if !cost.nil? && (context != :implicit || !cost.is_a?(Integer) || cost < 1)
        raise Error.new('22023', 'expected a positive cost on an implicit cast')
      end
      function = @functions.find { |entry| entry.name == function_name && entry.args == [source] && entry.result == target }
      raise Error.new('42883', "function #{function_name}(#{source}) returning #{target} does not exist") unless function
      # A cast runs for each value, with no call to prepare.
      raise Error.new('0A000', "function #{function_name}: a cast function takes no prepare hook") if function.prepare
      raise Error.new('42710', "cast from type #{source} to type #{target} already exists") if @host.cast(source, target)
      cast = HostCast.new(source: source, target: target, function: function, context: context, cost: cost || 10).freeze
      with(host: placed_component(@host.with(casts: @host.casts.merge([source, target] => cast))))
    end

    def register_kernel_cast(source, target, kernel, context = :explicit, cost: nil)
      source, target = Types.normalize(source), Types.normalize(target)
      slots = [source, target].map do |type|
        host = @host.type(type)
        host ? HostType.layout_name(host.cls, host.width) : FunctionCatalog::KERNEL_CLASSES[type]
      end
      unless slots.all? { |slot| %w[int16 int32 int64].include?(slot) } && kernel == slots.join('_to_')
        raise Error.new('22023', 'integer conversion kernel does not match cast')
      end
      target_type = @host.type(target)
      fn = ConversionKernel.new(kernel, args: [source], returns: target, volatility: :immutable, cross_core: true,
                                component_id: kernel) do |v|
        n = v.is_a?(HostValue) ? v.int : v
        target_type ? target_type.value(target_type.check_lane(n)) : Types.check_integer(n, target)
      end
      with(functions: @functions + [fn.registered_in(@scope)]).register_cast(source, target, kernel, context, cost: cost).with(functions: @functions)
    end

    # A commutator or a negator names an operator registered before, which takes the link back
    # (host-types.md §6.1).
    def register_operator(symbol, function_name, left, right, commutator: nil, negator: nil, restrict: :opaque)
      symbol, commutator, negator = symbol.to_s, commutator&.to_s, negator&.to_s
      left, right = Types.normalize(left), Types.normalize(right)
      env = add_operator(symbol, function_name, left, right, commutator: commutator, negator: negator, restrict: restrict)
      operators = env.host.operators
      operators = link_operator(operators, :commutator, commutator, right, left, symbol) if commutator && !(commutator == symbol && left == right)
      operators = link_operator(operators, :negator, negator, left, right, symbol) if negator
      env.with(host: env.host.with(operators: operators))
    end

    def register_prefix_operator(symbol, function_name, operand, negator: nil, restrict: :opaque)
      symbol, negator = symbol.to_s, negator&.to_s
      operand = Types.normalize(operand)
      env = add_prefix_operator(symbol, function_name, operand, negator: negator, restrict: restrict)
      return env unless negator
      env.with(host: env.host.with(prefixes: link_operator(env.host.prefixes, :negator, negator, nil, operand, symbol)))
    end

    def link_operator(operators, fact, name, left, right, symbol)
      entries = operators.fetch(name, []).dup
      position = entries.index { |entry| entry.left == left && entry.right == right }
      raise Error.new('42883', "operator does not exist: #{[left, name, right].compact.join(' ')}") unless position
      partner = entries[position]
      raise Error.new('42P13', 'only boolean operators can have negators') if fact == :negator && partner.result != 'boolean'
      if (taken = partner[fact])
        raise Error.new('42P13', "#{fact} operator #{name} is already the #{fact} of operator #{taken}")
      end
      entries[position] = partner.dup.tap { |copy| copy[fact] = symbol }.freeze
      operators.merge(name => entries.freeze)
    end

    # An operator with its links as they are given: a database's definitions may name each other.
    def add_operator(symbol, function_name, left, right, commutator: nil, negator: nil, restrict: :opaque)
      raise Error.new('42601', "operator #{symbol} is not a lexed symbol") unless Lexer.operator_symbol?(symbol)
      predicate = PREDICATE_OPERATORS.include?(symbol)
      if CLOSED_OPERATORS.include?(symbol) || (predicate && !@host.type?(left) && !@host.type?(right))
        raise Error.new('0A000', "operator #{symbol} cannot be overloaded")
      end
      function = operator_function(function_name, [left, right])
      raise Error.new('42P13', 'host predicate must return boolean') if predicate && function.result != 'boolean'
      if @host.operators_for(symbol).any? { |op| op.left == left && op.right == right }
        raise Error.new('42723', "operator #{symbol}(#{left}, #{right}) already exists")
      end
      check_operator_facts(symbol, function, [commutator, negator], negator, restrict)
      place_operator(:operators, symbol: symbol, function: function, left: left, right: right, commutator: commutator, negator: negator, restrict: restrict)
    end

    def add_prefix_operator(symbol, function_name, operand, negator: nil, restrict: :opaque)
      raise Error.new('42601', "invalid operator #{symbol}") unless Lexer.operator_symbol?(symbol)
      if symbol != '-' && (%w[+ * / % ^ = <> != < <= > >=].include?(symbol))
        raise Error.new('0A000', "operator #{symbol} cannot be a prefix")
      end
      function = operator_function(function_name, [operand])
      if @host.prefix_operators_for(symbol).any? { |entry| entry.right == operand } ||
         (symbol == '-' && (HostEngine::BUILTIN_CATEGORIES.dig(operand, 0) == 'N' || operand == 'interval')) ||
         (symbol == '~' && Types::INTEGER_BITS.key?(operand))
        raise Error.new('42723', "operator #{symbol}(#{operand}) already exists")
      end
      check_operator_facts(symbol, function, [negator], negator, restrict)
      place_operator(:prefixes, symbol: symbol, function: function, right: operand, negator: negator, restrict: restrict)
    end

    def operator_function(name, args)
      @functions.find { |entry| entry.name == name && entry.args == args } ||
        raise(Error.new('42883', "function #{name}(#{args.join(', ')}) does not exist"))
    end

    def check_operator_facts(symbol, function, links, negator, restrict)
      raise Error.new('22023', 'unknown operator selectivity class') unless %i[opaque match matching].include?(restrict)
      raise Error.new('42601', 'invalid operator link') unless links.compact.all? { |link| Lexer.operator_symbol?(link) }
      return if negator != symbol && (function.result == 'boolean' || !negator && restrict == :opaque)
      raise Error.new('42P13', 'invalid operator facts')
    end

    def place_operator(part, symbol:, commutator: nil, negator: nil, **fields)
      operator = HostOperator.new(symbol: symbol, commutator: commutator&.dup&.freeze, negator: negator&.dup&.freeze,
                                  component: @scope, **fields).freeze
      operators = @host.public_send(part)
      with(host: placed_component(@host.with(part => operators.merge(symbol => (operators.fetch(symbol, []) + [operator]).freeze))))
    end

    # A host aggregate (extensibility.md §4.2.3).
    def register_aggregate(aggregate)
      raise Error.new('22023', 'expected HostAggregate') unless aggregate.is_a?(HostAggregate)
      check_aggregate_shape(aggregate)
      entry = TransitionAggregate.of(aggregate, @scope)
      add_routine(entry, entry.ordered_set? ? 'ordered-set aggregate' : 'aggregate', :aggregates, [entry.state])
    end

    # An aggregate over an engine kernel (spec/functions/kernels.toml), which decides its facts,
    # cost and result: name(*) for a kernel of no argument.
    def register_kernel_aggregate(name, args, kernel)
      name = String(name).dup.freeze
      args = args.map { |slot| HostSlots.normalize(slot) }.freeze
      entry = AggregateDefinitions.over_kernel(@host, name, args, kernel, key: kernel, component: @scope)
      add_routine(entry, 'aggregate', :aggregates)
    end

    # A window function: `kernel` takes one HostWindow for each row (extensibility.md §4.2.10).
    def register_window(name, **options, &kernel) = add_routine(HostWindowFunction.new(name, **options, &kernel).registered_in(@scope), 'window', :windows)

    # A set-returning function: `kernel` yields each row (extensibility.md §4.2.9).
    def register_set(name, **options, &kernel)
      function = HostSetFunction.new(name, **options, &kernel)
      check_set_columns(function) if function.columns
      add_routine(function.registered_in(@scope), 'set-returning', :sets)
    end

    def check_set_columns(function)
      names = function.columns.map { |name, _| name.to_s }
      if names.empty? || names.any?(&:empty?) || names.uniq.length != names.length
        raise Error.new('42P13', "set-returning function #{function.name}: its columns need distinct names")
      end
      function.columns.each do |_, type|
        raise Error.new('0A000', "set-returning function #{function.name}: a column of type #{type} is not supported") if HostSlots.generic?(type)
        check_host_type_name(HostSlots.normalize(type))
      end
    end

    def add_routine(routine, kind, group, types = [])
      name = routine.name
      raise Error.new('22023', "host #{kind} function #{name}: an empty component id") if routine.component_id&.empty?
      check_host_signature_types(routine)
      types.each { |type| check_host_type_name(type) unless HostSlots.generic?(type) }
      existing = @host.public_send(group).fetch(name, [])
      raise Error.new('42723', "#{kind} function #{name} already exists") if existing.any? { |entry| entry.args == routine.args }
      check_routine_name(routine, kind)
      with(host: placed_component(@host.with(group => @host.public_send(group).merge(name => (existing + [routine]).freeze))))
    end

    def check_aggregate_shape(aggregate)
      invalid = ->(message) { raise Error.new('22023', "host aggregate #{aggregate.name}: #{message}") }
      invalid.call('a negative cost') unless aggregate.cost.is_a?(Integer) && aggregate.cost >= 0
      invalid.call('supply one step') unless [aggregate.step, aggregate.lane_step].count(&:itself) == 1
      invalid.call('a lane step takes no context') if aggregate.lane_step && aggregate.context
      invalid.call('invalid volatility') unless %i[immutable stable volatile].include?(aggregate.volatility)
      if aggregate.args.include?('any')
        raise Error.new('0A000', "host aggregate #{aggregate.name}: an \"any\" parameter is not supported")
      end
      direct = aggregate.direct
      if direct && !(direct.is_a?(Integer) && direct >= 0 && direct < aggregate.args.length)
        invalid.call('an ordered-set aggregate needs an aggregated argument after its direct arguments')
      end
      if aggregate.hypothetical && !(direct && aggregate.args.take(direct).last(aggregate.args.length - direct) == aggregate.args.drop(direct))
        raise Error.new('42P13', 'a hypothetical-set aggregate must have direct arguments matching its aggregated arguments')
      end
      [*aggregate.args, aggregate.state, aggregate.result, aggregate.moving&.dig(:state)].compact.each do |slot|
        check_host_type_name(slot) unless HostSlots.generic?(slot)
      end
      HostSlots.normalize_result(aggregate.state, aggregate.args)
      HostSlots.normalize_result(aggregate.result, aggregate.args)
      if aggregate.lane_step
        invalid.call('an ordered-set aggregate takes a row step') if direct
        invalid.call('a lane step takes at least one argument') if aggregate.args.empty?
        slot = aggregate.args.find { |arg| !lane_type?(arg) }
        invalid.call("a lane step cannot take type #{slot}") if slot
      end
      check_aggregate_state(aggregate, aggregate.state, aggregate.initial, aggregate.final, aggregate.strict, invalid)
      return unless (moving = aggregate.moving)
      unless (moving.keys - HostAggregate::MOVING_PARTS).empty? && moving[:step] && moving[:inverse] && moving[:state]
        invalid.call('a moving implementation needs a state, a step and an inverse')
      end
      raise Error.new('0A000', 'a polymorphic aggregate has no moving-aggregate implementation') if aggregate.args.any? { |slot| HostSlots.generic?(slot) }
      invalid.call('an ordered-set aggregate has no moving implementation') if direct
      check_aggregate_state(aggregate, moving[:state], moving[:initial], moving[:final], aggregate.strict, invalid)
    end

    def check_aggregate_state(aggregate, state, initial, final, strict, invalid)
      invalid.call('without a final the state type must be the result type') if !final && state != aggregate.result
      if strict && initial.nil? && aggregate.args.drop(aggregate.direct.to_i).first != state
        invalid.call('without an initial state the first argument must be of the state type')
      end
      invalid.call("the initial state is not a value of type #{state}") unless initial.nil? || HostSlots.generic?(state) || HostRoutine.value_fits?(initial, state)
    end

    def register_gin_opclass(type_name, opclass)
      type = @host.type(Types.normalize(type_name))
      raise Error.new('42704', 'unknown host type') unless type
      check_type_owner(type)
      raise Error.new('42710', 'duplicate GIN operator class') if @host.gin.key?(type.name)
      raise Error.new('42602', 'a GIN operator class needs a name') if opclass.name.empty?
      raise Error.new('0A000', 'unsupported host GIN layout') unless %i[bytes int bool].include?(type.form)
      unless opclass.extract_value && opclass.extract_query && !opclass.component_id&.empty? &&
             (opclass.version.nil? || opclass.version.is_a?(Integer) && opclass.version.between?(0, 0xffff_ffff))
        raise Error.new('22023', 'invalid GIN class routines or identity')
      end
      opclass.operators.each do |symbol, right|
        next if @host.operators_for(symbol).any? { |op| op.left == type.name && op.right == right }
        raise Error.new('42883', "operator #{symbol}(#{type.name}, #{right}) does not exist")
      end
      with(host: placed_component(@host.with(gin: @host.gin.merge(type.name => opclass))))
    end

    def register_named_gist_opclass(type_name, opclass)
      register_gist_opclass(type_name, opclass, named: true)
    end

    def register_gist_opclass(type_name, opclass, named: false)
      type = @host.type(Types.normalize(type_name))
      raise Error.new('42704', "type \"#{type_name}\" does not exist") unless type
      check_type_owner(type)
      raise Error.new('42704', 'register the default GiST operator class first') if named && !type.gist
      raise Error.new('42710', 'duplicate GiST operator class') if @host.gist_class(type.name, named ? opclass.name : nil)
      raise Error.new('42602', 'a GiST operator class needs a name') if opclass.name.empty?
      raise Error.new('22023', 'a GiST operator class needs union and consistent') unless opclass.union && opclass.consistent
      if type.class_rule
        raise Error.new('22023', "host type #{type.name}: a type with a class rule takes no GiST operator class")
      end
      opclass.operators.each do |symbol, right|
        next if symbol == '=' && type.name == right && type.comparable?
        unless @host.operators_for(symbol).any? { |op| op.left == type.name && op.right == right }
          raise Error.new('42883', "operator #{symbol}(#{type.name}, #{right}) does not exist")
        end
      end
      if named
        return with(host: placed_component(@host.with(named_gist: @host.named_gist.merge([type.name, opclass.name] => opclass))))
      end
      with(host: placed_component(@host.with(types: @host.types.merge(type.name => type.with_gist(opclass)))))
    end
  end
  Environment.include(HostTypeRegistration)
end
