# frozen_string_literal: true

module JedNative
  module Contradictions
    # Whether constants and bound parameters alone decide that no row passes the WHERE of a SELECT
    # without FROM. PlanFacts decides it for a query that reads a relation.
    def where_contradiction?(expression)
      return false unless expression
      conjunctions(expression).any? do |term|
        constant, value = contradiction_literal(term)
        next value.nil? || value == false if constant
        next unless term.kind == :binary && %w[= < <= > >=].include?(term.value)
        (left, a), (right, b) = term.args.map { |side| contradiction_literal(side) }
        next unless left && right
        next true if a.nil? || b.nil?
        comparison = contradiction_compare(a, b, term.value)
        comparison && !contradiction_accepts?(comparison, term.value)
      end
    end

    private

    def contradiction_literal(expression)
      return [false, nil] if expression.extra&.dig(:subquery_origin)
      return [true, expression.value] if expression.kind == :literal
      if expression.kind == :param && expression.value < @params.length
        value = @params[expression.value]
        value = cast_value(value, expression.type) if expression.extra&.dig(:explicit_cast)
        return [true, value]
      end
      [false, nil]
    end

    def contradiction_compare(left, right, operator)
      # Text orders under a collation the literal does not carry, so only
      # equality is decided here.
      return nil if (contradiction_text?(left) || contradiction_text?(right)) && operator != '='
      # The estimator's literal order covers scalars only (estimator.md §7.1).
      return nil if container_literal?(left) || container_literal?(right)
      return nil unless left.class == right.class || left.is_a?(Numeric) && right.is_a?(Numeric)
      Types.compare(left, right)
    end

    def container_literal?(value)
      case value
      when Array, RangeValue, EnumValue, Bpchar, JsonValue then true
      else false
      end
    end

    def contradiction_text?(value) = value.is_a?(String)

    def contradiction_accepts?(comparison, operator)
      case operator
      when '=' then comparison.zero?
      when '<' then comparison.negative?
      when '<=' then comparison <= 0
      when '>' then comparison.positive?
      when '>=' then comparison >= 0
      end
    end
  end
  Engine.prepend(Contradictions)
end
