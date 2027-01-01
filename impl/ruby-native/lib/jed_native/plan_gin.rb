# frozen_string_literal: true

module JedNative
  # Rows and index entries of a GIN lookup, from the column's term facts
  # (statistics.md §6.1).
  module PlanGinTerms
    GinEstimate = Struct.new(:rows, :entries, :pages)

    # nil when the facts do not decide this operator and operand.
    def gin_term_estimate(table, column, operator, source)
      statistics = table.statistics(column)
      return nil unless statistics && statistics.fact[:terms]

      value = gin_operand(source)
      return nil if value == :unknown

      stored = gin_term_table(table, column)
      type = table.column_type(column)
      array = type.end_with?('[]')
      # An empty array is not a term, so no fact counts it.
      return nil if array && !value.nil? && (operator == '<@' || operator == '=' && value.to_a.empty?)

      terms, mode = @engine.send(:gin_query_terms, stored, '', [0, operator, literal(source.type, value)])
      return nil unless terms

      tree = mode == :tree ? terms : { mode: mode, terms: terms, children: [] }
      # An array index's terms carry a category byte the facts leave out.
      gin_tree_estimate(tree, statistics, array ? 1 : 0)
    end

    # A NULL stays one through a cast to these. Another cast of a text has an input function, whose
    # result is not known while planning.
    GIN_NULL_CASTS = (AggregateExecution::NUMERIC + %w[boolean text]).freeze

    # The operand's value, :unknown when it is not known while planning. An
    # integer parameter keeps its value through a cast.
    def gin_operand(source)
      if source.kind == :array
        values = source.args.map { |argument| gin_operand(argument) }
        return values.include?(:unknown) ? :unknown : ArrayValue.new(values, element_type: source.type.delete_suffix('[]'))
      end
      if source.kind == :cast && source.args.first.kind == :param
        known = constant(source.args.first)
        return :unknown unless known
        return known.value if known.type == source.type || known.value.nil? && GIN_NULL_CASTS.include?(source.type)
        return known.value if integer_type?(source.type) && known.value.is_a?(Integer) && integer_in_range?(source.type, known.value)

        return :unknown
      end
      known = constant(source)
      known ? known.value : :unknown
    end

    # The facts belong to the column whether or not an index covers it, so
    # terms are extracted as a single-column index would.
    def gin_term_table(table, column)
      @gin_term_tables[[table.stored.object_id, column]] ||= begin
        index = { kind: 'gin', columns: [column], types: [table.column_type(column)], expressions: [column_expression(table, column)], opclasses: nil }
        table.stored.merge(native_auxiliary_indexes: { '' => index }, native_auxiliary_codec: table.stored[:native_auxiliary_codec] || table.codec)
      end
    end

    def gin_tree_estimate(tree, statistics, prefix)
      counts = tree[:terms].map { |term| term.byteslice(prefix..) }.map { |term| [gin_term_rows(term, statistics), term] }
      children = tree[:children].map { |child| gin_tree_estimate(child, statistics, prefix) }
      parts = counts.sort.map { |rows, _| GinEstimate.new(rows, rows) } + children
      if tree[:mode] == :any
        rows = parts.reduce(0) { |sum, part| EstimateMath.add(sum, part.rows) }
        return GinEstimate.new([rows, statistics.nonnull].min, parts.reduce(0) { |sum, part| EstimateMath.add(sum, part.entries) })
      end
      result = parts.first&.dup || GinEstimate.new(0, 0)
      parts.drop(1).each_with_index do |part, index|
        # A later term probes only the rows the earlier ones left.
        result.entries = EstimateMath.add(result.entries, index + 1 < counts.length ? result.rows : part.entries)
        result.rows = EstimateMath.scale(result.rows, part.rows, statistics.rows)
      end
      result
    end

    def gin_term_rows(term, statistics)
      return 0 if statistics.nonnull.zero?

      fact = statistics.fact
      facts = fact[:terms]
      frequency = facts[:entries].find { |key, _| key == term }&.last
      return [EstimateMath.scale(statistics.rows, frequency, fact[:analyzed_rows]), statistics.nonnull].min if frequency
      return 0 if facts[:untracked_rows].zero? && !fact[:stale]

      [[EstimateMath.scale(statistics.rows, (facts[:untracked_rows] + 1) / 2, fact[:analyzed_rows]), statistics.nonnull].min, 1].max
    end

    def gin_bound_estimate(table, access)
      bound = access.bound
      names = bound[:arm_names] || Array.new(bound[:arms].length, bound[:name])
      columns = []
      arms = bound[:arms].each_with_index.map do |(position, operator, source), index|
        column = table.stored[:native_auxiliary_indexes][names[index]][:columns][position]
        columns << column
        gin_term_estimate(table, column, operator, source) || (return nil)
      end
      estimate = bound[:combined] ? combine_gin_columns(table, arms, columns) : union_gin_arms(table, arms, columns, bound[:arm_names])
      estimate.pages = names.uniq.sum do |name|
        entries = bound[:combined] ? estimate.entries : arms.each_index.select { |index| names[index] == name }.sum { |index| arms[index].entries }
        nodes, height = index_shape(table, name)
        bounded_pages(EstimateMath.scale(nodes, entries, [1, gin_occurrences(table, name)].max), nodes, height)
      end
      estimate
    end

    def combine_gin_columns(table, arms, columns)
      result = arms.first.dup
      arms.drop(1).zip(columns.drop(1)) do |arm, column|
        result.rows = EstimateMath.scale(result.rows, arm.rows, table.statistics(column).rows)
        result.entries = EstimateMath.add(result.entries, arm.entries)
      end
      result
    end

    # A disjunction holds at most the rows its columns are not NULL in.
    def union_gin_arms(table, arms, columns, disjoint)
      rows = arms.reduce(0) { |sum, arm| EstimateMath.add(sum, arm.rows) }
      if disjoint
        distinct = columns.uniq
        limit = distinct.reduce(0) { |sum, column| EstimateMath.add(sum, table.statistics(column).nonnull) }
        limit = [limit, table.rows].min if distinct.length > 1
        rows = [rows, limit].min
      end
      GinEstimate.new(rows, arms.reduce(0) { |sum, arm| EstimateMath.add(sum, arm.entries) })
    end

    def gin_occurrences(table, name)
      table.stored[:native_auxiliary_indexes][name][:columns].uniq.sum do |column|
        fact = table.fact(column)
        next 0 unless fact && fact[:terms] && fact[:analyzed_rows].positive?

        EstimateMath.scale(table.rows, fact[:terms][:occurrences], fact[:analyzed_rows])
      end
    end
  end
end
