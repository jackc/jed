# frozen_string_literal: true

module JedNative
  # Registered Ruby code is an explicit host boundary. SQL can call these
  # functions, but cannot register code or obtain arbitrary Ruby dispatch.
  class HostCallContext
    def initialize(engine, volatility)
      @engine, @volatility = engine, volatility
    end

    def charge = @engine.charge_checked

    def reserve(bytes)
      raise Error.new('22023', 'invalid reservation') if bytes.negative?
      @engine.consume_scalar_bytes(bytes)
    end

    def timezone_offset(instant)
      raise Error.new('38004', 'immutable function cannot read session state') if @volatility == :immutable
      charge
      @engine.timezone_at(instant.micros).first
    end

    def session_value(key)
      raise Error.new('38004', 'immutable function cannot read session bindings') if @volatility == :immutable
      @engine.session_bindings.get(key)
    end

    def random(count)
      raise Error.new('38004', 'random input requires volatile function') unless @volatility == :volatile
      @engine.host_random(count)
    end
  end

  class HostFunction
    attr_reader :strict, :component, :context, :size_cost
    attr_reader :traps, :preserves_equality, :name, :args, :result, :cost, :volatility, :cross_core,
                :component_id, :semantic_version, :kernel, :batch_kernel, :result_bounds, :lane_kernel
    def initialize(name, args:, returns:, cost: 1, volatility: :volatile,
                   cross_core: false, component_id: nil, semantic_version: 0,
                   kernel: nil, batch_kernel: nil, lane_kernel: nil, strict: true, component: nil,
                   context: false, size_cost: 0, registration: nil, traps: true, preserves_equality: false, &block)
      @traps, @preserves_equality = traps, preserves_equality
      @registration = registration
      @strict, @component, @context, @size_cost = strict, component&.dup&.freeze, context, size_cost
      raise Error.new('22023', 'invalid size cost') unless size_cost.is_a?(Integer) && size_cost >= 0
      @name = String(name).dup.freeze
      @args = args.map { |type| Types.normalize(type).freeze }.freeze
      @result = Types.normalize(returns).freeze
      unless registration || is_a?(InternalFunction) || (@args + [@result]).all? { |type| HostFunction.slot_name?(type) }
        raise Error.new('42704', 'host functions require existing types')
      end
      raise Error.new('22023', 'host function cost must be nonnegative') unless cost.is_a?(Integer) && cost >= 0
      raise Error.new('22023', 'invalid host function volatility') unless %i[immutable stable volatile].include?(volatility)
      raise Error.new('22023', 'semantic version must fit u32') unless semantic_version.is_a?(Integer) && semantic_version.between?(0, (1 << 32) - 1)
      @kernel, @batch_kernel = kernel || block, batch_kernel
      raise Error.new('22023', 'supply one scalar or batch kernel') unless [@kernel, @batch_kernel, lane_kernel].count(&:itself) == 1
      @cost, @volatility, @cross_core = cost, volatility, !!cross_core
      @component_id = component_id && String(component_id).dup.freeze
      @semantic_version = semantic_version
      @result_bounds = Types::INTEGER_BOUNDS[@result]
      @lane_kernel = lane_kernel
      freeze
    end
    # A slot names a fixed scalar type or an array of one (extensibility.md §4.2.6).
    def self.slot_name?(type)
      element = type.delete_suffix('[]')
      TypeDirectory.preloaded?(element) || element.match?(/\A[a-z_][a-z0-9_]*\z/) && !Types::BUILTIN_NAMES.include?(element)
    end

    def dependency
      return @registration.dependency if @registration
      { name: @name, arg_types: @args,
        result: @result, component_id: @component_id,
        semantic_version: @semantic_version }
    end
    def call(arguments, engine = HostRegistry.engine)
      arguments = arguments.map { |value| HostValues.copy(value) }
      if @kernel && @context
        return @kernel.call(HostCallContext.new(engine, @volatility), *arguments)
      end
      return @kernel.call(*arguments) if @kernel
      return call_lane(arguments) if @lane_kernel
      out = []
      begin
        @batch_kernel.call(arguments.map { |value| [value] }, out)
      rescue StandardError
        raise Error.new('22000', 'batch kernel error does not identify a failing row') unless out.empty?
        raise
      end
      raise Error.new('22000', 'batch kernel must append one result per row') unless out.length == 1
      out.first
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
  end

  module HostEnvironment
    def register_function(function = nil, name: nil, **options, &block)
      function ||= HostFunction.new(name, **options, &block)
      raise Error.new('22023', 'expected HostFunction') unless function.is_a?(HostFunction)
      if @functions.any? { |entry| entry.name == function.name && entry.args == function.args }
        raise Error.new('42723', 'host function signature is already registered')
      end
      (function.args + [function.result]).each do |type|
        element = type.delete_suffix('[]')
        raise Error.new('42704', "type \"#{element}\" does not exist") unless TypeDirectory.preloaded?(element) || @host.type?(element)
      end
      with(functions: @functions + [function])
    end
    alias with_function register_function
  end
  Environment.include(HostEnvironment)

  module HostFunctionBindings
    def function(node, scope, wanted)
      return super unless @engine.host_function_name?(node[:name]) && !Functions.aggregate_call?(node)
      node = @engine.expand_function_arguments(node) { |arg| binding_operand(arg, scope) }
      types = (node[:args] || []).map { |arg| expression(arg, scope) || 'unknown' }
      return super if @engine.builtin_function_signature?(node[:name], types)
      begin
        entry = @engine.resolve_host_function(node[:name], types)
      rescue Error => error
        raise unless error.sqlstate == '42883' && ArgCoercion.eligible?(node)
        sources = node[:args].each_with_index.map do |arg, i|
          ArgCoercion.source(arg[:kind], arg[:untyped], types[i], arg[:value])
        end
        candidate = ArgCoercion.select(node[:name], sources, types, @engine.host_functions_named(node[:name]))
        raise unless candidate
        return super if candidate.entry
        entry = candidate.host
      end
      (node[:args] || []).each_with_index do |arg, index|
        expression(arg, scope, entry.args[index]) if arg[:kind] == :param
      end
      entry.result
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
      unless @native_host_functions && @native_host_environment.equal?(@environment)
        functions = {}
        @environment&.functions&.each { |entry| (functions[entry.name] ||= []) << entry }
        functions.each_value(&:freeze)
        @native_host_functions = functions.freeze
        @native_host_environment = @environment
      end
      @native_host_functions.fetch(name, NO_HOST_FUNCTIONS)
    end
    def host_random(count)
      raise Error.new('22023', 'invalid random byte count') unless count.is_a?(Integer) && count.between?(0, 65_536)
      bytes = @environment.random.bytes(count)
      raise Error.new('58000', 'random source returned wrong byte count') unless bytes.bytesize == count
      bytes
    end
    def host_function_name?(name) = !host_functions_named(name).empty?
    def builtin_function_name?(name)
      FunctionCatalog::SIGNATURES.key?(name) || Functions.aggregate?(name) ||
        Functions::WINDOWS.include?(name) || Types::RANGES.key?(Types.normalize(name)) ||
        %w[nextval currval setval lastval coalesce greatest least nullif extract grouping
           mode percentile_cont percentile_disc timezone date_trunc mod div gcd lcm width_bucket json_object_agg jsonb_object_agg].include?(name)
    end
    def builtin_function_signature?(name, types)
      return true if %w[mod div gcd lcm].include?(name) && types.all? { |type| Types::INTEGER_BITS.key?(type) || type == 'decimal' }
      !!Functions.resolve_signature(name, types)
    rescue Error => error
      raise unless error.sqlstate == '42883'
      false
    end
    def resolve_host_function(name, types)
      candidate = nil
      host_functions_named(name).each do |entry|
        next unless entry.args.length == types.length
        matches = true
        index = 0
        while index < types.length
          actual = types[index]
          unless entry.args[index] == actual || actual == 'unknown' || actual == 'null'
            matches = false
            break
          end
          index += 1
        end
        next unless matches
        next if candidate && entry.component != candidate.component
        raise Error.new('42725', "function #{name} is ambiguous") if candidate
        candidate = entry
      end
      raise Error.new('42883', "function #{name}(#{types.join(', ')}) does not exist") unless candidate
      candidate
    end
    def compile(node, columns)
      unless node[:kind] == :call && host_function_name?(node[:name])
        resolved = super
        if node[:kind] == :call && resolved.kind == :call && !builtin_function_name?(node[:name])
          raise Error.new('42883', "function #{node[:name]} does not exist")
        end
        return resolved
      end
      return super if Functions.aggregate_call?(node)
      arguments = (node[:args] || []).map { |arg| compile(arg, columns) }
      return super if builtin_function_signature?(node[:name], arguments.map(&:type))
      begin
        function = resolve_host_function(node[:name], arguments.map(&:type))
      rescue Error => error
        raise unless error.sqlstate == '42883' && ArgCoercion.eligible?(node)
        # No signature matches as written: the coercion pass ranks built-in rows and host
        # functions together, a built-in winning a tie (arg-coercion.md §4.2).
        candidate = ArgCoercion.select(node[:name], ArgCoercion.expression_sources(arguments),
                                       arguments.map(&:type), host_functions_named(node[:name]))
        raise unless candidate
        return super if candidate.entry
        function = candidate.host
        arguments = adopt_coercions(arguments, candidate)
      end
      if node[:over] || node[:filter] || node[:distinct] || node[:within_group] || !(node[:order_by] || []).empty?
        raise Error.new('42809', 'host scalar function is not an aggregate or window function')
      end
      arguments.each_with_index do |argument, index|
        argument.type = function.args[index] if %w[unknown null].include?(argument.type)
      end
      Expression.new(kind: :host_call, type: function.result, value: function, args: arguments)
    end
    def evaluate(expression, row, group = nil)
      return super unless expression.kind == :host_call
      function = expression.value
      charge_checked(function.cost) unless function.self_charged?
      value = @host_batch_stack ? host_batch_outcome(expression, row) : HostBatches::MISSING_OUTCOME
      if value.equal?(HostBatches::MISSING_OUTCOME)
        if expression.args.length == 1
          argument = evaluate(expression.args[0], row, group)
          if function.is_a?(InternalFunction) && domain_erase(function.definition[:args].first)
            domain_check(argument, function.definition[:args].first)
          end
          return nil if function.strict && argument.nil?
          charge_checked(function.size_cost * argument.bytesize) if function.size_cost.positive? && argument
          value = function.call_one(argument, self)
        else
          values = expression.args.map { |argument| evaluate(argument, row, group) }
          if function.is_a?(InternalFunction)
            function.definition[:args].each_with_index do |t, i|
              domain_check(values[i], t) if domain_erase(t)
            end
          end
          return nil if function.strict && values.any?(&:nil?)
          charge_checked(function.size_cost * values.compact.sum(&:bytesize)) if function.size_cost.positive?
          value = function.call(values, self)
        end
      end
      # LANGUAGE internal checks domain parameters only (builtin-registration.md D12).
      return nil if value.nil?
      type = function.result
      if (bounds = function.result_bounds)
        unless value.is_a?(Integer)
          raise Error.new('22000', "host function #{function.name} returned #{Types.infer(value)}, expected #{type}")
        end
        raise Error.new('22003', "#{type} out of range") if value < bounds[0] || value >= bounds[1]
        return value
      end
      if type.end_with?('[]')
        value = host_array_result(value, type)
        raise Error.new('22000', "host function #{function.name} did not return #{type}") unless value
        return value
      end
      valid = if type == 'f32' || type == 'f64'
        value.is_a?(Float)
      else
        Types.infer(value) == type
      end
      raise Error.new('22000', "host function #{function.name} returned #{Types.infer(value)}, expected #{type}") unless valid
      value = cast_value(value, type, source_type: type) if type == 'f32'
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
          raise Error.new('22003', "#{element} out of range") if item < bounds[0] || item >= bounds[1]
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
      return false if expression.is_a?(Expression) && expression.kind == :host_call
      super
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
    def index_host_dependencies(index, scope)
      roots = (index[:elements] || []).map { |element| element[:expr] } + [index[:where]].compact
      dependencies = roots.flat_map do |node|
        expression = compile(node, scope)
        validate_index_dependencies(expression)
        host_dependencies(expression)
      end
      (index[:elements] || []).each do |element|
        type = element[:host_type]
        next unless type
        symbol = element[:op]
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
          function = resolve_host_function(dependency[:name], types)
        end
        bound = dependency.fetch(:roles, ['']).all? do |role|
          if role.empty?
            true
          elsif role == '::'
            host_registry.cast(types.first, function.result)&.function == function
          elsif types.size == 1
            host_registry.prefix_operators_for(role).include?(function)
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
    def refresh_primary_indexes
      skipped = {}
      @tables = @tables.transform_values do |table|
        indexes = table[:indexes]
        usable = indexes.select { |index| host_index_usable?(index) }
        next table if usable.length == indexes.length
        skipped[table[:name]] = indexes
        table.merge(indexes: usable)
      end
      super
    ensure
      skipped&.each { |name, indexes| @tables[name] = @tables[name].merge(indexes: indexes) if @tables[name] }
    end
    def create_index(statement)
      stored = table(statement[:table])
      dependencies = index_host_dependencies(statement, table_columns(stored))
      super(statement.merge(host_deps: dependencies))
    end
    def alter_table(statement)
      previous = @host_alter_checks
      original = @tables[statement[:name]]
      @host_alter_checks = if original
        { original: original[:constraints].select { |item| item[:kind] == :check }.map { |item| item[:name] },
          retype: (statement[:actions] || []).any? { |action| action[:kind] == :set_type } }
      end
      super
    ensure
      @host_alter_checks = previous
    end
    def validate_definition(table)
      original = table[:constraints]
      # Existing checks are resolved only by an operation which evaluates them.
      # Retyping validates every surviving row and therefore records new pins.
      selected = original.reject do |constraint|
        @host_alter_checks && !@host_alter_checks[:retype] && constraint[:kind] == :check &&
          constraint[:host_deps] && !constraint[:host_deps].empty? &&
          @host_alter_checks[:original].include?(constraint[:name])
      end
      if @host_alter_checks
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
        if constraint.key?(:host_deps) && !@host_alter_checks&.dig(:retype)
          verify_host_dependencies(constraint[:host_deps], "check #{constraint[:name]}")
        else
          constraint[:host_deps] = dependencies
        end
      end
    end
    def validate_rows(table, rows)
      if @host_cascade_deletes&.include?(table[:name])
        return super(table.merge(constraints: table[:constraints].reject { |item| item[:kind] == :check }), rows)
      end
      scope = table_columns(table)
      table[:constraints].each do |constraint|
        next unless constraint[:kind] == :check
        verify_host_dependencies(constraint[:host_deps], "check #{constraint[:name]}")
        actual = host_dependencies(compile_bound(constraint[:expr], scope, constraint[:host_deps]), check: true)
        if constraint[:host_deps] && actual != constraint[:host_deps]
          raise Error.new('XX002', 'CHECK resolved host dependency changed')
        end
      end
      table[:indexes].each { |index| verify_index_bindings(index) }
      super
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
    def enforce_references(parent, changes, operation, visited = {})
      previous = @host_cascade_deletes
      @host_cascade_deletes = []
      unless changes.empty?
        @tables.each_value do |child|
          child[:constraints].each do |foreign|
            next unless foreign[:kind] == :foreign_key && foreign[:table] == parent[:name]
            names = foreign[:ref_columns] || parent[:constraints].find { |item| item[:kind] == :primary_key }&.dig(:columns)
            next unless names
            ordinals = names.map { |name| parent[:columns].index { |column| column[:name] == name } }
            next unless changes.any? { |before, after| !after || ordinals.any? { |ordinal| before[ordinal] != after[ordinal] } }
            action = foreign[operation == :delete ? :on_delete : :on_update]
            if operation == :delete && action == :cascade
              @host_cascade_deletes << child[:name]
            elsif %i[cascade set_null set_default].include?(action)
              mutation_checks(child)
              if action == :set_default
                foreign[:columns].each do |name|
                  column = child[:columns].find { |item| item[:name] == name }
                  compile(column[:default], []) if column[:default]
                end
              end
            end
          end
        end
      end
      super
    ensure
      @host_cascade_deletes = previous
    end
    def reindex(statement)
      reindex_targets(statement).each do |stored, indexes|
        replacements = indexes.to_h do |index|
          dependencies = with_stored_bindings(index[:host_deps]) { index_host_dependencies(index, table_columns(stored)) }
          # Updating the dependency list invalidates the secondary metadata.
          # Its next refresh must keep the freshly rebuilt tree, even when
          # every table row is still identical to the imported snapshot.
          [index[:name], index.except(:storage_tree_profile, :storage_gist_profile).merge(host_deps: dependencies)]
        end
        @tables[stored[:name]] = stored.merge(indexes: stored[:indexes].map { |index| replacements[index[:name]] || index })
      end
      super
    end
  end
  Engine.prepend(HostFunctions)
end
