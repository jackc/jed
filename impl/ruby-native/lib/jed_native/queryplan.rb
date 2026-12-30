# frozen_string_literal: true

module JedNative
  # A plan is metadata: building one never scans row values or runs a SQL body.
  # Runtime checkpoints attach measured work to the same structural nodes.
  module QueryPlans
    MAX_ESTIMATE = (1 << 63) - 1
    Node = Struct.new(:label, :detail, :rows, :cost, :children, :phase, :actual, :lane, :access, keyword_init: true)

    def dispatch(statement)
      return super unless statement[:kind] == :explain
      explain_query(statement)
    end

    def profile_checkpoint(phase, cost = @cost)
      frame = @explain_profile_frames&.last
      return unless frame
      frame[:nodes].each do |node|
        node.actual = cost - frame[:start] if node.phase == phase
      end
    end

    def profile_accumulate(phase, amount)
      frame = @explain_profile_frames&.last
      return unless frame
      frame[:nodes].each { |node| node.actual = (node.actual || 0) + amount if node.phase == phase }
    end

    def profile_inherit(phase, child_phase)
      frame = @explain_profile_frames&.last
      return unless frame
      child = frame[:nodes].find { |node| node.phase == child_phase }
      profile_accumulate(phase, child&.actual || 0)
    end

    def insert(statement)
      profile_mutation(statement) { super }
    end

    def update(statement)
      profile_mutation(statement) { super }
    end

    def delete(statement)
      profile_mutation(statement) { super }
    end

    def select(statement)
      profile_select(statement) { super }
    end

    # EXPLAIN ANALYZE: a SELECT with its own runtime plan is its own actual-cost
    # frame. A select path that runs ahead of this module in the prepend chain
    # (the spill select) opens the frame through this same helper.
    def profile_select(statement)
      plan = @explain_runtime_plans && @explain_runtime_plans[statement.object_id]
      return yield unless plan
      return yield if @explain_profile_frames&.last&.dig(:plan).equal?(plan)
      @explain_profile_frames ||= []
      frame = { start: @cost, nodes: plan_nodes(plan), plan: plan }
      @explain_profile_frames << frame
      result = yield
      plan.actual = @cost - frame[:start]
      result
    ensure
      @explain_profile_frames.pop if frame
    end

    # Public shared selector. Bound source expressions remain symbolic; callers
    # may inspect literal/parameter values without running arbitrary functions.
    def scan_access_plan(stored, predicate)
      return { kind: :full, terms: [] } unless stored[:collation_skew].to_a.empty?
      return { kind: :full, terms: [] } unless predicate
      terms = conjunctions(predicate)
      primary = stored[:native_primary_metadata]
      if primary && !primary[:columns].empty?
        keys = primary[:columns].each_with_index.map { |column, i| Expression.new(kind: :column, type: primary[:types][i], value: column) }
        parts = access_key_parts(keys, terms)
        return { kind: :primary, parts: parts, terms: parts.flat_map { |part| part[:terms] }, unique: parts.length == keys.length && parts.all? { |part| part[:point] } } unless parts.empty?
      end
      candidates = (stored[:native_secondary_metadata] || {}).sort_by { |name, _| name.b }.filter_map do |name, metadata|
        next if metadata[:predicate] && !conjunctions(metadata[:predicate]).all? { |part| terms.any? { |term| same_key_expression?(part, term) } }
        parts = access_key_parts(metadata[:expressions], terms)
        next if parts.empty?
        selected = parts.flat_map { |part| part[:terms] }
        rows = selected.reduce(stored[:rows].length) { |count, term| estimate_predicate(count, term) }
        [{ kind: :secondary, name: name, parts: parts, terms: selected,
           unique: !!metadata[:definition][:unique] && parts.length == metadata[:expressions].length && parts.all? { |part| part[:point] } }, rows]
      end
      candidates.min_by { |candidate, rows| [rows, candidate[:name].b] }&.first || { kind: :full, terms: [] }
    end

    private

    def profile_mutation(statement)
      plan = @explain_runtime_plans && @explain_runtime_plans[statement.object_id]
      return yield unless plan
      return yield if @explain_profile_frames&.last&.dig(:plan).equal?(plan)
      @explain_profile_frames ||= []
      frame = { start: @cost, nodes: plan_nodes(plan), plan: plan }
      frame[:nodes].each { |node| node.actual = 0 }
      @explain_profile_frames << frame
      result = yield
      plan.actual = @cost - frame[:start]
      result
    ensure
      @explain_profile_frames.pop if frame
    end

    def access_key_parts(keys, terms)
      parts = []
      keys.each do |key|
        comparisons = key_comparisons(key, terms)
        break if comparisons.empty?
        equality = comparisons.find { |operator, _| %w[= is\ null].include?(operator) }
        selected = equality ? comparisons.select { |operator, _| %w[= is\ null].include?(operator) } : comparisons
        matched = terms.select { |term| !key_comparisons(key, [term]).empty? }
        parts << { key: key, comparisons: selected, point: !equality.nil?, terms: matched }
        break unless equality
      end
      parts
    end

    def explain_query(statement)
      inner = statement[:statement]
      old_types, old_active = @native_binding_types, @native_binding_active
      binding = ParameterBindings.new(self, inner).resolve
      if statement[:analyze] || !@params.empty?
        raise Error.new('42601', 'bind parameter count mismatch') unless @params.length == binding.count
        @params = binding.bind(@params)
      end
      @native_binding_types, @native_binding_active = binding.types, true
      @explain_options = statement
      @explain_plans = {}
      return explain_result(statement, planned_rows(statement, inner)) unless statement[:analyze]
      before_cost, before_lifetime = @cost, @session_cost.total
      root = build_query_plan(inner)
      # Compilation is unmetered metadata work, including static validation.
      @cost, @session_cost.total = before_cost, before_lifetime
      analyzed = nil
      if statement[:analyze]
        @explain_runtime_plans = @explain_plans
        start = @cost
        @explain_profile_frames = [{ start: start, nodes: plan_nodes(root), plan: root }]
        result = dispatch(inner)
        @explain_profile_frames.pop
        total = @cost - start
        root.actual = total
        count = result.rows.empty? ? result.rows_affected.to_i : result.rows.length
        count ||= 0
        analyzed = plan_node('Analyze', "cost=#{total} rows=#{count}", root.rows, root.cost, [root], :analyze)
        analyzed.actual = total
        analyzed.lane = root.lane
        @cost = before_cost
      end
      adopt_plan_estimates(root, inner, statement)
      analyzed.rows, analyzed.cost = root.rows, root.cost if analyzed
      rows = []
      render_plan(analyzed || root, 0, rows, statement)
      explain_result(statement, rows)
    ensure
      @native_binding_types, @native_binding_active = old_types, old_active
      @explain_options = @explain_plans = @explain_runtime_plans = @explain_profile_frames = nil
    end

    def planned_rows(statement, inner)
      planner = QueryPlanner.new(self, @params)
      plan, lines = planner.explain(inner, verbose: !!statement[:verbose])
      lane = planner.lane(inner, plan)
      lines.map do |line|
        row = [line.depth, line.node, line.detail]
        row << line.estimate.rows << line.estimate.cost if statement[:costs]
        row << lane if statement[:lane]
        row
      end
    end

    # The selected plan's estimates, when execution ran that plan.
    def adopt_plan_estimates(root, inner, statement)
      _, lines = QueryPlanner.new(self, @params).explain(inner, verbose: !!statement[:verbose])
      ran = plan_nodes(root)
      return unless ran.length == lines.length && ran.zip(lines).all? { |node, line| node.label == line.node && [node.detail, '-'].include?(line.detail) }

      ran.zip(lines) { |node, line| node.rows, node.cost = line.estimate.rows, line.estimate.cost }
    end

    def plan_node_tree(lines)
      open = []
      lines.each do |line|
        node = plan_node(line.node, line.detail, line.estimate.rows, line.estimate.cost)
        open = open.first(line.depth)
        open.last&.children&.push(node)
        open << node
      end
      open.first
    end

    def explain_result(statement, rows)
      # Rendering is already complete. Its outcome meter records rows without
      # another execution checkpoint; a ceiling is checked when work starts.
      @cost = [MAX_ESTIMATE, @cost + rows.length].min
      @session_cost.total = [MAX_ESTIMATE, @session_cost.total + rows.length].min
      columns, types = %w[depth node detail], %w[i32 text text]
      if statement[:costs]
        columns += %w[est_rows est_cost]
        types += %w[i64 i64]
      end
      if statement[:analyze]
        columns << 'actual_cost'
        types << 'i64'
      end
      if statement[:lane]
        columns << 'lane'
        types << 'text'
      end
      Result.new(columns: columns, column_types: types, rows: rows)
    end

    def plan_node(label, detail, rows, cost, children = [], phase = nil)
      Node.new(label: label, detail: detail, rows: [rows, MAX_ESTIMATE].min,
               cost: [cost, MAX_ESTIMATE].min, children: children, phase: phase)
    end

    def plan_nodes(root) = [root] + root.children.flat_map { |child| plan_nodes(child) }

    def render_plan(node, depth, rows, options, lane = node.lane || 'buffered')
      row = [depth, node.label, node.detail.empty? ? '-' : node.detail]
      row.concat([node.rows, node.cost]) if options[:costs]
      if options[:analyze]
        raise Error.new('0A000', "execution has no attribution checkpoint for #{node.label}") if node.actual.nil?
        row << node.actual
      end
      row << lane if options[:lane]
      rows << row
      node.children.each { |child| render_plan(child, depth + 1, rows, options, lane) }
    end

    def build_query_plan(statement)
      raise Error.new('0A000', 'EXPLAIN of WITH requires CTE plan frames') unless statement[:with].to_a.empty?
      node = case statement[:kind]
      when :select then plan_select(statement)
      when :values
        expressions = statement[:rows].flatten.map { |expression| plan_compile(expression, []) }
        count = statement[:rows].length
        plan_node('Values', "rows=#{count}", count, count + expressions.sum { |expression| expression_work(expression) }, [], :root)
      when :set_operation, :setop
        left, right = build_query_plan(statement[:left]), build_query_plan(statement[:right])
        operation = statement[:op]
        rows = operation == 'union' ? left.rows + right.rows : operation == 'intersect' ? [left.rows, right.rows].min : left.rows
        rows = [rows, 200].min unless statement[:all]
        plan_node(operation.capitalize, statement[:all] ? 'all' : 'distinct', rows, left.cost + right.cost, [left, right], :root)
      when :insert, :update, :delete then plan_mutation(statement)
      when :create_table, :create_matview then build_query_plan(statement[:query])
      else raise Error.new('42601', 'statement has no query plan')
      end
      @explain_plans[statement.object_id] = node
      node
    end

    # A WHERE, ON, HAVING, or pushed filter renders in its cost-ordered
    # evaluation order (planner.md §3.0).
    def plan_filter(node, columns)
      order_filter_conjuncts(fold_constants(plan_compile(node, columns)))
    end

    def plan_compile(node, columns)
      unsupported = lambda do |value|
        case value
        when Hash
          %i[subquery exists array_query].include?(value[:kind]) || value[:query] || value.values.any? { |child| unsupported.call(child) }
        when Array then value.any? { |child| unsupported.call(child) }
        else false
        end
      end
      if unsupported.call(node)
        raise Error.new('0A000', 'expression subqueries require metadata-only expression plan frames')
      end
      compile(node, columns)
    end

    def plan_select(statement)
      sources = statement[:from] || []
      if sources.length > 1 || !(statement[:joins] || []).empty?
        raise Error.new('0A000', 'join EXPLAIN requires physical join plan frames')
      end
      source = sources.first
      if source && source[:kind] != :table
        raise Error.new('0A000', 'derived/SRF EXPLAIN requires relation plan frames')
      end
      stored = source && @tables[source[:name]]
      if source && !stored
        raise Error.new('0A000', 'catalog/view EXPLAIN requires relation plan frames') if introspection_relation?(source[:name]) || plain_view?(source[:name]) || @ctes.key?(source[:name])
        table(source[:name])
      end
      columns = stored ? scan_source_columns(stored, source) : []
      projections = expand_stars(statement[:columns], columns)
      outputs = projections.map { |projection| fold_constants(plan_compile(projection[:expr], columns)) }
      predicate = statement[:where] && plan_filter(statement[:where], columns)
      raise Error.new('42804', 'WHERE requires boolean') if predicate && !%w[boolean unknown].include?(predicate.type)
      node = stored ? plan_scan(stored, predicate, statement) : plan_node('Result', '-', 1, 0, [], :scan)
      streaming_order = node.access ? node.access[:order] : :blocking
      distinct_groups = node.access && node.access[:distinct_groups]
      if streaming_order == :blocking && stored && statement[:limit] && stored[:native_auxiliary_indexes]&.any? && sorted_select_shape?(statement)
        orders = statement[:order_by]
        limit = plan_constant(plan_compile(statement[:limit], []))
        offset = statement[:offset] ? plan_constant(plan_compile(statement[:offset], [])) : 0
        output_columns = projections.map { |item| { name: item[:alias] || expression_name(item[:expr]) } }
        keys = sorted_order_keys(orders, outputs, output_columns, projections, columns)
        if (nearest = gist_nearest_path(stored, node.access, orders, keys, predicate, limit, offset))
          streaming_order = :nearest
          estimate_gist_nearest(node, nearest, stored, predicate, limit + offset)
        end
      end
      if %i[forward reverse].include?(streaming_order)
        node.detail += if %i[secondary secondary_interval].include?(node.access[:kind])
          "; ordered: index order: #{node.access[:name]}"
        else
          '; ordered: pk ordered'
        end
        node.detail += ' (reverse)' if streaming_order == :reverse
      end
      logical_rows = stored ? stored[:rows].length : 1
      if predicate
        rows = [node.rows, estimate_predicate(logical_rows, predicate)].min
        detail = @explain_options[:verbose] ? "filter=#{plan_expression(predicate)}" : "conjuncts=#{conjunctions(predicate).length}"
        node = plan_node('Filter', detail, rows, node.cost + node.rows * expression_work(predicate), [node], :filter)
      end
      group_nodes = resolve_group_nodes(statement, columns)
      group_expressions = group_nodes.map { |expression| plan_compile(expression, columns) }
      aggregate_calls = outputs.flat_map { |expression| expression_nodes(expression) }.select { |expression| expression.kind == :call && Functions.aggregate?(expression.value) }.uniq { |expression| [expression.value, expression.args] }
      having = statement[:having] && plan_filter(statement[:having], columns)
      if !group_expressions.empty? || !aggregate_calls.empty? || having
        rows = group_expressions.empty? ? 1 : estimate_distinct_rows(node.rows, group_expressions)
        cost = node.cost + node.rows * (aggregate_calls.length + group_expressions.sum { |expression| expression_work(expression) } + aggregate_calls.sum { |expression| expression.args.sum { |argument| expression_work(argument) } })
        detail = "groups=#{group_expressions.length} aggs=#{aggregate_calls.length}"
        # Above the Aggregate, VERBOSE reads its output frame: the grouping keys, then the
        # aggregate calls, as slots (explain.md §5).
        frame = group_expressions + aggregate_calls
        if having
          cost += rows * expression_work(having)
          rows = estimate_predicate(rows, having)
          detail += @explain_options[:verbose] ? "; having=#{plan_expression(aggregate_frame_expression(having, frame))}" : "; having:conjuncts=#{conjunctions(having).length}"
        end
        verbose_outputs = outputs.map { |expression| aggregate_frame_expression(expression, frame) } if @explain_options[:verbose]
        node = plan_node('Aggregate', detail, rows, cost, [node], :aggregate)
      end
      if outputs.any? { |expression| expression_nodes(expression).any? { |part| part.kind == :window } } || !(statement[:windows] || {}).empty?
        raise Error.new('0A000', 'window EXPLAIN requires resolved window plan frames')
      end
      distinct_on = statement[:distinct_on] && plan_distinct_on_keys(statement, projections, outputs, columns)
      node = plan_node('Distinct', '-', estimate_distinct_rows(node.rows, outputs), node.cost, [node], :distinct) if statement[:distinct] && !distinct_on
      orders = statement[:order_by] || []
      unless (orders.empty? && !distinct_on) || %i[forward reverse nearest].include?(streaming_order)
        order_work = orders.sum do |order|
          expression = order[:expr]
          projection = expression[:kind] == :literal && expression[:value].is_a?(Integer) || expression[:kind] == :column && !expression[:table] && projections.any? { |item| (item[:alias] || expression_name(item[:expr])) == expression[:name] }
          projection ? 0 : expression_work(fold_constants(plan_compile(expression, columns)))
        end
        order_work += distinct_on[:work] if distinct_on
        node = plan_node('Sort', "keys=#{orders.length + (distinct_on ? distinct_on[:appended] : 0)}", node.rows, node.cost + order_work * node.rows, [node], :sort)
      end
      node = plan_node('Distinct', "on=#{distinct_on[:keys].length}", distinct_groups || estimate_distinct_rows(node.rows, distinct_on[:keys]), node.cost, [node], :distinct) if distinct_on
      if statement[:limit] || statement[:offset]
        limit = statement[:limit] && plan_constant(plan_compile(statement[:limit], []))
        offset = statement[:offset] ? plan_constant(plan_compile(statement[:offset], [])) : 0
        raise Error.new('0A000', 'nonconstant LIMIT/OFFSET estimate is not implemented') if offset == :unknown || limit == :unknown
        offset ||= 0
        raise Error.new('2201X', 'negative OFFSET') if offset.negative?
        raise Error.new('2201W', 'negative LIMIT') if limit && limit.negative?
        rows = [node.rows - offset, 0].max
        rows = [rows, limit].min if limit
        detail = []
        detail << "limit=#{limit}" if limit
        detail << "offset=#{offset}" if statement[:offset]
        node = plan_node('Limit', detail.join(' '), rows, node.cost, [node], :root) if limit || statement[:offset]
      end
      node.cost = [MAX_ESTIMATE, node.cost + node.rows * (1 + outputs.sum { |expression| expression_work(expression) })].min
      if @explain_options[:verbose]
        text = "output=[#{(verbose_outputs || outputs).map { |expression| plan_expression(expression) }.join(', ')}]"
        node.detail = node.detail == '-' ? text : "#{node.detail}; #{text}"
      end
      node.lane = streaming_order == :blocking ? 'buffered' : 'streaming'
      node.lane = 'buffered' if outputs.any? { |expression| expression_nodes(expression).any? { |part| part.kind == :call && %w[nextval setval].include?(part.value) } }
      node
    end

    # Keep the plan's order proof on the executor's implementation. Eligibility
    # alone is insufficient: it may still choose the buffered fallback.
    def plan_streaming_order(statement, stored, columns, projections, outputs, predicate)
      return :blocking unless stored && streaming_select_shape?(statement)
      # Validate before stream_order compiles an ORDER BY expression, so a plain
      # plan cannot accidentally fold an expression subquery by executing it.
      (statement[:order_by] || []).each do |order|
        expression = order[:expr]
        alias_reference = expression[:kind] == :column && !expression[:table] && projections.any? { |item| (item[:alias] || expression_name(item[:expr])) == expression[:name] }
        plan_compile(expression, columns) unless alias_reference
      end
      output_columns = projections.zip(outputs).map { |item, expression| { name: item[:alias] || expression_name(item[:expr]), type: expression.type } }
      order = stream_order(statement, stored, columns, outputs, output_columns)
      if order != :none && stored[:native_secondary_metadata]&.any?
        key = stored[:native_primary_metadata]&.dig(:columns)&.first
        primary_bound = key && predicate && conjunctions(predicate).any? { |term| !key_comparisons(Expression.new(kind: :column, type: stored[:columns][key][:type], value: key), [term]).empty? }
        return :blocking unless primary_bound || predicate.nil?
      end
      order
    end

    def plan_scan(stored, predicate, statement, access = nil)
      access ||= scan_access_plan(stored, predicate, statement)
      rows = access[:scan_rows]
      detail = case access[:kind]
      when :full then 'Full scan'
      when :primary
        parts = access[:parts].flat_map do |part|
          name = stored[:columns][part[:key].value][:name]
          part[:comparisons].map do |operator, source|
            value = source && (source.kind == :literal && !plan_bound_literal?(source.value) ? '<value>' : plan_expression(source))
            "#{name} #{operator}#{source ? ' ' + value : ''}"
          end
        end
        'PK bound: ' + parts.join(' and ')
      when :secondary
        "Index #{access[:parts].empty? ? 'scan' : 'bound'}: using #{access[:name]}"
      when :primary_interval, :secondary_interval
        key = access[:kind] == :primary_interval ? "PK interval set: #{stored[:columns][access[:key].value][:name]}" : "Index interval set: using #{access[:name]}"
        key += "; intervals=#{access[:intervals]}"
        key += "; arrays=#{access[:arrays]}" if access[:arrays].positive?
        key
      when :gin then "GIN bound: using #{access[:label] || access[:name]}"
      when :gist then "GiST bound: using #{access[:name]}"
      else raise Error.new('0A000', 'access path has no EXPLAIN estimator')
      end
      mutation = %i[update delete].include?(statement[:kind])
      touched = scan_column_inventory(statement, mutation: mutation)[stored[:name]] || []
      detail += "; touched=#{touched.length}" unless touched.empty?
      result = plan_node("Scan #{stored[:local_name] || stored[:name]}", detail, rows, access[:scan_cost], [], :scan)
      result.access = access
      result
    end

    def estimate_bound_pages(structure, terms, rows)
      return 0 if rows.zero?
      count = structure[:node_count]
      estimate = terms.reduce(count) { |value, term| estimate_predicate(value, term) }
      [[estimate, structure[:height]].max, count].min
    end

    def estimate_distinct_rows(rows, expressions)
      [rows, 200**expressions.length, MAX_ESTIMATE].min
    end

    def estimate_predicate(rows, expression)
      return rows unless expression
      if expression.kind == :literal
        return expression.value == true ? rows : 0
      end
      if expression.kind == :binary
        operator, left, right = expression.value, *expression.args
        return estimate_predicate(estimate_predicate(rows, left), right) if operator == 'and'
        return [rows, estimate_predicate(rows, left) + estimate_predicate(rows, right)].min if operator == 'or'
        return 0 if %w[= <> < > <= >=].include?(operator) && expression.args.any? { |argument| plan_constant_null?(argument) }
        denominator = %w[= <> != like ilike ~ ~*].include?(operator) ? 200 : %w[< <= > >=].include?(operator) ? 3 : %w[@> <@ &&].include?(operator) ? 100 : 3
        return (rows + denominator - 1) / denominator
      end
      if expression.kind == :unary && expression.value == 'is null'
        return (rows + 199) / 200
      end
      (rows + (expression.type == 'boolean' ? 1 : 2)) / (expression.type == 'boolean' ? 2 : 3)
    end

    def plan_constant(expression)
      return :unknown unless expression
      return expression.value if expression.kind == :literal
      if expression.kind == :param && expression.value < @params.length
        value = @params[expression.value]
        return expression.extra&.dig(:explicit_cast) ? cast_value(value, expression.type) : value
      end
      if expression.kind == :cast && expression.args.first.kind == :literal
        return cast_value(expression.args.first.value, expression.type)
      end
      :unknown
    end

    def plan_constant_null?(expression)
      plan_constant(expression).nil?
    end

    def expression_nodes(expression)
      return expression.flat_map { |part| expression_nodes(part) } if expression.is_a?(Array)
      return [] unless expression.is_a?(Expression)
      [expression] + (expression.args || []).flat_map { |argument| expression_nodes(argument) }
    end

    # DISTINCT ON's dedup keys and the ON keys its ORDER BY does not name,
    # which are appended to the sort (grammar.md §11.1).
    def plan_distinct_on_keys(statement, projections, outputs, scope)
      resolve = lambda do |node|
        if node[:kind] == :literal && node[:value].is_a?(Integer)
          raise Error.new('42P10', "DISTINCT ON position #{node[:value]} is not in select list") unless node[:value].between?(1, outputs.length)
          [outputs[node[:value] - 1], true]
        elsif node[:kind] == :column && !node[:table] && (index = projections.index { |item| (item[:alias] || expression_name(item[:expr])) == node[:name] })
          [outputs[index], true]
        else
          [plan_compile(node, scope), false]
        end
      end
      identity = ->(expression) { expression.kind == :column ? [:slot, expression.value] : [:expr, aggregate_expression_key(expression)] }
      keys = statement[:distinct_on].map { |node| resolve.call(node) }.uniq { |expression, _| identity.call(expression) }
      ordered = (statement[:order_by] || []).map { |order| identity.call(resolve.call(order[:expr]).first) }
      appended = keys.reject { |expression, _| ordered.include?(identity.call(expression)) }
      { keys: keys.map(&:first), appended: appended.length, work: appended.sum { |expression, output| output ? 0 : expression_work(expression) } }
    end

    # An expression over an Aggregate's input rewritten to read its output frame: a subtree equal
    # to a grouping key or an aggregate call becomes that frame slot.
    def aggregate_frame_expression(expression, frame)
      return expression unless expression.is_a?(Expression)
      slot = frame.index(expression)
      return Expression.new(kind: :column, type: expression.type, value: slot) if slot
      return expression unless expression.args.is_a?(Array) && !expression.args.empty?
      args = expression.args.map { |argument| argument.is_a?(Expression) ? aggregate_frame_expression(argument, frame) : argument }
      args.each_with_index.all? { |argument, index| argument.equal?(expression.args[index]) } ? expression : expression.dup.tap { |copy| copy.args = args }
    end

    def expression_work(expression)
      return expression.sum { |part| expression_work(part) } if expression.is_a?(Array)
      return 0 unless expression.is_a?(Expression)
      return 0 if expression.kind == :call && Functions.aggregate?(expression.value)
      own = %i[literal column param outer source star].include?(expression.kind) ? 0 : 1
      own + (expression.args || []).sum { |argument| expression_work(argument) }
    end

    PLAN_ARRAY_OPERATORS = { "@>" => "contains", "<@" => "contained_by", "&&" => "overlaps" }.freeze
    PLAN_RANGE_OPERATORS = {
      '@>' => 'contains', '<@' => 'contained_by', '&&' => 'overlaps', '<<' => 'before', '>>' => 'after',
      '&<' => 'overleft', '&>' => 'overright', '-|-' => 'adjacent', '+' => 'union', '*' => 'intersect', '-' => 'difference'
    }.freeze
    PLAN_CALL_NAMES = {
      'substring' => 'substr', 'position' => 'strpos', 'power' => 'pow', 'ceiling' => 'ceil', 'substring_regex' => 'substring', 'substring_similar' => 'substring',
      'char_length' => 'length', 'character_length' => 'length', 'gen_random_uuid' => 'uuidv4'
    }.freeze
    PLAN_NUMBER_TYPES = %w[i16 i32 i64 decimal f32 f64 boolean].freeze

    # The text of a resolved expression in EXPLAIN VERBOSE (explain.md).
    def plan_expression(expression)
      args = expression.args || []
      case expression.kind
      when :literal then plan_literal(expression)
      when :column then "##{expression.value}"
      when :param then "$#{expression.value + 1}"
      when :outer then "outer(#{expression.value[0] + 1},#{expression.value[1]})"
      when :binary then plan_binary(expression, args)
      when :json_operator
        # Containment has one direction once resolved.
        args = args.reverse if (flipped = expression.value == '<@')
        "(#{plan_expression(args[0])} #{flipped ? '@>' : expression.value} #{plan_expression(args[1])})"
      when :regex_operator then "(#{plan_expression(args[0])} #{expression.value} #{plan_expression(args[1])})"
      when :unary
        return "(#{plan_expression(args[0])} #{expression.value})" if expression.value.start_with?('is ')
        "(#{expression.value}#{' ' if expression.value == 'not'}#{plan_expression(args[0])})"
      when :cast
        return "array_cast(#{plan_expression(args[0])})" if args[0].type.to_s.end_with?('[]') || expression.type.to_s.end_with?('[]')
        "cast(#{plan_expression(args[0])} as #{expression.type})"
      when :collate then plan_expression(args[0])
      when :domain_check
        return plan_expression(args[0]) unless expression.extra[:charge]
        "cast(#{plan_expression(args[0])} as #{expression.value})"
      when :assign_coerce then "assign(#{plan_expression(args[0])} as #{expression.extra[:column][:name]})"
      when :call then plan_call(expression, args)
      when :jsonpath_function
        # @? and @@ are the silent forms, whose vars and silent flag are fixed.
        operands = expression.extra[:operator] ? args.take(2) : args
        plan_named_call("#{expression.value}#{'_silent' if expression.extra[:operator]}", operands)
      when :regex_function, :json_mutator, :json_image, :enum_function, :variadic_count, :text_builder
        plan_named_call(PLAN_CALL_NAMES.fetch(expression.value, expression.value), args)
      when :width_bucket_array then plan_named_call('width_bucket', args)
      when :datetime_format, :number_format then plan_named_call('to_char', args)
      when :json_constructor then "json(#{plan_expression(args[0])}#{' with unique keys' if expression.extra[:unique]})"
      when :date_clock then "date_clock(#{expression.value})"
      when :array then "array[#{args.map { |argument| plan_expression(argument) }.join(', ')}]"
      when :row, :composite_construct
        row = plan_named_call('row', args)
        sentinel = expression.extra[:sentinel] if expression.extra.is_a?(Hash)
        sentinel ? "(case when (#{plan_expression(args[sentinel])} is null) then NULL else #{row} end)" : row
      when :composite_literal then plan_composite(expression.value, expression.type)
      when :star then '*'
      when :case then plan_case(*args)
      when :quantified
        "#{plan_expression(args[0])} #{expression.extra[:op]} #{expression.extra[:quantifier]}(#{plan_expression(args[1])})"
      when :field then "#{plan_expression(args[0])}.field#{expression.value}"
      when :subscript
        bounds = expression.extra[:specs].map do |spec|
          next "[#{plan_expression(args[spec[:index]])}]" unless spec[:slice]
          "[#{plan_expression(args[spec[:low]]) if spec[:low]}:#{plan_expression(args[spec[:high]]) if spec[:high]}]"
        end
        plan_expression(args[0]) + bounds.join
      when :is_json
        node = expression.extra
        shape = node[:json_kind] && node[:json_kind].to_s != 'value' ? " #{node[:json_kind]}" : ''
        "(#{plan_expression(args[0])} is #{'not ' if node[:negated]}json#{shape}#{' with unique keys' if node[:unique]})"
      when :json_sql then plan_json_expression(expression)
      else raise Error.new('0A000', "resolved expression #{expression.kind} has no EXPLAIN renderer")
      end
    end

    def plan_named_call(name, args) = "#{name}(#{args.map { |argument| plan_expression(argument) }.join(', ')})"

    def plan_literal(expression)
      value = expression.value
      return 'NULL' if value.nil?
      return value ? 'true' : 'false' if value == true || value == false
      text = Types.format(value, expression.type)
      return "#{plan_string(text)}::bpchar" if expression.type == 'bpchar'
      PLAN_NUMBER_TYPES.include?(Types.base(expression.type)) && !value.is_a?(Array) ? text : plan_string(text)
    end

    # A composite constant is a row of its field constants.
    def plan_composite(value, type)
      return 'NULL' if value.nil?
      fields = @types[type].each_with_index.map do |field, index|
        item = value[index]
        next plan_composite(item, field[:type]) if @types.key?(field[:type])
        plan_literal(Expression.new(kind: :literal, type: field[:type], value: item))
      end
      "row(#{fields.join(', ')})"
    end

    # A long AND or OR chain is a deep left spine, so its text is built upward.
    def plan_connective(expression)
      operator = expression.value
      operands = []
      while expression.kind == :binary && expression.value == operator
        operands << expression.args[1]
        expression = expression.args[0]
      end
      text = '(' * operands.length + plan_expression(expression)
      operands.reverse_each { |operand| text << " #{operator} #{plan_expression(operand)})" }
      text
    end

    def plan_binary(expression, args)
      operator = expression.value
      return plan_connective(expression) if operator == 'and' || operator == 'or'

      if args.any? { |argument| argument.type.to_s.end_with?('[]') } && (name = PLAN_ARRAY_OPERATORS[operator])
        return plan_named_call(name, args)
      end
      if args.any? { |argument| Types::RANGES.key?(argument.type.to_s) } && (name = PLAN_RANGE_OPERATORS[operator])
        name = "#{name}_elem" if operator == '@>' && !Types::RANGES.key?(args[1].type.to_s)
        name = "elem_#{name}" if operator == '<@' && !Types::RANGES.key?(args[0].type.to_s)
        return plan_named_call("range_#{name}", args)
      end
      operator = '<>' if operator == '!='
      "(#{plan_expression(args[0])} #{operator} #{plan_expression(args[1])})"
    end

    def plan_call(expression, args)
      case expression.value
      when 'extract' then "extract(#{args[0].value.to_s.downcase} from #{plan_expression(args[1])})"
      when 'timezone' then "(#{plan_expression(args[1])} at time zone #{plan_expression(args[0])})"
      when 'mod' then "(#{plan_expression(args[0])} % #{plan_expression(args[1])})"
      when 'int4range', 'int8range' then plan_named_call(Types.normalize(expression.value), args)
      else plan_named_call(PLAN_CALL_NAMES.fetch(expression.value, expression.value), args)
      end
    end

    # CASE x WHEN y is written as the comparison it makes.
    def plan_case(operand, branches, fallback)
      text = +'(case'
      branches.each do |condition, value|
        test = plan_expression(condition)
        test = "(#{plan_expression(operand)} = #{test})" if operand
        text << " when #{test} then #{plan_expression(value)}"
      end
      text << " else #{fallback ? plan_expression(fallback) : 'NULL'} end)"
    end

    # A key bound's constant renders as an integer, boolean, decimal, float or text token; any other
    # value (bytea, uuid, a datetime, a host value, NULL) renders as <value>.
    def plan_bound_literal?(value)
      return true if value.is_a?(Integer) || value == true || value == false || value.is_a?(Decimal) || value.is_a?(Float)
      value.is_a?(String) && !value.is_a?(Bytea) && !value.is_a?(UUID)
    end

    def plan_string(value)
      escaped = value.to_s.gsub('\\') { '\\\\' }.gsub("'", "''").gsub("\n", '\n').gsub("\r", '\r').gsub("\t", '\t')
      "'#{escaped}'"
    end

    def plan_json_expression(expression)
      spec = expression.extra
      context = spec[:context]
      if context.kind == :literal && context.type == 'text' && context.value && context.extra&.dig(:untyped)
        begin
          context = Expression.new(kind: :literal, type: 'jsonb', value: JsonValue.parse(context.value, binary: true))
        rescue Error
          # A typed text operand is parsed only by execution, not by EXPLAIN.
        end
      end
      text = "#{spec[:kind]}(#{plan_expression(context)}, #{plan_expression(spec[:path])}"
      unless spec[:passing].empty?
        bindings = spec[:passing].map do |binding|
          name = binding[:name]
          name = SQLRender.identifier(name) unless name.match?(/\A[a-z_][a-z_0-9]*\z/)
          "#{plan_expression(binding[:expression])} as #{name}"
        end
        text << " passing #{bindings.join(', ')}"
      end
      unless spec[:kind] == :json_exists
        text << " returning #{spec[:type]}"
        if spec[:kind] == :json_query
          text << case spec[:wrapper]
          when :without then ' without array wrapper'
          when :conditional then ' with conditional array wrapper'
          else ' with unconditional array wrapper'
          end
          text << ' keep quotes on scalar string'
        end
        text << " #{plan_json_behavior(spec[:on_empty])} on empty"
      end
      text << " #{plan_json_behavior(spec[:on_error])} on error)"
    end

    def plan_json_behavior(behavior)
      behavior[:kind] == :default ? "default #{plan_expression(behavior[:expression])}" : behavior[:kind].to_s.tr('_', ' ')
    end

    def plan_mutation(statement)
      stored = table(statement[:table])
      name = stored[:local_name] || stored[:name]
      if statement[:kind] == :insert
        child = if statement[:query]
          build_query_plan(statement[:query])
        else
          expressions = (statement[:rows] || [[]]).flatten.map { |node| plan_compile(node, []) }
          count = (statement[:rows] || [[]]).length
          plan_node('Values', "rows=#{count}", count, expressions.sum { |expression| expression_work(expression) }, [], :values)
        end
        conflict = statement[:on_conflict]
        detail = conflict ? "on conflict do #{conflict[:action]}" : '-'
        plan_node("Insert #{name}", detail, child.rows, child.cost, [child], :root)
      else
        columns = table_columns(stored, statement[:alias] || name)
        predicate = statement[:where] && plan_filter(statement[:where], columns)
        begin
          previous, @native_dml_scan = @native_dml_scan, true
          child = plan_scan(stored, predicate, statement)
        ensure
          @native_dml_scan = previous
        end
        if predicate
          rows = [child.rows, estimate_predicate(stored[:rows].length, predicate)].min
          detail = @explain_options[:verbose] ? "filter=#{plan_expression(predicate)}" : "conjuncts=#{conjunctions(predicate).length}"
          child = plan_node('Filter', detail, rows, child.cost + child.rows * expression_work(predicate), [child], :filter)
        end
        detail = statement[:kind] == :update ? "sets=#{statement[:assignments].length}" : '-'
        plan_node("#{statement[:kind].to_s.capitalize} #{name}", detail, child.rows, child.cost, [child], :root)
      end
    end
  end

  Engine.prepend(QueryPlans)
end
