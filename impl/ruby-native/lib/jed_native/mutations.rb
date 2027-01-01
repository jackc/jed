# frozen_string_literal: true

module JedNative
  # Mutations build a private end state. Expressions and RETURNING read the
  # pre-statement table until validation finishes and the replacement is published.
  module Mutations
    def insert(stmt)
      t = table(stmt[:table])
      names = stmt[:columns] || t[:columns].map { |c| c[:name] }
      definition = table_parts(t)
      parts = insert_parts(stmt, definition)
      indices = parts.indices ||= mutation_target_indices(t, names, SourcePosition.part(names, :names))
      refuse_always_columns(t, stmt, indices) if stmt[:query]
      defaults = insert_defaults(t, stmt, parts)
      # The statement resolves before its rows are read or its VALUES slots are evaluated.
      refused, prepared = insert_slots(t, stmt, parts) unless stmt[:query]
      assignment_columns, positions = parts.positions ||= insert_targets(t, stmt, indices)
      conflict = stmt[:on_conflict]
      planned = @plan_run&.write
      return_scope, return_exprs, return_columns =
        planned ? [planned.returning_scope, planned.returning, planned.returning_columns] : parts.returning || mutation_returning(stmt, t, :insert)
      arbiters, assignments, predicate = parts.conflict || resolve_conflict(t, stmt, planned) if conflict
      if parts.plain
        parts.returning = [return_scope, return_exprs, return_columns]
        parts.conflict = [arbiters, assignments, predicate] if arbiters&.all? { |arbiter| arbiter[:written].instance_of?(Hash) } && plain_indexes?(t)
        arbiters = arbiters&.map { |arbiter| arbiter.merge(written: arbiter[:written].dup) }
      end
      source = stmt[:query] && retain_for_statement(select_source(stmt[:query]))
      if source
        inputs = source.rows
        raise Error.new('42601', 'INSERT column count mismatch') unless inputs.all? { |input| input.length == indices.length }
        # Source types are identical for every row. Keep one descriptor per
        # column instead of allocating rows × columns identical expressions.
        prepared = source.columns.each_with_index.map do |column, position|
          adapted = stmt[:adapted_literals]&.key?(position)
          Expression.new(kind: :source, type: adapted ? t[:columns][indices[position]][:type] : column[:type])
        end
      end
      # Every VALUES slot is evaluated before a row is coerced to its columns.
      candidates = inputs || prepared.map do |slots|
        values = Array.new(slots.length)
        positions.each_with_index do |position, ordinal|
          next unless position
          expression = slots[position] || defaults[ordinal]
          values[position] = assignment_value(expression) if expression
        end
        values
      end
      run_clause_sources(planned) if planned && !source
      checks = table_checks(t, definition)
      generation = table_generation(t, definition)
      rows = pending_rows(t)
      next_id = t[:next_rowid]
      changes, affected = [], {}.compare_by_identity
      # A batch pays each row's write as the row is validated; a single VALUES
      # row and ON CONFLICT pay after every check (cost.md §2 "Calibration").
      per_row_write = !conflict && (source || candidates.length > 1)
      key_probes = unique_key_probes(t, table_unique_keys(t, definition)) unless conflict
      # An index key that cannot be computed fails before its row is paid for.
      computed_keys = conflict ? [] : table_computed_keys(t, definition)
      candidates.each_with_index do |values, row_index|
        # An omitted column's default is evaluated in its place among the columns, so that sequence
        # defaults in an ON CONFLICT update interleave with the next candidate's.
        candidate = assignment_columns.each_with_index.map do |column, ordinal|
          next if column[:generated]
          position = positions[ordinal]
          next default_value(t, defaults[ordinal], column) unless position
          error = refused&.dig(row_index, position)
          raise error if error
          expression = source ? prepared[position] : prepared[row_index][position]
          next assign_default(t, values[position], defaults[ordinal], column) unless expression
          next values[position] if stored_as_it_is?(values[position], expression, column)
          if source
            # A bare literal of the select list was read as its column's type before the source ran.
            value = stmt[:adapted_literals]&.fetch(position) { values[position] } || values[position]
            next reading_stored_text(value, column) { assign_stored(t, value, column, expression) }
          end
          reading_stored_text(values[position], column) { assign_slot(t, values[position], column, expression, stmt[:rows][row_index][position]) }
        end
        compute_generated(t, candidate, generation)
        validate_candidate(t, candidate, checks)
        existing = conflict && conflict_row(arbiters, candidate, rows)
        if existing
          next if conflict[:action] == :nothing
          raise Error.new('21000', 'ON CONFLICT cannot affect a row twice') if affected[existing]
          validate_view_conflict_visibility(existing) if respond_to?(:validate_view_conflict_visibility, true)
          context = MutationFrame.new([existing, candidate])
          next if predicate && evaluate(predicate, context) != true
          replacement = apply_assignments(t, existing, context, assignments, retain: true)
          validate_candidate(t, replacement, checks)
          validate_view_candidate(t, replacement) if respond_to?(:validate_view_candidate, true)
          rows.replace(existing, replacement)
          affected[replacement] = true
          note_conflict_keys(t, arbiters, replacement)
          changes << [existing, replacement]
        else
          key_probes&.each { |probe| probe.call(candidate) }
          computed_keys.each { |key| add_built_key(t, key, candidate) }
          validate_view_candidate(t, candidate) if respond_to?(:validate_view_candidate, true)
          affected[candidate] = true
          rows.append(candidate, next_id)
          note_conflict_keys(t, arbiters, candidate) if conflict
          next_id += 1
          changes << [nil, candidate]
          charge_checked(CostSchedule::ROW_WRITE) if per_row_write
        end
      end
      validated = conflict ? %i[primary_key unique exclude] : [:exclude]
      validate_rows(t.merge(constraints: t[:constraints].select { |c| validated.include?(c[:kind]) }, indexes: conflict ? t[:indexes] : []), rows)
      check_written_references(t, rows, changes)
      result = project_mutation(stmt, t, :insert, changes, return_scope, return_exprs, return_columns, rows_paid: per_row_write)
      unless changes.empty?
        @tables[t[:name]] = t.merge(rows: rows, rowids: rows.rowids, next_rowid: next_id)
        enforce_references(t, changes.select(&:first), :update)
        rows_changed(t)
      end
      result
    end

    def update(stmt)
      t = table(stmt[:table])
      plan = @plan_run.write
      assignments = plan.assignments
      checks = table_checks(t, table_parts(t))
      changes = []
      rows = pending_rows(t)
      each_matching_row(t, plan.target) do |row|
        replacement = apply_assignments(t, row, row, assignments, retain: true)
        validate_candidate(t, replacement, checks)
        changes << [row, replacement]
        rows.replace(row, replacement)
      end
      keyed = with_assigned_keys(t, assigned_ordinals(assignments))
      validate_rows(keyed.merge(constraints: keyed[:constraints].reject { |c| %i[check foreign_key].include?(c[:kind]) }), rows)
      changes.each { |_, replacement| validate_view_candidate(t, replacement) } if respond_to?(:validate_view_candidate, true)
      check_written_references(t, rows, changes)
      result = project_mutation(stmt, t, :update, changes, plan.returning_scope, plan.returning, plan.returning_columns)
      unless changes.empty?
        @tables[t[:name]] = t.merge(rows: rows, rowids: rows.rowids)
        enforce_references(t, changes, :update)
        rows_changed(t)
      end
      result
    end

    # The rows of a write's target that its WHERE accepts.
    def each_matching_row(stored, chosen)
      target = settled_target(chosen)
      filter = target.filter
      profile = @plan_run.profile
      profile&.enter(chosen)
      mark_filter_conjunction(filter) if filter
      profile&.at(:scan)
      read = matched = 0
      each_target_row(stored, target) do |row|
        read += 1
        profile&.at(:filter) if filter
        accepted = filter.nil? || evaluate(filter, row) == true
        profile&.at(accepted ? :change : :scan)
        next unless accepted
        matched += 1
        yield row
        profile&.at(:scan)
      end
      profile&.leave_target(read, matched)
    end

    # Runs the key-bound sources of a target's filter, whose values may change
    # how its rows are found.
    def settled_target(target)
      return target if target.filter.nil?
      run_key_bound_sources(target.filter)
      QueryPlanner.new(self, @params).settle_target(target)
    end

    # The rows of a key-bound source that this statement has run, or nil.
    def source_rows(expression)
      return unless @subquery_hoists && expression.kind == :query_membership && key_bound_source?(expression)
      body = expression.extra[:native_subplan]
      scope = body ? plan_scope(body) : subquery_cte_scope(expression.value)
      rows = @subquery_hoists[expression.value]&.[](scope)&.rows
      rows && operand_members(expression, rows)
    end

    def delete(stmt)
      t = table(stmt[:table])
      plan = @plan_run.write
      changes = []
      each_matching_row(t, plan.target) { |row| changes << [row, nil] }
      result = project_mutation(stmt, t, :delete, changes, plan.returning_scope, plan.returning, plan.returning_columns)
      unless changes.empty?
        rows = pending_rows(t)
        changes.each { |row, _| rows.replace(row, nil) }
        @tables[t[:name]] = t.merge(rows: rows, rowids: rows.rowids)
        enforce_references(t, changes, :delete)
        rows_changed(t)
      end
      result
    end

    private

    # The compiled default of each column that a row leaves to it.
    def insert_defaults(t, stmt, parts)
      return parts.defaults if parts.defaults
      nodes = t[:columns].each_with_index.map do |column, ordinal|
        position = parts.indices.index(ordinal)
        needed = stmt[:default_values] || position.nil? || overridden_identity?(stmt, column) ||
                 (stmt[:rows] || []).any? { |row| row[position]&.dig(:kind) == :default }
        column_default_node(column) if needed
      end
      defaults = nodes.map { |node| node && fold_constants(compile(node, [])) }
      parts.defaults = defaults if plain_nodes?(nodes)
      defaults
    end

    # The columns to assign, and the place in a row of the value written to each.
    def insert_targets(t, stmt, indices)
      refuse_always_columns(t, stmt, indices) unless stmt[:query]
      positions = t[:columns].each_with_index.map do |column, ordinal|
        indices.index(ordinal) unless stmt[:default_values] || overridden_identity?(stmt, column)
      end
      [t[:columns].map { |column| column.merge(nullable: true) }, positions]
    end

    # What ON CONFLICT finds a conflict by, sets, and tests.
    def resolve_conflict(t, stmt, planned)
      conflict = stmt[:on_conflict]
      arbiters = conflict_arbiters(t, conflict)
      return [arbiters, planned.assignments, planned.conflict_filter] if planned
      scope = table_columns(t, stmt[:alias] || t[:name]) + table_columns(t, 'excluded').map { |column| column.merge(qualified_only: true) }
      reject_row_functions([conflict[:assignments], conflict[:where]], scope)
      [arbiters, resolve_assignments(t, conflict[:assignments] || [], scope), compile_source_order_filter(conflict[:where], scope)]
    end

    # The expression of each VALUES slot, after the errors of the literals that a column refuses, by row.
    def insert_slots(t, stmt, parts)
      return parts.slots if parts.slots
      inputs, indices, refused = stmt[:rows], parts.indices, {}
      defaulted = indices.map { |ordinal| stmt[:default_values] || overridden_identity?(stmt, t[:columns][ordinal]) }
      # A row's names resolve before its slots are held to their columns' types. Those of every row
      # resolve before a literal, an array or a row is.
      literals = {}
      compiled = inputs.map do |input|
        unless stmt[:default_values] || input.length == indices.length
          raise Error.new('42601', 'INSERT column count mismatch')
        end
        reject_row_functions(input, [])
        plain = true
        row = input.each_with_index.map do |node, position|
          plain = false unless node[:kind] == :literal
          compile_slot(node, literals) unless defaulted[position] || node[:kind] == :default
        end
        next row if plain
        row.each_with_index do |expression, position|
          next if expression.nil? || constructed_slot?(input[position])
          require_slot(t, expression, t[:columns][indices[position]], input[position], SourcePosition.part(input, :slots)&.[](position))
        rescue Error => error
          raise subquery_error(input[position]) || error
        end
      end
      slots = inputs.each_with_index.map do |input, row|
        input.each_with_index.map do |node, position|
          column = t[:columns][indices[position]]
          expression = compiled[row][position]
          if expression
            next expression if expression.kind == :literal && stored_as_it_is?(expression.value, expression, column)
            begin
              require_slot(t, expression, column, node, SourcePosition.part(input, :slots)&.[](position)) if constructed_slot?(node)
            rescue Error => error
              raise subquery_error(node) || error unless stored_literal?(node, column[:type])
              # The rows before a literal its column refuses are written first.
              (refused[row] ||= {})[position] = error
              next
            end
            if (cast = assignment_cast(expression, column)) then next fold_constants(cast) end
            next composite_literal_rows(expression, column[:type]) unless literal_container?(expression)
            expression.extra = expression.extra.merge(values_slot: true) if site_bare_literal?(expression)
            expression
          end
        end
      end
      # A text read as a composite is read again by each run.
      parts.slots = [refused, slots] if refused.empty? && t[:columns].none? { |column| @types.key?(column[:type]) }
      [refused, slots]
    end

    def constructed_slot?(node)
      node = node[:expr] if node[:kind] == :unary && node[:op] == '-'
      %i[literal array row].include?(node[:kind])
    end

    # The ordinals of the written columns, whose names are at `places` in the statement.
    def mutation_target_indices(t, names, places = nil)
      raise Error.new('42701', 'duplicate target column') unless names.uniq.length == names.length
      names.each_with_index.map do |name, index|
        t[:columns].index { |c| c[:name] == name } || raise(Error.new('42703', "unknown column #{name}", position: places&.[](index)))
      end
    end

    def assignment_ordinal(t, assignment)
      mutation_target_indices(t, [assignment[:column]], [SourcePosition.of(assignment)]).first
    end

    def identity_write_error(column, hint = nil)
      Error.new('428C9', "cannot write a non-DEFAULT value to column #{column[:name]}", hint: hint,
                detail: "Column \"#{column[:name]}\" is an identity column defined as GENERATED ALWAYS.")
    end

    # A VALUES slot's expression. `literals` holds the first bare text, i32, i64 and decimal that the
    # statement compiled: another one differs from it only in its value.
    def compile_slot(node, literals)
      return fold_constants(compile(node, [])) unless node[:kind] == :literal && node[:untyped]
      model = literals[node[:type]]
      if model && (value = node[:type] == 'decimal' ? Decimal.parse_plain(node[:value]) : node[:value])
        expression = model.dup
        expression.value, expression.extra = value, node
        return expression
      end
      expression = fold_constants(compile(node, []))
      plain = expression.kind == :literal && expression.extra.equal?(node) &&
              (expression.value.equal?(node[:value]) || node[:type] == 'decimal' && node[:value].instance_of?(String))
      literals[node[:type]] = expression if plain && MODEL_LITERALS.include?(node[:type])
      expression
    end

    INTEGER_LITERALS = %w[i32 i64].freeze
    MODEL_LITERALS = %w[text i32 i64 decimal].freeze

    # Whether the column keeps an expression's value as it is, with nothing to convert or to check: an
    # integer or a text of the column's own type, a decimal of its precision and scale, or an integer
    # literal that fits it.
    def stored_as_it_is?(value, expression, column)
      type = column[:type]
      return false unless column[:domain].nil?
      if value.instance_of?(Integer)
        width = Types::INTEGER_BITS[type]
        return false unless width && value.bit_length < width
        expression.type == type || expression.kind == :literal && INTEGER_LITERALS.include?(expression.type)
      elsif value.instance_of?(Decimal)
        mod = column[:type_mod]
        type == 'decimal' && expression.type == 'decimal' && mod.is_a?(Hash) && value.scale == (mod[:scale] || 0) &&
          value.coefficient.abs < 10**mod[:precision]
      else
        value.instance_of?(String) && type == 'text' && expression.type == 'text' && !column[:type_mod] && !column[:typmod]
      end
    end

    # OVERRIDING USER VALUE leaves out the identity columns, whatever is written for them (sequences.md §13.3).
    def overridden_identity?(stmt, column) = stmt[:overriding] == 'user' && !!column[:identity]

    # A generated column, and an identity column GENERATED ALWAYS, take only DEFAULT.
    def refuse_always_columns(t, stmt, indices)
      validate_generated_insert(t, stmt, indices)
      return if %w[system user].include?(stmt[:overriding])

      indices.each_with_index do |ordinal, position|
        next unless t[:columns][ordinal][:identity] == :always
        next unless stmt[:query] || (stmt[:rows] || []).any? { |row| row[position] && row[position][:kind] != :default }
        raise identity_write_error(t[:columns][ordinal], 'Use OVERRIDING SYSTEM VALUE to override.')
      end
    end

    # What an INSERT may not say, whatever its values are. Its plan leaves this to the write.
    def check_insert(stmt, t)
      names = stmt[:columns] || t[:columns].map { |column| column[:name] }
      parts = WriteParts::InsertParts.new(indices: mutation_target_indices(t, names, SourcePosition.part(names, :names)))
      insert_slots(t, stmt, parts) if stmt[:rows]
      refuse_always_columns(t, stmt, parts.indices)
    end

    # An INSERT ... VALUES slot of the wrong type. A bare literal is read as it is stored.
    def require_slot(t, expression, column, node, start)
      require_assignable(expression, column)
      # An array of rows is a literal over ROW, and otherwise a record[].
      if expression.kind == :array && expression.args.any? { |arg| arg.kind == :row && arg.extra&.dig(:parenthesized) }
        raise Error.new('42804', "column #{column[:name]} is of type #{column[:type]} but expression is of type record[]")
      end
      read_field_literals(expression, column[:type], node) { |written, type| !SourcePosition.expression?(written) && stored_literal?(written, type) }
    rescue Error => error
      bare = node[:kind] == :literal && SourcePosition.of(node) == start
      store_error(error, t) if bare && stored_literal?(node, column[:type])
      raise place_value_error(error, node)
    end

    # A VALUES slot that is read as its row is stored: a literal for a scalar column, or an array of
    # literals. Anything else for a container, and an enum's label, is read when the statement resolves.
    def stored_literal?(node, type)
      return false if enum_type(type.delete_suffix('[]'))

      node = node[:expr] if node[:kind] == :unary && node[:op] == '-'
      return type.end_with?('[]') && node[:args].all? { |element| stored_literal?(element, element[:kind] == :array ? type : 'text') } if node[:kind] == :array
      node[:kind] == :literal && !type.end_with?('[]') && !composite_type?(type) && !Types::RANGES.key?(type)
    end

    # The text that an INSERT stores in a host type's column is read for its row. An array's text is a
    # constant.
    def reading_stored_text(value, column, &block)
      constant = value.is_a?(String) && column[:type].end_with?('[]')
      session_input_type?(column[:type]) && !constant ? with_zone_metered(&block) : yield
    end

    def assign_slot(t, value, column, expression, node)
      assign_stored(t, value, column, expression)
    rescue Error => error
      raise place_value_error(error, node)
    end

    def reject_field_assignment(t, assignment)
      column = t[:columns][assignment_ordinal(t, assignment)]
      if @types.key?(column[:type])
        raise Error.new('0A000', "assigning to a field of column #{column[:name]} is not supported", position: SourcePosition.of(assignment))
      end
      raise Error.new('42804', "cannot assign to field \"#{assignment[:field]}\" of column \"#{column[:name]}\" " \
                               "because its type #{column[:type]} is not a composite type", position: SourcePosition.of(assignment))
    end

    def resolve_assignments(t, assignments, scope)
      assigned = {}
      assignments.map do |assignment|
        reject_field_assignment(t, assignment) if assignment[:field]
        target = assignment_ordinal(t, assignment)
        raise Error.new('42701', 'duplicate target column') if assigned[target]
        assigned[target] = true
        node = assignment[:expr]
        if node[:kind] != :default && t[:columns][target][:identity] == :always
          raise identity_write_error(t[:columns][target])
        end
        if node[:kind] == :default
          node = column_default_node(t[:columns][target]) || { kind: :literal, type: 'unknown', value: nil }
          expr = composite_literal_rows(fold_constants(compile(node, [])), t[:columns][target][:type])
        else
          expr = fold_constants(compile(node, scope))
          require_written(expr, t[:columns][target], node, scope)
          cast = assignment_cast(expr, t[:columns][target])
          expr = cast ? fold_constants(cast) : assignment_conversion(expr, t[:columns][target])
        end
        if expr.kind == :literal && expr.value.is_a?(String)
          column = t[:columns][target]
          host = host_type(column[:type].delete_suffix('[]'))
          if host&.typmod_input && (mod = host_column_typmod(column))
            array = column[:type].end_with?('[]')
            value = read_host_text(expr.value, host, mod, array)
            # An array's text is read again as each row stores it.
            expr = Expression.new(kind: :literal, value: value, type: column[:type]) unless array
          end
        end
        [target, expr]
      end
    end

    def require_written(expression, column, node, scope)
      require_assignable(expression, column)
      type = Types.normalize(column[:type])
      if composite_type?(type.delete_suffix('[]')) && expression.kind == :array && expression.args.any? { |arg| arg.type == 'record' }
        raise Error.new('42804', "column #{column[:name]} is of type #{type} but expression is of type record[]")
      end
      # ARRAY[...] of bare strings and NULLs alone is text[], as in PostgreSQL.
      if type.end_with?('[]') && !BARE_ARRAY_TYPES.include?(type) && bare_array_node?(node)
        raise Error.new('42804', "column #{column[:name]} is of type #{type} but expression is of type text[]")
      end
      # A literal its column cannot hold is an error when the statement resolves (types.md §4).
      if numeric_literal_node?(node) && expression.kind == :literal && %w[i16 i32 i64 f32 f64].include?(type)
        cast_value(expression.value, type, source_type: expression.type)
      end
      refuse_bare_array_fields(type, node)
      read_field_literals(expression, type, node)
    rescue Error => error
      raise place_value_error(error, node, scope)
    end

    def refuse_bare_array_fields(type, node)
      fields = @types[type]
      return unless fields && node[:kind] == :row && node[:args].length == fields.length
      fields.zip(node[:args]) do |field, written|
        refuse_bare_array_fields(field[:type], written)
        next unless field[:type].end_with?('[]') && !BARE_ARRAY_TYPES.include?(field[:type]) && bare_array_node?(written)
        raise Error.new('42846', "cannot cast type record to #{type}")
      end
    end

    BARE_ARRAY_TYPES = %w[text[] varchar[] bpchar[]].freeze

    def bare_array_node?(node)
      return false unless node[:kind] == :array && !node[:args].empty?
      node[:args].all? { |item| item[:kind] == :array ? bare_array_node?(item) : item[:kind] == :literal && (item[:value].nil? || untyped_string_node?(item)) }
    end

    def numeric_literal_node?(node)
      node = node[:expr] if node[:kind] == :unary && node[:op] == '-'
      node[:kind] == :literal && %w[i32 i64 decimal].include?(node[:type])
    end

    # Assignment admission is static: it holds for a statement that writes no row.
    def require_assignable(expression, column)
      return if %w[unknown null].include?(expression.type)

      validate_composite_assignment(expression, column[:type]) if composite_type?(column[:type])
      return read_written_literal(expression, column[:type]) if context_assignable?(expression, Types.normalize(column[:type]))

      raise Error.new('42804', "column #{column[:name]} is of type #{column[:type]} but expression is of type #{expression.type}")
    end

    # A string literal is read when the statement resolves; its type modifier applies at the store.
    def read_written_literal(expression, type)
      if site_bare_literal?(expression) && !(type == 'date' && date_clock_offset(expression.value))
        uncharged { cast_value(expression.value, type, source_type: 'text') }
      elsif expression.kind == :literal && expression.extra&.dig(:untyped) && expression.value.is_a?(Numeric) && expression.type != type &&
            Resolution::NUMERIC_CAST_TYPES.include?(type)
        # So is a number written bare, whose range is the column type's. One with a type of its own is
        # converted at the store.
        cast_value(expression.value, type)
      end
    end

    # The literals written as fields of a ROW, but for those that the block says are read later.
    def read_field_literals(expression, type, node, &later)
      fields = @types[type]
      return unless fields && expression.kind == :row && node[:kind] == :row && node[:args].length == fields.length
      fields.zip(expression.args, node[:args]) do |field, value, written|
        next read_field_literals(value, field[:type], written, &later) if value.kind == :row
        # An integer or a decimal is held to its field's range as the row is stored.
        next if value.value.is_a?(Numeric) && !%w[f32 f64].include?(field[:type])
        read_written_literal(value, field[:type]) unless later&.call(written, field[:type])
      end
    end

    # The registered cast a written value takes to its column's type, or nil.
    def assignment_cast(_expression, _column) = nil

    # A SET expression whose conversion to the column's type is a node of its own, metered per row.
    def assignment_conversion(expression, column)
      type = column[:type]
      return Expression.new(kind: :cast, type: type, args: [expression]) if type == 'bpchar[]' && expression.type == 'text[]'

      composite_literal_rows(expression, type)
    end

    # A string read as a composite is the ROW nodes it builds, nested ones included.
    def composite_literal_rows(expression, type)
      fields = @types[type]
      return expression unless fields
      if site_bare_literal?(expression)
        value = cast_value(expression.value, type, source_type: 'text')
        return Expression.new(kind: :composite_literal, type: type, value: value)
      end
      if expression.kind == :row && expression.args.length == fields.length
        expression.args = expression.args.zip(fields).map { |arg, field| composite_literal_rows(arg, field[:type]) }
      end
      expression
    end

    def mutation_copy_row(table, original)
      unless original.is_a?(PagedRow) || table.dig(:native_primary_metadata, :paged_rows)
        copy = original.dup
        carried = resident_references(table, original)
        @underway.carried_values[copy] = carried.except(*primary_ordinals(table)) if carried
        return copy
      end
      names = table[:constraints].find { |constraint| constraint[:kind] == :primary_key }&.dig(:columns) || []
      excluded = table[:columns].each_index.select { |index| names.include?(table[:columns][index][:name]) }
      CarriedRow.new(original, excluded)
    end

    # The written columns of a copy have new values, even where they equal the old ones.
    def replaced_values(copy, columns) = @underway.carried_values[copy]&.reject! { |column, _| columns.include?(column) }

    def apply_assignments(t, original, context, assignments, retain: false)
      replacement = retain ? mutation_copy_row(t, original) : original.dup
      assignments.each do |target, expression|
        value, column = evaluate(expression, context), t[:columns][target]
        replacement[target] = stored_as_it_is?(value, expression, column) ? value : assign_stored(t, value, column.merge(nullable: true), expression)
      end
      replaced_values(replacement, assignments.map(&:first))
      replacement
    end

    # The columns an UPDATE's SET list writes.
    def assigned_ordinals(assignments) = assignments.map(&:first)

    # What a written row must satisfy: the expression of each virtual NOT NULL column by ordinal, and
    # each CHECK with its name.
    CandidateChecks = Struct.new(:virtual, :checks)

    def mutation_checks(t)
      scope = table_columns(t)
      checks = t[:constraints].select { |c| c[:kind] == :check }.sort_by { |c| c[:name].to_s.b }.map do |check|
        [check[:name], with_stored_bindings(check[:host_deps]) { fold_constants(compile_boolean_value(check[:expr], scope)) }]
      end
      CandidateChecks.new({}, checks)
    end

    # NOT NULL over the complete row in column order, then the CHECKs.
    def validate_candidate(t, row, checks)
      t[:columns].each_with_index do |column, index|
        next unless column[:nullable] == false
        absent = if (expression = checks.virtual[index]) then evaluate(expression, row).nil?
                 elsif row.respond_to?(:null_at?) then row.null_at?(index)
                 else row[index].nil?
                 end
        raise not_null_violation(t, column[:name], row) if absent
      end
      checks.checks.each { |name, expression| raise check_violation(t, name, row) if evaluate(expression, row) == false }
    end

    def mutation_returning(stmt, t, operation)
      return [nil, nil, nil] unless stmt[:returning]
      name = stmt[:alias] || t[:name]
      explicit = stmt[:returning_aliases] || {}
      aliases = { old: 'old', new: 'new' }.reject { |version, label| !explicit.key?(version) && explicit.value?(label) }.merge(explicit)
      if explicit.values.uniq.length != explicit.length || explicit.values.include?(name)
        raise Error.new('42712', 'duplicate RETURNING alias')
      end
      scope = table_columns(t, name)
      returning_versions(stmt).each do |version, presence|
        next unless aliases[version] && aliases[version] != name
        scope += table_columns(t, aliases[version]).map { |column| row_version_column(column, version, presence) }
      end
      projections = expand_stars(stmt[:returning], scope)
      reject_row_functions(projections.map { |projection| projection[:expr] }, scope)
      expressions = projections.map { |projection| fold_constants(compile(projection[:expr], scope)) }
      mark_nested_checkpoints(expressions)
      columns = projections.zip(expressions).map { |p, e| { name: p[:alias] || expression_name(p[:expr]), type: e.type } }
      [scope, expressions, columns]
    end

    # MERGE projects RETURNING itself, as the block.
    def project_mutation(stmt, t, operation, changes, scope, expressions, columns)
      return yield if block_given?
      return Result.new(rows_affected: changes.length) unless expressions
      null_row = Array.new(t[:columns].length)
      memory_owner = query_memory_owner if @query_memory
      rows = changes.map do |before, after|
        current = operation == :delete ? before : after
        segments = [current]
        scope.drop(t[:columns].length).each_slice(t[:columns].length) do |group|
          segments << ((group.first[:row_version] == :old ? before : after) || null_row)
        end
        context = MutationFrame.new(segments)
        charge_checked
        values = expressions.map { |expression| evaluate(expression, context) }
        query_memory_add_row(memory_owner, values, columns) if @query_memory
        values
      end
      Result.new(columns: columns.map { |c| c[:name] }, column_types: columns.map { |c| c[:type] }, rows: rows, rows_affected: changes.length)
    end

    def conflict_arbiters(t, conflict)
      scope = table_columns(t)
      arbiters = t[:constraints].filter_map do |constraint|
        kind = constraint[:kind]
        next unless %i[primary_key unique exclude].include?(kind)
        name = constraint[:name] || (kind == :primary_key ? "#{t[:name]}_pkey" : "#{t[:name]}_#{constraint[:columns]&.join('_')}_key")
        elements = kind == :exclude ? constraint[:elements] : constraint[:columns].map { |n| { expr: { kind: :column, name: n }, op: '=' } }
        { name: name, kind: kind, columns: constraint[:columns], elements: elements, where: constraint[:where] }
      end
      # ON CONFLICT ON CONSTRAINT names only a constraint; a bare unique index arbitrates a column list.
      t[:indexes].select { |index| index[:unique] && !conflict[:constraint] }.each do |index|
        elements = index[:elements] || index[:columns].map { |n| { expr: { kind: :column, name: n } } }
        names = elements.map { |element| element[:expr][:name] if element[:expr][:kind] == :column }
        arbiters << { name: index[:name], kind: :unique, columns: names, elements: elements, where: index[:where], host_deps: index[:host_deps] }
      end
      if conflict[:constraint]
        arbiters.select! { |arbiter| arbiter[:name] == conflict[:constraint] }
        raise Error.new('42704', 'unknown conflict constraint') if arbiters.empty?
        raise Error.new('42809', 'exclusion arbiter cannot update') if conflict[:action] == :update && arbiters.any? { |a| a[:kind] == :exclude }
      elsif conflict[:elements]
        decorations_match = true
        names, expressions = [], []
        conflict[:elements].each do |element|
          name, matches, expression = resolve_conflict_element(element, t[:columns], scope)
          decorations_match &&= matches
          name ? names << name : expressions << expression
        end
        names = names.uniq.sort
        premise = compile_conflict_predicate(conflict[:predicate], scope) if conflict[:predicate]
        arbiters.select! do |arbiter|
          next false unless decorations_match && arbiter[:kind] != :exclude && arbiter[:columns]&.compact&.uniq&.sort == names
          keys = arbiter[:elements].each_with_index.filter_map do |element, position|
            compile_bound(element[:expr], scope, arbiter[:host_deps]) unless arbiter[:columns][position]
          end
          next false unless expressions.all? { |expression| keys.any? { |key| same_expression?(expression[:expr], key) && conflict_decorations_hold?(expression, key) } }
          next false unless keys.all? { |key| expressions.any? { |expression| same_expression?(expression[:expr], key) } }
          !arbiter[:where] || partial_predicate_implied?(compile_bound(arbiter[:where], scope, arbiter[:host_deps]), premise ? conjunctions(premise) : [])
        end
        raise Error.new('42P10', 'there is no unique or exclusion constraint matching the ON CONFLICT specification') if arbiters.empty?
        arbiters.sort_by! { |arbiter| [arbiter[:kind] == :primary_key ? 0 : 1, arbiter[:name].b] }
      elsif conflict[:action] == :update
        raise Error.new('42601', 'DO UPDATE requires a conflict target')
      end
      arbiters.map do |arbiter|
        written = arbiter[:kind] == :exclude ? [] : {}
        arbiter.merge(check: (exclusion_check(arbiter, scope) if arbiter[:kind] == :exclude), written: written,
                      expressions: arbiter[:elements].map { |element| compile_bound(element[:expr], scope, arbiter[:host_deps]) },
                      predicate: compile_bound_predicate(arbiter, scope))
      end
    end

    # A conflict target's names resolve before a parameter is bound. Which index matches it is found later.
    def check_conflict_target(t, conflict)
      scope = table_columns(t)
      conflict[:elements]&.each { |element| resolve_conflict_element(element, t[:columns], scope) }
      compile_conflict_predicate(conflict[:predicate], scope) if conflict[:predicate]
      conflict_arbiters(t, conflict) if conflict[:constraint]
    end

    def compile_conflict_predicate(node, scope)
      schema_expression_structure(node, :conflict)
      compile(node, scope)
    end

    # An inference element (upsert.md §2): a column, or an expression spelled like an index key.
    # A column returns [name, decorations_hold]; an expression returns [nil, true, {expr:, ...}],
    # its decorations checked against the index key it matches.
    def resolve_conflict_element(element, columns, scope = nil)
      raise Error.new('42P10', 'ASC/DESC is not allowed in ON CONFLICT clause') if element[:direction]
      raise Error.new('42P10', 'NULLS FIRST/LAST is not allowed in ON CONFLICT clause') if element[:nulls]
      node = element[:kind] == :collate ? element[:expr] : element
      opclass = element[:opclass] || node[:opclass]
      check_opclass = lambda do
        next unless opclass
        opclass = 'text_ops' if opclass == 'varchar_ops'
        unless FunctionCatalog::BTREE_OPCLASSES.value?(opclass) || %w[array_ops range_ops record_ops].include?(opclass)
          raise Error.new('42704', %(operator class "#{opclass}" does not exist for access method "btree"))
        end
      end
      unless node[:kind] == :column
        return [nil, true, nil] unless scope
        schema_expression_structure(node, :conflict)
        expression = compile(SourcePosition.keep(node, node.except(:opclass)), scope)
        collation = nil
        if element[:kind] == :collate
          resolve_collation(element[:name])
          collation = element[:name]
        end
        check_opclass.call
        return [nil, true, { expr: expression, collation: collation, opclass: opclass, columns: columns, node: node }]
      end
      column = columns.find { |candidate| candidate[:name] == node[:name] }
      raise Error.new('42703', "unknown column #{node[:name]}") unless column
      matches = true
      if element[:kind] == :collate
        resolve_collation(element[:name])
        matches &&= collatable_type?(column[:type]) && (column[:collation] || 'C') == element[:name]
      end
      check_opclass.call
      matches &&= opclass == conflict_opclass(column[:type]) if opclass
      [node[:name], matches]
    end

    def conflict_opclass(type)
      type.end_with?('[]') ? 'array_ops' : Types::RANGES.key?(type) ? 'range_ops' : @types.key?(type) ? 'record_ops' : FunctionCatalog::BTREE_OPCLASSES[type]
    end

    # An expression element's decorations hold against the index key it equals: the key's
    # collation (its expression's, by the storage rule) and the class of its result type.
    def conflict_decorations_hold?(element, key)
      if element[:collation]
        return false unless collatable_type?(key.type)
        referenced = schema_column_names(element[:node])
        column = element[:columns].find { |candidate| referenced.include?(candidate[:name]) && collatable_type?(candidate[:type]) }
        return false unless column && (column[:collation] || 'C') == element[:collation]
      end
      return false if element[:opclass] && element[:opclass] != conflict_opclass(key.type)
      true
    end

    def predicate_implies?(provided, required)
      return false unless provided
      return true if provided == required
      if provided[:kind] == :binary && provided[:op] == 'and'
        return predicate_implies?(provided[:left], required) || predicate_implies?(provided[:right], required)
      end
      false
    end

    # The row a candidate conflicts with, by a unique key before an exclusion. One this statement has not
    # written comes before those it has: a new key may equal a key that the statement moves.
    def conflict_row(arbiters, candidate, rows)
      exclusions, unique = arbiters.partition { |arbiter| arbiter[:kind] == :exclude }
      unmetered_index_entries do
        [unique, *exclusions.map { |exclusion| [exclusion] }].each do |group|
          %i[stored_conflict written_conflict].each do |search|
            group.each do |arbiter|
              next if search == :written_conflict && arbiter[:kind] == :exclude && arbiter[:written].empty?
              values = conflict_values(arbiter, candidate) or next
              row = send(search, arbiter, values, rows)
              return row if row
            end
          end
        end
      end
      nil
    end

    def stored_conflict(arbiter, values, rows)
      return stored_exclusion_row(arbiter[:check], rows, values) if arbiter[:kind] == :exclude
      base = rows.base_table
      stored_key_rows(base, conflict_index(arbiter), values).find { |stored| !rows.changed?(stored_row_key(base, stored)) }
    end

    def written_conflict(arbiter, values, rows)
      return arbiter[:written].find { |other, _| exclusion_conflict?(arbiter[:check], values, other) }&.last if arbiter[:kind] == :exclude
      arbiter[:written][ordered_key(rows.base_table, conflict_index(arbiter), values)]
    end

    # Later candidates conflict with a row this one wrote.
    def note_conflict_keys(table, arbiters, row)
      unmetered_index_entries do
        arbiters.each do |arbiter|
          if arbiter[:kind] == :exclude
            values = rederived { conflict_values(arbiter, row) }
            arbiter[:written] << [values, row] if values
            next
          end
          values = conflict_values(arbiter, row) or next
          arbiter[:written][ordered_key(table, conflict_index(arbiter), values)] ||= row
        end
      end
    end

    def conflict_index(arbiter) = (arbiter[:name] unless arbiter[:kind] == :primary_key)

    def conflict_values(arbiter, row)
      return exclusion_values(arbiter[:check], row) if arbiter[:kind] == :exclude
      return if arbiter[:predicate] && evaluate(arbiter[:predicate], row) != true
      values = arbiter[:expressions].map { |expression| evaluate(expression, row) }
      values unless values.any?(&:nil?)
    end
  end
  Engine.prepend(Mutations)
end
