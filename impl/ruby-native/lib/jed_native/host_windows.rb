# frozen_string_literal: true

module JedNative
  class HostWindowFunction < HostSignature
    attr_reader :cost, :frame_sensitive

    def initialize(name, cost: 1, frame_sensitive: false, **opts, &block)
      @cost, @frame_sensitive = cost, frame_sensitive
      super(name, **opts, &block)
    end

    def validate_definition(stmt)
      expected = { 'cost' => cost, 'volatility' => 'immutable', 'strict' => strict, 'traps' => true }
      raise Error.new('22023', 'definition does not match window kernel') unless stmt[:returns] == 3 && stmt[:args] == args && stmt[:result] == result
      InternalFunction.check_restated_facts(stmt, expected)
    end
  end

  # One accessor per partition. Cache arguments independently, including NULL,
  # and meter each in-bounds read even on a cache hit (extensibility.md §4.2.10).
  class HostWindow
    attr_reader :position, :size
    attr_accessor :state

    def initialize(engine, expression, partition, frame, orders, owner)
      @engine, @args, @rows, @frame, @orders, @owner = engine, expression.args, partition, frame, orders, owner
      @sensitive = expression.extra[:host_window].frame_sensitive
      @size = partition.length
      @cache = Array.new(@args.size) { {} }
    end

    def run(kernel, index)
      @position, @bounds = index, nil
      value = kernel.call(self)
      raise @refused if @refused
      value
    end

    def peer_group = @rows[@position].values_at(:peer_start, :peer_end)
    def peers?(a, b)
      refuse unless a.between?(0, size - 1) && b.between?(0, size - 1)
      @rows[a][:peer] == @rows[b][:peer]
    end

    def frame_bounds
      refuse('0A000') unless @sensitive
      @bounds ||= @engine.window_frame_bounds(@frame, @rows, position, @orders).freeze
    end

    def in_frame(arg, offset, seek)
      refuse('0A000') unless @sensitive
      refuse unless %i[head tail].include?(seek)
      low, high = frame_bounds
      offset += @engine.window_frame_size(@frame, @rows, position, low, high) - 1 if seek == :tail
      index = @engine.window_frame_row(@frame, @rows, position, low, high, offset)
      read(arg, index) if index
    end

    def in_partition(arg, offset = 0, seek = :current)
      base = case seek
             when :current then position
             when :head then 0
             when :tail then size - 1
             else refuse
             end
      read(arg, base + offset)
    end

    private

    def refuse(code = '22023')
      @refused ||= Error.new(code, 'invalid window read')
      raise @refused
    end

    def read(arg, index)
      refuse unless arg.between?(0, @args.length - 1)
      return unless index.between?(0, size - 1)
      @engine.charge_checked
      cache = @cache[arg]
      unless cache.key?(index)
        entry = @rows[index]
        value = @engine.evaluate(@args[arg], entry[:row], entry[:group])
        @engine.query_memory_add(@owner, LogicalMemory.value_bytes(value, @args[arg].type)) if @owner
        cache[index] = value
      end
      [cache[index], true]
    end
  end

  module HostWindows
    def window_candidates(node)
      name = node[:name]
      args = node[:args] || []
      args = [] if args.first&.dig(:kind) == :star
      return if WindowExecution::WINDOW_ARITIES[name]&.cover?(args.size)
      registry = host_registry
      return [node.merge(args: args), registry.windows[name]] if registry.windows.key?(name)
      return if !@stored_definitions || @stored_definitions.empty?
      definitions = @stored_definitions.select { |d| d[:returns] == 3 && d[:name] == name }
      return if definitions.empty?
      kernels = definitions.map do |definition|
        kernel = registry.kernels.fetch(definition[:kernel]) { raise Error.new('XX002', 'missing window kernel') }
        kernel.for_definition(definition)
      end
      [node.merge(args: args), kernels]
    end

    def source_relation(source)
      if source[:kind] == :function && source[:expr] && window_candidates(source[:expr])
        raise Error.new('42809', 'window function in FROM')
      end
      super
    end

    def compile(node, columns)
      return super unless node.is_a?(Hash) && node[:kind] == :call && (match = window_candidates(node))
      call, candidates = match
      inputs = call[:args].map do |arg|
        raise Error.new('42P20', 'nested window') unless window_nodes(arg).empty?
        compile(arg, columns)
      end
      binding = bind_host_routine(call, inputs, candidates)
      raise Error.new('42809', 'window function requires OVER') unless node[:over]
      if node[:filter] || node[:distinct] || !Array(node[:order_by]).empty?
        raise Error.new('0A000', 'invalid window function clause')
      end
      result = settle_host_binding(binding)
      Expression.new(kind: :call, type: result, value: node[:name], args: convert_host_arguments(binding, inputs),
                     extra: node.merge(window_id: node.object_id, host_window: binding.form.entry))
    end

    def evaluate_window_partition(node, expression, spec, frame, partition)
      return super unless (sig = expression.extra[:host_window])
      owner = query_memory_owner if @query_memory
      window = HostWindow.new(self, expression, partition, frame, spec[:order_by], owner)
      partition.each_with_index do |entry, index|
        charge_checked
        charge_checked(sig.cost)
        value = window.run(sig.kernel, index)
        unless value.nil?
          if Types::INTEGER_BITS.key?(expression.type)
            raise Error.new('22000', 'invalid window result') unless value.is_a?(Integer)
            Types.check_integer(value, expression.type)
          elsif Types.infer(value) != expression.type && !(%w[f32 f64].include?(expression.type) && value.is_a?(Float))
            raise Error.new('22000', 'invalid window result')
          end
        end
        @window_values[[node.object_id, entry[:row].object_id, entry[:group]&.object_id]] = value
      end
    ensure
      query_memory_release(owner) if owner
    end
  end

  module WindowBindings
    def resolve_expression(node, scope, wanted = nil)
      return super unless node.is_a?(Hash) && node[:kind] == :call && (match = @engine.window_candidates(node))
      call, candidates = match
      inputs = call[:args].map { |arg| binding_operand(arg, scope) }
      binding = @engine.bind_host_routine(call, inputs, candidates)
      raise Error.new('42809', 'window function requires OVER') unless node[:over]
      result = settle_host_call(binding, call[:args])
      window_expressions(node[:over], scope) if node[:over].is_a?(Hash)
      result
    end
  end
end
