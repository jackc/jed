# frozen_string_literal: true

module JedNative
  # What a refused DROP reports (error-fields.md §9.11): every object it would have to remove with the
  # dropped one, a line each. A dependent's own dependents follow it at once, and the dependents of
  # one object are in the byte order of their descriptions.
  module DependentObjects
    MAX_LINES = 100
    CASCADE_HINT = 'Use DROP ... CASCADE to drop the dependent objects too.'
    CASCADING_DROPS = %i[drop_table drop_view drop_matview alter_table].freeze
    RESTRICTED_DROPS = (CASCADING_DROPS + %i[drop_index drop_type drop_domain drop_sequence]).freeze

    # An object with what its own dependents are read from; a leaf has none.
    Dependent = Struct.new(:text, :kind, :name, :column)

    # Rows and column definitions are not copied: an ALTER TABLE changes its own copy of the table.
    def dispatch(statement)
      return super unless RESTRICTED_DROPS.include?(statement[:kind])
      before = [@tables, @views, @sequences].map(&:dup)
      begin
        super
      rescue Error => error
        if error.sqlstate == '2BP01' && !error.detail && [nil, CASCADE_HINT].include?(error.hint)
          current = [@tables, @views, @sequences]
          @tables, @views, @sequences = before
          error.detail = dependents_detail(statement)
          error.hint ||= CASCADE_HINT if CASCADING_DROPS.include?(statement[:kind])
          @tables, @views, @sequences = current
        end
        raise
      end
    end

    private

    def dependents_detail(statement)
      names = statement[:names] || [statement[:name]]
      case statement[:kind]
      when :drop_table
        names = names.select { |name| @tables.key?(name) }
        dependent_lines(names.reverse.map { |name| Dependent.new("table #{described(name)}", :table, name) }, except: names)
      when :drop_view, :drop_matview
        dependent_lines(names.select { |name| @views.key?(name) }.reverse.map { |name| view_object(name) })
      when :drop_type, :drop_domain then first_dependent_lines(names.map { |name| Dependent.new("type #{described(name)}", :type, name) }, except: names)
      when :drop_sequence
        first_dependent_lines(names.select { |name| @sequences.key?(name) }.map { |name| Dependent.new("sequence #{described(name)}", :sequence, name) })
      when :drop_index
        first_dependent_lines(names.filter_map { |name| index_object(name) })
      else first_dependent_lines(altered_objects(@tables[statement[:name]], statement[:actions] || []))
      end
    end

    def altered_objects(table, actions)
      actions.reject { |action| action[:cascade] }.flat_map do |action|
        case action[:kind]
        when :drop_column then table[:columns].any? { |column| column[:name] == action[:column] } ? [column_object(table, action[:column])] : []
        when :drop_identity
          ordinal = table[:columns].index { |column| column[:name] == action[:column] }
          sequences_owned_by(table, ordinal).map { |name| Dependent.new("sequence #{described(name)}", :owned_sequence, name) }
        when :drop_primary_key, :drop_constraint
          key = table[:constraints].find { |constraint| action[:kind] == :drop_primary_key ? constraint[:kind] == :primary_key : constraint[:name] == action[:name] }
          next [] unless key && %i[primary_key unique].include?(key[:kind])
          name = key[:kind] == :primary_key ? "#{identifier_prefix(table_fields(table)[:table_name], 58)}_pkey" : key[:name]
          [Dependent.new("index #{described(name)}", :index, table[:name], key[:columns].sort)]
        else []
        end
      end
    end

    # A unique key by its table and the columns that a foreign key may reference.
    def index_object(name)
      table, index = @tables.each_value.lazy.flat_map { |owner| owner[:indexes].map { |entry| [owner, entry] } }.find { |_, entry| entry[:name] == name }
      columns = index && unique_index_columns(index)
      Dependent.new("index #{described(name)}", :index, table[:name], columns) if columns
    end

    # The walk stops at the statement's first refused object.
    def first_dependent_lines(objects, except: [])
      objects.each do |object|
        text = dependent_lines([object], except: except)
        return text if text
      end
      nil
    end

    def dependent_lines(objects, except: [])
      seen = objects.to_h { |object| [object.text, true] }
      lines = []
      walk = lambda do |object|
        dependents_of(object, except).sort_by { |dependent, _| dependent.text.b }.each do |dependent, through|
          next if seen[dependent.text]
          seen[dependent.text] = true
          lines << "#{dependent.text} depends on #{through}"
          walk.call(dependent)
        end
      end
      objects.each(&walk)
      return if lines.empty?
      rest = lines.length - MAX_LINES
      lines = lines.first(MAX_LINES) << "and #{rest} other object#{'s' unless rest == 1} (see server log for list)" if rest.positive?
      lines.join("\n")
    end

    def described(name) = DefinitionText.quote(local_domain_name(name))
    def view_object(name) = Dependent.new("#{matview?(name) ? 'materialized view' : 'view'} #{described(name)}", :view, name)
    def column_object(table, name) = Dependent.new("column #{name} of #{relation_description(table)}", :column, table[:name], name)
    def relation_description(table) = "#{matview?(table[:name]) ? 'materialized view' : 'table'} #{described(table[:name])}"
    def constraint_object(constraint, table) = Dependent.new("constraint #{constraint[:name]} on table #{described(table[:name])}")
    def default_object(column, relation) = Dependent.new("default value for column #{column} of #{relation}")

    # Each dependent of +object+ with the description of the object it was reached through.
    def dependents_of(object, except)
      case object.kind
      when :view then through(object, views_reading { |view| view_dependencies(view).key?(object.name) })
      when :table then table_dependents(object, @tables[object.name], except)
      when :column then column_dependents(object, @tables[object.name])
      when :type then through(object, type_dependents(object.name, except))
      when :sequence, :owned_sequence then through(object, sequence_dependents(object.name, object.kind == :sequence))
      when :index then through(object, key_dependents(object.name, object.column))
      else []
      end
    end

    def through(object, dependents) = dependents.map { |dependent| [dependent, object.text] }
    def views_reading(&block) = @views.select { |_, view| block.call(view) }.keys.map { |name| view_object(name) }

    def incoming_references(table)
      @tables.values.flat_map do |child|
        child[:constraints].filter_map { |constraint| [child, constraint] if constraint[:kind] == :foreign_key && constraint[:table] == table[:name] }
      end
    end

    def sequences_owned_by(table, ordinal = nil)
      @sequences.select { |_, sequence| (owner = sequence[:owned_by]) && owner.first == table[:name] && (ordinal.nil? || owner.last == ordinal) }.keys
    end

    def owned_sequence_views(table, ordinal = nil)
      sequences_owned_by(table, ordinal).flat_map do |name|
        views_reading { |view| view_names_sequence?(view, name) }.map { |view| [view, "sequence #{described(name)}"] }
      end
    end

    def view_names_sequence?(view, name) = view_object_names(view, :sequence_dependencies).include?(name)

    def view_object_names(view, key)
      view[key] || view_catalog_dependencies(view[:query], view_schema(view))[key == :sequence_dependencies ? 0 : 1]
    end

    def table_dependents(object, table, except)
      keys = incoming_references(table).reject { |child, _| child[:name] == table[:name] || except.include?(child[:name]) }
      through(object, views_reading { |view| view_dependencies(view).key?(table[:name]) } + keys.map { |child, constraint| constraint_object(constraint, child) }) +
        owned_sequence_views(table)
    end

    def column_dependents(object, table)
      name = object.column
      generated = table[:columns].select { |column| column[:generated] && column[:name] != name && generation_references(column).include?(name) }
      found = generated.map { |column| column_object(table, column[:name]) }
      found.concat(views_reading { |view| (view_dependencies(view)[table[:name]] || []).include?(name) })
      incoming_references(table).each do |child, constraint|
        next if child[:name] == table[:name] && constraint[:columns].include?(name)
        found << constraint_object(constraint, child) if foreign_key_targets(table, constraint).include?(name)
      end
      table[:constraints].each do |constraint|
        next unless constraint[:kind] == :exclude && !schema_uses_column?(constraint[:elements], name)
        found << constraint_object(constraint, table) if schema_uses_column?(constraint[:where], name)
      end
      through(object, found) + owned_sequence_views(table, table[:columns].index { |column| column[:name] == name })
    end

    def key_dependents(table_name, columns)
      table = @tables[table_name]
      incoming_references(table).select { |_, constraint| foreign_key_targets(table, constraint) == columns }.map { |child, constraint| constraint_object(constraint, child) }
    end

    def sequence_dependents(name, with_owner)
      owner, ordinal = @sequences[name][:owned_by]
      owner = @tables[owner]
      own = default_object(owner[:columns][ordinal][:name], relation_description(owner)) if owner
      found = @tables.values.flat_map do |table|
        table[:columns].filter_map { |column| default_object(column[:name], relation_description(table)) if default_names_sequence?(column[:default], name) }
      end
      found << own if own
      found.reject! { |dependent| dependent.text == own.text } if own && !with_owner
      @views.each do |view_name, view|
        (view[:defaults] || {}).each { |column, node| found << default_object(column, "view #{described(view_name)}") if default_names_sequence?(node, name) }
      end
      found + views_reading { |view| view_names_sequence?(view, name) }
    end

    # The columns and composite fields of a type, the domains over it, the stored expressions that name
    # it, and the views that read it. What reads a listed column goes with that column.
    def type_dependents(name, except)
      found = @tables.values.flat_map { |table| table_type_dependents(table, name) }
      @types.each do |type, fields|
        fields.each { |field| found << Dependent.new("column #{field[:name]} of composite type #{described(type)}") if declared_type(field) == name }
      end
      (@domains || {}).each do |domain_name, domain|
        next if domain_name == name || except.include?(domain_name)
        over = declared_type(type: domain[:base]) == name || cast_type_named(domain[:default], [name])
        found << Dependent.new("type #{described(domain_name)}", :type, domain_name) if over
        domain[:checks].each { |check| found << Dependent.new("constraint #{check[:name]}") if cast_type_named(check[:expr], [name]) }
      end
      found + views_reading { |view| view_object_names(view, :type_dependencies).include?(name) }
    end

    # A column declared with a domain is of that domain only, not of its base type.
    def declared_type(column) = (column[:domain] || Types.normalize(column[:type])).to_s.delete_suffix('[]')

    def table_type_dependents(table, name)
      listed = matview?(table[:name]) ? [] : table[:columns].select { |column| declared_type(column) == name }
      reads_listed = ->(node) { listed.any? { |column| schema_uses_column?(node, column[:name]) } }
      named = ->(node) { cast_type_named(node, [name]) }
      found = listed.map { |column| column_object(table, column[:name]) }
      (table[:columns] - listed).each do |column|
        found << default_object(column[:name], relation_description(table)) if named.call(column[:default])
        found << column_object(table, column[:name]) if named.call(column[:generated])
      end
      table[:constraints].each do |constraint|
        next unless constraint[:kind] == :check && named.call(constraint[:expr]) && !reads_listed.call(constraint[:expr])
        found << constraint_object(constraint, table)
      end
      table[:indexes].each do |index|
        parts = [index[:elements], index[:where]]
        found << Dependent.new("index #{described(index[:name])}") if named.call(parts) && !reads_listed.call(parts)
      end
      found
    end
  end
  Engine.prepend(DependentObjects)
end
