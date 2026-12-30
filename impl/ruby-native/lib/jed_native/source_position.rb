# frozen_string_literal: true

module JedNative
  # How deep in its statement a query or relation was parsed. All are equal, so that a subquery
  # written twice is still equal to itself.
  class ParseDepth
    attr_reader :value

    def initialize(value) = @value = value
    def ==(other) = other.is_a?(ParseDepth)
    alias eql? ==
    def hash = ParseDepth.hash
  end

  # Where a syntax node was written in the statement's text, as a 1-based character position
  # (error-fields.md §10.4). It is kept beside the node's keys, so that an expression written twice is
  # still equal to itself. A node parsed from stored text has none.
  module SourcePosition
    module_function

    # The position of the token that an error about the node points at. `parts` are the positions of
    # other tokens it holds: a cast's type name, a column list's names, a CASE's WHEN keywords.
    def mark(node, position, **parts)
      node.instance_variable_set(:@source_position, position)
      node.instance_variable_set(:@source_parts, parts) unless parts.empty?
      node
    end

    # A literal or a constructor written with parentheses or a second sign, which the grammar reads
    # as an expression and not as a literal_value.
    def expression(node)
      node.instance_variable_set(:@source_expression, true)
      node
    end

    def expression?(node) = node.instance_variable_defined?(:@source_expression)

    # A row written without ROW. It stays one in further parentheses, where a GROUP BY term is still a
    # column group (aggregates.md §15), but only there may a field be read from it.
    def bare_row(node)
      node.instance_variable_set(:@source_row, :bare)
      node
    end

    def enclosed_row(node)
      node.instance_variable_set(:@source_row, :enclosed) if bare_row?(node)
      node
    end

    def bare_row?(node) = !node.instance_variable_get(:@source_row).nil?
    def unenclosed_row?(node) = node.instance_variable_get(:@source_row) == :bare

    # The node with each value replaced by what the block makes of it, at the same place.
    def rebuild(node, &) = keep(node, node.transform_values(&))

    def keep(node, replacement)
      node.instance_variables.each do |name|
        replacement.instance_variable_set(name, node.instance_variable_get(name)) if name.start_with?('@source_')
      end
      replacement
    end

    def of(node) = node.instance_variable_get(:@source_position)
    def part(node, name) = node.instance_variable_get(:@source_parts)&.[](name)

    # The first character of an expression, PostgreSQL's exprLocation. The block says whether a
    # CAST(x AS t) leaves x as it is, which puts the cast at x.
    def location(node, &unchanged)
      case node[:kind]
      when :binary, :quantified then location(node[:left], &unchanged)
      when :in, :between, :is_json, :collate, :subscript, :field, :field_star
        location(node[:expr] || node[:left], &unchanged)
      when :unary
        node[:op].start_with?('is ') ? location(node[:expr], &unchanged) : of(node)
      when :cast
        return of(node) unless node[:expr] && part(node, :type)
        operand = node[:expr]
        at_operand = !part(node, :keyword) || operand[:kind] == :literal && (operand[:value].nil? || operand[:value].is_a?(String) && operand[:type] == 'text')
        at_operand || unchanged&.call(node) ? location(operand, &unchanged) : of(node)
      else of(node)
      end
    end

    # An error whose position counts from a statement of a script, counted from the script.
    def shift(error, sql, offset)
      error.position += character(sql, offset) - 1 if error.position
      error
    end

    # The character position of a byte offset. One inside a character counts that character.
    def character(sql, offset)
      return offset + 1 if sql.ascii_only?
      sql.byteslice(0, offset).each_byte.count { |byte| byte & 0xc0 != 0x80 } + 1
    end

    # The character positions of tokens, which are in order.
    def of_tokens(sql, tokens)
      return tokens.map { |token| token.offset + 1 } if sql.ascii_only?
      position, reached = 1, 0
      tokens.map do |token|
        position += sql.byteslice(reached, token.offset - reached).force_encoding(Encoding::UTF_8).length
        reached = token.offset
        position
      end
    end
  end
end
