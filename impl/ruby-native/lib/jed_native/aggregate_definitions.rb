# frozen_string_literal: true

module JedNative
  class Parser
    # `( [args] [ORDER BY args] )` or `(*)`; `direct` counts the arguments before ORDER BY.
    def aggregate_signature
      name = identifier
      expect('(')
      if accept('*')
        expect(')')
        return { name: name, args: [], direct: nil, star: true }
      end
      params = []
      direct = nil
      unless at?(')')
        loop do
          if direct.nil? && at?('order') && at?('by', 1)
            direct = params.length
            @index += 2
          end
          param = definition_parameter
          unsupported('a VARIADIC aggregate is not supported') if param[:variadic]
          params << param
          next if direct.nil? && at?('order') && at?('by', 1)
          break unless accept(',')
        end
      end
      expect(')')
      { name: name, args: parameter_types(params), direct: direct }
    end

    AGG_OPTIONS = { 'sfunc' => :step, 'stype' => :state, 'finalfunc' => :final, 'initcond' => :initial,
                    'msfunc' => :moving_step, 'minvfunc' => :inverse, 'mstype' => :moving_state,
                    'mfinalfunc' => :moving_final, 'minitcond' => :moving_initial, 'combinefunc' => :combine,
                    'kernel' => :kernel, 'finalfunc_extra' => :extra, 'hypothetical' => :hypothetical }.freeze
    # PostgreSQL's older spellings.
    AGG_ALIASES = { 'sfunc1' => 'sfunc', 'stype1' => 'stype', 'initcond1' => 'initcond' }.freeze
    AGG_UNSUPPORTED = %w[serialfunc deserialfunc msspace mfinalfunc_extra mfinalfunc_modify sortop parallel finalfunc_modify sspace basetype].freeze
    AGG_MOVING = %i[moving_step inverse moving_state moving_final moving_initial].freeze

    def create_aggregate_statement
      if identifier_token? && at?('(', 1) && identifier_token?(2) && at?('=', 3)
        @index += 2
        unsupported('the old CREATE AGGREGATE syntax (BASETYPE) is not supported')
      end
      target = aggregate_signature
      expect('(')
      attrs = {}
      places = {}
      separated { aggregate_attribute(attrs, places) }
      expect(')')
      attrs.reject! { |key, value| value == false && %i[extra hypothetical].include?(key) }
      attrs[:kernel] ? check_kernel_attributes(target, attrs) : check_aggregate_attributes(target, attrs)
      semantic('42601', 'an aggregate of no arguments is written name(*)') if target[:args].empty? && !target[:star]
      target.delete(:star)
      placed(target.merge(attrs).merge(kind: :create_aggregate), nil, **places)
    end

    # A repeated attribute takes its last value, as in PostgreSQL.
    def aggregate_attribute(attrs, places)
      word = definition_attribute
      word = AGG_ALIASES.fetch(word, word)
      valued = accept('=')
      if AGG_UNSUPPORTED.include?(word) || !(key = AGG_OPTIONS[word])
        code, message = AGG_UNSUPPORTED.include?(word) ? ['0A000', "CREATE AGGREGATE ... #{word.upcase} is not supported"] : ['42601', "aggregate attribute \"#{word}\" not recognized"]
        valued ? reject(code, message) : raise(Error.new(code, message))
      end
      return attrs[key] = !valued || attribute_boolean(word) if %i[extra hypothetical].include?(key)
      syntax("#{word} requires a parameter") unless valued
      attrs[key] = case key
                   when :state, :moving_state
                     type, places[key] = definition_type
                     type
                   when :initial, :moving_initial, :kernel then attribute_text
                   else identifier
                   end
    end

    def definition_attribute = identifier.downcase

    def attribute_boolean(name)
      value = advance
      case value.value.to_s.downcase
      when 'true', 'on', '1' then true
      when 'false', 'off', '0' then false
      else reject('42601', "#{name} requires a Boolean value")
      end
    end

    # A literal value of an attribute as text: a string, a signed number, or a word.
    def attribute_text
      sign = accept('-') ? '-' : ''
      number = %i[integer decimal].include?(current.kind)
      syntax('expected a value') unless number || sign.empty? && (current.kind == :string || identifier_token?)
      return advance.value unless number
      sign + DefinitionText.render([advance])
    end

    def check_kernel_attributes(target, attrs)
      extra = attrs.keys.find { |key| key != :kernel }
      semantic('42P13', "aggregate #{AGG_OPTIONS.key(extra)} must not be specified with kernel") if extra
      semantic('42P13', 'an ordered-set aggregate cannot be computed by a kernel') if target[:direct]
    end

    # The rules of PostgreSQL's DefineAggregate, in its order.
    def check_aggregate_attributes(target, attrs)
      semantic('42P13', 'only ordered-set aggregates can be hypothetical') if attrs[:hypothetical] && !target[:direct]
      moving = AGG_MOVING.select { |key| attrs.key?(key) }
      semantic('0A000', 'an ordered-set aggregate has no moving-aggregate implementation') if target[:direct] && !moving.empty?
      semantic('42P13', 'aggregate stype must be specified') unless attrs[:state]
      semantic('42P13', 'aggregate sfunc must be specified') unless attrs[:step]
      if attrs[:moving_state]
        semantic('42P13', 'aggregate msfunc must be specified when mstype is specified') unless attrs[:moving_step]
        semantic('42P13', 'aggregate minvfunc must be specified when mstype is specified') unless attrs[:inverse]
      elsif !moving.empty?
        semantic('42P13', "aggregate #{AGG_OPTIONS.key(moving.first)} must not be specified without mstype")
      end
    end

    def drop_aggregate_statement
      skip = if_exists
      targets = separated { aggregate_signature }
      cascade = accept('cascade')
      accept('restrict') unless cascade
      { kind: :drop_aggregate, targets: targets, cascade: cascade, if_exists: skip }
    end
  end

  class FileFormat
    def aggregate_entry(defn)
      name, args, kernel = defn.values_at(:name, :args, :kernel)
      bytes = length16(name) + name.b + u16(args.size)
      args.each { |type| bytes << length16(type) << type.b }
      if kernel
        bytes << u16(0) << u16(0) << u16(0) << 128 << length16(kernel) << kernel.b
      else
        write = ->(key) { value = defn[key].to_s.b; bytes << length16(value) << value }
        initial = ->(key) { value = defn[key].b; bytes << u32(value.bytesize) << value }
        %i[step state final].each(&write)
        flags = 0
        %i[initial moving_step moving_initial combine direct hypothetical extra].each_with_index do |key, i|
          flags |= 1 << i if defn[key]
        end
        bytes << flags
        initial.call(:initial) if defn[:initial]
        %i[moving_step inverse moving_state moving_final].each(&write) if defn[:moving_step]
        initial.call(:moving_initial) if defn[:moving_initial]
        write.call(:combine) if defn[:combine]
        bytes << u16(defn[:direct]) if defn[:direct]
      end
      decode_definition(CAT_AGGREGATE, "#{name}(#{args.join(',')})", bytes)
    end
  end

  # A kernel definition selects the same aggregate node as the built-in.
  # In particular the accumulator, window frame and FILTER all keep their
  # native cost schedules. There is no extra function call per input row.
  module AggregateDefinitions
    KernelAggregate = Struct.new(:name, :args, :result, :builtin, :key, keyword_init: true)

    def aggregate_definitions
      (@stored_definitions || []).select { |d| d[:group] == FileFormat::CAT_AGGREGATE }
    end

    def bind_kernel_aggregate(defn, registry)
      return bind_transition_aggregate(defn, registry) unless defn[:kernel]
      facts = FunctionCatalog::KERNELS.fetch(defn[:kernel]) { raise Error.new('42883', 'unknown aggregate kernel') }
      builtin = facts['builtin']
      raise Error.new('22023', 'expected an aggregate kernel') unless facts['aggregate']
      if !builtin || AggregateExecution::ORDERED.include?(builtin) || AggregateExecution::HYPOTHETICAL.include?(builtin)
        raise Error.new('0A000', 'unsupported aggregate kernel')
      end
      builtin = 'count' if builtin == 'count_star'
      args = defn[:args]
      raise Error.new('22023', 'wrong kernel arity') unless args.size == facts['args'].size
      facts['args'].zip(args).each do |slot, type|
        host = registry.type(type)
        cls = host ? HostType.layout_name(host.cls, host.width) : FunctionCatalog::KERNEL_CLASSES[type]
        next if slot['classes']&.include?(cls) || slot['types']&.include?(type) || slot['polymorphic'] == type
        raise Error.new('22023', 'aggregate argument does not match kernel')
      end
      result = facts.dig('result', 'types', 0) || facts.dig('result', 'polymorphic')
      KernelAggregate.new(name: defn[:name], args: args, result: result, builtin: builtin, key: defn[:key]).freeze
    end

    def host_registry
      registry = super
      return registry if !@stored_definitions || @stored_definitions.empty?
      return @aggregate_registry if @aggregate_defs.equal?(@stored_definitions) && @aggregate_parent.equal?(registry)
      aggregates = registry.aggregates
      aggregate_definitions.each do |entry|
        begin
          aggregate = bind_kernel_aggregate(entry, registry)
        rescue Error
          next
        end
        aggregates = aggregates.merge(entry[:name] => (aggregates.fetch(entry[:name], []) + [aggregate]).freeze)
      end
      @aggregate_parent, @aggregate_defs = registry, @stored_definitions
      @aggregate_registry = aggregates.equal?(registry.aggregates) ? registry : registry.with(aggregates: aggregates)
    end

    def kernel_aggregate_for(name, types)
      entries = host_registry.aggregates.fetch(name, [])
      exact = entries.find { |e| e.args == types }
      return exact.is_a?(KernelAggregate) ? exact : nil if exact
      entries.find do |e|
        e.is_a?(KernelAggregate) && e.args.size == types.size &&
          e.args.zip(types).all? { |slot, type| %w[any anyelement].include?(slot) || slot == type }
      end
    end

    def compile_host_aggregate(node, columns, &block)
      entries = host_registry.aggregates.fetch(node[:name], [])
      return super unless entries.any? { |e| e.is_a?(KernelAggregate) }
      args = (node[:args] || []).reject { |arg| arg[:kind] == :star }
      compiled = args.map { |arg| compile(arg, columns) }
      entry = kernel_aggregate_for(node[:name], compiled.map(&:type))
      if entry && args.empty? && (node[:args] || []).empty? && !node[:star]
        raise Error.new('42809', 'zero-argument aggregate requires star')
      end
      unless entry
        return super if entries.any? { |candidate| !candidate.is_a?(KernelAggregate) }
        raise Error.new('42883', "aggregate #{node[:name]} does not exist")
      end
      # Class-based numeric kernels read the same lane as their built-in
      # carrier. Adapting the lane is not a SQL conversion or an extra call.
      inputs = args.each_with_index.map do |arg, i|
        type = host_registry.type(compiled[i].type)
        carrier = type && HostType::INT_NAMES[type.cls]
        next arg unless carrier && entry.args[i] != 'anyelement'
        lane = Expression.new(kind: :aggregate_lane, type: carrier, args: [compiled[i]])
        { kind: :resolved_expression, expression: lane }
      end
      call = node.merge(name: entry.builtin)
      call[:args] = inputs unless inputs.empty?
      expression = yield call
      expression.extra[:aggregate_cache_id] = node.object_id if expression.extra&.key?(:aggregate_cache_id)
      expression.extra[:window_id] = node.object_id if node[:over]
      expression
    end

    def evaluate(expression, row, group = nil)
      return super unless expression.kind == :aggregate_lane
      evaluate(expression.args.first, row, group)&.lane
    end

    def expression_work(expression)
      return super unless expression.is_a?(Expression) && expression.kind == :aggregate_lane
      expression_work(expression.args.first)
    end

    def aggregate_catalog_rows
      aggregate_definitions.sort_by { |d| d[:key].b }.map do |d|
        next transition_catalog_row(d) unless d[:kernel]
        args = d[:args].empty? ? '*' : d[:args].join(', ')
        sql = "CREATE AGGREGATE #{catalog_identifier(d[:name])}(#{args}) (KERNEL = #{SQLRender.string(d[:kernel])})"
        [d[:name], args, nil, nil, nil, nil, d[:kernel], sql]
      end
    end

    def preloaded_aggregate?(name) = Functions::AGGREGATES.include?(name) || AggregateCatalog::EXTRA_AGGREGATES.include?(name)

    def check_aggregate_types(stmt)
      args = stmt[:args]
      kernel = stmt[:kernel]
      args.each_with_index { |type, i| check_aggregate_type(type, SourcePosition.part(args, :types)&.[](i), kernel) }
      n = stmt[:direct].to_i
      if stmt[:hypothetical] && args.take(n).last(args.length - n) != args.drop(n)
        raise Error.new('42P13', 'a hypothetical-set aggregate must have direct arguments matching its aggregated arguments')
      end
      polymorphic = args.any? { |type| FunctionDefinitions::PSEUDO_TYPES.include?(type) }
      raise Error.new('0A000', 'a polymorphic aggregate has no moving-aggregate implementation') if polymorphic && stmt[:moving_state]
      %i[state moving_state].each { |key| check_aggregate_type(stmt[key], SourcePosition.part(stmt, key), kernel) if stmt[key] }
    end

    def check_aggregate_type(type, position, kernel)
      check_signature_type(type, position)
      raise Error.new('0A000', "an aggregate over pseudo-type #{type} is not supported", position: position) if type == 'any' && !kernel
    end

    def change_aggregate(stmt)
      defs = @stored_definitions || []
      if stmt[:kind] == :create_aggregate
        name, args = stmt.values_at(:name, :args)
        refuse_reserved_function_name(name)
        if aggregate_definitions.any? { |d| d[:name] == name && d[:direct].nil? != stmt[:direct].nil? }
          raise Error.new('42723', 'aggregate kind conflict')
        end
        if defs.any? { |d| [FileFormat::CAT_FUNCTION, FileFormat::CAT_AGGREGATE].include?(d[:group]) && d[:name] == name && d[:args] == args } ||
           builtin_function_signature?(name, args) || host_function_name?(name) ||
           host_registry.aggregates.fetch(name, []).any? { |entry| entry.args == args }
          raise Error.new('42723', 'aggregate already exists')
        end
        check_aggregate_types(stmt)
        entry = FileFormat.new.aggregate_entry(stmt)
        bound = bind_kernel_aggregate(entry, host_registry)
        if bound.is_a?(TransitionAggregate) && bound.initial && domain_erase(entry[:state])
          domain_check(bound.initial, entry[:state])
        end
        @stored_definitions = defs + [entry]
      else
        targets = stmt[:targets].filter_map do |target|
          next if signature_type_missing?(target[:args], stmt[:if_exists])
          entry = aggregate_definitions.find { |d| d[:name] == target[:name] && d[:args] == target[:args] }
          text = "#{target[:name]}(#{target[:args].join(', ')})"
          unless entry
            raise Error.new('42809', "function #{text} is not an aggregate") if function_definition(target, skip: true)
            if preloaded_aggregate?(target[:name]) || host_registry.aggregates.fetch(target[:name], []).any? { |aggregate| aggregate.args == target[:args] }
              raise Error.new('2BP01', "cannot drop function #{text} because it is required by the database system")
            end
            raise Error.new('42883', "aggregate #{text} does not exist") unless stmt[:if_exists]
          end
          entry
        end.uniq
        return Result.new if targets.empty?
        drop_definitions(targets, stmt[:cascade])
      end
      catalog_changed
      Result.new
    end
  end

  module KernelAggregateBindings
    def resolve_expression(node, scope, wanted = nil)
      if node.is_a?(Hash) && node[:kind] == :call && @engine.host_aggregate_name?(node[:name]) &&
         @engine.host_registry.aggregates[node[:name]].any? { |entry| entry.is_a?(AggregateDefinitions::KernelAggregate) }
        types = (node[:args] || []).reject { |a| a[:kind] == :star }.map { |a| expression(a, scope) }
        if (entry = @engine.kernel_aggregate_for(node[:name], types))
          return super(node.merge(name: entry.builtin), scope, wanted)
        end
      end
      super
    end
  end
end
