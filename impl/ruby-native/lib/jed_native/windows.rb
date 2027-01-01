# frozen_string_literal: true

module JedNative
  # The window stage consumes the filtered/grouped row contexts, then stores its
  # results beside those contexts. It leaves the ordinary evaluator responsible
  # for the expressions around a window call.
  module WindowExecution
    WINDOW_ARITIES = {
      'row_number' => 0..0, 'rank' => 0..0, 'dense_rank' => 0..0,
      'percent_rank' => 0..0, 'cume_dist' => 0..0, 'ntile' => 1..1,
      'lag' => 1..3, 'lead' => 1..3, 'first_value' => 1..1,
      'last_value' => 1..1, 'nth_value' => 2..2
    }.freeze

    ResolvedWindow = Struct.new(:node, :call, :spec, :partition, :order, :frame, keyword_init: true)
    private_constant :ResolvedWindow

    def compile(node, columns)
      if node && node[:kind] == :collate
        arg = compile(node[:expr], columns)
        raise Error.new('42804', 'COLLATE requires text') unless %w[text varchar char].include?(Types.base(arg.type))
      end
      return super unless node && node[:kind] == :call
      name = node[:name]
      if Functions.aggregate_call?(node) && !node[:over] && !(node[:args] || []).all? { |arg| window_nodes(arg).empty? }
        raise Error.new('42803', 'aggregate arguments cannot contain window functions')
      end
      if WINDOW_ARITIES.key?(name) && !node[:within_group] && !WINDOW_ARITIES[name].cover?((node[:args] || []).length) &&
         (node[:over] || !AggregateExecution::HYPOTHETICAL.include?(name))
        raise Error.new('42883', "incorrect argument count for #{name}")
      end
      if WINDOW_ARITIES.key?(name) && !node[:over] && !node[:within_group]
        raise Error.new('42809', "window function #{name} requires OVER")
      end
      return super unless node[:over]
      unless WINDOW_ARITIES.key?(name) || Functions.aggregate_call?(node)
        compile(node.except(:over), columns)
        raise Error.new('42809', "#{name} is not a window function or aggregate")
      end
      refuse_window_clauses(node)
      # The JSON object aggregates have no window form.
      raise Error.new('42883', "window function #{name} does not exist") if name.match?(/\Ajsonb?_object_agg/)
      refuse_window(node[:args], columns, 'window function calls cannot be nested')
      result = super
      validate_window_arguments(name, node[:args], result.args) if WINDOW_ARITIES.key?(name)
      result.extra = result.extra.merge(window_id: node.object_id)
      result
    end

    def refuse_window_clauses(node)
      raise Error.new('0A000', 'DISTINCT window aggregates are not supported') if node[:distinct]
      raise Error.new('0A000', 'ordered window aggregate arguments are not supported') if node[:order_by] && !node[:order_by].empty?
      if node[:filter] && WINDOW_ARITIES.key?(node[:name])
        raise Error.new('0A000', 'FILTER is only valid for aggregate window functions')
      end
    end

    WINDOW_INTEGERS = { 'ntile' => [0, 'argument'], 'nth_value' => [1, 'position'], 'lag' => [1, 'offset'], 'lead' => [1, 'offset'] }.freeze

    # A count, position or offset is an integer, and the default of lag and lead
    # has the value's type (window.md §4). A numeric literal takes that type.
    def validate_window_arguments(name, nodes, args)
      position, label = WINDOW_INTEGERS[name]
      integer = args[position] if position
      if integer && integer.kind != :param && !%w[i16 i32 i64 unknown null].include?(integer.type)
        raise Error.new('42804', "#{label} of #{name} must be integer")
      end
      return unless %w[lag lead].include?(name) && args[2] && args[2].kind != :param
      value, default = args[0].type, args[2].type
      return if default == value || %w[unknown null].include?(default)
      literal = nodes[2][:value] if nodes[2][:kind] == :literal
      return if literal.is_a?(Integer) && Types::INTEGER_BITS.key?(value) && literal.bit_length < Types::INTEGER_BITS[value]
      return if literal && %w[f32 f64].include?(value) && %w[i32 i64 decimal].include?(default)
      raise Error.new('42804', "default of #{name} must match the value type")
    end

    # The calls of a SELECT are computed for all its rows at once.
    def evaluate_window_call(_expression, _row, _group = nil)
      raise Error.new('42P20', 'window functions are not allowed in this context')
    end

    # The window calls of a SELECT over an input of these columns, each with its
    # specification, keys and frame resolved.
    def resolve_window_calls(statement, columns)
      definitions = {}
      (statement[:windows] || {}).each do |name, spec|
        definitions[name] = resolve_window_spec(spec, definitions)
      end
      definitions.each_value do |spec|
        (spec[:partition_by] + spec[:order_by].map { |item| item[:expr] }).each do |key|
          refuse_window(key, columns, 'window functions are not allowed in window definitions')
          validate_window_key(compile(key, columns))
        end
      end
      forbidden = [statement[:where], statement[:having], statement[:group_by]]
      forbidden.concat((statement[:joins] || []).map { |join| join[:on] })
      refuse_window(forbidden, columns, 'window functions are not allowed in this clause')
      nodes = window_nodes(statement[:columns]) + window_nodes(statement[:order_by])
      nodes.uniq(&:object_id).map do |node|
        spec = resolve_window_spec(node[:over], definitions)
        refuse_window(spec[:partition_by] + spec[:order_by].map { |item| item[:expr] }, columns, 'window functions are not allowed in window definitions')
        expression = compile(node, columns)
        partition_exprs = spec[:partition_by].map { |key| fold_constants(compile(key, columns)) }
        order_exprs = spec[:order_by].map { |key| fold_constants(compile(key[:expr], columns)) }
        (partition_exprs + order_exprs).each { |key| validate_window_key(key) }
        # PARTITION BY and ORDER BY need the type's comparison operators.
        partition_exprs.each { |key| require_equality(Types.normalize(key.type), key.instance_variable_get(:@record_fields)) }
        order_exprs.each { |key| require_ordering(Types.normalize(key.type), key.instance_variable_get(:@record_fields)) }
        ResolvedWindow.new(node: node, call: expression, spec: spec, partition: partition_exprs, order: order_exprs,
                           frame: prepare_window_frame(spec, columns, order_exprs))
      end
    end

    private

    def validate_window_key(expression)
      raise Error.new('0A000', 'correlated window keys are not supported') if expression.kind == :outer
      if expression.kind == :collate && !%w[text varchar char].include?(expression.args.first.type)
        raise Error.new('42804', 'COLLATE requires text')
      end
      (expression.args || []).each { |arg| validate_window_key(arg) if arg.is_a?(Expression) }
    end

    def window_nodes(value, result = [])
      if value.is_a?(Array)
        value.each { |child| window_nodes(child, result) }
      elsif value.is_a?(Hash)
        return result if %i[subquery exists array_query].include?(value[:kind])
        result << value if value[:kind] == :call && value[:over]
        value.each do |key, child|
          next if %i[query with].include?(key)
          window_nodes(child, result)
        end
      end
      result
    end

    def resolve_window_spec(spec, definitions)
      if spec.is_a?(String)
        return definitions.fetch(spec) { raise Error.new('42704', "window \"#{spec}\" does not exist") }
      end
      result = { partition_by: [], order_by: [] }.merge(spec)
      if spec[:base]
        base = definitions.fetch(spec[:base]) { raise Error.new('42704', "window \"#{spec[:base]}\" does not exist") }
        raise Error.new('42P20', "cannot override PARTITION BY clause of window \"#{spec[:base]}\"") unless result[:partition_by].empty?
        if !base[:order_by].empty? && !result[:order_by].empty?
          raise Error.new('42P20', "cannot override ORDER BY clause of window \"#{spec[:base]}\"")
        end
        raise Error.new('42P20', "cannot copy window \"#{spec[:base]}\" because it has a frame clause") if base[:frame]
        result[:partition_by] = base[:partition_by]
        result[:order_by] = base[:order_by] if result[:order_by].empty?
      end
      result
    end

    def window_partitions(contexts, partition_exprs, order_exprs, orders, charge_keys: true)
      partitions = {}
      entries = [] if charge_keys
      order_labels = expression_labels(order_exprs)
      contexts.each_with_index do |(row, group), ordinal|
        key = partition_exprs.map { |expression| evaluate(expression, row, group) }
        order = order_exprs.map { |expression| evaluate(expression, row, group) }
        same = grouping_key(key)
        if @query_memory
          [partition_exprs, order_exprs].zip([key, order]).each do |exprs, values|
            exprs.each_with_index do |expr, i|
              # A COLLATE label on a slot reuses that slot's value.
              next if expr.kind == :column || expr.kind == :collate && expr.args.first.kind == :column
              query_memory_add(@underway.query_memory_window_partition_owner, LogicalMemory.value_bytes(values[i], expr.type))
            end
          end
          query_memory_add(@underway.query_memory_window_partition_owner, MemorySchedule::ENTRY + query_memory_key_bytes(key)) unless partitions.key?(same)
          query_memory_add(@underway.query_memory_window_partition_owner, query_memory_collation_bytes(order, order_labels))
        end
        (partitions[same] ||= []) << { row: row, group: group, order: order, ordinal: ordinal }
        entries << [key, order] if charge_keys
      end
      if charge_keys
        entries.each { |key, _| charge_hash_keys(key) }
        entries.each { |_, order| charge_sort_keys(order, order_labels) } unless orders.empty?
      end
      partitions.each_value do |partition|
        unless orders.empty?
          partition.sort! do |a, b|
            comparison = 0
            orders.each_with_index do |order, index|
              comparison = order_compare(a[:order][index], b[:order][index], order)
              break unless comparison.zero?
            end
            comparison.zero? ? a[:ordinal] <=> b[:ordinal] : comparison
          end
        end
        peer = -1
        starts = []
        previous = nil
        partition.each_with_index do |entry, index|
          equal = previous && entry[:order].zip(previous).all? { |a, b| a.nil? || b.nil? ? a.nil? && b.nil? : Types.compare(a, b).zero? }
          unless equal
            peer += 1
            starts << index
          end
          entry[:peer] = peer
          previous = entry[:order]
        end
        starts << partition.length
        partition.each do |entry|
          entry[:peer_start] = starts[entry[:peer]]
          entry[:peer_end] = starts[entry[:peer] + 1]
          entry[:group_starts] = starts
        end
      end
      partitions.values
    end

    def prepare_window_frame(spec, columns, order_exprs)
      frame = spec[:frame] || { mode: :range, start: { kind: :unbounded, direction: :preceding }, end: { kind: :current_row } }
      frame = frame.transform_values { |value| value.is_a?(Hash) ? value.dup : value }
      check_frame(frame, order_exprs)
      type = order_exprs.first&.type
      [:start, :end].each do |side|
        bound = frame[side]
        next unless bound[:kind] == :offset
        if frame[:mode] == :range && !Types::INTEGER_BITS.key?(type) && !%w[decimal f32 f64].include?(type)
          raise Error.new('0A000', "RANGE with offset PRECEDING/FOLLOWING is not supported for column type #{type}")
        end
        offset = evaluate(compile(bound[:value], []), [])
        raise Error.new('22013', 'frame starting or ending offset must not be negative') if offset.negative?
        if frame[:mode] == :range && Types::INTEGER_BITS.key?(type) && !offset.is_a?(Integer)
          raise Error.new('0A000', "RANGE with offset PRECEDING/FOLLOWING is not supported for column type #{type} and offset type decimal")
        end
        # The keys are floats, and may be infinite.
        bound[:offset] = frame[:mode] == :range && %w[f32 f64].include?(type) ? offset.to_f : offset
      end
      frame
    end

    public

    # What the text of a frame decides: its bounds are in order and each offset is a numeric literal (window.md §6). `orders`
    # is nil where another window gives the order.
    def check_frame(frame, orders)
      if frame[:start][:kind] == :unbounded && frame[:start][:direction] == :following
        raise Error.new('42P20', 'frame cannot start with UNBOUNDED FOLLOWING')
      end
      if frame[:end][:kind] == :unbounded && frame[:end][:direction] == :preceding
        raise Error.new('42P20', 'frame cannot end with UNBOUNDED PRECEDING')
      end
      rank = ->(bound) { bound[:kind] == :current_row ? 1 : (bound[:direction] == :preceding ? 0 : 2) }
      if rank.call(frame[:start]) > rank.call(frame[:end])
        raise Error.new('42P20', 'frame end cannot precede its start category')
      end
      raise Error.new('42P20', 'GROUPS mode requires an ORDER BY clause') if frame[:mode] == :groups && orders&.empty?
      offsets = [frame[:start], frame[:end]].select { |bound| bound[:kind] == :offset }
      return if offsets.empty?
      range = frame[:mode] == :range
      raise Error.new('42P20', 'RANGE with offset PRECEDING/FOLLOWING requires exactly one ORDER BY column') if range && orders && orders.length != 1
      offsets.each do |bound|
        value = bound[:value]
        next if value[:kind] == :literal && (Types::INTEGER_BITS.key?(value[:type]) || range && value[:type] == 'decimal')
        raise Error.new('0A000', "frame offset must be a non-negative #{range ? 'numeric' : 'integer'} literal")
      end
    end

    def window_frame_edge(bound, ending, mode, partition, index, orders)
      entry = partition[index]
      if bound[:kind] == :unbounded
        return bound[:direction] == :preceding ? 0 : partition.length
      end
      if mode == :rows
        shift = bound[:kind] == :current_row ? 0 : bound[:offset] * (bound[:direction] == :preceding ? -1 : 1)
        return index + shift + (ending ? 1 : 0)
      end
      if bound[:kind] == :current_row
        return ending ? entry[:peer_end] : entry[:peer_start]
      end
      if mode == :groups
        peer = entry[:peer] + bound[:offset] * (bound[:direction] == :preceding ? -1 : 1)
        starts = entry[:group_starts]
        return 0 if peer.negative?
        return partition.length if peer >= starts.length - 1
        return starts[peer + (ending ? 1 : 0)]
      end
      key = entry[:order].first
      return ending ? entry[:peer_end] : entry[:peer_start] if key.nil?
      order = orders.first
      descending = order[:direction] == :desc || order[:desc]
      sign = bound[:direction] == :preceding ? -1 : 1
      sign = -sign if descending
      offset = bound[:offset]
      threshold = sign.positive? ? key + offset : key - offset
      edge = partition.bsearch_index do |candidate|
        comparison = order_compare(candidate[:order].first, threshold, order)
        ending ? comparison.positive? : comparison >= 0
      end
      edge || partition.length
    end

    public :window_frame_edge
  end

  Engine.prepend(WindowExecution)
end
