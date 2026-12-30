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
        columns = stmt[:columns].map { |column| column.merge(type: Types.normalize(column[:type])) }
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
      original = stmt[:action] ? nil : @tables[stmt[:name]]
      stmt = validate_generated_alter(original, stmt) if original
      super(stmt)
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

    # A NOT NULL virtual column checks every row by evaluating its expression
    # (generated-columns.md §4.1).
    def check_virtual_not_null(t, index)
      column = t[:columns][index]
      return unless column[:virtual] && column[:nullable] == false
      expression = compile({ kind: :column, native_ordinal: index }, table_columns(t))
      t[:rows].each do |row|
        next unless evaluate(expression, row).nil?
        raise not_null_violation(t, column[:name])
      end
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

    # The generation plan for a table: [ordinal, compiled expression] in
    # column order, compiled once per statement.
    def generation_plan(t, ordinals = nil)
      ordinals ||= t[:columns].each_index.select { |index| t[:columns][index][:generated] }
      # A virtual column is never computed or stored: its slot stays NULL (§3.1).
      ordinals = ordinals.reject { |index| t[:columns][index][:virtual] }
      return [] if ordinals.empty?
      scope = table_columns(t)
      ordinals.map { |ordinal| [ordinal, compile_bound(t[:columns][ordinal][:generated], scope, t[:columns][ordinal][:generated_deps] || [])] }
    end

    def compute_generated(t, row, plan)
      plan.each do |ordinal, expression|
        row[ordinal] = assign_stored(t, evaluate(expression, row), t[:columns][ordinal].merge(nullable: true), expression)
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
      plan ? compute_generated(t, replacement, plan) : replacement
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
      expression = compile(node, table_columns(table))
      begin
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
      source = expression.type
      return true if source == target || %w[null unknown].include?(source)
      return true if expression.kind == :literal && expression.extra.is_a?(Hash) && expression.extra[:untyped]
      numeric = %w[i16 i32 i64 decimal f32 f64]
      return true if numeric.include?(source) && numeric.include?(target)
      return true if %w[text bpchar].include?(source) && %w[text bpchar].include?(target)
      return true if source.end_with?('[]') && target.end_with?('[]')
      return true if source == 'record' && @types.key?(target)
      source == 'jsonb' && target == 'json'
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

    # ALTER TABLE forms that a generated column restricts (§4).
    # A CASCADE drop of a referenced column also drops each generated column
    # that references it (§4.4); the statement gains those drops.
    def validate_generated_alter(table, stmt)
      columns = table[:columns].map(&:dup)
      actions = []
      (stmt[:actions] || []).each do |action|
        actions << action
        case action[:kind]
        when :add_column
          column = action[:column]
          if column[:generated]
            column = column.merge(type: Types.normalize(column[:type]))
            check_virtual_column_type(column[:name], column[:type]) if column[:virtual]
            definition = { name: table[:name], columns: columns + [column], constraints: [] }
            # The expression may read a column an earlier ADD COLUMN of the
            # same statement added (§6.1).
            validate_generation(definition, column)
            inline = column[:references] ? [column[:references].merge(columns: [column[:name]])] : []
            validate_generated_foreign_keys(columns + [column], [], inline)
            validate_virtual_constraints(columns + [column], inline_constraints([column]))
          end
          columns << column
        when :add_constraint
          constraint = action[:constraint]
          if constraint
            validate_generated_foreign_keys(columns, [constraint], []) if constraint[:kind] == :foreign_key
            validate_virtual_constraints(columns, [constraint])
          end
        when :set_default, :drop_default
          column = columns.find { |candidate| candidate[:name] == action[:column] }
          if column&.dig(:generated)
            # DROP EXPRESSION is refused for a virtual column, so that drop suggests nothing.
            change = action[:kind] == :set_default ? 'SET' : 'DROP'
            hint = "Use ALTER TABLE ... ALTER COLUMN ... #{change} EXPRESSION instead." unless change == 'DROP' && column[:virtual]
            raise Error.new('42601', "column \"#{column[:name]}\" of relation \"#{table[:name]}\" is a generated column", hint: hint)
          end
        when :drop_expression
          column = columns.find { |candidate| candidate[:name] == action[:column] }
          if column&.dig(:virtual)
            raise Error.new('0A000', 'ALTER TABLE / DROP EXPRESSION is not supported for virtual generated columns',
                            detail: virtual_column_detail(column, table))
          end
          if column&.dig(:generated)
            column.delete(:generated)
          end
        when :set_expression
          column = columns.find { |candidate| candidate[:name] == action[:column] }
          raise Error.new('42703', "column \"#{action[:column]}\" of relation \"#{table[:name]}\" does not exist") unless column
          unless column[:generated]
            raise Error.new('55000', "column \"#{column[:name]}\" of relation \"#{table[:name]}\" is not a generated column")
          end
          if column[:virtual] && table[:constraints].any? { |constraint| constraint[:kind] == :check }
            raise Error.new('0A000', 'ALTER TABLE / SET EXPRESSION is not supported for virtual generated columns in tables with check constraints',
                            detail: virtual_column_detail(column, table))
          end
          if !column[:virtual] && generated_column_referenced?(table, column[:name])
            raise Error.new('0A000', 'SET EXPRESSION on a column a foreign key references is not supported yet')
          end
          updated = column.merge(generated: action[:expr])
          definition = { name: table[:name], columns: columns.map { |candidate| candidate.equal?(column) ? updated : candidate }, constraints: [] }
          validate_generation(definition, updated)
          column[:generated] = action[:expr]
        when :set_type
          column = columns.find { |candidate| candidate[:name] == action[:column] }
          if column&.dig(:generated)
            if action[:using]
              raise Error.new('42611', 'cannot specify USING when altering type of generated column',
                              detail: "Column \"#{column[:name]}\" is a generated column.")
            end
            type = Types.normalize(action[:type])
            check_virtual_column_type(column[:name], type) if column[:virtual]
            definition = { name: table[:name], columns: columns, constraints: [] }
            expression = compile_bound(column[:generated], table_columns(definition), column[:generated_deps] || [])
            unless generation_assignable?(expression, type)
              raise Error.new('42804', "generation expression for column \"#{column[:name]}\" cannot be cast automatically to type #{action[:type]}")
            end
            column[:type] = type
            column[:type_mod] = action[:type_mod]
          end
          user = columns.find { |candidate| candidate[:generated] && generation_references(candidate).include?(action[:column]) }
          if user
            raise Error.new('0A000', 'cannot alter type of a column used by a generated column',
                            detail: "Column \"#{action[:column]}\" is used by generated column \"#{user[:name]}\".")
          end
        when :drop_column
          users = columns.select { |candidate| candidate[:generated] && candidate[:name] != action[:column] && generation_references(candidate).include?(action[:column]) }
          if !users.empty? && !action[:cascade]
            raise Error.new('2BP01', "cannot drop column #{action[:column]} of table #{table[:name]} because other objects depend on it")
          end
          columns.reject! { |candidate| candidate[:name] == action[:column] }
          users.each do |user|
            actions << { kind: :drop_column, column: user[:name], if_exists: true, cascade: true }
            columns.reject! { |candidate| candidate[:name] == user[:name] }
          end
        end
      end
      return stmt if actions.length == (stmt[:actions] || []).length
      stmt.merge(actions: actions)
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
