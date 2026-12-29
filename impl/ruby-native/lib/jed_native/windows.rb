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
      raise Error.new('0A000', 'DISTINCT window aggregates are not supported') if node[:distinct]
      raise Error.new('0A000', 'ordered window aggregate arguments are not supported') if node[:order_by] && !node[:order_by].empty?
      if node[:filter] && !Functions.aggregate_call?(node)
        raise Error.new('0A000', 'FILTER is only valid for aggregate window functions')
      end
      node[:args].each do |arg|
        raise Error.new('42P20', 'window function calls cannot be nested') unless window_nodes(arg).empty?
      end
      result = super
      validate_window_arguments(name, node[:args], result.args) if WINDOW_ARITIES.key?(name)
      result.extra = result.extra.merge(window_id: node.object_id)
      result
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

    def aggregate_expr?(expression)
      return true if expression.extra.is_a?(Hash) && expression.extra[:over] && contains_aggregate?(expression.extra[:over])
      super
    end

    # The filtered input of a window query whose ORDER BY its scan already
    # yields, so no sort follows (window.md §5.2), and whether the window stage's
    # output is still to be reversed. A LIMIT reads only the rows it needs when
    # every window looks backward over that order.
    def window_ordered_relation(statement, stored, scope, predicate)
      return nil unless window_order_shape?(statement)
      access = scan_access_plan(stored, predicate, statement)
      order = window_access_order(statement, stored, access)
      return nil unless order
      wanted = window_prefix_rows(statement, stored, scope, order) if %i[full primary].include?(access[:kind])
      # Window ties keep forward key order, so a full reverse scan is turned
      # around only after the window stage.
      reverse = order == :reverse
      previous = [@native_stream_scan, @native_reverse_scan, @native_ordered_scan]
      @native_stream_scan, @native_reverse_scan, @native_ordered_scan = true, reverse && !wanted.nil?, true
      start = @cost
      input = execute_scan_access(stored, predicate, access) || storage_stream_rows(stored, reverse: reverse && !wanted.nil?)
      owner, mask = query_memory_owner, query_memory_mask(scope) if @query_memory
      rows = []
      filter_work = 0
      unless wanted == 0
        input.each do |row|
          if predicate
            charge_checked
            before = @cost
            accepted = evaluate(predicate, row) == true
            filter_work += @cost - before
            next unless accepted
          else
            charge
          end
          query_memory_add_row(owner, row, scope, mask) if owner
          rows << row
          break if rows.length == wanted
        end
      end
      profile_accumulate(:scan, @cost - start - filter_work) if @explain_profile_frames
      relation = Relation.new(columns: scope, rows: rows)
      query_memory_attach(relation, owner, mask) if owner
      [relation, reverse && wanted.nil?]
    ensure
      @native_stream_scan, @native_reverse_scan, @native_ordered_scan = previous if previous
    end

    # The scan prefix EXPLAIN prices for the same rule.
    def window_scan_prefix(statement, stored, access)
      return nil unless window_order_shape?(statement) && %i[full primary].include?(access[:kind])
      order = window_access_order(statement, stored, access)
      return nil unless order
      wanted = window_prefix_rows(statement, stored, scan_source_columns(stored, statement[:from].first), order)
      { count: wanted, descending: order == :reverse }
    end

    def evaluate(expr, row, group = nil)
      if expr.kind == :call && expr.extra && expr.extra[:over]
        key = [expr.extra[:window_id], row.object_id, group&.object_id]
        unless @window_values && @window_values.key?(key)
          raise Error.new('42P20', 'window functions are not allowed in this context')
        end
        return @window_values[key]
      end
      super
    end

    def prepare_window_values(statement, columns, contexts)
      @window_values = {}
      if @query_memory
        previous_partition_owner = @query_memory_window_partition_owner
        @query_memory_window_partition_owner = query_memory_owner
        result_owner = query_memory_owner
      end
      definitions = {}
      (statement[:windows] || {}).each do |name, spec|
        definitions[name] = resolve_window_spec(spec, definitions)
      end
      definitions.each_value do |spec|
        (spec[:partition_by] + spec[:order_by].map { |item| item[:expr] }).each do |key|
          raise Error.new('42P20', 'window functions are not allowed in window definitions') unless window_nodes(key).empty?
          validate_window_key(compile(key, columns))
        end
      end
      forbidden = [statement[:where], statement[:having], statement[:group_by]]
      forbidden.concat((statement[:joins] || []).map { |join| join[:on] })
      unless forbidden.all? { |value| window_nodes(value).empty? }
        raise Error.new('42P20', 'window functions are not allowed in this clause')
      end
      nodes = window_nodes(statement[:columns]) + window_nodes(statement[:order_by])
      grouped = !(statement[:group_by] || []).empty? || contains_aggregate?(statement[:columns]) || contains_aggregate?(statement[:windows]) || contains_aggregate?(statement[:order_by])
      if grouped && (!nodes.empty? || !definitions.empty?) && !respond_to?(:validate_aggregate_scope)
        grouping = statement[:group_by] || []
        [statement[:columns], statement[:windows], statement[:order_by]].each do |value|
          validate_window_grouping(value, grouping, columns)
        end
      end
      shared = {}
      charged = {}
      nodes.uniq(&:object_id).each do |node|
        spec = resolve_window_spec(node[:over], definitions)
        (spec[:partition_by] + spec[:order_by].map { |item| item[:expr] }).each do |key|
          raise Error.new('42P20', 'window functions are not allowed in window definitions') unless window_nodes(key).empty?
        end
        expression = compile(node, columns)
        partition_exprs = spec[:partition_by].map { |key| fold_constants(compile(key, columns)) }
        order_exprs = spec[:order_by].map { |key| fold_constants(compile(key[:expr], columns)) }
        (partition_exprs + order_exprs).each { |key| validate_window_key(key) }
        # PARTITION BY and ORDER BY need the type's comparison operators.
        (partition_exprs + order_exprs).each { |key| ensure_comparable_type(Types.normalize(key.type)) }
        frame = prepare_window_frame(spec, columns, order_exprs)
        cache_key = [spec[:partition_by], spec[:order_by]]
        # Compound keys have independent materialization slots for each window
        # expression under the shared cost contract.
        cache_key << node.object_id unless (partition_exprs + order_exprs).all? { |key| key.kind == :column }
        # Per-row keys are charged once per identical partition/sort definition
        # (window.md §8), even where compound keys keep per-node slots.
        charge_keys = !charged.key?([spec[:partition_by], spec[:order_by]])
        charged[[spec[:partition_by], spec[:order_by]]] = true
        partitions = shared[cache_key] ||= window_partitions(contexts, partition_exprs, order_exprs, spec[:order_by], charge_keys: charge_keys)
        partitions.each do |partition|
          evaluate_window_partition(node, expression, spec, frame, partition)
        end
        if @query_memory
          contexts.each do |row, group|
            value = @window_values[[node.object_id, row.object_id, group&.object_id]]
            query_memory_add(result_owner, LogicalMemory.value_bytes(value, expression.type))
          end
        end
      end
    ensure
      if @query_memory && result_owner
        query_memory_release(@query_memory_window_partition_owner)
        @query_memory_window_partition_owner = previous_partition_owner
      end
    end

    private

    # An ORDER BY key naming a select item that holds a window call computes that
    # call again, as its own window (cost.md §3).
    def separate_window_orders(orders, projections, columns)
      orders.map do |order|
        kind, index, = select_order_key(order, projections, columns, []) if order_names_output?(order[:expr], columns)
        next order unless kind == :output && contains_window?(projections[index][:expr])
        order.merge(expr: plan_copy_query(projections[index][:expr]))
      end
    end

    # A sole unpartitioned row_number() over the query's own ORDER BY leaves its
    # rows sorted, so the outer sort does no work (cost.md §3).
    def row_number_order?(statement, orders, keys, columns)
      nodes = window_nodes(statement[:columns]) + window_nodes(statement[:order_by])
      return false unless nodes.length == 1 && nodes.first[:name] == 'row_number'
      definitions = {}
      (statement[:windows] || {}).each { |name, spec| definitions[name] = resolve_window_spec(spec, definitions) }
      spec = resolve_window_spec(nodes.first[:over], definitions)
      return false unless spec[:partition_by].empty? && spec[:order_by].length == orders.length
      spec[:order_by].each_with_index.all? do |order, i|
        expression = compile(order[:expr], columns)
        keys[i].kind == :column && expression.kind == :column && expression.value == keys[i].value &&
          !expression.instance_variable_get(:@native_collation)&.table && !keys[i].instance_variable_get(:@native_collation)&.table &&
          (order[:direction] == :desc) == (orders[i][:direction] == :desc) && order_nulls_first?(order) == order_nulls_first?(orders[i])
      end
    end

    def order_nulls_first?(order)
      order[:nulls] ? order[:nulls] == :first : order[:direction] == :desc
    end

    def window_order_shape?(statement)
      return false if statement[:kind] != :select || statement[:distinct_on] || (statement[:order_by] || []).empty? || statement[:having]
      return false unless (statement[:group_by] || []).empty? && (statement[:joins] || []).empty? && (statement[:from] || []).length == 1
      source = statement[:from].first
      return false unless source[:kind] == :table && @tables.key?(source[:name]) && !@ctes.key?(source[:name])
      windowed = [statement[:columns], statement[:order_by]]
      contains_window?(windowed) && !contains_aggregate?(windowed + [statement[:windows]])
    end

    def window_access_order(statement, stored, access)
      return nil if %i[gin gist].include?(access[:kind])
      projections = expand_stars(statement[:columns], scan_source_columns(stored, statement[:from].first))
      order = primary_scan_order(statement[:order_by], stored, scan_source_columns(stored, statement[:from].first), projections)
      return order if %i[full primary primary_interval].include?(access[:kind])
      order if order == :forward && fixed_index_key?(stored, access)
    end

    # OFFSET + LIMIT when a scan of that many rows decides them, else nil.
    def window_prefix_rows(statement, stored, scope, order)
      return nil if statement[:distinct] || !statement[:limit]
      definitions = {}
      (statement[:windows] || {}).each { |name, spec| definitions[name] = resolve_window_spec(spec, definitions) }
      nodes = window_nodes(statement[:columns]) + window_nodes(statement[:order_by])
      return nil unless nodes.all? { |node| window_reads_backward?(node, resolve_window_spec(node[:over], definitions), stored, scope, order) }
      offset, limit = select_window_bounds(statement)
      top_k_rows(limit, offset)
    end

    def window_reads_backward?(node, spec, stored, scope, order)
      return false if window_candidates(node) || !spec[:partition_by].empty? || spec[:order_by].empty?
      return false unless primary_scan_order(spec[:order_by], stored, scope) == order
      case node[:name]
      when 'row_number', 'rank', 'dense_rank' then return true
      when 'percent_rank', 'cume_dist', 'ntile', 'lead' then return false
      when 'lag'
        shift = node[:args][1]
        return true unless shift
        return false unless metadata_expression?(shift)
        shift = fold_constants(compile(shift, scope))
        return shift.kind == :literal && (shift.value.nil? || !shift.value.negative?)
      end
      unique = spec[:order_by].length >= stored[:native_primary_metadata][:columns].length
      frame = spec[:frame]
      return unique unless frame
      return frame[:mode] == :rows || unique if frame[:end][:kind] == :current_row
      frame[:end][:direction] == :preceding
    end

    def validate_window_key(expression)
      raise Error.new('0A000', 'correlated window keys are not supported') if expression.kind == :outer
      if expression.kind == :collate && !%w[text varchar char].include?(expression.args.first.type)
        raise Error.new('42804', 'COLLATE requires text')
      end
      (expression.args || []).each { |arg| validate_window_key(arg) if arg.is_a?(Expression) }
    end

    def validate_window_grouping(value, grouping, columns)
      if value.is_a?(Array)
        value.each { |child| validate_window_grouping(child, grouping, columns) }
      elsif value.is_a?(Hash)
        return if %i[subquery exists array_query].include?(value[:kind])
        return if value[:kind] == :call && Functions.aggregate_call?(value) && !value[:over]
        return if grouping.any? { |key| key == value }
        if value[:kind] == :column
          expression = compile(value, columns)
          allowed = grouping.any? do |key|
            key[:kind] == :column && compile(key, columns).value == expression.value
          end
          raise Error.new('42803', "column #{value[:name]} must appear in GROUP BY") unless allowed
        end
        value.each do |key, child|
          validate_window_grouping(child, grouping, columns) unless %i[query with].include?(key)
        end
      end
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
      contexts.each_with_index do |(row, group), ordinal|
        key = partition_exprs.map { |expression| evaluate(expression, row, group) }
        order = order_exprs.map { |expression| evaluate(expression, row, group) }
        if @query_memory
          [partition_exprs, order_exprs].zip([key, order]).each do |exprs, values|
            exprs.each_with_index do |expr, i|
              # A COLLATE label on a slot reuses that slot's value.
              next if expr.kind == :column || expr.kind == :collate && expr.args.first.kind == :column
              query_memory_add(@query_memory_window_partition_owner, LogicalMemory.value_bytes(values[i], expr.type))
            end
          end
          query_memory_add(@query_memory_window_partition_owner, MemorySchedule::ENTRY + query_memory_key_bytes(key)) unless partitions.key?(key)
          query_memory_add(@query_memory_window_partition_owner, query_memory_collation_bytes(order, @query_memory_window_partition_owner))
        end
        (partitions[key] ||= []) << { row: row, group: group, order: order, ordinal: ordinal }
        entries << [key, order] if charge_keys
      end
      if charge_keys
        entries.each { |key, _| charge_hash_keys(key) }
        entries.each { |_, order| charge_sort_keys(order) } unless orders.empty?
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
      if frame[:mode] == :groups && order_exprs.empty?
        raise Error.new('42P20', 'GROUPS requires ORDER BY')
      end
      [:start, :end].each do |side|
        bound = frame[side]
        next unless bound[:kind] == :offset
        expression = compile(bound[:value], [])
        offset = evaluate(expression, [])
        raise Error.new('22004', 'frame offset cannot be NULL') if offset.nil?
        raise Error.new('22013', 'frame offset must not be negative') if offset.negative?
        if frame[:mode] == :range
          raise Error.new('42P20', 'RANGE offset requires one ORDER BY key') unless order_exprs.length == 1
          type = order_exprs.first.type
          unless Types::INTEGER_BITS.key?(type) || %w[decimal f32 f64].include?(type)
            raise Error.new('0A000', 'RANGE offsets require a numeric ordering key')
          end
          if Types::INTEGER_BITS.key?(type) && !offset.is_a?(Integer)
            raise Error.new('0A000', 'integer RANGE keys require integer offsets')
          end
        elsif !offset.is_a?(Integer)
          raise Error.new('42804', 'frame offset must be an integer')
        end
        bound[:offset] = offset
      end
      frame
    end

    def evaluate_window_partition(node, expression, spec, frame, partition)
      count = partition.length
      return if count.zero?
      name = expression.value
      args = expression.args
      memory_owner = query_memory_owner if @query_memory
      cached_values = if %w[lag lead first_value last_value nth_value].include?(name)
        partition.map do |entry|
          value = evaluate(args[0], entry[:row], entry[:group])
          query_memory_add(memory_owner, LogicalMemory.value_bytes(value, args[0].type)) if @query_memory
          value
        end
      end
      ntile = nil
      if name == 'ntile'
        first = partition.first
        ntile = evaluate(args.first, first[:row], first[:group])
        raise Error.new('22014', 'argument of ntile must be greater than zero') if ntile && ntile <= 0
      end
      aggregate_rows = nil
      aggregate_expr = nil
      if Functions.aggregate?(name)
        aggregate_rows = Array.new(count)
        values_at = lambda do |position|
          aggregate_rows[position] ||= begin
            entry = partition[position]
            values = args.map { |arg| arg.kind == :star ? 1 : evaluate(arg, entry[:row], entry[:group]) }
            moving = frame[:start][:kind] != :unbounded || frame[:exclude] && frame[:exclude] != :no_others || expression.extra[:filter_expr]
            retaining = name.match?(/\A(?:array_agg|string_agg|jsonb?_agg|jsonb?_object_agg)/)
            if @query_memory && (moving || retaining)
              args.each_with_index do |arg, index|
                query_memory_add(memory_owner, LogicalMemory.value_bytes(values[index], arg.type)) unless arg.kind == :star
              end
            end
            values
          end
        end
        if frame[:start][:kind] != :unbounded && (impl = expression.extra[:host_aggregate]).is_a?(TransitionAggregate) && impl.moving && moving_transition_allowed?(expression)
          sliding = {} if !expression.extra[:filter_expr] && (!frame[:exclude] || frame[:exclude] == :no_others)
          expression = expression.dup
          expression.extra = expression.extra.merge(host_aggregate: impl.moving)
        end
        synthetic_args = args.each_with_index.map { |arg, index| Expression.new(kind: :column, type: arg.type, value: index) }
        aggregate_expr = Expression.new(kind: :call, type: expression.type, value: name, args: synthetic_args,
                                       extra: expression.extra.merge(over: nil, filter_expr: nil))
      end
      # The default frame folds each row once, FILTER or not. An explicit frame
      # with FILTER or EXCLUDE folds every row's frame again (window.md §8).
      filter = expression.extra[:filter_expr] if aggregate_expr
      carried = aggregate_expr && (!spec[:frame] || !filter) && (!frame[:exclude] || frame[:exclude] == :no_others)
      incremental = carried && %w[count sum avg min max bool_and bool_or every array_agg].include?(name)
      expanding = carried && !incremental && !sliding && !expression.extra[:host_aggregate] && frame[:start][:kind] == :unbounded
      prefix = [] if expanding
      previous_indices = nil
      previous_result = nil
      accumulator = { count: 0, value: nil }
      previous_low = 0
      previous_high = 0
      partition.each_with_index do |entry, index|
        charge_checked
        value = case name
                when 'row_number' then index + 1
                when 'rank' then entry[:peer_start] + 1
                when 'dense_rank' then entry[:peer] + 1
                when 'percent_rank' then count == 1 ? 0.0 : entry[:peer_start].to_f / (count - 1)
                when 'cume_dist' then entry[:peer_end].to_f / count
                when 'ntile'
                  if ntile
                    base, remainder = count.divmod(ntile)
                    threshold = (base + 1) * remainder
                    index < threshold ? index / (base + 1) + 1 : (index - threshold) / [base, 1].max + remainder + 1
                  end
                when 'lag', 'lead'
                  offset = args[1] ? evaluate(args[1], entry[:row], entry[:group]) : 1
                  if offset
                    target = index + (name == 'lead' ? offset : -offset)
                    if target.between?(0, count - 1)
                      cached_values[target]
                    elsif args[2]
                      evaluate(args[2], entry[:row], entry[:group])
                    end
                  end
                else
                  indices = window_frame_indices(frame, partition, index, spec[:order_by])
                  if name == 'first_value' || name == 'last_value' || name == 'nth_value'
                    nth = name == 'nth_value' ? evaluate(args[1], entry[:row], entry[:group]) : 1
                    raise Error.new('22016', 'nth_value argument must be greater than zero') if nth && nth <= 0
                    target = name == 'last_value' ? indices.last : nth && indices[nth - 1]
                    if target
                      cached_values[target]
                    end
                  else
                    if sliding
                      slide_transition(aggregate_expr, sliding, indices, values_at)
                    elsif incremental
                      low = indices.first || 0
                      high = indices.empty? ? low : indices.last + 1
                      reset = low < previous_low || high < previous_high || (low != previous_low && name != 'count')
                      if reset
                        accumulator = { count: 0, value: nil }
                        previous_low = low
                        previous_high = low
                      end
                      if name == 'count'
                        previous_low.upto([low, previous_high].min - 1) do |position|
                          charge_checked
                          accumulator[:count] -= 1 unless values_at.call(position)[0].nil?
                        end
                      end
                      [previous_high, low].max.upto(high - 1) do |position|
                        charge_checked
                        next if filter && !window_filter_passes?(filter, partition[position])
                        window_accumulate(accumulator, values_at.call(position)[0], name, expression.type)
                      end
                      if name == 'array_agg' && (reset || high != previous_high)
                        # Peers share a snapshot. Later rows may extend the running frame.
                        previous_result = aggregate_array_value(expression, accumulator[:value].to_a.dup)
                      end
                      previous_low, previous_high = low, high
                      name == 'array_agg' ? previous_result : window_accumulator_value(accumulator, name, expression.type)
                    elsif expanding
                      high = indices.length
                      if high > previous_high || index.zero?
                        aggregate_expr.extra[:window_fold_charged] = true
                        previous_high.upto(high - 1) do |position|
                          charge_checked
                          next if filter && !window_filter_passes?(filter, partition[position])
                          prefix << values_at.call(position)
                          # Each row pays for its own fold; the prefix is only read again.
                          aggregate(aggregate_expr, [prefix.last])
                        end
                        previous_high = high
                        previous_result = unmetered_storage_scope { aggregate(aggregate_expr, prefix) }
                      end
                      previous_result
                    else
                      # A row whose frame equals the previous row's reuses its
                      # result, except under an explicit frame with FILTER.
                      reusable = !expression.extra[:filter_expr] || !spec[:frame]
                      if reusable && (!frame[:exclude] || frame[:exclude] == :no_others) && indices == previous_indices
                        previous_result
                      elsif expression.extra[:filter_expr]
                        selected = indices.filter_map do |position|
                          charge_checked
                          next unless window_filter_passes?(filter, partition[position])
                          values_at.call(position)
                        end
                        aggregate_expr.extra[:window_fold_charged] = true
                        previous_indices = indices
                        previous_result = aggregate(aggregate_expr, selected)
                      else
                        previous_indices = indices
                        previous_result = aggregate(aggregate_expr, indices.map { |position| values_at.call(position) })
                      end
                    end
                  end
                end
        @window_values[[node.object_id, entry[:row].object_id, entry[:group]&.object_id]] = value
      end
    ensure
      query_memory_release(memory_owner) if @query_memory && memory_owner
    end

    def window_filter_passes?(filter, entry) = evaluate(filter, entry[:row], entry[:group]) == true

    def window_accumulate(state, value, name, type)
      if name == 'array_agg'
        (state[:value] ||= []) << value
        return
      end
      return if value.nil?
      state[:count] += 1
      case name
      when 'count' then nil
      when 'sum', 'avg'
        number = Types.cast(value, type)
        state[:value] = sum_fold(state[:value] || cast_value(0, type), number, type)
      when 'min'
        minmax_fold_work(state[:value], value) unless state[:value].nil?
        state[:value] = value if state[:value].nil? || Types.compare(value, state[:value]).negative?
      when 'max'
        minmax_fold_work(state[:value], value) unless state[:value].nil?
        state[:value] = value if state[:value].nil? || Types.compare(value, state[:value]).positive?
      when 'bool_and', 'every'
        state[:value] = state[:value].nil? ? value : state[:value] && value
      when 'bool_or'
        state[:value] = state[:value].nil? ? value : state[:value] || value
      end
    end

    def window_accumulator_value(state, name, type)
      return state[:count] if name == 'count'
      return nil if state[:count].zero?
      total = state[:value]
      return Types.binary('/', total, Types.cast(state[:count], type), type: type) if name == 'avg'
      # The decimal cap applies to a frame's total, not to the running sum.
      total.is_a?(Decimal) ? total.in_range : total
    end

    def window_frame_indices(frame, partition, index, orders)
      low = window_frame_edge(frame[:start], false, frame[:mode], partition, index, orders)
      high = window_frame_edge(frame[:end], true, frame[:mode], partition, index, orders)
      low = [[low, 0].max, partition.length].min
      high = [[high, 0].max, partition.length].min
      return [] if low >= high
      indices = (low...high).to_a
      case frame[:exclude]
      when :current_row then indices.reject { |position| position == index }
      when :group then indices.reject { |position| partition[position][:peer] == partition[index][:peer] }
      when :ties then indices.reject { |position| position != index && partition[position][:peer] == partition[index][:peer] }
      else indices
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
      if ending
        position = partition.length
        partition.each_with_index do |candidate, candidate_index|
          comparison = order_compare(candidate[:order].first, threshold, order)
          if comparison.positive?
            position = candidate_index
            break
          end
        end
        position
      else
        position = partition.length
        partition.each_with_index do |candidate, candidate_index|
          comparison = order_compare(candidate[:order].first, threshold, order)
          if comparison >= 0
            position = candidate_index
            break
          end
        end
        position
      end
    end

    public :window_frame_indices, :window_frame_edge
  end

  Engine.prepend(WindowExecution)
end
