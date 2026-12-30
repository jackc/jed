# frozen_string_literal: true

require_relative 'plan_shape'

module JedNative
  # Collect into one fresh result instead of building and concatenating arrays
  # at every node. Expression identity, duplicates and traversal order survive.
  module ExpressionWalks
    EMPTY_ARGS = [].freeze

    def aggregate_expr?(expression)
      pending = [expression]
      until pending.empty?
        current = pending.pop
        # A CASE holds its branches as nested pairs.
        next pending.concat(current) if current.is_a?(Array)
        next unless current.is_a?(Expression)
        return true if current.kind == :call && Functions.aggregate?(current.value) && !current.extra&.dig(:over)
        return true if current.extra.is_a?(Hash) && current.extra[:over] && local_aggregate?(current.extra[:over])
        pending.concat(current.args || [])
      end
      false
    end

    private

    def expression_nodes(expression)
      return super if @native_expression_walks_disabled ||
        expression.is_a?(Array) && !expression.instance_of?(Array) ||
        expression.is_a?(Expression) && !expression.instance_of?(Expression)
      nodes = []
      append_expression_nodes(expression, nodes)
      nodes
    end

    def append_expression_nodes(expression, nodes)
      pending = [expression]
      until pending.empty?
        current = pending.pop
        if current.instance_of?(Expression)
          nodes << current
          args = current.args || EMPTY_ARGS
          if args.instance_of?(Array)
            pending.concat(args.reverse)
          else
            nodes.concat(args.flat_map { |argument| expression_nodes(argument) })
          end
        elsif current.instance_of?(Array)
          pending.concat(current.reverse)
        elsif current.is_a?(Expression) || current.is_a?(Array)
          nodes.concat(expression_nodes(current))
        end
      end
    end

    def conjunctions(expression)
      return super if @native_expression_walks_disabled || !expression.instance_of?(Expression)
      return [expression] unless expression.kind == :binary && expression.value == 'and'
      terms = []
      append_conjunctions(expression, terms)
      terms
    end

    def append_conjunctions(expression, terms)
      if !expression.instance_of?(Expression)
        terms.concat(conjunctions(expression))
      elsif expression.kind == :binary && expression.value == 'and'
        args = expression.args
        if args.instance_of?(Array)
          args.each { |argument| append_conjunctions(argument, terms) }
        else
          terms.concat(args.flat_map { |argument| conjunctions(argument) })
        end
      else
        terms << expression
      end
    end

    def same_key_expression?(left, right)
      return super if @native_expression_walks_disabled
      return false unless left.is_a?(Expression) && right.is_a?(Expression)
      return super unless left.instance_of?(Expression) && right.instance_of?(Expression)
      if left.kind == :column && right.kind == :column && left.value == right.value &&
         Types::INTEGER_BITS.key?(left.type) && Types::INTEGER_BITS.key?(right.type) &&
         (left.extra&.dig(:native_body_type) || right.extra&.dig(:native_body_type))
        return true
      end

      # Array#== compares these fields by identity or ==. In particular, a
      # shared NaN value is equal here even though NaN == NaN is false.
      left_kind = left.kind
      left_type = left.type
      left_value = left.value
      right_kind = right.kind
      right_type = right.type
      right_value = right.value
      return false unless (left_kind.equal?(right_kind) || left_kind == right_kind) &&
        (left_type.equal?(right_type) || left_type == right_type) &&
        (left_value.equal?(right_value) || left_value == right_value)
      return false if left_kind == :cast && left.extra&.dig(:type_mod) != right.extra&.dig(:type_mod)
      return false if left_kind == :host_call && left.extra&.dig(:operator) != right.extra&.dig(:operator)

      a = left.args || EMPTY_ARGS
      b = right.args || EMPTY_ARGS
      length = a.length
      return false unless length == b.length
      unless a.instance_of?(Array) && b.instance_of?(Array)
        return a.zip(b).all? { |x, y| x.is_a?(Expression) ? same_key_expression?(x, y) : x == y }
      end
      index = 0
      while index < length
        x = a[index]
        y = b[index]
        # CASE branch arrays retain ordinary Array/Struct equality. Only a
        # directly held Expression takes this helper's narrower comparison.
        return false unless x.is_a?(Expression) ? same_key_expression?(x, y) : x == y
        index += 1
      end
      true
    end

    # Structural equality for the implication prover, conflict inference and the
    # estimator, which recognize fewer shapes than an access path's key match
    # (indexes.md §5.1). An unrecognized shape equals nothing, itself included.
    def same_expression?(left, right) = same_key_expression?(left, right) && comparable_shape?(left)

    COMPARED_ARITHMETIC = %w[+ - * / % & | # << >> ||].freeze
    COMPARED_TESTS = ['not', 'is null', 'is not null', '-', '~', *PlanShape::BOOLEAN_TESTS].freeze
    COMPARED_CASTS = [*Types::INTEGER_BITS.keys, 'boolean', 'decimal', 'f32', 'f64', 'json', 'jsonb', 'jsonpath'].freeze
    # Calls whose resolved node is no plain scalar call.
    UNCOMPARED_CALLS = [*Types::RANGES.keys, 'int4range', 'int8range', 'range_merge', 'isempty', 'lower_inc', 'upper_inc', 'lower_inf', 'upper_inf',
                        'cardinality', 'string_to_array', 'date_trunc', 'extract', 'timezone', 'num_nulls', 'num_nonnulls', 'pi'].freeze

    def comparable_shape?(expression)
      pending = [expression]
      until pending.empty?
        node = pending.pop
        return false unless node.is_a?(Expression) && comparable_node?(node)
        pending.concat(node.args) if node.args
      end
      true
    end

    def comparable_node?(node)
      case node.kind
      when :column, :collate, :numeric_context, :host_conversion, :aggregate_lane, :datetime_format, :number_format then true
      when :literal
        node.value.nil? || %w[text unknown boolean].include?(node.type) || Types::INTEGER_BITS.key?(node.type) ||
          node.extra.is_a?(Hash) && !node.extra[:native_integer_bound].nil?
      when :unary then COMPARED_TESTS.include?(node.value)
      when :binary
        %w[and or].include?(node.value) || PlanShape::COMPARISONS.key?(node.value) ||
          COMPARED_ARITHMETIC.include?(node.value) && node.args.none? { |arg| container_type?(arg.type) }
      when :call
        !UNCOMPARED_CALLS.include?(node.value) && !node.value.start_with?('array_') &&
          !(%w[lower upper].include?(node.value) && Types::RANGES.key?(node.args[0].type))
      when :host_call
        # A function over an engine kernel is the built-in node that runs it.
        function = node.value
        function.is_a?(InternalFunction) && FunctionCatalog::KERNELS.key?(function.definition[:kernel]) &&
          (function.builtin.nil? || comparable_shape?(kernel_expression(function)))
      when :cast then node.extra&.dig(:type_mod).nil? && comparable_cast?(node.args[0].type, node.type)
      else false
      end
    end

    def comparable_cast?(source, target)
      case target
      when 'text' then source != 'timestamptz' && !container_type?(source) && !@types.key?(source) && !enum_type(source)
      when 'uuid' then source == 'bytea'
      when 'bytea' then source == 'uuid'
      else COMPARED_CASTS.include?(target)
      end
    end

    def container_type?(type) = type.end_with?('[]') || Types::RANGES.key?(type)
  end
  Engine.prepend(ExpressionWalks)
end
