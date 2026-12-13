# frozen_string_literal: true

module JedNative
  class Parser
    def aggregate_signature
      name = identifier
      expect('(')
      args = []
      unless accept('*')
        loop do
          raise Error.new('42P13', 'ordered-set kernel aggregate') if at?('order')
          args << type_name.first
          raise Error.new('42P13', 'ordered-set kernel aggregate') if at?('order')
          break unless accept(',')
        end
      end
      expect(')')
      { name: name, args: args }
    end

    def create_aggregate_statement(replace)
      unsupported('OR REPLACE AGGREGATE') if replace
      target = aggregate_signature
      expect('(')
      attrs = {}
      separated do
        key = identifier
        unsupported('PARALLEL') if key == 'parallel'
        syntax('duplicate aggregate option') if attrs.key?(key)
        unless %w[finalfunc_extra hypothetical mfinalfunc_extra].include?(key)
          expect('=')
          attrs[key] = current.kind == :string ? advance.value : identifier
        else
          attrs[key] = true
        end
      end
      expect(')')
      unsupported('transition aggregate') unless attrs['kernel']
      raise Error.new('42P13', 'KERNEL specifies the whole aggregate') if attrs.size > 1
      target.merge(kind: :create_aggregate, kernel: attrs['kernel'])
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
      bytes << u16(0) << u16(0) << u16(0) << 128 << length16(kernel) << kernel.b
      decode_definition(CAT_AGGREGATE, "#{name}(#{args.join(',')})", bytes)
    end
  end

  # A kernel definition selects the same aggregate node as the built-in.
  # In particular the accumulator, window frame and FILTER all keep their
  # native cost schedules. There is no extra function call per input row.
  module AggregateDefinitions
    KernelAggregate = Struct.new(:name, :args, :result, :builtin, :key, keyword_init: true)

    def kernel_aggregates
      (@stored_definitions || []).select { |d| d[:group] == FileFormat::CAT_AGGREGATE && d[:kernel] }
    end

    def bind_kernel_aggregate(defn, registry)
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
      kernel_aggregates.each do |entry|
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
      kernel_aggregates.sort_by { |d| d[:key].b }.map do |d|
        args = d[:args].empty? ? '*' : d[:args].join(', ')
        sql = "CREATE AGGREGATE #{catalog_identifier(d[:name])}(#{args}) (KERNEL = #{SQLRender.string(d[:kernel])})"
        [d[:name], args, nil, nil, nil, nil, d[:kernel], sql]
      end
    end

    def change_aggregate(stmt)
      defs = @stored_definitions || []
      if stmt[:kind] == :create_aggregate
        stmt[:args].each do |type|
          next if %w[any anyelement anyarray].include?(type) || TypeDirectory.preloaded?(type) || host_registry.type?(type) ||
                  domain_type(type) || enum_type(type) || @types.key?(type)
          raise Error.new('42704', "unknown aggregate argument type #{type}")
        end
        name, args = stmt.values_at(:name, :args)
        if defs.any? { |d| [FileFormat::CAT_FUNCTION, FileFormat::CAT_AGGREGATE].include?(d[:group]) && d[:name] == name && d[:args] == args } ||
           builtin_function_signature?(name, args) || host_function_name?(name) ||
           host_registry.aggregates.fetch(name, []).any? { |entry| entry.args == args }
          raise Error.new('42723', 'aggregate already exists')
        end
        entry = FileFormat.new.aggregate_entry(stmt)
        bind_kernel_aggregate(entry, host_registry)
        @stored_definitions = defs + [entry]
      else
        targets = stmt[:targets].filter_map do |target|
          entry = kernel_aggregates.find { |d| d[:name] == target[:name] && d[:args] == target[:args] }
          raise Error.new('42883', 'aggregate does not exist') unless entry || stmt[:if_exists]
          entry
        end
        views = targets.flat_map { |d| function_view_dependencies(d) }.uniq
        raise Error.new('2BP01', 'view depends on aggregate') if !views.empty? && !stmt[:cascade]
        cascade_definition_views(views) unless views.empty?
        @stored_definitions = defs - targets
      end
      @dirty = true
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
