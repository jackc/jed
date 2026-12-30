# frozen_string_literal: true

module JedNative
  # Inventory and execution share one selected access descriptor. Estimates use
  # resident catalog/skeleton facts and resolved expressions, never leaf values.
  module AccessPlanning
    ACCESS_RANK = { primary: 0, secondary: 1, gist: 2, gin: 3,
                    primary_interval: 4, secondary_interval: 5, full: 6 }.freeze

    def select(statement)
      previous = [@native_scan_statement, @native_stream_scan, @native_reverse_scan]
      @native_scan_statement = statement
      @native_stream_scan, @native_reverse_scan = false, false
      super
    ensure
      @native_scan_statement, @native_stream_scan, @native_reverse_scan = previous
    end

    def update(statement)
      previous = @native_scan_statement
      @native_scan_statement = statement
      super
    ensure
      @native_scan_statement = previous
    end

    def delete(statement)
      previous = @native_scan_statement
      @native_scan_statement = statement
      super
    ensure
      @native_scan_statement = previous
    end

    def primary_scan(stored, predicate)
      access = scan_access_plan(stored, predicate, @native_scan_statement)
      execute_scan_access(stored, predicate, access)
    end

    def execute_scan_access(stored, predicate, access)
      case access[:kind]
      when :full then nil
      when :primary
        bounds = access[:native_join_bounds]
        bounds ? primary_key_scan(stored, predicate, bounds: bounds) : primary_key_scan(stored, predicate)
      when :secondary
        if (bounds = access[:native_join_bounds])
          secondary_scan(stored, predicate, selected_name: access[:name], allow_full: access[:parts].empty?, bounds: bounds)
        else
          secondary_scan(stored, predicate, selected_name: access[:name], allow_full: access[:parts].empty?)
        end
      when :primary_interval, :secondary_interval then execute_interval_access(stored, predicate, access)
      when :gin, :gist then execute_auxiliary_scan(stored, access)
      end
    end

    def scan_access_plan(stored, predicate, statement = nil)
      candidates = scan_access_candidates(stored, predicate)
      candidates.each { |candidate| estimate_scan_candidate(stored, predicate, candidate, statement) }
      candidates.min_by { |candidate| scan_candidate_rank(candidate) }
    end

    # What a single table's rows are still tested against. An interval set that is the whole WHERE,
    # `id IN (1, 2, 3)` over an integer primary key, needs no recheck (cost.md "Exact primary-key
    # membership").
    def residual_filter(stored, predicate, statement, access = nil)
      return predicate unless predicate && predicate.instance_variable_get(:@native_in_list)
      return predicate unless (members = integer_key_members(predicate))

      access ||= scan_access_plan(stored, predicate, statement)
      return predicate unless access[:kind] == :primary_interval && access[:tuple_members].nil?

      access[:intervals] == members ? nil : predicate
    end

    # How many members an IN list has when each one is an integer key, else nil.
    def integer_key_members(expression)
      count = 0
      pending = [expression]
      while (node = pending.pop)
        if node.kind == :binary && node.value == 'or'
          pending.concat(node.args)
        else
          return nil unless integer_key_member?(node)
          count += 1
        end
      end
      count
    end

    def integer_key_member?(member)
      return false unless member.kind == :binary && member.value == '='

      column, literal = member.args
      column.kind == :column && Types::INTEGER_BITS.key?(column.type) &&
        literal.kind == :literal && literal.value.is_a?(Integer) && !literal.extra&.dig(:subquery_origin)
    end

    # Minimum cost; on an exact tie a provably empty candidate wins, else the
    # §9 inventory order (estimator.md §9.1).
    def scan_candidate_rank(candidate)
      [candidate[:pipeline_cost], candidate[:provably_empty] ? 0 : 1, ACCESS_RANK.fetch(candidate[:kind]), candidate[:name].to_s.b]
    end

    def scan_source_columns(stored, source)
      columns = table_columns(stored, source[:alias] || source[:name])
      return columns unless source[:columns]
      columns.each_with_index.map { |col, i| col.merge(name: source[:columns][i] || col[:name]) }
    end

    def scan_access_candidates(stored, predicate)
      candidates = [{ kind: :full, terms: [] }]
      return candidates unless predicate && stored[:collation_skew].to_a.empty?
      terms = conjunctions(predicate)
      primary = stored[:native_primary_metadata]
      if primary && !primary[:columns].empty?
        keys = primary[:columns].each_with_index.map { |column, i| Expression.new(kind: :column, type: primary[:types][i], value: column) }
        parts = access_key_parts(keys, terms)
        unless parts.empty?
          candidates << { kind: :primary, parts: parts, terms: parts.flat_map { |part| part[:terms] },
                          unique: parts.length == keys.length && parts.all? { |part| part[:point] } }
        end
        if keys.length == 1 && (interval = symbolic_interval_source(predicate, keys.first))
          candidates << interval.merge(kind: :primary_interval, key: keys.first, unique: true)
        end
      end
      (stored[:native_secondary_metadata] || {}).sort_by { |name, _| name.b }.each do |name, metadata|
        next unless partial_predicate_implied?(metadata[:predicate], terms)
        parts = access_key_parts(metadata[:expressions], terms)
        if !parts.empty? || metadata[:predicate]
          candidates << { kind: :secondary, name: name, parts: parts,
                          terms: parts.flat_map { |part| part[:terms] }, partial: metadata[:predicate],
                          unique: !!metadata[:definition][:unique] && parts.length == metadata[:expressions].length && parts.all? { |part| part[:point] } }
        end
        if !metadata[:orders][0][0] && (interval = symbolic_interval_source(predicate, metadata[:expressions].first))
          candidates << interval.merge(kind: :secondary_interval, name: name, key: metadata[:expressions].first,
                                       partial: metadata[:predicate], unique: !!metadata[:definition][:unique] && metadata[:expressions].length == 1)
        end
      end
      auxiliary_scan_bounds(stored, predicate).each do |bound|
        candidates << bound.merge(kind: bound[:kind].to_sym, terms: []) if auxiliary_plan_usable?(stored, bound)
      end
      candidates
    end

    # A candidate's order is a structural fact. No expression is evaluated here.
    def scan_candidate_order(statement, stored, candidate)
      return :blocking unless statement && streaming_select_shape?(statement)
      orders = stream_order_by(statement)
      return :blocking unless orders
      return :none if orders.empty?
      scope = scan_source_columns(stored, statement[:from].first)
      primary_scan_order(orders, stored, scope, expand_stars(statement[:columns], scope)) || :blocking
    end

    # The direction in which a primary-key scan yields +orders+, or nil: a
    # reverse scan must cover the whole key, since ties sort forward (cost.md §3).
    def primary_scan_order(orders, stored, scope, projections = [])
      metadata = stored[:native_primary_metadata]
      return nil if !metadata || metadata[:columns].empty? || !stored[:collation_skew].to_a.empty?
      reverse = orders.first[:direction] == :desc
      return nil if reverse && orders.length < metadata[:columns].length
      orders.each_with_index do |order, i|
        node = order[:expr]
        if node[:kind] == :literal && node[:value].is_a?(Integer)
          node = projections[node[:value] - 1]&.dig(:expr)
        elsif node[:kind] == :column && !node[:table]
          projection = projections.find { |entry| (entry[:alias] || expression_name(entry[:expr])) == node[:name] }
          node = projection[:expr] if projection
        end
        return nil unless node && metadata_expression?(node)
        expression = compile(node, scope)
        return nil unless expression.kind == :column
        next if i >= metadata[:columns].length
        return nil unless expression.value == metadata[:columns][i] && (order[:direction] == :desc) == reverse
      end
      reverse ? :reverse : :forward
    end

    # One fully fixed index key holds its entries in primary-key order.
    def fixed_index_key?(stored, access)
      return false unless access[:kind] == :secondary && !access[:parts].empty?
      access[:parts].length == stored[:native_secondary_metadata][access[:name]][:expressions].length &&
        access[:parts].all? { |part| part[:point] }
    end

    private

    def estimate_array_elements(expression)
      return expression.args if expression.kind == :array
      value = plan_constant(expression)
      return [] if value.nil?
      return value.map { |item| Expression.new(kind: :literal, type: expression.type.delete_suffix('[]'), value: item) } if value.is_a?(Array)
      Array.new(10) { Expression.new(kind: :outer, type: expression.type.delete_suffix('[]')) }
    end

    def plan_constant(expression)
      return :unknown unless expression
      if expression.kind == :array
        values = expression.args.map { |argument| plan_constant(argument) }
        return values.include?(:unknown) ? :unknown : values
      end
      super
    end

    def expression_work(expression)
      work = super
      if expression.is_a?(Expression) && expression.kind == :quantified
        source = expression.args[1]
        known = source.kind == :array || %i[literal param].include?(source.kind) && plan_constant(source).is_a?(Array)
        work += estimate_array_elements(source).length if known
      end
      work
    end

    def estimate_predicate(rows, expression)
      return rows unless expression
      return 0 if rows.zero?
      if expression.kind == :literal || expression.kind == :param
        value = plan_constant(expression)
        return value == true ? rows : 0 unless value == :unknown
      end
      if expression.kind == :binary
        operator, left, right = expression.value, *expression.args
        if operator == 'and'
          terms = conjunctions(expression)
          paired = {}
          terms.each_with_index do |term, position|
            next if paired.key?(position) || term.kind != :binary || !%w[< <= > >=].include?(term.value)
            operand, source, direction = estimate_comparison(term)
            next unless source && plan_constant(source) != :unknown
            partner = ((position + 1)...terms.length).find do |index|
              next false if paired.key?(index)
              other, bound, other_direction = estimate_comparison(terms[index])
              bound && plan_constant(bound) != :unknown && direction != other_direction && same_key_expression?(operand, other)
            end
            if partner
              paired[position], paired[partner] = :range, :skip
            end
          end
          return terms.each_with_index.reduce(rows) do |count, (term, position)|
            if paired[position] == :skip
              count
            elsif paired[position] == :range
              operand, bound, direction = estimate_comparison(term)
              counterpart = terms.each_with_index.find { |other, index| paired[index] == :skip && same_key_expression?(operand, estimate_comparison(other)[0]) }
              estimate_paired_range(count, operand, [[term.value, bound], [counterpart[0].value, estimate_comparison(counterpart[0])[1]]])
            else
              estimate_predicate(count, term)
            end
          end
        end
        if operator == 'or'
          # The OR rule over the flattened disjuncts, a repeated equality of
          # one operand and canonically equal literal counted once (estimator.md §7).
          seen = Hash.new { |hash, key| hash[key] = [] }
          total = 0
          or_disjuncts(expression).each do |disjunct|
            if (key = estimate_equality_key(disjunct))
              operand, literal = key
              next if seen[literal].any? { |prior| same_key_expression?(prior, operand) }
              seen[literal] << operand
            end
            total += estimate_predicate(rows, disjunct)
          end
          return [rows, total].min
        end
        return 0 if %w[= <> != < > <= >=].include?(operator) && expression.args.any? { |argument| plan_constant_null?(argument) }
        return rows - (rows + 199) / 200 if %w[<> !=].include?(operator)
        denominator = %w[= like ilike ~ ~* !~ !~*].include?(operator) ? 200 : %w[< <= > >=].include?(operator) ? 3 : nil
        return (rows + denominator - 1) / denominator if denominator
      elsif expression.kind == :host_call && expression.extra&.dig(:restrict)
        denominator = { match: 200, matching: 100, opaque: 3 }.fetch(expression.extra[:restrict])
        return (rows + denominator - 1) / denominator
      elsif expression.kind == :regex_operator
        # estimator.md §7: the match fact (DEFAULT_MATCH_SEL); a negated match is its complement.
        matched = (rows + 199) / 200
        return expression.value.start_with?('!') ? rows - matched : matched
      elsif expression.kind == :unary
        return rows - estimate_predicate(rows, expression.args.first) if expression.value == 'not'
        return (rows + 199) / 200 if expression.value == 'is null'
        return rows - (rows + 199) / 200 if expression.value == 'is not null'
      elsif expression.kind == :quantified
        op, quantifier = expression.extra.values_at(:op, :quantifier)
        if op == '=' && quantifier != 'all' || op == '<>' && quantifier == 'all'
          elements = estimate_array_elements(expression.args[1])
          return 0 if op == '<>' && (plan_constant_null?(expression.args[1]) || elements.any? { |element| plan_constant_null?(element) })
          estimate = [rows, elements.sum { |element| plan_constant_null?(element) ? 0 : (rows + 199) / 200 }].min
          return op == '<>' ? rows - estimate : estimate
        end
        return (rows + 2) / 3
      end
      # A structural boolean expression has the boolean fallback. Specialized
      # predicates without a selectivity class retain the opaque fallback.
      bare = %i[column param call].include?(expression.kind) && expression.type == 'boolean'
      denominator = bare ? 2 : 3
      (rows + denominator - 1) / denominator
    end

    def or_disjuncts(expression)
      result, stack = [], [expression]
      until stack.empty?
        node = stack.pop
        if node.kind == :binary && node.value == 'or'
          stack.push(node.args[1], node.args[0])
        else
          result << node
        end
      end
      result
    end

    # [operand, literal key] of an `operand = literal` disjunct whose literal
    # is an integer, text, boolean or NULL constant; nil otherwise.
    def estimate_equality_key(expression)
      return nil unless expression.kind == :binary && expression.value == '='
      left, right = expression.args
      [[left, right], [right, left]].each do |operand, literal|
        next unless %i[literal param].include?(literal.kind) && !constant_expression?(operand)
        return nil unless literal.kind == :literal
        value = literal.value
        key = case value
        when Integer then [:int, value]
        when String then literal.type == 'text' ? [:text, value] : nil
        when true, false then [:bool, value]
        when nil then [:null]
        end
        return key && [operand, key]
      end
      nil
    end

    def estimate_comparison(expression)
      return [nil, nil, nil] unless expression.kind == :binary && %w[< <= > >=].include?(expression.value)
      left, right = expression.args
      direction = %w[< <=].include?(expression.value) ? :upper : :lower
      if %i[literal param].include?(left.kind)
        left, right = right, left
        direction = direction == :upper ? :lower : :upper
      end
      [left, right, direction]
    end

    def estimate_paired_range(rows, operand, comparisons)
      (rows + 199) / 200
    end

    def metadata_expression?(node)
      case node
      when Array then node.all? { |child| metadata_expression?(child) }
      when Hash
        !%i[subquery exists array_query].include?(node[:kind]) && !node[:query] && node.each_value.all? { |child| metadata_expression?(child) }
      else true
      end
    end

    def partial_predicate_implied?(partial, terms)
      !partial || conjunctions(partial).all? { |part| terms.any? { |term| same_key_expression?(part, term) } }
    end

    def symbolic_interval_source(predicate, key)
      terms = conjunctions(predicate)
      source = terms.find { |term| interval_set_source?(term) && symbolic_interval_shape(term, key) }
      return nil unless source
      count, arrays = symbolic_interval_shape(source, key)
      clips = terms.reject { |term| term.equal?(source) || interval_set_source?(term) }.select { |term| symbolic_interval_shape(term, key) }
      { source: source, intervals: count, arrays: arrays, terms: [source] + clips }
    end

    def symbolic_interval_shape(expression, key)
      if expression.kind == :binary && %w[and or].include?(expression.value)
        return nil if expression.value == 'and' && conjunctions(expression).count { |term| term.kind == :quantified } > 1
        left, right = expression.args.map { |arg| symbolic_interval_shape(arg, key) }
        return nil unless left && right
        return expression.value == 'or' ? [left[0] + right[0], left[1] + right[1]] : [[left[0], right[0]].max, left[1] + right[1]]
      end
      if expression.kind == :quantified
        return nil unless expression.extra[:op] == '=' && expression.extra[:quantifier] != 'all' && same_key_expression?(key, expression.args[0])
        source = expression.args[1]
        exact = source.type == key.type + '[]'
        # A float point must be exactly representable at the key's width.
        float_pair = [key.type, source.type.delete_suffix('[]')].sort == %w[f32 f64]
        permitted = exact || float_pair || Types::INTEGER_BITS.key?(key.type) && (Types::INTEGER_BITS.key?(source.type.delete_suffix('[]')) || source.type == 'decimal[]') || key.type == 'decimal' && Types::INTEGER_BITS.key?(source.type.delete_suffix('[]'))
        return nil unless permitted
        scalar_source = %i[literal param outer].include?(source.kind)
        array_source = source.kind == :array && source.args.all? { |arg| %i[literal param outer].include?(arg.kind) } && (exact || float_pair && source.args.all? { |arg| arg.kind == :literal } || source.args.all? { |arg| %i[param outer].include?(arg.kind) || arg.value.nil? || arg.value.is_a?(Integer) && arg.extra&.dig(:untyped) })
        return scalar_source || array_source ? [1, 1] : nil
      end
      return [1, 1] if expression.kind == :query_membership && interval_set_source?(expression) && !expression.extra[:row_value] && same_key_expression?(key, expression.args[0])
      key_comparisons(key, [expression]).empty? ? nil : [1, 0]
    end

    def auxiliary_plan_usable?(stored, bound)
      metadata = stored[:native_auxiliary_indexes][bound[:name]]
      if bound[:kind] == 'gist'
        # A bound with no constrained column left (every component an empty
        # `@>`) is the full scan (gist.md §5.2).
        return bound[:arms].any? do |_, operator, source|
          value = plan_constant(source)
          !(operator == '@>' && value.is_a?(RangeValue) && value.empty)
        end
      end
      bound[:arms].all? do |position, operator, source|
        value = plan_constant(source)
        if %w[@> = ?&].include?(operator) && value != :unknown && !value.nil?
          # Empty containment cannot safely narrow the table: empty containers
          # have no GIN posting from which to recover every qualifying row.
          if metadata[:types][position] == 'jsonb' && operator == '@>'
            !gin_terms(stored, bound[:name], position, value).empty?
          else
            !value.respond_to?(:empty?) || !value.empty?
          end
        else
          true
        end
      end
    end

    def estimate_scan_candidate(stored, predicate, access, statement)
      structure = stored[:native_primary_metadata] || { node_count: stored[:rows].empty? ? 0 : 1, height: stored[:rows].empty? ? 0 : 1 }
      count = stored[:rows].length
      rows = candidate_selectivity(count, access, stored)
      index = case access[:kind]
      when :secondary, :secondary_interval then stored[:native_secondary_metadata][access[:name]]
      when :gin then stored[:native_auxiliary_indexes][access[:name]]
      else structure
      end
      pages = if access[:kind] == :full
        structure[:node_count]
      elsif rows.zero?
        0
      elsif access[:arm_names]
        # A multi-arm bound prices each distinct index it reads (gin.md §6.3).
        access[:arm_names].uniq.sum do |name|
          metadata = stored[:native_auxiliary_indexes][name]
          [[candidate_selectivity(metadata[:node_count], access, stored), metadata[:height]].max, metadata[:node_count]].min
        end
      else
        [[candidate_selectivity(index[:node_count], access, stored), index[:height]].max, index[:node_count]].min
      end
      work = access[:kind] == :gin ? rows : access[:kind] == :gist ? pages : 0
      original_rows = rows
      order = scan_candidate_order(statement, stored, access)
      limit = statement && statement[:limit] && plan_constant(plan_compile(statement[:limit], []))
      offset = statement && statement[:offset] ? plan_constant(plan_compile(statement[:offset], [])) || 0 : 0
      if order != :blocking && limit.is_a?(Integer)
        target = [limit + offset, 0].max
        if statement[:distinct_on]
          # estimator.md §8.3 prices the first row of the last requested run.
          scope = scan_source_columns(stored, statement[:from].first)
          keys = stream_distinct_on_keys(statement, scope, expand_stars(statement[:columns], scope))
          survivors = [rows, estimate_predicate(count, predicate)].min
          groups = estimate_distinct_rows(survivors, keys || [])
          target = limit.zero? ? 0 : [target, QueryPlans::MAX_ESTIMATE].min
          access[:distinct_groups] = [target, groups].min
          target = if target > groups
            survivors + 1
          elsif target.positive?
            1 + ((target - 1) * survivors + groups - 1) / groups
          else
            0
          end
        end
        cap = required_scan_input(predicate, target, rows, count)
        rows = [rows, cap].min
        if %i[full primary primary_interval].include?(access[:kind]) && rows < original_rows
          pages = rows.zero? ? 0 : [pages, [rows, structure[:height]].max].min
        elsif access[:native_order_only] && rows < original_rows
          pages = rows.zero? ? 0 : [[rows, index[:height]].max, index[:node_count]].min
        end
      end
      fetches = %i[secondary secondary_interval gin gist].include?(access[:kind]) ? rows * (structure[:height] + CostSchedule::INDEX_FETCH) : 0
      probes = pk_point_probes(stored, access, predicate)
      # A streaming PK interval set starts only the intervals its prefix needs.
      probes = [probes, rows].min if order != :blocking && limit.is_a?(Integer) && access[:kind] == :primary_interval
      access[:point_probes] = probes
      # A PK interval set whose readable sources build no interval reads nothing.
      access[:provably_empty] = access[:kind] == :primary_interval && access[:terms].all? { |term| pk_plan_readable?(term) } &&
        pk_plan_intervals(stored, predicate, access)&.empty? || false
      fetches += probes * CostSchedule::INDEX_FETCH
      access[:scan_rows] = rows
      access[:scan_cost] = [pages + fetches + rows + work, QueryPlans::MAX_ESTIMATE].min
      access[:output_rows] = [rows, estimate_predicate(count, predicate)].min
      access[:pipeline_cost] = [access[:scan_cost] + rows * expression_work(predicate), QueryPlans::MAX_ESTIMATE].min
      access[:order] = order
      access
    end

    # A PK candidate's point descents (estimator.md §8.1, cost.md §3
    # "index_fetch"): none in a one-leaf tree; 1 for a possible whole-key
    # equality; the exact whole-key point intervals of an interval set whose
    # sources are readable at plan time; otherwise a structural count.
    def pk_point_probes(stored, access, predicate)
      return 0 unless %i[primary primary_interval].include?(access[:kind])
      metadata = stored[:native_primary_metadata]
      return 0 unless metadata && (metadata[:height] || 0) >= 2
      if access[:kind] == :primary
        parts = access[:parts]
        return 0 unless parts.length == metadata[:columns].length && parts.all? { |part| part[:point] }
        return parts.any? { |part| tuple_impossible_disjunct?(part[:terms], part[:key]) } ? 0 : 1
      end
      if access[:terms].all? { |term| pk_plan_readable?(term) }
        intervals = pk_plan_intervals(stored, predicate, access)
        if intervals
          return intervals.count { |lower, upper| lower && upper == prefix_successor(lower) && primary_whole_key?(stored, lower) }
        end
      end
      if (members = access[:tuple_members])
        product, consumed = 1, 0
        members.each do |member|
          quantity = tuple_disjunct_count(member[:source], member[:key])
          return 0 if quantity.zero?
          break if consumed.positive? && quantity > 1 && product * quantity > TupleIntervals::MAX_KEY_SET_PROBES
          return 0 unless member[:point]
          product *= quantity
          consumed += 1
        end
        return consumed == metadata[:columns].length ? product : 0
      end
      return 0 unless metadata[:columns].length == 1
      key = access[:key]
      tuple_estimator_disjuncts(access[:source], key).count do |terms|
        !terms.empty? && terms.all? { |term| term.kind == :binary && term.value == '=' } && !tuple_impossible_disjunct?(terms, key)
      end
    end

    # An explicit stack: a long IN list's OR chain must not recurse per element (planner.md §3.6).
    def pk_plan_readable?(root)
      pending = [root]
      until pending.empty?
        expression = pending.pop
        case expression.kind
        when :literal, :param, :column then next
        when :query_membership
          return false unless expression.extra&.dig(:rows) && !expression.extra[:native_unfolded]
          pending << expression.args[0]
        when :binary, :unary, :quantified, :array, :cast then pending.concat(expression.args || [])
        else return false
        end
      end
      true
    end

    def pk_plan_intervals(stored, predicate, access)
      saved = [@cost, @session_cost.total]
      if access[:tuple_members]
        tuple_scan_intervals(stored, access)
      else
        key = access[:key]
        scan_intervals(predicate, key, ->(value) { primary_prefix_key(stored, [value]) })
      end
    rescue Error, StandardError
      nil
    ensure
      @cost, @session_cost.total = saved
    end

    # The expected position of the T-th of S survivors among N delivered
    # rows, min(N, ceil(T(N+1)/(S+1))); S < T pulls all N (estimator.md §8.3).
    # S applies the WHERE once to the logical population, capped by N.
    def required_scan_input(predicate, target, maximum, logical = nil)
      return 0 if target.zero? || maximum.zero?
      return [target, maximum].min unless predicate
      survivors = [estimate_predicate(logical || maximum, predicate), maximum].min
      return maximum if survivors < target
      [maximum, (target * (maximum + 1) + survivors) / (survivors + 1)].min
    end

    # A GiST key column bounded by `=` (the scalar opclass) rather than by matching (range_ops, a host opclass).
    def gist_equality_class?(type) = !Types::RANGES.key?(type)

    def candidate_selectivity(count, access, stored)
      case access[:kind]
      when :full then count
      when :gin, :gist
        parts = access[:arms].map do |position, operator, source|
          null = plan_constant_null?(source)
          metadata = stored[:native_auxiliary_indexes][access[:name]]
          denominator = access[:kind] == :gist && gist_equality_class?(metadata[:types][position]) ? 200 : 100
          [null, denominator]
        end
        if access[:kind] == :gin && access[:combined]
          # A combined bound folds its columns' classes with AND (gin.md §4.4).
          parts.reduce(count) { |n, (null, denominator)| null ? 0 : (n + denominator - 1) / denominator }
        elsif access[:kind] == :gin
          [count, parts.sum { |null, denominator| null ? 0 : (count + denominator - 1) / denominator }].min
        else
          rows = parts.reduce(count) { |n, (null, denominator)| null ? 0 : (n + denominator - 1) / denominator }
          # A partial GiST bound ANDs each predicate conjunct that does not read
          # an indexed column, in predicate order (gist.md §5.1).
          metadata = stored[:native_auxiliary_indexes][access[:name]]
          if (partial = metadata[:predicate])
            conjunctions(partial).each do |term|
              columns = expression_nodes(term).select { |node| node.kind == :column }.map(&:value)
              rows = estimate_predicate(rows, term) if (columns & metadata[:columns]).empty?
            end
          end
          rows
        end
      else
        combined = access[:terms].uniq.reduce { |left, right| Expression.new(kind: :binary, type: 'boolean', value: 'and', args: [left, right]) }
        previous_bound, @native_bound_estimate = @native_bound_estimate, true
        begin
          rows = estimate_predicate(count, combined)
        ensure
          @native_bound_estimate = previous_bound
        end
        if access[:unique] && access[:kind] == :primary || access[:unique] && access[:kind] == :secondary
          rows = [rows, 1].min
        end
        if (partial = access[:partial]) && !access[:unique]
          constrained = (access[:parts] || []).flat_map { |part| expression_nodes(part[:key]).select { |node| node.kind == :column }.map(&:value) }
          constrained += expression_nodes(access[:key]).select { |node| node.kind == :column }.map(&:value) if access[:key]
          conjunctions(partial).each do |term|
            columns = expression_nodes(term).select { |node| node.kind == :column }.map(&:value)
            rows = estimate_predicate(rows, term) if (columns & constrained).empty?
          end
        end
        rows
      end
    end

    def interval_page_estimate(source, index, access, stored)
      return 0 if index[:node_count].zero?
      if source.kind == :binary && source.value == 'or'
        return source.args.sum { |part| interval_page_estimate(part, index, access, stored) }
      end
      if source.kind == :quantified
        elements = estimate_array_elements(source.args[1])
        return elements.sum do |element|
          next 0 if plan_constant_null?(element)
          [[(index[:node_count] + 199) / 200, index[:height]].max, index[:node_count]].min
        end
      end
      rows = estimate_predicate(index[:node_count], source)
      rows.zero? ? 0 : [[rows, index[:height]].max, index[:node_count]].min
    end

    def execute_interval_access(stored, predicate, access)
      name = access[:name]
      key = access[:key]
      encoder = name ? ->(value) { secondary_prefix_key(stored, name, [value]) } : ->(value) { primary_prefix_key(stored, [value]) }
      intervals = scan_intervals(predicate, key, encoder)
      return nil unless intervals
      entries = name ? stored[:native_secondary_indexes][name] : stored[:native_primary_entries]
      intervals = intervals.reverse if @native_reverse_scan
      iterator = Enumerator.new do |output|
        intervals.each do |lower, upper|
          debit(name ? secondary_page_count(stored, name, lower, upper) : primary_page_count(stored, lower, upper) + primary_point_fetch(stored, lower, upper))
          if stored[:rows].is_a?(PagedRows)
            ordinals = paged_scan_ordinals(stored, name, lower: lower, upper: upper)
          else
            first = lower ? entries.bsearch_index { |encoded, _| encoded >= lower } || entries.length : 0
            last = upper ? entries.bsearch_index { |encoded, _| encoded >= upper } || entries.length : entries.length
            ordinals = entries[first...last].map(&:last)
          end
          charge_scan_payload(stored, ordinals) unless name
          if name && @native_reverse_scan
            scan_rows(stored, secondary_walk_entries(stored, name, lower, upper).map(&:last), lookup: true, reverse: false).each { |row| output << row }
          else
            scan_rows(stored, ordinals, lookup: !!name).each { |row| output << row }
          end
        end
      end
      @native_stream_scan ? iterator : iterator.to_a
    end
  end
  Engine.prepend(AccessPlanning)
end
