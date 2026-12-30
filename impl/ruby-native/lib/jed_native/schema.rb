# frozen_string_literal: true

module JedNative
  module SchemaChanges
    def dispatch(stmt)
      case stmt[:kind]
      when :alter_table then alter_table(stmt)
      else super
      end
    end

    def alter_table(stmt)
      return Result.new if stmt[:if_exists] && !@tables.key?(stmt[:name])
      original = table(stmt[:name])
      rewrite = alter_rewrite(original, stmt[:actions] || [])
      t = original.merge(columns: original[:columns].map(&:dup), constraints: Marshal.load(Marshal.dump(original[:constraints])), indexes: copy_index_definitions(original[:indexes] || []))
      t[:rows] = original[:rows].map { |row| row.respond_to?(:storage_reference) ? CarriedRow.new(row, []) : row.dup } if rewrite
      name_schema_constraints(t)
      prior_constraints = t[:constraints].dup
      sources = {}.compare_by_identity
      t[:columns].each_with_index { |column, index| sources[column] = index }
      scanned = validated = false
      scan = lambda do
        charge_alter_scan(original, (0...original[:columns].length).to_a) unless scanned
        scanned = true
      end
      retype = false
      retyped = []
      unproven = [] # virtual columns whose NOT NULL this statement must prove
      rekey = rewrite == :keys
      case stmt[:action]
      when :rename
        new_name = t[:database] ? domain_key(t[:database], stmt[:new_name]) : stmt[:new_name]
        raise Error.new('42P07', 'relation already exists') if relation_exists?(new_name)
        @tables.delete(t[:name])
        @sequences.transform_values! do |sequence|
          sequence[:owned_by]&.first == t[:name] ? sequence.merge(owned_by: [new_name, sequence[:owned_by].last]) : sequence
        end
        @tables.transform_values! do |other|
          constraints = other[:constraints].map do |constraint|
            constraint[:kind] == :foreign_key && constraint[:table] == t[:name] ? constraint.merge(table: new_name) : constraint
          end
          constraints == other[:constraints] ? other : other.merge(constraints: constraints)
        end
        t[:constraints].each { |constraint| constraint[:table] = new_name if constraint[:kind] == :foreign_key && constraint[:table] == t[:name] }
        names = original[:columns].map { |column| column[:name] }
        rewrite_table_expressions(t, stmt[:new_name], names) { |text| DefinitionText.rename_table(text, t[:local_name] || t[:name], names, stmt[:new_name]) }
        t[:name] = new_name
        t[:local_name] = stmt[:new_name]
        t.delete(:shadowed_main)
      when :rename_column
        index = t[:columns].index { |c| c[:name] == stmt[:column] }
        raise Error.new('42703', 'column does not exist') unless index
        raise Error.new('42701', 'column already exists') if t[:columns].any? { |c| c[:name] == stmt[:new_name] }
        t[:columns][index][:name] = stmt[:new_name]
        t[:constraints].each { |c| c[:columns] = c[:columns].map { |n| n == stmt[:column] ? stmt[:new_name] : n } if c[:columns] }
        names = original[:columns].map { |column| column[:name] }
        own_name = t[:local_name] || t[:name]
        rewrite_table_expressions(t, own_name, t[:columns].map { |column| column[:name] }) do |text|
          DefinitionText.rename_column(text, own_name, names, stmt[:column], stmt[:new_name])
        end
        t[:indexes].each { |index| index[:columns]&.map! { |name| name == stmt[:column] ? stmt[:new_name] : name } }
        @tables.transform_values! do |other|
          constraints = other[:constraints].map do |constraint|
            if constraint[:kind] == :foreign_key && constraint[:table] == t[:name] && constraint[:ref_columns]
              constraint.merge(ref_columns: constraint[:ref_columns].map { |name| name == stmt[:column] ? stmt[:new_name] : name })
            else
              constraint
            end
          end
          other.merge(constraints: constraints)
        end
      when :rename_constraint
        constraint = t[:constraints].find { |c| c[:name] == stmt[:column] && c[:kind] != :primary_key }
        raise Error.new('42704', 'constraint does not exist') unless constraint
        raise Error.new('42710', 'constraint already exists') if t[:constraints].any? { |item| item[:name] == stmt[:new_name] }
        constraint[:name] = stmt[:new_name]
        if %i[unique exclude].include?(constraint[:kind])
          t[:indexes].each { |index| index[:name] = stmt[:new_name] if index[:name] == stmt[:column] }
          %i[native_secondary_metadata native_secondary_indexes native_auxiliary_indexes].each do |trees|
            t[trees] = t[trees].transform_keys { |name| name == stmt[:column] ? stmt[:new_name] : name }.freeze if t[trees]
          end
        end
      else
        (stmt[:actions] || []).each do |action|
          case action[:kind]
          when :add_column
            column = action[:column].dup
            if t[:columns].any? { |c| c[:name] == column[:name] }
              next if action[:if_not_exists]
              raise Error.new('42701', 'duplicate column')
            end
            scan.call
            serial = Sequences::SERIAL_TYPES[column[:type]]
            identity = column[:identity]
            column[:type] = Types.normalize(serial || column[:type])
            validate_column_type(column)
            validate_column_collation(column) if column[:collation]
            if serial || identity
              options = identity ? identity[:options] : {}
              name = create_owned_sequence(t, column, t[:columns].length, options, reserved: [column[:unique_name]].compact)
              column[:default] = identity_default(name)
              column[:nullable] = false
              column[:identity] = identity[:mode] if identity
            end
            if column[:virtual]
              # A virtual column's slot is NULL (generated-columns.md §6.1).
              t[:rows].each { |row| row << nil }
            elsif column[:generated]
              # Each existing row's value is the expression over that row
              # (generated-columns.md §6.1).
              generation = compile(column[:generated], table_columns(t))
              t[:rows].each { |row| row << assign_stored(t, evaluate(generation, row), column, generation) }
            else
              record_default(column, column[:default]) if column[:default] && !identity && !serial
              default_node = column_default_node(column)
              # The DEFAULT folds at plan time like an INSERT's (planner.md §3.7).
              expression = default_node && fold_constants(compile(default_node, []))
              t[:rows].each { |row| row << assign_stored(t, expression && evaluate(expression, []), column, expression) }
            end
            t[:columns] << column
            if column[:primary_key]
              raise Error.new('42P16', 'multiple primary keys') if t[:constraints].any? { |constraint| constraint[:kind] == :primary_key }
              column[:nullable] = false
              t[:constraints] << { kind: :primary_key, columns: [column[:name]], name: "#{t[:name]}_pkey" }
            end
            t[:constraints] << { kind: :unique, columns: [column[:name]], name: column[:unique_name] || "#{t[:name]}_#{column[:name]}_key" } if column[:unique]
            t[:constraints].concat(column[:checks] || [])
            t[:constraints] << column[:references].merge(kind: :foreign_key, columns: [column[:name]]) if column[:references]
          when :drop_column
            index = t[:columns].index { |c| c[:name] == action[:column] }
            unless index
              next if action[:if_exists]
              raise Error.new('42703', 'column does not exist')
            end
            dependent = t[:constraints].select { |constraint| constraint[:kind] == :exclude && schema_uses_column?(constraint[:where], action[:column]) }
            raise Error.new('2BP01', 'exclusion predicate depends on column') if !dependent.empty? && !action[:cascade]
            t[:constraints] -= dependent
            drop_incoming_foreign_keys(t, [action[:column]], action[:cascade], dropping_columns: true)
            raise Error.new('0A000', 'dropping a primary-key column is not supported') if t[:constraints].any? { |constraint| constraint[:kind] == :primary_key && constraint[:columns].include?(action[:column]) }
            scan.call
            t[:columns].delete_at(index)
            t[:rows].each { |row| row.delete_at(index) }
            t[:constraints].reject! { |c| c[:columns]&.include?(action[:column]) }
            t[:constraints].reject! { |constraint| schema_uses_column?(constraint[:expr], action[:column]) || schema_uses_column?(constraint[:elements], action[:column]) }
            t[:indexes].reject! { |entry| schema_uses_column?(entry, action[:column]) }
            @sequences = @sequences.filter_map do |name, sequence|
              owner = sequence[:owned_by]
              next if owner == [t[:name], index]
              sequence = sequence.merge(owned_by: [t[:name], owner.last - 1]) if owner && owner.first == t[:name] && owner.last > index
              [name, sequence]
            end.to_h
          when :add_constraint
            if action[:constraint][:kind] != :primary_key
              validated = true
            elsif rekey
              scan.call
            end
            constraint = action[:constraint].dup
            raise Error.new('42P16', 'multiple primary keys') if constraint[:kind] == :primary_key && t[:constraints].any? { |c| c[:kind] == :primary_key }
            (constraint[:columns] || []).each do |name|
              column = t[:columns].find { |item| item[:name] == name }
              raise Error.new('42703', 'constraint column does not exist') unless column
              column[:nullable] = false if constraint[:kind] == :primary_key
            end
            if constraint[:kind] == :foreign_key && constraint[:ref_columns] && constraint[:ref_columns].uniq.length != constraint[:ref_columns].length
              raise Error.new('42701', 'referenced column appears more than once')
            end
            if constraint[:kind] == :exclude
              names = constraint[:elements].map { |element| element[:expr][:name] }
              raise Error.new('42701', 'exclusion column appears more than once') unless names.uniq.length == names.length
              constraint[:elements].each do |element|
                raise Error.new('0A000', 'unsupported exclusion operator') unless %w[= && @> <@].include?(element[:op])
                type = compile(element[:expr], table_columns(t)).type
                raise Error.new('42704', 'no exclusion operator class') if element[:op] == '=' && Types::RANGES.key?(type)
              end
            end
            if constraint[:kind] == :check
              schema_expression_structure(constraint[:expr], :check)
              compile_boolean_value(constraint[:expr], table_columns(t))
            end
            resolve_foreign_key(t, constraint) if constraint[:kind] == :foreign_key
            reject_constraint_name(original, t, constraint) if constraint[:name]
            t[:constraints] << constraint
            name_schema_constraints(t)
          when :drop_constraint, :drop_primary_key
            # A primary key has no name to drop it by (alter.md §3.4).
            found = t[:constraints].find { |c| action[:kind] == :drop_primary_key ? c[:kind] == :primary_key : c[:kind] != :primary_key && c[:name] == action[:name] }
            raise Error.new('42704', 'constraint does not exist') unless found || action[:if_exists]
            drop_incoming_foreign_keys(t, found[:columns], action[:cascade]) if found && %i[primary_key unique].include?(found[:kind])
            scan.call if rekey && found && found[:kind] == :primary_key
            t[:constraints].delete(found)
            t[:indexes].reject! { |index| index[:name] == found[:name] } if found && %i[unique exclude].include?(found[:kind])
          when :add_identity, :drop_identity, :set_generated, :set_identity_options, :alter_identity
            apply_identity_action(t, action)
          when :set_expression
            index = t[:columns].index { |c| c[:name] == action[:column] }
            raise Error.new('42703', 'column does not exist') unless index
            column = t[:columns][index]
            column[:generated] = action[:expr]
            column[:generated_deps] = host_dependencies(compile(action[:expr], table_columns(t)), check: true) unless column[:virtual]
            if column[:virtual]
              # Catalog-only; a NOT NULL column checks every row (§6.3).
              scan.call if column[:nullable] == false
              unproven << column
            else
              # A stored column rewrites every row; its keys, indexes and
              # CHECKs are re-validated with the end state (§6.3).
              scan.call
              retype = true
              plan = generation_plan(t, [index])
              t[:rows].each { |row| compute_generated(t, row, plan) }
              raise not_null_violation(t, column[:name]) if column[:nullable] == false && t[:rows].any? { |row| row[index].nil? }
            end
          when :drop_expression
            column = t[:columns].find { |c| c[:name] == action[:column] }
            raise Error.new('42703', 'column does not exist') unless column
            if column[:generated]
              column.delete(:generated)
            elsif !action[:if_exists]
              raise Error.new('55000', "column \"#{column[:name]}\" of relation \"#{t[:name]}\" is not a generated column")
            end
          when :set_default, :drop_default, :set_not_null, :drop_not_null, :set_type
            index = t[:columns].index { |c| c[:name] == action[:column] }
            raise Error.new('42703', 'column does not exist') unless index
            column = t[:columns][index]
            if column[:identity] && %i[set_default drop_default drop_not_null].include?(action[:kind])
              raise Error.new('42601', 'identity column requires DROP IDENTITY first')
            end
            case action[:kind]
            when :set_default
              record_default(column, action[:expr])
            when :drop_default then column.delete(:default)
            when :set_not_null
              if column[:virtual]
                scan.call
                unproven << column
              else
                if t[:rows].any? { |r| r[index].nil? }
                  charge_alter_scan(original, [sources[column]])
                  raise not_null_violation(t, column[:name])
                end
              end
              column[:nullable] = false
            when :drop_not_null
              raise Error.new('42P16', 'primary key cannot be nullable') if t[:constraints].any? { |c| c[:kind] == :primary_key && c[:columns].include?(column[:name]) }
              column[:nullable] = true
            when :set_type
              scan.call
              retype = true
              retyped |= [column[:name]]
              source_columns = table_columns(t)
              old_type = column[:type]
              declared = column.dup
              column[:type] = Types.normalize(action[:type])
              column[:type_mod] = action[:type_mod]
              # What the file held of a host type is not of the new one.
              column.delete(:host_storage)
              column.delete(:host_default)
              if action.key?(:domain)
                action[:domain] ? column[:domain] = action[:domain] : column.delete(:domain)
              end
              validate_type(column[:type], column[:type_mod])
              if %w[json jsonpath].include?(column[:type]) && t[:constraints].any? { |constraint| %i[primary_key unique].include?(constraint[:kind]) && constraint[:columns].include?(column[:name]) }
                raise Error.new('0A000', 'type is not keyable')
              end
              validate_schema_foreign_types(t)
              retype_identity_sequence(column, old_type) if column[:identity]
              retype_column_default(column, declared, action)
              if column[:virtual]
                # The slot stays NULL; reads evaluate under the new type (§6.4).
                check_virtual_not_null(t, index)
              else
                convert, checked = column_conversion(column, declared, action, source_columns)
                t[:rows].each do |row|
                  charge_checked if action[:domain]
                  value = evaluate(convert, row)
                  charge_checked if checked
                  # Only a null is a violation of the table (error-fields.md §4).
                  row[index] = value.nil? ? assign_stored(t, value, column, convert) : assign(value, column, convert)
                end
              end
            end
          else raise Error.new('0A000', "ALTER action #{action[:kind]} is not implemented")
          end
        end
      end
      if rewrite
        keys = primary_ordinals(t)
        t[:rows].each { |row| keys.each { |key| row.discard_storage_reference(key) } if row.is_a?(CarriedRow) }
      end
      # A rewrite reads the table once, and its rows then serve the added
      # constraints. A column that becomes NOT NULL is read again (alter.md §2).
      narrowed = t[:columns].filter_map do |column|
        source = sources[column]
        source if source && !column[:virtual] && column[:nullable] == false && original[:columns][source][:nullable] != false
      end
      charge_alter_scan(original, narrowed) unless narrowed.empty?
      # Every rewrite proves the NOT NULL of each virtual column again (generated-columns.md §4.1).
      t[:columns].each_with_index { |column, index| check_virtual_not_null(t, index) if rewrite || unproven.any? { |entry| entry.equal?(column) } }
      scan.call if validated
      number_unkeyed_rows(original, t) if primary_ordinals(t).empty? && !primary_ordinals(original).empty?
      rebind_retyped_expressions(original, t, retyped) if retype
      validate_definition(t)
      constraints = if stmt[:action]
                      []
                    elsif retype
                      t[:constraints]
                    else
                      t[:constraints].reject { |constraint| prior_constraints.any? { |prior| prior.equal?(constraint) } }
                    end
      validate_alter_constraints(t, constraints)
      discard_rebuilt_trees(original, t, retype || rekey ? nil : constraints) if rewrite || !constraints.empty?
      if retype || rekey
        t[:indexes].each do |index|
          # Imported UNIQUE constraints retain their backing index for paging.
          # Their keys were checked above, just as for an in-memory constraint.
          next if t[:constraints].any? { |constraint| constraint[:kind] == :unique && constraint[:name] == index[:name] }
          columns = table_columns(t)
          expressions = (index[:elements] || []).map { |element| compile_bound(element[:expr], columns, index[:host_deps]) }
          predicate = compile_bound_predicate(index, columns)
          # The rewrite's scan already paid for the rows an index is rebuilt from.
          unmetered_storage_scope do
            t[:rows].each do |row|
              next if predicate && evaluate(predicate, row) != true
              expressions.each { |expression| evaluate(expression, row) }
            end
          end
        end
      end
      @tables[t[:name]] = t
      catalog_changed(t)
      Result.new
    end

    private

    # What an ALTER TABLE does to the stored rows (alter.md §2): nil when it changes the catalog only and
    # the table keeps its trees, :rows when it stores each row again, :keys when it also gives them
    # other storage keys.
    def alter_rewrite(table, actions)
      columns = table[:columns].to_h { |column| [column[:name], column[:virtual]] }
      primary = key = table[:constraints].find { |constraint| constraint[:kind] == :primary_key }&.dig(:columns)
      rows = rekeyed = false
      actions.each do |action|
        name = action[:column].is_a?(Hash) ? action[:column][:name] : action[:column]
        case action[:kind]
        when :add_column
          next if columns.key?(name) && action[:if_not_exists]
          rows = true
          columns[name] = action[:column][:virtual]
          key = [name] if action[:column][:primary_key]
        when :drop_column
          rows ||= columns.key?(name)
          columns.delete(name)
        when :set_type
          rows = true
          rekeyed ||= primary&.include?(name)
        when :set_expression then rows ||= !columns[name]
        when :drop_primary_key then key = nil
        when :add_constraint then key = action[:constraint][:columns] if action[:constraint][:kind] == :primary_key
        end
      end
      rekeyed || key != primary ? :keys : (:rows if rows)
    end

    # An index over rewritten values or other row keys, or of a constraint this statement adds, is built
    # as a new tree. Every other index keeps its own. `constraints` are the added ones, nil for all.
    def discard_rebuilt_trees(original, table, constraints)
      table.delete(:native_primary_tree) unless table[:rows].equal?(original[:rows])
      names = constraints&.filter_map { |constraint| constraint[:name] if %i[unique exclude].include?(constraint[:kind]) }
      %i[native_secondary_metadata native_auxiliary_indexes].each do |trees|
        next unless table[trees]
        table[trees] = names ? table[trees].except(*names).freeze : {}.freeze
      end
      table[:indexes] = table[:indexes].map do |index|
        names && !names.include?(index[:name]) ? index : index.except(:storage_tree_profile, :storage_gist_profile, :storage_index)
      end
    end

    # The indexes of an altered table whose trees are yet to be built.
    def rebuilt_index_names(table)
      kept = [table[:native_secondary_metadata], table[:native_auxiliary_indexes]].compact.flat_map(&:keys)
      catalog_indexes(table).map { |index| index[:name] } - kept
    end

    # Rows that lose their primary key take row ids from 0 in the order of that key.
    def number_unkeyed_rows(original, table)
      codec = statistics_codec
      primary = primary_ordinals(original)
      keys = original[:rows].map { |row| written_key(original, codec, primary, row, 0) }
      rowids = []
      keys.each_index.sort_by { |ordinal| keys[ordinal] }.each_with_index { |ordinal, rowid| rowids[ordinal] = rowid }
      table.merge!(rowids: rowids, next_rowid: rowids.length)
    end

    def charge_alter_scan(table, columns)
      return if table[:rows].empty?
      debit(full_scan_pages(table))
      charge_each(table[:rows].length)
      charge_scan_payload(table, nil, columns)
    end

    def validate_alter_constraints(table, constraints)
      columns = table_columns(table)
      constraints.each do |constraint|
        if constraint[:kind] == :exclude
          check = exclusion_check(constraint, columns)
          keys = []
          table[:rows].each do |row|
            next if check.predicate && evaluate(check.predicate, row) != true
            key = check.expressions.map { |expression| evaluate(expression, row) }
            keys.each do |other|
              charge
              raise exclusion_violation(table, constraint, key, other, existing: true) if exclusion_conflict?(check, key, other)
            end
            keys << key
          end
        else
          if constraint[:kind] == :foreign_key && constraint[:table] == table[:name]
            local = constraint[:columns].map { |name| columns.index { |column| column[:name] == name } }
            remote = constraint[:ref_columns].map { |name| columns.index { |column| column[:name] == name } }
            table[:rows].each do |row|
              key = local.map { |index| row[index] }
              next if key.any?(&:nil?)
              table[:rows].each do |candidate|
                charge
                break if remote.each_with_index.all? { |index, position| !candidate[index].nil? && Types.compare(key[position], candidate[index]).zero? }
              end
            end
          end
          validate_rows(table.merge(constraints: [constraint], indexes: []), table[:rows])
        end
      end
    end

    # Rewrites the text of each expression of a table's own: its CHECKs, generated
    # columns, index keys and partial predicates. The rewritten one names `table`,
    # whose columns are `names`.
    def rewrite_table_expressions(table, name, names, &rewrite)
      replace = ->(holder, key) { holder[key] = rewritten_expression(holder[key], name, names, &rewrite) if holder[key] }
      table[:columns].each { |column| replace.call(column, :generated) }
      (table[:constraints] + (table[:indexes] || [])).each do |holder|
        replace.call(holder, :expr)
        replace.call(holder, :where)
        holder[:elements] &&= holder[:elements].map do |element|
          expression = rewritten_expression(element[:expr], name, names, &rewrite)
          expression = { kind: :column, name: expression[:name] } if expression[:kind] == :column
          element.merge(expr: expression)
        end
      end
    end

    def rewritten_expression(node, table, names)
      text = yield(node.is_a?(WrittenExpression) || node[:kind] != :column ? catalog_expression(node) : SQLRender.identifier(node[:name]))
      RelationFields.bind_table(DefinitionText.parse(text), table, names)
    end

    # A key's constraint is named by its index. A primary key has no name (alter.md §3.4).
    def reject_constraint_name(original, table, constraint)
      name = constraint[:name]
      named = ->(definition) { definition[:constraints].any? { |item| item[:kind] != :primary_key && item[:name] == name } }
      if %i[unique exclude].include?(constraint[:kind]) && relation_exists?(name)
        removed = named.call(original) && !named.call(table)
        raise Error.new('42P07', "relation already exists: #{name}") unless removed
      end
      raise Error.new('42710', "constraint \"#{name}\" for relation \"#{table[:name]}\" already exists") if named.call(table)
    end

    def name_schema_constraints(table)
      used = table[:constraints].filter_map { |constraint| constraint[:name] }
      table[:constraints].each do |constraint|
        next if constraint[:name]
        suffix = { primary_key: 'pkey', unique: 'key', check: 'check', foreign_key: 'fkey', exclude: 'excl' }.fetch(constraint[:kind])
        columns = constraint[:columns] || (constraint[:elements] || []).map { |element| element[:expr][:name] }
        columns = [] if constraint[:kind] == :primary_key
        base = ([table[:name]] + columns + [suffix]).join('_')
        name, n = base, 0
        while used.include?(name)
          n += 1
          name = "#{base}#{n}"
        end
        constraint[:name] = name
        used << name
      end
    end

    def drop_incoming_foreign_keys(table, columns, cascade, dropping_columns: false)
      @tables.transform_values! do |other|
        constraints = other[:name] == table[:name] ? table[:constraints] : other[:constraints]
        dependencies = constraints.select do |constraint|
          next false unless constraint[:kind] == :foreign_key && constraint[:table] == table[:name]
          refs = constraint[:ref_columns] || table[:constraints].find { |item| item[:kind] == :primary_key }&.dig(:columns) || []
          # A self-reference that uses the dropped column goes with it.
          (refs & columns).any? && !(other[:name] == table[:name] && (constraint[:columns] & columns).any? && dropping_columns)
        end
        raise Error.new('2BP01', 'foreign key depends on column or key') unless dependencies.empty? || cascade
        if other[:name] == table[:name]
          table[:constraints] -= dependencies
          other
        else
          other.merge(constraints: constraints - dependencies)
        end
      end
    end

    def validate_schema_foreign_types(table)
      (@tables.values.reject { |item| item[:name] == table[:name] } + [table]).each do |child|
        child[:constraints].each do |constraint|
          next unless constraint[:kind] == :foreign_key && (child[:name] == table[:name] || constraint[:table] == table[:name])
          parent = constraint[:table] == table[:name] ? table : @tables[constraint[:table]]
          next unless parent
          names = constraint[:ref_columns] || parent[:constraints].find { |item| item[:kind] == :primary_key }&.dig(:columns) || []
          constraint[:columns].zip(names).each do |local, remote|
            a = child[:columns].find { |column| column[:name] == local }
            b = parent[:columns].find { |column| column[:name] == remote }
            compatible = a && b && (a[:type] == b[:type] || Types::INTEGER_BITS.key?(a[:type]) && (Types::INTEGER_BITS.key?(b[:type]) || b[:type] == 'decimal') || %w[f32 f64].include?(a[:type]) && %w[f32 f64].include?(b[:type]))
            raise Error.new('42804', 'foreign key column types do not match') unless compatible
          end
        end
      end
    end

    def schema_uses_column?(node, name)
      case node
      when Array then node.any? { |child| schema_uses_column?(child, name) }
      when Hash
        node[:kind] == :column && node[:name] == name || node.values.any? { |child| schema_uses_column?(child, name) }
      else false
      end
    end

    def identity_default(name)
      spelling = name.match?(/\A[a-z_][a-z_0-9]*\z/) ? name : SQLRender.identifier(name)
      { kind: :call, name: 'nextval', args: [{ kind: :literal, type: 'text', value: spelling }] }
    end

    def create_owned_sequence(table, column, ordinal, options, reserved: [])
      raise Error.new('22023', 'identity requires an integer column') unless Types::INTEGER_BITS.key?(column[:type])
      raise Error.new('42601', 'identity sequence options do not accept AS') if options.key?(:type)
      base = object_name(table[:name], column[:name], 'seq')
      name, suffix = options[:name] || base, 0
      if options[:name]
        raise Error.new('42939', 'reserved sequence name') if name.start_with?('jed_')
        raise Error.new('42P07', 'relation already exists') if relation_exists?(name)
      else
        while relation_exists?(name) || reserved.include?(name)
          suffix += 1
          name = object_name(table[:name], column[:name], "seq#{suffix}")
        end
      end
      definition = sequence_definition(options.reject { |key, _| key == :name }.merge(type: column[:type]))
      definition = definition.merge(owned_by: [table[:name], ordinal])
      definition[:temporary] = true if table[:temporary]
      @sequences[name] = definition
      name
    end

    def apply_identity_action(table, action)
      index = table[:columns].index { |column| column[:name] == action[:column] }
      raise Error.new('42703', 'column does not exist') unless index
      column = table[:columns][index]
      if action[:kind] == :add_identity
        definition = action[:identity]
        name = create_owned_sequence(table, column, index, definition[:options])
        if column[:nullable] != false || column[:identity] || column[:default]
          raise Error.new('55000', 'column must be NOT NULL, without a default or identity')
        end
        column[:identity] = definition[:mode]
        column[:default] = identity_default(name)
      elsif action[:kind] == :drop_identity
        unless column[:identity]
          return if action[:if_exists]
          raise Error.new('55000', 'column is not an identity column')
        end
        name = column[:default][:args].first[:value]
        @sequences.delete(name)
        @sequence_session&.delete(name)
        column.delete(:default)
        column.delete(:identity)
      else
        raise Error.new('55000', 'column is not an identity column') unless column[:identity]
        actions = action[:kind] == :alter_identity ? action[:actions] : [action]
        options = {}
        actions.each do |item|
          if item[:kind] == :set_generated
            column[:identity] = item[:mode]
          elsif item[:kind] == :set_identity_options
            options.merge!(item[:options])
          else
            raise Error.new('42601', 'invalid identity action')
          end
        end
        unless options.empty?
          name = column[:default][:args].first[:value]
          @sequences[name] = sequence_definition(options.merge(type: column[:type]), @sequences.fetch(name))
        end
      end
    end

    def copy_index_definitions(value)
      case value
      when WrittenExpression then value
      when Hash
        value.to_h { |key, item| [key, key.to_s.start_with?('storage_') ? item : copy_index_definitions(item)] }
      when Array then value.map { |item| copy_index_definitions(item) }
      when String then value.dup
      else value
      end
    end

    def retype_identity_sequence(column, old_type)
      bits = Types::INTEGER_BITS[column[:type]]
      raise Error.new('22023', 'identity requires an integer column') unless bits
      old_bits = Types::INTEGER_BITS[old_type]
      name = column[:default][:args].first[:value]
      sequence = @sequences.fetch(name)
      options = { type: column[:type] }
      options[:maxvalue] = (1 << (bits - 1)) - 1 if sequence[:max_value] == (1 << (old_bits - 1)) - 1
      options[:minvalue] = -(1 << (bits - 1)) if sequence[:min_value] == -(1 << (old_bits - 1))
      @sequences[name] = sequence_definition(options, sequence)
    end
  end
  Engine.prepend(SchemaChanges)
end
