# frozen_string_literal: true

module JedNative
  module AggregateCatalog
    EXTRA_AGGREGATES = %w[mode percentile_cont percentile_disc rank dense_rank percent_rank cume_dist json_object_agg jsonb_object_agg json_object_agg_strict jsonb_object_agg_strict json_object_agg_unique jsonb_object_agg_unique json_object_agg_unique_strict jsonb_object_agg_unique_strict].freeze
    def aggregate?(name)
      EXTRA_AGGREGATES.include?(name.to_s) || super
    end
  end
  Functions.singleton_class.prepend(AggregateCatalog)

  module AggregateExecution
    ORDERED = %w[mode percentile_cont percentile_disc].freeze
    HYPOTHETICAL = %w[rank dense_rank percent_rank cume_dist].freeze
    MOMENTS = %w[var_pop var_samp variance stddev_pop stddev_samp stddev].freeze
    OVERLOADED_UNARY = (%w[sum avg bit_and bit_or bit_xor array_agg] + MOMENTS).freeze
    PAIRS = %w[covar_pop covar_samp corr regr_count regr_avgx regr_avgy regr_sxx regr_syy regr_sxy regr_slope regr_intercept regr_r2].freeze
    # Two operands make one row value, an operation of its own.
    ROW_OPERANDS = (PAIRS + %w[string_agg json_object_agg json_object_agg_strict json_object_agg_unique json_object_agg_unique_strict
                               jsonb_object_agg jsonb_object_agg_strict jsonb_object_agg_unique jsonb_object_agg_unique_strict]).freeze
    NUMERIC = %w[i16 i32 i64 decimal f32 f64 unknown null].freeze

    def select(statement)
      old_states = @aggregate_group_states
      old_cache = @aggregate_cached_results
      @aggregate_group_states = {}
      @aggregate_cached_results = {}
      [statement[:where], *(statement[:joins] || []).map { |join| join[:on] }].each do |value|
        raise Error.new('42803', 'aggregate functions are not allowed in this clause') if local_aggregate?(value)
      end
      super
    ensure
      @aggregate_group_states = old_states
      @aggregate_cached_results = old_cache
    end

    def evaluate(expression, row, group = nil)
      state = group && @aggregate_group_states && @aggregate_group_states[group.object_id]
      if expression.kind == :grouping
        raise Error.new('42803', 'GROUPING requires a grouped query') unless state
        return expression.args.reduce(0) do |mask, argument|
          signature = aggregate_expression_key(argument)
          raise Error.new('42803', 'GROUPING argument must be a grouping expression') unless state[:keys].key?(signature)
          (mask << 1) | (state[:active].include?(signature) ? 0 : 1)
        end
      end
      super
    end

    def resolve_group_nodes(statement, columns)
      aliases = (statement[:columns] || []).to_h { |item| [item[:alias], item[:expr]] }
      resolve = lambda do |node|
        if node[:kind] == :literal && node[:value].is_a?(Integer)
          index = node[:value] - 1
          raise Error.new('42P10', 'GROUP BY position out of range') unless index.between?(0, statement[:columns].length - 1)
          statement[:columns][index][:expr]
        elsif node[:kind] == :column && !node[:table] && columns.none? { |column| column[:name] == node[:name] } && aliases[node[:name]]
          aliases[node[:name]]
        elsif %i[rollup cube grouping_sets].include?(node[:kind])
          node.merge(sets: node[:sets].map { |set| set.map { |item| resolve.call(item) } })
        else
          node
        end
      end
      nodes = (statement[:group_by] || []).map { |node| resolve.call(node) }
      return nodes if nodes.empty? || nodes.any? { |node| %i[rollup cube grouping_sets].include?(node[:kind]) }

      # A complete base-table primary key determines the remaining columns.
      # They become ordinary master grouping keys, including in joins; derived
      # relations and grouping sets do not confer this dependency.
      slots = nodes.filter_map { |node| compile(node, columns).value if node[:kind] == :column }
      sources = (statement[:from] || []) + (statement[:joins] || []).map { |join| join[:relation] }
      sources.each do |source|
        next if nodes.any? { |node| %i[rollup cube grouping_sets].include?(node[:kind]) }
        next unless source[:kind] == :table && !@ctes.key?(source[:name]) && (stored = @tables[source[:name]])
        primary = stored[:constraints].find { |constraint| constraint[:kind] == :primary_key }
        next unless primary && !primary[:columns].empty?
        label = source[:alias] || source[:name]
        # An alias list renames the columns, not their places in the table.
        primary_slots = primary[:columns].map do |name|
          ordinal = stored[:columns].index { |column| column[:name] == name }
          columns.index { |column| column[:table] == label && (column[:source_ordinal] ? column[:source_ordinal] == ordinal : column[:name] == name) }
        end
        next unless primary_slots.all? { |slot| slot && slots.include?(slot) }

        columns.each_with_index do |column, slot|
          next unless column[:table] == label && !slots.include?(slot)
          nodes << { kind: :column, name: column[:name], table: label, native_ordinal: slot, implied: true }
          slots << slot
        end
      end
      nodes
    end

    # The grouping keys a plain GROUP BY works over: a key its primary key implies is kept only
    # when an output reads it, and all of them when an output computes (aggregates.md §16).
    def physical_group_nodes(statement, nodes, columns)
      return nodes unless nodes.any? { |node| node[:implied] } && nodes.all? { |node| node[:kind] == :column }
      return nodes if statement[:having] || statement[:distinct_on] || grouping_call?([statement[:columns], statement[:order_by]])

      projections = expand_stars(statement[:columns], columns)
      names = projections.map { |item| { name: item[:alias] || expression_name(item[:expr]) } }
      sorted = (statement[:order_by] || []).map { |order| order[:expr] }.reject { |node| order_names_output?(node, names) }
      outputs = projections.map { |item| item[:expr] } + sorted
      read = []
      outputs.each do |node|
        next if plain_aggregate_call?(node)
        return nodes unless node[:kind] == :column && (slot = compile(node, columns)).kind == :column

        read << slot.value
      end
      nodes.reject { |node| node[:implied] && !read.include?(node[:native_ordinal]) }
    end

    def plain_aggregate_call?(node)
      node[:kind] == :call && !node[:over] && !node[:within_group] && node[:name] != 'mode' &&
        Functions.aggregate_call?(node) && !host_aggregate_name?(node[:name])
    end

    # Whether two references name one column, however either is written.
    def same_column?(left, right, columns)
      return false unless left[:kind] == :column && right[:kind] == :column
      left, right = compile(left, columns), compile(right, columns)
      left.kind == right.kind && left.value == right.value && %i[column outer].include?(left.kind)
    end

    # A sort key may add a COLLATE to an item written without one (grammar.md §11).
    def distinct_key_match?(item, key, columns)
      return true if item == key || same_column?(item, key, columns)
      return false unless key[:kind] == :collate
      return distinct_key_match?(item, key[:expr], columns) unless item[:kind] == :collate
      item[:name] == key[:name] && distinct_key_match?(item[:expr], key[:expr], columns)
    end

    def validate_aggregate_scope(statement, columns, grouped)
      [statement[:where], *(statement[:joins] || []).map { |join| join[:on] }].each do |value|
        raise Error.new('42803', 'aggregates are not allowed in this clause') if local_aggregate?(value)
      end
      projections = expand_stars(statement[:columns] || [], columns)
      aliases = projections.to_h { |item| [item[:alias] || expression_name(item[:expr]), item[:expr]] }
      if statement[:distinct] && !statement[:distinct_on]
        (statement[:order_by] || []).each do |order|
          key = order[:expr]
          next if key[:kind] == :literal && key[:value].is_a?(Integer)
          key = aliases[key[:name]] if key[:kind] == :column && !key[:table] && aliases[key[:name]]
          next if projections.any? { |item| distinct_key_match?(item[:expr], key, columns) }
          raise Error.new('42P10', 'for SELECT DISTINCT, ORDER BY expressions must appear in select list')
        end
      end
      unless grouped
        raise Error.new('42803', 'GROUPING requires a grouped query') if grouping_call?([projections, statement[:order_by]])
        return
      end
      nodes = resolve_group_nodes(statement, columns)
      keys = expand_grouping_sets(nodes).flatten(1).uniq
      keys.each { |key| raise Error.new('42803', 'GROUP BY cannot contain aggregate functions') if local_aggregate?(key) }
      allowed = keys.filter_map do |key|
        compile(key, columns).value if key[:kind] == :column
      end
      sources = (statement[:from] || []) + (statement[:joins] || []).map { |join| join[:relation] }
      sources.each do |source|
        next unless source[:kind] == :table && @tables.key?(source[:name])
        next if nodes.any? { |node| %i[rollup cube grouping_sets].include?(node[:kind]) }
        key = @tables[source[:name]][:constraints].find { |constraint| constraint[:kind] == :primary_key }
        next unless key
        label = source[:alias] || source[:name]
        primary_slots = key[:columns].map { |name| columns.index { |column| column[:table] == label && column[:name] == name } }
        allowed.concat(columns.each_index.select { |index| columns[index][:table] == label }) if primary_slots.all? { |slot| allowed.include?(slot) }
      end
      validator = lambda do |value|
        if value.is_a?(Array)
          value.each { |child| validator.call(child) }
        elsif value.is_a?(Hash)
          if %i[subquery exists array_query].include?(value[:kind])
            metadata = query_metadata(value[:query], columns)
            metadata[:external_columns].each do |column|
              slot = columns.index { |candidate| candidate[:table] == column[:table] && candidate[:name] == column[:name] }
              raise Error.new('42803', 'subquery uses an ungrouped outer column') unless slot.nil? || allowed.include?(slot)
            end
            next
          end
          next if keys.include?(value)
          if value[:kind] == :call && value[:name] == 'grouping'
            raise Error.new('42803', 'GROUPING arguments must be grouping expressions') unless value[:args].all? { |arg| keys.include?(arg) }
            next
          end
          if value[:kind] == :call && Functions.aggregate_call?(value) && !value[:over]
            value[:args].each { |arg| validator.call(arg) } if value[:within_group]
            next
          end
          if value[:kind] == :column
            expression = compile(value, columns)
            next if expression.kind == :outer
            slots = expression.kind == :row ? expression.args.map(&:value) : [expression.value]
            raise Error.new('42803', "column #{value[:name]} must appear in GROUP BY") unless slots.all? { |slot| allowed.include?(slot) }
          end
          value.each { |key, child| validator.call(child) unless %i[query with].include?(key) }
        end
      end
      validator.call(projections)
      validator.call(statement[:having])
      validator.call(statement[:windows])
      (statement[:order_by] || []).each do |order|
        key = order[:expr]
        key = aliases[key[:name]] if key[:kind] == :column && !key[:table] && aliases[key[:name]]
        validator.call(key)
      end
      (statement[:distinct_on] || []).each do |key|
        key = aliases[key[:name]] if key[:kind] == :column && !key[:table] && aliases[key[:name]]
        validator.call(key)
      end
    end

    # What a grouped SELECT computes, resolved once. +signatures+ and +key_slots+
    # find a grouping expression by its resolved form and by its syntax node.
    AggregatePlan = Struct.new(:sets, :keys, :compiled, :signatures, :key_slots, :having, :aggregates, :contexts, :rows_owner,
                               :synthetic_rows, :columnar)

    def aggregate_plan(statement, columns, group_nodes)
      sets = expand_grouping_sets(group_nodes)
      keys = sets.flatten(1).uniq
      compiled = keys.map { |key| fold_constants(compile(key, columns)) }
      aggregates = projection_aggregates([statement[:columns], statement[:having], statement[:order_by]]).map { |node| compile(node, columns) }
      # An ORDER BY ordinal or alias resolves its select expression afresh. Its
      # aggregate occurrences have independent accumulator slots, as explicit
      # aggregate sort expressions do.
      (statement[:order_by] || []).each do |order|
        key = order[:expr]
        projection = if key[:kind] == :literal && key[:value].is_a?(Integer)
          statement[:columns][key[:value] - 1]
        elsif key[:kind] == :column && !key[:table]
          statement[:columns].find { |item| (item[:alias] || expression_name(item[:expr])) == key[:name] }
        end
        next unless projection
        projection_aggregates(projection[:expr]).each { |node| aggregates << compile(node.dup, columns) }
      end
      plan = AggregatePlan.new(sets, keys, compiled, compiled.map { |expression| aggregate_expression_key(expression) },
                               keys.each_with_index.to_h, compile_filter(statement[:having], columns), aggregates, [])
      if @query_memory
        plan.rows_owner = query_memory_owner
        plan.synthetic_rows = []
        plan.columnar = @query_memory_contexts.last[:vector_group]
      end
      plan
    end

    def build_aggregate_contexts(statement, relation, group_nodes)
      plan = aggregate_plan(statement, relation.columns, group_nodes)
      unless plan.keys.empty?
        key_kernel = native_compiled_relation_keys(plan.compiled) if relation.rows.is_a?(Array)
        key_values = if key_kernel
          key_kernel.call(self, relation.rows, @params)
        else
          relation.rows.map { |row| plan.compiled.map { |expression| evaluate(expression, row) } }
        end
      end
      owners = []
      # A computed key is appended to its buffered row (memory.md §5.1).
      computed = plan.compiled.each_index.reject { |slot| plan.compiled[slot].kind == :column }
      if @query_memory && !computed.empty? && !@query_memory_contexts.last[:vector_group]
        appended = query_memory_owner
        types = computed.map { |slot| plan.compiled[slot].type }
        key_values.each { |values| query_memory_add(appended, query_memory_key_bytes(values.values_at(*computed), types)) }
      end
      plan.sets.each do |set|
        slots = set.map { |key| plan.key_slots.fetch(key) }
        # Grouping-set membership is fixed for this query. Read a resolved slot
        # instead of hashing an AST for every key of every input row.
        keys = slots.empty? ? EMPTY_GROUP_KEYS : ->(_, index) { values = key_values[index]; slots.map { |slot| values[slot] } }
        set_owners = {} if @query_memory
        groups, runs = fold_groups(relation.rows, keys, plan.aggregates, whole: set.empty?, owners: set_owners)
        finish_groups(plan, set, groups, runs, set_owners, relation.columns.length)
        owners << set_owners if set_owners
      end
      finish_aggregate_memory(plan, owners)
      query_memory_release(relation) if @query_memory
      query_memory_release(appended) if appended
      surviving_groups(plan)
    end
    EMPTY_GROUP_KEYS = ->(_, _) { [] }

    # Reduces every group of one grouping set, in creation order, to
    # [representative row, group rows].
    def finish_groups(plan, set, groups, runs, owners, width)
      positions = plan.keys.map { |key| set.index(key) }
      groups.each do |values, group|
        row = (group.first || Array.new(width)).dup
        state = { keys: {}, active: [] }
        plan.compiled.each_with_index do |expression, key_index|
          signature = plan.signatures[key_index]
          index = positions[key_index]
          state[:keys][signature] = index ? values[index] : nil
          state[:active] << signature if index
          row[expression.value] = nil if !index && expression.kind == :column
        end
        @aggregate_group_states[group.object_id] = state
        results = with_fold_owner(owners && owners[values]) do
          runs ? finish_runs(plan.aggregates, runs.fetch(values), group) : plan.aggregates.map { |expression| aggregate(expression, group) }
        end
        if owners
          synthetic = plan.signatures.map { |signature| state[:keys][signature] } + results
          plan.synthetic_rows << synthetic
          unless plan.columnar
            query_memory_release(owners[values])
            query_memory_add_row(plan.rows_owner, synthetic)
          end
        end
        plan.contexts << [row, group]
      end
    end

    # HAVING reads the finished groups, once all of them are admitted.
    def surviving_groups(plan)
      return plan.contexts unless plan.having
      kept = plan.contexts.each_with_index.select do |(row, group), index|
        guard
        accepted = evaluate(plan.having, row, group) == true
        query_memory_release(plan.rows_owner, query_memory_row_bytes(plan.synthetic_rows[index])) if !accepted && @query_memory
        accepted
      end
      kept.map(&:first)
    end

    def finish_runs(aggregates, runs, group)
      aggregates.each_with_index.map do |expression, index|
        value = runs[index].finish.call
        cache_id = expression.extra[:aggregate_cache_id]
        @aggregate_cached_results[[cache_id, group.object_id]] = value if cache_id
        value
      end
    end

    # The columnar lane returns its entries after the last group is finished and
    # only then admits the finished rows (memory.md §5.4).
    def finish_aggregate_memory(plan, owners)
      return unless plan.columnar
      owners.each { |set_owners| set_owners.each_value { |owner| query_memory_release(owner) } }
      plan.synthetic_rows.each { |row| query_memory_add_row(plan.rows_owner, row) }
    end

    def expand_grouping_sets(nodes)
      result = [[]]
      nodes.each do |node|
        choices = case node[:kind]
                  when :grouping_sets then node[:sets]
                  when :rollup then node[:sets].length.downto(0).map { |count| node[:sets].first(count).flatten }
                  when :cube
                    raise Error.new('54001', 'too many grouping sets') if node[:sets].length > 12
                    ((1 << node[:sets].length) - 1).downto(0).map do |mask|
                      node[:sets].each_with_index.flat_map { |set, index| (mask & (1 << (node[:sets].length - index - 1))).zero? ? [] : set }
                    end
                  else [[node]]
                  end
        raise Error.new('54001', 'too many grouping sets') if result.length * choices.length > 4096
        result = result.flat_map { |prefix| choices.map { |suffix| prefix + suffix } }
      end
      result
    end

    def aggregate_expression_key(expression)
      [expression.kind, expression.type, expression.value,
       (expression.args || []).map { |arg| arg.is_a?(Expression) ? aggregate_expression_key(arg) : arg }]
    end

    def local_aggregate?(value)
      return value.any? { |child| local_aggregate?(child) } if value.is_a?(Array)
      return false unless value.is_a?(Hash)
      return false if %i[subquery exists array_query].include?(value[:kind])
      return true if value[:kind] == :call && Functions.aggregate_call?(value) && !value[:over]
      value.values.any? { |child| local_aggregate?(child) }
    end

    def grouping_call?(value)
      return value.any? { |child| grouping_call?(child) } if value.is_a?(Array)
      return false unless value.is_a?(Hash) && !%i[subquery exists array_query].include?(value[:kind])
      value[:kind] == :call && value[:name] == 'grouping' || value.each_value.any? { |child| grouping_call?(child) }
    end

    def projection_aggregates(value, result = [])
      if value.is_a?(Array)
        value.each { |child| projection_aggregates(child, result) }
      elsif value.is_a?(Hash)
        return result if %i[subquery exists array_query].include?(value[:kind])
        if value[:kind] == :call && Functions.aggregate_call?(value) && !value[:over]
          result << value
        else
          value.each { |key, child| projection_aggregates(child, result) unless %i[with query].include?(key) }
        end
      end
      result
    end

    def compile(node, columns)
      return super unless node && node[:kind] == :call
      name = node[:name]
      if name == 'grouping'
        raise Error.new('42601', 'invalid GROUPING syntax') if node[:over] || node[:distinct] || (node[:args] || []).empty? || node[:args].any? { |arg| arg[:kind] == :star }
        arguments = node[:args].map { |arg| compile(arg, columns) }
        raise Error.new('42803', 'GROUPING cannot refer to outer grouping columns') if arguments.any? { |argument| argument.kind == :outer }
        return Expression.new(kind: :grouping, type: 'i32', args: arguments)
      end
      is_aggregate = Functions.aggregate_call?(node)
      raise Error.new('42809', 'DISTINCT is only valid for aggregate functions') if node[:distinct] && !is_aggregate
      if node[:order_by] && !node[:order_by].empty? && !is_aggregate
        raise Error.new('42809', 'ORDER BY is only valid for aggregate functions')
      end
      if node[:filter] && !is_aggregate && !node[:over]
        raise Error.new('42809', 'FILTER is only valid for aggregate functions')
      end
      if node[:within_group]
        unless (ORDERED + HYPOTHETICAL).include?(name)
          lookup = node[:args] + node[:within_group].map { |order| order[:expr] }
          compile(node.except(:within_group, :filter, :over).merge(args: lookup), columns)
          raise Error.new('42809', "#{name} is not an ordered-set aggregate")
        end
        raise Error.new('42601', 'WITHIN GROUP cannot be combined with DISTINCT or argument ORDER BY') if node[:distinct] || (node[:order_by] && !node[:order_by].empty?)
        raise Error.new('0A000', 'ordered-set window aggregates are not supported') if node[:over]
        return compile_ordered_aggregate(node, columns)
      end
      raise Error.new('42883', "#{name} requires WITHIN GROUP") if ORDERED.include?(name)
      return super unless is_aggregate && !HYPOTHETICAL.include?(name)
      args = node[:args] || []
      raise Error.new('42803', 'aggregate FILTER cannot contain aggregate functions') if local_aggregate?(node[:filter])
      if args.length == 1 && OVERLOADED_UNARY.include?(name) &&
         (args.first[:kind] == :param || args.first[:kind] == :literal && args.first[:value].nil?)
        raise Error.new('42725', "function #{name}(unknown) is not unique")
      end
      raise Error.new('42809', 'count must be called with *') if args.empty? && name == 'count'
      wanted = PAIRS.include?(name) || name == 'string_agg' || name.include?('object_agg') ? 2 : 1
      raise Error.new('42883', "incorrect arguments for #{name}") unless args.length == wanted
      if args.any? { |arg| arg[:kind] == :star } && name != 'count'
        raise Error.new('42883', "#{name} does not accept *")
      end
      if !node[:over] && args.any? { |arg| local_aggregate?(arg) }
        raise Error.new('42803', 'aggregate function calls cannot be nested')
      end
      expression = super
      types = expression.args.map { |arg| Types.base(arg.type) }
      if types.length == 1 && OVERLOADED_UNARY.include?(name) && types.first == 'unknown' && expression.args.first.kind != :param
        raise Error.new('42725', "function #{name}(unknown) is not unique")
      end
      if (%w[sum avg] + MOMENTS + PAIRS).include?(name) && types.any? { |type| !NUMERIC.include?(type) }
        raise Error.new('42883', "#{name} requires numeric arguments")
      elsif %w[bool_and bool_or every].include?(name) && types.any? { |type| !%w[boolean unknown null].include?(type) }
        raise Error.new('42883', "#{name} requires boolean arguments")
      elsif %w[bit_and bit_or bit_xor].include?(name) && types.any? { |type| !%w[i16 i32 i64 unknown null].include?(type) }
        raise Error.new('42883', "#{name} requires integer arguments")
      elsif name == 'string_agg'
        # a bpchar argument takes the text slot through the stripping cast (bpchar.md §7)
        expression.args = expression.args.map { |arg| Types.base(arg.type) == 'bpchar' ? Expression.new(kind: :cast, type: 'text', args: [arg]) : arg }
        expression.args = expression.args.map do |arg|
          registered_cast(arg.type, 'text')&.context == :implicit ? host_unify_conversion(arg, 'text') : arg
        end
        types = expression.args.map { |arg| Types.base(arg.type) }
        if types.first == 'bytea' && expression.args[1].extra.is_a?(Hash) && expression.args[1].extra[:untyped]
          expression.args[1].type = 'bytea'
          expression.args[1].value = cast_value(expression.args[1].value, 'bytea')
          types[1] = 'bytea'
        end
        unless types.all? { |type| %w[text varchar char unknown null].include?(type) } || types.all? { |type| %w[bytea unknown null].include?(type) }
          raise Error.new('42883', 'string_agg arguments must both be text or bytea')
        end
        expression.type = types.include?('bytea') ? 'bytea' : 'text'
      elsif %w[min max].include?(name) && %w[json jsonpath].include?(types.first)
        raise Error.new('42883', 'type has no ordering operator')
      end
      raise Error.new('42883', 'DISTINCT input has no equality operator') if node[:distinct] && types.any? { |type| %w[json jsonpath].include?(type) }
      expression.type = %w[f32 f64].include?(types.first) ? 'f64' : 'decimal' if MOMENTS.include?(name)
      if PAIRS.include?(name)
        expression.type = name == 'regr_count' ? 'i64' : 'f64'
        # An f32 is exactly the f64 it widens to, so it needs no conversion.
        expression.args = expression.args.map { |arg| arg.type == 'f32' ? arg : float_argument(arg, 'f64') }
      end
      if name.start_with?('jsonb_')
        expression.type = 'jsonb'
      elsif name.start_with?('json_')
        expression.type = 'json'
      end
      if node[:order_by]
        node[:order_by].each do |order|
          if local_aggregate?(order[:expr]) || (respond_to?(:window_nodes, true) && !window_nodes(order[:expr]).empty?)
            raise Error.new('42803', 'aggregate ORDER BY cannot contain aggregates or window functions')
          end
          if node[:distinct] && args.none? { |arg| arg == order[:expr] }
            raise Error.new('42P10', 'DISTINCT aggregate ORDER BY expressions must be arguments')
          end
        end
        expression.extra = expression.extra.merge(aggregate_order: node[:order_by].map do |order|
          compiled = compile(order[:expr], columns)
          if %w[json jsonpath].include?(compiled.type)
            raise Error.new('42883', 'type has no ordering operator', hint: KeyLocation::ORDERING_HINT, position: expression_location(order[:expr], columns))
          end
          [compiled, order]
        end)
      end
      expression.extra = expression.extra.merge(aggregate_cache_id: node.object_id) unless node[:over]
      unless node[:over]
        inputs = expression.args + [expression.extra[:filter_expr]] + (expression.extra[:aggregate_order] || []).map(&:first)
        references = expression_nodes(inputs).select { |part| %i[column outer].include?(part.kind) }
        raise Error.new('42803', 'outer-level aggregates are not supported') if references.any? { |part| part.kind == :outer } && references.none? { |part| part.kind == :column }
      end
      expression
    end

    def compile_ordered_aggregate(node, columns)
      name = node[:name]
      args = (node[:args] || []).map { |arg| compile(arg, columns) }
      raise Error.new('42803', 'ordered-set ordering key cannot contain aggregates') if node[:within_group].any? { |order| local_aggregate?(order[:expr]) }
      orders = node[:within_group].map { |order| [compile(order[:expr], columns), order] }
      if HYPOTHETICAL.include?(name)
        raise Error.new('42883', 'hypothetical row and ordering keys must have equal widths') unless args.length == orders.length
        args.zip(orders).each do |arg, (key, _)|
          # A bare string literal takes an adopting key's type (host-types.md §5.3 step 1).
          if arg.kind == :literal && arg.extra.is_a?(Hash) && arg.extra[:untyped] && arg.value.is_a?(String) && literal_adopting?(key.type)
            arg.value = cast_value(arg.value, key.type, source_type: 'text')
            arg.type = key.type
          end
          # Each pair is also a common-type site: a bare literal reads as the key's type.
          adapt_site_literals([arg, key])
          common_type(arg.type, key.type)
        end
        type = %w[rank dense_rank].include?(name) ? 'i64' : 'f64'
      else
        raise Error.new('42883', 'ordered-set aggregate requires one ordering key') unless orders.length == 1
        raise Error.new('42883', 'incorrect ordered-set direct argument count') unless args.length == (name == 'mode' ? 0 : 1)
        input = orders.first.first.type
        raise Error.new('42883', 'type has no ordering operator') if %w[json jsonpath].include?(input)
        if name == 'percentile_cont'
          raise Error.new('42883', 'percentile_cont requires numeric or interval input') unless NUMERIC.include?(input) || input == 'interval'
          type = input == 'interval' ? 'interval' : 'f64'
        else
          type = input
        end
        type += '[]' if args.first&.type&.end_with?('[]')
      end
      Expression.new(kind: :call, type: type, value: name, args: args,
                     extra: node.merge(aggregate_cache_id: node.object_id, aggregate_order: orders, filter_expr: compile_boolean_value(node[:filter], columns)))
    end

    def aggregate(expression, group)
      if @aggregate_cached_results && expression.extra[:aggregate_cache_id]
        key = [expression.extra[:aggregate_cache_id], group.object_id]
        return @aggregate_cached_results[key] if @aggregate_cached_results.key?(key)
        return @aggregate_cached_results[key] = compute_aggregate(expression, group)
      end
      compute_aggregate(expression, group)
    end

    def compute_aggregate(expression, group)
      kernel = native_compiled_aggregate(expression) unless @taken_aggregate_inputs
      return kernel.call(self, group, @params) if kernel
      return ordered_aggregate(expression, group) if expression.extra[:within_group] && !expression.extra[:host_aggregate]
      state = aggregate_state(expression, group)
      if (expression.extra[:aggregate_order] || []).empty?
        take = aggregate_intake(expression, state.add)
        group.each { |row| take.call(row) }
      else
        ordered_inputs(expression, group).each { |values| state.add.call(values) }
      end
      state.result.call
    end

    # The decimal result cap applies to the finished total alone.
    def sum_fold(total, value, type)
      return Types.binary('+', total, value, type: type) unless value.is_a?(Decimal)
      decimal_aggregate_work(total, value, :+)
      total.accumulate(value)
    end

    def sum_result(expression, total, count)
      return Types.binary('/', total, cast_value(count, expression.type), type: expression.type) if expression.value == 'avg'
      total.is_a?(Decimal) ? total.in_range : total
    end

    # A strict DISTINCT transition never sees NULL, so NULL takes no state.
    def distinct_keeps_null?(expression)
      host = expression.extra[:host_aggregate]
      return !(host.is_a?(TransitionAggregate) && host.step.strict) if host
      expression.value.match?(/\A(?:array_agg|jsonb?_agg)/)
    end

    # The argument values of an ordered aggregate in key order.
    def ordered_inputs(expression, group)
      rows = @taken_aggregate_inputs
      @taken_aggregate_inputs = nil
      unless rows
        rows = []
        take = aggregate_intake(expression, rows.method(:<<))
        group.each { |row| take.call(row) }
      end
      orderings = expression.extra[:aggregate_order]
      ordered = rows.each_with_index.sort do |(left, a), (right, b)|
        comparison = compare_ordered_inputs(left[1], right[1], orderings)
        comparison.zero? ? a <=> b : comparison
      end.map { |(values, _), _| values }
      owner = @query_memory && @query_memory_aggregate_owner
      retained = aggregate_retention(expression) if owner
      ordered.each { |values| query_memory_add(owner, retained.call(values)) } if retained
      ordered
    end

    def compare_ordered_inputs(left, right, orderings)
      orderings.each_with_index do |(_, order), index|
        comparison = order_compare(left[index], right[index], order)
        return comparison unless comparison.zero?
      end
      0
    end

    # What one row of a group contributes to an aggregate: its filter, charges,
    # arguments, ORDER BY keys and DISTINCT test. +sink+ receives the argument
    # values, or [values, keys] for an ordered aggregate.
    # +seen+ holds the values a DISTINCT aggregate has taken.
    def aggregate_intake(expression, sink, charged: true, seen: Set.new)
      extra = expression.extra
      orderings = extra[:aggregate_order] || []
      ordered = !orderings.empty?
      distinct = extra[:distinct]
      filter = extra[:filter_expr]
      name = expression.value
      extra_charge = ROW_OPERANDS.include?(name)
      owner = @query_memory && @query_memory_aggregate_owner
      retained = aggregate_retention(expression) if owner && !ordered
      keeps_null = distinct && distinct_keeps_null?(expression)
      argument_kernel = native_compiled_aggregate_arguments(expression)
      lambda do |row|
        next if filter && evaluate(filter, row) != true
        charge_checked if charged
        values = argument_kernel ? argument_kernel.call(self, row, @params) : expression.args.map { |arg| arg.kind == :star ? 1 : evaluate(arg, row) }
        charge_checked if extra_charge
        if ordered
          keys = extra[:direct_args] ? values : orderings.map { |compiled, _| evaluate(compiled, row) }
          charge_sort_keys(keys)
        end
        # Several arguments are one row value to DISTINCT and to the ORDER BY buffer.
        argument = values.length > 1 ? values : values.first
        if distinct
          next if argument.nil? && !keeps_null
          charge_hash_key(argument) unless argument.nil?
        end
        if distinct
          next unless seen.add?(grouping_key(values))
          query_memory_add(owner, MemorySchedule::ENTRY + LogicalMemory.value_bytes(argument)) if owner
          charge_state_entry
        end
        if owner
          if ordered
            # A collated key is retained as its sort-key bytea (memory.md §6.3).
            measured = keys.map do |key|
              label = CollationRules.label(key)
              !key.nil? && label&.table ? Bytea.new(collated_key_bytes(label.table, key)) : key
            end
            query_memory_add_row(owner, measured + [argument])
          end
        end
        sink.call(ordered ? [values, keys] : values)
        query_memory_add(owner, retained.call(values)) if retained
      end
    end

    # The bytes an aggregate that keeps its inputs holds for one row (memory.md
    # §6.3), or nil. An ordered aggregate pays it when it folds in key order.
    def aggregate_retention(expression)
      name = expression.value
      transition = expression.extra[:host_aggregate]
      transition = nil unless transition.is_a?(TransitionAggregate)
      return unless transition&.retains || name.match?(/\A(?:array_agg|string_agg|jsonb?_agg|jsonb?_object_agg)/)
      types = expression.args.map(&:type)
      lambda do |values|
        next 0 if transition&.step&.strict && values.any?(&:nil?)
        next 0 if name == 'string_agg' && values.first.nil? || name.end_with?('_strict') && values.last.nil?
        query_memory_key_bytes(values, types)
      end
    end

    def within_group_intake(expression, sink)
      orders = expression.extra[:aggregate_order]
      lambda do |row|
        next if expression.extra[:filter_expr] && evaluate(expression.extra[:filter_expr], row) != true
        charge_checked
        values = orders.map { |compiled, _| evaluate(compiled, row) }
        if HYPOTHETICAL.include?(expression.value)
          charge_sort_keys(values)
        elsif !(expression.value == 'percentile_cont' && !values.first.is_a?(IntervalValue))
          charge_sort_key(values.first)
        end
        if @query_memory && @query_memory_aggregate_owner
          bytes = HYPOTHETICAL.include?(expression.value) ? query_memory_row_bytes(values) : values.first.nil? ? 0 : LogicalMemory.value_bytes(values.first, orders.first.first.type)
          query_memory_add(@query_memory_aggregate_owner, bytes)
          query_memory_add(@query_memory_aggregate_owner, query_memory_collation_bytes(values, @query_memory_aggregate_owner))
        end
        sink.call(values)
      end
    end

    def ordered_aggregate(expression, group)
      orders = expression.extra[:aggregate_order]
      rows = @taken_aggregate_inputs
      @taken_aggregate_inputs = nil
      unless rows
        rows = []
        take = within_group_intake(expression, rows.method(:<<))
        group.each { |row| take.call(row) }
      end
      rows.sort! { |left, right| compare_ordered_inputs(left, right, orders) }
      name = expression.value
      direct = direct_arguments(expression, expression.args, group)
      if HYPOTHETICAL.include?(name)
        before = []
        equal = 0
        rows.each do |row|
          comparison = 0
          orders.each_with_index do |(_, order), index|
            comparison = order_compare(row[index], direct[index], order)
            break unless comparison.zero?
          end
          before << row if comparison.negative?
          equal += 1 if comparison.zero?
        end
        return case name
               when 'rank' then before.length + 1
               when 'dense_rank' then before.uniq.length + 1
               when 'percent_rank' then rows.empty? ? 0.0 : before.length.to_f / rows.length
               when 'cume_dist' then (before.length + equal + 1).to_f / (rows.length + 1)
               end
      end
      values = rows.map(&:first).compact
      if name == 'mode'
        return nil if values.empty?
        counts = {}
        values.each { |value| counts[value] = (counts[value] || 0) + 1 }
        return counts.max_by { |_, count| count }.first
      end
      fraction = direct.first
      if fraction.is_a?(Array)
        return nil if values.empty?
        items = fraction.map { |value| aggregate_percentile(name, value, values) }
        return ArrayValue.new(items, element_type: expression.type.delete_suffix('[]'), dimensions: fraction.respond_to?(:dimensions) ? fraction.dimensions : nil, lower_bounds: fraction.respond_to?(:lower_bounds) ? fraction.lower_bounds : nil)
      end
      aggregate_percentile(name, fraction, values)
    end

    # Direct arguments read the grouped row, where a plan provides one.
    def direct_arguments(expression, arguments, group)
      grouped = expression.extra[:native_group_arguments] if @native_group_row
      return grouped.map { |argument| direct_argument(argument, @native_group_row) } if grouped
      arguments.map { |argument| direct_argument(argument, group.first || [], group) }
    end

    # An ordered-set aggregate's direct argument is evaluated once per group
    # without charge; a subquery inside it still adds its own cost.
    def direct_argument(expression, row, group = nil)
      return evaluate(expression, row, group) if expression_nodes(expression).any? { |node| node.extra.is_a?(Hash) && (node.extra[:native_subplan] || node.extra[:scope] || node.extra[:query]) || node.kind == :initplan }

      unmetered_storage_scope { evaluate(expression, row, group) }
    end

    def aggregate_percentile(name, fraction, values)
      return nil if fraction.nil?
      fraction = fraction.to_f
      raise Error.new('22003', 'percentile fraction must be between zero and one') if fraction.nan? || fraction < 0 || fraction > 1
      return nil if values.empty?
      return values[[(fraction * values.length).ceil - 1, 0].max] if name == 'percentile_disc'
      position = fraction * (values.length - 1)
      low, high = values[position.floor], values[position.ceil]
      return low if low.is_a?(IntervalValue) && position.floor == position.ceil
      if low.is_a?(IntervalValue)
        difference = high - low
        fraction = position - position.floor
        months = difference.months * fraction
        whole_months = months.to_i
        days = difference.days * fraction + (months - whole_months) * 30
        whole_days = days.to_i
        micros = (difference.micros * fraction + (days - whole_days) * TimestampValue::DAY).round(half: :even)
        return low + IntervalValue.new(whole_months, whole_days, micros)
      end
      low, high = low.to_f, high.to_f
      return low if position.floor == position.ceil
      low + (position - position.floor) * (high - low)
    end

    def aggregate_decimal_sqrt(value, scale)
      power = 2 * scale - value.scale
      numerator = value.coefficient
      denominator = 1
      if power >= 0 then numerator *= 10**power else denominator = 10**-power end
      root = Integer.sqrt(numerator / denominator)
      root += 1 if 4 * numerator >= (2 * root + 1)**2 * denominator
      Decimal.new(root, scale)
    end

    def decimal_aggregate_work(left, right, operation)
      left_digits = left.zero? ? 0 : left.coefficient.abs.to_s.length
      right_digits = right.zero? ? 0 : right.coefficient.abs.to_s.length
      if operation == :+
        scale = [left.scale, right.scale].max
        left_digits += scale - left.scale
        right_digits += scale - right.scale
      end
      a = [1, (left_digits + 3) / 4].max
      b = [1, (right_digits + 3) / 4].max
      work = operation == :* ? a * b : [a, b].max
      charge_checked(work - 1) if work > 1
    end

    def expression_name(node)
      return expression_name(node[:expr]) if node[:kind] == :subscript
      return 'grouping' if node[:kind] == :call && node[:name] == 'grouping'
      super
    end
  end

  Engine.prepend(AggregateExecution)

  # Resolve f(*) as a zero-argument call before the function-specific
  # resolvers inspect modifiers or compile arguments (aggregates.md §5).
  module StarArguments
    def compile(node, columns)
      return super unless node.is_a?(Hash) && node[:kind] == :call && node[:args]&.first&.dig(:kind) == :star
      name = node[:name]
      if node[:within_group] || WindowExecution::WINDOW_ARITIES.key?(name)
        result = super(node.merge(args: []), columns)
        # Spill and window execution match repeated compilations by the
        # original call's identity, independent of argument normalization.
        key = node[:within_group] ? :aggregate_cache_id : :window_id
        result.extra = result.extra.merge(key => node.object_id)
        return result
      end
      validate_star_argument(name)
      super
    end

    def source_relation(source)
      if source[:kind] == :function && (call = source[:expr]) && call[:args]&.first&.dig(:kind) == :star
        validate_star_argument(call[:name])
        raise Error.new('42803', 'aggregate in FROM')
      end
      super
    end

    def validate_star_argument(name)
      if window_candidates({ name: name, args: [] })&.last&.any? { |sig| sig.args.empty? }
        raise Error.new('42809', "window function #{name} requires OVER")
      end
      if (arity = WindowExecution::WINDOW_ARITIES[name]) && arity.cover?(0)
        raise Error.new('42809', "window function #{name} requires OVER")
      end
      return if name == 'count' || host_registry.aggregates.fetch(name, []).any? { |agg| agg.args.empty? }
      signatures = FunctionCatalog::SIGNATURES.fetch(name, [])
      zero = signatures.any? { |args, _, _, _, defaults| args.length == defaults } ||
             name.match?(/\Ajsonb?_build_(array|object)\z/) ||
             host_functions_named(name).any? { |fn| fn.args.empty? }
      raise Error.new('42809', "#{name}(*) requires an aggregate function") if zero
      raise Error.new('42883', "function #{name}() does not exist")
    end
  end
end
