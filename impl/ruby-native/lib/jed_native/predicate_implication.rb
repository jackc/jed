# frozen_string_literal: true

module JedNative
  # The bounded, conservative prover in indexes.md §9.1. It inspects resolved
  # expressions and never executes SQL while choosing an index or arbiter.
  # Six procedures, each one budget step: conj / conj⁻ over the WHERE
  # conjuncts, clause / clause⁻ per premise, atom / atom⁻ per comparison
  # atom; the ⁻ forms prove their target FALSE (refutation).
  class PredicateImplication
    COMPARISONS = %w[= <> != < <= > >=].freeze
    FLIPPED = { '=' => '=', '<>' => '<>', '<' => '>', '<=' => '>=', '>' => '<', '>=' => '<=' }.freeze
    NEGATED = { '=' => '<>', '<>' => '=', '<' => '>=', '>=' => '<', '>' => '<=', '<=' => '>' }.freeze
    ORDERING = %w[< <= > >=].freeze
    FAMILIES = { 'text' => 'text', 'decimal' => 'decimal', 'date' => 'date', 'timestamp' => 'timestamp',
                 'timestamptz' => 'timestamptz', 'boolean' => 'boolean', 'uuid' => 'uuid', 'time' => 'time' }.freeze

    def initialize(engine)
      @engine, @remaining = engine, 10_000
    end

    def conjunction(terms, predicate)
      conj(terms, predicate)
    end

    private

    def step
      @remaining -= 1
      @remaining >= 0
    end

    def conj(terms, predicate)
      return false unless step
      predicate = expand(predicate)
      return conj(terms, predicate.args[0]) && conj(terms, predicate.args[1]) if logical?(predicate, 'and')
      return true if terms.any? { |term| clause(term, predicate) }
      return conj(terms, predicate.args[0]) || conj(terms, predicate.args[1]) if logical?(predicate, 'or')
      return conj_refute(terms, predicate.args[0]) if negation?(predicate)
      false
    end

    def conj_refute(terms, target)
      return false unless step
      target = expand(target)
      return conj_refute(terms, target.args[0]) && conj_refute(terms, target.args[1]) if logical?(target, 'or')
      return true if terms.any? { |term| clause_refute(term, target) }
      return conj_refute(terms, target.args[0]) || conj_refute(terms, target.args[1]) if logical?(target, 'and')
      return conj(terms, target.args[0]) if negation?(target)
      false
    end

    def clause(premise, predicate)
      return false unless step
      premise, predicate = expand(premise), expand(predicate)
      return true if equal?(premise, predicate)
      return clause(premise, predicate.args[0]) && clause(premise, predicate.args[1]) if logical?(predicate, 'and')
      return clause(premise.args[0], predicate) && clause(premise.args[1], predicate) if logical?(premise, 'or')
      return clause(premise.args[0], predicate) || clause(premise.args[1], predicate) if logical?(premise, 'and')
      if (shape = any_premise(premise))
        return any_elements(shape, predicate) { |atom| atom(atom, predicate) }
      end
      return true if logical?(predicate, 'or') && (clause(premise, predicate.args[0]) || clause(premise, predicate.args[1]))
      return true if negation?(predicate) && clause_refute(premise, predicate.args[0])
      atom = premise_atom(premise, predicate)
      atom ? atom(atom, predicate) : false
    end

    def clause_refute(premise, target)
      return false unless step
      premise, target = expand(premise), expand(target)
      return clause_refute(premise, target.args[0]) && clause_refute(premise, target.args[1]) if logical?(target, 'or')
      return clause_refute(premise, target.args[0]) || clause_refute(premise, target.args[1]) if logical?(target, 'and')
      return clause_refute(premise.args[0], target) || clause_refute(premise.args[1], target) if logical?(premise, 'and')
      return clause_refute(premise.args[0], target) && clause_refute(premise.args[1], target) if logical?(premise, 'or')
      return true if negation?(premise) && equal?(premise.args[0], target)
      return true if null_pair?(premise, target)
      if (shape = any_premise(premise))
        return any_elements(shape, target) { |atom| atom_refute(atom, target) }
      end
      return true if negation?(target) && clause(premise, target.args[0])
      atom = premise_atom(premise, target)
      atom ? atom_refute(atom, target) : false
    end

    def atom(premise, predicate)
      return false unless step
      predicate = expand(predicate)
      return atom(premise, predicate.args[0]) && atom(premise, predicate.args[1]) if logical?(predicate, 'and')
      return atom(premise, predicate.args[0]) || atom(premise, predicate.args[1]) if logical?(predicate, 'or')
      return equal?(premise[0], predicate.args[0]) if predicate.kind == :unary && predicate.value == 'is not null'
      return atom_refute(premise, predicate.args[0]) if negation?(predicate)
      target = comparison_atom(predicate)
      return false unless target && equal?(premise[0], target[0])
      comparison_step(premise, target, IMPLIES)
    end

    def atom_refute(premise, target)
      return false unless step
      target = expand(target)
      return atom_refute(premise, target.args[0]) && atom_refute(premise, target.args[1]) if logical?(target, 'or')
      return atom_refute(premise, target.args[0]) || atom_refute(premise, target.args[1]) if logical?(target, 'and')
      return equal?(premise[0], target.args[0]) if target.kind == :unary && target.value == 'is null'
      return atom(premise, target.args[0]) if negation?(target)
      other = comparison_atom(target)
      return false unless other && equal?(premise[0], other[0])
      comparison_step(premise, other, REFUTES)
    end

    IMPLIES = lambda do |operator, other, order|
      case operator
      when '=' then { '=' => order.zero?, '<>' => !order.zero?, '<' => order < 0, '<=' => order <= 0, '>' => order > 0, '>=' => order >= 0 }[other]
      when '<' then %w[< <= <>].include?(other) && order <= 0
      when '<=' then %w[< <>].include?(other) && order < 0 || other == '<=' && order <= 0
      when '>' then %w[> >= <>].include?(other) && order >= 0
      when '>=' then %w[> <>].include?(other) && order > 0 || other == '>=' && order >= 0
      when '<>' then other == '<>' && order.zero?
      else false
      end
    end

    REFUTES = lambda do |operator, other, order|
      case operator
      when '=' then !{ '=' => order.zero?, '<>' => !order.zero?, '<' => order < 0, '<=' => order <= 0, '>' => order > 0, '>=' => order >= 0 }[other]
      when '<' then %w[= >= >].include?(other) && order <= 0
      when '<=' then %w[= >=].include?(other) && order < 0 || other == '>' && order <= 0
      when '>' then %w[< <= =].include?(other) && order >= 0
      when '>=' then %w[<= =].include?(other) && order > 0 || other == '<' && order >= 0
      when '<>' then other == '=' && order.zero?
      else false
      end
    end

    # The comparison step: the constants are ordered against each other (one
    # family, or integer against decimal) and an ordering operator on either
    # side needs both comparisons collation-free.
    def comparison_step(premise, target, table)
      _, operator, value, original, family = premise
      _, other, target_value, target_original, target_family = target
      return false unless family && target_family
      numeric = %w[integer decimal]
      return false unless family == target_family || numeric.include?(family) && numeric.include?(target_family)
      if [operator, other].any? { |op| ORDERING.include?(op) }
        return false if [original, target_original].any? do |item|
          label = item&.instance_variable_get(:@native_collation)
          label && (label.conflict || label.none || label.name != 'C')
        end
      end
      table.call(operator, other, compare(value, target_value))
    end

    def compare(left, right)
      return left.to_r <=> right.to_r if left.is_a?(Decimal) || right.is_a?(Decimal)
      return left <=> right if left.is_a?(HostValue) && right.is_a?(HostValue)
      Types.compare(left, right)
    end

    # A comparison atom of the premise side: [operand, operator, value, node].
    # A parameter is read only when the target mentions the operand.
    def premise_atom(premise, target)
      shape = atom_shape(premise)
      return nil unless shape
      operand, operator, source, original = shape
      return [operand, operator, *source, original].values_at(0, 1, 2, 4, 3) unless source.is_a?(Expression)
      return nil unless mentions?(target, operand)
      value = parameter_value(source)
      value.nil? ? nil : [operand, operator, value, original, parameter_family(source.type)]
    end

    # A comparison atom of the predicate side (constants only).
    def comparison_atom(expression)
      shape = atom_shape(expression)
      return nil unless shape
      operand, operator, source, original = shape
      return [operand, operator, *source, original].values_at(0, 1, 2, 4, 3) unless source.is_a?(Expression)
      value = parameter_value(source)
      value.nil? ? nil : [operand, operator, value, original, parameter_family(source.type)]
    end

    # [operand, operator, value-or-param-expression, comparison node]: a
    # comparison with a prover constant or $N on one side, its NOT (the negated
    # operator), or a bare boolean column (`x = true`, `NOT x` is `x = false`).
    def atom_shape(expression)
      if negation?(expression)
        inner = expression.args[0]
        return [inner, '=', [false, 'boolean'], nil] if bare_boolean?(inner)
        shape = comparison_shape(inner)
        return shape && [shape[0], NEGATED.fetch(shape[1]), shape[2], shape[3]]
      end
      return [expression, '=', [true, 'boolean'], nil] if bare_boolean?(expression)
      comparison_shape(expression)
    end

    def comparison_shape(expression)
      return nil unless expression.kind == :binary && COMPARISONS.include?(expression.value)
      operator = expression.value == '!=' ? '<>' : expression.value
      left, right = expression.args
      if (value = operand_constant(right)) != :none
        return [left, operator, value, expression]
      end
      if (value = operand_constant(left)) != :none
        return [right, FLIPPED[operator], value, expression]
      end
      nil
    end

    # A prover constant's [value, family], a parameter node (read lazily),
    # or :none.
    def operand_constant(expression)
      return expression if expression.kind == :param
      return :none unless expression.kind == :literal && !expression.value.nil?
      family = literal_family(expression)
      family ? [expression.value, family] : :none
    end

    def literal_family(expression)
      return 'integer' if Types::INTEGER_BITS.key?(expression.type) && expression.value.is_a?(Integer)
      # A host constant is ordered within its type by its class's order (layout-classes.md §13.7 8).
      return "host:#{expression.value.type_name}" if expression.value.is_a?(HostValue) && expression.value.key_type&.comparable?
      FAMILIES[expression.type]
    end

    def parameter_family(type)
      Types::INTEGER_BITS.key?(type) ? 'integer' : FAMILIES[type]
    end

    # A bound parameter reads as a literal of its resolved type would; a value
    # with no prover constant (NULL included) answers nil.
    def parameter_value(expression)
      value = @engine.send(:plan_constant, expression)
      return nil if value == :unknown || value.nil?
      return nil if value.is_a?(Float) || value.is_a?(Array) || !parameter_family(expression.type)
      value
    end

    # An `x = ANY(array)` premise: [operand, elements, quantified node] when
    # the array is a constant array, a one-dimensional ARRAY[...], or a $N,
    # at most 100 elements, each NULL, a prover constant or (in ARRAY[...]) $N.
    def any_premise(premise)
      return nil unless premise.kind == :quantified && premise.extra[:op] == '=' && premise.extra[:quantifier] != 'all' && !premise.extra[:row_value] && !premise.extra[:source_values]
      array = premise.args[1]
      elements = if array.kind == :array
        array.args
      elsif array.kind == :literal && array.value.is_a?(ArrayValue) && array.value.dimensions.length <= 1
        array.value.map { |value| Expression.new(kind: :literal, type: array.type.delete_suffix('[]'), value: value) }
      elsif array.kind == :param
        array
      end
      return nil unless elements
      unless elements.is_a?(Expression)
        return nil unless elements.length <= 100 && elements.all? do |element|
          element.kind == :param || element.kind == :literal && (element.value.nil? || literal_family(element))
        end
      end
      [premise.args[0], elements, premise]
    end

    def any_elements(shape, target)
      operand, elements, original = shape
      reads = elements.is_a?(Expression) || elements.any? { |element| element.kind == :param }
      return false if reads && !mentions?(target, operand)
      values = if elements.is_a?(Expression)
        array = @engine.send(:plan_constant, elements)
        return false if array == :unknown || array.nil?
        list = array.is_a?(ArrayValue) ? array.to_a : array
        return false unless list.is_a?(Array) && list.length <= 100
        family = parameter_family(elements.type.delete_suffix('[]'))
        list.map do |value|
          next nil if value.nil?
          return false unless family && !value.is_a?(Float) && !value.is_a?(Array)
          [value, family]
        end
      else
        elements.map do |element|
          if element.kind == :param
            value = @engine.send(:plan_constant, element)
            return false if value == :unknown
            next nil if value.nil?
            return false unless parameter_value(element)
            [value, parameter_family(element.type)]
          else
            element.value.nil? ? nil : [element.value, literal_family(element)]
          end
        end
      end
      present = values.compact
      return false if present.empty?
      present.all? { |value, family| yield [operand, '=', value, original, family] }
    end

    def mentions?(expression, operand)
      return false unless expression.is_a?(Expression)
      return true if equal?(expression, operand)
      if logical?(expression, 'and') || logical?(expression, 'or') || negation?(expression) ||
         expression.kind == :binary && COMPARISONS.include?(expression.value) ||
         expression.kind == :unary && ['is null', 'is not null'].include?(expression.value)
        return expression.args.any? { |arg| mentions?(arg, operand) }
      end
      if expression.kind == :between
        return expression.args.any? { |arg| mentions?(arg, operand) }
      end
      false
    end

    def null_pair?(left, right)
      tests = [left, right].map { |item| item.kind == :unary && ['is null', 'is not null'].include?(item.value) ? item.value : nil }
      return false unless tests.compact.length == 2 && tests.uniq.length == 2
      equal?(left.args[0], right.args[0])
    end

    def bare_boolean?(expression)
      expression.kind == :column && expression.type == 'boolean'
    end

    def logical?(expression, operator)
      expression.kind == :binary && expression.value == operator
    end

    def negation?(expression)
      expression.kind == :unary && expression.value == 'not'
    end

    def equal?(left, right)
      @engine.send(:same_expression?, left, right) && ordering_collation(left) == ordering_collation(right)
    end

    def ordering_collation(expression)
      return nil unless expression.kind == :binary && %w[< <= > >=].include?(expression.value)
      label = expression.instance_variable_get(:@native_collation)
      label && [label.name, label.conflict, label.none]
    end

    def expand(expression)
      if expression.kind == :between && !expression.extra&.dig(:negated)
        value, low, high = expression.args
        return Expression.new(kind: :binary, type: 'boolean', value: 'and', args: [
          Expression.new(kind: :binary, type: 'boolean', value: '>=', args: [value, low]),
          Expression.new(kind: :binary, type: 'boolean', value: '<=', args: [value, high])])
      end
      expression
    end
  end

  module PartialPredicateProof
    def partial_predicate_implied?(partial, terms)
      !partial || PredicateImplication.new(self).conjunction(terms, partial)
    end
  end
  Engine.prepend(PartialPredicateProof)
end
