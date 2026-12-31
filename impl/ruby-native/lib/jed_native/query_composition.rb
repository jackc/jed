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

    def select_set(stmt)
      left = nested_execution(whole: true) { select_arm(stmt, :left) }
      right = nested_execution(whole: true) { select_arm(stmt, :right) }
      columns, literal_sides = set_operation_columns(stmt, left.columns, right.columns)
      operation = stmt[:op].to_s
      if literal_sides.empty? && (relation = typed_set(stmt, columns, left, right))
        return apply_query_tail(stmt, relation)
      end
      lrows, rrows = [[left, :left], [right, :right]].map do |relation, side|
        relation.rows.map do |row|
          row.each_with_index.map do |value, index|
            # A bare literal arm is read through the column type's input.
            source = literal_sides[index] == side ? 'text' : nil
            cast_value(value, columns[index][:type], source_type: source)
          end
        end
      end
      memory_owner = held_arms(left, right, [lrows, rrows].sum { |rows| query_memory_rows_bytes(rows, columns) }) if @query_memory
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
        resize_owner(memory_owner, query_memory_rows_bytes(rows, columns))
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
      if @underway.executing_set && (profile = @plan_run.profile)
        profile.output(:combine, rows.length)
        unless (stmt[:order_by] || []).empty?
          profile.output(:sort, rows.length)
          profile.at(:sort)
        end
      end
      relation = Relation.new(columns: columns, rows: rows)
      query_memory_attach(relation, memory_owner) if @query_memory
      apply_query_tail(stmt, relation)
    end

    # One owner of what the rows of both arms hold, which is `bytes` once they have the types of the result.
    def held_arms(left, right, bytes)
      owner = query_memory_owner
      [left, right].each do |relation|
        next unless (arm = relation.instance_variable_get(:@native_memory_owner))
        owner.bytes += arm.bytes
        arm.bytes = 0
      end
      resize_owner(owner, bytes)
      owner
    end

    def resize_owner(owner, bytes)
      growth = bytes - owner.bytes
      growth.negative? ? query_memory_release(owner, -growth) : query_memory_add(owner, growth)
    end

    # Types whose values are equal exactly where Ruby's hashes hold them equal, and need no cast to
    # their own type.
    SET_TYPES = %w[i16 i32 i64 boolean decimal text uuid date time timestamp timestamptz].freeze

    # The combined rows of two arms that already have the types of the result, combined by Ruby's own
    # Array operations, whose first row of several equal ones is the one the rows below keep. nil when a
    # value may need a cast, or a limit would be reached.
    def typed_set(stmt, columns, left, right)
      return if !typed_operators? || @underway.executing_set && @plan_run.profile || columns.empty?
      return unless columns.each_with_index.all? do |column, index|
        SET_TYPES.include?(column[:type]) && [left, right].all? { |relation| relation.columns[index][:type] == column[:type] }
      end
      operation = stmt[:op].to_s
      if operation == 'union' && stmt[:all]
        relation = Relation.new(columns: columns, rows: left.rows + right.rows)
        query_memory_attach(relation, held_arms(left, right, query_memory_rows_bytes(relation.rows, columns))) if @query_memory
        return relation
      end
      # The values of a lone column hash faster than rows of one value.
      lone = columns.length == 1
      units = 0
      inputs = [left, right].map do |relation|
        rows = relation.rows
        held = rows.empty? ? [] : rows.transpose
        return if held.each_with_index.any? { |values, index| columns[index][:type] == 'decimal' && !values.all? { |value| value.nil? || value.instance_of?(Decimal) } }
        units += held.sum { |values| KeyOrder.hash_units(values) }
        lone ? held.first || [] : rows
      end
      return if units.positive? && cost_limited? && units >= cost_headroom
      left_rows, right_rows = inputs
      distinct = right_rows.uniq if @query_memory && operation != 'union'
      rows = combine_sets(operation, stmt[:all], left_rows, stmt[:all] ? right_rows : distinct || right_rows)
      relation = Relation.new(columns: columns, rows: lone ? rows.zip : rows)
      if @query_memory
        held = inputs.map { |input| set_bytes(input, columns) }
        result = set_bytes(rows, columns)
        # The row lanes remember the keys of the right arm for INTERSECT and EXCEPT, and without ALL those of
        # the rows they keep. An entry has a header of its own where a row does.
        state = (distinct ? set_bytes(distinct, columns) : 0) + (stmt[:all] ? 0 : result)
        return unless hold_set(relation, left, right, held.sum, state, result)
      end
      debit(units)
      relation
    end

    # What rows of these columns take up, given as values where there is one column.
    def set_bytes(rows, columns)
      return query_memory_rows_bytes(rows, columns) unless columns.length == 1
      rows.length * (MemorySchedule::ROW + MemorySchedule::VALUE) + LogicalMemory.payloads(rows, columns.first[:type])
    end

    # Reserves what the row lanes hold at once: `bytes` for the arms with the types of the result, and
    # `state` beside them. Then keeps the bytes of the `result`. nil when that does not fit.
    def hold_set(relation, left, right, bytes, state, result)
      held = [left, right].sum { |arm| arm.instance_variable_get(:@native_memory_owner)&.bytes || 0 }
      return unless query_memory_room?(bytes + state - held)
      owner = held_arms(left, right, bytes)
      query_memory_release(query_memory_owner.tap { |entry| query_memory_add(entry, state) })
      resize_owner(owner, result)
      query_memory_attach(relation, owner)
    end

    def combine_sets(operation, all, left, right)
      return (left + right).uniq if operation == 'union'
      return operation == 'intersect' ? left.uniq & right : left.uniq - right unless all
      # Each row on the right matches one on the left.
      counts = right.tally
      left.select do |row|
        found = (counts[row] || 0).positive?
        counts[row] -= 1 if found
        operation == 'intersect' ? found : !found
      end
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
        columns.each { |column| require_equality(column[:type], column[:record_fields]) }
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

    # A set operation sorts by an output column or a position alone.
    def require_output_key(node)
      node = node[:expr] while node[:kind] == :collate
      if node[:kind] == :column && node[:table]
        raise Error.new('42P01', 'table qualifier is not visible after a set operation', position: SourcePosition.of(node))
      end
      raise Error.new('0A000', 'set-operation ORDER BY accepts output columns or positions') unless node[:kind] == :column
    end

    private

    # The ORDER BY keys of a VALUES or set-operation body over its output.
    def query_tail_keys(stmt, columns, set_operation:)
      (stmt[:order_by] || []).map do |order|
        node = order[:expr]
        if node[:kind] == :literal && Types::INTEGER_BITS.key?(node[:type])
          index = node[:value] - 1
          raise Error.new('42P10', 'ORDER BY position is not in select list', position: SourcePosition.of(node)) unless index.between?(0, columns.length - 1)
          Expression.new(kind: :column, type: columns[index][:type], value: index)
        else
          require_output_key(node) if set_operation
          old_values_tail = @underway.values_order_subquery
          begin
            @underway.values_order_subquery = stmt[:kind] == :values
            compile(node, columns)
          ensure
            @underway.values_order_subquery = old_values_tail
          end
        end
      end
    end

    # The ORDER BY, OFFSET and LIMIT of a set operation.
    # The rows by their keys, or nil where a key has no Integer to sort by or a limit would be reached.
    def typed_tail(orders, keys, rows)
      return if !typed_operators? || rows.empty? || keys.any? { |key| key.kind != :column } || expression_labels(keys).any? { |label| label&.table }
      sort_by_slots(rows, orders.map { |order| descending_order?(order) }, orders.map { |order| nulls_first_order?(order) }, keys.map(&:value))
    end

    def apply_query_tail(stmt, relation)
      orders = stmt[:order_by] || []
      keys = query_tail_keys(stmt, relation.columns, set_operation: true)
      offset, limit = select_window_bounds(stmt)
      rows = relation.rows
      if !keys.empty? && (sorted = typed_tail(orders, keys, rows)) then rows = sorted
      elsif !keys.empty?
        # The sort pays only for its keys (cost.md §3 "Set operations").
        keyed = rows.each_with_index.map { |row, index| [row, keys.map { |key| evaluate(key, row) }, index] }
        labels = expression_labels(keys)
        keyed.each { |_, values| charge_sort_keys(values, labels) }
        if @query_memory
          # Collated keys are decorated with their sort keys while sorting
          # (memory.md §6.8).
          decoration_owner = query_memory_owner
          keyed.each { |_, values| query_memory_add(decoration_owner, query_memory_collation_bytes(values, labels)) }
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
      last = limit ? [offset + limit, rows.length].min : rows.length
      result = Relation.new(columns: relation.columns, rows: last - offset == rows.length ? rows : rows[offset...last] || [])
      if @query_memory
        query_memory_release(relation, query_memory_rows_bytes(rows, relation.columns) - query_memory_rows_bytes(result.rows, relation.columns)) unless result.rows.length == rows.length
        query_memory_transfer(relation, result)
      end
      result
    end
  end
  Engine.prepend(QueryComposition)
end
