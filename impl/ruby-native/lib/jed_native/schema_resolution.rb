# frozen_string_literal: true

module JedNative
  module SchemaResolution
    # Written like a call, but no function: an index key of one is named `expr` (indexes.md §1).
    INDEX_SYNTAX = %w[coalesce greatest least nullif extract].freeze

    def dispatch(statement)
      if statement[:kind] == :create_type
        fields = statement[:fields].map { |field| field[:name] }
        raise Error.new('42701', 'duplicate composite field') unless fields.uniq.length == fields.length
      elsif statement[:kind] == :drop_type && statement[:cascade]
        names = statement[:names] || [statement[:name]]
        stored = @tables.values.any? { |table| table[:columns].any? { |column| names.include?(column[:type].delete_suffix('[]')) } }
        stored ||= @types.any? { |name, fields| !names.include?(name) && fields.any? { |field| names.include?(field[:type].delete_suffix('[]')) } }
        raise Error.new('0A000', 'DROP TYPE CASCADE cannot rewrite stored columns') if stored
      end
      super
    end
    def relation_exists?(name)
      return true if super
      database, local = domain_from_key(name), local_domain_name(name)
      @tables.values.any? do |table|
        table[:database] == database && table[:constraints].any? { |constraint| %i[unique exclude].include?(constraint[:kind]) && constraint[:name] == local }
      end
    end

    # Whether the database of a table has a relation of this name. Temporary relations share the names of the main one.
    def relation_taken?(table, name) = relation_exists?(table[:database] ? domain_key(table[:database], name) : name)

    # PostgreSQL's makeObjectName: shorten the longer part first and retain the
    # complete suffix; clipping to a UTF-8 boundary happens after byte budgeting.
    def object_name(table, part, label)
      part = nil if part == ''
      left, right = table.bytesize, part&.bytesize || 0
      budget = 63 - label.bytesize - (part ? 2 : 1)
      while left + right > budget
        left > right ? left -= 1 : right -= 1
      end
      [identifier_prefix(table, left), part && identifier_prefix(part, right), label].compact.join('_')
    end

    def object_name_part(names)
      result = []
      names.each do |name|
        result << name
        break if result.join('_').bytesize >= 64
      end
      result.join('_')
    end

    # Gives the constraints without a name one. The block sees each constraint before its name is settled.
    def name_constraints(table, &block)
      # Constraint names belong to one database, while attached tables share
      # the executor catalog under internal qualified keys.
      previous_tables, previous_views, previous_sequences = @tables, @views, @sequences
      domain = table[:database] || domain_from_key(table[:name])
      @tables = @tables.filter_map do |key, stored|
        next unless (stored[:database] || domain_from_key(key)) == domain
        next [key, stored] unless domain
        local = local_domain_name(key)
        [local, stored.merge(name: local, database: nil, indexes: stored[:indexes].map { |index| index.merge(name: local_domain_name(index[:name])) })]
      end.to_h
      @views, @sequences = {}, {} if domain
      name_local_constraints(table.merge(name: local_domain_name(table[:name])), &block)
    ensure
      @tables, @views, @sequences = previous_tables, previous_views, previous_sequences
    end

    # The kinds a new table's constraints are named in the order of (constraints.md §4.2, §5.3, §6.2).
    NAMING_ORDER = %i[primary_key check unique foreign_key exclude].freeze

    def name_local_constraints(table)
      creating = !@tables.key?(table[:name])
      kept = (@tables[table[:name]]&.dig(:constraints) || []).filter_map { |constraint| constraint[:name] }
      own = creating ? [] : relation_names(@tables[table[:name]])
      used = @tables.values.reject { |other| other[:name] == table[:name] || !!other[:temporary] != !!table[:temporary] }.flat_map { |other| other[:constraints].filter_map { |constraint| constraint[:name] } }
      named = []
      # An index that an ALTER TABLE has dropped leaves its name to the constraints after it.
      relations = [table[:name], *(table[:indexes].map { |index| local_domain_name(index[:name]) } - table[:constraints].map { |constraint| constraint[:name] })]
      taken = ->(name) { relations.include?(name) || relation_exists?(name) && !own.include?(name) }
      ordered = table[:constraints].each_with_index.sort_by do |constraint, index|
        [constraint[:name] && kept.include?(constraint[:name]) ? 0 : 1, creating ? NAMING_ORDER.index(constraint[:kind]) : 0, index]
      end
      ordered.each do |constraint, _|
        yield constraint if block_given?
        kind = constraint[:kind]
        name = constraint[:name]
        next if name && kind == :primary_key
        # The index of a unique or an exclusion constraint has its name.
        relation = %i[unique exclude].include?(kind)
        if name
          raise Error.new('42P07', 'constraint index relation already exists') if relation && taken.call(name)
          raise Error.new('42710', 'duplicate constraint name') if named.include?(name)
        else
          label = { primary_key: 'pkey', unique: 'key', check: 'check', foreign_key: 'fkey', exclude: 'excl' }.fetch(kind)
          # A repeated column names an exclusion's index twice, and a check's one column once.
          columns = constraint[:columns] || constraint[:elements]&.flat_map { |element| schema_column_names(element[:expr]) } || schema_column_names(constraint[:expr])
          columns = [] if kind == :primary_key || kind == :check && columns.length != 1
          part = object_name_part(columns)
          name = object_name(table[:name], part, label)
          suffix = 0
          while kind != :primary_key && (used.include?(name) || relation && taken.call(name))
            suffix += 1
            name = object_name(table[:name], part, "#{label}#{suffix}")
          end
          constraint[:name] = name
        end
        next if kind == :primary_key
        named << name
        used << name
        relations << name if relation
      end
    end

    # The names of a table's indexes, those of its keys and exclusions among them.
    def relation_names(table)
      keys = table[:constraints].select { |constraint| %i[unique exclude].include?(constraint[:kind]) }
      (table[:indexes] + keys).filter_map { |relation| local_domain_name(relation[:name]) }.uniq
    end

    def create_table(statement)
      resolve_new_columns(statement[:columns] || []) unless relation_exists?(statement[:name])
      super
    end

    # A second column of one name, or a second key, is refused before its type is read.
    def resolve_new_columns(columns)
      names, keyed = {}, false
      columns.each do |column|
        raise Error.new('42701', 'duplicate column') if names.key?(column[:name])
        raise Error.new('42P16', 'multiple primary keys') if keyed && column[:primary_key]
        names[column[:name]] = true
        keyed ||= column[:primary_key]
        validate_column_type(column.merge(type: Types.normalize(column[:type]))) unless Sequences::SERIAL_TYPES.key?(column[:type])
        validate_column_default(column)
        read_column_default(column)
      end
    end

    # A DEFAULT is read with its column, before the next column's is resolved.
    def read_column_default(column)
      return unless column[:default] && column[:default][:kind] != :opaque_definition && !Sequences::SERIAL_TYPES.key?(column[:type])
      record_default(column.merge(type: Types.normalize(column[:type])), column[:default])
    end

    def validate_column_default(column)
      node = column[:default]
      return unless node && node[:kind] != :opaque_definition
      schema_expression_structure(node, :default)
      raise Error.new('0A000', 'column reference in DEFAULT') unless schema_column_names(node).empty?
      expression = compile(node, [])
      target = Types.normalize(Sequences::SERIAL_TYPES[column[:type]] || column[:type])
      begin
        validate_composite_assignment(expression, target) if @types.key?(target)
      rescue Error => error
        raise place_value_error(error, node)
      end
      return if context_assignable?(expression, target) || %w[unknown null].include?(expression.type)
      # A constant of a scalar column is checked as it is stored, where no text is at hand.
      position = expression_location(node, []) if expression_default_type?(domain_erase(target)&.first || target)
      raise Error.new('42804', 'DEFAULT has incompatible type', hint: ErrorDetails::ASSIGNMENT_HINT, position: position, placed: true)
    end

    # In the order of PostgreSQL's ComputeIndexAttrs: the operator over the type exists, it is its own
    # commutator, and the operator class lists it.
    def check_host_exclusion_operator(symbol, type, opclass)
      operator = host_registry.operators_for(symbol).find { |entry| entry.left == type && entry.right == type }
      raise Error.new('42883', "operator does not exist: #{type} #{symbol} #{type}") unless operator || symbol == '=' && host_type(type).comparable?
      if symbol != '=' && operator.commutator != symbol
        raise Error.new('42809', "operator #{symbol}(#{type},#{type}) is not commutative",
                        detail: 'Only commutative operators can be used in exclusion constraints.')
      end
      return if opclass.operators.include?([symbol, type])
      raise Error.new('42809', "operator #{symbol}(#{type},#{type}) is not a member of operator family \"#{opclass.name}\"",
                      detail: 'The exclusion operator must be related to the index operator class for the constraint.')
    end

    def validate_definition(table)
      primary = table[:constraints].find { |constraint| constraint[:kind] == :primary_key }
      groups = @tables.key?(table[:name]) ? {} : table[:constraints].select { |constraint| constraint[:kind] == :unique }.group_by { |constraint| constraint[:columns] }
      groups.each do |columns, constraints|
        survivor = constraints.first unless primary && primary[:columns] == columns
        survivor[:name] ||= constraints.filter_map { |constraint| constraint[:name] }.first if survivor
        table[:constraints] -= constraints.reject { |constraint| constraint.equal?(survivor) }
      end
      super
    end

    # The access method of an exclusion, then each element's column, operator class and operator, then its predicate.
    def resolve_exclusion(table, constraint)
      method = constraint[:method] || 'btree'
      raise Error.new('0A000', 'GIN cannot enforce exclusion constraints') if method == 'gin'
      raise Error.new('42704', 'unknown exclusion access method') unless %w[btree gist].include?(method)
      names = []
      constraint[:elements].each do |element|
        node = element[:expr]
        raise Error.new('42703', "column \"#{node[:name]}\" does not exist", placed: true) unless table[:columns].any? { |column| column[:name] == node[:name] }
        raise Error.new('42701', 'duplicate exclusion column') if method == 'gist' && names.include?(node[:name])
        names << node[:name]
        require_opclasses(table, method, [element])
        type = compile(node, table_columns(table)).type
        method == 'btree' ? resolve_ordered_exclusion(element, type) : resolve_gist_exclusion(element, type)
      end
      validate_index_predicate(constraint[:where], table_columns(table)) if constraint[:where]
    end

    def resolve_ordered_exclusion(element, type)
      key_type_gate(type)
      raise Error.new('42809', 'btree exclusions require equality') unless element[:op] == '='
    end

    def resolve_gist_exclusion(element, type)
      if host_gist_opclass_of(type)
        auxiliary_type_gate('gist', type)
        opclass = host_registry.gist_class(type, element[:opclass])
        raise Error.new('42704', 'unknown GiST operator class') unless opclass
        check_host_exclusion_operator(element[:op], type, opclass)
        element[:host_type] = type
        return
      end
      raise Error.new('0A000', "exclusion constraint operator #{element[:op]} is not supported yet") unless %w[&& =].include?(element[:op])
      # A range overlaps another, and a scalar equals one.
      unless Types::RANGES.key?(type) == (element[:op] == '&&')
        raise Error.new('42704', "data type #{type} has no default operator class for access method gist that accepts operator #{element[:op]}")
      end
      auxiliary_type_gate('gist', type)
    end

    def create_index(statement)
      table = table(statement[:table])
      if (statement[:method] || 'btree') == 'btree'
        scope = table_columns(table)
        (statement[:elements] || []).each do |element|
          validate_index_expression(element[:expr], scope)
          key = compile_index_key(element[:expr], scope)
          index_key_gate(element[:expr], key.type)
          index_key_collation(key)
        end
        if statement[:where]
          validate_index_predicate(statement[:where], scope)
        end
      end
      unless statement[:name]
        parts = []
        (statement[:elements] || []).each do |element|
          node = element[:expr]
          base = node[:kind] == :column || node[:kind] == :call && !INDEX_SYNTAX.include?(node[:name]) ? node[:name] : 'expr'
          part, count = base, 0
          while parts.include?(part)
            count += 1
            part = identifier_prefix(base, 63 - count.to_s.bytesize) + count.to_s
          end
          parts << part
        end
        part = object_name_part(parts)
        name, count = object_name(table[:name], part, 'idx'), 0
        while relation_exists?(name)
          count += 1
          name = object_name(table[:name], part, "idx#{count}")
        end
        statement = statement.merge(name: name)
      end
      super(statement)
    end

    def reindex_targets(statement)
      if statement[:object] == :database && statement[:name] && @attachments.key?(statement[:name])
        return @tables.values.select { |table| table[:database] == statement[:name] }.sort_by { |table| table[:name].b }.map { |table| [table, catalog_indexes(table)] }
      end
      super
    end

    def alter_table(statement)
      table = @tables[statement[:name]]
      raise Error.new('42809', 'relation is not a table') if !table && !@views.key?(statement[:name]) && relation_exists?(statement[:name])
      super
    end

    # An index that a column's new type reaches passes the gate of CREATE INDEX again (alter.md §3.3).
    def validate_retyped_indexes(original, table)
      scope = table_columns(table)
      table[:constraints].each do |constraint|
        next unless constraint[:method] == 'gist'
        constraint[:elements].each { |element| auxiliary_type_gate('gist', compile(element[:expr], scope).type) }
      end
      table[:indexes].each do |index|
        (index[:elements] || []).each do |element|
          node = element[:expr]
          type = compile_index_key(node, scope).type
          if %w[gin gist].include?(index[:method])
            if node[:kind] != :column && type != compile_index_key(node, table_columns(original), index[:host_deps]).type
              raise Error.new('0A000', 'cannot change the result type of an index expression')
            end
            auxiliary_type_gate(index[:method], type)
          else
            index_key_gate(node, type)
          end
        end
      end
    end
  end
  Engine.prepend(SchemaResolution)
end
