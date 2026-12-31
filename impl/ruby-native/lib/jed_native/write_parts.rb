# frozen_string_literal: true

module JedNative
  # What a write resolves before it reads a row: the checks and keys of its table, and the slots of an INSERT.
  # A write that runs again finds them here until a definition they were resolved against changes. A part whose
  # resolution reads more than definitions, as a clock or a host function does, is resolved again each time.
  module WriteParts
    ENTRIES = 64
    # The most VALUES slots whose expressions a statement keeps.
    MAX_SLOTS = 1024
    INDEX_FIELDS = %i[name unique unparsed columns elements where host_deps].freeze

    # The parts of a table: `definition` holds the objects that define it, and `context` what else its
    # expressions were resolved against.
    TableParts = Struct.new(:definition, :context, :scope, :primary, :checks, :generation, :unique_keys, :computed_keys)
    # The parts of an INSERT ... VALUES into the table of `table_parts`, with the types of its parameters.
    # `plain`: every expression after its rows reads only a row and the parameters.
    InsertParts = Struct.new(:table_parts, :types, :plain, :indices, :defaults, :slots, :positions, :returning, :conflict)

    private

    def table_parts(table)
      @native_table_parts ||= {}
      name, definition, context = table[:name], table_definition(table), read_plan_context
      known = @native_table_parts[name]
      return known if known && known.context == context && same_definition?(known.definition, definition)
      parts = TableParts.new(definition, context)
      parts.scope = table_columns(table)
      parts.primary = primary_ordinals(table)
      # DDL may still change the columns of an unpublished definition in place.
      return parts unless table[:columns].frozen?
      @native_table_parts.shift if @native_table_parts.length >= ENTRIES
      @native_table_parts[name] = parts
    end

    def table_definition(table)
      definition = [table[:name], table[:columns], table[:constraints]]
      table[:indexes].each { |index| definition.concat(index.values_at(*INDEX_FIELDS)) }
      definition
    end

    def same_definition?(left, right)
      return false unless left.length == right.length
      index = 0
      while index < left.length
        return false unless left[index].equal?(right[index])
        index += 1
      end
      true
    end

    # Whether an INSERT was admitted in an earlier run, and everything that its admission read is unchanged.
    # Asked once, before the statement starts.
    def admitted_insert?(statement) = @underway.admitted_insert.equal?(statement)

    def note_admitted_insert(statement)
      @underway.admitted_insert = statement[:kind] == :insert && kept_insert(statement) ? statement : nil
    end

    def kept_insert(statement)
      known = @native_insert_parts&.[](statement) or return
      table = @tables[statement[:table]]
      known if table && known.plain && @outer.empty? && @ctes.empty? && known.table_parts.equal?(table_parts(table))
    end

    # The parts to run an INSERT with. Those of a statement that was not itself given to the engine, as the
    # INSERT a view stands for, or that a query feeds, are not kept.
    def insert_parts(statement, resolved)
      known = @native_insert_parts&.[](statement)
      return known if known && known.table_parts.equal?(resolved) && known.types == @native_binding_types && @outer.empty? && @ctes.empty?
      parts = InsertParts.new(resolved, @native_binding_types)
      return parts unless keeps_insert?(statement) && @native_table_parts[resolved.definition.first].equal?(resolved)
      conflict = statement[:on_conflict] || {}
      written = (conflict[:assignments] || []).map { |assignment| assignment[:expr] }
      parts.plain = plain_nodes?([conflict[:where], *written, *statement[:returning]&.map { |item| item[:expr] }]) &&
                    written.none? { |node| node[:kind] == :default }
      @native_insert_parts ||= {}.compare_by_identity
      StatementMemory.make_room(@native_insert_parts, statement)
      @native_insert_parts[statement] = parts
    end

    def keeps_insert?(statement)
      return false if statement[:query] || !@outer.empty? || !@ctes.empty? || !@native_binding_plans&.key?(statement)
      rows = statement[:rows] || []
      rows.sum(&:length) <= MAX_SLOTS && rows.all? { |row| plain_nodes?(row) }
    end

    # Whether resolving each node reads only definitions.
    def plain_nodes?(nodes) = nodes.all? { |node| node.nil? || node[:kind] == :default || cacheable_expression?(node) }

    def table_checks(table, parts)
      return parts.checks if parts.checks
      checks = mutation_checks(table)
      written = table[:constraints].select { |constraint| constraint[:kind] == :check }
      kept = written.all? { |check| check[:host_deps].to_a.empty? && cacheable_expression?(check[:expr]) } && table[:columns].none? { |column| column[:virtual] }
      parts.checks = checks if kept
      checks
    end

    def table_generation(table, parts)
      return parts.generation if parts.generation
      generation = generation_plan(table)
      parts.generation = generation if table[:columns].all? { |column| column[:generated_deps].to_a.empty? && cacheable_expression?(column[:generated]) }
      generation
    end

    def table_unique_keys(table, parts)
      return parts.unique_keys if parts.unique_keys
      keys = unique_key_specs(table)
      parts.unique_keys = keys if plain_indexes?(table)
      keys
    end

    # The indexes that are not unique and whose key, or predicate, is computed.
    def table_computed_keys(table, parts)
      return parts.computed_keys if parts.computed_keys
      keys = table[:indexes].reject { |index| index[:unique] }.filter_map { |index| built_key(index.slice(*INDEX_FIELDS), parts.scope) }
      parts.computed_keys = keys if plain_indexes?(table)
      keys
    end

    def plain_indexes?(table)
      table[:indexes].all? { |index| index[:host_deps].to_a.empty? && plain_nodes?([index[:where], *index[:elements]&.map { |element| element[:expr] }]) }
    end
  end
  Engine.include(WriteParts)
end
