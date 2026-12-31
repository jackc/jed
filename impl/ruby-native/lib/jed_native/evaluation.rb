# frozen_string_literal: true

module JedNative
  # Evaluates one expression node for a row. Which method answers a node follows from what
  # compilation settled (its kind, operator and types), so the choice is made once and kept on the
  # node as its form. The methods of extension types and functions sit with their modules.
  module Evaluation
    # Nodes whose kind alone decides.
    KIND_FORMS = {
      aggregate_lane: :evaluate_aggregate_lane, host_cast: :evaluate_host_cast, host_call: :evaluate_host_call,
      host_typmod_input: :evaluate_host_typmod_input, host_typmod: :evaluate_host_typmod,
      host_conversion: :evaluate_host_conversion, domain_check: :evaluate_checked_domain,
      enum_function: :evaluate_enum_function, assign_coerce: :evaluate_assignment,
      numeric_context: :evaluate_numeric_context, variadic_count: :evaluate_variadic_count,
      composite_literal: :evaluate_composite_literal, composite_construct: :evaluate_composite_construct,
      date_clock: :evaluate_date_clock, width_bucket_array: :evaluate_width_bucket_array,
      collate: :evaluate_collate, literal: :evaluate_literal, column: :evaluate_column, outer: :evaluate_outer,
      text_builder: :evaluate_text_builder, array: :evaluate_array, initplan: :evaluate_initplan,
      query_value: :evaluate_query_value, row_query_compare: :evaluate_row_query_compare,
      quantified: :evaluate_quantified, query_membership: :evaluate_query_membership,
      view_filter: :evaluate_view_filter, datetime_format: :evaluate_datetime_format,
      number_format: :evaluate_number_format, json_image: :evaluate_json_image,
      json_constructor: :evaluate_json_constructor, is_json: :evaluate_is_json,
      json_operator: :evaluate_json_operator, json_mutator: :evaluate_json_mutator, json_sql: :evaluate_json_sql,
      jsonpath_function: :evaluate_jsonpath_function, regex_operator: :evaluate_regex, regex_function: :evaluate_regex,
      grouping: :evaluate_grouping, field: :evaluate_field, array_query: :evaluate_array_query, case: :evaluate_case,
      in: :evaluate_in, between: :evaluate_between, subquery: :evaluate_subquery, exists: :evaluate_exists
    }.freeze

    # Forms whose method already gives the finished value: the node pays for no growth, and a
    # collation it carries is put on the value there.
    FINISHED_FORMS = %i[
      evaluate_aggregate_lane evaluate_host_cast evaluate_host_call evaluate_host_typmod_input evaluate_host_typmod
      evaluate_host_conversion evaluate_checked_domain evaluate_enum_function evaluate_assignment evaluate_whole_row
      evaluate_numeric_context evaluate_variadic_count evaluate_slice evaluate_composite_literal
      evaluate_composite_construct evaluate_row evaluate_composite_null_test evaluate_date_clock evaluate_zoned_shift
      evaluate_width_bucket_array evaluate_collate evaluate_like evaluate_text_equality evaluate_text_ordering
      evaluate_host_argument evaluate_host_output evaluate_filter_conjunction evaluate_arithmetic_spine
    ].to_h { |form| [form, true] }.freeze

    # What a value still owes after its method: the size it grew to, and its collation.
    Finish = Struct.new(:form, :growth, :label)

    TRUTH_TESTS = { 'is null' => :evaluate_is_null, 'is not null' => :evaluate_is_not_null, 'is unknown' => :evaluate_is_null,
                    'is not unknown' => :evaluate_is_not_null, 'is true' => :evaluate_truth_test, 'is false' => :evaluate_truth_test,
                    'is not true' => :evaluate_truth_test, 'is not false' => :evaluate_truth_test }.freeze
    BINARY_FORMS = { 'and' => :evaluate_and, 'or' => :evaluate_or, 'is distinct from' => :evaluate_distinct,
                     'is not distinct from' => :evaluate_not_distinct, '@>' => :evaluate_array_match,
                     '<@' => :evaluate_array_match, '&&' => :evaluate_array_match }.freeze
    CALL_FORMS = { 'coalesce' => :evaluate_coalesce, 'greatest' => :evaluate_extreme, 'least' => :evaluate_extreme, 'nextval' => :evaluate_sequence_call, 'currval' => :evaluate_sequence_call,
                   'setval' => :evaluate_sequence_call, 'lastval' => :evaluate_sequence_call,
                   'length' => :evaluate_length, 'char_length' => :evaluate_length, 'character_length' => :evaluate_length,
                   'octet_length' => :evaluate_length, 'bit_length' => :evaluate_length }.freeze
    INTEGER_CALL_FORMS = { 'coalesce' => :evaluate_integer_coalesce, 'nullif' => :evaluate_integer_nullif,
                           'greatest' => :evaluate_integer_greatest, 'least' => :evaluate_integer_least }.freeze
    TEXT_EQUALITY = %w[= <> !=].freeze
    TEXT_ORDERING = %w[< <= > >=].freeze
    TEXT_MATCHES = %w[like ilike not\ like not\ ilike].freeze
    DATETIME_TYPES = %w[date timestamp timestamptz interval].freeze
    SIZED_TYPES = %w[decimal text bpchar bytea].freeze
    private_constant :KIND_FORMS, :FINISHED_FORMS, :Finish, :TRUTH_TESTS, :BINARY_FORMS, :CALL_FORMS, :INTEGER_CALL_FORMS,
                     :TEXT_EQUALITY, :TEXT_ORDERING, :TEXT_MATCHES, :DATETIME_TYPES, :SIZED_TYPES

    def evaluate(expression, row, group = nil)
      return evaluate_sliced(expression, row, group) if @native_evaluation_depth
      form = expression.form || resolve_form(expression)
      case form
      when :evaluate_column then row[expression.value]
      when :evaluate_literal then expression.value
      else __send__(form, expression, row, group)
      end
    end

    # A node with a finish, or the root of an expression evaluated on several stacks.
    def evaluate_finished(expression, row, group = nil)
      finish = expression.finish
      result = __send__(finish.form, expression, row, group)
      return nil if result.nil?
      charge_checked(LogicalMemory.payload(result, expression.type)) if finish.growth
      finish.label ? CollationRules.wrap(result, finish.label) : result
    end

    def evaluate_deep(expression, row, group = nil) = evaluate_sliced(expression, row, group)

    def evaluate_literal(expression, _row, _group = nil) = expression.value
    def evaluate_column(expression, row, _group = nil) = row[expression.value]
    def evaluate_param(expression, _row, _group = nil) = @params[expression.value]

    # A parameter read as another type than it was bound as, converted once for each run of a statement.
    def evaluate_typed_param(expression, _row, _group = nil)
      @typed_params = [@params, {}.compare_by_identity] unless @typed_params && @typed_params[0].equal?(@params)
      known = @typed_params[1]
      known.fetch(expression) { known[expression] = cast_value(@params[expression.value], expression.type) }
    end

    def evaluate_outer(expression, _row, _group = nil)
      depth, slot = expression.value
      @outer[-1 - depth][1][slot]
    end

    def evaluate_integer_cast(expression, row, group = nil)
      charge_checked
      value = evaluate(expression.args[0], row, group)
      value.nil? ? nil : Types.check_integer(value, expression.type)
    end

    def evaluate_cast(expression, row, group = nil)
      charge_checked
      operand = expression.args[0]
      runtime_cast(evaluate(operand, row, group), expression.type, operand.type)
    end

    # A cast in which no domain is checked and no session setting read.
    def evaluate_plain_cast(expression, row, group = nil)
      charge_checked
      operand = expression.args[0]
      cast_value(evaluate(operand, row, group), expression.type, source_type: operand.type)
    end

    def evaluate_integer_sign(expression, row, group = nil)
      charge_checked
      value = evaluate(expression.args[0], row, group)
      return nil if value.nil?
      Types.check_integer(expression.value == '-' ? -value : ~value, expression.type)
    end

    # Whether a scanned column is NULL is in its record, so the value stays unread.
    def evaluate_column_null_test(expression, row, group = nil)
      charge_checked
      operand = expression.args[0]
      null = row.is_a?(LoadedOnDemand) ? stored_null?(operand, row) : evaluate(operand, row, group).nil?
      null == (expression.value == 'is null')
    end

    def evaluate_is_null(expression, row, group = nil)
      charge_checked
      evaluate(expression.args[0], row, group).nil?
    end

    def evaluate_is_not_null(expression, row, group = nil)
      charge_checked
      !evaluate(expression.args[0], row, group).nil?
    end

    def evaluate_truth_test(expression, row, group = nil)
      charge_checked
      value = evaluate(expression.args[0], row, group)
      case expression.value
      when 'is true' then value == true
      when 'is false' then value == false
      when 'is not true' then value != true
      else value != false
      end
    end

    def evaluate_unary(expression, row, group = nil)
      charge_checked
      Types.unary(expression.value, evaluate(expression.args[0], row, group), type: expression.type)
    end

    def evaluate_integer_binary(expression, row, group = nil)
      charge_checked
      left, right = expression.args
      left = evaluate(left, row, group)
      integer_binary(expression, left, evaluate(right, row, group))
    end

    def evaluate_and(expression, row, group = nil)
      charge_checked
      left = evaluate(expression.args[0], row, group)
      return false if left == false
      right = evaluate(expression.args[1], row, group)
      return false if right == false
      left.nil? || right.nil? ? nil : true
    end

    def evaluate_or(expression, row, group = nil)
      charge_checked
      left = evaluate(expression.args[0], row, group)
      return true if left == true
      right = evaluate(expression.args[1], row, group)
      return true if right == true
      left.nil? || right.nil? ? nil : false
    end

    def evaluate_distinct(expression, row, group = nil)
      charge_checked
      left = evaluate(expression.args[0], row, group)
      right = evaluate(expression.args[1], row, group)
      left.nil? || right.nil? ? left != right : Types.compare(left, right) != 0
    end

    def evaluate_not_distinct(expression, row, group = nil)
      charge_checked
      left = evaluate(expression.args[0], row, group)
      right = evaluate(expression.args[1], row, group)
      left.nil? || right.nil? ? left == right : Types.compare(left, right) == 0
    end

    def evaluate_array_match(expression, row, group = nil)
      charge_checked
      left = evaluate(expression.args[0], row, group)
      right = evaluate(expression.args[1], row, group)
      array_traversal_work(left, right) if left.is_a?(ArrayValue) && right.is_a?(ArrayValue)
      Types.binary(expression.value, left, right, type: expression.type)
    end

    def evaluate_text_concat(expression, row, group = nil)
      charge_checked
      left = evaluate(expression.args[0], row, group)
      right = evaluate(expression.args[1], row, group)
      left.nil? || right.nil? ? nil : left.to_s + right.to_s
    end

    def evaluate_datetime_binary(expression, row, group = nil)
      charge_checked
      left = evaluate(expression.args[0], row, group)
      right = evaluate(expression.args[1], row, group)
      left.nil? || right.nil? ? nil : Types.datetime_binary(expression.value, left, right)
    end

    # A comparison that is one operator however large its operands are.
    def evaluate_comparison(expression, row, group = nil)
      charge_checked
      left = evaluate(expression.args[0], row, group)
      right = evaluate(expression.args[1], row, group)
      return nil if left.nil? || right.nil?
      return Types.binary(expression.value, left, right, type: expression.type) if left.is_a?(CompositeValue)
      ordered?(expression.value, Types.compare(left, right))
    end

    # What a comparison operator answers for the order of its operands, or nil for another operator.
    def ordered?(operator, order)
      case operator
      when '=' then order == 0
      when '<' then order < 0
      when '>' then order > 0
      when '<=' then order <= 0
      when '>=' then order >= 0
      when '<>', '!=' then order != 0
      end
    end

    def evaluate_binary(expression, row, group = nil)
      charge_checked
      left = evaluate(expression.args[0], row, group)
      right = evaluate(expression.args[1], row, group)
      Types.binary(expression.value, left, right, type: expression.type)
    end

    def evaluate_integer_abs(expression, row, group = nil)
      charge_checked
      operand = expression.args[0]
      value = evaluate(operand, row, group)
      value.nil? ? nil : Types.check_integer(value.abs, operand.type)
    end

    def evaluate_integer_coalesce(expression, row, group = nil)
      charge_checked
      expression.args.each do |argument|
        value = evaluate(argument, row, group)
        return Types.check_integer(value, expression.type) unless value.nil?
      end
      nil
    end

    def evaluate_integer_nullif(expression, row, group = nil)
      charge_checked
      left = evaluate(expression.args[0], row, group)
      right = evaluate(expression.args[1], row, group)
      !left.nil? && left == right ? nil : left
    end

    # Every argument is evaluated, in order. Each is compared with the best before it, which tests the meter.
    # An argument tests it where it starts, so only the last comparison needs a test of its own.
    def evaluate_integer_greatest(expression, row, group = nil)
      integer_arguments(expression, row, group).max
    end

    def evaluate_integer_least(expression, row, group = nil)
      integer_arguments(expression, row, group).min
    end

    def integer_arguments(expression, row, group)
      charge_checked
      values = expression.args.map { |argument| evaluate(argument, row, group) }
      last = values.last
      values.compact!
      guard if last && values.length > 1
      values
    end

    def evaluate_coalesce(expression, row, group = nil)
      charge_checked
      expression.args.each do |argument|
        value = evaluate(argument, row, group)
        return cast_value(value, expression.type) unless value.nil?
      end
      nil
    end

    # GREATEST and LEAST answer one of their arguments, in the type they share.
    def evaluate_extreme(expression, row, group = nil)
      charge_checked
      args = expression.args.map { |argument| evaluate(argument, row, group) }
      guard if !args.last.nil? && args.count(nil) < args.length - 1
      cast_value(Functions.call(expression.value, args, context: self, arg_types: argument_types(expression)), expression.type)
    end

    def evaluate_sequence_call(expression, row, group = nil)
      charge_checked
      args = expression.args.map { |argument| evaluate(argument, row, group) }
      case expression.value
      when 'setval' then sequence_value(args[0], 'setval', args[1], args.length < 3 || args[2])
      when 'lastval'
        raise Error.new('55000', 'no previous nextval') if @sequence_last.nil?
        @sequence_session.fetch(@sequence_last)
      else sequence_value(args[0], expression.value)
      end
    end

    # A length can be answered from a scanned row's record. One that counts characters pays for
    # the text it reads.
    def evaluate_length(expression, row, group = nil)
      if row.is_a?(LoadedOnDemand) && expression.args.length == 1
        length = stored_length(expression.value, expression.args[0], row)
        unless length.equal?(StoredMetadata::NOT_STORED)
          charge_checked
          return length
        end
      end
      charge_checked
      args = expression.args.map { |argument| evaluate(argument, row, group) }
      result = Functions.call(expression.value, args, context: self, arg_types: argument_types(expression))
      character_work(args[0], result) if result && ScalarWork::CHARACTER_COUNTS.include?(expression.value)
      result
    end

    # A character count that its row evaluates another node after (nested_checkpoints.rb).
    def evaluate_followed_length(expression, row, group = nil)
      evaluate_length(expression, row, group).tap { guard }
    end

    def evaluate_function(expression, row, group = nil)
      return aggregate(expression, group) if group && Functions.aggregate?(expression.value)
      charge_checked
      args = expression.args.map { |argument| evaluate(argument, row, group) }
      Functions.call(expression.value, args, context: self, arg_types: argument_types(expression))
    end

    def evaluate_case(expression, row, group = nil)
      charge_checked
      operand, branches, fallback = expression.args
      value = evaluate(operand, row, group) if operand
      branches.each do |condition, result|
        test = evaluate(condition, row, group)
        matches = operand ? Types.sql_equal?(value, test) : test == true
        return cast_value(evaluate(result, row, group), expression.type) if matches
      end
      cast_value(evaluate(fallback, row, group), expression.type)
    end

    def evaluate_in(expression, row, group = nil)
      charge_checked
      value = evaluate(expression.args.first, row, group)
      choices = if expression.extra[:query]
        correlated(expression.extra[:scope], row) { select(expression.extra[:query]).rows.map(&:first) }
      else
        expression.args.drop(1).map { |argument| evaluate(argument, row, group) }
      end
      answer = false
      choices.each do |item|
        equal = Types.sql_equal?(value, item)
        answer = nil if equal.nil?
        if equal
          answer = true
          break
        end
      end
      expression.extra[:negated] && !answer.nil? ? !answer : answer
    end

    def evaluate_between(expression, row, group = nil)
      charge_checked
      value, low, high = expression.args.map { |argument| evaluate(argument, row, group) }
      answer = value.nil? || low.nil? || high.nil? ? nil : Types.compare(value, low) >= 0 && Types.compare(value, high) <= 0
      expression.extra[:negated] && !answer.nil? ? !answer : answer
    end

    def evaluate_array(expression, row, group = nil)
      charge_checked unless @native_literal_container
      values = expression.args.map { |argument| evaluate(argument, row, group) }
      # Sub-arrays that are all NULL are known only by their type (array.md §11).
      if values.any?(&:nil?) && expression.args.any? { |arg| arg.type.to_s.end_with?('[]') }
        raise Error.new('2202E', 'multidimensional arrays must have matching dimensions')
      end
      cast_value(values, expression.type)
    end

    def evaluate_exists(expression, row, _group = nil)
      relation = correlated(expression.extra[:scope], row) { select(expression.value) }
      expression.extra[:negated] ? relation.rows.empty? : !relation.rows.empty?
    end

    def evaluate_subquery(expression, row, _group = nil)
      relation = correlated(expression.extra[:scope], row) { select(expression.value) }
      raise Error.new('21000', 'scalar subquery returned multiple rows') if relation.rows.length > 1
      raise Error.new('42601', 'scalar subquery must have one column') unless relation.columns.length == 1
      relation.rows.first&.first
    end

    def evaluate_unsupported(expression, _row, _group = nil)
      raise Error.new('0A000', "evaluation of #{expression.kind} is not implemented")
    end

    private

    # SQL's nesting limit is independent of the Ruby stack, so a long legal expression goes on
    # with a new one every few nodes. Order and charges are those of plain recursion.
    def evaluate_sliced(expression, row, group)
      depth = @native_evaluation_depth
      if depth && depth >= DeepStack::STACK_SLICE
        @native_evaluation_depth = 0
        begin
          return HostRegistry.on_new_stack { evaluate(expression, row, group) }
        ensure
          @native_evaluation_depth = depth
        end
      end
      form = expression.form || resolve_form(expression)
      form = settled_form(expression) if form == :evaluate_deep
      @native_evaluation_depth = (depth || 0) + 1
      begin
        __send__(form, expression, row, group)
      ensure
        @native_evaluation_depth = depth
      end
    end

    # The types of a call's arguments, kept once the node is settled, as its form is.
    def argument_types(expression)
      return expression.argument_types if expression.argument_types
      types = Functions::ArgumentTypes.new(expression.args.map(&:type))
      expression.argument_types = types if expression.form
      types
    end

    # The node's form, kept on it once its compilation is over: compilation still changes the
    # types and values of the nodes it evaluates.
    def resolve_form(expression)
      form = expression.deep_evaluation? ? :evaluate_deep : settled_form(expression)
      expression.form = form unless (@underway.compile_depth || 0).positive? || expression.frozen?
      form
    end

    def settled_form(expression)
      form = value_form(expression)
      return form if FINISHED_FORMS.key?(form)
      growth = growth?(expression)
      label = expression.collation if collatable_type?(expression.type)
      label = nil if label&.lone
      return form unless growth || label
      expression.finish = Finish.new(form, growth, label).freeze
      :evaluate_finished
    end

    def value_form(expression)
      case expression.kind
      when :param then expression.extra&.dig(:context_type) ? :evaluate_typed_param : :evaluate_param
      when :cast then cast_form(expression)
      when :unary then unary_form(expression)
      when :binary then binary_form(expression)
      when :call then call_form(expression)
      when :quantified then ValueList.any?(expression) ? :evaluate_any_equal : :evaluate_quantified
      when :row then expression.extra&.dig(:whole_row) ? :evaluate_whole_row : :evaluate_row
      when :subscript then expression.extra[:specs].any? { |spec| spec[:slice] } ? :evaluate_slice : :evaluate_subscript
      else KIND_FORMS.fetch(expression.kind, :evaluate_unsupported)
      end
    end

    def cast_form(expression)
      extra, type, operand = expression.extra, expression.type, expression.args[0]
      if extra.is_a?(Hash)
        return :evaluate_host_argument if extra[:host_argument] || extra[:unify]
        return :evaluate_host_output if extra[:host_output]
      end
      operand_cast_form(expression, type, operand.type)
    end

    # The form of a cast apart from what a host type adds to it.
    def operand_cast_form(expression, type, source)
      return :evaluate_jsonpath_cast if type == 'jsonpath'
      return :evaluate_modified_cast if expression.extra&.dig(:type_mod)
      return :evaluate_integer_cast if builtin_integer?(type) && builtin_integer?(source)
      return :evaluate_cast if type == 'timestamptz' || @types.key?(type.delete_suffix('[]')) || session_input_type?(type)
      :evaluate_plain_cast
    end

    def unary_form(expression)
      operator, operand = expression.value, expression.args[0]
      if operator == 'is null' || operator == 'is not null'
        return :evaluate_composite_null_test if @types[operand.type] || operand.type == 'record'
        return :evaluate_column_null_test if operand.kind == :column
      end
      return :evaluate_integer_sign if (operator == '-' || operator == '~') && builtin_integer?(expression.type)
      TRUTH_TESTS.fetch(operator, :evaluate_unary)
    end

    def binary_form(expression)
      operator, args = expression.value, expression.args
      return :evaluate_or_run if operator == 'or' && ValueList.of(expression)
      return :evaluate_arithmetic_spine if expression.iterative_arithmetic?
      return :evaluate_filter_conjunction if expression.filter_conjunction?
      return :evaluate_sized_binary if Resolution::COMPARISONS.include?(operator) && args.any? { |arg| host_scalar_type?(arg.type) }
      return :evaluate_integer_binary if expression.extra&.dig(:integer_kernel)
      return :evaluate_zoned_shift if (operator == '+' || operator == '-') && expression.type == 'timestamptz' && args.any? { |arg| arg.type == 'interval' }
      if args.any? { |arg| collatable_type?(arg.type) }
        return :evaluate_text_equality if TEXT_EQUALITY.include?(operator)
        return :evaluate_text_ordering if TEXT_ORDERING.include?(operator)
        return :evaluate_like if TEXT_MATCHES.include?(operator)
      end
      return :evaluate_sized_binary if ScalarWork::OPERATORS.include?(operator) && args.any? { |arg| SIZED_TYPES.include?(Types.base(arg.type)) }
      return :evaluate_text_concat if operator == '||' && args.all? { |arg| arg.type == 'text' }
      return :evaluate_bytea_concat if operator == '||' && expression.type == 'bytea'
      return :evaluate_record_comparison if Resolution::COMPARISONS.include?(operator) && record_operands?(args)
      return :evaluate_datetime_binary if (operator == '+' || operator == '-') && args.any? { |arg| DATETIME_TYPES.include?(arg.type) } &&
                                          args.all? { |arg| DATETIME_TYPES.include?(arg.type) || builtin_integer?(arg.type) }
      return :evaluate_comparison if TEXT_EQUALITY.include?(operator) || TEXT_ORDERING.include?(operator)
      BINARY_FORMS.fetch(operator, :evaluate_binary)
    end

    def call_form(expression)
      name, args = expression.value, expression.args
      return :evaluate_window_call if expression.extra && expression.extra[:over]
      return :evaluate_integer_abs if name == 'abs' && args.length == 1 && builtin_integer?(args[0].type)
      if builtin_integer?(expression.type) && args.all? { |arg| builtin_integer?(arg.type) } && (name != 'nullif' || args.length == 2)
        form = INTEGER_CALL_FORMS[name]
        return form if form
      end
      CALL_FORMS.fetch(name, :evaluate_function)
    end

    def builtin_integer?(type) = Types::INTEGER_BITS.key?(type) && !@types.key?(type)
  end
  Engine.include(Evaluation)
end
