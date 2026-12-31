# frozen_string_literal: true

module JedNative
  # What commits derive from one exported table and may use again while the table stays the same: the
  # types its catalog entries refer to, those entries as last written, and the entry read back for
  # the committed snapshot. An export that differs in any way has its own encoding.
  class TableEncoding
    attr_reader :types

    # One object for every export with the same definition and statistics, whose catalog entries then
    # differ only in the table state entry.
    attr_reader :definition

    # `previous`: the encoding of an earlier export with the same definition and statistics, whose
    # types and entries this one shares.
    def initialize(previous = nil)
      @types = @index = @entries = @roots = @committed = @earlier = nil
      @types, @index, @entries, @earlier = previous.shared if previous
      @definition = previous ? previous.definition : Object.new
    end

    def shared = [@types, @index, @entries, @committed || @earlier]

    # The type uses that writing the entries made (TypeDirectory::Writer#uses).
    def record_types(uses)
      @types = uses
    end

    # The definition and statistics entries written under a type directory's `index`.
    def entries(index)
      return @entries if @index == index

      entries = yield
      @index = index
      @entries = entries
    end

    # The entry as read back with these root pages. The block is given the entry of an earlier export,
    # which differs from this one only in its roots and its row count, or nil.
    def committed(roots)
      return @committed if @roots == roots

      committed = yield(@committed || @earlier)
      @earlier = nil
      @roots = roots
      @committed = committed
    end
  end

  # The part of a table's export that its rows do not decide, with its storage signature and the
  # encoding of its last export.
  class ExportedDefinition
    attr_reader :state, :signature

    def initialize(state, signature)
      @state, @signature = state, signature
      @encoding = @statistics = nil
    end

    def encoding(statistics)
      @encoding = TableEncoding.new((@encoding if @encoding && @statistics.equal?(statistics)))
      @statistics = statistics
      @encoding
    end
  end

  # The table versions whose trees, entries and signatures were derived (refresh_primary_indexes), shared
  # by the sessions of a database. A version never changes, so a statement derives only the tables it wrote.
  class DerivedTables
    def initialize
      @versions = ObjectSpace::WeakMap.new
      @inputs = nil
    end

    # `inputs` as one object for as long as its content stays the same.
    def inputs(current)
      @inputs = current unless @inputs == current
      @inputs
    end

    def current?(table, inputs) = @versions[table].equal?(inputs)
    def add(table, inputs) = @versions[table] = inputs
  end

  # The last export of each table (Persistence#export_table), shared by the sessions of a database.
  class ExportedTables
    # What an index holds beside its definition.
    INDEX_TREES = %i[storage_tree_profile storage_gist_profile storage_index].freeze

    def initialize
      @tables, @definitions, @collations = {}, {}, {}
      @inputs = nil
    end

    # `inputs` as one object for as long as its content stays the same.
    def inputs(current)
      @inputs = current unless @inputs == current
      @inputs
    end

    # The export of `table`, made again when the table, a table it refers to or `inputs` changed.
    # `referred` answers a table by name.
    def fetch(table, inputs, referred)
      known = @tables[table[:name]]
      return known.last if known && known[0].equal?(table) && known[1].equal?(inputs) && (known[2].empty? || same_objects?(known[3], definitions_of(known[2], referred)))

      names = table[:constraints].filter_map { |constraint| constraint[:table] || constraint[:ref_table] if constraint[:kind] == :foreign_key }
      referenced = definitions_of(names, referred)
      exported = yield referenced
      @tables[table[:name]] = [table, inputs, names, referenced, exported]
      exported
    end

    # The definition of `table`, made again when it, a table it refers to or `inputs` changed.
    def definition(table, referenced, inputs)
      columns, constraints, indexes, *name = table.values_at(:columns, :constraints, :indexes, :local_name, :shadowed_main)
      known = @definitions[table[:name]]
      return known.last if known && same_objects?(known[0], [columns, constraints, inputs]) && known[1] == name &&
                           same_objects?(known[2], referenced) && same_indexes?(known[3], indexes)

      definition = yield
      # An index that cannot be used now is exported with the tree it has.
      if definition.state[:indexes].any? { |index| index.key?(:tree_profile) || index.key?(:gist_profile) }
        @definitions.delete(table[:name])
      else
        @definitions[table[:name]] = [[columns, constraints, inputs], name, referenced, indexes.map { |index| index.except(*INDEX_TREES) }, definition]
      end
      definition
    end

    # Forget the tables that `tables` does not have.
    def retain(tables)
      return if @tables.length <= tables.length && @tables.each_key.all? { |name| tables.key?(name) }
      @tables, @definitions, @collations = [@tables, @definitions, @collations].map { |kept| kept.slice(*tables.keys) }
    end

    # The names of the collations of a table's columns. The columns of a committed table are frozen, and last until
    # its definition changes.
    def collations(table)
      columns = table[:columns]
      known = @collations[table[:name]]
      return known.last if known && known[0].equal?(columns)
      names = columns.filter_map { |column| column[:collation] }
      @collations[table[:name]] = [columns, names] if columns.frozen?
      names
    end

    private

    def definitions_of(names, referred) = names.flat_map { |name| referred.call(name).values_at(:name, :columns, :constraints) }

    def same_objects?(left, right)
      return true if left.equal?(right)
      left.length == right.length && left.each_index.all? { |index| left[index].equal?(right[index]) }
    end

    def same_indexes?(kept, indexes)
      kept.length == indexes.length && kept.each_index.all? do |position|
        definition, index = kept[position], indexes[position]
        index.count { |key, _| !INDEX_TREES.include?(key) } == definition.length && definition.all? { |key, value| index[key].equal?(value) }
      end
    end
  end
end
