# frozen_string_literal: true

module JedNative
  # The blocking file lane passes bounded, repeatable streams between logical
  # phases. A derived relation still owns its ordinary result buffer upstream.
  module SpillSelect
    FIXED_SPILL_AGGREGATES = %w[count sum avg min max bool_and bool_or every bit_and bit_or bit_xor].freeze
    COLLECTION_SPILL_AGGREGATES = %w[array_agg string_agg json_agg jsonb_agg json_agg_strict jsonb_agg_strict].freeze

    def select(statement)
      return super if !spill_select_shape?(statement) || limited_table_fold?(statement)
      profile_select(statement) { spill_select(statement) }
    end

    def spill_select(statement)
      owners = []
      old_scan = [@native_stream_scan, @native_scan_columns]
      @native_stream_scan = true
      @native_scan_columns = scan_column_inventory(statement)
      sources = statement[:from] || []
      joins = statement[:joins] || []
      where = statement[:where]
      rewritten = @explain_rewritten_from&.[](statement.object_id) || rewrite_join_inputs(sources, joins, where)
      if rewritten
        sources, joins, where = rewritten
      end
      input_sources = sources + joins.map { |join| join[:relation] }
      scopes = spill_input_scopes(sources, joins)
      scope = scopes.flatten(1)
      projections = expand_stars(statement[:columns], scope)
      expressions = projections.map { |item| fold_constants(compile(item[:expr], scope)) }
      columns = projections.zip(expressions).map { |item, expression| { name: item[:alias] || expression_name(item[:expr]), type: expression.type } }
      nodes = resolve_group_nodes(statement, scope)
      aggregate_nodes = spill_query_shape(statement)[1]
      grouped = !nodes.empty? || !aggregate_nodes.empty?
      validate_aggregate_scope(statement, scope, grouped)
      nodes = physical_group_nodes(statement, nodes, scope)
      predicate = compile_filter(where, scope)
      having = compile_filter(statement[:having], scope)
      orderings = spill_order_expressions(statement.merge(columns: projections), expressions, columns, scope)
      aggregates = aggregate_nodes.map { |node| compile(node, scope) }
      orderings.each do |expression, _|
        expression_nodes(expression).each do |item|
          id = item.extra.is_a?(Hash) ? item.extra[:aggregate_cache_id] : nil
          aggregates << item if id && aggregates.none? { |aggregate| aggregate.extra[:aggregate_cache_id] == id }
        end
      end
      groupings = (expressions + [having] + orderings.map(&:first)).compact.flat_map { |expression| expression_nodes(expression) }.select { |expression| expression.kind == :grouping }.uniq { |expression| aggregate_expression_key(expression) }
      offset = statement[:offset] ? evaluate(compile(statement[:offset], []), []) || 0 : 0
      limit = statement[:limit] ? evaluate(compile(statement[:limit], []), []) : nil
      raise Error.new('2201X', 'negative OFFSET') if offset.negative?
      raise Error.new('2201W', 'negative LIMIT') if limit && limit.negative?
      contradiction = respond_to?(:where_contradiction?) && where_contradiction?(compile_filter(statement[:where], scope))
      if spill_stream_aggregate_plan(statement, sources, joins, nodes, aggregates, predicate, scope)
        return spill_stream_aggregate(sources.first, expressions, columns, aggregates, predicate, contradiction, offset, limit)
      end
      physical_plan = @explain_runtime_plans && @explain_join_plans&.[](statement.object_id)
      physical_plan ||= base_join_plan(sources, joins, where, statement)
      if physical_plan
        sources = [physical_plan[:outer]]
        inner = physical_plan[:inner].merge(native_join_algorithm: physical_plan[:algorithm], native_index_plan: physical_plan[:index])
        joins = [joins.first.merge(relation: inner)]
        input_sources = sources + [inner]
        scopes = spill_input_scopes(sources, joins)
      end
      # A fully fixed prefix keeps authored slots in the spill lane. Use
      # the same access identities (and profile nodes) as the in-memory lane.
      fixed_plan = @explain_runtime_plans && @explain_nway_plans&.[](statement.object_id)
      if !fixed_plan && joins.all? { |edge| %i[left left_outer].include?(edge[:kind]) } && nway_join_shape?(sources, joins)
        fixed_plan = nway_join_plan(sources, joins, where, statement)
      end
      if fixed_plan && fixed_plan[:order] == input_sources.each_index.to_a && sources.length == 1
        input_sources = fixed_plan[:sources].each_with_index.map do |source, position|
          source.merge(native_access_plan: fixed_plan[:accesses][position])
        end
        joins = joins.each_with_index.map do |edge, i|
          step = fixed_plan[:steps][i]
          edge.merge(relation: input_sources[i + 1].merge(native_join_algorithm: step[:algorithm]))
        end
      else
        fixed_plan = nil
      end
      index_plan = if physical_plan
        physical_plan[:index]
      elsif sources.length == 1 && joins.length == 1
        edge = joins.first
        edge[:relation][:native_index_plan] || join_index_plan(Relation.new(columns: scopes.first, rows: []), edge[:relation], edge[:kind], edge[:on], edge[:using])
      end
      lane_groups = spill_group_lane?(statement, sources, joins, nodes, aggregates, groupings, predicate, scope)
      if lane_groups
        rows, key_expressions = spill_group_lane(sources.first, scope, nodes.first, aggregates, predicate, contradiction, owners, statement)
      else
        from_start = @cost
        inputs = input_sources.each_with_index.map do |source, index|
          next nil if index_plan && index == 1 || fixed_plan && index.positive? && fixed_plan[:steps][index - 1][:index]
          contradiction ? spill_owner(owners, RowSpool) : spill_source(source, scopes[index], statement, owners)
        end
        rows = inputs.first || spill_owner(owners, RowSpool)
        rows.push([]) if input_sources.empty? && !contradiction
        left_columns = scopes.first || []
        input_sources.drop(1).each_with_index do |_, relative|
          index = relative + 1
          join = index < sources.length ? { kind: :cross } : joins[index - sources.length]
          step = fixed_plan && fixed_plan[:steps][relative]
          bound = step ? step[:index] : index_plan
          rows = if bound
            spill_index_join(rows, bound, left_columns, scopes[index], join, owners)
          else
            spill_join(rows, inputs[index], left_columns, scopes[index], join, owners)
          end
          profile = step ? step[:node] : physical_plan&.dig(:node)
          profile.actual = @cost - from_start if profile
          left_columns += scopes[index]
        end
        if physical_plan && physical_plan[:reverse]
          reordered = spill_owner(owners, RowSpool)
          width = scopes.first.length
          rows.each { |row| reordered.push(row.drop(width) + row.take(width)) }
          rows.close
          rows = reordered
        end
        profile_checkpoint(:scan) if @explain_profile_frames
        filtered = spill_owner(owners, RowSpool)
        table = single_table_source(sources, joins)
        filter = table ? residual_filter(table, predicate, statement) : predicate
        rows.each { |row| filtered.push(row) if !filter || evaluate(filter, row) == true }
        rows.close
        rows = filtered
        profile_checkpoint(:filter) if @explain_profile_frames
      end
      if grouped
        rows, key_expressions = spill_groups(rows, scope, nodes, aggregates, owners, groupings) unless lane_groups
        replacements = aggregates + groupings
        expressions = expressions.map { |expression| spill_rewrite(expression, key_expressions, replacements) }
        having = spill_rewrite(having, key_expressions, replacements) if having
        orderings = orderings.map { |expression, order| [spill_rewrite(expression, key_expressions, replacements), order] }
        if having
          kept = spill_owner(owners, RowSpool)
          rows.each { |row| kept.push(row) if evaluate(having, row) == true }
          rows.close
          rows = kept
        end
      end
      profile_checkpoint(:aggregate) if @explain_profile_frames
      # A direct-column DISTINCT sorts its first occurrences alone.
      projected = projected_distinct_keys(expressions, orderings.map(&:first), grouped, false) if statement[:distinct]
      unless orderings.empty? || projected
        top_k = top_k_rows(limit, offset) unless grouped || statement[:distinct]
        rows = spill_order(rows, orderings, owners, order_units(top_k))
      end
      profile_checkpoint(:sort) if @explain_profile_frames
      if statement[:distinct]
        seen, output = spill_owner(owners, SpillStateMap), spill_owner(owners, RowSpool)
        rows.each do |row|
          values = expressions.map { |expression| evaluate(expression, row) }
          charge_hash_keys(values)
          next unless seen.insert(grouping_key(values))
          charge_state_entry
          output.push(values)
        end
        rows.close
        seen.close
        rows = output
        expressions = columns.each_with_index.map { |column, index| Expression.new(kind: :column, type: column[:type], value: index) }
      end
      profile_checkpoint(:distinct) if @explain_profile_frames
      if projected
        rows = spill_order(rows, projected.zip(orderings.map(&:last)), owners, OrderUnits::FULL_SORT)
        profile_checkpoint(:sort) if @explain_profile_frames
      end
      output = cursor_output(columns)
      output_owner = query_memory_owner if @query_memory && query_memory_collect_result?
      unless limit == 0
        window = rows.lazy.drop(offset)
        window = window.take(limit) if limit
        host_batch_rows(window, expressions, pulled: true).each do |row|
          statement[:distinct] ? charge : charge_checked
          values = expressions.map { |expression| evaluate(expression, row) }
          query_memory_add_row(output_owner, values, columns) if output_owner
          output << values
        end
      end
      profile_checkpoint(:root) if @explain_profile_frames
      result = Relation.new(columns: columns, rows: output)
      query_memory_attach(result, output_owner) if output_owner
      result
    ensure
      owners&.reverse_each(&:close)
      @native_stream_scan, @native_scan_columns = old_scan if old_scan
    end

    private

    # memory.md §6.6.1: fold directly into a measured group table, then hand
    # that table over in creation order when a reservation or work_mem rejects it.
    def spill_group_lane?(statement, sources, joins, nodes, aggregates, groupings, predicate, scope)
      return false if @explain_profile_frames || @max_cost.positive? || @lifetime_max_cost.positive?
      return false if statement[:distinct] || statement[:having] || !groupings.empty?
      return false unless sources.length == 1 && joins.empty? && nodes.length == 1 && nodes.first[:kind] == :column
      source = sources.first
      return false unless source[:kind] == :table && !@ctes.key?(source[:name]) && (stored = @tables[source[:name]])
      return false unless stored[:rows].is_a?(PagedRows) && Types::INTEGER_BITS.key?(compile(nodes.first, scope).type)
      return false unless aggregates.all? do |aggregate|
        extra = aggregate.extra
        %w[count sum avg min max].include?(aggregate.value) && !extra[:distinct] && !extra[:filter_expr] &&
          !extra[:within_group] && (extra[:aggregate_order] || []).empty? && aggregate.args.all? { |arg| arg.kind == :star || pushdown_safe?(arg) }
      end
      access = scan_access_plan(stored, predicate, statement)
      %i[full primary].include?(access[:kind]) && (!predicate || pushdown_safe?(predicate))
    end

    def spill_group_lane(source, scope, node, aggregates, predicate, contradiction, owners, statement)
      stored = @tables.fetch(source[:name])
      key_expression = fold_constants(compile(node, scope))
      resident = spill_owner(owners, SpillOwner)
      entries = {}
      groups = key_rows = nil
      input = if contradiction
        []
      else
        access = scan_access_plan(stored, predicate, statement)
        selected = execute_scan_access(stored, predicate, access)
        predicate = residual_filter(stored, predicate, statement, access)
        unless selected
          debit(full_scan_pages(stored))
          charge_scan_payload(stored)
          ordinals = stored[:native_primary_entries]&.lazy&.map(&:last) || stored[:rows].each_index
          selected = scan_rows(stored, ordinals)
        end
        selected
      end
      input.each do |row|
        predicate ? charge_checked : charge
        next if predicate && evaluate(predicate, row) != true
        key = grouping_key([evaluate(key_expression, row)])
        fresh = false
        if groups
          found, state = groups.get(key)
          unless found
            state = [key_rows.length] + aggregates.map { |aggregate| spill_accumulator(aggregate) }
            key_rows.push(key)
            charge_state_entry
          end
        else
          state = entries[key]
          unless state
            state = [entries.length] + aggregates.map { |aggregate| spill_accumulator(aggregate) }
            entries[key] = state
            charge_state_entry
            fresh = true
          end
        end
        rejected = false
        if fresh
          rejected = !resident.reserve(MemorySchedule::ENTRY + (key + state).sum { |value| LogicalMemory.value_bytes(value) })
        end
        state = state.dup
        aggregates.each_with_index do |aggregate, index|
          charge_checked
          values = aggregate.args.map { |argument| argument.kind == :star ? 1 : evaluate(argument, row) }
          before = LogicalMemory.value_bytes(state[index + 1])
          state[index + 1] = spill_fold(aggregate, state[index + 1], values, nil, index)
          if !groups
            accepted = resident.reserve(LogicalMemory.value_bytes(state[index + 1]) - before)
            rejected ||= !accepted
          end
        end
        if groups
          groups.put(key, state)
        else
          entries[key] = state
          if rejected
            resident.release
            groups, key_rows = spill_owner(owners, SpillStateMap), spill_owner(owners, RowSpool)
            entries.each do |entry_key, entry_state|
              groups.put(entry_key, entry_state)
              key_rows.push(entry_key)
            end
            entries = nil
          end
        end
      end
      output = spill_owner(owners, RowSpool)
      finalize = lambda do |key, state|
        key + aggregates.each_with_index.map { |aggregate, index| spill_finalize(aggregate, state[index + 1], nil, index) }
      end
      if groups
        key_rows.each { |key| output.push(finalize.call(key, groups.get(key).last)) }
        key_rows.close
        groups.close
      else
        values = entries.map { |key, state| finalize.call(key, state) }
        resident.release
        values.each { |row| output.push(row) }
      end
      [output, [key_expression]]
    end

    # A plain whole-table fold needs no retained input rows. Keep budgeted and
    # profiled statements on the ordinary lane: their admission/abort schedule
    # is observable. Decimal and expression operands also retain that lane.
    def spill_stream_aggregate_plan(statement, sources, joins, nodes, aggregates, predicate, scope)
      return if @query_memory || @max_cost.positive? || @lifetime_max_cost.positive? || @explain_profile_frames
      return unless sources.length == 1 && joins.empty? && nodes.empty? && !aggregates.empty?
      return if statement[:distinct] || statement[:having] || !(statement[:order_by] || []).empty?
      source = sources.first
      return unless source[:kind] == :table && !@ctes.key?(source[:name]) && (stored = @tables[source[:name]])
      return if source[:native_pushed_filter]
      return unless aggregates.all? do |aggregate|
        extra = aggregate.extra
        next false if extra[:distinct] || extra[:filter_expr] || extra[:within_group] || !(extra[:aggregate_order] || []).empty?
        operand = aggregate.args.first
        next false unless aggregate.args.length == 1 && operand
        case aggregate.value
        when 'count' then %i[star column].include?(operand.kind)
        when 'min', 'max' then operand.kind == :column
        when 'sum' then operand.kind == :column && %w[i16 i32 f32 f64].include?(operand.type)
        when 'avg' then operand.kind == :column && %w[f32 f64].include?(operand.type)
        else false
        end
      end
      predicate = compile_filter(source[:native_access_predicate], scope) if source[:native_access_predicate]
      access = source[:native_access_plan] || scan_access_plan(stored, predicate, statement)
      # Bound scans keep their existing metering path. The full scan can defer
      # its page/row block until the walk succeeds, just like native folds.
      access if access[:kind] == :full
    end

    def spill_stream_aggregate(source, expressions, columns, aggregates, predicate, contradiction, offset, limit)
      stored = @tables.fetch(source[:name])
      states = aggregates.map { |aggregate| spill_accumulator(aggregate) }
      survivors = 0
      unless contradiction
        scan_units = full_scan_pages(stored)
        scan_units += primary_scan_units(stored, nil, @native_scan_columns&.[](stored[:name])).sum if stored[:native_primary_metadata]
        debit(scan_units + stored[:rows].length)
        ordinals = stored[:native_primary_entries]&.lazy&.map(&:last) || stored[:rows].each_index
        input = scan_rows(stored, ordinals)
        input.each do |row|
          next if predicate && evaluate(predicate, row) != true
          survivors += 1
          aggregates.each_with_index do |aggregate, index|
            operand = aggregate.args.first
            value = operand.kind == :star ? 1 : evaluate(operand, row)
            if aggregate.value == 'count'
              states[index][0] += 1 unless value.nil?
            else
              states[index] = spill_fold(aggregate, states[index], [value], nil, index)
            end
          end
        end
      end
      charge_checked(survivors * aggregates.length)
      row = aggregates.each_with_index.map { |aggregate, index| spill_finalize(aggregate, states[index], nil, index) }
      output = cursor_output(columns)
      if offset.zero? && limit != 0
        projections = expressions.map { |expression| spill_rewrite(expression, [], aggregates) }
        host_batch_rows([row], projections, pulled: true).each do |values|
          charge_checked
          output << projections.map { |expression| evaluate(expression, values) }
        end
      end
      Relation.new(columns: columns, rows: output)
    end

    def spill_select_shape?(statement)
      return false unless spill_available? && statement[:kind] == :select && !statement[:with] && !statement[:distinct_on]
      has_window, aggregates = spill_query_shape(statement)
      return false if has_window || !(statement[:windows] || {}).empty?
      sources = (statement[:from] || []) + (statement[:joins] || []).map { |join| join[:relation] }
      return false unless sources.all? { |source| !source[:lateral] && %i[table subquery].include?(source[:kind]) && !source[:columns] && !source[:column_aliases] }
      if statement[:distinct] && streaming_select_shape?(statement) && sources.length == 1 && (stored = @tables[sources[0][:name]])
        scope = table_columns(stored, sources[0][:alias] || sources[0][:name])
        predicate = compile_filter(statement[:where], scope)
        return false unless scan_access_plan(stored, predicate, statement)[:order] == :blocking
      end
      return false if (statement[:joins] || []).any? { |join| join[:using] || join[:natural] || %i[right full right_outer full_outer].include?(join[:kind]) }
      return false unless aggregates.all? { |node| spill_aggregate_supported?(node) }
      return true if statement[:distinct] || !aggregates.empty? || !(statement[:group_by] || []).empty?
      joins = statement[:joins] || []
      return false if joins.empty?
      from = statement[:from] || []
      rewritten = rewrite_join_inputs(from, joins, statement[:where]) || [from, joins, statement[:where]]
      if (plan = base_join_plan(*rewritten, statement))
        return plan[:algorithm] == :hash
      end
      return false unless from.length == 1 && joins.length == 1
      left = spill_source_columns(from.first)
      right = spill_source_columns(joins.first[:relation])
      return false if join_index_plan(Relation.new(columns: left, rows: []), joins.first[:relation], joins.first[:kind], joins.first[:on], nil)
      !!hash_join_keys(compile_filter(joins.first[:on], left + right), left.length)
    end

    # These are syntax facts, independent of bindings, statistics, or the current
    # catalog. Key them by the retained statement, not a fresh wrapper Array on
    # every execution; those wrappers defeated the bounded window-shape cache.
    def spill_query_shape(statement)
      @native_spill_shapes ||= {}.compare_by_identity
      return @native_spill_shapes[statement] if @native_spill_shapes.key?(statement)
      shape = [contains_window?(statement[:columns]) || contains_window?(statement[:order_by]),
               projection_aggregates([statement[:columns], statement[:having], statement[:order_by]])]
      @native_spill_shapes.shift if @native_spill_shapes.length >= 64
      @native_spill_shapes[statement] = shape
    end

    def spill_owner(owners, klass, **options, &block)
      owner = klass.new(self, **options, &block)
      owners << owner
      owner
    end

    def spill_aggregate_supported?(node)
      (FIXED_SPILL_AGGREGATES + COLLECTION_SPILL_AGGREGATES).include?(node[:name]) && !node[:within_group] && (node[:order_by] || []).empty?
    end

    # Each input's columns, marked where an outer join may NULL-extend them.
    def spill_input_scopes(sources, joins)
      sources.map { |source| spill_source_columns(source) } + joins.map do |join|
        columns = spill_source_columns(join[:relation])
        next columns unless %i[left left_outer].include?(join[:kind])
        columns.map { |column| column.merge(whole_nullable: true) }
      end
    end

    def spill_source_columns(source)
      if source[:kind] == :table && (stored = @tables[source[:name]]) && !@ctes.key?(source[:name])
        table_columns(stored, source[:alias] || source[:name])
      else
        ParameterBindings.new(self, {}).relation_columns(source, @outer.flat_map(&:first))
      end
    end

    def single_table_source(sources, joins)
      return nil unless sources.length == 1 && joins.empty? && sources.first[:kind] == :table && !@ctes.key?(sources.first[:name])

      @tables[sources.first[:name]]
    end

    def spill_source(source, scope, statement, owners)
      output = spill_owner(owners, RowSpool)
      mask = spill_mask(statement, scope)
      if source[:kind] == :table && (stored = @tables[source[:name]]) && !@ctes.key?(source[:name])
        profile_start = @cost if source[:native_scan_profile]
        predicate = if source[:native_access_predicate]
          compile_filter(source[:native_access_predicate], scope)
        elsif (statement[:from] || []).length == 1 && (statement[:joins] || []).empty?
          compile_filter(statement[:where], scope)
        end
        pushed = compile_filter(source[:native_pushed_filter], scope)
        input = source[:native_access_plan] ? execute_scan_access(stored, predicate, source[:native_access_plan]) : primary_scan(stored, predicate)
        unless input
          debit(full_scan_pages(stored))
          charge_scan_payload(stored)
          ordinals = stored[:native_primary_entries]&.lazy&.map(&:last) || stored[:rows].each_index
          input = scan_rows(stored, ordinals)
        end
        input.each do |row|
          pushed ? charge_checked : charge
          next if pushed && evaluate(pushed, row) != true
          output.push(mask.each_index.map { |index| mask[index] ? row[index] : nil })
        end
        source[:native_scan_profile].actual += @cost - profile_start if profile_start
      else
        relation = source_relation(source)
        query_memory_release(relation) if @query_memory
        relation.rows.each { |row| output.push(mask.each_index.map { |index| mask[index] ? row[index] : nil }) }
      end
      output
    end

    def spill_mask(statement, scope)
      touched = Array.new(scope.length, false)
      visit = lambda do |node|
        case node
        when Array then node.each { |child| visit.call(child) }
        when Hash
          if node[:kind] == :call && node[:name] == 'count' && node[:args]&.first&.dig(:kind) == :star
            visit.call(node[:filter])
          elsif %i[column star].include?(node[:kind])
            scope.each_with_index do |column, index|
              whole_row = !node[:table] && column[:table] == node[:name] && scope.none? { |candidate| candidate[:name] == node[:name] }
              touched[index] = true if whole_row || (!node[:table] || column[:table] == node[:table]) && (node[:kind] == :star || column[:name] == node[:name])
            end
          else
            node.each_value { |child| visit.call(child) }
          end
        end
      end
      visit.call(statement)
      # A virtual column reads as its expression over the stored columns of
      # its own relation (generated-columns.md §5.1), and tests a stored one
      # where an outer join may NULL-extend that relation (§5.3).
      scope.each_with_index do |column, index|
        info = touched[index] && column[:virtual]
        next unless info
        names = generation_column_names(info[:expr])
        scope.each_with_index do |other, position|
          ordinal = other[:source_ordinal]
          touched[position] = true if other[:table] == column[:table] && ordinal &&
                                     (names.include?(info[:names][ordinal]) || column[:whole_nullable] && ordinal == info[:guard])
        end
      end
      touched
    end

    def spill_join(left, right, left_columns, right_columns, join, owners)
      output = spill_owner(owners, RowSpool)
      predicate = compile_filter(join[:on], left_columns + right_columns)
      gate = join[:relation]&.dig(:native_original_on)
      keys = hash_join_keys(gate ? compile_filter(gate, left_columns + right_columns) : predicate, left_columns.length,
                            costed: join[:relation]&.dig(:native_join_algorithm) == :hash)
      forced = join[:relation]&.dig(:native_join_algorithm) == :hash || join[:relation]&.dig(:native_fixed_hash)
      keys = nil if join[:relation]&.dig(:native_join_algorithm) == :nested
      if keys && !forced
        pairs = left.length * right.length
        width = keys.sum { |_, _, type| FileFormat::STORAGE_WIDTH.fetch(type, 1) }
        on_work = hash_join_operator_count(predicate)
        matches = keys.reduce(pairs) { |count, _| (count + 199) / 200 }
        keys = nil if !%i[left left_outer].include?(join[:kind]) && (left.length + right.length) * width + matches * (width + 4 * keys.length + on_work) > pairs * on_work
      end
      if keys
        build = spill_owner(owners, SpillHashRows)
        codec = statistics_codec
        right.each do |row|
          encoded = hash_join_row_key(row, keys, 1, codec)
          build.push(statistics_hash(encoded), [Bytea.new(encoded), CompositeValue.new(row)]) if encoded
        end
      end
      predicate_kernel = native_compiled_join_predicate(predicate)
      left.each do |left_row|
        matched = false
        matches = if keys
          encoded = hash_join_row_key(left_row, keys, 0, codec)
          spool = spill_owner(owners, RowSpool)
          if encoded
            build.each(statistics_hash(encoded)) do |stored_key, row|
              charge(CostSchedule::HASH_PROBE * hash_key_blocks([encoded.bytesize, stored_key.bytesize].min))
              spool.push(row) if encoded == stored_key
            end
          end
          spool
        else
          right
        end
        matches.each do |right_row|
          charge(CostSchedule::NESTED_PAIR) unless keys
          row = left_row + right_row
          next if predicate && (predicate_kernel ? predicate_kernel.call(self, row, @params) : evaluate(predicate, row)) != true
          matched = true
          output.push(row)
        end
        output.push(left_row + Array.new(right_columns.length)) if !matched && %i[left left_outer].include?(join[:kind])
        if keys
          matches.close
          owners.delete(matches)
        end
      end
      build&.close
      left.close
      right.close
      output
    end

    def spill_index_join(left, plan, left_columns, right_columns, join, owners)
      output = spill_owner(owners, RowSpool)
      predicate = compile_filter(join[:on], left_columns + right_columns)
      outer = Relation.new(columns: left_columns, rows: [])
      predicate_kernel = native_compiled_join_predicate(predicate)
      plan = prepare_join_index_execution(plan)
      left.each do |row|
        matches = RowSpool.new(self)
        matched = false
        join_index_relation(plan, outer, row, spool: matches) do |inner|
          combined = row + inner.to_a
          next if predicate && (predicate_kernel ? predicate_kernel.call(self, combined, @params) : evaluate(predicate, combined)) != true
          matched = true
          output.push(combined)
        end
        if !matched && %i[left left_outer].include?(join[:kind])
          output.push(row + Array.new(right_columns.length))
        end
      ensure
        matches&.close
      end
      left.close
      output
    end

    def spill_order_expressions(statement, expressions, columns, scope)
      (statement[:order_by] || []).map do |order|
        node = order[:expr]
        expression = if node[:kind] == :literal && node[:value].is_a?(Integer)
          raise Error.new('42P10', 'ORDER BY position out of range') unless node[:value].between?(1, expressions.length)
          fold_constants(compile(Marshal.load(Marshal.dump(statement[:columns][node[:value] - 1][:expr])), scope))
        elsif node[:kind] == :column && !node[:table] && (index = columns.index { |column| column[:name] == node[:name] })
          fold_constants(compile(Marshal.load(Marshal.dump(statement[:columns][index][:expr])), scope))
        else
          fold_constants(compile(node, scope))
        end
        ensure_comparable_type(expression.type)
        [expression, order]
      end
    end

    def spill_order(rows, orderings, owners, units)
      charge_order_work(rows.length, units)
      decorated = spill_owner(owners, RowSpool)
      width = nil
      rows.each do |row|
        width ||= row.length
        decorated.push(row + orderings.map { |expression, _| evaluate(expression, row) })
      end
      rows.close
      width ||= 0
      compare = lambda do |left, right|
        result = 0
        orderings.each_with_index do |(_, order), index|
          result = order_compare(left[width + orderings.length + index], right[width + orderings.length + index], order)
          break unless result.zero?
        end
        result
      end
      sorter = spill_owner(owners, ExternalSorter, &compare)
      decorated.each do |row|
        charge_sort_keys(row.last(orderings.length))
        keys = row.last(orderings.length).map do |value|
          spill_collation_sort_value(value)
        end
        sorter.push(row + keys)
      end
      decorated.close
      output = spill_owner(owners, RowSpool)
      sorter.each { |row| output.push(row) }
      sorter.close
      output
    end

    def spill_groups(rows, scope, nodes, aggregates, owners, groupings = [])
      argument_kernels = aggregates.map { |aggregate| native_compiled_aggregate_arguments(aggregate) }
      sets = expand_grouping_sets(nodes)
      master = sets.flatten(1).uniq
      keys = master.map { |node| fold_constants(compile(node, scope)) }
      output = spill_owner(owners, RowSpool)
      decorated = keys.each_index.select { |index| keys[index].kind != :column }
      unless decorated.empty?
        copy = spill_owner(owners, RowSpool)
        rows.each { |row| copy.push(row + decorated.map { |index| evaluate(keys[index], row) }) }
        rows.close
        rows = copy
      end
      sets.each do |set|
        groups, key_rows, seen, collections = spill_owner(owners, SpillStateMap), spill_owner(owners, RowSpool), spill_owner(owners, SpillStateMap), spill_owner(owners, SpillHashRows)
        unique = spill_owner(owners, SpillStateMap)
        key_indices = set.map { |node| master.index(node) }
        if set.empty?
          groups.put([], [0] + aggregates.map { |aggregate| spill_accumulator(aggregate) })
          key_rows.push([])
        end
        rows.each do |row|
          tuple = key_indices.map do |index|
            keys[index].kind == :column ? row[keys[index].value] : row[scope.length + decorated.index(index)]
          end
          charge_hash_keys(tuple)
          tuple = grouping_key(tuple)
          found, state = groups.get(tuple)
          if found
            state = state.dup
          else
            state = [key_rows.length] + aggregates.map { |aggregate| spill_accumulator(aggregate) }
            key_rows.push(tuple)
            charge_state_entry unless tuple.empty?
          end
          aggregates.each_with_index do |aggregate, index|
            next if aggregate.extra[:filter_expr] && evaluate(aggregate.extra[:filter_expr], row) != true
            charge_checked
            if aggregate.extra[:within_group]
              values = aggregate.extra[:aggregate_order].map { |argument, _| evaluate(argument, row) }
              next if !aggregate.extra[:host_aggregate] && !AggregateExecution::HYPOTHETICAL.include?(aggregate.value) && values.first.nil?
              values[0] = values[0].to_f if aggregate.value == 'percentile_cont' && !values[0].is_a?(IntervalValue)
              charge_sort_keys(values)
              collections.push(state[0] * aggregates.length + index, values)
              next
            end
            kernel = argument_kernels[index]
            values = kernel ? kernel.call(self, row, @params) : aggregate.args.map { |argument| argument.kind == :star ? 1 : evaluate(argument, row) }
            charge_checked if aggregate.value == 'string_agg' || aggregate.value.include?('object_agg') || AggregateExecution::PAIRS.include?(aggregate.value)
            orders = (aggregate.extra[:aggregate_order] || []).map { |argument, _| evaluate(argument, row) }
            charge_sort_keys(orders)
            if aggregate.extra[:distinct]
              next if values.first.nil? && !distinct_keeps_null?(aggregate)
              charge_hash_key(values.first)
              next unless seen.insert(grouping_key([state[0], index, *values]))
              charge_state_entry
            end
            unless orders.empty?
              collections.push(state[0] * aggregates.length + index, orders + values)
              next
            end
            state[index + 1] = spill_fold(aggregate, state[index + 1], values, collections, state[0] * aggregates.length + index, unique)
          end
          groups.put(tuple, state)
        end
        key_rows.each do |tuple|
          _, state = groups.get(tuple)
          values = master.each_index.map { |index| (position = key_indices.index(index)) ? tuple[position] : nil }
          values.concat(aggregates.each_with_index.map do |aggregate, index|
            if aggregate.extra[:within_group]
              aggregate = aggregate.dup
              direct = (aggregate.extra[:direct_args] || aggregate.args).map do |argument|
                Expression.new(kind: :literal, type: argument.type, value: direct_argument(spill_rewrite(argument, keys, []), values))
              end
              if aggregate.extra[:host_aggregate]
                aggregate.extra = aggregate.extra.merge(direct_args: direct)
              else
                aggregate.args = direct
              end
            end
            spill_finalize(aggregate, state[index + 1], collections, state[0] * aggregates.length + index)
          end)
          groupings.each do |grouping|
            values << grouping.args.reduce(0) do |mask, argument|
              index = keys.index { |key| aggregate_expression_key(key) == aggregate_expression_key(argument) }
              raise Error.new('42803', 'GROUPING argument must be a grouping expression') unless index
              (mask << 1) | (key_indices.include?(index) ? 0 : 1)
            end
          end
          output.push(values)
        end
        key_rows.close
        collections.close
        unique.close
        seen.close
        groups.close
      end
      rows.close
      [output, keys]
    end

    def spill_accumulator(expression)
      state = case expression.value
      when 'count' then [0]
      when 'sum' then [cast_value(0, expression.type), false]
      when 'avg' then [cast_value(0, expression.type), 0]
      when *COLLECTION_SPILL_AGGREGATES then [false]
      else [nil]
      end
      CompositeValue.new(state)
    end

    def spill_fold(expression, packed, values, collections, owner, unique = nil)
      state = packed.dup
      value = values.first
      name = expression.value
      case name
      when 'count' then state[0] += 1 unless value.nil?
      when 'sum', 'avg'
        unless value.nil?
          state[0] = sum_fold(state[0], cast_value(value, expression.type), expression.type)
          state[1] = name == 'sum' ? true : state[1] + 1
        end
      when 'min', 'max'
        minmax_fold_work(state[0], value) unless value.nil? || state[0].nil?
        state[0] = value if !value.nil? && (state[0].nil? || (name == 'min' ? Types.compare(value, state[0]).negative? : Types.compare(value, state[0]).positive?))
      when 'bool_and', 'every', 'bool_or'
        state[0] = state[0].nil? ? value : name == 'bool_or' ? state[0] || value : state[0] && value unless value.nil?
      when 'bit_and', 'bit_or', 'bit_xor'
        state[0] = state[0].nil? ? value : state[0].public_send({ 'bit_and' => :&, 'bit_or' => :|, 'bit_xor' => :^ }.fetch(name), value) unless value.nil?
      else
        return packed if name == 'string_agg' && value.nil?
        return CompositeValue.new([true]) if name.end_with?('_strict') && value.nil?
        if name.start_with?('json')
          charge_checked
          image = json_image_value(value, expression.args.first.type, expression.args.first, binary: name.start_with?('jsonb'))
          values = [JsonValue.new(image.value, binary: true, source: name.start_with?('jsonb') ? nil : image.to_s)]
        end
        collections.push(owner, values)
        state[0] = true
      end
      CompositeValue.new(state)
    end

    def spill_finalize(expression, state, collections, owner)
      name = expression.value
      case name
      when 'sum' then state[1] ? sum_result(expression, state[0], nil) : nil
      when 'avg' then state[1].zero? ? nil : sum_result(expression, state[0], state[1])
      when *FIXED_SPILL_AGGREGATES then state[0]
      when 'array_agg'
        return nil unless state[0]
        values = collections.each(owner).map(&:first)
        if expression.args.first.type.end_with?('[]')
          raise Error.new('22004', 'cannot accumulate null arrays') if values.any?(&:nil?)
          raise Error.new('2202E', 'cannot accumulate empty arrays') if values.any?(&:empty?)
          raise Error.new('2202E', 'cannot accumulate arrays of differing dimensions') unless values.all? { |value| value.dimensions == values.first.dimensions && value.lower_bounds == values.first.lower_bounds }
          ArrayValue.new(values, element_type: expression.args.first.type.delete_suffix('[]'))
        else
          cast_value(values, expression.type)
        end
      when 'string_agg'
        return nil unless state[0]
        output = nil
        collections.each(owner) { |value, delimiter| output ? output << (delimiter || '') << value : output = value.dup }
        expression.type == 'bytea' ? Bytea.new(output) : output
      else
        return nil unless state[0]
        values, fragments = [], []
        collections.each(owner) do |row|
          values << row.first.value
          fragments << row.first.to_s unless name.start_with?('jsonb')
        end
        source = unless name.start_with?('jsonb')
          type = expression.args.first.type
          composite = type == 'record' || type.end_with?('[]') || @types.key?(type)
          '[' + fragments.each_with_index.map { |fragment, index| (index.zero? ? '' : composite && !values[index].nil? ? ", \n " : ', ') + fragment }.join + ']'
        end
        JsonValue.new(values, binary: name.start_with?('jsonb'), source: source)
      end
    end

    def spill_rewrite_node(expression, keys, aggregates)
      signature = aggregate_expression_key(expression)
      index = keys.index { |key| aggregate_expression_key(key) == signature }
      replacement = aggregates.index do |aggregate|
        if expression.extra.is_a?(Hash) && expression.extra[:aggregate_cache_id]
          aggregate.extra.is_a?(Hash) && aggregate.extra[:aggregate_cache_id] == expression.extra[:aggregate_cache_id]
        else
          aggregate_expression_key(aggregate) == signature
        end
      end
      index = keys.length + replacement if index.nil? && replacement
      return Expression.new(kind: :column, type: expression.type, value: index) if index
      expression.dup
    end
  end
  Engine.prepend(SpillSelect)
end
