# frozen_string_literal: true

module JedNative
  module AggregateCatalog
    EXTRA_AGGREGATES = %w[mode percentile_cont percentile_disc rank dense_rank percent_rank cume_dist json_object_agg jsonb_object_agg json_object_agg_strict jsonb_object_agg_strict json_object_agg_unique jsonb_object_agg_unique json_object_agg_unique_strict jsonb_object_agg_unique_strict].to_h { |name| [name, true] }.freeze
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

    def evaluate_grouping(_expression, _row, _group = nil) = raise(Error.new('42803', 'GROUPING requires a grouped query'))

    def resolve_group_nodes(statement, columns)
      aliases = (statement[:columns] || []).group_by { |item| item[:alias] }.transform_values { |items| items.map { |item| item[:expr] } }
      resolve = lambda do |node|
        if node[:kind] == :literal && node[:value].is_a?(Integer)
          index = node[:value] - 1
          raise Error.new('42P10', 'GROUP BY position out of range') unless index.between?(0, statement[:columns].length - 1)
          statement[:columns][index][:expr]
        elsif node[:kind] == :column && !node[:table] && columns.none? { |column| column[:name] == node[:name] } && aliases[node[:name]]
          named = aliases[node[:name]]
          unless named.length == 1 || same_outputs?(named) { |expr| compile(expr, columns) }
            raise Error.new('42702', "GROUP BY \"#{node[:name]}\" is ambiguous")
          end
          named.first
        elsif %i[rollup cube grouping_sets].include?(node[:kind])
          node.merge(sets: node[:sets].map { |set| set.is_a?(Hash) ? resolve.call(set) : set.map { |item| resolve.call(item) } })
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

    # Whether two references name one column, however either is written.
    def same_column?(left, right, columns)
      return false unless left[:kind] == :column && right[:kind] == :column
      left, right = compile(left, columns), compile(right, columns)
      left.kind == right.kind && left.value == right.value && %i[column outer].include?(left.kind)
    end

    # A sort key may add a COLLATE to an item written without one (grammar.md §11).
    def distinct_key_match?(item, key, columns)
      return true if DeepStack.same?(item, key) || same_column?(item, key, columns)
      return false unless key[:kind] == :collate
      return distinct_key_match?(item, key[:expr], columns) unless item[:kind] == :collate
      item[:name] == key[:name] && distinct_key_match?(item[:expr], key[:expr], columns)
    end

    # Why an aggregate call may not stand here. An ordered-set one without its WITHIN GROUP is no
    # call of an aggregate, wherever it stands.
    def misplaced_aggregate(value, message)
      pending = [value]
      while (node = pending.shift)
        next pending.unshift(*node) if node.is_a?(Array)
        next if !node.is_a?(Hash) || %i[subquery exists array_query].include?(node[:kind])
        break if node[:kind] == :call && Functions.aggregate_call?(node) && !node[:over]
        # An IN or a quantified comparison holds its subquery beside its operand.
        pending.unshift(*node.except(:query).values)
      end
      return Error.new('42803', message) if !node || node[:within_group]
      name = node[:name]
      place = { position: SourcePosition.of(node), hint: ErrorPositions::FUNCTION_HINT }
      return Error.new('42883', "function #{name} does not exist without WITHIN GROUP", **place) if ORDERED.include?(name)
      return Error.new('42803', message) unless HYPOTHETICAL.include?(name)
      Error.new('42809', "#{(node[:args] || []).empty? ? "window function #{name} requires OVER" : "WITHIN GROUP is required for ordered-set aggregate #{name}"}", position: place[:position])
    end

    # Raises for an aggregate call or a GROUPING where none may stand.
    def refuse_aggregate(value, columns, message)
      return unless local_aggregate?(value) || grouping_call?(value)
      resolve_before(value, columns) { |node| aggregate_or_grouping?(node) && !node[:over] }
      raise misplaced_aggregate(value, message)
    end

    # The same for a window call, whose own clauses come first.
    def refuse_window(value, columns, message)
      return if window_nodes(value).empty?
      resolve_before(value, columns) { |node| node[:over] && refuse_window_clauses(node).nil? }
      raise Error.new('42P20', message)
    end

    # An expression resolves from left to right, so what is wrong before the first call that the block
    # picks is reported before that call. Returns whether there is one.
    def resolve_before(value, columns, &misplaced)
      return value.any? { |child| resolve_before(child, columns, &misplaced) } if value.is_a?(Array)
      return false unless value.is_a?(Hash)

      kind = value[:kind]
      # An IN or a quantified comparison holds its subquery beside its operand.
      children = value.except(:query).values.select { |child| child.is_a?(Hash) || child.is_a?(Array) }
      if kind == :call
        return true if yield(value)

        compile(value, columns) unless known_function_name?(value[:name])
      end
      return true if !%i[subquery exists array_query].include?(kind) && children.any? { |child| resolve_before(child, columns, &misplaced) }

      compile(value, columns) if kind && !%i[default star].include?(kind)
      false
    end

    def aliased_outputs(projections) = projections.to_h { |item| [item[:alias] || expression_name(item[:expr]), item[:expr]] }

    # The output that a bare name in ORDER BY or DISTINCT ON stands for.
    def named_output(key, aliases)
      key[:kind] == :column && !key[:table] && aliases[key[:name]] || key
    end

    # The sort keys of SELECT DISTINCT are among its outputs.
    def require_distinct_keys(statement, columns)
      return if !statement[:distinct] || statement[:distinct_on]

      projections = expand_stars(statement[:columns] || [], columns)
      aliases = aliased_outputs(projections)
      (statement[:order_by] || []).each do |order|
        key = named_output(order[:expr], aliases)
        next if key[:kind] == :literal && key[:value].is_a?(Integer)
        next if projections.any? { |item| distinct_key_match?(item[:expr], key, columns) }

        raise Error.new('42P10', 'for SELECT DISTINCT, ORDER BY expressions must appear in select list')
      end
    end

    # Raises for an aggregate or a window call in a clause that reads the rows before they are grouped.
    def refuse_calls(value, columns)
      refuse_aggregate(value, columns, 'aggregates are not allowed in this clause')
      refuse_window(value, columns, 'window functions are not allowed in this clause')
    end

    # Holds a query to the grouping rules.
    def validate_aggregate_scope(statement, columns, grouped)
      refuse_calls(statement[:where], columns)
      projections = expand_stars(statement[:columns] || [], columns)
      unless grouped
        # An aggregate among the others would have made it one.
        outputs = [projections.map { |item| item[:expr] }, statement[:distinct_on], statement[:order_by]]
        return refuse_aggregate(outputs, columns, 'an aggregate in ORDER BY and GROUPING require a grouped query')
      end
      nodes = resolve_group_nodes(statement, columns)
      keys = expand_grouping_sets(nodes).flatten(1).uniq
      keys.each do |key|
        refuse_calls(key, columns)
      end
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
          next if keys.include?(value)
          if value[:query]
            metadata = query_metadata(value[:query], outer_columns(columns))
            metadata[:external_columns].each do |column|
              slot = columns.index { |candidate| candidate[:table] == column[:table] && candidate[:name] == column[:name] }
              raise Error.new('42803', 'subquery uses an ungrouped outer column') unless slot.nil? || allowed.include?(slot)
            end
          end
          if value[:kind] == :call && value[:name] == 'grouping'
            # An argument is a grouping column, however it is qualified. An expression key has no name here (aggregates.md §15).
            grouped_columns = value[:args].map do |arg|
              expression = compile(arg, columns)
              next if arg[:kind] != :column
              next true if keys.include?(arg)
              next allowed.include?(expression.value) if expression.kind == :column

              # A virtual column is the expression it stands for, which no primary key implies.
              key = aggregate_expression_key(expression)
              keys.any? { |other| other[:kind] == :column && !other[:implied] && aggregate_expression_key(compile(other, columns)) == key }
            end
            raise Error.new('42803', 'GROUPING arguments must be grouping expressions') unless grouped_columns.all?
            next
          end
          if value[:kind] == :call && Functions.aggregate_call?(value) && !value[:over]
            value[:args].each { |arg| validator.call(arg) } if value[:within_group]
            next
          end
          if value[:kind] == :column
            expression = compile(value, columns)
            # A virtual column of an outer row is its expression over that row.
            next if expression.kind == :outer || expression_nodes(expression).none? { |node| node.kind == :column }
            slots = expression.kind == :row ? expression.args.reject { |field| field.kind == :outer }.map(&:value) : [expression.value]
            raise Error.new('42803', "column #{value[:name]} must appear in GROUP BY") unless slots.all? { |slot| allowed.include?(slot) }
          end
          compile(value, columns) if value[:kind] == :call && !known_function_name?(value[:name])
          value.each { |key, child| validator.call(child) unless %i[query with].include?(key) }
        end
      end
      validator.call([projections.map { |item| item[:expr] }, statement[:having]])
      validator.call(statement[:windows])
      aliases = aliased_outputs(projections)
      (statement[:order_by] || []).each do |order|
        validator.call(named_output(order[:expr], aliases))
      end
      (statement[:distinct_on] || []).each do |key|
        validator.call(named_output(key, aliases))
      end
    end

    # What a grouped SELECT computes, resolved once. +signatures+ and +key_slots+
    # find a grouping expression by its resolved form and by its syntax node.
    AggregatePlan = Struct.new(:sets, :keys, :compiled, :signatures, :key_slots, :having, :aggregates, :contexts, :rows_owner,
                               :synthetic_rows, :columnar)

    EMPTY_GROUP_KEYS = ->(_, _) { [] }

    def expand_grouping_sets(nodes)
      result = [[]]
      nodes.each do |node|
        choices = case node[:kind]
                  when :grouping_sets then node[:sets].flat_map { |set| set.is_a?(Hash) ? expand_grouping_sets([set]) : [set] }
                  when :rollup then node[:sets].length.downto(0).map { |count| node[:sets].first(count).flatten }
                  when :cube
                    raise Error.new('54001', 'too many grouping sets') if node[:sets].length > 12
                    (1 << node[:sets].length).times.map do |mask|
                      node[:sets].each_with_index.flat_map { |set, index| mask[index].zero? ? [] : set }
                    end
                  else [[node]]
                  end
        raise Error.new('54001', 'too many grouping sets') if result.length * choices.length > 4096
        result = result.flat_map { |prefix| choices.map { |suffix| prefix + suffix } }
      end
      result
    end

    # Whether output columns of one name are one expression written again (grammar.md §10). A cast that
    # resolves to its operand is still another expression.
    def same_outputs?(nodes)
      return false if nodes.map { |node| written_casts(node) }.uniq.length > 1
      nodes.map { |node| aggregate_expression_key(yield(node)) }.uniq.length == 1
    end

    def written_casts(node)
      count = 0
      visit_view_nodes(node) { |child| count += 1 if child[:kind] == :cast }
      count
    end

    # A rank without WITHIN GROUP is a window function.
    def groups_rows?(call)
      Functions.aggregate_call?(call) && !call[:over] && (call[:within_group] || !HYPOTHETICAL.include?(call[:name]))
    end

    def local_aggregate?(value)
      return value.any? { |child| local_aggregate?(child) } if value.is_a?(Array)
      return false unless value.is_a?(Hash)
      return false if %i[subquery exists array_query].include?(value[:kind])
      return true if value[:kind] == :call && groups_rows?(value)
      value.any? { |key, child| key != :query && local_aggregate?(child) }
    end

    # Whether a call stands only in a query that groups its rows.
    def aggregate_or_grouping?(call) = Functions.aggregate_call?(call) || call[:name] == 'grouping'

    def grouping_call?(value)
      pending = [value]
      while (node = pending.pop)
        if node.is_a?(Array)
          node.each { |child| pending << child if child.is_a?(Hash) || child.is_a?(Array) }
        elsif node.is_a?(Hash) && !%i[subquery exists array_query].include?(node[:kind])
          return true if node[:kind] == :call && node[:name] == 'grouping'
          node.each { |key, child| pending << child if key != :query && (child.is_a?(Hash) || child.is_a?(Array)) }
        end
      end
      false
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
      if node[:filter] && is_aggregate
        refuse_aggregate(node[:filter], columns, 'aggregate FILTER cannot contain aggregate functions')
        refuse_window(node[:filter], columns, 'aggregate FILTER cannot contain window functions')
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
      if args.length == 1 && OVERLOADED_UNARY.include?(name) &&
         (args.first[:kind] == :param || args.first[:kind] == :literal && args.first[:value].nil?)
        raise Error.new('42725', "function #{name}(unknown) is not unique")
      end
      raise Error.new('42809', 'count must be called with *') if args.empty? && name == 'count'
      wanted = PAIRS.include?(name) || name == 'string_agg' || name.include?('object_agg') ? 2 : 1
      unless args.length == wanted
        args.each { |arg| compile(arg, columns) unless arg[:kind] == :star }
        raise Error.new('42883', "incorrect arguments for #{name}")
      end
      if args.any? { |arg| arg[:kind] == :star } && name != 'count'
        raise Error.new('42883', "#{name} does not accept *")
      end
      refuse_aggregate(args, columns, 'aggregate function calls cannot be nested') unless node[:over]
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
        types.each_index do |i|
          next unless types[1 - i] == 'bytea' && expression.args[i].value.is_a?(String) && expression.args[i].extra.is_a?(Hash) && expression.args[i].extra[:untyped]
          expression.args[i].type = 'bytea'
          expression.args[i].value = cast_value(expression.args[i].value, 'bytea')
          types[i] = 'bytea'
        end
        unless types.all? { |type| %w[text varchar char unknown null].include?(type) } || types.all? { |type| %w[bytea unknown null].include?(type) }
          raise Error.new('42883', 'string_agg arguments must both be text or bytea')
        end
        expression.type = types.include?('bytea') ? 'bytea' : 'text'
      elsif %w[min max].include?(name)
        require_ordering(types.first, expression.args.first.instance_variable_get(:@record_fields), hint: ErrorPositions::FUNCTION_HINT)
      end
      expression.args.each { |arg| require_equality(arg.type, arg.instance_variable_get(:@record_fields)) } if node[:distinct]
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
          raise Error.new('42803', 'aggregate ORDER BY cannot contain window functions') unless window_nodes(order[:expr]).empty?
          refuse_aggregate(order[:expr], columns, 'aggregate ORDER BY cannot contain aggregates')
        end
        expression.extra = expression.extra.merge(aggregate_order: node[:order_by].map do |order|
          compiled = compile(order[:expr], columns)
          require_ordering(compiled.type, compiled.instance_variable_get(:@record_fields), position: expression_location(order[:expr], columns))
          [compiled, order]
        end)
        if node[:distinct] && node[:order_by].any? { |order| !args.include?(order[:expr]) }
          raise Error.new('42P10', 'DISTINCT aggregate ORDER BY expressions must be arguments')
        end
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
      raise Error.new('42803', 'aggregate function calls cannot contain window function calls') unless window_nodes(node[:args]).empty?
      refuse_aggregate(node[:args], columns, 'aggregate function calls cannot be nested')
      args = (node[:args] || []).map { |arg| compile(arg, columns) }
      keys = node[:within_group].map { |order| order[:expr] }
      refuse_aggregate(keys, columns, 'ordered-set ordering key cannot contain aggregates')
      refuse_window(keys, columns, 'ordered-set ordering key cannot contain window functions')
      orders = node[:within_group].map { |order| [compile(order[:expr], columns), order] }
      if HYPOTHETICAL.include?(name)
        raise Error.new('42883', 'hypothetical row and ordering keys must have equal widths') unless args.length == orders.length
        args = args.zip(node[:args], orders).map do |arg, written, (key, _)|
          # A bare string literal takes an adopting key's type (host-types.md §5.3 step 1).
          if arg.kind == :literal && arg.extra.is_a?(Hash) && arg.extra[:untyped] && arg.value.is_a?(String) && literal_adopting?(key.type)
            arg.value = cast_value(arg.value, key.type, source_type: 'text')
            arg.type = key.type
          end
          # Each pair is also a common-type site: a bare literal reads as the key's type.
          adapt_site_literals([arg, key])
          if numeric_literal_node?(written) && %w[f32 f64].include?(key.type)
            arg = fold_constants(compile({ kind: :cast, expr: written, type: key.type }, columns))
          end
          raise Error.new('42883', "function #{name} does not exist", hint: ErrorPositions::FUNCTION_HINT) unless hypothetical_pair?(arg.type, key.type)
          arg
        end
        type = %w[rank dense_rank].include?(name) ? 'i64' : 'f64'
      else
        raise Error.new('42883', 'ordered-set aggregate requires one ordering key') unless orders.length == 1
        raise Error.new('42883', 'incorrect ordered-set direct argument count') unless args.length == (name == 'mode' ? 0 : 1)
        refuse_aggregate(node[:args], columns, 'aggregate function calls cannot be nested')
        # The fraction is a number or an array of them; an untyped NULL is one too (aggregates.md §17).
        fraction = args.first&.type.to_s.delete_suffix('[]')
        unless args.empty? || NUMERIC.include?(fraction) || %w[unknown null].include?(args.first.type)
          raise Error.new('42883', "#{name} requires a numeric fraction")
        end
        input = orders.first.first.type
        require_ordering(input)
        if name == 'percentile_cont'
          raise Error.new('42883', 'percentile_cont requires numeric or interval input') unless NUMERIC.include?(input) || input == 'interval'
          type = input == 'interval' ? 'interval' : 'f64'
        else
          type = input == 'null' ? 'unknown' : input
        end
        type += '[]' if args.first&.type&.end_with?('[]')
      end
      Expression.new(kind: :call, type: type, value: name, args: args,
                     extra: node.merge(aggregate_cache_id: node.object_id, aggregate_order: orders, filter_expr: compile_boolean_value(node[:filter], columns)))
    end

    # A hypothetical row's value is compared with keys of its own family (aggregates.md §19).
    def hypothetical_pair?(argument, key)
      return true if %w[unknown null].include?(argument)
      argument, key = [argument, key].map { |type| Types.base(type) }
      return false if [argument, key].any? { |type| type == 'record' || type.end_with?('[]') || Types::RANGES.key?(type) || @enums.key?(type) || composite_type?(type) }
      argument == key || [argument, key].all? { |type| Types::INTEGER_BITS.key?(type) } || [argument, key].all? { |type| %w[f32 f64].include?(type) }
    end

    def aggregate(expression, group)
      compute_aggregate(expression, group)
    end

    def compute_aggregate(expression, group)
      kernel = native_compiled_aggregate(expression) unless @underway.taken_aggregate_inputs
      return kernel.call(self, group, @params) if kernel
      return ordered_aggregate(expression, group) if expression.extra[:within_group] && !expression.extra[:host_aggregate]
      state = aggregate_state(expression, group)
      if (expression.extra[:aggregate_order] || []).empty?
        take = aggregate_intake(expression, state.add)
        group.each { |row| take.call(row) }
      else
        ordered_inputs(expression, group) { |values| state.add.call(values) }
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
      return total / Decimal.new(count, 0, check: false) if expression.value == 'avg' && total.is_a?(Decimal)
      return Types.binary('/', total, cast_value(count, expression.type), type: expression.type) if expression.value == 'avg'
      total.is_a?(Decimal) ? total.in_range : total
    end

    # A strict DISTINCT transition never sees NULL, so NULL takes no state.
    def distinct_keeps_null?(expression)
      host = expression.extra[:host_aggregate]
      return !host.step.strict if host
      expression.value.match?(/\A(?:array_agg|jsonb?_agg)/)
    end

    # Yields the argument values of an ordered aggregate in key order.
    def ordered_inputs(expression, group)
      rows = @underway.taken_aggregate_inputs
      @underway.taken_aggregate_inputs = nil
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
      ordered.each do |values|
        yield values
        query_memory_add(owner, retained.call(values)) if retained
      end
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
    def row_operand?(expression)
      return true if ROW_OPERANDS.include?(expression.value)

      host = expression.extra[:host_aggregate]
      !!host && expression.args.length > 1
    end

    # With a `tally` the caller also pays for the rows that a FILTER takes, which it counts.
    def aggregate_intake(expression, sink, charged: true, tally: nil, seen: Set.new)
      extra = expression.extra
      orderings = extra[:aggregate_order] || []
      ordered = !orderings.empty?
      labels = expression_labels(orderings.map(&:first))
      distinct = extra[:distinct]
      filter = extra[:filter_expr]
      name = expression.value
      extra_charge = row_operand?(expression)
      owner = @query_memory && @query_memory_aggregate_owner
      retained = aggregate_retention(expression) if owner && !ordered
      keeps_null = distinct && distinct_keeps_null?(expression)
      argument_kernel = native_compiled_aggregate_arguments(expression)
      # A plain count needs only whether its argument is present.
      counted = expression.args[0] if name == 'count' && !distinct && !ordered && expression.args.length == 1 && expression.args[0].kind == :column
      lambda do |row|
        if filter
          next unless evaluate(filter, row) == true
          # A lane settles what every row owes, which this row is not known to.
          tally ? tally.taken += 1 : debit(CostSchedule::AGGREGATE_ACCUMULATE) unless charged
        end
        charge_checked if charged
        charge_checked if extra_charge
        values = argument_kernel ? argument_kernel.call(self, row, @params) : counted ? [stored_null?(counted, row) ? nil : true] : expression.args.map { |arg| arg.kind == :star ? 1 : evaluate(arg, row) }
        if ordered
          keys = orderings.map { |compiled, _| evaluate(compiled, row) }
          charge_sort_keys(keys, labels)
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
            measured = keys.each_with_index.map do |key, index|
              table = collation_table(key, labels[index])
              table ? Bytea.new(collated_key_bytes(table, key)) : key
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
      labels = expression_labels(orders.map(&:first))
      lambda do |row|
        next if expression.extra[:filter_expr] && evaluate(expression.extra[:filter_expr], row) != true
        charge_checked
        values = orders.map { |compiled, _| evaluate(compiled, row) }
        if HYPOTHETICAL.include?(expression.value)
          charge_sort_keys(values, labels)
        elsif !(expression.value == 'percentile_cont' && !values.first.is_a?(IntervalValue))
          charge_sort_key(values.first, labels.first)
        end
        if @query_memory && @query_memory_aggregate_owner
          bytes = HYPOTHETICAL.include?(expression.value) ? query_memory_row_bytes(values) : values.first.nil? ? 0 : LogicalMemory.value_bytes(values.first, orders.first.first.type)
          query_memory_add(@query_memory_aggregate_owner, bytes)
        end
        sink.call(values)
      end
    end

    def ordered_aggregate(expression, group)
      orders = expression.extra[:aggregate_order]
      rows = @underway.taken_aggregate_inputs
      @underway.taken_aggregate_inputs = nil
      unless rows
        rows = []
        take = within_group_intake(expression, rows.method(:<<))
        group.each { |row| take.call(row) }
      end
      name = expression.value
      if @query_memory && !HYPOTHETICAL.include?(name)
        # A collated key is decorated while its values sort (memory.md §6.8).
        decorations, labels = query_memory_owner, expression_labels(orders.map(&:first))
        rows.each { |row| query_memory_add(decorations, query_memory_collation_bytes(row, labels)) }
        query_memory_release(decorations)
      end
      rows.sort! { |left, right| compare_ordered_inputs(left, right, orders) }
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
               when 'dense_rank' then before.uniq { |row| grouping_key(row) }.length + 1
               when 'percent_rank' then rows.empty? ? 0.0 : before.length.to_f / rows.length
               when 'cume_dist' then (before.length + equal + 1).to_f / (rows.length + 1)
               end
      end
      values = rows.map(&:first).compact
      if name == 'mode'
        return nil if values.empty?
        counts = {}
        values.each { |value| (counts[grouping_key([value])] ||= [value, 0])[1] += 1 }
        return counts.each_value.max_by(&:last).first
      end
      fraction = direct.first
      if fraction.is_a?(Array)
        items = fraction.map { |value| aggregate_percentile(name, value, values) }
        return nil if values.empty?
        return ArrayValue.new(items, element_type: expression.type.delete_suffix('[]'), dimensions: fraction.respond_to?(:dimensions) ? fraction.dimensions : nil, lower_bounds: fraction.respond_to?(:lower_bounds) ? fraction.lower_bounds : nil)
      end
      aggregate_percentile(name, fraction, values)
    end

    # Direct arguments read the grouped row, where a plan provides one.
    def direct_arguments(expression, arguments, group)
      grouped = expression.extra[:native_group_arguments] if @underway.group_row
      return grouped.map { |argument| direct_argument(argument, @underway.group_row) } if grouped
      arguments.map { |argument| direct_argument(argument, group.first || [], group) }
    end

    # An ordered-set aggregate's direct argument is evaluated once per group
    # without charge; a subquery inside it still adds its own cost.
    def direct_argument(expression, row, group = nil)
      enclosing, @underway.direct_argument_meter = @underway.direct_argument_meter, meter_reading
      @max_cost = @lifetime_max_cost = 0
      evaluate(expression, row, group)
    ensure
      restore_meter(@underway.direct_argument_meter)
      @underway.direct_argument_meter = enclosing
    end

    # Runs a subquery's body on the statement's meter, also inside a direct argument.
    def metered_body
      return yield unless @underway.direct_argument_meter
      suspended, metered = meter_reading, @underway.direct_argument_meter
      begin
        @underway.direct_argument_meter = nil
        restore_meter(metered)
        yield
      ensure
        @underway.direct_argument_meter = meter_reading
        restore_meter(suspended)
      end
    end

    def meter_reading = [@cost, @session_cost.total, @max_cost, @lifetime_max_cost]

    def restore_meter(reading)
      @cost, @session_cost.total, @max_cost, @lifetime_max_cost = reading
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
  # The clauses only an aggregate or a window function takes (aggregates.md §5),
  # refused before any resolver of the function's own sees the call.
  module CallClauses
    def compile(node, columns)
      refuse_call_clauses(node, columns) if node.is_a?(Hash) && node[:kind] == :call && node[:name] != 'grouping'
      super
    end

    private

    def refuse_call_clauses(node, columns)
      # f(*) is looked up first, as a call without arguments.
      return if node[:args]&.first&.dig(:kind) == :star && !node[:within_group]
      name = node[:name]
      clause = if node[:distinct] then 'DISTINCT'
               elsif node[:order_by] && !node[:order_by].empty? then 'ORDER BY'
               elsif node[:filter] then 'FILTER'
               end
      return unless clause || node[:over] || node[:within_group]
      window = WindowExecution::WINDOW_ARITIES.key?(name) || window_candidates(node)
      if node[:over] && window
        raise Error.new('0A000', "#{clause} is not implemented for window functions") if clause && !node[:within_group]
        return
      end
      # Without OVER the count of a window function's arguments comes before its clauses.
      return if Functions.aggregate_call?(node) || WindowExecution::WINDOW_ARITIES.key?(name)
      raise Error.new('42809', "#{clause} specified, but #{name} is not an aggregate function") if clause && !node[:within_group]
      return if host_function_name?(name)
      if node[:within_group]
        # Lookup counts the keys after the arguments.
        keys = node[:within_group].map { |order| order[:expr] }
        compile(node.except(:within_group, :filter, :over).merge(args: node[:args] + keys), columns)
        raise Error.new('42809', "WITHIN GROUP specified, but #{name} is not an aggregate function")
      end
      compile(node.except(:over), columns)
      raise Error.new('42809', "OVER specified, but #{name} is not a window function nor an aggregate function")
    end
  end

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
