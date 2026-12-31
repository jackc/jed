# frozen_string_literal: true

module JedNative
  module Sequences
    SERIAL_TYPES = { 'serial' => 'i32', 'serial4' => 'i32', 'bigserial' => 'i64',
                     'serial8' => 'i64', 'smallserial' => 'i16', 'serial2' => 'i16' }.freeze

    def snapshot = super + [(@sequence_session || {}).dup, @sequence_last, @stored_definitions]

    def restore(state)
      super(state.take(4))
      @sequence_session, @sequence_last = state[4]&.dup || {}, state[5]
      @stored_definitions = state[6]
    end

    def dispatch(stmt)
      if @read_only && !temporary_statement?(stmt) && !%i[select values set_operation setop with commit rollback rollback_to savepoint release].include?(stmt[:kind])
        raise StatementTags.read_only_error(@underway.running_statement || stmt)
      end
      case stmt[:kind]
      when :alter_sequence then alter_sequence(stmt)
      when :drop_sequence then drop_sequence(stmt)
      else
        result = super
        @read_only = !!stmt[:read_only] if stmt[:kind] == :begin
        @read_only = false if %i[commit rollback].include?(stmt[:kind])
        result
      end
    end

    def create_sequence(stmt)
      if relation_exists?(stmt[:name])
        return Result.new if stmt[:if_not_exists]
        raise Error.new('42P07', 'relation already exists')
      end
      @sequences[stmt[:name]] = sequence_definition(stmt[:options] || {})
      sequence_changed(stmt[:name])
      Result.new
    end

    # An owned sequence belongs to its table's database.
    def sequence_changed(name, schema: true)
      sequence = @sequences.fetch(name)
      owner = @tables[sequence[:owned_by].first] if sequence[:owned_by]
      catalog_changed(sequence[:temporary] ? sequence : owner, schema: schema)
    end

    def sequence_definition(options, old = nil)
      type = Types.normalize(options[:type] || 'i64')
      bits = Types::INTEGER_BITS[type]
      raise Error.new('22023', 'sequence type must be an integer') unless bits
      increment = options.fetch(:increment, old ? old[:increment] : 1)
      raise Error.new('22023', 'zero sequence increment') if increment.zero?
      type_min, type_max = -(1 << (bits - 1)), (1 << (bits - 1)) - 1
      minimum = options.fetch(:minvalue, old && old[:min_value]) || (increment.positive? ? 1 : type_min)
      maximum = options.fetch(:maxvalue, old && old[:max_value]) || (increment.positive? ? type_max : -1)
      start = options.fetch(:start, old && old[:start]) || (increment.positive? ? minimum : maximum)
      cache = options.fetch(:cache, old ? old[:cache] : 1)
      unless minimum >= type_min && maximum <= type_max && minimum < maximum && start.between?(minimum, maximum) && cache.positive?
        raise Error.new('22023', 'invalid sequence bounds or start/cache')
      end
      definition = { min_value: minimum, max_value: maximum, increment: increment, start: start,
                     cache: cache, cycle: options.fetch(:cycle, old ? old[:cycle] : false),
                     value: old ? old[:value] : start, called: old ? old[:called] : false,
                     owned_by: old && old[:owned_by] }
      if options.key?(:restart)
        definition[:value] = options[:restart] == true ? start : options[:restart]
        definition[:called] = false
        raise Error.new('22023', 'restart value is outside bounds') unless definition[:value].between?(minimum, maximum)
      end
      raise Error.new('22023', 'sequence value is outside altered bounds') unless definition[:value].between?(minimum, maximum)
      definition
    end

    def alter_sequence(stmt)
      old = @sequences[stmt[:name]]
      return Result.new if !old && stmt[:if_exists]
      raise Error.new('42P01', 'sequence does not exist') unless old
      if stmt[:action] == :rename
        raise Error.new('42P07', 'relation already exists') if relation_exists?(stmt[:new_name])
        @sequences.delete(stmt[:name])
        @sequences[stmt[:new_name]] = old
        if old[:owned_by]
          table_name, ordinal = old[:owned_by]
          t = @tables[table_name]
          columns = t[:columns].map(&:dup)
          columns[ordinal][:default] = identity_default(stmt[:new_name])
          @tables[table_name] = t.merge(columns: columns)
        end
        rename_sequence_defaults(stmt[:name], stmt[:new_name])
      else
        options = stmt[:options] || {}
        raise Error.new('42601', 'ALTER SEQUENCE needs an action') if options.empty?
        raise Error.new('0A000', 'changing sequence type is not supported') if options[:type]
        @sequences[stmt[:name]] = sequence_definition(options, old)
      end
      name = stmt[:new_name] || stmt[:name]
      sequence_changed(name, schema: name != stmt[:name] || old.except(:value, :called) != @sequences[name].except(:value, :called))
      Result.new
    end

    # Every name resolves first (42P01), then an identity column's sequence is refused before any
    # other dependency (sequences.md §12.3). Returns the names that exist.
    def drop_sequence_preflight(stmt)
      names = (stmt[:names] || [stmt[:name]]).select do |name|
        next true if @sequences[name]
        raise Error.new('42P01', 'sequence does not exist') unless stmt[:if_exists]
        false
      end
      # An identity column's sequence is internal to it: refused first, under CASCADE too
      # (sequences.md §12.3).
      names.each do |name|
        table_name, ordinal = @sequences[name][:owned_by]
        column = table_name && @tables[table_name]&.dig(:columns, ordinal)
        next unless column && column[:identity]
        table_name = DefinitionText.quote(local_domain_name(table_name))
        raise Error.new('2BP01', "cannot drop sequence #{DefinitionText.quote(name)} because column #{column[:name]} of table #{table_name} requires it",
                        hint: "You can drop column #{column[:name]} of table #{table_name} instead.")
      end
      names
    end

    def drop_sequence(stmt)
      names = drop_sequence_preflight(stmt)
      names.each do |name|
        unless (sequence = @sequences[name])
          # A name listed twice is gone the second time.
          next if stmt[:if_exists]
          raise Error.new('42P01', "sequence #{name} does not exist")
        end
        raise Error.new(stmt[:cascade] ? '0A000' : '2BP01', 'owned sequence depends on its column') if sequence[:owned_by]
        # A column DEFAULT naming the sequence in a constant nextval / currval / setval argument depends
        # on it (sequences.md §1): 2BP01, as in PostgreSQL; its CASCADE is not supported.
        if (dependent = sequence_default_dependent(name))
          raise Error.new('0A000', "DROP SEQUENCE ... CASCADE of a sequence a column default uses is not supported: #{dependent}") if stmt[:cascade]
          raise Error.new('2BP01', "cannot drop sequence #{name} because other objects depend on it: #{dependent} depends on sequence #{name}")
        end
        sequence_changed(name)
        @sequences.delete(name)
      end
      Result.new
    end

    def sequence_value(name, operation, value = nil, called = true)
      return nil if name.nil? || operation.to_s == 'setval' && (value.nil? || called.nil?)
      # nextval and setval rewrite the catalog tuple, looked up or not.
      charge_checked unless operation.to_s == 'currval'
      name = sequence_name(name)
      sequence = @sequences[name] || raise(Error.new('42P01', "sequence #{name} does not exist"))
      @sequence_session ||= {}
      case operation.to_s
      when 'nextval'
        raise StatementTags.read_only_error(@underway.running_statement) if @read_only
        value = sequence[:called] ? sequence[:value] + sequence[:increment] : sequence[:value]
        unless value.between?(sequence[:min_value], sequence[:max_value])
          raise Error.new('2200H', 'sequence generator limit exceeded') unless sequence[:cycle]
          value = sequence[:increment].positive? ? sequence[:min_value] : sequence[:max_value]
        end
        @sequences[name] = sequence.merge(value: value, called: true)
        @sequence_session[name] = value
        @sequence_last = name
        sequence_changed(name, schema: false)
        value
      when 'currval'
        raise Error.new('55000', 'sequence has not been used in this session') unless @sequence_session.key?(name)
        @sequence_session[name]
      when 'setval'
        raise StatementTags.read_only_error(@underway.running_statement) if @read_only
        raise Error.new('22003', 'sequence value is outside bounds') unless value.between?(sequence[:min_value], sequence[:max_value])
        @sequences[name] = sequence.merge(value: value, called: called)
        @sequence_session[name] = value if called
        sequence_changed(name, schema: false)
        value
      end
    end

    # The first table (then view) column whose DEFAULT names sequence `name` in a constant
    # nextval / currval / setval first argument, in name byte order then column ordinal order.
    def sequence_default_dependent(name)
      @tables.values.sort_by { |table| table[:name].b }.each do |table|
        table[:columns].each do |column|
          return "default value for column #{column[:name]} of table #{table[:name]}" if default_names_sequence?(column[:default], name)
        end
      end
      (@views || {}).sort_by { |view_name, _| view_name.b }.each do |view_name, view|
        (view[:defaults] || {}).each do |column, node|
          return "default value for column #{column} of view #{view_name}" if default_names_sequence?(node, name)
        end
      end
      nil
    end

    def default_names_sequence?(node, name)
      return false unless node.is_a?(Hash) || node.is_a?(Array)
      if node.is_a?(Hash) && node[:kind] == :opaque_definition
        tokens = Lexer.new(node[:text]).tokens rescue (return false)
        return tokens.each_cons(4).any? do |call, open, literal, close|
          call.kind == :word && %w[nextval currval setval].include?(call.value) && open.value == '(' &&
            literal.kind == :string && [')', ','].include?(close.value) && sequence_literal_names?(literal.value, name)
        end
      end
      found = false
      each_sequence_argument(node) { |literal| found ||= sequence_literal_names?(literal[:value], name) }
      found
    end

    # Yields each lone string-literal first argument of a nextval / currval / setval call.
    def each_sequence_argument(node, &block)
      case node
      when Array then node.each { |child| each_sequence_argument(child, &block) }
      when Hash
        if node[:kind] == :call && %w[nextval currval setval].include?(node[:name])
          first = node[:args]&.first
          yield first if Types.untyped_string?(first)
        end
        node.each_value { |child| each_sequence_argument(child, &block) if child.is_a?(Hash) || child.is_a?(Array) }
      end
    end

    def sequence_literal_names?(text, name)
      sequence_name(text) == name
    rescue Error
      false
    end

    # ALTER SEQUENCE … RENAME rewrites every table and view column DEFAULT naming the sequence
    # (sequences.md §15.3), as PostgreSQL's regclass constant follows it.
    def rename_sequence_defaults(old_name, new_name)
      @tables.each do |table_name, table|
        next unless table[:columns].any? { |column| default_names_sequence?(column[:default], old_name) }

        columns = table[:columns].map do |column|
          next column unless default_names_sequence?(column[:default], old_name)

          column.merge(default: rewrite_sequence_default(column[:default], old_name, new_name))
        end
        @tables[table_name] = table.merge(columns: columns)
      end
      (@views || {}).each do |view_name, view|
        defaults = view[:defaults] || {}
        next unless defaults.values.any? { |node| default_names_sequence?(node, old_name) }

        @views[view_name] = view.merge(defaults: defaults.transform_values { |node| default_names_sequence?(node, old_name) ? rewrite_sequence_default(node, old_name, new_name) : node })
      end
    end

    def rewrite_sequence_default(node, old_name, new_name)
      return node unless node.is_a?(Hash) && node[:kind] != :opaque_definition

      DefinitionText.parse(rename_sequence_text(catalog_expression(node), old_name, new_name))
    end

    def rename_sequence_text(text, old_name, new_name)
      DefinitionText.rename_sequence(text, new_name) { |argument| sequence_literal_names?(argument, old_name) }
    end

    def sequence_name(value)
      text = value.strip
      if text.start_with?('"')
        raise Error.new('42602', 'invalid sequence name') unless text.match?(/\A"(?:[^"]|"")*"\z/)
        text[1...-1].gsub('""', '"')
      else
        raise Error.new('42602', 'invalid sequence name') unless text.match?(/\A[^\s."]+\z/)
        text.downcase
      end
    end

    def create_table(stmt)
      if @sequences.key?(stmt[:name])
        return Result.new if stmt[:if_not_exists]
        raise Error.new('42P07', 'relation already exists')
      end
      return super if stmt[:query] || relation_exists?(stmt[:name])
      identities = {}
      columns = stmt[:columns].each_with_index.map do |column, ordinal|
        serial_type = SERIAL_TYPES[column[:type]]
        identity = column[:identity]
        next column unless serial_type || identity
        raise Error.new('42601', 'conflicting serial, identity, or default') if column[:default] || serial_type && identity
        type = serial_type || Types.normalize(column[:type])
        raise Error.new('22023', 'identity requires an integer column') unless Types::INTEGER_BITS.key?(type)
        name = create_owned_sequence({ name: stmt[:name], temporary: stmt[:temporary] }, column.merge(type: type), ordinal,
                                     identity ? identity[:options] : {})
        identities[ordinal] = identity[:mode] if identity
        column.reject { |key, _| key == :identity }.merge(type: type, nullable: false,
          default: identity_default(name))
      end
      result = super(stmt.merge(columns: columns))
      unless identities.empty?
        t = @tables[stmt[:name]]
        @tables[stmt[:name]] = t.merge(columns: t[:columns].each_with_index.map { |c, i| identities[i] ? c.merge(identity: identities[i]) : c })
      end
      result
    end

    def drop_table(stmt)
      result = super
      names = stmt[:names] || [stmt[:name]]
      @sequences = @sequences.reject { |_name, sequence| sequence[:owned_by] && names.include?(sequence[:owned_by][0]) }
      result
    end

    def relation_exists?(name)
      @tables.key?(name) || @views.key?(name) || @sequences.key?(name) ||
        @tables.values.any? { |table| table[:indexes].any? { |index| index[:name] == name } }
    end
  end
  Engine.prepend(Sequences)
end
