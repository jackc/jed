# frozen_string_literal: true

module JedNative
  # VALUES bodies and set operations share recursive type unification, but their
  # query boundaries are meaningful: VALUES finalizes an all-NULL column to text,
  # while a SELECT operand's unknown column can adopt the other operand's type.
  module QueryComposition
    def common_type(left, right)
      left, right = Types.normalize(left), Types.normalize(right)
      if left.end_with?('[]') && right.end_with?('[]')
        # Two arrays unify by their element types (types.md §4, array.md §5);
        # an input that cannot be converted is 42846.
        a, b = left[0...-2], right[0...-2]
        return left if a == b
        raise Error.new('42804', "types #{left} and #{right} cannot be matched") if a == 'record' || b == 'record'
        begin
          return "#{common_type(a, b)}[]"
        rescue Error => error
          raise unless error.sqlstate == '42804'
          raise Error.new('42846', "could not convert type #{right} to #{left}")
        end
      end
      super(left, right)
    end

    def select_values(stmt, relation_only: false)
      raise Error.new('42803', 'aggregate functions are not allowed in VALUES') if local_aggregate?(stmt[:rows])
      width = stmt[:rows].first&.length || 0
      raise Error.new('42601', 'VALUES lists must all be the same length') unless stmt[:rows].all? { |row| row.length == width }
      compiled = stmt[:rows].map do |row|
        row.map do |node|
          raise Error.new('42601', 'DEFAULT is only allowed in an INSERT VALUES slot', position: SourcePosition.of(node)) if node[:kind] == :default
          compile(node, [])
        end
      end
      # A VALUES column is a common-type site: bare literals read as its type.
      width.times do |index|
        adapt_site_literals(compiled.map { |row| row[index] })
      rescue Error => error
        raise place_column_error(error, stmt[:rows].map { |row| row[index] })
      end
      types = Array.new(width, 'unknown')
      memory_owner = query_memory_owner if @query_memory
      rows = compiled.map do |row|
        charge_checked
        values = row.each_with_index.map do |expr, index|
          type, value = values_cell(expr)
          types[index] = common_type(types[index], type)
          value
        rescue Error => error
          raise place_column_error(error, stmt[:rows].map { |nodes| nodes[index] })
        end
        query_memory_add_row(memory_owner, values) if @query_memory
        values
      end
      columns = types.each_with_index.map do |type, index|
        { name: "column#{index + 1}", type: type == 'unknown' ? 'text' : type, table: '*VALUES*' }
      end
      rows.map! { |row| row.each_with_index.map { |value, index| cast_value(value, columns[index][:type]) } }
      relation = Relation.new(columns: columns, rows: rows)
      query_memory_attach(relation, memory_owner) if @query_memory
      relation = apply_query_tail(stmt, relation, set_operation: false)
      charge_checked(relation.rows.length) unless relation_only
      relation
    end

    def select_set(stmt)
      left = nested_execution(whole: true) { select_arm(stmt, :left) }
      right = nested_execution(whole: true) { select_arm(stmt, :right) }
      columns, literal_sides = set_operation_columns(stmt, left.columns, right.columns)
      operation = stmt[:op].to_s
      lrows, rrows = [[left, :left], [right, :right]].map do |relation, side|
        relation.rows.map do |row|
          row.each_with_index.map do |value, index|
            # A bare literal arm is read through the column type's input.
            source = literal_sides[index] == side ? 'text' : nil
            cast_value(value, columns[index][:type], source_type: source)
          end
        end
      end
      if @query_memory
        memory_owner = query_memory_owner
        [left, right].each do |relation|
          owner = relation.instance_variable_get(:@native_memory_owner)
          if owner
            memory_owner.bytes += owner.bytes
            owner.bytes = 0
          end
        end
        reserve_coercion_growth(memory_owner, left.rows, lrows)
        reserve_coercion_growth(memory_owner, right.rows, rrows)
      end
      unless operation == 'union' && stmt[:all]
        lrows.each { |row| charge_hash_keys(row) }
        rrows.each { |row| charge_hash_keys(row) }
      end
      if @query_memory
        state_owner = query_memory_owner
        types = columns.map { |column| column[:type] }
        remember = lambda do |set, row|
          unless set.key?(grouping_key(row))
            query_memory_add(state_owner, MemorySchedule::ENTRY + query_memory_key_bytes(row, types))
            set[grouping_key(row)] = 0
          end
          set[grouping_key(row)] += 1
        end
        seen = {}
        rows = if operation == 'union'
          (lrows + rrows).select do |row|
            next true if stmt[:all]
            next false if seen.key?(grouping_key(row))
            remember.call(seen, row)
            true
          end
        else
          counts = {}
          rrows.each { |row| remember.call(counts, row) }
          lrows.select do |row|
            found = counts.fetch(grouping_key(row), 0).positive?
            counts[grouping_key(row)] -= 1 if found && stmt[:all]
            next false unless operation == 'intersect' ? found : !found
            next true if stmt[:all]
            next false if seen.key?(grouping_key(row))
            remember.call(seen, row)
            true
          end
        end
        query_memory_release(state_owner)
        retained = rows.sum { |row| query_memory_row_bytes(row, columns) }
        if retained > memory_owner.bytes
          query_memory_add(memory_owner, retained - memory_owner.bytes)
        else
          query_memory_release(memory_owner, memory_owner.bytes - retained)
        end
      else
        rows = case operation
             when 'union' then stmt[:all] ? lrows + rrows : (lrows + rrows).uniq { |row| grouping_key(row) }
             when 'intersect', 'except'
               counts = rrows.map { |row| grouping_key(row) }.tally
               input = stmt[:all] ? lrows : lrows.uniq { |row| grouping_key(row) }
               input.select do |row|
                 found = counts.fetch(grouping_key(row), 0).positive?
                 counts[grouping_key(row)] -= 1 if found && stmt[:all]
                 operation == 'intersect' ? found : !found
               end
             else raise Error.new('42601', 'unknown set operation')
             end
      end
      if @executing_set && (profile = @plan_run.profile)
        profile.output(:combine, rows.length)
        unless (stmt[:order_by] || []).empty?
          profile.output(:sort, rows.length)
          profile.at(:sort)
        end
      end
      relation = Relation.new(columns: columns, rows: rows)
      query_memory_attach(relation, memory_owner) if @query_memory
      apply_query_tail(stmt, relation, set_operation: true)
    end

    def select_arm(stmt, side) = select(stmt[side])

    # The output columns of a set operation over arms of these columns, and the
    # side whose bare literal reads as each literal column's type.
    def set_operation_columns(stmt, left, right)
      raise Error.new('42601', 'set-operation width mismatch') unless left.length == right.length
      literal_sides = {}
      columns = left.each_with_index.map do |column, index|
        if (literal = set_literal_column(stmt[:left], stmt[:right], index, column[:type], right[index][:type]))
          literal_sides[index] = literal.last
          next column.merge(type: literal.first, table: nil)
        end
        column.merge(type: common_type(column[:type], right[index][:type]), table: nil)
      rescue Error => error
        raise place_set_error(error, stmt, index)
      end
      unless stmt[:op].to_s == 'union' && stmt[:all]
        columns.each { |column| require_set_equality(column[:type]) }
      end
      [columns, literal_sides]
    end

    # What select_set checks once its arms have run, for a plan of +stmt+.
    def check_set_operation(stmt)
      stmt = bpchar_set_literals(adopt_set_literals(stmt))
      left, right = [stmt[:left], stmt[:right]].map do |arm|
        columns = query_metadata(arm, @outer.flat_map(&:first))[:columns]
        # A VALUES column no row types is text.
        next columns unless arm[:kind] == :values
        columns.map { |column| column[:type] == 'unknown' ? column.merge(type: 'text') : column }
      end
      columns, = set_operation_columns(stmt, left, right)
      query_tail_keys(stmt, columns, set_operation: true)
    end

    def source_relation(source)
      if source[:columns] && source[:kind] == :subquery
        width = query_metadata(source[:query], @outer.flat_map(&:first))[:columns].length
        raise Error.new('42P10', 'too many derived column aliases') if source[:columns].length > width
      end
      query = source[:query]
      if source[:kind] == :subquery && query[:kind] == :values &&
          (query[:order_by] || []).empty? && !query[:limit] && !query[:offset] && !query[:with]
        start = @cost
        relation = select_values(query, relation_only: true)
        # EXPLAIN ANALYZE attributes the VALUES node a derived list skips select for.
        plan = @explain_runtime_plans && @explain_runtime_plans[query.object_id]
        plan.actual = (plan.actual || 0) + @cost - start if plan
        names = source[:columns] || []
        if names.length > relation.columns.length
          raise Error.new('42P10', 'too many VALUES column aliases')
        end
        columns = relation.columns.each_with_index.map do |column, index|
          column.merge(name: names[index] || column[:name], table: source[:alias])
        end
        result = Relation.new(columns: columns, rows: relation.rows)
        query_memory_transfer(relation, result) if @query_memory
        return result
      end
      super
    end

    private

    # An arm converted to the common column types holds the converted values.
    def reserve_coercion_growth(owner, rows, converted)
      growth = converted.each_with_index.sum { |row, index| query_memory_row_bytes(row) - query_memory_row_bytes(rows[index]) }
      query_memory_add(owner, growth) if growth.positive?
    end

    def values_cell(expression)
      if expression.kind == :subquery
        relation = nested_execution { select(expression.value) }
        raise Error.new('42601', 'scalar subquery must have one column') unless relation.columns.length == 1
        raise Error.new('21000', 'scalar subquery returned multiple rows') if relation.rows.length > 1
        [relation.columns.first[:type], relation.rows.first&.first]
      else
        value = evaluate(expression, [])
        type = Types.normalize(expression.type)
        type = Types.infer(value) if type == 'unknown' && !value.nil?
        [type, value]
      end
    end

    def require_set_equality(type)
      element = type.delete_suffix('[]')
      if %w[json jsonpath].include?(element)
        raise Error.new('42883', "could not identify an equality operator for type #{type}", subject: type)
      end
      (@types[element] || []).each { |field| require_set_equality(field[:type]) }
    end

    # The ORDER BY keys of a VALUES or set-operation body over its output.
    def query_tail_keys(stmt, columns, set_operation:)
      (stmt[:order_by] || []).map do |order|
        node = order[:expr]
        if node[:kind] == :literal && Types::INTEGER_BITS.key?(node[:type])
          index = node[:value] - 1
          raise Error.new('42P10', 'ORDER BY position is not in select list', position: SourcePosition.of(node)) unless index.between?(0, columns.length - 1)
          Expression.new(kind: :column, type: columns[index][:type], value: index)
        else
          if set_operation
            output = node
            output = output[:expr] while output[:kind] == :collate
            if output[:kind] == :column && output[:table]
              raise Error.new('42P01', 'table qualifier is not visible after a set operation', position: SourcePosition.of(output))
            end
            raise Error.new('0A000', 'set-operation ORDER BY accepts output columns or positions') unless output[:kind] == :column
          end
          old_values_tail = @native_values_order_subquery
          begin
            @native_values_order_subquery = stmt[:kind] == :values
            compile(node, columns)
          ensure
            @native_values_order_subquery = old_values_tail
          end
        end
      end
    end

    def apply_query_tail(stmt, relation, set_operation:)
      orders = stmt[:order_by] || []
      keys = query_tail_keys(stmt, relation.columns, set_operation: set_operation)
      offset, limit = select_window_bounds(stmt)
      rows = relation.rows
      unless keys.empty?
        # VALUES sorts as the SELECT it abbreviates; a set operation's sort pays
        # only for its keys (cost.md §3 "Set operations").
        charge_order_work(rows.length, order_units(top_k_rows(limit, offset))) unless set_operation
        keyed = rows.each_with_index.map { |row, index| [row, keys.map { |key| evaluate(key, row) }, index] }
        keyed.each { |_, values| charge_sort_keys(values) }
        if @query_memory
          # Collated keys are decorated with their sort keys while sorting
          # (memory.md §6.8).
          decoration_owner = query_memory_owner
          keyed.each { |_, values| query_memory_add(decoration_owner, query_memory_collation_bytes(values, decoration_owner)) }
        end
        keyed.sort! do |left, right|
          comparison = 0
          orders.each_with_index do |order, index|
            comparison = order_compare(left[1][index], right[1][index], order)
            break unless comparison.zero?
          end
          comparison.zero? ? left[2] <=> right[2] : comparison
        end
        rows = keyed.map(&:first)
        query_memory_release(decoration_owner) if decoration_owner
      end
      rows = rows.drop(offset) unless offset.zero?
      rows = rows.take(limit) if limit
      result = Relation.new(columns: relation.columns, rows: rows)
      if @query_memory
        kept = rows.to_h { |row| [row.object_id, true] }
        relation.rows.each do |row|
          query_memory_release(relation, query_memory_row_bytes(row, relation.columns)) unless kept[row.object_id]
        end
        query_memory_transfer(relation, result)
      end
      result
    end
  end
  Engine.prepend(QueryComposition)
end
