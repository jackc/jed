# frozen_string_literal: true

module JedNative
  # Assignment admission is static even for an empty source. Only an untouched
  # bare literal in a plain SELECT projection inherits the destination's type.
  module MutationResolution
    # The errors before such a call need the columns that the expressions read.
    def reject_row_functions(expressions, columns = nil)
      return refuse_calls(expressions, columns) if columns
      raise misplaced_aggregate(expressions, 'aggregate functions are not allowed here') if local_aggregate?(expressions) || grouping_call?(expressions)
      raise Error.new('42P20', 'window functions are not allowed here') unless window_nodes(expressions).empty?
    end

    def insert(statement)
      query = statement[:query]
      return super unless query
      view = plain_view(statement[:table])
      stored = view ? { name: statement[:table], columns: view_schema(view) } : table(statement[:table])
      targets = statement[:columns] || stored[:columns].map { |column| column[:name] }
      indices = mutation_target_indices(stored, targets, SourcePosition.part(targets, :names))
      overridden = overridden_targets(statement, stored, view)
      begin
        adapted = adapted_literals(query, stored, indices, overridden)
      rescue Error => error
        raise part_error(query, []) || error
      end
      super(adapted.empty? ? statement : statement.merge(adapted_literals: adapted))
    end

    # Holds the output of an INSERT's query against its target columns. Returns the string literals of its
    # select list as values of those columns, by position.
    def adapted_literals(query, stored, indices, overridden)
      metadata = query_metadata(query)[:columns]
      raise Error.new('42601', 'INSERT column count mismatch') unless metadata.length == indices.length
      projections = query[:kind] == :select ? query[:columns] : nil
      adapted = {}
      projections&.each_with_index do |projection, index|
        node = projection[:expr]
        next unless index < indices.length && Types.untyped_string?(node) && untyped_item?(query, projection, index)
        next if overridden.include?(indices[index])
        target = stored[:columns][indices[index]][:type]
        next unless string_literal_adapts?(target)
        if target == 'date' && DateClock::OFFSETS.key?(node[:value].strip.downcase)
          raise Error.new('22007', 'clock-relative date data requires an explicit cast')
        end
        mod = host_column_typmod(stored[:columns][indices[index]])
        host = host_type(target)
        adapted[index] = if mod && host&.typmod_input
                           read_host_text(node[:value], host, mod, false)
                         else
                           value = cast_value(node[:value], target, source_type: 'text')
                           # A session-reading input reads the text again for each row that stores it.
                           session_input_type?(target) ? node[:value] : value
                         end
        metadata[index] = metadata[index].merge(type: target)
      rescue Error => error
        raise place_value_error(error, node)
      end
      metadata.zip(indices).each_with_index do |(column, ordinal), position|
        next if overridden.include?(ordinal)
        expression = Expression.new(kind: :source, type: column[:type])
        if expression.type == 'record' && composite_type?(stored[:columns][ordinal][:type])
          written = output_expression(query, position)
          raise Error.new('42846', "cannot cast type record to #{stored[:columns][ordinal][:type]}",
                          position: written && expression_location(written, output_scope(query)))
        end
        unless %w[unknown null].include?(expression.type) || context_assignable?(expression, stored[:columns][ordinal][:type])
          target = stored[:columns][ordinal]
          written = output_expression(query, position)
          raise Error.new('42804', "column #{target[:name]} is of type #{target[:type]} but expression is of type #{expression.type}",
                          hint: ErrorDetails::ASSIGNMENT_HINT, position: written && expression_location(written, output_scope(query)))
        end
      end
      adapted
    end

    # The columns OVERRIDING USER VALUE leaves out: a view's are its base table's identity columns.
    def overridden_targets(statement, stored, view)
      return [] unless statement[:overriding] == 'user'
      return stored[:columns].each_index.select { |ordinal| overridden_identity?(statement, stored[:columns][ordinal]) } unless view

      plan = view_write_plan(view, :insert)
      identities = table(plan[:table])[:columns].select { |column| column[:identity] }.map { |column| column[:name] }
      stored[:columns].each_index.select { |ordinal| identities.include?(plan[:writable][stored[:columns][ordinal][:name]]) }
    end

    # The string-native types with a class codec (grammar.md, INSERT ... SELECT);
    # the literal is text to every other column.
    STRING_LITERAL_TARGETS = %w[uuid bytea date time timestamp timestamptz interval].freeze

    def string_literal_adapts?(target)
      STRING_LITERAL_TARGETS.include?(target) || host_type?(target) || !enum_type(target).nil?
    end

    # A bare string literal or parameter whose type the target column still decides: nothing else in the query reads the item.
    def untyped_item?(query, projection, ordinal)
      node = projection[:expr]
      return false unless node[:kind] == :param || Types.untyped_string?(node)
      return false if query[:distinct]
      keys = (query[:group_by] || []) + (query[:order_by] || []).map { |order| order[:expr] }
      keys.none? do |key|
        key[:kind] == :literal && key[:value] == ordinal + 1 ||
          key[:kind] == :column && !key[:table] && key[:name] == projection[:alias]
      end
    end
  end
  Engine.prepend(MutationResolution)
end
