# frozen_string_literal: true

module JedNative
  # Schema resolution happens before a table is published, even when it has no
  # rows. Runtime enforcement uses the resolved column names stored here.
  module Constraints
    def validate_definition(table)
      columns = table_columns(table)
      resolve_key_columns(columns, table[:constraints])
      table[:constraints].each do |constraint|
        next unless constraint[:kind] == :check
        schema_expression_structure(constraint[:expr], :check)
        compile_boolean_value(constraint[:expr], columns)
      end
      table[:constraints].each do |constraint|
        next unless constraint[:kind] == :foreign_key
        constraint_columns(constraint, columns)
        resolve_foreign_key(table, constraint)
      end
      name_constraints(table)
    end

    # The columns of a table's keys are looked up before its expressions are resolved.
    def resolve_key_columns(columns, constraints)
      constraints.each do |constraint|
        next unless %i[primary_key unique].include?(constraint[:kind])
        constraint_columns(constraint, columns).each { |column| key_type_gate(column[:type]) }
      end
    end

    def constraint_columns(constraint, columns)
      names = constraint[:columns]
      found = names.map { |name| columns.find { |column| column[:name] == name } || raise(Error.new('42703', "unknown column #{name}")) }
      raise Error.new('42701', 'column appears twice in constraint') unless names.uniq.length == names.length
      found
    end

    # json, jsonb and jsonpath have no key encoding (json.md §1, jsonpath.md §1): no primary key,
    # UNIQUE or btree index key over one, directly or as an array element or composite field.
    NON_KEYABLE_SCALARS = %w[json jsonb jsonpath].freeze

    def key_type_gate(type)
      raise Error.new('0A000', "type #{type} is not keyable") unless keyable_type?(type)
    end

    # An index expression's result has a key where a column of its type would. A record or a composite
    # value, NULL alone and an array of ranges have none.
    def index_key_gate(node, type)
      key_type_gate(type)
      return if node[:kind] == :column
      element = type.to_s.sub(/(\[\])+\z/, '')
      return unless %w[record unknown null].include?(element) || @types[element].is_a?(Array) ||
                    element != type && Types::RANGES.key?(element)
      raise Error.new('0A000', "an index on an expression of type #{type} is not supported")
    end

    def keyable_type?(type, depth = 0)
      return true unless type.is_a?(String) && depth < 64
      return false if NON_KEYABLE_SCALARS.include?(type)
      if type.end_with?('[]')
        element = type.delete_suffix('[]')
        return !@types[element] && keyable_type?(element, depth + 1)
      end
      fields = @types[type]
      return fields.all? { |field| keyable_type?(field[:type], depth + 1) } if fields.is_a?(Array)
      true
    end

    private

    # The table a foreign key refers to, and the columns of its key.
    def find_referenced_key(child, constraint)
      raise Error.new('0A000', 'foreign keys to attached databases are not supported') if constraint[:native_database]
      parent_name = constraint[:table] || constraint[:ref_table]
      parent = parent_name == child[:name] ? child : table(parent_name)
      raise Error.new('42809', "referenced relation \"#{parent_name}\" is not a table") if parent[:matview]
      raise Error.new('42P16', 'foreign key crosses persistence domains') unless !!child[:temporary] == !!parent[:temporary]
      names = constraint[:ref_columns]
      unless names
        names = parent[:constraints].find { |c| c[:kind] == :primary_key }&.dig(:columns)
        raise Error.new('42704', 'referenced table has no primary key') unless names
      end
      remote = names.map do |name|
        parent[:columns].find { |c| c[:name] == name } || raise(Error.new('42703', "unknown referenced column #{name}"))
      end
      raise Error.new('42701', 'referenced column appears twice') unless names.uniq.length == names.length
      raise Error.new('42830', 'foreign key column count differs') unless constraint[:columns].length == remote.length
      [parent, names, remote]
    end

    def resolve_foreign_key(child, constraint)
      parent, names, remote = find_referenced_key(child, constraint)
      local = constraint[:columns].map { |name| child[:columns].find { |c| c[:name] == name } }
      key = names.sort
      unique = parent[:constraints].any? { |c| %i[primary_key unique].include?(c[:kind]) && c[:columns].sort == key }
      unique ||= parent[:indexes].any? do |index|
        next false unless index[:unique] && !index[:where]
        index_names = index[:columns] || index[:elements]&.map { |e| e[:expr][:name] if e[:expr][:kind] == :column }
        index_names && index_names.none?(&:nil?) && index_names.sort == key
      end
      raise Error.new('42830', 'referenced columns have no unique constraint') unless unique
      validate_generated_foreign_keys(child[:columns], [constraint], [])
      validate_virtual_constraints(child[:columns], [constraint])
      unless local.zip(remote).all? { |column, referenced| foreign_key_comparable?(column[:type], referenced[:type]) }
        raise Error.new('42804', 'foreign key columns have incompatible types')
      end
      %i[on_delete on_update].each do |action|
        unless [nil, :no_action, :restrict, :cascade, :set_null, :set_default].include?(constraint[action])
          raise Error.new('42601', 'invalid referential action')
        end
      end
      constraint[:ref_columns] = names.dup
    end

    # Whether a column of one type may refer to a column of another (constraints.md §6.2).
    def foreign_key_comparable?(type, referenced)
      type == referenced || Types::INTEGER_BITS.key?(type) && (Types::INTEGER_BITS.key?(referenced) || referenced == 'decimal') ||
        %w[f32 f64].include?(type) && %w[f32 f64].include?(referenced)
    end

    def name_constraints(table)
      explicit = table[:constraints].filter_map { |c| c[:name] }
      raise Error.new('42710', 'duplicate constraint name') unless explicit.uniq.length == explicit.length
      local = []
      used = @tables.values.reject { |t| t[:name] == table[:name] }.flat_map { |t| t[:constraints].filter_map { |c| c[:name] } }
      table[:constraints].each do |constraint|
        if constraint[:name]
          raise Error.new('42710', 'duplicate constraint name') if local.include?(constraint[:name])
          local << constraint[:name]
          used << constraint[:name]
          next
        end
        suffix = { primary_key: 'pkey', unique: 'key', check: 'check', foreign_key: 'fkey', exclude: 'excl' }.fetch(constraint[:kind])
        names = constraint[:kind] == :primary_key ? [] : constraint[:columns]
        names ||= schema_column_names(constraint[:elements] || constraint[:expr]).take(1)
        base = ([table[:name]] + names + [suffix]).join('_')
        name, sequence = identifier_prefix(base, 63), 0
        while used.include?(name) || %i[unique exclude].include?(constraint[:kind]) && relation_exists?(name)
          sequence += 1
          ending = sequence.to_s
          name = identifier_prefix(base, 63 - ending.bytesize) + ending
        end
        constraint[:name] = name
        used << name
        local << name
      end
    end

    def identifier_prefix(value, bytes)
      result = value.byteslice(0, bytes)
      result = result.byteslice(0, result.bytesize - 1) until result.valid_encoding?
      result
    end

    def schema_column_names(node)
      case node
      when Array then node.flat_map { |child| schema_column_names(child) }.uniq
      when Hash
        node[:kind] == :column ? [node[:name]] : node.values.flat_map { |child| schema_column_names(child) }.uniq
      else []
      end
    end

    # A partial index or exclusion is boolean before it is immutable.
    def validate_index_predicate(node, columns) = validate_index_expression(node, columns) { compile_boolean_value(node, columns) }

    def validate_index_expression(node, columns, &resolve)
      schema_expression_structure(node, :index)
      expression, session_literal = with_storage_collations { tracking_session_reads(&(resolve || -> { compile(node, columns) })) }
      reject_index_dependency if session_literal
      validate_index_dependencies(expression)
    end

    def validate_index_dependencies(expression)
      visit_index_children(expression.args)
      visit_index_children(expression.extra)
      case expression.kind
      when :binary
        if %w[+ -].include?(expression.value) && expression.type == 'timestamptz' && expression.args.any? { |argument| argument.type == 'interval' }
          interval = expression.args.find { |argument| argument.type == 'interval' }
          reject_index_dependency unless interval.kind == :literal && (interval.value.nil? || interval.value.months.zero? && interval.value.days.zero?)
        end
      when :json_image
        reject_index_dependency if expression.args.any? { |argument| json_zoned_argument?(argument) }
      when :text_builder, :enum_function
        reject_index_dependency
      when :datetime_format
        reject_index_dependency if expression.args[0].type == 'timestamptz'
      when :jsonpath_function
        reject_index_dependency unless JsonPathFunctions.volatility(expression.value) == 'immutable'
      when :call
        name, types = expression.value, expression.args.map(&:type)
        entries = FunctionCatalog::VOLATILITY[name]
        if entries
          volatilities = entries.map { |entry| entry[1] }
          volatility = if volatilities.uniq.one? then volatilities.first
                       else volatilities[FunctionCatalog::SIGNATURES[name].index(Functions.resolve_signature(name, types))]
                       end
          epoch = name == 'date_part' && expression.args[0].kind == :literal && expression.args[0].value.to_s.downcase == 'epoch'
          # An explicit zone makes the instant independent of the session.
          zoned = name == 'make_timestamptz' && types.length == 7
          reject_index_dependency unless volatility == 'immutable' || epoch || zoned
        end
        if %w[to_json to_jsonb array_to_json row_to_json json_scalar json_build_array jsonb_build_array json_build_object jsonb_build_object].include?(name)
          reject_index_dependency if types.any? { |type| type_contains_timestamptz?(type) }
        end
        reject_index_dependency if name == 'date_trunc' && types[1] == 'timestamptz' && types.length == 2
        if %w[extract date_part].include?(name) && types[1] == 'timestamptz'
          field = expression.args[0]
          reject_index_dependency unless field.kind == :literal && field.value.to_s.downcase == 'epoch'
        end
      when :cast
        source = expression.args[0]
        reject_index_dependency unless site_bare_literal?(source) || cast_immutable?(source.type, expression.type)
      end
    end

    # Whether a cast of a value reads neither the session's zone nor the catalog. A literal written bare is
    # read when the statement resolves, and that reading is judged there.
    def cast_immutable?(source, target)
      return true if source == target
      return cast_immutable?(source.delete_suffix('[]'), target.delete_suffix('[]')) if source.end_with?('[]') && target.end_with?('[]')

      enums = [source, target].any? { |type| enum_type(type.sub(/(?:\[\])+\z/, '')) }
      return false if enums || source == 'timestamptz' && %w[date timestamp time].include?(target) || %w[date timestamp].include?(source) && target == 'timestamptz'
      return !type_contains_timestamptz?(source) if %w[text bpchar].include?(target)
      return !%w[date time timestamp timestamptz interval].include?(target) && !type_contains_timestamptz?(target) if %w[text bpchar].include?(source)

      true
    end

    def visit_index_children(value)
      case value
      when Expression then validate_index_dependencies(value)
      when Array then value.each { |child| visit_index_children(child) }
      when Hash then value.each_value { |child| visit_index_children(child) }
      end
    end

    def json_zoned_argument?(expression)
      type_contains_timestamptz?(expression.type) || expression.kind == :row && expression.args.any? { |child| json_zoned_argument?(child) }
    end

    def type_contains_timestamptz?(type, seen = {})
      return true if type == 'timestamptz' || type == 'tstzrange'
      return type_contains_timestamptz?(type[0...-2], seen) if type.end_with?('[]')
      return false if seen[type]
      seen[type] = true
      (@types[type] || []).any? { |field| type_contains_timestamptz?(field[:type], seen) }
    end

    def reject_index_dependency
      raise Error.new('42P17', 'index expression depends on session, clock, entropy, or state')
    end

    def schema_expression_structure(node, context)
      case node
      when Array then node.each { |child| schema_expression_structure(child, context) }
      when Hash
        case node[:kind]
        when :subquery, :exists, :array_query, :select, :values, :set_operation then raise Error.new('0A000', "subquery in #{context}")
        when :param then raise Error.new('42P02', 'parameter in schema expression')
        when :call
          raise Error.new('42P20', "window function in #{context}") if node[:over]
          raise Error.new('42803', "aggregate in #{context}") if aggregate_or_grouping?(node)
        end
        node.each_value { |child| schema_expression_structure(child, context) }
      end
    end
  end
  Engine.prepend(Constraints)
end
