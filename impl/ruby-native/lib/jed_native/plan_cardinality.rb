# frozen_string_literal: true

module JedNative
  # Row counts and value widths of a SELECT's joins and groups (estimator.md
  # §7, statistics.md §6).
  module PlanCardinality
    HYPOTHETICAL = %w[rank dense_rank percent_rank cume_dist].freeze

    def base_table(relation)
      return nil unless relation.base?

      @plan_tables[relation] ||= PlanTable.new(@engine, relation.stored, relation.offset, nullable: relation.nullable)
    end

    # [table, local ordinal] of an input-row slot of a base table.
    def base_column(plan, slot)
      relation = plan.relations.find { |candidate| candidate.range.cover?(slot) }
      relation&.base? ? [base_table(relation), slot - relation.offset] : nil
    end

    def column_statistics(plan, slot)
      table, column = base_column(plan, slot)
      table&.statistics(column)
    end

    # The one relation an expression reads: an ordinal, nil for none, or
    # :several. A node the estimator does not look into reads none.
    def predicate_owner(plan, expression)
      shape = shape(expression)
      case shape.kind
      when :column then plan.relation_of(shape.index)
      when :and, :or, :in_list
        flatten(expression, shape.kind).reduce(nil) { |owner, part| owner == :several ? owner : merge_owner(owner, predicate_owner(plan, part)) }
      when :compare, :distinct, :like, :quantified, :json_contains, :json_key
        merge_owner(predicate_owner(plan, shape.lhs), predicate_owner(plan, shape.rhs))
      when :not, :is_null then predicate_owner(plan, shape.lhs)
      when :subquery, :initplan then shape.value == :in && shape.lhs ? predicate_owner(plan, shape.lhs) : nil
      when :array_function then merge_owner(predicate_owner(plan, shape.args[0]), predicate_owner(plan, shape.args[1]))
      when :call
        metadata = %w[octet_length bit_length].include?(shape.op) && shape(shape.args[0]).kind == :column
        metadata ? predicate_owner(plan, shape.args[0]) : nil
      end
    end

    def merge_owner(left, right)
      return :several if left == :several || right == :several || left && right && left != right

      left || right
    end

    # `larger` is the larger join input: a key domain is no larger than the
    # rows that reach the join.
    def plan_selectivity(plan, expression, larger = 0)
      return Selectivity::ALL unless expression

      shape = shape(expression)
      if shape.kind == :compare && shape.op == '=' && shape(shape.lhs).kind == :column && shape(shape.rhs).kind == :column
        matched = join_key_selectivity(plan, shape(shape.lhs).index, shape(shape.rhs).index, larger)
        return matched if matched
      end
      owner = predicate_owner(plan, expression)
      if owner.is_a?(Integer) && plan.relations[owner].base?
        return selectivity(expression, base_table(plan.relations[owner]))
      end
      case shape.kind
      when :and then plan_selectivity(plan, shape.lhs, larger) & plan_selectivity(plan, shape.rhs, larger)
      when :or then plan_selectivity(plan, shape.lhs) | plan_selectivity(plan, shape.rhs)
      when :in_list then in_list_selectivity(plan, disjuncts(expression))
      when :not then plan_selectivity(plan, shape.lhs).invert
      else structural_selectivity(expression)
      end
    end

    # The longest prefix one base table owns is one disjunction over it.
    def in_list_selectivity(plan, operands)
      owners = []
      operands.each { |operand| owners << (owners.empty? ? predicate_owner(plan, operand) : merge_owner(owners.last, predicate_owner(plan, operand))) }
      count = (operands.length - 1).downto(2).find { |size| owners[size - 1].is_a?(Integer) && plan.relations[owners[size - 1]].base? } || 1
      first = if count == 1
        plan_selectivity(plan, operands.first)
      else
        disjunction_selectivity(operands.first(count), base_table(plan.relations[owners[count - 1]]))
      end
      Selectivity.any([first] + operands.drop(count).map { |operand| plan_selectivity(plan, operand) })
    end

    def join_key_selectivity(plan, left, right, larger)
      return nil if plan.relation_of(left) == plan.relation_of(right)

      left, right = column_statistics(plan, left), column_statistics(plan, right)
      return nil unless left&.ndv && right&.ndv

      population = EstimateMath.mul(left.rows, right.rows)
      rows = EstimateMath.ceil_mul_div(left.nonnull, right.nonnull, key_domain(left, right, larger))
      Selectivity.measured([rows, population].min, population)
    end

    def key_domain(left, right, larger)
      domain = [1, left.ndv, right.ndv].max
      larger.positive? && domain <= [left.rows, right.rows].min ? [domain, larger].min : domain
    end

    # Groups --------------------------------------------------------------

    # Grouping keys without those a grouped primary key determines.
    def independent_keys(plan)
      keys = plan.group_keys
      return keys if plan.relations.length < 2 || plan.group_sets.length != 1 || plan.joins.any? { |join| join.kind != :inner }

      plan.relations.each do |relation|
        next unless relation.base?

        primary = base_table(relation).primary_key.map { |ordinal| relation.offset + ordinal }
        next if primary.empty? || !(primary - keys).empty?

        keys = keys.reject { |key| relation.range.cover?(key) && !primary.include?(key) }
      end
      keys
    end

    def group_expression(plan, key)
      index = key - plan.input_width
      index.negative? ? nil : plan.group_expressions[index]
    end

    def integer_constant(expression)
      value = expression && constant(expression)&.value
      value if value.is_a?(Integer)
    end

    # CASE WHEN v > 0 THEN k / 10 END groups by the buckets of k among the rows
    # the test keeps, plus one NULL group. [groups, groups HAVING keeps or nil].
    def conditional_groups(plan, input)
      return nil unless plan.relations.length == 1 && plan.group_sets.length == 1 && plan.group_keys.length == 1

      expression = group_expression(plan, plan.group_keys.first)
      return nil unless expression && shape(expression).kind == :case

      operand, branches, otherwise = shape(expression).args
      return nil unless operand.nil? && branches.length == 1 && (otherwise.nil? || shape(otherwise).kind == :null)

      test, key = branches.first
      compare = shape(test)
      return nil unless compare.kind == :compare && comparison_collation(test) == '' && shape(compare.lhs).kind == :column &&
                        shape(compare.rhs).kind == :const && compare.rhs.value.is_a?(Integer)

      divisor = 1
      quotient = shape(key)
      if quotient.kind == :arithmetic && quotient.op == '/' && integer_type?(key.type) && shape(quotient.rhs).kind == :const && quotient.rhs.value.is_a?(Integer) && quotient.rhs.value.positive?
        divisor = quotient.rhs.value
        key = quotient.lhs
      end
      return nil unless shape(key).kind == :column && key.value != compare.lhs.value

      table, column = base_column(plan, key.value)
      return nil unless table && integer_type?(table.column_type(column)) && integer_type?(table.column_type(table.local(compare.lhs.value)))

      taken = selectivity(test, table).rows(input)
      statistics = table.statistics(column)
      active = statistics ? EstimateMath.ceil_mul_div(taken, statistics.nonnull, statistics.rows) : taken
      buckets = quotient_buckets(table, column, divisor, active, statistics)
      groups = buckets + (active < input ? 1 : 0)
      [groups, sum_of_tested_column?(plan, test) ? buckets + (active < taken ? 1 : 0) : nil]
    end

    # HAVING sum(v) > 0 above CASE WHEN v > 0 keeps every bucket.
    def sum_of_tested_column?(plan, test)
      return false unless plan.having

      having, tested = shape(plan.having), shape(test)
      return false unless having.kind == :compare && having.op == tested.op && %w[< >].include?(having.op) && tested.rhs.value.zero?
      return false unless shape(having.lhs).kind == :column && shape(having.rhs).kind == :const && having.rhs.value == 0

      call = plan.aggregates[having.lhs.value - plan.group_keys.length] if having.lhs.value >= plan.group_keys.length
      return false unless call && call.value == 'sum' && !call.extra[:distinct] && call.extra[:filter_expr].nil?

      argument = call.args.first
      %w[i16 i32 i64 decimal].include?(argument.type) && shape(argument).kind == :column && argument.value == tested.lhs.value
    end

    def bucket_span(low, high) = [high - low, EstimatorData::MAX_ESTIMATE - 1].min + 1

    def quotient_buckets(table, column, divisor, active, statistics)
      return 0 if active.zero?
      return active if divisor == 1 && table.primary_key == [column]

      if statistics&.ndv.nil?
        bits = Types::INTEGER_BITS.fetch(table.column_type(column))
        limit = 1 << (bits - 1)
        upper = [active, bucket_span(-(limit / divisor), (limit - 1) / divisor)].min
        return (upper + 1) / 2
      end
      buckets = [active, statistics.ndv].min
      return buckets if divisor == 1 || !statistics.complete? && statistics.histogram.empty?

      common = statistics.common_values
      return [buckets, common.map { |value| EstimateMath.quotient(value, divisor) }.uniq.length].min if statistics.complete?

      values = common + [statistics.histogram.first, statistics.histogram.last]
      [buckets, bucket_span(EstimateMath.quotient(values.min, divisor), EstimateMath.quotient(values.max, divisor))].min
    end

    # [buckets, relation offset] of substr(text column, constant, constant),
    # counted over the values the statistics hold.
    def substring_buckets(plan, expression)
      shape = shape(expression)
      return nil unless shape.kind == :call && %w[substr substring].include?(shape.op) && shape.args.length == 3 && shape(shape.args[0]).kind == :column

      start, length = integer_constant(shape.args[1]), integer_constant(shape.args[2])
      limit = EstimatorData::STATISTICS_MAX_VALUE_BYTES
      return nil unless start&.between?(1, limit) && length&.between?(0, limit)

      table, column = base_column(plan, shape.args[0].value)
      return nil unless table && table.column_type(column) == 'text' && [nil, 'C'].include?(table.columns[column][:collation])

      statistics = table.statistics(column)
      return nil unless statistics&.ndv && (statistics.complete? || !statistics.histogram.empty?)

      seen = {}
      collapsed = false
      (statistics.common_values + statistics.histogram).each do |value|
        key = value[start - 1, length] || ''
        collapsed ||= seen.key?(key) && seen[key] != value
        seen[key] = value
      end
      return nil if seen.empty? || !statistics.complete? && !collapsed

      [[seen.length, statistics.ndv].min + (statistics.nulls.positive? ? 1 : 0), table.offset]
    end

    # Distinct combinations of `keys` among `input` rows. `skip_null` names a
    # key whose NULLs do not form a group (a DISTINCT aggregate's argument).
    def key_buckets(plan, keys, input, skip_null = nil)
      return 1 if keys.empty?

      if plan.relations.length == 1 && plan.relations.first.base?
        table = base_table(plan.relations.first)
        primary = table.primary_key.map { |ordinal| table.offset + ordinal }
        return input if !primary.empty? && (primary - keys).empty?
      end
      groups = 1
      unknown = EstimatorData::DEFAULT_DISTINCT_VALUES
      parts = [[input, 1]]
      owner = nil
      partition = keys.uniq.length > 1
      keys.uniq.each do |key|
        buckets = offset = statistics = nil
        table, column = base_column(plan, key)
        if table
          offset = table.offset
          statistics = table.statistics(column)
          if statistics&.ndv
            buckets = statistics.ndv
            buckets = EstimateMath.add(buckets, 1) if key != skip_null && statistics.nulls.positive?
          elsif table.column_type(column) == 'boolean'
            buckets = key == skip_null ? 2 : 3
          end
        end
        if (expression = group_expression(plan, key))
          shape = shape(expression)
          if shape.kind == :arithmetic && shape.op == '%' && integer_type?(expression.type)
            divisor = integer_constant(shape.rhs)
            buckets = 2 * divisor if divisor&.between?(1, EstimatorData::DEFAULT_DISTINCT_VALUES / 2)
          else
            buckets, offset = substring_buckets(plan, expression)
          end
        end
        unless buckets
          buckets = unknown
          unknown = EstimatorData::ADDITIONAL_KEY_BUCKETS
        end
        groups = EstimateMath.mul(groups, buckets)
        partition = false if offset.nil? || owner && owner != offset
        next unless partition

        owner = offset
        parts = split_buckets(parts, buckets, statistics)
      end
      groups = parts.reduce(0) { |sum, (rows, buckets)| EstimateMath.add(sum, [rows, buckets].min) } if partition && parts.length > 1
      [groups, input].min
    end

    # Common values group apart from the rest: each part splits in two.
    def split_buckets(parts, buckets, statistics)
      count = statistics ? statistics.mcv.length : 0
      if parts.length < 4 && count.positive? && count < buckets
        common = statistics.nonnull - statistics.residual
        if common.positive? && common < statistics.rows
          halves = parts.map { |rows, _| EstimateMath.ceil_mul_div(rows, common, statistics.rows) }
          return parts.zip(halves).map { |(_, size), half| [half, EstimateMath.mul(size, count)] } +
                 parts.zip(halves).map { |(rows, size), half| [rows - half, EstimateMath.mul(size, buckets - count)] }
        end
      end
      parts.map { |rows, size| [rows, EstimateMath.mul(size, buckets)] }
    end

    def capped_combinations(rows, count)
      limit = 1
      count.times { limit = EstimateMath.mul(limit, EstimatorData::DEFAULT_DISTINCT_VALUES) }
      [rows, limit].min
    end

    def distinct_on_rows(plan, input)
      slots = plan.order.first(plan.distinct_on).map(&:slot)
      return key_buckets(plan, slots, input) if !plan.aggregate && slots.all? { |slot| slot < plan.input_width }

      capped_combinations(input, slots.length)
    end

    # Widths --------------------------------------------------------------

    def hash_work(width) = width <= 8 ? width : 8 + (width - 1) / 8

    # The bytes of one key column over `rows` rows, in `unit`s.
    def payload(plan, slot, rows, unit)
      expression = group_expression(plan, slot) if unit == PlanUnits::HASH_KEY
      if expression
        return 0 unless %w[text bpchar bytea decimal].include?(expression.type)

        width = EstimatorData::DEFAULT_PAYLOAD_BYTES
        shape = shape(expression)
        if shape.kind == :call && %w[substr substring].include?(shape.op) && shape.args.length == 3
          length = integer_constant(shape.args[2])
          width = [width, length].min if length && !length.negative?
        end
        return EstimateMath.mul(rows, hash_work(width))
      end
      table, column = base_column(plan, slot)
      return 0 if table.nil? || rows.zero?

      type = table.column_type(column)
      return 0 unless text_type?(type) || unit != PlanUnits::VALUE_BLOCK && %w[bytea decimal].include?(type)

      width = EstimatorData::DEFAULT_PAYLOAD_BYTES
      statistics = table.statistics(column)
      if statistics
        rows = EstimateMath.ceil_mul_div(statistics.nonnull, rows, statistics.rows)
        width = statistics.average_width if statistics.average_width && type != 'decimal'
      elsif type != 'decimal'
        density = wide_density(table)
        width = density unless density.zero?
      end
      width = hash_work(width) if unit == PlanUnits::HASH_KEY
      width /= CharacterWork::BYTES_PER_BLOCK if unit == PlanUnits::VALUE_BLOCK
      EstimateMath.mul(width, rows)
    end

    def element_count(plan, expression)
      known = known_array_length(expression)
      return known if known
      return EstimatorData::DEFAULT_ARRAY_ELEMENTS unless shape(expression).kind == :column

      table, column = base_column(plan, expression.value)
      fact = table&.fact(column)
      if fact && fact[:terms] && fact[:analyzed_rows] > fact[:null_count]
        return EstimateMath.ceil_mul_div(1, fact[:terms][:occurrences], fact[:analyzed_rows] - fact[:null_count])
      end
      EstimatorData::DEFAULT_STORED_ELEMENTS
    end

    # value_block units: characters counted by length(), elements compared by
    # the array operators.
    def traversal(plan, expression, rows)
      return 0 if expression.nil? || rows.zero?

      shape = shape(expression)
      case shape.kind
      when :call
        return 0 unless shape.op == 'length' && shape.args.length == 1

        argument = shape(shape.args[0])
        return payload(plan, argument.index, rows, PlanUnits::VALUE_BLOCK) if argument.kind == :column

        text = constant(shape.args[0])
        return 0 unless text && text_type?(text.type) && text.value.is_a?(String)

        EstimateMath.mul(text.value.bytesize / CharacterWork::BYTES_PER_BLOCK, rows)
      when :array_function
        return 0 if shape.args.any? { |argument| null_constant?(argument) }

        left, right = shape.args.map { |argument| element_count(plan, argument) }
        EstimateMath.mul(rows, EstimateMath.add(EstimateMath.mul(4, EstimateMath.add(left, right)), EstimateMath.mul(left, right)))
      # An IN list is priced only as a part of an OR.
      when :and, :or then chain_traversal(plan, flatten(expression, *(shape.kind == :and ? [:and] : %i[or in_list])), rows, shape.kind == :and)
      when :compare then EstimateMath.add(traversal(plan, shape.lhs, rows), traversal(plan, shape.rhs, rows))
      else 0
      end
    end

    # A conjunct runs on the rows the conjuncts before it keep.
    def chain_traversal(plan, parts, rows, conjunctive)
      total = first = 0
      parts.each_with_index do |part, index|
        work = traversal(plan, part, rows)
        next if work.zero?

        if conjunctive && index > first
          parts[first...index].each { |prior| rows = structural_selectivity(prior).rows(rows) }
          first = index
          work = traversal(plan, part, rows)
        end
        total = EstimateMath.add(total, work)
      end
      total
    end

    # length(c) above a filter on octet_length(c) reads values of the size the
    # filter keeps.
    def aggregate_traversal(plan, expression, rows)
      if plan.relations.length == 1 && plan.filter && expression && shape(expression).kind == :call && shape(expression).op == 'length'
        argument = shape(shape(expression).args[0])
        table, = base_column(plan, argument.index) if argument.kind == :column
        size = table && size_filter(plan.filter, table, argument.index)
        return EstimateMath.mul(rows, size[1] / CharacterWork::BYTES_PER_BLOCK) if size
      end
      traversal(plan, expression, rows)
    end

    def codec = @codec ||= @engine.send(:statistics_codec)

    def key_width(plan, slot, type)
      width = codec.fixed_width(type)
      return width if width

      average = column_statistics(plan, slot)&.average_width
      average ? [1, average].max : EstimatorData::DEFAULT_VARIABLE_KEY_BYTES
    end
  end
end
