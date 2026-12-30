# frozen_string_literal: true

module JedNative
  class Parser
    def aggregate_signature
      name = identifier
      expect('(')
      args = []
      direct = nil
      unsupported('old-style aggregate') if at?('basetype')
      unless accept('*')
        loop do
          if accept('order')
            expect('by')
            direct = args.length
          end
          unsupported('variadic aggregate') if at?('variadic')
          args << type_name.first
          next if !direct && at?('order')
          break unless accept(',')
        end
      end
      expect(')')
      { name: name, args: args, direct: direct }
    end

    AGG_OPTIONS = { 'sfunc' => :step, 'stype' => :state, 'finalfunc' => :final, 'initcond' => :initial,
                    'msfunc' => :moving_step, 'minvfunc' => :inverse, 'mstype' => :moving_state,
                    'mfinalfunc' => :moving_final, 'minitcond' => :moving_initial, 'combinefunc' => :combine,
                    'kernel' => :kernel, 'finalfunc_extra' => :extra, 'hypothetical' => :hypothetical }.freeze

    def create_aggregate_statement(replace)
      unsupported('OR REPLACE AGGREGATE') if replace
      target = aggregate_signature
      expect('(')
      attrs = {}
      separated do
        attr = identifier
        unsupported(attr) if %w[parallel serialfunc deserialfunc sortop finalfunc_modify mfinalfunc_modify mfinalfunc_extra].include?(attr)
        key = AGG_OPTIONS[attr] || syntax('unknown aggregate option')
        syntax('duplicate aggregate option') if attrs.key?(key)
        if %i[extra hypothetical].include?(key)
          attrs[key] = true
        else
          expect('=')
          attrs[key] = if %i[state moving_state].include?(key)
                         type_name.first
                       elsif current.kind == :string
                         advance.value
                       else
                         identifier
                       end
        end
      end
      expect(')')
      if attrs[:kernel]
        raise Error.new('42P13', 'KERNEL specifies the whole aggregate') if attrs.size > 1 || target[:direct]
      else
        raise Error.new('42P13', 'expected SFUNC and STYPE') unless attrs[:step] && attrs[:state]
        moving = %i[moving_step inverse moving_state moving_final moving_initial].any? { |key| attrs.key?(key) }
        if moving
          unsupported('moving implementation for ordered or polymorphic aggregate') if target[:direct] || target[:args].any? { |t| t.start_with?('any') }
          raise Error.new('42P13', 'incomplete moving aggregate') unless attrs[:moving_state] && attrs[:moving_step] && attrs[:inverse]
        end
        if attrs[:hypothetical]
          n = target[:direct]
          unless n && n.positive? && target[:args].take(n) == target[:args].drop(n)
            raise Error.new('42P13', 'invalid hypothetical arguments')
          end
        end
      end
      target.merge(attrs).merge(kind: :create_aggregate)
    end

    def drop_aggregate_statement
      skip = accept('if')
      expect('exists') if skip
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

    def change_aggregate(stmt)
      defs = @stored_definitions || []
      if stmt[:kind] == :create_aggregate
        (stmt[:args] + [stmt[:state], stmt[:moving_state]].compact).each do |type|
          type = type.delete_suffix('[]')
          next if %w[anycompatible anycompatiblearray anyenum anyrange].include?(type)
          next if %w[any anyelement anyarray].include?(type) || TypeDirectory.preloaded?(type) || host_registry.type?(type) ||
                  domain_type(type) || enum_type(type) || @types.key?(type)
          raise Error.new('42704', "unknown aggregate argument type #{type}")
        end
        name, args = stmt.values_at(:name, :args)
        if aggregate_definitions.any? { |d| d[:name] == name && d[:direct].nil? != stmt[:direct].nil? }
          raise Error.new('42723', 'aggregate kind conflict')
        end
        if defs.any? { |d| [FileFormat::CAT_FUNCTION, FileFormat::CAT_AGGREGATE].include?(d[:group]) && d[:name] == name && d[:args] == args } ||
           builtin_function_signature?(name, args) || host_function_name?(name) ||
           host_registry.aggregates.fetch(name, []).any? { |entry| entry.args == args }
          raise Error.new('42723', 'aggregate already exists')
        end
        entry = FileFormat.new.aggregate_entry(stmt)
        bound = bind_kernel_aggregate(entry, host_registry)
        if bound.is_a?(TransitionAggregate) && bound.initial && domain_erase(entry[:state])
          domain_check(bound.initial, entry[:state])
        end
        @stored_definitions = defs + [entry]
      else
        targets = stmt[:targets].filter_map do |target|
          entry = aggregate_definitions.find { |d| d[:name] == target[:name] && d[:args] == target[:args] }
          unless entry
            raise Error.new('42809', 'not an aggregate') if function_definition(target, skip: true)
            if Functions.aggregate?(target[:name])
              raise Error.new('2BP01', 'cannot drop preloaded aggregate')
            end
            raise Error.new('42883', 'aggregate does not exist') unless stmt[:if_exists]
          end
          entry
        end
        return Result.new if targets.empty?
        views = targets.flat_map { |d| function_view_dependencies(d) }.uniq
        raise Error.new('2BP01', 'view depends on aggregate') if !views.empty? && !stmt[:cascade]
        cascade_definition_views(views) unless views.empty?
        @stored_definitions = defs - targets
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
