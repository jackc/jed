# frozen_string_literal: true

module JedNative
  # Preserve authored predicates for access planning, while evaluating their
  # non-trapping, relation-local conjuncts as rows enter the join.
  module JoinPushdown
    def materialize_from(sources, joins, predicate = nil)
      rewritten = @explain_runtime_plans && @explain_rewritten_from&.[](@native_scan_statement&.object_id)
      rewritten ||= rewrite_join_inputs(sources, joins, predicate)
      rewritten ? super(*rewritten) : super
    end

    def rewrite_join_inputs(sources, joins, predicate = nil)
      return if sources.empty? || sources.length > 1 && !joins.empty?
      return if joins.any? { |item| item[:using] || item[:natural] }
      inputs = sources + joins.map { |item| item[:relation] || item[:right] }
      return if inputs.any? { |source| source[:kind] == :join_group }
      labels = inputs.filter_map { |source| source[:alias] || (source[:kind] == :table && source[:name]) }
      raise Error.new('42712', 'table name specified more than once') unless labels.uniq.length == labels.length
      analyzer = ParameterBindings.new(self, nil)
      scopes = []
      ctes, outer = @ctes.transform_values(&:columns), @outer.flat_map(&:first)
      inputs.each_with_index do |source, index|
        # Only a lateral item reads the ones before it.
        visible = source[:lateral] || source[:kind] == :function ? outer + scopes.flatten : outer
        kind = joins[index - sources.length][:kind] if index >= sources.length
        scopes << query_joined_columns(source, scopes.flatten, kind, []) { query_source_columns(source, ctes, visible, analyzer) }
      end
      scope = scopes.flatten
      offsets, offset = [], 0
      scopes.each { |columns| offsets << offset; offset += columns.length }
      nullable = Array.new(inputs.length, false)
      pushed, access = Array.new(inputs.length) { [] }, Array.new(inputs.length) { [] }
      # A dependent input has no separate scan filter. Only remove its
      # predicate if the body accepts it with this exact left prefix.
      push_lateral = lambda do |target, term|
        source = inputs[target]
        next true unless source[:lateral]
        next false unless source[:query]
        previous = @outer
        begin
          prefix = scopes.take(target).flatten
          @outer = @outer + [[prefix, Array.new(prefix.length)]]
          revised, remaining = push_into_body(source, [term], scopes[target])
          next false unless remaining.empty?
          inputs[target] = revised
          true
        ensure
          @outer = previous
        end
      end
      rewritten = joins.each_with_index.map do |item, index|
        right = sources.length + index
        residual = []
        (item[:on] ? ast_conjunctions(item[:on]) : []).each do |term|
          target = pushdown_target(term, scope, offsets, scopes)
          movable = target && !nullable[target] &&
            case item[:kind]
            when :inner then target <= right
            when :left, :left_outer then target == right
            when :right, :right_outer then target < right
            else false
            end
          if movable && push_lateral.call(target, term)
            next if inputs[target][:lateral]
            pushed[target] << term
            access[target] << term
          else
            residual << term
            bound_target = access_predicate_target(term, scope, offsets, scopes)
            eligible = bound_target && !inputs[bound_target][:lateral] && !nullable[bound_target] &&
              (item[:kind] == :inner && bound_target <= right || %i[left left_outer].include?(item[:kind]) && bound_target == right || %i[right right_outer].include?(item[:kind]) && bound_target < right)
            access[bound_target] << term if eligible
          end
        end
        case item[:kind]
        when :left, :left_outer then nullable[right] = true
        when :right, :right_outer then right.times { |i| nullable[i] = true }
        when :full, :full_outer then (0..right).each { |i| nullable[i] = true }
        end
        item.merge(on: join_conjunctions(residual))
      end
      residual = []
      (predicate ? ast_conjunctions(predicate) : []).each do |term|
        target = pushdown_target(term, scope, offsets, scopes)
        if target && !nullable[target] && push_lateral.call(target, term)
          next if inputs[target][:lateral]
          pushed[target] << term
          access[target] << term
        else
          residual << term
          # A strict bare-key WHERE can bound a nullable relation without
          # moving its residual: null extensions still face the WHERE.
          access[target] << term if target && pushdown_strict_bound?(term)
          bound_target = access_predicate_target(term, scope, offsets, scopes)
          access[bound_target] << term if bound_target && !inputs[bound_target][:lateral] && !nullable[bound_target]
        end
      end
      # A local access predicate normally omits other relations' terms.
      # Check them before permitting a host GiST probe to prune this input.
      if inputs.size > 1 && inputs.any? { |s| host_gist_source?(s) }
        all_terms = (joins.map { |j| j[:on] } + [predicate]).compact.flat_map { |node| ast_conjunctions(node) }
        unsafe = all_terms.reject { |term| metadata_expression?(term) && gist_safe_neighbor?(compile(term, scope)) }
        inputs.each_with_index do |source, index|
          next unless host_gist_source?(source)
          access[index].select! { |term| unsafe.all? { |other| term.equal?(other) } || !unsafe.include?(term) }
        end
      end
      inputs = inputs.each_with_index.map do |source, index|
        source, remaining = push_into_body(source, pushed[index], scopes[index])
        if inputs.length == 1
          residual.concat(remaining)
          remaining = []
        end
        source.merge(native_pushed_filter: join_conjunctions(remaining),
                     native_access_predicate: rejoin_conjunctions(access[index], predicate))
      end
      if inputs.length == 1 && predicate
        positions = {}.compare_by_identity
        ast_conjunctions(predicate).each_with_index { |term, index| positions[term] = index }
        residual.sort_by! { |term| positions.fetch(term, positions.length) }
      end
      rewritten = rewritten.each_with_index.map do |item, index|
        source = inputs[sources.length + index].merge(native_original_on: joins[index][:on], native_join_where: predicate,
          native_fixed_hash: inputs.length == 2,
          native_wide_outer: inputs.length > 2 && joins.any? { |edge| !%i[inner cross].include?(edge[:kind]) })
        item.merge(relation: source)
      end
      [inputs.first(sources.length), rewritten, rejoin_conjunctions(residual, predicate)]
    end

    # A nested AND charges only for the rows that reach it, so a predicate that
    # kept every term also keeps its written shape.
    def rejoin_conjunctions(terms, predicate)
      written = predicate ? ast_conjunctions(predicate) : []
      return predicate if terms.length == written.length && terms.zip(written).all? { |term, original| term.equal?(original) }
      join_conjunctions(terms)
    end

    def source_relation(source)
      scan_start = @cost if source[:native_scan_profile]
      relation = super
      source[:native_scan_profile].actual += @cost - scan_start if scan_start
      filter = source[:native_pushed_filter]
      return relation unless filter
      filter_start = @cost if source[:native_filter_profile]
      expression = compile_filter(filter, relation.columns)
      result = if @query_memory && relation.instance_variable_get(:@native_memory_owner)
        query_memory_filter(relation) { |row| evaluate(expression, row) == true }
      else
        Relation.new(columns: relation.columns, rows: relation.rows.select { |row| evaluate(expression, row) == true })
      end
      source[:native_filter_profile].actual = source[:native_scan_profile].actual + @cost - filter_start if filter_start
      result
    end

    def local_filter?(node, columns)
      return false unless node.is_a?(Hash)
      return false unless pushdown_syntax?(node)
      references = pushdown_column_nodes(node)
      return false if references.empty? || references.any? do |reference|
        columns.count { |column| column[:name] == reference[:name] && (reference[:table] ? column[:table] == reference[:table] : !column[:qualified_only]) } != 1
      end
      expression = fold_constants(compile(node, columns))
      pushdown_safe?(expression) && expression_nodes(expression).any? { |item| item.kind == :column }
    end

    private

    def host_gist_source?(source)
      source[:kind] == :table && @tables.dig(source[:name], :native_auxiliary_indexes)&.any? do |_, metadata|
        metadata[:opclasses]&.any? { |op| op[:kind] == :host }
      end
    end

    def pushdown_column_nodes(node)
      case node
      when Hash then node[:kind] == :column ? [node] : node.values.flat_map { |child| pushdown_column_nodes(child) }
      when Array then node.flat_map { |child| pushdown_column_nodes(child) }
      else []
      end
    end

    def pushdown_target(node, scope, offsets, scopes)
      return unless pushdown_syntax?(node)
      expression = fold_constants(compile(node, scope))
      return unless pushdown_safe?(expression)
      indices = expression_nodes(expression).select { |item| item.kind == :column }.map(&:value)
      return if indices.empty?
      targets = indices.map { |ordinal| offsets.each_index.find { |i| ordinal >= offsets[i] && ordinal < offsets[i] + scopes[i].length } }.uniq
      targets.first if targets.length == 1
    end

    def access_predicate_target(node, scope, offsets, scopes)
      return unless metadata_expression?(node)
      references = pushdown_column_nodes(node)
      return if references.empty?
      indices = references.map do |reference|
        matches = scope.each_index.select do |ordinal|
          column = scope[ordinal]
          column[:name] == reference[:name] && (reference[:table] ? column[:table] == reference[:table] : !column[:qualified_only])
        end
        return unless matches.length == 1
        matches.first
      end
      targets = indices.map { |ordinal| offsets.each_index.find { |i| ordinal >= offsets[i] && ordinal < offsets[i] + scopes[i].length } }.uniq
      targets.first if targets.length == 1
    end

    def pushdown_syntax?(node)
      return true unless node.is_a?(Hash)
      case node[:kind]
      when :column, :literal, :param then true
      when :binary then pushdown_syntax?(node[:left]) && pushdown_syntax?(node[:right])
      when :unary, :cast then pushdown_syntax?(node[:expr] || node[:operand])
      when :in
        !node[:query] && pushdown_syntax?(node[:expr] || node[:left]) && (node[:values] || node[:list] || []).all? { |child| pushdown_syntax?(child) }
      when :between
        [node[:expr], node[:low] || node[:lower], node[:high] || node[:upper]].all? { |child| pushdown_syntax?(child) }
      when :call then (FunctionCatalog::SAFE_FUNCTIONS.key?(node[:name]) || host_function_name?(node[:name]) || %w[substr substring regexp_like].include?(node[:name])) && (node[:args] || []).all? { |child| pushdown_syntax?(child) }
      else false
      end
    end

    def pushdown_safe?(expression)
      args = expression.args || []
      case expression.kind
      when :column, :literal, :param then true
      when :cast
        FunctionCatalog::SAFE_CASTS.include?([args.first.type, expression.type]) && pushdown_safe?(args.first)
      when :host_cast, :host_call
        expression.value.traps == false && expression.value.volatility != :volatile && args.all? { |arg| pushdown_safe?(arg) }
      when :call
        if %w[substr substring].include?(expression.value)
          length = plan_constant(args.last) if args.size == 3
          return (length.nil? || length.is_a?(Integer) && length >= 0) && args.all? { |arg| pushdown_safe?(arg) }
        end
        signatures = FunctionCatalog::SAFE_FUNCTIONS[expression.value] || []
        signatures.any? { |families| families.length == args.length && families.zip(args).all? { |family, arg| family == arg.type || family == Functions.family(arg.type) || family == 'anyrange' && Types::RANGES.key?(arg.type) } } && args.all? { |arg| pushdown_safe?(arg) }
      when :unary
        %w[not is\ null is\ not\ null].include?(expression.value) && args.all? { |arg| pushdown_safe?(arg) }
      when :binary
        if %w[like ilike not\ like not\ ilike].include?(expression.value)
          pattern = plan_constant(args.last)
          return false unless pattern.nil? || pattern.is_a?(String)
          return false if pattern && (pattern[/\\+\z/] || '').length.odd?
        elsif %w[/ %].include?(expression.value)
          return false unless pushdown_integer_divisor?(expression)
        elsif !%w[and or = != <> < <= > >= is\ distinct\ from is\ not\ distinct\ from].include?(expression.value)
          return false
        end
        if %w[< <= > >=].include?(expression.value)
          label = expression.instance_variable_get(:@native_collation)
          return false if label && label.name != 'C'
        end
        args.all? { |arg| pushdown_safe?(arg) }
      when :regex_function
        expression.value == 'regexp_like' && args.all? { |arg| pushdown_safe?(arg) } && pushdown_regex_pattern?(expression)
      when :regex_operator
        pushdown_safe?(args.first) && pushdown_regex_pattern?(expression)
      else false
      end
    end

    PUSHDOWN_INTEGER_TYPES = %w[i16 i32 i64].freeze

    # planner.md §3.5: integer / and % trap only on a zero divisor (22012) and
    # on MIN / -1 (22003); a plan-time divisor that is NULL or an integer
    # outside {0, -1} proves neither can happen.
    def pushdown_integer_divisor?(expression)
      return false unless PUSHDOWN_INTEGER_TYPES.include?(expression.type) &&
        expression.args.all? { |arg| PUSHDOWN_INTEGER_TYPES.include?(arg.type) }
      divisor = plan_constant(expression.args[1])
      divisor.nil? || (divisor.is_a?(Integer) && divisor != 0 && divisor != -1)
    end

    # planner.md §3.5: a regex match traps only when its pattern fails to
    # compile. A constant pattern compiled at resolve; a case-sensitive
    # plan-time pattern compiles now (unmetered); a NULL one never runs. A
    # case-insensitive parameter pattern is never proven (its fold reads the
    # Environment's casing table).
    def pushdown_regex_pattern?(expression)
      return true if expression.extra[:program]
      operand = expression.args[1]
      if expression.extra[:similar] && operand.kind == :call && operand.value == 'similar_to_escape'
        pattern, escape = operand.args.map { |arg| plan_constant(arg) }
        return false if pattern == :unknown || escape == :unknown
        return true if pattern.nil?
        Similar.compile(Similar.translate(pattern, escape))
        return true
      end
      pattern = plan_constant(operand)
      flags = expression.kind == :regex_function && expression.args[2] ? plan_constant(expression.args[2]) : expression.extra[:flags] || ''
      return true if pattern.nil? || flags.nil?
      return false unless pattern.is_a?(String) && flags == ''
      expression.extra[:similar] ? Similar.compile(pattern) : RegexProgram.new(pattern)
      true
    rescue Error
      false
    end

    def pushdown_strict_bound?(node)
      node[:kind] == :binary && %w[= < <= > >=].include?(node[:op]) &&
        [node[:left], node[:right]].any? { |arg| arg[:kind] == :column } &&
        [node[:left], node[:right]].any? { |arg| %i[literal param].include?(arg[:kind]) }
    end
  end

  Engine.prepend(JoinPushdown)
end
