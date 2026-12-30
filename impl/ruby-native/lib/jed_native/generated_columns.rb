# frozen_string_literal: true

module JedNative
  # Stored generated columns (generated-columns.md). A generated column keeps
  # its generation expression in column[:generated] and has no default. It is
  # computed after the base row is built and before NOT NULL and CHECK, and an
  # UPDATE recomputes it exactly when a column it references is a SET target.
  module GeneratedColumns
    SET_RETURNING = FunctionCatalog::SET_RETURNING
    FIXED_ZONE = /\A(?:utc|gmt|z|[+-]\d{1,2}(?::?\d{2})?)\z/i
    FK_UPDATE_WRITES = %i[cascade set_null set_default].freeze
    FK_DELETE_WRITES = %i[set_null set_default].freeze

    def create_table(stmt)
      if !stmt[:query] && stmt[:columns]&.any? { |column| column[:generated] }
        written = stmt[:columns]
        columns = written.map { |column| column.merge(type: Types.normalize(Sequences::SERIAL_TYPES[column[:type]] || column[:type])) }
        unless relation_exists?(stmt[:name])
          written.each { |column| refuse_generated_serial(stmt[:name], column) if column[:generated] }
          resolve_new_columns(written)
        end
        # §2.4: every column's type check, then the generation expressions in
        # column order, then the constraint rules.
        # A domain column arrives erased to its base, its domain kept beside it.
        columns.each { |column| check_virtual_column_type(column[:name], column[:domain] || column[:type]) if column[:virtual] }
        definition = { name: stmt[:name], columns: columns, constraints: [] }
        columns.each { |column| validate_generation(definition, column) if column[:generated] }
        inline = columns.filter_map { |column| column[:references]&.merge(columns: [column[:name]]) }
        validate_generated_foreign_keys(columns, stmt[:constraints] || [], inline)
        validate_virtual_constraints(columns, inline_constraints(columns) + (stmt[:constraints] || []))
      end
      super
    end

    def alter_table(stmt)
      table = @tables[stmt[:name]]
      drops = (stmt[:actions] || []).any? { |action| action[:kind] == :drop_column && action[:cascade] }
      super(table && drops ? stmt.merge(actions: cascaded_generated_drops(table, stmt[:actions])) : stmt)
    end

    # The actions with, before each CASCADE drop of a column, the drop of every generated column that
    # reads it (§6.6), so that the dependents of those go too.
    def cascaded_generated_drops(table, actions)
      expressions = table[:columns].to_h { |column| [column[:name], column[:generated]] }
      actions.flat_map do |action|
        name = action[:column]
        case action[:kind]
        when :add_column then expressions[name[:name]] ||= name[:generated]
        when :set_expression then expressions[name] = action[:expr]
        when :drop_expression then expressions[name] = nil
        when :drop_column
          readers = action[:cascade] && expressions.key?(name) ? expressions.select { |reader, expression| expression && reader != name && generation_column_names(expression).include?(name) }.keys : []
          [name, *readers].each { |dropped| expressions.delete(dropped) }
          next readers.map { |reader| action.merge(column: reader) } << action
        end
        [action]
      end
    end

    # §2.2: an index may not read a virtual column.
    def create_index(stmt)
      t = @tables[stmt[:table]]
      if t && t[:columns].any? { |column| column[:virtual] }
        virtual = t[:columns].select { |column| column[:virtual] }.map { |column| column[:name] }
        uses = (stmt[:elements] || []).any? { |element| (generation_column_names(element[:expr]) & virtual).any? } ||
               (generation_column_names(stmt[:where]) & virtual).any?
        raise Error.new('0A000', 'indexes on virtual generated columns are not supported') if uses
      end
      super
    end

    VIRTUAL_TYPE_DETAIL = 'Virtual generated columns that make use of user-defined types are not yet supported.'

    # A serial type gives its column a default.
    def refuse_generated_serial(table, column)
      return unless Sequences::SERIAL_TYPES.key?(column[:type])
      raise Error.new('42601', "both default and generation expression specified for column \"#{column[:name]}\" of table \"#{table}\"")
    end

    # §2.1: a virtual column may not have a domain or a user-defined type.
    def check_virtual_column_type(name, type)
      base = type.to_s
      base = base.delete_suffix('[]') while base.end_with?('[]')
      base = Types::RANGES[base] if Types::RANGES.key?(base) && Types::RANGES[base].is_a?(String)
      kind = user_type_kind(base)
      raise Error.new('0A000', "virtual generated column \"#{name}\" cannot have a domain type") if kind == :domain
      if kind == :composite
        (@types[base] || []).each { |field| check_virtual_column_type(field[:name], field[:type]) }
      end
      raise Error.new('0A000', "virtual generated column \"#{name}\" cannot have a user-defined type", detail: VIRTUAL_TYPE_DETAIL) if kind
    end

    # The kind of a user-defined type: :domain, :enum or :composite, else nil.
    def user_type_kind(type)
      return :domain if respond_to?(:domain_type, true) && domain_type(type)
      return :enum if respond_to?(:enum_type, true) && enum_type(type)
      return :composite if @types.key?(type)
      nil
    end

    def user_defined_type?(type)
      base = type.to_s
      base = base.delete_suffix('[]') while base.end_with?('[]')
      !user_type_kind(base).nil?
    end

    # An INSERT may target a generated column only with DEFAULT in every VALUES
    # row (§3.1), checked before any source row is read.
    def validate_generated_insert(t, stmt, indices)
      return if stmt[:default_values]
      raise Error.new('42601', 'INSERT column count mismatch') if stmt[:rows]&.any? { |row| row.length != indices.length }
      indices.each_with_index do |ordinal, position|
        column = t[:columns][ordinal]
        next unless column[:generated]
        all_default = !stmt[:query] && (stmt[:rows] || []).all? { |row| row[position]&.dig(:kind) == :default }
        raise generated_write_error(column) unless all_default
      end
    end

    # The generation plan for a table: [ordinal, compiled expression, column]
    # in column order, compiled once per statement. A later action of the same
    # ALTER TABLE may move the column, not the values the plan reads.
    def generation_plan(t, ordinals = nil)
      ordinals ||= t[:columns].each_index.select { |index| t[:columns][index][:generated] }
      # A virtual column is never computed or stored: its slot stays NULL (§3.1).
      ordinals = ordinals.reject { |index| t[:columns][index][:virtual] }
      return [] if ordinals.empty?
      scope = table_columns(t)
      ordinals.map { |ordinal| [ordinal, compile_bound(t[:columns][ordinal][:generated], scope, t[:columns][ordinal][:generated_deps] || []), t[:columns][ordinal].dup] }
    end

    def compute_generated(t, row, plan)
      plan.each do |ordinal, expression, column|
        row[ordinal] = assign_stored(t, evaluate(expression, row), column.merge(nullable: true), expression)
      end
      row
    end

    def generation_references(column)
      generation_column_names(column[:generated])
    end

    # A virtual NOT NULL column is checked by evaluating its expression (§3.1 step 3).
    def mutation_checks(t)
      checks = super
      virtual = t[:columns].each_index.select { |index| t[:columns][index][:virtual] && t[:columns][index][:nullable] == false }
      unless virtual.empty?
        scope = table_columns(t)
        checks.virtual = virtual.to_h { |index| [index, compile({ kind: :column, native_ordinal: index }, scope)] }
      end
      checks
    end

    private

    def virtual_column_detail(column, table)
      "Column \"#{column[:name]}\" of relation \"#{table_fields(table)[:table_name]}\" is a virtual generated column."
    end

    def generated_write_error(column)
      Error.new('428C9', "cannot insert a non-DEFAULT value into column \"#{column[:name]}\"",
                detail: "Column \"#{column[:name]}\" is a generated column.")
    end

    def resolve_assignments(t, assignments, scope)
      generated = t[:columns].each_index.select { |index| t[:columns][index][:generated] }
      return super if generated.empty?
      kept, targets = [], []
      assignments.each do |assignment|
        name = assignment[:column]
        if t[:columns].any? { |column| column[:name] == name && column[:generated] }
          unless assignment[:expr][:kind] == :default
            raise Error.new('428C9', "column \"#{name}\" can only be updated to DEFAULT", detail: "Column \"#{name}\" is a generated column.")
          end
          next
        end
        kept << assignment
        targets << name
      end
      result = super(t, kept, scope)
      recompute = generated.select { |ordinal| (generation_references(t[:columns][ordinal]) & targets).any? }
      result.instance_variable_set(:@native_generated, generation_plan(t, recompute)) unless recompute.empty?
      result
    end

    def apply_assignments(t, original, context, assignments, retain: false)
      replacement = super
      plan = assignments.instance_variable_get(:@native_generated)
      return replacement unless plan
      replaced_values(replacement, plan.map(&:first))
      compute_generated(t, replacement, plan)
    end

    # A generated column that the assignments make to be computed again counts as written (§3.2).
    def assigned_ordinals(assignments)
      super + (assignments.instance_variable_get(:@native_generated) || []).map(&:first)
    end

    def generation_column_names(node, result = [])
      case node
      when Array then node.each { |child| generation_column_names(child, result) }
      when Hash
        result << node[:name] if node[:kind] == :column && !result.include?(node[:name])
        node.each_value { |child| generation_column_names(child, result) }
      end
      result
    end

    def generation_column_position(node, name)
      case node
      when Array then node.lazy.filter_map { |child| generation_column_position(child, name) }.first
      when Hash
        return SourcePosition.of(node) if node[:kind] == :column && node[:name] == name
        generation_column_position(node.values, name)
      end
    end

    # Admission (generated-columns.md §2): the structural pre-walk, column
    # references, resolution, immutability, then the assignment type.
    def validate_generation(table, column, available: nil)
      node = column[:generated]
      generation_structure(node)
      generation_column_refs(node, table, available)
      expression, session_literal = tracking_session_reads do
        compile(node, table_columns(table)).tap do |compiled|
          cast_value(compiled.value, column[:type], source_type: 'text') if site_bare_literal?(compiled) && timezone_type?(column[:type])
        end
      end
      begin
        reject_index_dependency if session_literal
        validate_index_dependencies(expression)
      rescue Error => error
        raise error unless error.sqlstate == '42P17'
        raise Error.new('42P17', 'generation expression is not immutable')
      end
      generation_virtual_security(expression) if column[:virtual]
      generation_unsupported(expression)
      unless generation_assignable?(expression, column[:type])
        raise Error.new('42804', "column \"#{column[:name]}\" is of type #{column[:type]} but default expression is of type #{expression.type}",
                        hint: ErrorDetails::ASSIGNMENT_HINT)
      end
      expression
    end

    def generation_structure(node)
      case node
      when Array then node.each { |child| generation_structure(child) }
      when Hash
        case node[:kind]
        when :subquery, :exists, :array_query, :select, :values, :set_operation
          raise Error.new('0A000', 'cannot use subquery in column generation expression')
        when :param
          raise Error.new('42P02', "there is no parameter $#{node[:index]}")
        when :call
          name = node[:name].to_s.downcase
          raise Error.new('42P20', 'window functions are not allowed in column generation expressions') if node[:over]
          raise Error.new('42803', 'aggregate functions are not allowed in column generation expressions') if Functions.aggregate_call?(node)
          raise Error.new('0A000', 'set-returning functions are not allowed in column generation expressions') if SET_RETURNING.include?(name)
        when :srf
          raise Error.new('0A000', 'set-returning functions are not allowed in column generation expressions')
        end
        raise Error.new('0A000', 'cannot use subquery in column generation expression') if node[:query]
        node.each_value { |child| generation_structure(child) }
      end
    end

    def generation_column_refs(node, table, available)
      generation_column_names(node).each do |name|
        column = table[:columns].find { |candidate| candidate[:name] == name }
        raise Error.new('42703', "column \"#{name}\" does not exist", position: generation_column_position(node, name)) unless column
        if column[:generated]
          raise Error.new('42P17', "cannot use generated column \"#{name}\" in column generation expression",
                          detail: 'A generated column cannot reference another generated column.')
        end
        if available && !available.include?(name)
          raise Error.new('0A000', 'a generation expression cannot reference a column added by the same statement')
        end
      end
    end

    def generation_unsupported(expression)
      pending = [expression]
      until pending.empty?
        item = pending.pop
        case item
        when Array then pending.concat(item)
        when Hash then pending.concat(item.values)
        when Expression
          if item.kind == :call && item.value == 'timezone'
            zone = item.args.first
            fixed = zone && zone.kind == :literal && zone.value.is_a?(String) && zone.value.strip.match?(FIXED_ZONE)
            raise Error.new('0A000', 'timezone-dependent generation expressions are not supported') unless fixed
          end
          pending << item.args if item.args
        end
      end
    end

    # §2.3 step 5 (PostgreSQL's check_virtual_generated_security): a virtual
    # column's expression may not call a host function or use a user-defined
    # type.
    def generation_virtual_security(expression)
      pending = [expression]
      until pending.empty?
        item = pending.pop
        case item
        when Array then pending.concat(item)
        when Expression
          if %i[host_call host_cast].include?(item.kind)
            raise Error.new('0A000', 'generation expression uses user-defined function',
                            detail: 'Virtual generated columns that make use of user-defined functions are not yet supported.')
          end
          # A cast to a domain compiles to its base under a domain check.
          if %i[column cast literal].include?(item.kind) && user_defined_type?(item.type) || item.kind == :domain_check
            raise Error.new('0A000', 'generation expression uses user-defined type', detail: VIRTUAL_TYPE_DETAIL)
          end
          pending << item.args if item.args
        end
      end
    end

    def inline_constraints(columns)
      columns.flat_map do |column|
        result = []
        result << { kind: :primary_key, columns: [column[:name]] } if column[:primary_key]
        result << { kind: :unique, columns: [column[:name]] } if column[:unique]
        result << column[:references].merge(kind: :foreign_key, columns: [column[:name]]) if column[:references]
        result
      end
    end

    # §2.2: no key, EXCLUDE, or foreign key reads a virtual column.
    def validate_virtual_constraints(columns, constraints)
      virtual = columns.select { |column| column[:virtual] }.map { |column| column[:name] }
      return if virtual.empty?
      constraints.each do |constraint|
        case constraint[:kind]
        when :primary_key
          if ((constraint[:columns] || []) & virtual).any?
            raise Error.new('0A000', 'primary keys on virtual generated columns are not supported')
          end
        when :unique
          if ((constraint[:columns] || []) & virtual).any?
            raise Error.new('0A000', 'unique constraints on virtual generated columns are not supported')
          end
        when :exclude
          if (generation_column_names(constraint[:elements]) & virtual).any? || (generation_column_names(constraint[:where]) & virtual).any?
            raise Error.new('0A000', 'unique constraints on virtual generated columns are not supported')
          end
        when :foreign_key
          if ((constraint[:columns] || []) & virtual).any?
            raise Error.new('0A000', 'foreign key constraints on virtual generated columns are not supported')
          end
        end
      end
    end

    def generation_assignable?(expression, target)
      expression.type == 'null' || context_assignable?(expression, Types.normalize(target))
    end

    def validate_generated_foreign_keys(columns, constraints, inline)
      generated = columns.select { |column| column[:generated] }.map { |column| column[:name] }
      return if generated.empty?
      (constraints.select { |constraint| constraint[:kind] == :foreign_key } + inline).each do |constraint|
        next unless (constraint[:columns] || []).any? { |name| generated.include?(name) }
        if FK_UPDATE_WRITES.include?(constraint[:on_update])
          raise Error.new('42601', 'invalid ON UPDATE action for foreign key constraint containing generated column')
        end
        if FK_DELETE_WRITES.include?(constraint[:on_delete])
          raise Error.new('42601', 'invalid ON DELETE action for foreign key constraint containing generated column')
        end
      end
    end

    # What generated columns forbid of one ALTER TABLE action (§4), whose earlier actions have reached
    # `table`.
    def validate_generated_action(table, action)
      columns = table[:columns]
      column = columns.find { |candidate| candidate[:name] == action[:column] }
      case action[:kind]
      when :add_column
        added = action[:column]
        return unless added[:generated] && columns.none? { |candidate| candidate[:name] == added[:name] }
        added = added.merge(type: Types.normalize(added[:type]))
        refuse_generated_serial(table[:name], added)
        validate_column_type(added)
        check_virtual_column_type(added[:name], added[:type]) if added[:virtual]
        # The expression may read a column an earlier ADD COLUMN of the
        # same statement added (§6.1).
        validate_generation({ name: table[:name], columns: columns + [added], constraints: [] }, added)
        inline = added[:references] ? [added[:references].merge(columns: [added[:name]])] : []
        validate_generated_foreign_keys(columns + [added], [], inline)
        validate_virtual_constraints(columns + [added], inline_constraints([added]))
      when :add_constraint
        constraint = action[:constraint]
        validate_generated_foreign_keys(columns, [constraint], []) if constraint[:kind] == :foreign_key
        validate_virtual_constraints(columns, [constraint])
      when :set_default, :drop_default
        if column&.dig(:generated)
          # DROP EXPRESSION is refused for a virtual column, so that drop suggests nothing.
          change = action[:kind] == :set_default ? 'SET' : 'DROP'
          hint = "Use ALTER TABLE ... ALTER COLUMN ... #{change} EXPRESSION instead." unless change == 'DROP' && column[:virtual]
          raise Error.new('42601', "column \"#{column[:name]}\" of relation \"#{table[:name]}\" is a generated column", hint: hint)
        end
      when :drop_expression
        if column&.dig(:virtual)
          raise Error.new('0A000', 'ALTER TABLE / DROP EXPRESSION is not supported for virtual generated columns',
                          detail: virtual_column_detail(column, table))
        end
      when :set_expression
        validate_set_expression(table, column, action)
      when :set_type
        validate_generated_retype(table, column, action) if column&.dig(:generated)
        user = columns.find { |candidate| candidate[:generated] && generation_references(candidate).include?(action[:column]) }
        if user
          raise Error.new('0A000', 'cannot alter type of a column used by a generated column',
                          detail: "Column \"#{action[:column]}\" is used by generated column \"#{user[:name]}\".")
        end
      when :drop_column
        users = columns.select { |candidate| candidate[:generated] && candidate[:name] != action[:column] && generation_references(candidate).include?(action[:column]) }
        return if users.empty?
        raise Error.new('2BP01', "cannot drop column #{action[:column]} of table #{table[:name]} because other objects depend on it")
      end
    end

    def validate_set_expression(table, column, action)
      raise Error.new('42703', "column \"#{action[:column]}\" of relation \"#{table[:name]}\" does not exist") unless column
      unless column[:generated]
        raise Error.new('55000', "column \"#{column[:name]}\" of relation \"#{table[:name]}\" is not a generated column")
      end
      if column[:virtual] && table[:constraints].any? { |constraint| constraint[:kind] == :check }
        raise Error.new('0A000', 'ALTER TABLE / SET EXPRESSION is not supported for virtual generated columns in tables with check constraints',
                        detail: virtual_column_detail(column, table))
      end
      updated = column.merge(generated: action[:expr])
      columns = table[:columns].map { |candidate| candidate.equal?(column) ? updated : candidate }
      validate_generation({ name: table[:name], columns: columns, constraints: [] }, updated)
      if !column[:virtual] && generated_column_referenced?(table, column[:name])
        raise Error.new('0A000', 'SET EXPRESSION on a column a foreign key references is not supported yet')
      end
    end

    def validate_generated_retype(table, column, action)
      if action[:using]
        raise Error.new('42611', 'cannot specify USING when altering type of generated column',
                        detail: "Column \"#{column[:name]}\" is a generated column.")
      end
      type = Types.normalize(action[:type])
      check_virtual_column_type(column[:name], type) if column[:virtual]
      expression = compile_bound(column[:generated], table_columns(table), column[:generated_deps] || [])
      return if generation_assignable?(expression, type)
      raise Error.new('42804', "generation expression for column \"#{column[:name]}\" cannot be cast automatically to type #{action[:type]}")
    end

    # Whether a foreign key of any table references this table's column.
    def generated_column_referenced?(table, name)
      @tables.each_value.any? do |other|
        other[:constraints].any? do |constraint|
          next false unless constraint[:kind] == :foreign_key && constraint[:table] == table[:name]
          refs = constraint[:ref_columns] || table[:constraints].find { |item| item[:kind] == :primary_key }&.dig(:columns) || []
          refs.include?(name)
        end
      end
    end
  end
  Engine.prepend(GeneratedColumns)
end
