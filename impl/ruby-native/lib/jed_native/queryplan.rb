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

    private

    def explain_query(statement)
      inner = statement[:statement]
      validate_cte_structure(inner, true)
      old_types, old_active = @native_binding_types, @native_binding_active
      binding = ParameterBindings.new(self, inner).resolve
      if statement[:analyze] || !@params.empty?
        @params = binding.admit(@params)
      end
      @native_binding_types, @native_binding_active = binding.types, true
      planner = QueryPlanner.new(self, @params)
      plan, lines = planner.explain(inner, verbose: !!statement[:verbose])
      lane = planner.lane(inner, plan)
      root = analyze_plan(inner, plan, lines) if statement[:analyze]
      explain_result(statement, lines, lane, root)
    ensure
      @native_binding_types, @native_binding_active = old_types, old_active
    end

    # Runs the statement of a rendered plan and measures the plan's lines with
    # it. Answers the measurement of the row above them.
    def analyze_plan(statement, plan, lines)
      before = @cost
      lifetime = @session_cost.total
      profile = PlanProfile.new { @session_cost.total }
      result = analyzed(plan, profile) { drained_result(statement) { dispatch(statement) } }
      total = @session_cost.total - lifetime
      # What the statement did not pay itself is EXPLAIN's own cost.
      @cost = before
      rows = result.rows.empty? ? result.rows_affected.to_i : result.rows.length
      profile.measure(lines, total, rows).each_with_index { |measured, index| lines[index].measured = measured }
      PlanProfile::Measurement.new(total, rows, rows, -1, 1, -1, -1)
    end

    def explain_result(statement, lines, lane, analyzed)
      # Rendering is already complete. Its outcome meter records rows without
      # another execution checkpoint; a ceiling is checked when work starts.
      count = lines.length + (analyzed ? 1 : 0)
      @cost = [MAX_ESTIMATE, @cost + count].min
      @session_cost.total = [MAX_ESTIMATE, @session_cost.total + count].min
      columns, types = explain_columns(statement)
      rows = lines.map { |line| explain_row(statement, line.depth + (analyzed ? 1 : 0), line.node, line.detail, line.estimate, line.measured, lane) }
      rows.unshift(explain_row(statement, 0, 'Analyze', "cost=#{analyzed.cost} rows=#{analyzed.actual_rows}", lines.first.estimate, analyzed, lane)) if analyzed
      Result.new(columns: columns, column_types: types, rows: rows)
    end

    VERBOSE_COUNTS = %w[actual_rows input_rows rows_removed loops hash_build_rows hash_probe_rows].freeze

    def explain_columns(options)
      columns, types = %w[depth node detail], %w[i32 text text]
      counts = []
      counts.concat(%w[est_rows est_cost]) if options[:costs]
      counts << 'actual_cost' if options[:analyze]
      counts.concat(VERBOSE_COUNTS) if options[:analyze] && options[:verbose]
      columns += counts
      types += ['i64'] * counts.length
      options[:lane] ? [columns << 'lane', types << 'text'] : [columns, types]
    end

    def explain_row(options, depth, node, detail, estimate, measured, lane)
      row = [depth, node, detail]
      row.push(estimate.rows, estimate.cost) if options[:costs]
      if options[:analyze]
        row << measured.cost
        row.concat(measured.to_a.drop(1)) if options[:verbose]
      end
      row << lane if options[:lane]
      row
    end

    def plan_constant(expression)
      return :unknown unless expression
      return expression.value if expression.kind == :literal
      if expression.kind == :param && expression.value < @params.length
        @query_planner&.reads_value(expression.value)
        value = @params[expression.value]
        return expression.extra&.dig(:explicit_cast) ? cast_value(value, expression.type) : value
      end
      if expression.kind == :cast && expression.args.first.kind == :literal
        return cast_value(expression.args.first.value, expression.type)
      end
      :unknown
    end

    def expression_nodes(expression)
      return expression.flat_map { |part| expression_nodes(part) } if expression.is_a?(Array)
      return [] unless expression.is_a?(Expression)
      [expression] + (expression.args || []).flat_map { |argument| expression_nodes(argument) }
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

  end

  Engine.prepend(QueryPlans)
end
