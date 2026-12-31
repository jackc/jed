# frozen_string_literal: true

module JedNative
  # Plan-time constant folding (planner.md §3.7). A resolved expression's
  # admitted interior node whose every operand is already a constant of the
  # fold domain is evaluated once by the ordinary evaluator, under a fresh
  # 10000-unit meter that is not charged to the statement, and replaced by a
  # literal. A failing evaluation leaves the node as written. AND/OR then drop
  # a constant operand that cannot change the value.
  module ConstantFolding
    FOLD_COST_LIMIT = 10_000
    FOLD_SCALARS = %w[i16 i32 i64 decimal f32 f64 boolean text bytea uuid date timestamp interval].freeze
    # A bpchar constant is an operand, though no fold produces one.
    FOLD_OPERANDS = (FOLD_SCALARS + %w[bpchar]).freeze
    # Text → date / timestamp / interval parses the clock-relative specials (date.md §6).
    FOLD_CLOCK_TARGETS = %w[date timestamp interval].freeze
    # A cast between two of these is a conversion of its own, never folded.
    FOLD_DATETIMES = %w[date time timestamp timestamptz].freeze
    FOLD_LIKE = ['like', 'ilike', 'not like', 'not ilike'].freeze
    # The output-size bound on a folded function call's payload (planner.md §3.7).
    FOLD_MAX_CALL_BYTES = 1024
    FOLD_ARITHMETIC = (%w[+ - * / %] + Bitwise::OPERATORS).freeze
    FOLD_COMPARISONS = %w[= <> != < <= > >= is\ distinct\ from is\ not\ distinct\ from].freeze
    FOLD_UNARY = ['-', '~', 'not', 'is null', 'is not null'].freeze
    FOLD_CALLS = %w[coalesce greatest least].freeze
    FOLD_STACK_SLICE = 32

    def fold_constants(expression)
      return expression unless expression.is_a?(Expression)
      fold_node(expression)
    end

    # The AST children a folded node still evaluates, or nil when the node is
    # not a CASE / COALESCE / AND / OR that folding prunes. The touched-set
    # walk reads statement ASTs, so it mirrors the resolved tree's pruning.
    def fold_surviving_nodes(node)
      case node[:kind]
      when :case
        return nil if node[:operand]
        survivors = []
        node[:branches].each do |branch|
          condition, result = branch.is_a?(Array) ? branch : [branch[:when], branch[:then]]
          value = fold_ast_constant(condition)
          next if value == false || value.nil?
          if value == true
            survivors << result
            return survivors
          end
          survivors.push(condition, result)
        end
        survivors << node[:else]
        survivors
      when :call
        return nil unless node[:name].to_s.downcase == 'coalesce'
        survivors = []
        (node[:args] || []).each do |argument|
          value = fold_ast_constant(argument)
          next if value.nil?
          survivors << argument
          return survivors unless value == :unknown
        end
        survivors
      when :binary
        op = node[:op].to_s.downcase
        return nil unless op == 'and' || op == 'or'
        left = fold_ast_constant(node[:left])
        return nil unless left == true || left == false
        left == (op == 'or') ? [] : [node[:right]]
      when :in
        # A flat IN list folds as its left-deep chain of `x = v` (OR) or
        # `x <> v` (AND, NOT IN): a constant prefix decides or drops arms.
        values = node[:values]
        return nil if node[:query] || !values.is_a?(Array) || values.empty?
        stop = !node[:negated]
        values.each_with_index do |value, index|
          folded = fold_ast_constant({ kind: :binary, op: node[:negated] ? '<>' : '=', left: node[:expr], right: value })
          return [] if folded == stop
          next if folded == !stop && index < values.length - 1
          return [] if folded == !stop
          return index.zero? ? nil : [node[:expr]] + values[index..]
        end
        nil
      end
    end

    private

    FOLD_AST_OPAQUE = %i[column subquery exists param star outer].freeze

    # A column-free, query-free AST subtree's folded value, or :unknown.
    def fold_ast_constant(node)
      return :unknown unless node.is_a?(Hash) && fold_ast_closed?(node)
      folded = fold_constants(compile(node, []))
      fold_constant?(folded) ? folded.value : :unknown
    rescue StandardError
      :unknown
    end

    # An explicit stack: a cursor types its statement on a fiber's small stack.
    def fold_ast_closed?(node)
      stack = [node]
      until stack.empty?
        current = stack.pop
        case current
        when Hash
          return false if FOLD_AST_OPAQUE.include?(current[:kind]) || current.key?(:query)
          current.each_value { |child| stack.push(child) if child.is_a?(Hash) || child.is_a?(Array) }
        when Array then current.each { |child| stack.push(child) if child.is_a?(Hash) || child.is_a?(Array) }
        end
      end
      true
    end

    # Long legal trees fold on fresh VM stacks, as compile does (DeepStack).
    def fold_node(expression)
      depth = @underway.fold_depth || 0
      if depth >= FOLD_STACK_SLICE
        @underway.fold_depth = 0
        return Fiber.new { fold_node(expression) }.resume
      end
      @underway.fold_depth = depth + 1
      fold_tree(expression)
    ensure
      @underway.fold_depth = depth
    end

    def fold_tree(expression)
      case expression.kind
      when :subquery, :exists, :literal, :column, :param, :outer, :grouping
        return expression
      when :call
        # Aggregate and window inputs are evaluated by their own operators.
        return expression if expression.extra&.dig(:over) || Functions.aggregate?(expression.value)
      end
      return fold_json(expression) if expression.kind == :json_sql
      fold_children(expression)
      if fold_admitted?(expression) && fold_operands_constant?(expression)
        folded = fold_evaluate(expression)
        return folded if folded
      end
      expression = fold_connective(expression)
      fold_prune_arms(expression)
    end

    def fold_children(expression)
      args = expression.args
      return unless args.is_a?(Array)
      if expression.kind == :case
        operand, branches, fallback = args
        args[0] = fold_node(operand) if operand.is_a?(Expression)
        if branches.is_a?(Array)
          branches.each_with_index do |branch, index|
            next unless branch.is_a?(Array)
            branches[index] = branch.map { |part| part.is_a?(Expression) ? fold_node(part) : part }
          end
        end
        args[2] = fold_node(fallback) if fallback.is_a?(Expression)
        return
      end
      args.each_with_index do |argument, index|
        args[index] = fold_node(argument) if argument.is_a?(Expression)
      end
    end

    # A SQL/JSON function's operands and DEFAULT behaviors live in its spec;
    # its args mirror the context, path and PASSING expressions.
    def fold_json(expression)
      spec = expression.extra
      return expression unless spec.is_a?(Hash)
      spec[:context] = fold_node(spec[:context]) if spec[:context].is_a?(Expression)
      spec[:path] = fold_node(spec[:path]) if spec[:path].is_a?(Expression)
      (spec[:passing] || []).each { |binding| binding[:expression] = fold_node(binding[:expression]) if binding[:expression].is_a?(Expression) }
      [spec[:on_empty], spec[:on_error]].each do |behavior|
        behavior[:expression] = fold_node(behavior[:expression]) if behavior.is_a?(Hash) && behavior[:expression].is_a?(Expression)
      end
      expression.args = [spec[:context], spec[:path]] + (spec[:passing] || []).map { |binding| binding[:expression] }
      expression
    end

    def fold_admitted?(expression)
      case expression.kind
      when :cast
        type = expression.type.to_s
        source = expression.args&.first&.type.to_s
        !type.end_with?(']') && !Types::RANGES.key?(type) && [type, source].none? { |name| @types.key?(name) || enum_type(name) } && !source.end_with?(']') &&
          !(type == 'timestamptz' && %w[text bpchar].include?(source)) &&
          !(type != source && FOLD_DATETIMES.include?(type) && FOLD_DATETIMES.include?(source)) &&
          !(source == 'interval' && type == 'time' || source == 'time' && type == 'interval' || type == 'time' && %w[text bpchar].include?(source))
      when :unary then FOLD_UNARY.include?(expression.value)
      when :binary
        expression.value == '||' && %w[text bytea].include?(expression.type) ||
          FOLD_ARITHMETIC.include?(expression.value) && expression.args.none? { |a| Types::RANGES.key?(a.type) } ||
          FOLD_COMPARISONS.include?(expression.value) ||
          FOLD_LIKE.include?(expression.value) || expression.value == 'and' || expression.value == 'or'
      when :case, :array, :width_bucket_array, :variadic_count, :number_format, :numeric_context then true
      when :datetime_format then expression.args.first.type != 'timestamptz'
      when :call then FOLD_CALLS.include?(expression.value) || fold_safe_function?(expression)
      else false
      end
    end

    # planner.md §3.7. Volatility controls folding. A trapping call can
    # still fold if evaluation succeeds without reserving scalar memory.
    def fold_safe_function?(expression)
      name = expression.value
      return false if expression.extra&.dig(:over) || expression.extra&.dig(:filter_expr) || expression.extra&.dig(:array_operator)
      return true if %w[num_nulls num_nonnulls].include?(name)
      return false if name.start_with?('regexp_') || expression.args.any? { |a| Types::RANGES.key?(a.type) } || %w[timezone extract nullif].include?(name)
      return true if %w[div gcd lcm mod width_bucket].include?(name)
      return expression.args.none? { |a| a.type == 'timestamptz' } if name == 'date_trunc'
      rows = FunctionCatalog::VOLATILITY[name]
      return false unless rows
      matching = rows.select { |families, _| families.length == expression.args.length }
      resolved = matching.select do |families, _|
        families.zip(expression.args).all? do |family, arg|
          family == arg.type || family == Functions.family(arg.type) || family.start_with?('any')
        end
      end
      matching = resolved unless resolved.empty?
      (matching.empty? ? rows : matching).all? { |_, volatility| volatility == 'immutable' }
    end

    def fold_operands_constant?(expression)
      if expression.kind == :binary && (expression.value == '-' || FOLD_COMPARISONS.include?(expression.value))
        # Resolved instants compare and subtract as UTC microseconds. A cast
        # that still needs a session zone cannot enter this exception.
        return true if expression.args.all? do |arg|
          arg.kind == :literal && arg.type == 'timestamptz' && !arg.value.nil? && !arg.extra&.dig(:subquery_origin)
        end
      end
      if expression.kind == :cast
        source = expression.args.first
        return true if expression.type == 'interval' && source.kind == :literal && source.value.nil? && !source.extra&.dig(:subquery_origin)
        return false if %w[text bpchar unknown].include?(source&.type.to_s) && FOLD_CLOCK_TARGETS.include?(expression.type.to_s)
      end
      if expression.kind == :case
        operand, branches, fallback = expression.args
        return false if operand && !fold_constant?(operand)
        return false unless branches.all? { |condition, value| fold_constant?(condition) && fold_constant?(value) }
        return fold_constant?(fallback)
      end
      (expression.args || []).all? { |argument| fold_constant?(argument) || bare_json_argument?(expression, argument) }
    end

    # An argument written as a bare string is a text constant until the call reads it.
    def bare_json_argument?(expression, argument)
      expression.kind == :call && argument.is_a?(Expression) && argument.kind == :literal && %w[json jsonb].include?(argument.type) && argument.extra&.dig(:untyped)
    end

    # An independent subquery's value is a literal only to execution; it is
    # never a plan-time constant (planner.md §3.7). A bpchar constant is an
    # operand, though no node folds to one.
    def fold_constant?(expression)
      expression = expression.args.first while expression.is_a?(Expression) && expression.kind == :collate
      expression.is_a?(Expression) && expression.kind == :literal && !expression.extra&.dig(:subquery_origin) &&
        (FOLD_OPERANDS.include?(expression.type) || fold_value?(expression.value, expression.type))
    end

    def fold_value?(value, type)
      return true if value.nil?
      type = type.to_s
      return value.is_a?(String) if type == 'unknown'
      return FOLD_SCALARS.include?(type) unless type.end_with?('[]')
      element = type[0...-2]
      return false unless value.is_a?(Array) && value.none? { |item| item.is_a?(Array) }
      # NULL is in the domain whatever its type.
      FOLD_SCALARS.include?(element) || value.all?(&:nil?)
    end

    def fold_evaluate(expression)
      saved = [@cost, @session_cost, @max_cost, @lifetime_max_cost, @scalar_bytes, @host_batch_source_charges]
      # The plan-time meter is private: no session or host batch sees it.
      @host_batch_source_charges = nil
      @cost = 0
      @session_cost = Meter::SessionCost.new(0)
      @scalar_bytes = 0
      @max_cost = FOLD_COST_LIMIT
      @lifetime_max_cost = 0
      value = evaluate(expression, nil)
      return nil unless @scalar_bytes.zero? && fold_value?(value, expression.type)
      call = %i[host_call host_cast datetime_format number_format].include?(expression.kind) || expression.kind == :binary && expression.value == '||' ||
             expression.kind == :call && fold_safe_function?(expression)
      return nil if call &&
                    LogicalMemory.payload(value, expression.type) > FOLD_MAX_CALL_BYTES
      folded = Expression.new(kind: :literal, type: expression.type, value: value, extra: { folded: true, folded_from: expression })
      # An integer in a decimal slot stays an integer constant.
      folded.extra[:native_integer_bound] = true if expression.kind == :numeric_context
      label = expression.instance_variable_get(:@native_collation)
      folded.collation = label if label
      folded
    rescue StandardError
      nil
    ensure
      @cost, @session_cost, @max_cost, @lifetime_max_cost, @scalar_bytes, @host_batch_source_charges = saved
    end

    # TRUE decides OR and FALSE decides AND. A deciding left operand replaces
    # the connective; a non-deciding left operand leaves the right one; a right
    # operand that is the identity leaves the left one.
    def fold_connective(expression)
      return expression unless expression.kind == :binary && (expression.value == 'and' || expression.value == 'or')
      decides = expression.value == 'or'
      left, right = expression.args
      if fold_boolean_constant?(left)
        if left.value == decides
          fold_refund_subqueries(right)
          return Expression.new(kind: :literal, type: 'boolean', value: decides, extra: { folded: true })
        end
        return fold_kept_operand(right)
      end
      return fold_kept_operand(left) if fold_boolean_constant?(right) && right.value != decides
      expression
    end

    # An untyped operand was boolean beside the connective.
    def fold_kept_operand(operand)
      operand.type == 'boolean' ? operand : operand.dup.tap { |copy| copy.type = 'boolean' }
    end

    # An independent subquery in a dropped operand would not have run (§3.7);
    # this core hoists it while resolving, so its charge is returned.
    def fold_refund_subqueries(expression)
      pending = [expression]
      until pending.empty?
        current = pending.pop
        case current
        when Array then pending.concat(current)
        when Expression
          if current.kind == :literal && (cost = current.extra&.dig(:subquery_cost)).to_i.positive?
            @cost -= cost
            @session_cost.total -= cost
            current.extra[:subquery_cost] = 0
          end
          pending.concat(current.args) if current.args.is_a?(Array)
        end
      end
    end

    # CASE / COALESCE arm pruning (planner.md §3.7). A CASE drops each arm whose
    # condition is a constant FALSE or NULL, and the first constant TRUE arm
    # becomes its ELSE; a COALESCE drops each constant NULL and ends at its
    # first non-NULL constant. A node of type decimal is left as written.
    def fold_prune_arms(expression)
      return expression if expression.type.to_s == 'decimal'
      if expression.kind == :case
        operand, branches, fallback = expression.args
        return expression if operand && !fold_constant?(operand)
        kept = []
        ended = nil
        branches.each do |condition, result|
          decided = fold_arm_condition(operand, condition)
          case decided
          when :unknown then kept << [condition, result]
          when true
            ended = result
            break
          end
        end
        fallback = ended if ended
        return fold_with_type(expression, fallback) if kept.empty?
        return expression if kept.length == branches.length && !ended
        expression.args = [operand, kept, fallback]
        expression
      elsif expression.kind == :call && expression.value == 'coalesce' && !expression.extra&.dig(:over)
        kept = []
        expression.args.each do |argument|
          next if fold_constant?(argument) && argument.value.nil?
          kept << argument
          break if fold_constant?(argument)
        end
        return fold_with_type(expression, Expression.new(kind: :literal, type: expression.type, value: nil, extra: { folded: true })) if kept.empty?
        return fold_with_type(expression, kept.first) if kept.length == 1
        return expression if kept.length == expression.args.length
        expression.args = kept
        expression
      else
        expression
      end
    end

    # true / false (or NULL) / :unknown for one CASE arm's condition.
    def fold_arm_condition(operand, condition)
      return :unknown unless fold_constant?(condition)
      if operand
        return false if operand.value.nil? || condition.value.nil?
        test = Expression.new(kind: :binary, type: 'boolean', value: '=', args: [operand, condition])
        folded = fold_evaluate(test)
        return :unknown unless folded
        return folded.value == true
      end
      condition.value == true
    end

    # A pruned node's lone survivor stands in for it only where its value is
    # the node's own: the same type, an integer width, or a literal cast now.
    def fold_with_type(expression, survivor)
      type = expression.type.to_s
      # A ROW constructor assigns to a composite where a CASE/COALESCE of records does not (42846).
      return survivor.dup.tap { |copy| copy.extra = (copy.extra || {}).merge(pruned_arm: true) } if survivor.kind == :row || survivor.kind == :array && survivor.type == 'record[]'
      return survivor if survivor.type.to_s == type
      if survivor.kind == :literal && fold_constant?(survivor)
        value = survivor.value.nil? ? nil : cast_value(survivor.value, type)
        return Expression.new(kind: :literal, type: type, value: value, extra: { folded: true }) if fold_value?(value, type)
        return expression
      end
      integers = %w[i16 i32 i64]
      return survivor.dup.tap { |copy| copy.type = type } if integers.include?(type) && integers.include?(survivor.type.to_s)
      # A subquery whose column has no type is NULL in any type.
      return survivor.dup.tap { |copy| copy.type = type } if survivor.type.to_s == 'unknown'
      expression
    rescue StandardError
      expression
    end

    def fold_boolean_constant?(expression)
      expression.kind == :literal && !expression.extra&.dig(:subquery_origin) && (expression.value == true || expression.value == false)
    end
  end
  Engine.include(ConstantFolding)
end
