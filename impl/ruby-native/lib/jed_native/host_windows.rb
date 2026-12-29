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
      return if stmt[:returns] == 3 && stmt[:args] == args && stmt[:result] == result &&
                stmt[:options].all? { |key, value| expected[key] == value }
      raise Error.new('22023', 'definition does not match window kernel')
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
      @position, @bounds, @indices = index, nil, nil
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
      @bounds ||= begin
        edges = %i[start end].map do |side|
          @engine.window_frame_edge(@frame[side], side == :end, @frame[:mode], @rows, position, @orders).clamp(0, size)
        end
        [edges.first, edges.max].freeze
      end
    end

    def in_frame(arg, offset, seek)
      refuse('0A000') unless @sensitive
      refuse unless %i[head tail].include?(seek)
      @indices ||= @engine.window_frame_indices(@frame, @rows, position, @orders)
      index = seek == :head ? offset : @indices.length - 1 + offset
      read(arg, @indices[index]) if index.between?(0, @indices.length - 1)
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
        registry.kernels.fetch(definition[:kernel]) { raise Error.new('XX002', 'missing window kernel') }
      end
      [expand_function_arguments(node.merge(args: args)), kernels]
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
      sig, ordered, targets, result, spread = bind_host_signature(call, inputs, candidates)
      raise Error.new('42809', 'window function requires OVER') unless node[:over]
      if node[:filter] || node[:distinct] || !Array(node[:order_by]).empty?
        raise Error.new('0A000', 'invalid window function clause')
      end
      args = convert_signature_arguments(sig, ordered, targets, spread)
      Expression.new(kind: :call, type: result, value: node[:name], args: args,
                     extra: node.merge(window_id: node.object_id, host_window: sig))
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
      _, _, _, result, = @engine.bind_host_signature(call, inputs, candidates)
      raise Error.new('42809', 'window function requires OVER') unless node[:over]
      window_expressions(node[:over], scope) if node[:over].is_a?(Hash)
      result
    end
  end
end
