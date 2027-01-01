# frozen_string_literal: true

module JedNative
  # The position and the hint of an error that resolving a statement raises (error-fields.md §10.2,
  # §11.7). The innermost node that raised it decides both; an enclosing node never does again.
  module ErrorPositions
    FUNCTION_HINT = 'No function matches the given name and argument types. You might need to add explicit type casts.'
    AMBIGUOUS_FUNCTION_HINT = 'Could not choose a best candidate function. You might need to add explicit type casts.'
    OPERATOR_HINT = 'No operator matches the given name and argument types. You might need to add explicit type casts.'
    PREFIX_HINT = 'No operator matches the given name and argument type. You might need to add an explicit type cast.'
    AMBIGUOUS_OPERATOR_HINT = 'Could not choose a best candidate operator. You might need to add explicit type casts.'
    RECURSIVE_TYPE_HINT = 'Cast the output of the non-recursive term to the correct type.'
    SUBQUERY_KINDS = %i[subquery exists array_query].freeze
    SELECTIONS = %i[field field_star subscript].freeze
    REFERENCE_ERRORS = %w[42702 42703 42P01 42P09 42P10].freeze
    BOOLEAN_TYPES = %w[boolean unknown null].freeze
    UNTYPED = %w[unknown null].freeze

    def compile(node, columns)
      super
    rescue Error => error
      place_error(error, node, columns)
      raise
    end

    # What a failed statement's error says about the text the host wrote, completed where the statement
    # ends: only there is the whole of that text known.
    def complete_error(error, statement)
      return if error.completed
      error.completed = true
      uncharged do
        case error.sqlstate
        when '42P01', '42703'
          error.position ||= relation_position(statement, error.subject) if error.sqlstate == '42P01'
          if error.position && error.reference
            hints = NameHints.new(self, statement)
            error.hint, error.detail = error.sqlstate == '42703' ? hints.missing_column(error.position) : hints.missing_table(error.position)
          end
        when '42883'
          return if error.position || error.placed || !error.subject
          error.position, ordering = KeyLocation.new(self, statement).find
          error.hint = (KeyLocation::ORDERING_HINT if ordering) if error.position
        when '42P10'
          error.position ||= NameHints.new(self, statement).barred_reference if error.detail
        end
      end
    end

    # Where the statement names a relation that does not exist.
    def relation_position(node, name)
      return unless name
      case node
      when Array then node.each { |child| (found = relation_position(child, name)) && (return found) }
      when Hash
        # A WITH list is written before its statement.
        (found = relation_position(node[:with], name)) && (return found)
        return truncate_position(node, name) if node[:kind] == :truncate
        written = node[:kind] == :table ? node[:name] : (node[:table] if %i[insert update delete merge].include?(node[:kind]))
        return SourcePosition.of(node) if written && SourcePosition.of(node) && [written, node[:database]].include?(local_domain_name(name))
        node.each_value { |child| (found = relation_position(child, name)) && (return found) if child.is_a?(Hash) || child.is_a?(Array) }
      end
      nil
    end

    def truncate_position(node, name)
      target = node[:targets].find { |item| [item[:name], item[:database]].include?(local_domain_name(name)) }
      target && SourcePosition.of(target)
    end

    def place_error(error, node, columns)
      return if error.placed || !node.is_a?(Hash) || SUBQUERY_KINDS.include?(node[:kind])
      # A key of a subquery that has no operator is found where the statement ends.
      return if error.subject && error.sqlstate == '42883' && (node[:query] || node[:right].is_a?(Hash) && node[:right][:query])

      position = SourcePosition.of(node)
      # The error of a field or an element has no place, and what is around it does not claim it.
      error.placed = true if position || SELECTIONS.include?(node[:kind])
      return unless position
      return if error.position || error.sqlstate == '54001'
      error.hint ||= resolution_hint(error, node, columns)
      error.position = resolution_position(error, node, columns, position)
    end

    # The error of an argument that must be boolean, at that argument.
    def boolean_argument_error(node, columns, message)
      Error.new('42804', message, position: expression_location(node, columns), placed: true)
    end

    # The call of a FROM item is placed as any call is.
    def source_relation(source)
      super
    rescue Error => error
      place_error(error, source[:expr], []) if source[:kind] == :function
      raise
    end

    # The error of a value written to a column: its type, or the text of its literal.
    def place_value_error(error, node, columns = [])
      return error if error.position || error.placed && error.sqlstate != '42804'
      if error.sqlstate == '42846' && error.subject.is_a?(Array)
        written = error.subject.reduce(node) { |row, index| row && row[:kind] == :row ? row[:args][index] : nil }
        error.position = expression_location(written, columns) if written
      elsif error.sqlstate == '42804' || error.sqlstate == '42846' && node[:kind] != :row
        error.position = expression_location(node, columns)
        error.hint ||= ErrorDetails::ASSIGNMENT_HINT if error.sqlstate == '42804'
      elsif text_literal_error?(error, node)
        error.position = SourcePosition.of(node)
      end
      error.placed = true
      error
    end

    # An error in the types or the literals of a column that several rows or arms make.
    def place_column_error(error, nodes, columns = [])
      return error if error.position || error.placed
      if %w[42804 42846].include?(error.sqlstate)
        at = first_mismatch(nodes.map { |node| operand_expression(node, columns) })
        error.position = expression_location(nodes[at], columns) if at
      else
        literal = nodes.find { |node| node[:value] == error.subject && text_literal_error?(error, node) }
        error.position = SourcePosition.of(literal) if literal
      end
      error.placed = true
      error
    end

    # The same for the arms of a set operation: the type error is at the right arm's column.
    def place_set_error(error, statement, index)
      return error if error.position || error.placed
      left, right = output_expression(statement[:left], index), output_expression(statement[:right], index)
      if %w[42804 42846].include?(error.sqlstate)
        # A column of VALUES is not written in any one place.
        error.position = expression_location(right, []) if right && first_arm(statement[:right])[:kind] != :values
      else
        literal = [left, right].compact.find { |node| text_literal_error?(error, node) && Types.untyped_string?(node) }
        error.position = SourcePosition.of(literal) if literal
      end
      error.placed = true
      error
    end

    def first_arm(query)
      query = query[:left] while %i[set_operation setop].include?(query[:kind])
      query
    end

    # The expression of a query's output column, in the first arm of a set operation. A column of a `*`
    # is the star.
    def output_expression(query, index)
      query = first_arm(query)
      return query[:rows]&.first&.[](index) if query[:kind] == :values
      (query[:columns] || query[:returning] || []).each do |item|
        return item[:expr] if index.zero? && !%i[star field_star].include?(item[:expr][:kind])
        width = %i[star field_star].include?(item[:expr][:kind]) ? star_width(query, item) : 1
        return item[:expr] if index < width
        index -= width
      end
      nil
    end

    # The location of an expression, with a CAST that changes nothing put at its operand.
    def expression_location(node, columns)
      SourcePosition.location(node) { |cast| unchanged_cast?(cast, columns) }
    end

    private

    # What a query's own expressions read, for the location of one.
    def output_scope(query)
      ParameterBindings.new(self, query).scope_columns(query, [])
    rescue Error
      []
    end

    def star_width(query, item)
      return 1 unless query[:kind] == :select
      uncharged { query_metadata(query.merge(columns: [item], order_by: [], group_by: []), outer_columns)[:columns].length }
    rescue Error
      1
    end

    def text_literal_error?(error, node)
      error.sqlstate.start_with?('22') && error.sqlstate != '22001' && node[:kind] == :literal && node[:value].is_a?(String) && node[:type] != 'decimal'
    end

    def resolution_position(error, node, columns, position)
      kind = node[:kind]
      case error.sqlstate
      when *REFERENCE_ERRORS
        return unless %i[column star].include?(kind)
        error.reference = true
        position
      # ANY over what is no array has no place in error-fields.md §10.2.
      when '42883', '42725', '42809' then position unless %i[column literal param].include?(kind) || kind == :quantified && error.sqlstate == '42809'
      when '42704' then SourcePosition.part(node, :type)
      when '42846' then kind == :cast ? position : mismatched_location(node, columns)
      when '42804' then type_error_location(node, columns, position)
      when '42P21' then nil
      when '42601', '0A000', '54000'
        # Only the text of a literal has these errors here, and it is their subject.
        unread_literal(error, node) if error.subject.is_a?(String)
      else unread_literal(error, node)
      end
    end

    # The bare string among the node's operands that could not be read as the type it took.
    def unread_literal(error, node)
      literals = operand_nodes(node).flat_map { |operand| operand[:kind] == :row ? operand_nodes(operand) : [operand] }
      literals.select! { |operand| Types.untyped_string?(operand) }
      literal = literals.find { |operand| operand[:value] == error.subject } ||
                (literals.first if node[:kind] == :cast && error.sqlstate.start_with?('22'))
      literal && SourcePosition.of(literal)
    end

    def operand_nodes(node)
      node.each_value.flat_map { |value| value.is_a?(Array) ? value.flatten : [value] }.grep(Hash)
    end

    def type_error_location(node, columns, position)
      case node[:kind]
      when :quantified, :in, :between then position
      when :binary
        return position unless %w[and or].include?(node[:op])
        nonboolean_location([node[:left], node[:right]], columns)
      when :unary then nonboolean_location([node[:expr]], columns)
      when :case, :array then mismatched_location(node, columns)
      when :call
        return position if node[:name].casecmp?('nullif')
        return if node[:over] && !node[:filter]
        node[:filter] && nonboolean_location([node[:filter]], columns) || mismatched_location(node, columns)
      end
    end

    def nonboolean_location(nodes, columns)
      node = nodes.find { |operand| !BOOLEAN_TYPES.include?(operand_type(operand, columns)) }
      node && expression_location(node, columns)
    end

    # The first of a node's results that has no common type with those before it. A CASE takes its
    # ELSE first, as PostgreSQL does.
    def mismatched_location(node, columns)
      nodes = case node[:kind]
              when :case
                unless node[:operand]
                  condition = nonboolean_location(node[:branches].map(&:first), columns)
                  return condition if condition
                end
                [node[:else], *node[:branches].map(&:last)]
              when :array then node[:args]
              when :call then %w[coalesce greatest least].include?(node[:name]) ? node[:args] : []
              else []
              end
      at = first_mismatch(nodes.map { |operand| operand_expression(operand, columns) })
      at && expression_location(nodes[at], columns)
    end

    def first_mismatch(expressions)
      typed = expressions.map { |expression| Types.normalize(expression.type) }
      first = typed.find { |type| !UNTYPED.include?(type) }
      kind = first&.end_with?('[]')
      other = first && typed.index { |type| !UNTYPED.include?(type) && type.end_with?('[]') != kind }
      # A scalar among arrays comes before arrays that do not unify (types.md §4).
      return other if other && kind

      # Unifying a longer prefix never undoes a mismatch.
      count = (1..(other || expressions.length)).bsearch do |length|
        site_common_type(expressions.first(length).map { |expression| expression.dup })
        false
      rescue Error
        true
      end
      count ? count - 1 : other
    end

    def operand_type(node, columns) = Types.normalize(operand_expression(node, columns).type)

    def operand_expression(node, columns)
      uncharged { compile(node, columns) }
    rescue Error
      # A cast has its type whatever the parameter in it is.
      Expression.new(kind: :literal, type: node[:kind] == :cast ? Types.normalize(node[:type]) : 'unknown')
    end

    # Placing an error reads the statement again, which no meter sees.
    def uncharged
      saved = [@cost, @session_cost.total, @scalar_bytes]
      yield
    ensure
      @cost, @session_cost.total, @scalar_bytes = saved
    end

    def unchanged_cast?(cast, columns)
      type, modifier = Types.normalize(cast[:type]), cast[:type_mod]
      operand = cast[:expr]
      case operand[:kind]
      when :param then false
      when :literal
        return false unless modifier.nil?
        type == (operand[:integer_magnitude] ? 'decimal' : operand[:type])
      else
        found = operand[:kind] == :column ? columns.find { |column| column[:name] == operand[:name] && (!operand[:table] || column[:table] == operand[:table]) } : operand
        declared = found && operand[:kind] == :column ? found[:domain] || found[:type] : operand[:kind] == :cast ? Types.normalize(operand[:type]) : operand_type(operand, columns)
        written = found && %i[column cast].include?(operand[:kind]) ? found[:type_mod] : nil
        declared == type && same_modifier?(written, modifier)
      end
    end

    def same_modifier?(left, right)
      left, right = [left, right].map { |modifier| modifier&.compact || {} }
      left == right
    end

    def resolution_hint(error, node, columns)
      case error.sqlstate
      when '42883'
        case node[:kind]
        when :call, :function, :srf
          return if error.subject # A DISTINCT argument's type has no operator; the function is there.

          node[:name] == 'nullif' ? OPERATOR_HINT : FUNCTION_HINT
        when :unary then PREFIX_HINT
        when :binary, :in, :between, :quantified
          untyped_operands?(node, columns) ? AMBIGUOUS_OPERATOR_HINT : OPERATOR_HINT
        end
      when '42725' then %i[call function srf].include?(node[:kind]) ? AMBIGUOUS_FUNCTION_HINT : AMBIGUOUS_OPERATOR_HINT
      when '42804' then FUNCTION_HINT if node[:kind] == :call && node[:over] && !node[:filter]
      end
    end

    def untyped_operands?(node, columns)
      return false unless node[:kind] == :binary
      [node[:left], node[:right]].all? do |operand|
        operand[:kind] == :param || operand[:kind] == :literal && (operand[:value].nil? || operand[:untyped] && operand[:value].is_a?(String) && operand[:type] == 'text')
      end
    end
  end
  Engine.prepend(ErrorPositions)

  # The binder resolves names and types ahead of the executor, by the same rules.
  module BindingPositions
    def resolve_expression(node, scope, wanted = nil)
      super
    rescue Error => error
      @engine.place_error(error, node, scope)
      raise
    end

    private

    # The call of a FROM item is placed as any call is.
    def relation(node, outer)
      super
    rescue Error => error
      @engine.place_error(error, node[:expr], []) if node[:kind] == :function && node[:expr]
      raise
    end
  end
  ParameterBindings.prepend(BindingPositions)

  # The statement boundary of a session.
  module CompletedErrors
    def query_prepared(statement, *params) = complete_errors(statement) { super }
    def execute_prepared(statement, *params) = complete_errors(statement) { super }

    private

    def complete_errors(statement)
      yield
    rescue Error => error
      @engine.complete_error(error, statement.tree)
      raise
    end
  end
  Session.prepend(CompletedErrors)
end
