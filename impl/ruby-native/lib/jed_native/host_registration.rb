# frozen_string_literal: true

module JedNative
  # Registration of host types, casts, operators and GiST opclasses on the immutable Environment
  # (spec/design/host-types.md §2, §5.2, §6, §7). Each call returns a new Environment.
  module HostTypeRegistration
    OVERLOADABLE_OPERATORS = %w[+ - * / % || @> <@ && << >> &< &> -|- <<= >>= -> ->> #> #>> ? ?| ?& #- @? @@].freeze
    LEXED_OPERATORS = (OVERLOADABLE_OPERATORS + %w[= <> != < > <= >= ~ ~* !~ !~* :: ^ |/ ||/ !]).freeze
    BUILTIN_SCALARS = TypeDirectory::PRELOADED.keys.freeze

    def register_type(type)
      raise Error.new('22023', 'expected HostType') unless type.is_a?(HostType)
      name = type.name
      unless name.b.match?(/\A[a-z_][a-z0-9_]*\z/) && name.bytesize <= 63
        raise Error.new('42602', "invalid host type name \"#{name}\"")
      end
      if HOST_RESERVED_TYPE_NAMES.include?(name) || Types::RANGES.key?(name)
        raise Error.new('42710', "type \"#{name}\" already exists")
      end
      raise Error.new('42710', "type \"#{name}\" already exists") if @host.type?(name)
      raise Error.new('22023', "host type #{name}: an empty component id") if type.component_id.empty?
      unless type.version.is_a?(Integer) && type.version.between?(0, 0xFFFF_FFFF)
        raise Error.new('22023', "host type #{name}: version must fit u32")
      end
      raise Error.new('22023', "host type #{name}: missing input or output") unless type.input && type.output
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
      with(host: @host.with(types: @host.types.merge(name => type)))
    end

    def host_type_known?(name)
      name = Types.normalize(name)
      BUILTIN_SCALARS.include?(name) || @host.type?(name)
    end

    def register_cast(source, target, function_name, context = :explicit)
      source, target = Types.normalize(source), Types.normalize(target)
      context = context.to_sym
      raise Error.new('22023', "invalid cast context #{context}") unless %i[explicit assignment implicit].include?(context)
      [source, target].each do |name|
        raise Error.new('42704', "type \"#{name}\" does not exist") unless host_type_known?(name)
      end
      raise Error.new('42P17', 'source and target data types are the same') if source == target
      function = @functions.find { |entry| entry.name == function_name && entry.args == [source] && entry.result == target }
      raise Error.new('42883', "function #{function_name}(#{source}) returning #{target} does not exist") unless function
      builtin = !@host.type?(source) && !@host.type?(target)
      if @host.cast(source, target) || (builtin && (FunctionCatalog::CAST_MODES.key?([source, target]) || builtin_cast_exists?(source, target)))
        raise Error.new('42710', "cast from type #{source} to type #{target} already exists")
      end
      if builtin && context == :implicit
        raise Error.new('0A000', 'an implicit cast between two built-in types is not supported')
      end
      cast = HostCast.new(source: source, target: target, function: function, context: context).freeze
      with(host: @host.with(casts: @host.casts.merge([source, target] => cast)))
    end

    def register_operator(symbol, function_name, left, right)
      symbol = symbol.to_s
      left, right = Types.normalize(left), Types.normalize(right)
      raise Error.new('42601', "operator #{symbol} is not a lexed symbol") unless LEXED_OPERATORS.include?(symbol)
      raise Error.new('0A000', "operator #{symbol} cannot be overloaded") unless OVERLOADABLE_OPERATORS.include?(symbol)
      function = @functions.find { |entry| entry.name == function_name && entry.args == [left, right] }
      raise Error.new('42883', "function #{function_name}(#{left}, #{right}) does not exist") unless function
      existing = @host.operators_for(symbol)
      if existing.any? { |op| op.left == left && op.right == right }
        raise Error.new('42723', "operator #{symbol}(#{left}, #{right}) already exists")
      end
      operator = HostOperator.new(symbol: symbol, function: function, left: left, right: right).freeze
      with(host: @host.with(operators: @host.operators.merge(symbol => (existing + [operator]).freeze)))
    end

    # A host aggregate (extensibility.md §4.2.3).
    def register_aggregate(aggregate)
      raise Error.new('22023', 'expected HostAggregate') unless aggregate.is_a?(HostAggregate)
      name = aggregate.name
      (aggregate.args + [aggregate.state, aggregate.result]).each do |type|
        raise Error.new('42704', "type \"#{type}\" does not exist") unless host_type_known?(type)
      end
      raise Error.new('22023', "host aggregate #{name}: a negative cost") unless aggregate.cost.is_a?(Integer) && aggregate.cost >= 0
      raise Error.new('22023', "host aggregate #{name}: no argument types") if aggregate.args.empty?
      raise Error.new('22023', "host aggregate #{name}: supply one step") unless [aggregate.step, aggregate.lane_step].count(&:itself) == 1
      if !aggregate.final && aggregate.state != aggregate.result
        raise Error.new('22023', "host aggregate #{name}: without a final the state type must be the result type")
      end
      if aggregate.initial.nil? && aggregate.args.first != aggregate.state
        raise Error.new('22023', "host aggregate #{name}: without an initial state the first argument must be of the state type")
      end
      existing = @host.aggregates.fetch(name, [])
      if existing.any? { |entry| entry.args == aggregate.args } || @functions.any? { |entry| entry.name == name }
        raise Error.new('42723', "aggregate #{name} already exists")
      end
      if FunctionCatalog::SIGNATURES.key?(name) && !Functions.aggregate?(name)
        raise Error.new('42723', "function #{name} already exists")
      end
      with(host: @host.with(aggregates: @host.aggregates.merge(name => (existing + [aggregate]).freeze)))
    end

    def register_gist_opclass(type_name, opclass)
      type = @host.type(Types.normalize(type_name))
      raise Error.new('42704', "type \"#{type_name}\" does not exist") unless type
      raise Error.new('42710', "type #{type.name} already has a GiST operator class") if type.gist
      raise Error.new('42602', 'a GiST operator class needs a name') if opclass.name.empty?
      raise Error.new('22023', 'a GiST operator class needs union and consistent') unless opclass.union && opclass.consistent
      if type.form != :bytes
        raise Error.new('0A000', "a GiST operator class on host type #{type.name} of an integer or bool class is not supported")
      end
      if type.class_rule
        raise Error.new('22023', "host type #{type.name}: a type with a class rule takes no GiST operator class")
      end
      opclass.operators.each do |symbol, right|
        unless @host.operators_for(symbol).any? { |op| op.left == type.name && op.right == right }
          raise Error.new('42883', "operator #{symbol}(#{type.name}, #{right}) does not exist")
        end
      end
      with(host: @host.with(types: @host.types.merge(type.name => type.with_gist(opclass))))
    end

    private

    def builtin_cast_exists?(source, target)
      return true if %w[text bpchar].include?(source) || %w[text bpchar].include?(target)
      false
    end
  end
  Environment.include(HostTypeRegistration)
end
