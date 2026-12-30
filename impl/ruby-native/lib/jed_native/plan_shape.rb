# frozen_string_literal: true

module JedNative
  # What the planner needs to know about one resolved expression node. Compiled
  # expressions spell the same construct several ways (a NOT LIKE is one node, a
  # NOT IN two; an array and a range containment share an operator); a shape
  # names the construct once. Operands stay Expressions, so a plan keeps the
  # exact nodes execution evaluates.
  class PlanShape
    COMPARISONS = { '=' => '=', '<>' => '<>', '!=' => '<>', '<' => '<', '<=' => '<=', '>' => '>', '>=' => '>=' }.freeze
    FLIPPED = { '=' => '=', '<>' => '<>', '<' => '>', '<=' => '>=', '>' => '<', '>=' => '<=' }.freeze
    ARRAY_FUNCTIONS = { '@>' => 'contains', '<@' => 'contained_by', '&&' => 'overlaps' }.freeze
    LIKES = { 'like' => [false, false], 'not like' => [true, false], 'ilike' => [false, true], 'not ilike' => [true, true] }.freeze
    BOOLEAN_TESTS = ['is true', 'is false', 'is unknown', 'is not true', 'is not false', 'is not unknown'].freeze
    ARITHMETIC = %w[+ - * / %].freeze

    attr_reader :kind, :op, :lhs, :rhs, :args, :value, :type
    attr_accessor :negated, :insensitive, :all, :level

    def initialize(kind, type, op: nil, lhs: nil, rhs: nil, args: nil, value: nil)
      @kind = kind
      @type = type
      @op = op
      @lhs = bare(lhs)
      @rhs = bare(rhs)
      @args = args
      @value = value
    end

    def index = @value

    # COLLATE labels a comparison, which already carries the label.
    def bare(node)
      node = node.args[0] while node.is_a?(Expression) && node.kind == :collate
      node
    end

    def self.of(node)
      args = node.args || []
      case node.kind
      when :literal
        return new(:null, node.type) if node.value.nil?

        # An untyped integer beside a decimal stays an integer constant.
        type = node.extra.is_a?(Hash) && node.extra[:native_integer_bound] ? 'i64' : node.type
        new(:const, type, value: node.value)
      when :column then new(:column, node.type, value: node.value)
      when :param
        # `$1::type` stays a conversion that no key bound or statistic reads,
        # unless a cast of a value to its own type is the value.
        return new(:param, node.type, value: node.value) unless node.extra.is_a?(Hash) && node.extra[:explicit_cast] && !node.extra[:bare_identity]

        new(:cast, node.type)
      when :outer
        shape = new(node.extra.is_a?(Hash) && node.extra[:native_sibling] ? :sibling : :outer, node.type, value: node.value[1])
        shape.level = node.value[0]
        shape
      when :binary then of_binary(node, args)
      when :row_query_compare then new(:compare, node.type, op: COMPARISONS[node.value], lhs: args[0], rhs: args[1])
      when :unary then of_unary(node, args)
      when :regex_operator
        shape = new(:regex, node.type, lhs: args[0], rhs: args[1], op: node.value)
        shape.negated = node.value.to_s.start_with?('!')
        shape.insensitive = node.value.to_s.end_with?('*')
        shape
      when :json_operator then of_json(node, args)
      when :jsonpath_function
        node.extra.is_a?(Hash) && node.extra[:operator] ? new(:json_path, node.type, op: node.value, args: args.take(2)) : new(:call, node.type, op: node.value, args: args)
      when :quantified
        shape = new(:quantified, node.type, op: COMPARISONS[node.extra[:op]] || node.extra[:op], lhs: args[0], rhs: args[1])
        shape.all = node.extra[:quantifier] == 'all'
        shape
      when :array then new(args.any? { |arg| arg.type.to_s.end_with?('[]') } ? :nested_array : :array, node.type, args: args)
      when :query_membership
        shape = new(node.extra[:correlated] ? :subquery : :initplan, node.type, op: node.extra[:quantified] ? COMPARISONS[node.extra[:op]] || node.extra[:op] : '=',
                    lhs: args[0], value: node.extra[:quantified] ? :quantified : :in)
        shape.negated = !!node.extra[:negated]
        shape.all = node.extra[:quantified] && node.extra[:quantifier] == 'all'
        shape
      when :query_value, :initplan
        shape = new(node.kind == :initplan || !node.extra[:correlated] ? :initplan : :subquery, node.type, value: node.extra[:query_kind])
        shape.negated = !!node.extra[:negated]
        shape
      when :host_call then new(:host_call, node.type, op: node.extra.is_a?(Hash) ? node.extra[:operator] : nil, args: args, value: node.value)
      when :call, :host_window then new(:call, node.type, op: node.value, args: args)
      when :case then new(:case, node.type, args: args)
      when :cast then new(:cast, node.type, lhs: args[0])
      when :date_clock then new(:clock, node.type)
      when :numeric_context, :aggregate_lane, :collate then of(args[0])
      else new(:other, node.type, args: args)
      end
    end

    def self.of_binary(node, args)
      operator = node.value
      lhs, rhs = args
      return new(node.instance_variable_get(:@native_in_list) ? :in_list : :or, node.type, lhs: lhs, rhs: rhs) if operator == 'or'
      return new(:and, node.type, lhs: lhs, rhs: rhs) if operator == 'and'
      return new(:compare, node.type, op: COMPARISONS[operator], lhs: lhs, rhs: rhs) if COMPARISONS.key?(operator)

      if operator == 'is distinct from' || operator == 'is not distinct from'
        shape = new(:distinct, node.type, lhs: lhs, rhs: rhs)
        shape.negated = operator == 'is not distinct from'
        return shape
      end
      if (negated, insensitive = LIKES[operator]) && !negated.nil?
        shape = new(:like, node.type, lhs: lhs, rhs: rhs)
        shape.negated = negated
        shape.insensitive = insensitive
        return shape
      end
      if ARRAY_FUNCTIONS.key?(operator) && args.any? { |arg| arg.type.to_s.end_with?('[]') }
        return new(:array_function, node.type, op: ARRAY_FUNCTIONS[operator], lhs: lhs, rhs: rhs, args: args)
      end
      return new(:range_operator, node.type, op: operator, lhs: lhs, rhs: rhs, args: args) if ARRAY_FUNCTIONS.key?(operator)
      return new(:arithmetic, node.type, op: operator, lhs: lhs, rhs: rhs) if ARITHMETIC.include?(operator)

      new(:other, node.type, op: operator, args: args)
    end
    private_class_method :of_binary

    def self.of_unary(node, args)
      case node.value
      when 'not' then new(:not, node.type, lhs: args[0])
      when 'is null', 'is not null'
        shape = new(:is_null, node.type, lhs: args[0])
        shape.negated = node.value == 'is not null'
        shape
      when *BOOLEAN_TESTS then new(:boolean_test, node.type, op: node.value, lhs: args[0])
      else new(:other, node.type, op: node.value, args: args)
      end
    end
    private_class_method :of_unary

    def self.of_json(node, args)
      case node.value
      when '@>' then new(:json_contains, node.type, lhs: args[0], rhs: args[1])
      when '<@' then new(:json_contains, node.type, lhs: args[1], rhs: args[0])
      when '?', '?|', '?&' then new(:json_key, node.type, op: node.value, lhs: args[0], rhs: args[1])
      else new(:other, node.type, op: node.value, args: args)
      end
    end
    private_class_method :of_json
  end
end
