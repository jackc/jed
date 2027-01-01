# frozen_string_literal: true

module JedNative
  # Predicate selectivity (estimator.md §7) and its refinement by column
  # statistics (statistics.md §6). `table` is a PlanTable; an expression's
  # columns are numbered in the plan's row, so `table.offset` relates the two.
  module PlanSelectivity
    BoundTerm = Struct.new(:op, :source, :term)

    # The structural rule, which reads no statistics.
    def structural_selectivity(expression)
      return Selectivity::ALL unless expression

      shape = shape(expression)
      case shape.kind
      when :const then shape.value == true ? Selectivity::ALL : shape.value == false ? Selectivity::ZERO : Selectivity.of(:opaque)
      when :null then Selectivity::ZERO
      when :and
        combine_conjuncts(expression) { |left, _| left ? Selectivity.of(:paired_range) : nil }
      when :or, :in_list
        parts = disjuncts(expression)
        repeated = repeated_equalities(parts)
        Selectivity.any(parts.each_with_index.filter_map { |part, index| structural_selectivity(part) unless repeated[index] })
      when :not then structural_selectivity(shape.lhs).invert
      when :compare
        return Selectivity::ZERO if null_constant?(shape.lhs) || null_constant?(shape.rhs)

        case shape.op
        when '=' then Selectivity.of(:equality)
        when '<>' then Selectivity.of(:equality).invert
        else Selectivity.of(:inequality)
        end
      when :distinct then shape.negated ? Selectivity.of(:equality) : Selectivity.of(:equality).invert
      when :is_null then shape.negated ? Selectivity.of(:null_test).invert : Selectivity.of(:null_test)
      when :like, :regex then shape.negated ? Selectivity.of(:match).invert : Selectivity.of(:match)
      when :host_call then host_selectivity(expression)
      when :column then Selectivity.of(:boolean)
      when :quantified then quantified_selectivity(shape)
      when :subquery, :initplan
        return Selectivity.of(:opaque) if shape.kind == :subquery

        unknown_membership_selectivity(expression, shape)
      else Selectivity.of(:opaque)
      end
    end

    def host_selectivity(expression)
      return Selectivity.of(:opaque) unless expression.extra.is_a?(Hash) && expression.extra[:operator]

      Selectivity.of(expression.extra[:restrict] || :opaque)
    end

    def quantified_selectivity(shape)
      if not_all_array?(shape)
        return Selectivity::ZERO if null_array?(shape.rhs)

        elements = array_elements(shape.rhs)
        return Selectivity::ZERO if elements.any? { |element| null_constant?(element) }

        return equality_disjunction(elements).invert
      end
      return Selectivity.of(:opaque) unless any_array?(shape)

      equality_disjunction(array_elements(shape.rhs))
    end

    def any_array?(shape)
      shape.kind == :quantified && shape.op == '=' && !shape.all && array_operand?(shape.rhs)
    end

    def not_all_array?(shape)
      shape.kind == :quantified && shape.op == '<>' && shape.all && array_operand?(shape.rhs)
    end

    def null_array?(array)
      known = constant(array)
      !known.nil? && known.value.nil?
    end

    # An uncorrelated `x IN (SELECT ...)` that has not run stands for
    # default_array_elements unknown values.
    def unknown_membership_selectivity(expression, shape)
      membership = shape.value == :in || shape.value == :quantified && shape.op == '=' && !shape.all
      return Selectivity.of(:opaque) if !membership || shape.lhs.nil? || expression.extra[:row_value]

      result = equality_disjunction(Array.new(EstimatorData::DEFAULT_ARRAY_ELEMENTS) { expression })
      shape.negated ? result.invert : result
    end

    def equality_disjunction(elements)
      Selectivity.any(elements.map { |element| null_constant?(element) ? Selectivity::ZERO : Selectivity.of(:equality) })
    end

    # AND with paired ranges recognized in place: the first of a pair carries
    # the pair's estimate. The block returns the pair's selectivity, or for a
    # single conjunct nil to use the structural rule.
    def combine_conjuncts(expression)
      parts = conjuncts(expression)
      return Selectivity::ZERO if conjuncts_contradict?(parts)

      used = {}
      result = Selectivity::ALL
      parts.each_with_index do |part, index|
        next if used[index]

        pair = ((index + 1)...parts.length).find { |other| !used[other] && paired_range?(part, parts[other]) }
        if pair
          used[pair] = true
          result &= yield(part, parts[pair])
        else
          result &= yield(nil, part) || structural_selectivity(part)
        end
      end
      result
    end

    # `x = 1 OR x = 1` counts once. Only integer, boolean, text and NULL
    # literals are recognized as repeats.
    def repeated_equalities(parts)
      seen = Hash.new { |hash, key| hash[key] = [] }
      parts.map do |part|
        shape = shape(part)
        next false unless shape.kind == :compare && shape.op == '='

        operand, literal = if literal_operand?(shape.rhs) && !constant_expression?(shape.lhs)
          [shape.lhs, shape.rhs]
        elsif literal_operand?(shape.lhs) && !constant_expression?(shape.rhs)
          [shape.rhs, shape.lhs]
        end
        next false unless operand && (value = repeatable_value(literal))

        prior = seen[value]
        next true if prior.any? { |other| same_operand?(operand, other) }

        prior << operand
        false
      end
    end

    # What tells a repeatable literal from another, nil for any other one. An
    # integer compared with a decimal is still an integer here.
    def repeatable_value(literal)
      return nil unless literal.kind == :literal

      written = literal.extra if literal.extra.is_a?(Hash) && literal.extra[:native_integer_bound]
      type, value = written ? written.values_at(:type, :value) : [literal.type, literal.value]
      [type, value] if value.nil? || integer_type?(type) || %w[boolean text].include?(type)
    end

    # Statistics-aware ----------------------------------------------------

    def selectivity(expression, table)
      return Selectivity::ALL unless expression

      shape = shape(expression)
      case shape.kind
      when :and
        combine_conjuncts(expression) do |left, right|
          left ? paired_range_statistics(left, right, table) || Selectivity.of(:paired_range) : selectivity(right, table)
        end
      when :const, :null then structural_selectivity(expression)
      else remembered(:condition_selectivity, expression, table)
      end
    end

    # The same of a condition that is not a conjunction.
    def condition_selectivity(expression, table)
      shape = shape(expression)
      case shape.kind
      when :or, :in_list then disjunction_selectivity([expression], table)
      when :not
        size = size_filter(expression, table)
        return size[0] if size

        negated_leaf_statistics(shape.lhs, table) || selectivity(shape.lhs, table).invert
      else leaf_statistics(expression, table) || structural_selectivity(expression)
      end
    end

    def disjunction_selectivity(expressions, table)
      estimate = equality_disjunction_statistics(expressions, table)
      return estimate if estimate

      parts = expressions.flat_map { |expression| disjuncts(expression) }
      repeated = repeated_equalities(parts)
      Selectivity.any(parts.each_with_index.filter_map { |part, index| selectivity(part, table) unless repeated[index] })
    end

    def table_column(expression, table)
      return nil unless expression

      shape = shape(expression)
      shape.kind == :column ? table.local(shape.index) : nil
    end

    # [column, operator, literal] when one side is a bare column of the table.
    def column_comparison(expression, table)
      shape = shape(expression)
      return nil unless shape.kind == :compare

      column = table_column(shape.lhs, table)
      return [column, shape.op, shape.rhs] if column && statistics_literal?(shape.rhs)

      column = table_column(shape.rhs, table)
      return [column, PlanShape::FLIPPED[shape.op], shape.lhs] if column && statistics_literal?(shape.lhs)

      nil
    end

    # Column facts order no array, but know that nothing equals a NULL one.
    def statistics_literal?(expression) = literal_operand?(expression) && (shape(expression).kind != :const || !expression.type.to_s.end_with?('[]'))

    # A value's probe into a column's key order; nil when the column's
    # statistics cannot order it.
    def value_probe(value, type, table, column)
      return nil if value.nil?

      declared = table.columns[column][:type]
      if integer_type?(declared)
        return nil unless integer_type?(type) && value.is_a?(Integer)
        return ColumnStatistics::Probe.new(nil, value, value.negative? ? -1 : 1) unless integer_in_range?(declared, value)
      elsif declared == 'decimal'
        value = Decimal.new(value) if value.is_a?(Integer)
        return nil unless value.is_a?(Decimal)
      elsif PlanFacts::FLOAT_TYPES.include?(declared)
        return nil unless value.is_a?(Float)

        value = @engine.send(:normalize_scan_bound, declared, value)
        return nil if value == :unmatchable
      elsif declared != type || declared.end_with?('[]') || %w[json jsonb].include?(declared) || @engine.send(:composite_type?, declared)
        return nil
      end
      ColumnStatistics::Probe.new(table.key_body(column, table.storage_value(column, value)), value, 0)
    rescue Error
      nil
    end

    def literal_probe(source, table, column)
      known = constant(source)
      known && value_probe(known.value, shape(known).type, table, column)
    end

    # A key bound's source: a bpchar constant is the trimmed text the key
    # encodes, which orders no bpchar statistics.
    def key_source_probe(source, table, column) = key_text?(source) ? nil : literal_probe(source, table, column)

    def key_text?(source) = constant(source)&.type == 'bpchar'

    # A parameter over a column without common values reads the same row count
    # for every value, so the plan stays independent of the binding.
    def value_blind_rows(statistics, operator, table, column)
      return nil unless %w[= <>].include?(operator) && statistics.mcv.empty? && !statistics.complete? && statistics.ndv
      return nil if table.columns[column][:collation] && table.columns[column][:collation] != 'C'

      operator == '=' ? statistics.average_equality : statistics.nonnull - statistics.average_equality
    end

    def literal_rows(statistics, operator, source, table, column)
      parameter = shape(source).kind == :param
      if parameter && (rows = value_blind_rows(statistics, operator, table, column))
        return rows
      end
      probe = literal_probe(source, table, column)
      return statistics.comparison_rows(operator, probe) if probe
      return nil unless parameter && %w[= <>].include?(operator) && statistics.ndv

      operator == '=' ? statistics.average_equality : statistics.nonnull - statistics.average_equality
    end

    def leaf_statistics(expression, table)
      shape = shape(expression)
      estimate = prefix_like_statistics(shape, table) || gin_leaf_statistics(expression, shape, table)
      return estimate if estimate

      case shape.kind
      when :is_null
        column = table_column(shape.lhs, table)
        statistics = column && table.statistics(column)
        return statistics && Selectivity.measured(shape.negated ? statistics.nonnull : statistics.nulls, statistics.rows)
      when :column
        rows, statistics = boolean_column_rows(expression, table)
        return rows && Selectivity.measured(rows, statistics.rows)
      when :quantified
        if any_array?(shape)
          statistics, rows, = array_equality_statistics(shape, table)
          return statistics && Selectivity.measured(rows, statistics.rows)
        elsif not_all_array?(shape)
          statistics, rows, null = array_equality_statistics(shape, table)
          return nil unless statistics
          return Selectivity::ZERO if null || null_array?(shape.rhs)

          return Selectivity.measured(statistics.nonnull - rows, statistics.rows)
        end
      end
      size = size_filter(expression, table)
      return size[0] if size

      column, operator, source = column_comparison(expression, table)
      statistics = column && table.statistics(column)
      return nil unless statistics
      return Selectivity::ZERO if null_constant?(source)

      rows = literal_rows(statistics, operator, source, table, column)
      rows && Selectivity.measured(rows, statistics.rows)
    end

    def boolean_column_rows(expression, table)
      column = table_column(expression, table)
      return nil unless column && table.column_type(column) == 'boolean'

      statistics = table.statistics(column)
      probe = statistics && value_probe(true, 'boolean', table, column)
      probe && [statistics.equality_rows(probe), statistics]
    end

    # `text LIKE 'p%'` keeps every non-null value when the histogram's ends
    # both have the prefix.
    def prefix_like_statistics(shape, table)
      return nil unless shape.kind == :like && !shape.negated && !shape.insensitive

      pattern = constant(shape.rhs)
      return nil unless pattern && pattern.type == 'text' && pattern.value.is_a?(String) && pattern.value.end_with?('%')

      prefix = pattern.value.delete_suffix('%')
      return nil if prefix.match?(/[%_\\]/)

      column = table_column(shape.lhs, table)
      statistics = column && table.statistics(column)
      return nil unless statistics && statistics.mcv.empty? && !statistics.histogram.empty?

      ends = [statistics.histogram.first, statistics.histogram.last]
      return nil unless table.column_type(column) == 'text' && ends.all? { |value| value.to_s.b.start_with?(prefix.b) }

      Selectivity.measured(statistics.nonnull, statistics.rows)
    end

    def gin_leaf_statistics(expression, shape, table)
      return nil unless %i[array_function quantified json_contains json_key json_path host_call].include?(shape.kind)

      local = localize(expression, table)
      gin_term_columns(table).each do |column|
        key = column_expression(table, column)
        operator, source = @engine.send(:auxiliary_term, local, key, 'gin')
        next unless operator
        return nil if operator == '='

        statistics = table.statistics(column)
        return nil unless statistics && statistics.fact[:terms]

        value = gin_operand(source)
        if operator == '@>' && key.type.end_with?('[]') && value.respond_to?(:to_a) && !value.nil? && value.to_a.empty?
          return Selectivity.measured(statistics.nonnull, statistics.rows)
        end
        estimate = gin_term_estimate(table, column, operator, source)
        return estimate && Selectivity.measured(estimate.rows, statistics.rows)
      end
      nil
    end

    # Term facts exist for a column whether or not a GIN index does.
    def gin_term_columns(table)
      @gin_term_columns[table.stored] ||= table.columns.each_index.select { |column| table.fact(column)&.dig(:terms) }
    end

    # [statistics, matching rows, saw NULL] of `column = ANY (array)`.
    def array_equality_statistics(shape, table)
      column = table_column(shape.lhs, table)
      statistics = column && table.statistics(column)
      return nil unless statistics

      seen = {}
      rows = 0
      null = false
      array_elements(shape.rhs).each do |element|
        if null_constant?(element)
          null = true
          next
        end
        element = point_element(table.column_type(column), element)
        next if null_constant?(element)

        if (probe = literal_probe(element, table, column))
          identity = probe.key || probe.value
          next if seen[identity]

          seen[identity] = true
          rows += statistics.equality_rows(probe)
        else
          return nil unless statistics.ndv

          rows += statistics.average_equality
        end
        rows = [rows, statistics.nonnull].min
      end
      [statistics, rows, null]
    end

    # An element converted to a key's type; NULL when no key can equal it.
    def point_element(type, element)
      known = constant(element)
      return element if known.nil? || known.value.nil?

      point = @engine.send(:normalize_scan_bound, type, known.value)
      return literal(type, nil) if point == :unmatchable
      return literal(type, nil) if integer_type?(type) && point.is_a?(Integer) && !integer_in_range?(type, point)
      return element if point.equal?(known.value) || point.class == known.value.class

      literal(type, point)
    end

    def equality_literals(expressions, table)
      column = nil
      literals = expressions.flat_map { |expression| disjuncts(expression) }.map do |part|
        candidate, operator, source = column_comparison(part, table)
        return nil if candidate.nil? || operator != '=' || column && column != candidate

        column = candidate
        source
      end
      [column, literals]
    end

    # [rows, statistics, saw NULL] of an OR of equalities on one column.
    def equality_literal_rows(expressions, table)
      column, literals = equality_literals(expressions, table)
      statistics = column && table.statistics(column)
      return nil unless statistics

      seen = {}
      rows = 0
      null = false
      literals.each do |source|
        if null_constant?(source)
          null = true
          next
        end
        if (probe = literal_probe(source, table, column))
          identity = probe.key || probe.value
          next if seen[identity]

          seen[identity] = true
          rows += statistics.equality_rows(probe)
        elsif shape(source).kind == :param
          return nil unless statistics.ndv

          rows += statistics.average_equality
        end
        rows = [rows, statistics.nonnull].min
      end
      [rows, statistics, null]
    end

    def equality_disjunction_statistics(expressions, table)
      rows, statistics, = equality_literal_rows(expressions, table)
      rows && Selectivity.measured(rows, statistics.rows)
    end

    # NOT of a leaf complements within the non-null rows.
    def negated_leaf_statistics(expression, table)
      if equality_literals([expression], table)
        rows, statistics, null = equality_literal_rows([expression], table)
        return nil unless statistics

        return Selectivity.measured(null ? 0 : statistics.nonnull - rows, statistics.rows)
      end
      shape = shape(expression)
      if shape.kind == :and
        estimate = negated_range_statistics(shape.lhs, shape.rhs, table)
        return estimate if estimate
      end
      column, operator, source = column_comparison(expression, table)
      if column
        statistics = table.statistics(column)
        return nil unless statistics
        return Selectivity::ZERO if null_constant?(source)

        rows = literal_rows(statistics, operator, source, table, column)
        return rows && Selectivity.measured(statistics.nonnull - rows, statistics.rows)
      end
      return nil unless shape.kind == :column

      rows, statistics = boolean_column_rows(expression, table)
      rows && Selectivity.measured(statistics.nonnull - rows, statistics.rows)
    end

    # [column, lower operator, lower source, upper operator, upper source]
    def range_sides(left, right, table)
      column, operator, source = column_comparison(left, table)
      other, other_operator, other_source = column_comparison(right, table)
      return nil if column.nil? || column != other

      sides = [operator, source, other_operator, other_source]
      sides = [other_operator, other_source, operator, source] unless operator.start_with?('>')
      return nil unless %w[> >=].include?(sides[0]) && %w[< <=].include?(sides[2])

      [column, *sides]
    end

    def paired_range_statistics(left, right, table)
      if (size = size_filter(left, table))
        other = size_filter(right, table)
        return other && size[0] & other[0]
      end
      column, lower_operator, lower, upper_operator, upper = range_sides(left, right, table)
      statistics = column && table.statistics(column)
      return nil unless statistics

      rows = rows_between(table, column, lower_operator, lower, upper_operator, upper)
      rows && Selectivity.measured(rows, statistics.rows)
    end

    # The rows that statistics put between two bounds; nil when they cannot order one of them.
    # The plan depends on this count and not on the values of parameters, so it serves all that give it.
    def rows_between(table, column, lower_operator, lower, upper_operator, upper)
      key = [table.stored.object_id, column, lower_operator, bound_identity(lower), upper_operator, bound_identity(upper)]
      known = @rows_between[key]
      return known.last if known

      bounds = [table, column, lower_operator, lower, upper_operator, upper]
      rows = measure_between(bounds, @params)
      @rows_between[key] = [bounds, rows] if [lower, upper].any? { |source| shape(source).kind == :param }
      rows
    end

    # A filter and a key bound hold the same parameter in expressions of their own.
    def bound_identity(source) = shape(source).kind == :param ? [shape(source).value, shape(source).type] : source.object_id

    def measure_between(bounds, params)
      table, column, lower_operator, lower, upper_operator, upper = bounds
      lower, upper = [lower, upper].map do |source|
        source = shape(source)
        case source.kind
        when :const then value_probe(source.value, source.type, table, column)
        when :param then value_probe(params[source.value], source.type, table, column) if params && source.value < params.length
        end
      end
      table.statistics(column).paired_rows(lower, lower_operator, upper, upper_operator) if lower && upper
    end

    def negated_range_statistics(left, right, table)
      column, lower_operator, lower, upper_operator, upper = range_sides(left, right, table)
      return nil unless column

      if null_constant?(lower)
        return Selectivity::ZERO if null_constant?(upper)

        return source_selectivity(table, column, upper_operator == '<=' ? '>' : '>=', upper)
      end
      return source_selectivity(table, column, lower_operator == '>=' ? '<' : '<=', lower) if null_constant?(upper)

      statistics = table.statistics(column)
      positive = statistics && paired_range_statistics(left, right, table)
      positive && Selectivity.measured(statistics.nonnull - positive.rows(statistics.rows), statistics.rows)
    end

    # Key bounds ----------------------------------------------------------

    def source_selectivity(table, column, operator, source, key: false)
      statistics = table.statistics(column)
      return nil unless statistics
      return Selectivity::ZERO if null_constant?(source)

      kind = shape(source).kind
      if kind == :param && (rows = value_blind_rows(statistics, operator, table, column))
        return Selectivity.measured(rows, statistics.rows)
      end
      return nil if key && key_text?(source)

      probe = literal_probe(source, table, column)
      return Selectivity.measured(statistics.comparison_rows(operator, probe), statistics.rows) if probe
      return nil unless %i[param column sibling outer].include?(kind) && operator == '=' && statistics.ndv

      Selectivity.measured(statistics.average_equality, statistics.rows)
    end

    # Several lower (or upper) bounds keep only the tightest readable one.
    def tightest_bound(table, column, terms, lower)
      strict, inclusive = lower ? %w[> >=] : %w[< <=]
      side = terms.select { |term| term.op == strict || term.op == inclusive }
      return side.first if side.length < 2

      tightest = key = unread = nil
      side.each do |term|
        return term if null_constant?(term.source)

        probe = key_source_probe(term.source, table, column)
        unless probe
          unread ||= term
          next
        end
        next if probe.beyond != 0 && probe.beyond.negative? == lower

        position = probe.beyond.zero? ? probe.key : lower ? ("\xFF".b * 9) : ''.b
        order = tightest ? position <=> key : 1
        order = -order if tightest && !lower
        if order.positive? || order.zero? && term.op == strict && tightest.op != strict
          tightest = term
          key = position
        end
      end
      tightest || unread || side.first
    end

    def terms_statistics(table, column, terms)
      return Selectivity::ALL if terms.empty?

      # Without statistics no bound is read, and the plan does not depend on it.
      return nil unless table.statistics(column)

      equality = terms.find { |term| term.op == '=' }
      return source_selectivity(table, column, '=', equality.source, key: true) if equality

      lower = tightest_bound(table, column, terms, true)
      upper = tightest_bound(table, column, terms, false)
      unless lower && upper
        only = lower || upper
        return source_selectivity(table, column, only.op, only.source, key: true)
      end
      statistics = table.statistics(column)
      return nil if [lower.source, upper.source].any? { |source| literal_operand?(source) && shape(source).type == 'bpchar' }

      rows = rows_between(table, column, lower.op, lower.source, upper.op, upper.source)
      rows && Selectivity.measured(rows, statistics.rows)
    end

    def terms_structural(terms, type)
      return Selectivity::ALL if terms.empty?

      lower = upper = equal = false
      terms.each_with_index do |term, index|
        return Selectivity::ZERO if null_constant?(term.source)
        return Selectivity::ZERO if term.op == '=' && impossible_integer?(term.source, type)
        return Selectivity::ZERO if terms.first(index).any? { |prior| bounds_contradict?(prior.op, prior.source, term.op, term.source, key_sources: true) }

        case term.op
        when '=' then equal = true
        when '>', '>=' then lower = true
        else upper = true
        end
      end
      return Selectivity.of(:equality) if equal

      Selectivity.of(lower && upper ? :paired_range : :inequality)
    end

    def impossible_integer?(source, type)
      shape = shape(source)
      shape.kind == :const && integer_type?(type) && shape.value.is_a?(Integer) && !integer_in_range?(type, shape.value)
    end

    def impossible_equalities?(sources, type)
      sources.each_with_index.any? do |source, index|
        null_constant?(source) || impossible_integer?(source, type) ||
          sources.first(index).any? { |prior| bounds_contradict?('=', prior, '=', source, key_sources: true) }
      end
    end

    # Metadata size filters ------------------------------------------------

    # [selectivity, assumed width] of `octet_length(text column) < n`, whose
    # lengths are taken as uniform between 0 and twice the average width.
    def size_filter(expression, table, column = nil)
      shape = shape(expression)
      negated = shape.kind == :not
      shape = shape(shape.lhs) if negated
      return nil unless shape.kind == :compare

      length, bound, operator = shape.lhs, shape.rhs, shape.op
      length, bound, operator = bound, length, PlanShape::FLIPPED[operator] unless shape(length).kind == :call
      call = shape(length)
      return nil unless call.kind == :call && %w[octet_length bit_length].include?(call.op) && call.args.length == 1
      return nil unless %w[< <= > >=].include?(operator)

      bound_shape = shape(bound)
      return nil unless bound_shape.kind == :param || bound_shape.kind == :const && bound_shape.value.is_a?(Integer)

      ordinal = table_column(call.args[0], table)
      return nil if ordinal.nil? || column && ordinal + table.offset != column || table.column_type(ordinal) != 'text'

      statistics = table.statistics(ordinal)
      if statistics
        width = statistics.average_width
        return nil if width.nil? || width.zero? || statistics.nonnull.zero?
      else
        width = wide_density(table)
        return nil if width.zero?
        return [Selectivity.measured(1, 2), width] unless column
      end
      cut = constant(bound)&.value
      return nil unless cut.is_a?(Integer) && cut.positive?

      cut -= 1 if ['<', '>='].include?(operator)
      cut /= 8 if call.op == 'bit_length'
      width = [width, [cut, @engine.storage_page_size].min].max unless statistics
      high = EstimateMath.mul(2, width)
      cut = [cut, high].min
      span = high - cut
      if ['<', '<='].include?(operator) != negated
        span = EstimateMath.add(cut, 1)
        width = cut / 2
      elsif cut < high
        width = cut + 1 + (high - cut - 1) / 2
      end
      return [Selectivity.measured(1, 2), width] unless statistics

      rows = EstimateMath.ceil_mul_div(statistics.nonnull, span, EstimateMath.add(high, 1))
      [Selectivity.measured([1, rows].max, statistics.rows), width]
    end

    # Average bytes per column of a table whose rows are wide, else 0.
    def wide_density(table)
      return 0 if table.stored[:database] || table.stored[:temporary]

      rows = table.rows
      return 0 if rows < EstimatorData::DEFAULT_DISTINCT_VALUES

      width = EstimateMath.mul(table.nodes, @engine.storage_page_size) / rows / table.columns.length
      width >= EstimatorData::WIDE_COLUMN_BYTES ? width : 0
    end
  end
end
