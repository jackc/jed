# frozen_string_literal: true

module JedNative
  # Stored generated columns (generated-columns.md). A generated column keeps
  # its generation expression in column[:generated] and has no default. It is
  # computed after the base row is built and before NOT NULL and CHECK, and an
  # UPDATE recomputes it exactly when a column it references is a SET target.
  module GeneratedColumns
    SET_RETURNING = %w[generate_series unnest regexp_matches regexp_split_to_table json_array_elements
                       jsonb_array_elements json_array_elements_text jsonb_array_elements_text json_each
                       jsonb_each json_each_text jsonb_each_text json_object_keys jsonb_object_keys
                       jsonb_path_query json_populate_recordset jsonb_populate_recordset].freeze
    FIXED_ZONE = /\A(?:utc|gmt|z|[+-]\d{1,2}(?::?\d{2})?)\z/i
    FK_UPDATE_WRITES = %i[cascade set_null set_default].freeze
    FK_DELETE_WRITES = %i[set_null set_default].freeze

    def create_table(stmt)
      if !stmt[:query] && stmt[:columns]&.any? { |column| column[:generated] }
        columns = stmt[:columns].map { |column| column.merge(type: Types.normalize(column[:type])) }
        definition = { name: stmt[:name], columns: columns, constraints: [] }
        columns.each { |column| validate_generation(definition, column) if column[:generated] }
        validate_generated_foreign_keys(columns, stmt[:constraints] || [], columns.filter_map { |column| column[:references]&.merge(columns: [column[:name]]) })
      end
      super
    end

    def alter_table(stmt)
      original = stmt[:action] ? nil : @tables[stmt[:name]]
      stmt = validate_generated_alter(original, stmt) if original
      super(stmt)
    end

    # An INSERT may target a generated column only with DEFAULT in every VALUES
    # row (§3.1), checked before any source row is read.
    def validate_generated_insert(t, stmt, indices)
      return if stmt[:default_values]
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
      return [] if ordinals.empty?
      scope = table_columns(t)
      ordinals.map { |ordinal| [ordinal, compile(t[:columns][ordinal][:generated], scope)] }
    end

    def compute_generated(t, row, plan)
      plan.each do |ordinal, expression|
        row[ordinal] = assign(evaluate(expression, row), t[:columns][ordinal].merge(nullable: true), expression)
      end
      row
    end

    def generation_references(column)
      generation_column_names(column[:generated])
    end

    private

    def generated_write_error(column)
      Error.new('428C9', "cannot insert a non-DEFAULT value into column \"#{column[:name]}\"")
    end

    def resolve_assignments(t, assignments, scope)
      generated = t[:columns].each_index.select { |index| t[:columns][index][:generated] }
      return super if generated.empty?
      kept, targets = [], []
      assignments.each do |assignment|
        names = assignment[:columns] || [assignment[:column]]
        hits = names.filter_map { |name| t[:columns].find { |column| column[:name] == name && column[:generated] } }
        unless hits.empty?
          unless assignment[:expr]&.dig(:kind) == :default && names.length == 1
            raise Error.new('428C9', "column \"#{hits.first[:name]}\" can only be updated to DEFAULT")
          end
          next
        end
        kept << assignment
        targets.concat(names)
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
      generation_unsupported(expression)
      unless generation_assignable?(expression, column[:type])
        raise Error.new('42804', "column \"#{column[:name]}\" is of type #{column[:type]} but default expression is of type #{expression.type}")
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
          raise Error.new('42803', 'aggregate functions are not allowed in column generation expressions') if Functions.aggregate?(name)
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
        raise Error.new('42703', "column \"#{name}\" does not exist") unless column
        if column[:generated]
          raise Error.new('42P17', "cannot use generated column \"#{name}\" in column generation expression")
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
          raise Error.new('0A000', 'host functions in generation expressions are not supported') if item.kind == :host_call
          if item.kind == :call && item.value == 'timezone'
            zone = item.args.first
            fixed = zone && zone.kind == :literal && zone.value.is_a?(String) && zone.value.strip.match?(FIXED_ZONE)
            raise Error.new('0A000', 'timezone-dependent generation expressions are not supported') unless fixed
          end
          pending << item.args if item.args
        end
      end
    end

    def generation_assignable?(expression, target)
      source = expression.type
      return true if source == target || %w[null unknown].include?(source)
      return true if expression.kind == :literal && expression.extra.is_a?(Hash) && expression.extra[:untyped]
      numeric = %w[i16 i32 i64 decimal f32 f64]
      return true if numeric.include?(source) && numeric.include?(target)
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
      added = []
      actions = []
      (stmt[:actions] || []).each do |action|
        actions << action
        case action[:kind]
        when :add_column
          column = action[:column]
          if column[:generated]
            column = column.merge(type: Types.normalize(column[:type]))
            definition = { name: table[:name], columns: columns + [column], constraints: [] }
            available = columns.map { |existing| existing[:name] } - added
            validate_generation(definition, column, available: available)
            validate_generated_foreign_keys(columns + [column], [], column[:references] ? [column[:references].merge(columns: [column[:name]])] : [])
          end
          columns << column
          added << column[:name]
        when :add_constraint
          constraint = action[:constraint]
          validate_generated_foreign_keys(columns, [constraint], []) if constraint && constraint[:kind] == :foreign_key
        when :set_default, :drop_default
          column = columns.find { |candidate| candidate[:name] == action[:column] }
          if column&.dig(:generated)
            raise Error.new('42601', "column \"#{column[:name]}\" of relation \"#{table[:name]}\" is a generated column")
          end
        when :set_expression
          raise Error.new('0A000', 'ALTER COLUMN ... SET EXPRESSION is not supported')
        when :set_type
          column = columns.find { |candidate| candidate[:name] == action[:column] }
          if column&.dig(:generated)
            raise Error.new('42611', 'cannot specify USING when altering type of generated column') if action[:using]
            raise Error.new('0A000', 'altering the type of a generated column is not supported')
          end
          user = columns.find { |candidate| candidate[:generated] && generation_references(candidate).include?(action[:column]) }
          raise Error.new('0A000', 'cannot alter type of a column used by a generated column') if user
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
  end
  Engine.prepend(GeneratedColumns)
end
