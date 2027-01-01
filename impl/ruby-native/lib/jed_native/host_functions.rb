# frozen_string_literal: true

require_relative 'host_context'

module JedNative
  # A scalar function a host registers (extensibility.md §4.2). Registered Ruby code is an explicit
  # host boundary: SQL calls these functions, and cannot register code or reach any other method.
  class HostFunction
    include HostRoutine

    attr_reader :name, :args, :result, :names, :defaults, :variadic, :prepare, :strict, :component, :context,
                :cost, :size_cost, :volatility, :cross_core, :traps, :preserves_equality, :keeps_inputs, :component_id,
                :semantic_version, :kernel, :batch_kernel, :lane_kernel, :result_bounds, :host_call

    def initialize(name, args:, returns:, cost: 1, volatility: :volatile, cross_core: false, component_id: nil,
                   semantic_version: 0, kernel: nil, batch_kernel: nil, lane_kernel: nil, strict: true,
                   context: false, size_cost: 0, traps: true, preserves_equality: false, names: [], defaults: [],
                   keeps_inputs: false, variadic: false, prepare: nil, &block)
      @name = String(name).dup.freeze
      normalize_signature(args, returns, names, defaults, variadic)
      @strict, @component, @context, @prepare = strict, '', context, prepare
      @traps, @preserves_equality, @cross_core = traps, preserves_equality, !!cross_core
      @keeps_inputs = keeps_inputs # as an aggregate's transition, its result retains its arguments
      raise Error.new('22023', 'invalid size cost') unless size_cost.is_a?(Integer) && size_cost >= 0
      raise Error.new('22023', 'host function cost must be nonnegative') unless cost.is_a?(Integer) && cost >= 0
      raise Error.new('22023', 'invalid host function volatility') unless %i[immutable stable volatile].include?(volatility)
      raise Error.new('22023', 'semantic version must fit u32') unless semantic_version.is_a?(Integer) && semantic_version.between?(0, (1 << 32) - 1)
      raise Error.new('22023', "host function #{@name}: an empty component id") if component_id && component_id.empty?
      @kernel, @batch_kernel, @lane_kernel = kernel || block, batch_kernel, lane_kernel
      raise Error.new('22023', 'supply one scalar or batch kernel') unless [@kernel, @batch_kernel, @lane_kernel].count(&:itself) == 1
      if @lane_kernel && !(@args + [@result]).all? { |slot| HostSlots.concrete_scalar?(slot) }
        raise Error.new('22023', "host function #{@name}: a lane kernel takes concrete scalar argument and result types")
      end
      @cost, @size_cost, @volatility = cost, size_cost, volatility
      @component_id = component_id && String(component_id).dup.freeze
      @semantic_version = semantic_version
      @result_bounds = Types::INTEGER_BOUNDS[@result]
      freeze
    end

    def dependency
      return @registration.dependency if @registration
      { name: @name, arg_types: @args, result: @result, component_id: @component_id, semantic_version: @semantic_version }
    end

    # Whether a call runs the built-in node of an engine kernel, not host code.
    def engine_kernel? = false

    # The function as one call binds it: its own types where a family or a polymorphic slot left
    # them open, and what the kernel may read of the call.
    def for_call(host_call)
      copy = dup
      copy.bind_call(@registration || self, host_call)
      copy
    end

    def call(arguments, engine = HostRegistry.engine)
      arguments = arguments.map { |value| HostValues.copy(value) }
      return call_context(arguments, engine) if @context && @kernel
      return @kernel.call(*arguments) if @kernel
      return call_lane(arguments) if @lane_kernel
      out = []
      begin
        call_batch(arguments.map { |value| [value] }, out, engine)
      rescue StandardError
        raise Error.new('22000', 'batch kernel error does not identify a failing row') unless out.empty?
        raise
      end
      raise Error.new('22000', 'batch kernel must append one result per row') unless out.length == 1
      out.first
    end

    def call_batch(columns, out, engine, speculative: false)
      return @batch_kernel.call(columns, out) unless @context
      context = kernel_context(engine, speculative ? :speculative : nil)
      @batch_kernel.call(context, columns, out)
      raise context.failure if context.failure
    end

    def kernel_context(engine, mode = nil)
      call = @host_call || HostCall.new(@args, @result)
      HostCallContext.new(engine, @name, @volatility, call: call, prepared: @prepare && engine.prepared_host_call(self), mode: mode)
    end

    # A lane value of an argument (extensibility.md §4.2.1): a host value's lane, the bytes of a
    # bytes-class built-in, else the value itself.
    def self.lane_of(value)
      case value
      when HostValue then value.lane.is_a?(String) ? value.lane.dup : value.lane
      when Bytea then value.to_s.b
      when UUID then [value.to_s.delete('-')].pack('H*')
      when String then value.b
      else value
      end
    end

    # One row through a lane kernel: one lane per argument, the row's result in out[0].
    def call_lane(arguments)
      out = [nil]
      begin
        @lane_kernel.call(arguments.map { |value| [HostFunction.lane_of(value)] }, out)
      rescue HostLaneError => failure
        raise failure.error.is_a?(Error) ? failure.error : Error.new('22000', failure.message)
      end
      HostFunction.lane_result(@result, out[0])
    end

    def self.lane_result(type, lane)
      return nil if lane.nil?
      host = HostRegistry.current.type(type)
      return host.value(lane) if host
      case type
      when 'bytea' then Bytea.new(lane.b)
      when 'text' then lane.dup.force_encoding(Encoding::UTF_8)
      else lane
      end
    end

    # Whether the call charges its cost itself.
    def self_charged? = false

    def call_one(argument, engine = HostRegistry.engine)
      return call([argument], engine) unless @kernel && !@context
      @kernel.call(HostValues.copy(argument))
    end

    protected

    def adopt_component(component)
      @component = component
      freeze
    end

    def bind_call(registration, host_call)
      @registration, @host_call = registration, host_call
      @args, @result = host_call.types, host_call.result
      @result_bounds = Types::INTEGER_BOUNDS[@result]
      freeze
    end

    private

    # The kernel's refusals stand even when it returns a result.
    def call_context(arguments, engine)
      context = kernel_context(engine)
      value = @kernel.call(context, *arguments)
      raise context.failure if context.failure
      value
    end
  end

  # An integer conversion of the engine, registered as a cast.
  class ConversionKernel < HostFunction
    def engine_kernel? = true
  end

  module HostEnvironment
    # Registers through the block, which takes and answers an environment, as the extension-level
    # component `id`. Components rank a call's candidates in the order of their first registrations
    # (builtin-registration.md D1); registrations outside any form the host's default component.
    def component(id)
      raise Error.new('22023', 'a component name must not be empty') if id.nil? || id.empty?
      registered = yield(with(scope: id))
      raise Error.new('22023', 'a component must answer its environment') unless registered.is_a?(Environment)
      registered.with(scope: @scope)
    end

    def placed_component(host = @host)
      host.components.include?(@scope) ? host : host.with(components: host.components + [@scope])
    end

    def register_function(function = nil, name: nil, **options, &block)
      function ||= HostFunction.new(name, **options, &block)
      raise Error.new('22023', 'expected HostFunction') unless function.is_a?(HostFunction)
      if @functions.any? { |entry| entry.name == function.name && entry.args == function.args }
        raise Error.new('42723', 'host function signature is already registered')
      end
      check_host_signature_types(function)
      if function.lane_kernel && (slot = [*function.args, function.result].find { |type| !lane_type?(type) })
        raise Error.new('22023', "host function #{function.name}: a lane kernel cannot take type #{slot}")
      end
      check_routine_name(function, 'scalar')
      with(functions: @functions + [function.registered_in(@scope)], host: placed_component)
    end
    alias with_function register_function

    # A function over an engine kernel (spec/functions/kernels.toml), which decides its facts and
    # its cost.
    def register_kernel_function(name, args, returns, kernel, **options)
      register_function(KernelFunction.declare(String(name), args, returns, kernel, @host, **options))
    end

    def check_host_signature_types(routine)
      (routine.args + (routine.fixed_result? ? [routine.result] : [])).each do |slot|
        check_host_type_name(slot) unless HostSlots.generic?(slot)
      end
    end

    # A lane holds a value whose layout class is one machine word or one byte string.
    def lane_type?(type)
      return false unless HostSlots.concrete_scalar?(type)
      cls = @host.type(type)&.cls || TypeDirectory::PRELOADED.dig(type, :cls)
      ![TypeDirectory::CLASS_DECIMAL, TypeDirectory::CLASS_INTERVAL, TypeDirectory::CLASS_JSONB].include?(cls)
    end

    def check_host_type_name(type)
      element = type.delete_suffix('[]')
      return if TypeDirectory.preloaded?(element) || @host.type?(element) || Types::RANGES.key?(element)
      raise Error.new('42704', "type \"#{element}\" does not exist")
    end

    # A name has one kind (builtin-registration.md D10). The built-in kinds are fixed, the first
    # registration fixes any other, and only a scalar function and a plain aggregate share a name,
    # at argument counts that do not meet.
    def check_routine_name(routine, kind)
      name = routine.name
      Functions.check_builtin_kind(name, kind)
      routine_entries(name).each do |other_kind, entry|
        next if other_kind == kind
        shared = [other_kind, kind].sort == %w[aggregate scalar]
        next if shared && !routines_overlap?(entry, routine)
        raise Error.new('42723', "function \"#{name}\" is already registered as a #{other_kind} function")
      end
    end

    def routine_entries(name)
      @functions.select { |entry| entry.name == name }.map { |entry| ['scalar', entry] } +
        @host.aggregates.fetch(name, []).map { |entry| [entry.ordered_set? ? 'ordered-set aggregate' : 'aggregate', entry] } +
        @host.windows.fetch(name, []).map { |entry| ['window', entry] } +
        @host.sets.fetch(name, []).map { |entry| ['set-returning', entry] }
    end

    def routines_overlap?(left, right)
      counts = [left, right].map { |entry| entry.args.length }.max
      (0..counts).any? { |count| left.takes_count?(count) && right.takes_count?(count) }
    end
  end
  Environment.include(HostEnvironment)

  module HostFunctionBindings
    # A function that does not exist is an error before the types of its parameters or result are needed.
    def function(node, scope, wanted)
      name = node[:name]
      unless @engine.known_function_name?(name) || Functions.aggregate_call?(node) || node[:over] ||
             FunctionCatalog::HAND_RESOLVED.include?(name) || FunctionCatalog::SET_RETURNING.include?(name)
        (node[:args] || []).each { |arg| expression(arg, scope) }
        raise Error.new('42883', "function #{name} does not exist")
      end
      super
    end
  end
  ParameterBindings.prepend(HostFunctionBindings)

  module HostFunctions
    NO_HOST_FUNCTIONS = [].freeze

    # Environments are immutable. Keep their overload sets beside the engine so
    # compilation need not scan every registered extension for every SQL call.
    # The identity check also keeps copied cursor engines tied to their captured
    # environment rather than a later engine's registry.
    def host_functions_named(name)
      unless @kept.host_functions && @kept.host_environment.equal?(@environment)
        functions = {}
        @environment&.functions&.each { |entry| (functions[entry.name] ||= []) << entry }
        functions.each_value(&:freeze)
        @kept.host_functions = functions.freeze
        @kept.host_environment = @environment
      end
      @kept.host_functions.fetch(name, NO_HOST_FUNCTIONS)
    end
    def host_random(count)
      raise Error.new('22023', 'invalid random byte count') unless count.is_a?(Integer) && count.between?(0, 65_536)
      bytes = @environment.random.bytes(count)
      raise Error.new('58000', 'random source returned wrong byte count') unless bytes.bytesize == count
      bytes
    end
    def host_function_name?(name) = !host_functions_named(name).empty?
    def builtin_function_name?(name)
      FunctionCatalog::SIGNATURES.key?(name) || preloaded_aggregate?(name) ||
        Functions::WINDOWS.include?(name) || Types::RANGES.key?(Types.normalize(name)) ||
        %w[nextval currval setval lastval coalesce greatest least nullif extract grouping
           mode percentile_cont percentile_disc timezone date_trunc mod div gcd lcm width_bucket json_object_agg jsonb_object_agg].include?(name)
    end
    def builtin_function_signature?(name, types)
      return true if %w[mod div gcd lcm].include?(name) && types.length == 2 && types.all? { |type| Types::INTEGER_BITS.key?(type) || type == 'decimal' }
      !!Functions.resolve_signature(name, types)
    rescue Error => error
      raise unless error.sqlstate == '42883'
      false
    end
    def compile(node, columns)
      resolved = super
      if node[:kind] == :call && resolved.kind == :call && !known_function_name?(node[:name])
        raise Error.new('42883', "function #{node[:name]} does not exist")
      end
      resolved
    end

    def known_function_name?(name) = host_function_name?(name) || builtin_function_name?(name) || Functions.aggregate?(name)

    # The state of a call's prepare hook, made at its first evaluation in a statement
    # (extensibility.md §4.2.8). Its failure is the failure of every evaluation.
    def prepared_host_call(key, function = key, call = function.host_call)
      @underway.host_prepared ||= {}.compare_by_identity
      state, error = @underway.host_prepared[key] ||= begin
        context = HostCallContext.new(self, function.name, function.volatility, call: call, mode: :prepare)
        [function.prepare.call(context), context.failure]
      rescue Error => failure
        [nil, failure]
      end
      raise error if error
      state
    end

    def evaluate_host_conversion(expression, row, group = nil)
      operand = expression.args.first
      cast_value(evaluate(operand, row, group), expression.type, source_type: operand.type)
    end

    def host_call_value(expression, row, group = nil)
      function = expression.value
      # A kernel run as a built-in charges its node again inside the call.
      own = function.self_charged? ? CostSchedule::OPERATOR_EVAL : 0
      charge_checked(own.zero? ? function.cost : own)
      value = @host_batch_stack ? host_batch_outcome(expression, row) : HostBatches::MISSING_OUTCOME
      if value.equal?(HostBatches::MISSING_OUTCOME)
        length = own.zero? || function.builtin.host ? StoredMetadata::NOT_STORED : stored_length(function.builtin.name, expression.args[0], row)
        if !length.equal?(StoredMetadata::NOT_STORED) then value = length
        elsif expression.args.length == 1
          argument = evaluate(expression.args[0], row, group)
          return nil if function.strict && argument.nil?
          charge_checked(function.size_cost * LogicalMemory.payload(argument)) if function.size_cost.positive? && argument
          debit(-own)
          value = function.call_one(argument, self)
        else
          values = expression.args.map { |argument| evaluate(argument, row, group) }
          return nil if function.strict && values.any?(&:nil?)
          charge_checked(function.size_cost * values.compact.sum { |item| LogicalMemory.payload(item) }) if function.size_cost.positive?
          debit(-own)
          value = function.call(values, self)
        end
      end
      # LANGUAGE internal checks domain parameters only (builtin-registration.md D12).
      return nil if value.nil?
      if (bounds = function.result_bounds)
        unless value.is_a?(Integer)
          raise Error.new('22000', "host function #{function.name} returned #{Types.infer(value)}, expected #{function.result}")
        end
        Types.out_of_range(function.result) if value < bounds[0] || value >= bounds[1]
        return value
      end
      checked_host_value(value, function.result, "host function #{function.name}")
    end

    # A value that host code returned, checked against its declared type before anything reads it
    # (extensibility.md §4.2 "A checked result").
    def checked_host_value(value, type, owner)
      return nil if value.nil?
      if type.end_with?('[]')
        copy = host_array_result(value, type)
        raise Error.new('22000', "#{owner} did not return #{type}") unless copy
        return copy
      end
      if (bounds = Types::INTEGER_BOUNDS[type])
        raise Error.new('22000', "#{owner} returned #{Types.infer(value)}, expected #{type}") unless value.is_a?(Integer)
        Types.out_of_range(type) if value < bounds[0] || value >= bounds[1]
        return value
      end
      valid = if %w[f32 f64].include?(type) then value.is_a?(Float)
              else Types.infer(value) == type
              end
      raise Error.new('22000', "#{owner} returned #{Types.infer(value)}, expected #{type}") unless valid
      return cast_value(value, type, source_type: type) if type == 'f32'
      HostValues.copy(value)
    end

    # An array a callback returns: its shape and every element are checked
    # (extensibility.md §4.2.6). nil means a value of another type.
    def host_array_result(value, type)
      return unless value.is_a?(Array) && !value.is_a?(CompositeValue)
      value = ArrayValue.new(value) unless value.is_a?(ArrayValue)
      ArrayValue.check_shape(value.dimensions, value.lower_bounds, value.length, ArrayValue::EXISTING_UPPER)
      element = type.delete_suffix('[]')
      bounds = Types::INTEGER_BOUNDS[element]
      copy = HostValues.copy(value)
      copy.element_type = element
      copy.each_with_index do |item, index|
        next if item.nil?
        if bounds
          return unless item.is_a?(Integer)
          Types.out_of_range(element) if item < bounds[0] || item >= bounds[1]
        elsif %w[f32 f64].include?(element)
          return unless item.is_a?(Float)
          copy[index] = cast_value(item, element, source_type: element) if element == 'f32'
        elsif Types::BUILTIN_NAMES.include?(element) || host_type?(element)
          return unless Types.infer(item) == element
        end
      end
      copy
    end

    def expression_work(expression)
      return super unless expression.is_a?(Expression) && expression.kind == :host_call
      expression.value.cost + expression.args.sum { |argument| expression_work(argument) }
    end
    def plan_expression(expression)
      return super unless expression.kind == :host_call
      "#{expression.value.name}(#{expression.args.map { |argument| plan_expression(argument) }.join(', ')})"
    end
    def authorize_node(node, *arguments)
      if node.is_a?(Hash) && %i[call function srf].include?(node[:kind]) && host_function_name?(node[:name])
        require_privilege(node[:name], :execute, function: true)
      end
      super
    end
    def cacheable_expression?(node, host: false)
      if node && node[:kind] == :call && host_function_name?(node[:name])
        # Reusing resolved expressions does not reuse their values, even for
        # volatile functions. Only the ordinary read executor opts in: changing
        # the generic SELECT lane would also change batching and cost order.
        return false unless host
        # A host overload does not displace a built-in signature. Keep names
        # whose built-in compiler captures statement state on the old route.
        return false if PreparedSelect::STATEFUL_FUNCTIONS.include?(node[:name])
        return !node[:over] && !node[:filter] && !node[:within_group] && !node[:distinct] &&
          !node[:variadic] && (node[:order_by] || []).empty? && (node[:arg_names] || []).empty? &&
          (node[:args] || []).all? { |argument| cacheable_expression?(argument, host: true) }
      end
      super
    end
    def constant_expression?(expression)
      return super unless expression.is_a?(Expression) && expression.kind == :host_call
      @underway.growth_mode && expression.value.volatility != :volatile && constant_expression?(expression.args)
    end
    def validate_index_dependencies(expression)
      if expression.kind == :host_call
        function = expression.value
        unless function.volatility == :immutable && function.component_id
          raise Error.new('42P17', 'index host functions must be immutable and declare a component identity')
        end
      end
      super
    end
    def host_dependencies(expression, check: false)
      result, stack = [], [expression]
      until stack.empty?
        item = stack.pop
        case item
        when Expression
          if %i[host_call host_cast].include?(item.kind)
            function = item.value
            raise Error.new('42P17', 'CHECK host functions must declare a component identity') if check && !function.component_id
            role = item.kind == :host_cast ? '::' : item.extra&.dig(:operator).to_s
            result << function.dependency.merge(roles: [role])
          end
          stack << item.args << item.extra
        when Array then item.each { |child| stack << child }
        when Hash then item.each_value { |child| stack << child }
        end
      end
      merge_host_dependencies(result)
    end

    def merge_host_dependencies(dependencies)
      grouped = dependencies.group_by { |dep| dep.except(:roles) }
      grouped.map do |dep, occurrences|
        roles = occurrences.flat_map { |item| item.fetch(:roles, ['']) }.uniq.sort_by(&:b)
        roles == [''] ? dep : dep.merge(roles: roles)
      end.sort_by { |dep| [dep[:name].b, dep[:arg_types].map(&:b), dep.fetch(:origin, 0)] }
    end
    def index_host_dependencies(index, scope, validate: true)
      roots = (index[:elements] || []).map { |element| element[:expr] } + [index[:where]].compact
      dependencies = roots.flat_map do |node|
        expression = compile_index_key(node, scope)
        validate_index_dependencies(expression) if validate
        host_dependencies(expression)
      end
      (index[:elements] || []).each do |element|
        type, symbol = element.values_at(:host_type, :op)
        next if !type || symbol == '='
        type = type.host[:name] if type.is_a?(HostStandIn)
        op = host_registry.operators_for(symbol).find { |entry| entry.left == type && entry.right == type }
        raise Error.new('42883', 'missing exclusion operator') unless op
        dependencies << op.function.dependency.merge(roles: [symbol])
      end
      merge_host_dependencies(dependencies)
    end
    def verify_host_dependencies(dependencies, object)
      (dependencies || []).each do |dependency|
        types = dependency[:arg_types]
        (types + [dependency[:result]]).each do |type|
          next unless type.is_a?(HostSignatureName)
          stored = type.storage_type.host
          current = host_registry.type(stored[:name])
          mask = TypeDirectory::HOST_KIND_CUSTOM_KEY | TypeDirectory::HOST_KIND_NOT_COMPARABLE
          unless current && HostStorageValues.same_identity?(current, stored) && current.kind_flags == (stored[:ident][:flags] & mask)
            raise Error.new('XX002', "#{object} host type #{type} changed")
          end
        end
        if dependency[:origin] == 1
          function = internal_functions.fetch(dependency[:name], []).find { |fn| fn.definition[:args] == types }
          raise Error.new('XX002', 'SQL function binding is unavailable') unless function
        else
          function = host_functions_named(dependency[:name]).find { |fn| fn.component != :database && fn.args == types }
          raise Error.new('42883', "function #{dependency[:name]}(#{types.join(', ')}) does not exist") unless function
        end
        bound = dependency.fetch(:roles, ['']).all? do |role|
          if role.empty?
            true
          elsif role == '::'
            host_registry.cast(types.first, function.result)&.function == function
          elsif types.size == 1
            host_registry.prefix_operators_for(role).any? { |entry| entry.function == function }
          else
            host_registry.operators_for(role).any? { |op| op.function == function }
          end
        end
        unless bound && function.dependency == dependency.except(:roles)
          raise Error.new('XX002', "#{object} host function #{dependency[:name]} component/version changed; rebuild required")
        end
      end
    end
    def verify_index_bindings(index)
      verify_host_dependencies(index[:host_deps] || index.dig(:storage_index, :host_deps), "index #{index[:name]}")
      (index[:opclass_deps] || []).each do |dep|
        type = host_registry.type(dep[:type])
        if index[:method] == 'gin'
          op = host_registry.gin[dep[:type]]
          next if type && op && op.binding(type) == dep
        end
        unless index[:method] == 'gist' && host_registry.gist_class(dep[:type], dep[:name]) && type.component_id == dep[:component] && type.version == dep[:version]
          raise Error.new('XX002', "index #{index[:name]} operator class is unavailable")
        end
      end
    end

    def host_index_usable?(index)
      verify_index_bindings(index)
      true
    rescue Error => error
      raise unless %w[42883 XX002].include?(error.sqlstate)
      false
    end
    # A stale index keeps its entries: they are of the function it recorded, which its rebuild or the
    # function's return makes current again.
    def hold_index_tree(table, index)
      metadata = table[:native_secondary_metadata]&.[](index[:name]) || table[:native_auxiliary_indexes]&.[](index[:name])
      return index if !metadata || table[:rows].is_a?(PagedRows)
      return index.merge(storage_gist_profile: metadata.slice(:tree, :opclasses)) if metadata[:kind] == 'gist'
      index.merge(storage_tree_profile: tree_profile(metadata[:physical_tree]))
    end

    # Derive what each table keeps beside its rows, for the tables that changed since it was last derived.
    def refresh_primary_indexes
      inputs = @derived_tables.inputs(index_build_inputs.push(@stored_definitions, @environment))
      whole = @tables
      @tables = whole.reject { |_, table| @derived_tables.current?(table, inputs) }
      begin
        derive_changed_tables(inputs) { super() } unless @tables.empty?
      ensure
        @tables = @tables.empty? ? whole : whole.merge(@tables)
      end
      forget_stale_plans
      @underway.staged_tables&.clear
    end

    def derive_changed_tables(inputs, &derive)
      skipped = {}
      @tables = @tables.transform_values do |table|
        indexes = table[:indexes]
        usable, stale = indexes.partition { |index| host_index_usable?(index) }
        next table if stale.empty?
        skipped[table[:name]] = indexes.map { |index| stale.include?(index) ? hold_index_tree(table, index) : index }
        table.merge(indexes: usable)
      end
      rederived(&derive)
      @tables.each_value { |table| @derived_tables.add(table, inputs) unless skipped.key?(table[:name]) }
    ensure
      skipped&.each { |name, indexes| @tables[name] = @tables[name].merge(indexes: indexes) if @tables[name] }
    end
    def create_index(statement)
      stored = table(statement[:table])
      # The expressions are validated in their own turn, below the access method's checks.
      begin
        dependencies = index_host_dependencies(statement, table_columns(stored), validate: false)
      rescue Error
        super(statement)
        raise
      end
      super(statement.merge(host_deps: dependencies))
    end
    def alter_table(statement)
      previous = @underway.host_alter_checks
      original = @tables[statement[:name]]
      @underway.host_alter_checks = if original
        { original: original[:constraints].select { |item| item[:kind] == :check }.map { |item| item[:name] },
          retype: (statement[:actions] || []).any? { |action| action[:kind] == :set_type } }
      end
      super
    ensure
      @underway.host_alter_checks = previous
    end
    def validate_definition(table)
      original = table[:constraints]
      # Existing checks are resolved only by an operation which evaluates them.
      # Retyping validates every surviving row and therefore records new pins.
      selected = original.reject do |constraint|
        @underway.host_alter_checks && !@underway.host_alter_checks[:retype] && constraint[:kind] == :check &&
          constraint[:host_deps] && !constraint[:host_deps].empty? &&
          @underway.host_alter_checks[:original].include?(constraint[:name])
      end
      if @underway.host_alter_checks
        super(table.merge(constraints: selected))
      else
        super
        selected = table[:constraints]
      end
      scope = table_columns(table)
      table[:columns].each do |column|
        next unless column[:generated] && !column[:virtual] && !column[:generated_deps]
        deps = host_dependencies(compile(column[:generated], scope), check: true)
        column[:generated_deps] = deps
      end
      selected.each do |constraint|
        if constraint[:kind] == :exclude
          constraint[:host_deps] ||= index_host_dependencies(constraint, scope)
          next
        end
        next unless constraint[:kind] == :check
        dependencies = host_dependencies(compile_bound(constraint[:expr], scope, constraint[:host_deps]), check: true)
        if constraint.key?(:host_deps) && !@underway.host_alter_checks&.dig(:retype)
          verify_host_dependencies(constraint[:host_deps], "check #{constraint[:name]}")
        else
          constraint[:host_deps] = dependencies
        end
      end
    end
    def dispatch(statement)
      if %i[insert update delete merge].include?(statement[:kind]) && (stored = @tables[statement[:table]])
        if statement[:kind] != :delete
          stored[:constraints].each do |constraint|
            verify_host_dependencies(constraint[:host_deps], "exclusion #{constraint[:name]}") if constraint[:kind] == :exclude
          end
          stored[:columns].each do |column|
            verify_host_dependencies(column[:generated_deps], "column #{column[:name]}") if column[:generated_deps]
          end
          stored[:constraints].sort_by { |constraint| constraint[:name].to_s.b }.each do |constraint|
            verify_host_dependencies(constraint[:host_deps], "check #{constraint[:name]}") if constraint[:kind] == :check
          end
        end
        stored[:indexes].each { |index| verify_index_bindings(index) }
      end
      super
    end
    def mutation_checks(table)
      table[:constraints].select { |item| item[:kind] == :check }.sort_by { |item| item[:name].to_s.b }.each do |item|
        verify_host_dependencies(item[:host_deps], "check #{item[:name]}")
      end
      super
    end
    def reindex(statement)
      reindex_targets(statement).each do |stored, indexes|
        exclusions = stored[:constraints].select { |constraint| constraint[:kind] == :exclude }.to_h { |constraint| [constraint[:name], constraint] }
        replacements = indexes.to_h do |index|
          # An exclusion's index also depends on the functions of the exclusion's operators.
          source = exclusions.key?(index[:name]) ? index.merge(elements: exclusions[index[:name]][:elements]) : index
          dependencies = with_stored_bindings(index[:host_deps]) { index_host_dependencies(source, table_columns(stored)) }
          # Updating the dependency list invalidates the secondary metadata.
          # Its next refresh must keep the freshly rebuilt tree, even when
          # every table row is still identical to the imported snapshot.
          [index[:name], index.except(:storage_tree_profile, :storage_gist_profile).merge(host_deps: dependencies)]
        end
        constraints = stored[:constraints].map do |constraint|
          rebuilt = constraint[:kind] == :exclude && replacements[constraint[:name]]
          rebuilt ? constraint.merge(host_deps: rebuilt[:host_deps]) : constraint
        end
        @tables[stored[:name]] = stored.merge(indexes: stored[:indexes].map { |index| replacements[index[:name]] || index }, constraints: constraints)
      end
      super
    end
  end
  Engine.prepend(HostFunctions)
end
