# frozen_string_literal: true

module JedNative
  # grammar.md §62. Type spellings in a signature omit typmods.
  class Parser
    def definition_parameters(defaults:)
      expect('(')
      return [] if accept(')')
      params = separated do
        unsupported('OUT parameters') if at?('out') || at?('inout')
        variadic = !!accept('variadic')
        named = identifier_token?(1) && !at?('default', 1) &&
                !%w[double character time timestamp interval].include?(current.value)
        name = identifier if named
        type, = type_name
        param = { name: name, type: type, variadic: variadic }
        if defaults && (accept('default') || accept('='))
          start = @index
          expression
          param[:default] = DefinitionText.render(@tokens[start...@index])
        end
        param
      end
      expect(')')
      params
    end

    def create_function_statement(replace)
      name = identifier
      params = definition_parameters(defaults: true)
      expect('returns')
      mode = accept('setof') ? 1 : 0
      if at?('table') && at?('(', 1)
        advance
        columns = definition_parameters(defaults: false)
        syntax('expected table columns') if columns.empty? || columns.any? { |c| !c[:name] }
        mode = 2
        result = ''
      else
        result, = type_name
      end
      options = {}
      until current.kind == :eof || at?(';')
        key = identifier
        case key
        when 'language'
          value = identifier
          syntax('expected LANGUAGE internal') unless value == 'internal'
        when 'as'
          syntax('expected a kernel name') unless current.kind == :string
          value = advance.value
          raise Error.new('42P13', 'expected one kernel name') if at?(',')
        when 'immutable', 'stable', 'volatile'
          key, value = 'volatility', key
        when 'returns', 'called'
          expect('null') if key == 'returns'
          expect('on')
          expect('null')
          expect('input')
          key, value = 'strict', key == 'returns'
        when 'strict', 'window' then value = true
        when 'cost', 'rows' then value = signed_integer
        when 'not', 'leakproof'
          expect('leakproof') if key == 'not'
          key, value = 'traps', key == 'not'
        when 'security', 'set', 'support', 'transform', 'parallel' then unsupported("function option #{key}")
        else syntax('unknown function option')
        end
        syntax('redundant function option') if options.key?(key)
        options[key] = value
      end
      raise Error.new('42P13', 'expected LANGUAGE and AS') unless options.delete('language') && options.key?('as')
      if options.delete('window')
        raise Error.new('42P13', 'window function cannot return a set') unless mode.zero?
        mode = 3
      end
      { kind: :create_function, name: name, params: params, args: params.map { |p| p[:type] }, result: result,
        kernel: options.delete('as'), version: 0, returns: mode, columns: columns, options: options, replace: replace }
    end

    def function_target
      name = identifier
      types = definition_parameters(defaults: false).map { |p| p[:type] } if at?('(')
      { name: name, args: types }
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
      super(name, **options, &block)
    end

    # The built-in expression charges its own node.
    def self_charged? = !@builtin.nil?

    def call(arguments, engine = HostRegistry.engine)
      return super unless @builtin
      value = engine.evaluate(engine.kernel_expression(self), arguments.map { |v| v.is_a?(HostValue) ? v.lane : v })
      value.nil? || !@builtin.host ? value : @builtin.host.value(@builtin.host.check_lane(value))
    end

    def call_one(argument, engine = HostRegistry.engine) = @builtin ? call([argument], engine) : super

    def dependency
      super.merge(origin: 1, arg_types: @definition[:args], result: @definition[:result])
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
        host = registry.type(type)
        layout = host ? HostType.layout_name(host.cls, host.width) : FunctionCatalog::KERNEL_CLASSES[type]
        # A types slot lists scalar types, so an array type meets none.
        unless slot['classes']&.include?(layout) || slot['types']&.include?(type) && !type.end_with?('[]')
          raise Error.new('22023', "type #{type} does not match kernel #{name}")
        end
      end
      defn.fetch(:options, {}).each do |key, value|
        expected = key == 'cost' ? 1 : facts[key]
        raise Error.new('22023', "option #{key} does not match kernel") unless value == expected
      end
      target = defn[:result]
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
      new(defn[:name], definition: definition, builtin: builtin, args: defn[:args], returns: target, component_id: name, cross_core: true,
          strict: facts.fetch('strict'), volatility: facts.fetch('volatility').to_sym) do |*args|
        value = evaluate.call(*args.map { |v| v.is_a?(HostValue) ? v.lane : v })
        host ? host.value(host.check_lane(value)) : value
      end
    end
  end

  module FunctionDefinitions
    # The catalog array is replaced, never mutated. Compiled calls belong to
    # this engine and are rebuilt after a rollback or a change of environment.
    def routine_table_fields(name) = @tables.dig(name, :columns)

    # The built-in expression over a call's arguments, compiled once.
    def kernel_expression(function)
      @kernel_expressions ||= {}.compare_by_identity
      @kernel_expressions[function] ||= begin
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
      if !@bound_definitions.equal?(@stored_definitions) || !@bound_environment.equal?(@environment)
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
        @bound_definitions, @bound_environment, @bound_functions = @stored_definitions, @environment, bound
        @kernel_expressions = nil
      end
      @bound_functions
    end

    def definitions_for_type(name)
      (@stored_definitions || []).select do |d|
        (d[:args] + [d[:result], d[:state]] + Array(d[:columns]).map(&:last)).compact.any? do |type|
          type.delete_suffix('[]') == name
        end
      end
    end

    def dispatch(statement)
      return super if !@stored_definitions || @stored_definitions.empty?
      case statement[:kind]
      when :drop_type, :drop_domain, :drop_table
        deps = (statement[:names] || [statement[:name]]).flat_map { |name| definitions_for_type(name) }
        if deps.any?
          raise Error.new('2BP01', 'type used in a definition') unless statement[:cascade]
          cascade_definition_views(deps.flat_map { |d| function_view_dependencies(d) }.uniq)
          @stored_definitions = @stored_definitions - deps
        end
      when :alter_table, :alter_type
        deps = definitions_for_type(statement[:name])
        if deps.any?
          raise Error.new('0A000', 'table row type is in use') if statement[:action] == :rename
          structural = statement[:kind] == :alter_type || statement[:action] == :rename_column ||
            Array(statement[:actions]).any? { |a| %i[set_type drop_column add_column].include?(a[:kind]) }
          if structural && deps.any? { |d| %w[pair_text later label_of].include?(d[:kernel].to_s.split('.').last) }
            raise Error.new('2BP01', 'kernel requires the current type shape')
          end
          @stored_definitions = @stored_definitions.dup
        end
      end
      super
    end

    def special_function(node)
      return unless @stored_definitions && !@stored_definitions.empty?
      internal_functions.fetch(node[:name], []).find do |fn|
        fn.args.any? { |t| t.start_with?('any') } || fn.definition[:params].last&.dig(:variadic)
      end
    end

    def special_function_arguments(node, fn, inputs)
      d = fn.definition
      sig = HostSignature.new(fn.name, args: fn.args, returns: fn.result, component_id: fn.component_id,
                              variadic: d[:params].last&.dig(:variadic), strict: fn.strict, &fn.kernel)
      bind_host_signature(node, inputs, [sig])
    end

    def host_functions_named(name)
      additions = internal_functions[name] if @stored_definitions && !@stored_definitions.empty?
      additions ? (super + additions).uniq(&:args) : super
    end

    def compile(node, columns)
      return super unless node.is_a?(Hash) && node[:kind] == :call && internal_functions.key?(node[:name])
      @definition_depth ||= 0
      raise Error.new('54001', 'function expansion too deep') if @definition_depth >= 64
      @definition_depth += 1
      begin
        if (fn = special_function(node))
          inputs = node[:args].map { |arg| compile(arg, columns) }
          sig, ordered, targets, result, spread = special_function_arguments(node, fn, inputs)
          args = convert_signature_arguments(sig, ordered, targets, spread)
          if fn.args.any? { |t| t.start_with?('any') }
            bound = fn.definition.merge(args: args.map(&:type), result: result)
            fn = InternalFunction.bind(bound, host_registry, self)
          end
          return Expression.new(kind: :host_call, value: fn, type: result, args: args)
        end
        expanded = expand_function_arguments(node) { |arg| compile(arg, columns) }
        compile_host_function_call(expanded, columns) || super(expanded, columns)
      ensure
        @definition_depth -= 1
      end
    end

    def expand_function_arguments(node)
      return node unless node[:kind] == :call && @stored_definitions && !@stored_definitions.empty?
      supplied = node[:args] || []
      return node if WindowExecution::WINDOW_ARITIES[node[:name]]&.cover?(supplied.length)
      names = node[:arg_names] || []
      candidates = @stored_definitions.select do |d|
        d[:group] == FileFormat::CAT_FUNCTION && d[:name] == node[:name] && d[:args].size >= supplied.size
      end
      return node if candidates.empty? || (names.empty? && candidates.all? { |d| d[:args].size == supplied.size })
      # Rank supplied arguments before expanding defaults. Two overloads
      # can declare different defaults at the same position.
      operands = supplied.map { |arg| yield(arg) } if block_given? && candidates.size > 1
      matches = candidates.filter_map do |d|
        params = d[:params]
        values = Array.new(params.size)
        score = 0
        valid = supplied.each_with_index.all? do |v, i|
          k = names[i] ? params.index { |p| p[:name] == names[i] } : i
          next false if !k || values[k]
          if operands
            cost = host_slot_cost(operands[i], host_argument_kind(operands[i]), domain_param_type(params[k][:type]))
            next false unless cost
            score += cost
          end
          values[k] = v
        end
        next unless valid && params.each_index.all? { |i| values[i] || params[i][:default] }
        [score, d, values]
      end
      raise Error.new('42883', 'no matching function arguments') if matches.empty?
      best = matches.map(&:first).min
      matches = matches.select { |score, _, _| score == best }
      if matches.size > 1 && operands
        raise Error.new('42725', "ambiguous function #{node[:name]}")
      end
      _, definition, values = matches.first
      definition[:params].each_with_index { |param, i| values[i] ||= Parser.new(param[:default]).parse_expression }
      node.merge(args: values).except(:arg_names)
    end

    def function_definition(target, skip: false)
      defs = (@stored_definitions || []).select do |defn|
        defn[:group] == FileFormat::CAT_FUNCTION && defn[:name] == target[:name] &&
          (!target[:args] || defn[:args] == target[:args])
      end
      raise Error.new('42725', 'function name is ambiguous') if defs.size > 1
      if defs.empty? && !skip && aggregate_definitions.any? { |d| d[:name] == target[:name] && (!target[:args] || target[:args] == d[:args]) }
        raise Error.new('42809', 'routine is an aggregate')
      end
      raise Error.new('42883', 'function does not exist') if defs.empty? && !skip
      defs.first
    end

    def check_function_dependents(defn, altering: false)
      used = lambda do |deps|
        (deps || []).any? { |dep| dep[:origin] == 1 && dep[:name] == defn[:name] && dep[:arg_types] == defn[:args] }
      end
      tables = @tables.values.any? do |t|
        (t[:constraints] + t[:indexes]).any? { |object| used.call(object[:host_deps]) } ||
          t[:columns].any? { |column| used.call(column[:generated_deps]) }
      end
      dependent = (@stored_definitions || []).any? do |other|
        if other[:group] == FileFormat::CAT_OPERATOR
          next other[:function] == defn[:name] && other[:args].reject(&:empty?) == defn[:args]
        end
        next aggregate_depends_on?(other, defn) if other[:group] == FileFormat::CAT_AGGREGATE
        [other[:function], other[:step], other[:final], other[:moving_step], other[:moving_final],
         other[:inverse], other[:combine]].include?(defn[:name])
      end
      raise Error.new(altering ? '0A000' : '2BP01', 'stored expression depends on function') if tables || dependent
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

      def relation(source, outer)
        if @target[:group] == FileFormat::CAT_FUNCTION && [1, 2].include?(@target[:returns]) &&
           source[:kind] == :function && source.dig(:expr, :name) == @target[:name]
          @matched = true
        end
        super
      end

      def resolve_expression(node, scope, wanted = nil)
        if node.is_a?(Hash) && !@matched
          if @target[:group] == FileFormat::CAT_CAST
            if node[:kind] == :cast && node[:type] == @target[:args].last
              @matched = expression(node[:expr], scope) == @target[:args].first
            end
          elsif @target[:group] == FileFormat::CAT_OPERATOR
            if %i[binary unary].include?(node[:kind]) && node[:op] == @target[:name]
              args = node[:kind] == :unary ? [node[:expr]] : [node[:left], node[:right]]
              operands = args.map { |arg| binding_operand(arg, scope) }
              if operands.size == 2
                operators = @engine.host_registry.operators_for(node[:op])
                op = @engine.resolve_host_operator(node[:op], operators, *operands)
                @matched = op && [op.left, op.right] == @target[:args]
              else
                prefix = @engine.host_registry.prefix_operators_for(node[:op])
                fn = select_candidate(node[:op], prefix, operands)
                @matched = fn && ['', *fn.args] == @target[:args]
              end
            end
          elsif @target[:group] == FileFormat::CAT_AGGREGATE && node[:kind] == :call && node[:name] == @target[:name]
            args = (node[:args] || []).reject { |a| a[:kind] == :star }
            if @target[:kernel]
              entry = @engine.kernel_aggregate_for(node[:name], args.map { |a| expression(a, scope) })
              @matched = entry && entry.key == @target[:key]
            else
              @matched = true
            end
          elsif node[:kind] == :call && node[:name] == @target[:name] && @target[:returns].to_i.positive?
            @matched = true
          elsif node[:kind] == :call && node[:name] == @target[:name]
            expanded = @engine.expand_function_arguments(node) { |arg| binding_operand(arg, scope) }
            operands = expanded[:args].map { |arg| binding_operand(arg, scope) }
            unless @engine.builtin_function_signature?(node[:name], operands.map(&:type))
              fn = select_candidate(node[:name], @engine.host_functions_named(node[:name]), operands)
              @matched = fn.is_a?(InternalFunction) && fn.definition[:key] == @target[:key]
            end
          end
        end
        super
      end

      def select_candidate(name, candidates, operands)
        kinds = operands.map { |op| @engine.host_argument_kind(op) }
        @engine.select_host_candidate(name, candidates, operands, kinds)
      end
    end

    def function_view_dependencies(defn)
      @views.filter_map do |name, view|
        next unless view[:query]
        candidates = false
        visit_view_nodes(view[:query]) do |node|
          candidates ||= if defn[:group] == FileFormat::CAT_CAST
                           node[:kind] == :cast && node[:type] == defn[:args].last
                         elsif defn[:group] == FileFormat::CAT_OPERATOR
                           %i[binary unary].include?(node[:kind]) && node[:op] == defn[:name]
                         else
                           node[:kind] == :call && node[:name] == defn[:name]
                         end
        end
        next unless candidates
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

    def change_function(stmt)
      defs = @stored_definitions || []
      case stmt[:kind]
      when :create_function
        if !@allow_host_kernels && host_registry.kernels.key?(stmt[:kernel])
          raise Error.new('42501', 'binding host kernels is not permitted')
        end
        if stmt[:columns]
          stmt = stmt.merge(columns: stmt[:columns].map { |column| column.values_at(:name, :type) })
        end
        (stmt[:args] + [stmt[:result]] + Array(stmt[:columns]).map(&:last)).each do |type|
          next if type.empty? || %w[anyelement anyarray anyenum anyrange anycompatible anycompatiblearray any record].include?(type)
          if type.end_with?('[]') && @tables.key?(type.delete_suffix('[]'))
            raise Error.new('0A000', 'array of table row types')
          end
          type = type.delete_suffix('[]')
          next if @tables.key?(type)
          next if TypeDirectory.preloaded?(type) || host_registry.type?(type) || @types.key?(type) || enum_type(type) || domain_type(type) || Types::RANGES.key?(type)
          raise Error.new('42704', "unknown type #{type}")
        end
        existing = function_definition(stmt, skip: true)
        if (existing && !stmt[:replace]) || Functions.aggregate?(stmt[:name])
          raise Error.new('42723', 'function already exists')
        end
        if existing && (stmt[:returns] == 3) != (existing[:returns] == 3)
          raise Error.new('42809', 'cannot change routine kind')
        end
        if existing && (existing[:returns] != stmt[:returns] || existing[:columns] != stmt[:columns])
          raise Error.new('42P13', 'cannot change function result')
        end
        if stmt[:columns] && stmt[:columns].map(&:first).uniq.size != stmt[:columns].size
          raise Error.new('42P13', 'duplicate table column')
        end
        if stmt[:returns] == 1 && @types.key?(stmt[:result])
          raise Error.new('0A000', 'named composite set result')
        end
        check_routine_kind(stmt)
        if existing
          if existing[:params].map { |p| p[:variadic] } != stmt[:params].map { |p| p[:variadic] }
            check_function_dependents(existing)
          end
          if existing[:params].zip(stmt[:params]).any? { |old, param| old.values_at(:name, :default) != param.values_at(:name, :default) }
            check_function_dependents(existing)
          end
          existing[:params].zip(stmt[:params]).each do |old, param|
            if (old[:name] && param[:name] != old[:name]) || (old[:default] && !param[:default])
              raise Error.new('42P13', 'cannot change parameter name or remove default')
            end
          end
          raise Error.new('42P13', 'cannot change result') if existing[:result] != stmt[:result]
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
            validate_function_default(p)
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
        @stored_definitions = (defs - [existing]) + [FileFormat.new.function_entry(stmt)]
      when :drop_function
        targets = stmt[:targets].filter_map { |t| function_definition(t, skip: stmt[:if_exists]) }
        return Result.new if targets.empty?
        if stmt[:cascade]
          operators = operator_definitions.select do |op|
            targets.any? { |fn| fn[:name] == op[:function] && fn[:args] == op[:args].reject(&:empty?) }
          end
          dependent = aggregate_definitions.select do |d|
            targets.any? { |fn| aggregate_depends_on?(d, fn) }
          end
          unless dependent.empty?
            change_aggregate(kind: :drop_aggregate, targets: dependent, cascade: true)
          end
          drop_bound_operators(operators, true)
          drop_bound_casts(cast_definitions.select do |cast|
            targets.any? { |fn| fn[:name] == cast[:function] && fn[:args] == cast[:args].take(1) }
          end, true)
          defs = @stored_definitions || []
        end
        targets.each { |d| check_function_dependents(d, altering: stmt[:cascade]) }
        views = targets.flat_map { |defn| function_view_dependencies(defn) }.uniq
        if views.any?
          raise Error.new('2BP01', 'view depends on function') unless stmt[:cascade]
          cascade_definition_views(views)
        end
        @stored_definitions = defs - targets
      when :alter_function
        old = function_definition(stmt[:target])
        check_routine_kind(old.merge(name: stmt[:new_name]))
        check_function_dependents(old, altering: true)
        raise Error.new('0A000', 'view depends on function') unless function_view_dependencies(old).empty?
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

    def check_routine_kind(stmt)
      name = stmt[:name]
      kind = routine_kind(stmt)
      raise Error.new('42723', 'name belongs to an aggregate') if aggregate_definitions.any? { |d| d[:name] == name }
      conflict = (@stored_definitions || []).any? do |d|
        d[:group] == FileFormat::CAT_FUNCTION && d[:name] == name && routine_kind(d) != kind
      end
      conflict ||= kind != :window && (WindowExecution::WINDOW_ARITIES.key?(name) || host_registry.windows.key?(name))
      conflict ||= kind != :set && (GeneratedColumns::SET_RETURNING.include?(name) || host_registry.sets.key?(name))
      conflict ||= kind != :scalar && (FunctionCatalog::SIGNATURES.key?(name) || host_function_name?(name))
      raise Error.new('42723', 'incompatible routine kind') if conflict
    end

    def validate_function_default(param)
      node = Parser.new(param[:default]).parse_expression
      stack = [node]
      until stack.empty?
        item = stack.pop
        if item.is_a?(Hash)
          raise Error.new('0A000', 'column or subquery in function default') if %i[column subquery].include?(item[:kind])
          raise Error.new('42803', 'aggregate in function default') if item[:kind] == :call && Functions.aggregate_call?(item)
          stack.concat(item.values)
        elsif item.is_a?(Array)
          stack.concat(item)
        end
      end
      value = compile(node, [])
      return if host_slot_cost(value, host_argument_kind(value), domain_param_type(param[:type]))
      raise Error.new('42804', 'function default type mismatch')
    end
  end
end
