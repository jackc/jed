# frozen_string_literal: true

module JedNative
  # The hint and the detail of a column reference that does not resolve (error-fields.md §11.1, §11.2,
  # §11.8).
  class NameHints < StatementWalk
    COLUMN = 'To reference that column, you must mark this subquery with LATERAL.'
    TABLE = 'To reference that table, you must mark this subquery with LATERAL.'
    QUALIFY = 'To reference that column, you must use a table-qualified name.'
    TRY_QUALIFIED = 'Try using a table-qualified name.'
    MAX_FUZZY_DISTANCE = 3

    # Answers [hint, detail] for the reference at a position.
    def missing_column(position)
      node, levels = reference { |candidate, _| SourcePosition.of(candidate) == position }
      node ? column_hint(node, levels) : []
    end

    def missing_table(position)
      node, levels = reference { |candidate, _| SourcePosition.of(candidate) == position }
      node&.dig(:table) ? table_hint(node[:table], levels) : []
    end

    # The position of the first reference to the left side of a RIGHT or FULL join from its right side.
    def barred_reference
      node, = reference { |candidate, levels| barred?(candidate, levels) }
      node && SourcePosition.of(node)
    end

    private

    def reference(&wanted)
      @wanted = wanted
      catch(:found) do
        visit(@statement, [])
        nil
      end
    end

    def enter_reference(node, levels)
      throw :found, [node, levels] if @wanted.call(node, levels)
    end

    def barred?(node, levels)
      levels.reverse_each do |level|
        level.entries.each do |entry|
          next unless node[:table] ? entry.label == node[:table] : entry.columns.include?(node[:name])
          return entry.barred
        end
      end
      false
    end

    # Every relation the search visits, in PostgreSQL's order.
    def walk(levels)
      arguments = levels.last&.arguments
      levels.reverse_each.flat_map do |level|
        level.unseen + level.entries + level.frames.reverse.flat_map do |frame|
          blocked = level.on_clause && frame.join
          frame.entries.map do |entry|
            entry.dup.tap do |hidden|
              hidden.lateral &&= !blocked && !arguments
              hidden.qualified &&= !blocked
            end
          end
        end
      end
    end

    def column_hint(node, levels)
      entries = walk(levels)
      exact = entries.select { |entry| (!node[:table] || entry.label == node[:table]) && entry.columns.include?(node[:name]) }
      return [similar_column(node, entries), nil] if exact.empty?
      unless exact.length == 1
        detail = "There are columns named \"#{node[:name]}\", but they are in tables that cannot be referenced from this part of the query."
        return [node[:table] ? nil : TRY_QUALIFIED, detail]
      end
      hint = exact.first.lateral ? COLUMN : (QUALIFY if !node[:table] && exact.first.qualified)
      [hint, "There is a column named \"#{node[:name]}\" in table \"#{exact.first.label}\", but it cannot be referenced from this part of the query."]
    end

    def table_hint(qualifier, levels)
      found = walk(levels).find { |entry| entry.label == qualifier || entry.catalog == qualifier }
      return [] unless found
      return ["Perhaps you meant to reference the table alias \"#{found.label}\".", nil] if found.visible && found.label != qualifier
      [found.lateral ? TABLE : nil, "There is an entry for table \"#{found.label}\", but it cannot be referenced from this part of the query."]
    end

    def similar_column(node, entries)
      distance, first, second = MAX_FUZZY_DISTANCE + 1, nil, nil
      entries.each do |entry|
        penalty = node[:table] ? edit_distance(node[:table], entry.label) : 0
        entry.columns.each do |column|
          next if penalty > distance
          edits = edit_distance(column, node[:name])
          next if edits > node[:name].bytesize / 2
          edits += penalty
          if edits < distance
            distance, first, second = edits, [entry.label, column], nil
          elsif edits == distance
            # Three at one distance are too many.
            first, second = second ? [nil, nil] : [first, first && [entry.label, column]]
          end
        end
      end
      return unless first
      names = [first, second].compact.map { |label, column| "the column \"#{label}.#{column}\"" }
      "Perhaps you meant to reference #{names.join(' or ')}."
    end

    def edit_distance(from, to)
      previous = (0..to.length).to_a
      from.each_char.with_index(1) do |character, row|
        current = [row]
        to.each_char.with_index(1) do |other, column|
          current << [previous[column - 1] + (character == other ? 0 : 1), previous[column] + 1, current[column - 1] + 1].min
        end
        previous = current
      end
      previous.last
    end
  end
end
