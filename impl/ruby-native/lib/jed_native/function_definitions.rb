# frozen_string_literal: true

module JedNative
  # grammar.md §62. Type spellings in a signature omit typmods.
  class Parser
    # A type of a definition without its modifier, and the index of its first token.
    def definition_type
      at = @index
      [type_name.first, at]
    end

    # A list of types that keeps where each was written.
    def definition_types(types)
      placed(types.map(&:first), nil, types: types.map(&:last))
    end

    def definition_parameter(defaults: false)
      accept('in') if at?('in') && identifier_token?(1)
      unsupported('OUT and INOUT parameters are not supported') if (at?('out') || at?('inout')) && identifier_token?(1)
      variadic = at?('variadic') && identifier_token?(1) && accept('variadic')
      name = identifier if parameter_name?
      type, at = definition_type
      param = { name: name, type: type, variadic: variadic }
      if defaults && (accept('default') || accept('='))
        default = written { expression }
        param[:default], param[:default_expression] = default.text, default
      end
      placed(param, nil, type: at)
    end

    # A word names the parameter unless what follows it ends or continues a type.
    def parameter_name?
      return false unless identifier_token? && identifier_token?(1)
      return false if at?('default', 1) || at?('array', 1) || at?('order', 1) && at?('by', 2)
      return true if current.kind == :identifier
      rest = case current.value
             when 'double' then %w[precision]
             when 'character', 'char', 'nchar', 'national' then %w[varying character char]
             when 'timestamp', 'time' then %w[with without]
             when 'interval' then %w[year month day hour minute second]
             else return true
             end
      rest.none? { |word| at?(word, 1) }
    end

    def definition_parameters(defaults: false)
      expect('(')
      return [] if accept(')')
      params = separated { definition_parameter(defaults: defaults) }
      expect(')')
      params
    end

    def create_function_statement(replace)
      name = identifier
      statement = { kind: :create_function, name: name, params: definition_parameters(defaults: true), result: nil,
                    version: 0, returns: 0, columns: nil, replace: replace }
      options = {}
      result_at = nil
      while identifier_token?
        if at?('returns') && !at?('null', 1)
          redundant_function_option if statement[:result]
          advance
          result_at = function_result(statement)
        else
          function_option(options)
        end
      end
      syntax('unexpected trailing token') unless current.kind == :eof || at?(';')
      raise Error.new('42P13', 'function result type must be specified') unless statement[:result]
      raise Error.new('42P13', 'no language specified') unless options.delete('language')
      raise Error.new('42P13', 'no function body specified') unless options.key?('as')
      if options.delete('window')
        semantic('42P13', 'window functions cannot return sets') unless statement[:returns].zero?
        statement[:returns] = 3
      end
      statement[:args] = statement[:params].map { |param| param[:type] }
      placed(statement.merge(kernel: options.delete('as'), options: options), nil, result: result_at)
    end

    # RETURNS: a type, a set of one, or a table of named columns.
    def function_result(statement)
      if at?('table') && at?('(', 1)
        advance
        columns = definition_parameters
        reject('42601', 'a RETURNS TABLE column is a name and a type') if columns.empty? || columns.any? { |column| !column[:name] || column[:variadic] }
        statement.update(result: '', returns: 2, columns: columns)
        return
      end
      statement[:returns] = 1 if accept('setof')
      statement[:result], at = definition_type
      at
    end

    def redundant_function_option
      raise Error.new('42601', 'conflicting or redundant options')
    end

    def function_option(options)
      word = current.value
      case word
      when 'security', 'external', 'set', 'parallel', 'support', 'transform'
        unsupported("#{word.upcase} is not supported in CREATE FUNCTION")
      when 'return', 'begin' then syntax('a SQL function body is not supported: only LANGUAGE internal is')
      when 'returns', 'called', 'language', 'as', 'immutable', 'stable', 'volatile', 'strict', 'leakproof', 'not', 'cost', 'rows', 'window'
        advance
      else syntax('unknown function option')
      end
      key, value = word, true
      case word
      when 'language'
        language = advance
        named = %i[word identifier string].include?(language.kind)
        reject('42601', 'only LANGUAGE internal is supported') unless named && language.value.downcase == 'internal'
      when 'as'
        syntax('expected a kernel name') unless current.kind == :string
        value = advance.value
      when 'immutable', 'stable', 'volatile' then key, value = 'volatility', word
      when 'returns', 'called'
        expect('null') if word == 'returns'
        %w[on null input].each { |part| expect(part) }
        key, value = 'strict', word == 'returns'
      when 'leakproof', 'not'
        expect('leakproof') if word == 'not'
        key, value = 'traps', word == 'not'
      when 'cost'
        value = advance
        reject('42601', 'COST takes an integer') unless value.kind == :integer
        value = value.value
      when 'rows' then value = signed_integer
      end
      reject('42601', 'conflicting or redundant options') if options.key?(key)
      raise Error.new('42P13', 'only one AS item needed for language "internal"') if key == 'as' && at?(',')
      options[key] = value
    end

    def function_target
      name = identifier
      return { name: name, args: nil } unless at?('(')
      params = definition_parameters
      { name: name, args: parameter_types(params) }
    end

    # The parameters' types, with where each was written.
    def parameter_types(params)
      SourcePosition.mark(params.map { |param| param[:type] }, nil, types: params.map { |param| SourcePosition.part(param, :type) })
    end

    def drop_function_statement
      skip = if_exists
      targets = separated { function_target }
      cascade = accept('cascade')
      accept('restrict') unless cascade
      { kind: :drop_function, if_exists: skip, targets: targets, cascade: cascade }
    end

    def alter_function_statement
      target = function_target
      unsupported('only RENAME TO is supported for functions') unless accept('rename')
      expect('to')
      { kind: :alter_function, target: target, new_name: identifier }
    end
  end

  # The operation is selected only from the kernel catalog. No SQL-supplied
  # name becomes Ruby dispatch, and a host type crosses the call as its lane.
  class InternalFunction < HostFunction
    INTEGER_OPS = { 'add' => '+', 'sub' => '-', 'mul' => '*', 'div' => '/', 'mod' => '%' }.freeze
    OPERATORS = { 'add' => '+', 'sub' => '-', 'mul' => '*', 'div' => '/', 'mod' => '%', 'neg' => '-',
                  'bitand' => '&', 'bitor' => '|', 'bitxor' => '#', 'bitnot' => '~', 'shl' => '<<', 'shr' => '>>',
                  'eq' => '=', 'ne' => '<>', 'lt' => '<', 'gt' => '>', 'le' => '<=', 'ge' => '>=',
                  'and' => 'and', 'or' => 'or', 'not' => 'not', 'concat' => '||', 'like' => 'like', 'ilike' => 'ilike',
                  'is_distinct_from' => 'is distinct from', 'is_not_distinct_from' => 'is not distinct from',
                  'is_null' => 'is null', 'is_not_null' => 'is not null',
                  'range_union' => '+', 'range_difference' => '-', 'range_intersect' => '*',
                  'contains' => '@>', 'contained_by' => '<@', 'overlaps' => '&&' }.freeze

    # The built-in a kernel other than an integer one runs: its name, its
    # argument types, and the host type of its result, if any.
    Builtin = Struct.new(:name, :operator, :types, :host)

    attr_reader :definition, :builtin

    def initialize(name, definition:, builtin: nil, **options, &block)
      @definition, @builtin = definition, builtin
      @notation = DefinitionNotation.read(definition).freeze
      super(name, **options, &block)
    end

    def component = :database
    def names = @notation[0]
    def defaults = @notation[1]
    def variadic = @notation[2]
    def default_expression(engine, index, _type) = engine.compile_parameter_default(defaults[index])

    # The function over a call's types, where its own are polymorphic.
    def for_types(engine, types, result)
      return self unless generic?
      InternalFunction.bind(@definition.merge(args: types, result: result), engine.host_registry, engine).registered_as(self)
    end

    def registered_as(function)
      copy = dup
      copy.instance_variable_set(:@registration, function)
      copy.freeze
    end

    # Each session binds the definitions again, so an index that one of them planned is matched to a
    # call of another by the definition. A call over its own types matches no other.
    def ==(other)
      equal?(other) || other.instance_of?(self.class) && !@registration && !other.registration &&
        [name, component_id, definition] == [other.name, other.component_id, other.definition]
    end

    protected attr_reader :registration

    def engine_kernel? = FunctionCatalog::KERNELS.key?(@definition[:kernel])

    # The built-in expression charges its own node.
    def self_charged? = !@builtin.nil?

    def call(arguments, engine = HostRegistry.engine)
      return super unless @builtin
      value = engine.evaluate(engine.kernel_expression(self), arguments.map { |v| v.is_a?(HostValue) ? v.lane : v })
      value.nil? || !@builtin.host ? value : @builtin.host.value(@builtin.host.check_lane(value))
    end

    def call_one(argument, engine = HostRegistry.engine) = @builtin ? call([argument], engine) : super

    def dependency
      return @registration.dependency if @registration
      super.merge(stored_identity)
    end

    def stored_identity = { origin: 1, arg_types: @definition[:args], result: @definition[:result] }
    private :stored_identity

    FACT_NAMES = { 'volatility' => 'volatility', 'strict' => 'strictness', 'traps' => 'leakproofness', 'cost' => 'cost', 'rows' => 'row estimate' }.freeze

    # A definition's facts are its kernel's, so a clause that states one is a check of it.
    def self.check_restated_facts(defn, facts)
      FACT_NAMES.each do |key, name|
        next if !defn[:options]&.key?(key) || defn[:options][key] == facts[key]
        raise Error.new('22023', "function #{defn[:name]}: kernel #{defn[:kernel]} has another #{name}",
                        detail: "A function's #{name} is its kernel's: a definition may restate it, not change it.")
      end
    end

    def self.bind(definition, registry, engine)
      defn = definition.merge(args: definition[:args].map { |t| engine.domain_param_type(t) },
                              result: engine.domain_param_type(definition[:result]))
      name = defn[:kernel]
      if (binder = registry.kernels[name])
        signature = definition[:args].map do |type|
          { type: type, enum: engine.enum_type(type)&.labels&.map(&:first),
            fields: engine.storage_type_registry[type] || engine.routine_table_fields(type), domain: engine.domain_type(type),
            component: registry.type(type)&.component_id, table: !engine.routine_table_fields(type).nil? }
        end
        return binder.call(definition, defn, signature)
      end
      facts = FunctionCatalog::KERNELS.fetch(name) { raise Error.new('42883', "unknown kernel #{name}") }
      raise Error.new('0A000', "function #{defn[:name]}: engine kernel #{name} is not offered to a registration") if facts['reserved']
      raise Error.new('XX002', 'kernel version changed') unless defn[:version].zero?
      unless defn[:returns].zero? && facts['args'].size == defn[:args].size && defn[:params].none? { |p| p[:variadic] }
        raise Error.new('22023', 'signature does not match kernel')
      end
      (facts['args'] + [facts['result']]).zip(defn[:args] + [defn[:result]]).each do |slot, type|
        raise Error.new('22023', "type #{type} does not match kernel #{name}") unless admits?(slot, type, registry)
      end
      check_restated_facts(defn, facts.merge('cost' => 1))
      over_engine_kernel(defn, facts, registry, definition: definition, component_id: name)
    end

    # Whether a contract slot takes a type: by its layout class, or as one of the scalar types that
    # the slot lists.
    def self.admits?(slot, type, registry)
      host = registry.type(type)
      layout = host ? HostType.layout_name(host.cls, host.width) : FunctionCatalog::KERNEL_CLASSES[type]
      slot['classes']&.include?(layout) || slot['types']&.include?(type) && !type.end_with?('[]') || false
    end

    def self.over_engine_kernel(defn, facts, registry, **options)
      name, target = defn.values_at(:kernel, :result)
      host = registry.type(target)
      if (match = /\Aint(?:16|32|64)_(add|sub|mul|div|mod|neg|abs|to_int16|to_int32|to_int64)\z/.match(name))
        op = match[1]
        lane = host ? HostType::INT_NAMES.fetch(host.cls) : target
        evaluate = lambda do |a, b = nil|
          case op
          when 'neg' then Types.unary('-', a, type: lane)
          when 'abs' then a.abs
          when 'to_int16', 'to_int32', 'to_int64' then Types.cast(a, lane)
          else Types.binary(INTEGER_OPS.fetch(op), a, b, type: lane)
          end
        end
      elsif facts['builtin'] && !facts['aggregate']
        lanes = defn[:args].map { |type| (arg = registry.type(type)) ? HostType::INT_NAMES.fetch(arg.cls, type) : type }
        operator = OPERATORS[facts['builtin']] unless name == 'decimal_div_trunc'
        builtin = Builtin.new(facts['builtin'], operator, lanes, host)
      else
        raise Error.new('0A000', "kernel #{name} is unavailable")
      end
      new(defn[:name], builtin: builtin, args: defn[:args], returns: target, cross_core: true, **engine_facts(facts), **options) do |*args|
        value = evaluate.call(*args.map { |v| v.is_a?(HostValue) ? v.lane : v })
        host ? host.value(host.check_lane(value)) : value
      end
    end

    def self.engine_facts(facts)
      { strict: facts.fetch('strict'), volatility: facts.fetch('volatility').to_sym, traps: facts.fetch('traps'),
        preserves_equality: facts.fetch('preserves_equality', false), keeps_inputs: facts.fetch('keeps_inputs', false) }
    end
  end

  # A host's function that names an engine kernel (extensibility.md §4.2.5): its calls run the
  # built-in that uses the kernel, at that built-in's cost.
  class KernelFunction < InternalFunction
    attr_reader :names, :defaults, :variadic, :component

    def self.declare(name, args, returns, kernel, registry, component_id: nil, semantic_version: 0, names: [], defaults: [], variadic: false, **declared)
      invalid = ->(message) { raise Error.new('22023', "host function #{name}: engine kernel #{kernel} #{message}") }
      facts = FunctionCatalog::KERNELS.fetch(kernel) { raise Error.new('42883', "host function #{name}: engine kernel \"#{kernel}\" does not exist") }
      raise Error.new('0A000', "host function #{name}: engine kernel #{kernel} is not offered to a registration") if facts['reserved']
      invalid.call('is an aggregate kernel') if facts['aggregate']
      args = args.map { |slot| HostSlots.normalize(slot) }.freeze
      returns = HostSlots.normalize_result(returns, args)
      invalid.call("takes #{facts['args'].length} arguments, not #{args.length}") unless facts['args'].length == args.length
      position = HostSlots.input_position(returns)
      result = position ? args[position] : returns
      result = args.find { |slot| HostSlots.family(slot) } if returns == 'promoted'
      (args + [result]).zip(facts['args'] + [facts['result']]) do |slot, contract|
        members = HostSlots::FAMILY_MEMBERS.fetch(HostSlots.family(slot), [slot])
        unmet = members.find { |type| !admits?(contract, type, registry) }
        invalid.call("does not take type #{unmet}") if unmet
      end
      known = engine_facts(facts)
      declared.each do |fact, value|
        invalid.call("has its own #{fact}") unless known.key?(fact) && known[fact] == value
      end
      definition = { name: name, kernel: kernel, args: args, result: returns, params: args.map { |type| { type: type } }, returns: 0, version: 0 }.freeze
      options = { definition: definition, component_id: component_id, semantic_version: semantic_version, names: names, defaults: defaults, variadic: variadic }
      return over_engine_kernel(definition, facts, registry, **options) unless args.any? { |slot| HostSlots.generic?(slot) }
      new(name, args: args, returns: returns, cross_core: true, **known, **options) { |*| raise Error.new('XX000', 'a generic kernel function has no types') }
    end

    def default_expression(_engine, index, type) = Expression.new(kind: :literal, type: type, value: defaults[index], extra: { kind: :literal })

    private

    def stored_identity = {}
  end

  module FunctionDefinitions
    # The catalog array is replaced, never mutated. Compiled calls belong to
    # this engine and are rebuilt after a rollback or a change of environment.
    def routine_table_fields(name) = @tables.dig(name, :columns)

    # The built-in expression over a call's arguments, compiled once.
    def kernel_expression(function)
      @kept.kernel_expressions ||= {}.compare_by_identity
      @kept.kernel_expressions[function] ||= begin
        builtin = function.builtin
        operands = builtin.types.each_with_index.map do |type, i|
          { kind: :resolved_expression, expression: Expression.new(kind: :column, type: type, value: i) }
        end
        node = if builtin.operator.nil? then { kind: :call, name: builtin.name, args: operands }
               elsif operands.length == 1 then { kind: :unary, op: builtin.operator, expr: operands.first }
               else { kind: :binary, op: builtin.operator, left: operands[0], right: operands[1] }
               end
        compile(node, builtin.types.map { |type| { name: 'argument', type: type } })
      end
    end

    def internal_functions
      return {} if !@stored_definitions || @stored_definitions.empty?
      if !@kept.bound_definitions.equal?(@stored_definitions) || !@kept.bound_environment.equal?(@environment)
        bound = {}
        @stored_definitions.each do |definition|
          next unless definition[:group] == FileFormat::CAT_FUNCTION && definition[:returns].zero?
          begin
            function = InternalFunction.bind(definition, @environment&.host || HostRegistry::EMPTY, self)
          rescue Error
            # Keep an unavailable scalar overload in resolution. Skipping it
            # could silently redirect an exact call to another signature.
            next unless definition[:returns].zero?
            begin
              function = InternalFunction.new(definition[:name], definition: definition, args: definition[:args],
                                              returns: definition[:result], component_id: nil) do |*|
                raise Error.new('XX002', 'SQL function kernel is unavailable')
              end
            rescue Error
              next # signatures outside the scalar ABI are catalog-only
            end
          end
          (bound[definition[:name]] ||= []) << function
        end
        @kept.bound_definitions, @kept.bound_environment, @kept.bound_functions = @stored_definitions, @environment, bound
        @kept.kernel_expressions = nil
      end
      @kept.bound_functions
    end

    def definitions_for_type(name)
      (@stored_definitions || []).select do |d|
        (d[:args] + [d[:result], d[:state], d[:moving_state]] + Array(d[:columns]).map(&:last)).compact.any? do |type|
          type.delete_suffix('[]') == name
        end
      end
    end

    ROUTINE_CHANGES = %i[create_function alter_function drop_function create_aggregate drop_aggregate
                         create_operator drop_operator create_cast drop_cast].freeze

    def dispatch(statement)
      return super.tap { retype_views } if ROUTINE_CHANGES.include?(statement[:kind])
      return super if !@stored_definitions || @stored_definitions.empty?
      case statement[:kind]
      when :drop_type, :drop_domain, :drop_table
        drop_type_definitions(statement)
      when :alter_table, :alter_type
        return keep_kernel_shapes(statement) { super } unless definitions_for_type(statement[:name]).empty?
      end
      super
    end

    # A changed row type or enum must still have the shape that the kernels over it declare.
    def keep_kernel_shapes(statement)
      name = statement[:name]
      raise Error.new('0A000', "cannot rename #{name} because a definition names its type") if statement[:action] == :rename
      shaped = definitions_for_type(name).select { |defn| meets_kernel?(defn) }
      result = yield
      @stored_definitions = @stored_definitions.dup
      if (broken = shaped.find { |defn| !meets_kernel?(defn) })
        table = statement[:kind] == :alter_table
        what, use, shape = table ? ['table', 'row type', 'fields of the composite'] : ['type', 'labels', 'labels of the enum']
        raise Error.new('2BP01', "cannot alter #{what} #{name} because #{definition_text(broken)} depends on its #{use}",
                        detail: "Kernel #{broken[:kernel]} declares the #{shape} it takes.")
      end
      result
    end

    def meets_kernel?(defn)
      return false unless defn[:group] == FileFormat::CAT_FUNCTION && defn[:returns].zero? && host_registry.kernels.key?(defn[:kernel])
      InternalFunction.bind(defn, host_registry, self)
      true
    rescue Error => error
      raise unless error.sqlstate == '22023'
      false
    end

    def host_functions_named(name)
      additions = internal_functions[name] if @stored_definitions && !@stored_definitions.empty?
      additions ? super + additions : super
    end

    # A DEFAULT's text, compiled where a call omits the parameter.
    def compile_parameter_default(param)
      @underway.definition_depth ||= 0
      raise Error.new('54001', 'function expansion too deep') if @underway.definition_depth >= 64
      @underway.definition_depth += 1
      value = Parser.new(param[:default]).parse_expression
      # A default is a cast to its parameter's type, whatever type it already has.
      converted = compile({ kind: :cast, type: param[:type], expr: value }, [])
      converted.extra = converted.extra.merge(parameter_default: true) if domain_erase(param[:type])
      converted
    ensure
      @underway.definition_depth -= 1
    end

    def function_definition(target, skip: false)
      defs = (@stored_definitions || []).select do |defn|
        defn[:group] == FileFormat::CAT_FUNCTION && defn[:name] == target[:name] &&
          (!target[:args] || defn[:args] == target[:args])
      end
      return defs.first if defs.size == 1
      if defs.size > 1
        raise Error.new('42725', "function name \"#{target[:name]}\" is not unique", hint: 'Specify the argument list to select the function unambiguously.')
      end
      return if skip
      if aggregate_definitions.any? { |d| d[:name] == target[:name] && (!target[:args] || target[:args] == d[:args]) }
        raise Error.new('42809', "\"#{target[:name]}\" is an aggregate function", hint: 'Use DROP AGGREGATE to drop aggregate functions.')
      end
      raise Error.new('42883', "function #{target[:name]} does not exist")
    end

    def check_function_dependents(defn, reason)
      return if definition_uses(defn, [defn]).empty?
      raise Error.new('0A000', "cannot #{reason} #{definition_text(defn)} because other objects depend on it")
    end

    # DROP resolves a late-bound view against the current overload set.
    # The metadata pass has column types in scope and never evaluates the
    # view or calls the user's kernels (views.md §6.3).
    class ViewBindings < ParameterBindings
      def initialize(engine, query, target)
        super(engine, query)
        @target = target
      end

      def depends?
        query_columns
        @matched
      end

      # Whether an expression that reads no column uses the target.
      def reads_in?(node)
        expression(node, [])
        @matched
      end

      def relation(source, outer)
        if @target[:group] == FileFormat::CAT_FUNCTION && [1, 2].include?(@target[:returns]) &&
           source[:kind] == :function && source.dig(:expr, :name) == @target[:name]
          @matched = true
        end
        super
      end

      def resolve_expression(node, scope, wanted = nil)
        if node.is_a?(Hash) && !@matched
          if @target[:group] == FileFormat::CAT_OPERATOR
            if %i[binary unary].include?(node[:kind]) && node[:op] == @target[:name]
              args = node[:kind] == :unary ? [node[:expr]] : [node[:left], node[:right]]
              operands = args.map { |arg| binding_operand(arg, scope) }
              if operands.size == 2
                op = @engine.resolve_host_operator(node[:op], *operands)&.form&.entry
                @matched = op && op.args == @target[:args]
              else
                fn = @engine.resolve_host_operator(node[:op], *operands)&.form&.entry
                @matched = fn && ['', *fn.args] == @target[:args]
              end
            end
          elsif @target[:group] == FileFormat::CAT_AGGREGATE && node[:kind] == :call && node[:name] == @target[:name]
            args = (node[:args] || []).reject { |a| a[:kind] == :star }
            if @target[:kernel]
              arguments = args.map { |arg| @engine.host_call_argument(binding_operand(arg, scope)) }
              entry = @engine.host_aggregate_binding(node, arguments)&.form&.entry
              @matched = entry && entry.key == @target[:key]
            else
              @matched = true
            end
          elsif node[:kind] == :call && node[:name] == @target[:name] && @target[:returns].to_i.positive?
            @matched = true
          elsif node[:kind] == :call && node[:name] == @target[:name]
            operands = (node[:args] || []).map { |arg| binding_operand(arg, scope) }
            binding = @engine.host_function_binding(node, operands.map { |operand| @engine.host_call_argument(operand) })
            fn = binding&.form&.entry
            @matched = fn.is_a?(InternalFunction) && fn.definition[:key] == @target[:key]
          end
        end
        super
      end
    end

    def function_view_dependencies(defn)
      @views.filter_map do |name, view|
        next unless view[:query]
        if defn[:group] == FileFormat::CAT_CAST
          next applies_cast?(defn) { QueryPlanner.new(self).plan(view[:query]) } ? name : nil
        end
        next unless names_definition?(view[:query], defn)
        begin
          name if ViewBindings.new(self, view[:query], defn).depends?
        rescue Error
          # Keep the dependency when a stored view cannot currently bind.
          name
        end
      end
    end

    def cascade_definition_views(views)
      drop_dependent_views(views, true, except: views)
      views.each { |name| @views.delete(name) }
      sweep_matview_tables
    end

    def function_catalog_rows
      (@stored_definitions || []).select { |d| d[:group] == FileFormat::CAT_FUNCTION }.sort_by { |d| d[:key].b }.map do |defn|
        args = defn[:params].map do |p|
          parts = []
          parts << 'VARIADIC' if p[:variadic]
          parts << catalog_identifier(p[:name]) if p[:name]
          parts << p[:type]
          parts << "DEFAULT #{p[:default]}" if p[:default]
          parts.join(' ')
        end.join(', ')
        result = case defn[:returns]
                 when 1 then "SETOF #{defn[:result]}"
                 when 2
                   cols = defn[:columns].map { |name, type| "#{catalog_identifier(name)} #{type}" }
                   "TABLE(#{cols.join(', ')})"
                 else defn[:result]
                 end
        clause = defn[:returns] == 3 ? ' WINDOW' : ''
        sql = "CREATE FUNCTION #{catalog_identifier(defn[:name])}(#{args}) RETURNS #{result} LANGUAGE internal#{clause} AS #{SQLRender.string(defn[:kernel])}"
        [defn[:name], args, result, defn[:kernel], sql]
      end
    end

    PSEUDO_TYPES = %w[any anyelement anyarray anyenum anyrange anycompatible anycompatiblearray].freeze

    # A type that a definition's signature names exists.
    def check_signature_type(type, position)
      base = type.delete_suffix('[]')
      return if PSEUDO_TYPES.include?(type) || host_registry.type?(base) || @types.key?(base) || enum_type(base) || domain_type(base) ||
                TypeDirectory.preloaded?(base) || Types::RANGES.key?(base) || type == base && @tables.key?(type)
      raise Error.new('0A000', "an array of table #{base}'s row type in a signature is not supported", position: position) if @tables.key?(base)
      raise Error.new('42704', "type #{type} does not exist", position: position)
    end

    def check_concrete_type(type, position, use)
      check_signature_type(type, position)
      raise Error.new('0A000', "#{use} over pseudo-type #{type} is not supported", position: position) if PSEUDO_TYPES.include?(type)
    end

    # Whether the signature of a DROP IF EXISTS names a type that does not exist.
    def signature_type_missing?(types, if_exists)
      types.each_with_index { |type, i| check_signature_type(type, SourcePosition.part(types, :types)&.[](i)) }
      false
    rescue Error => error
      raise unless if_exists && error.sqlstate == '42704'
      true
    end

    def check_function_signature(stmt)
      stmt[:params].each { |param| check_signature_type(param[:type], SourcePosition.part(param, :type)) }
      columns = stmt[:columns]
      columns&.each_with_index do |column, i|
        at = SourcePosition.part(column, :type)
        raise Error.new('42P13', "parameter name \"#{column[:name]}\" used more than once", position: at) if columns.take(i).any? { |other| other[:name] == column[:name] }
        check_concrete_type(column[:type], at, 'a RETURNS TABLE column')
      end
      return if columns || stmt[:returns] == 1 && stmt[:result] == 'record'
      at = SourcePosition.part(stmt, :result)
      check_signature_type(stmt[:result], at)
      if stmt[:returns] == 1 && (@types.key?(stmt[:result]) || @tables.key?(stmt[:result]))
        raise Error.new('0A000', "RETURNS SETOF #{stmt[:result]} is not supported: declare its columns with RETURNS TABLE", position: at)
      end
    end

    def replace_error(message, existing, **fields)
      Error.new('42P13', message, hint: "Use DROP FUNCTION #{definition_text(existing).delete_prefix('function ')} first.", **fields)
    end

    # What CREATE OR REPLACE FUNCTION may not change (PostgreSQL's ProcedureCreate).
    def check_replacement(existing, stmt)
      window = existing[:returns] == 3
      if window != (stmt[:returns] == 3)
        raise Error.new('42809', 'cannot change routine kind', detail: "\"#{existing[:name]}\" is a #{'window ' if window}function.")
      end
      kinds, results = [existing, stmt].map { |defn| [1, 2].include?(defn[:returns]) }, [existing, stmt].map { |defn| row_result(defn) }
      message = 'cannot change return type of existing function'
      raise replace_error(message, existing) if kinds.uniq.size > 1 || results.map(&:first).uniq.size > 1
      raise replace_error(message, existing, detail: 'Row type defined by OUT parameters is different.') if results.uniq.size > 1
      existing[:params].zip(stmt[:params]) do |old, param|
        raise replace_error("cannot change name of input parameter \"#{old[:name]}\"", existing) if old[:name] && old[:name] != param[:name]
      end
      defaults = [existing, stmt].map { |defn| defn[:params].count { |param| param[:default] } }
      raise replace_error('cannot remove parameter defaults from existing function', existing) if defaults.last < defaults.first
    end

    # A function's result type, and the columns of one that returns rows of several.
    def row_result(defn)
      columns = defn[:columns]
      return [defn[:result]] unless columns
      columns.length == 1 ? [columns.first.last] : ['record', columns]
    end

    # A call form that changes could move a stored call to another overload (extensibility.md §8.0).
    def check_call_forms(existing, stmt)
      forms = [existing, stmt].map { |defn| defn[:params].map { |param| param.values_at(:name, :default).push(!!param[:variadic]) } }
      return if forms.uniq.size == 1
      bound = each_stored_expression.any? { |_, bindings| bindings&.any? { |binding| binds_definition?(binding, existing) } }
      raise Error.new('2BP01', "cannot change call forms of #{definition_text(existing)} because stored expressions depend on it") if bound
    end

    def change_function(stmt)
      defs = @stored_definitions || []
      case stmt[:kind]
      when :create_function
        refuse_reserved_function_name(stmt[:name])
        if !@allow_host_kernels && host_registry.kernels.key?(stmt[:kernel])
          raise Error.new('42501', 'binding host kernels is not permitted')
        end
        check_routine_kind(stmt)
        check_function_signature(stmt)
        rows = stmt[:options]['rows']
        raise Error.new('22023', 'ROWS must be positive') if rows && rows < 1
        raise Error.new('22023', 'ROWS is not applicable when function does not return a set') if rows && ![1, 2].include?(stmt[:returns])
        stmt = stmt.merge(columns: stmt[:columns].map { |column| column.values_at(:name, :type) }) if stmt[:columns]
        existing = function_definition(stmt, skip: true)
        if existing
          raise Error.new('42723', "#{definition_text(existing)} already exists with same argument types") unless stmt[:replace]
          check_replacement(existing, stmt)
        end
        if stmt[:params][0...-1].any? { |p| p[:variadic] } ||
           (stmt[:result].start_with?('any') && !stmt[:args].any? { |t| t.start_with?('any') })
          raise Error.new('42P13', 'invalid variadic or polymorphic parameter')
        end
        seen_default = false
        names = {}
        stmt[:params].each do |p|
          if p[:name]
            raise Error.new('42P13', 'duplicate parameter name') if names[p[:name]]
            names[p[:name]] = true
          end
          if p[:default]
            seen_default = true
          elsif seen_default
            raise Error.new('42P13', 'required parameter after a default')
          end
        end
        kernel = host_registry.kernels[stmt[:kernel]]
        if kernel.respond_to?(:validate_definition)
          kernel.validate_definition(stmt)
        elsif stmt[:returns].nonzero? && kernel
          raise Error.new('22023', 'expected a scalar definition')
        else
          InternalFunction.bind(stmt, host_registry, self)
        end
        stmt[:params].each { |param| validate_function_default(param) if param[:default] }
        check_call_forms(existing, stmt) if existing
        @stored_definitions = (defs - [existing]) + [FileFormat.new.function_entry(stmt)]
      when :drop_function
        targets = stmt[:targets].filter_map do |target|
          function_definition(target, skip: stmt[:if_exists]) unless signature_type_missing?(target[:args] || [], stmt[:if_exists])
        end.uniq
        return Result.new if targets.empty?
        drop_definitions(targets, stmt[:cascade])
      when :alter_function
        signature_type_missing?(stmt[:target][:args] || [], false)
        old = function_definition(stmt[:target])
        refuse_reserved_function_name(stmt[:new_name])
        check_routine_kind(old.merge(name: stmt[:new_name]))
        check_function_dependents(old, 'rename')
        replacement = old.merge(name: stmt[:new_name])
        raise Error.new('42723', 'function already exists') if function_definition(replacement, skip: true)
        @stored_definitions = (defs - [old]) + [FileFormat.new.function_entry(replacement)]
      end
      catalog_changed
      Result.new
    end

    def routine_kind(stmt)
      %i[scalar set set window].fetch(stmt[:returns])
    end

    def refuse_reserved_function_name(name)
      raise Error.new('42939', "function name #{name} is reserved (the jed_ prefix is reserved for system objects)") if name.start_with?('jed_')
    end

    def check_routine_kind(stmt)
      name = stmt[:name]
      kind = routine_kind(stmt)
      Functions.check_builtin_kind(name, { scalar: 'scalar', set: 'set-returning', window: 'window' }.fetch(kind))
      raise Error.new('42723', 'name belongs to an aggregate') if host_registry.aggregates.key?(name) || aggregate_definitions.any? { |d| d[:name] == name }
      conflict = (@stored_definitions || []).any? do |d|
        d[:group] == FileFormat::CAT_FUNCTION && d[:name] == name && d[:args] != stmt[:args] && routine_kind(d) != kind
      end
      conflict ||= kind != :window && host_registry.windows.key?(name)
      conflict ||= kind != :set && host_registry.sets.key?(name)
      conflict ||= kind != :scalar && @environment&.functions&.any? { |entry| entry.name == name }
      raise Error.new('42723', 'incompatible routine kind') if conflict
    end

    def validate_function_default(param)
      node = param[:default_expression]
      visit_view_nodes(node) do |child|
        case child[:kind]
        when :column then raise Error.new('0A000', 'cannot use column reference in DEFAULT expression')
        when :subquery, :exists, :array_query then raise Error.new('0A000', 'cannot use subquery in DEFAULT expression')
        when :param then raise Error.new('42P02', "there is no parameter $#{child[:index]}")
        when :call then raise Error.new('42803', 'aggregate functions are not allowed in DEFAULT expressions') if Functions.aggregate_call?(child)
        end
      end
      type = domain_param_type(param[:type])
      raise Error.new('0A000', "a default for a parameter of type #{type} is not supported (a call decides its type)") if PSEUDO_TYPES.include?(type)
      value = compile(node, [])
      checked = !%w[unknown null].include?(value.type) && !host_type?(type) && !type.end_with?('[]') && !@types.key?(type)
      return compile_parameter_default(param) unless checked && !context_assignable?(value, type)
      raise Error.new('42804', "argument of DEFAULT must be type #{type}, not type #{value.type}")
    end
  end
end
