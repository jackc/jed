# frozen_string_literal: true

module JedNative
  # What commits derive from one exported table and may use again while the table stays the same: the
  # types its catalog entries refer to, those entries as last written, and the entry read back for
  # the committed snapshot. An export that differs in any way is another table with its own encoding.
  class TableEncoding
    attr_reader :types

    def initialize
      @types = @index = @entries = @roots = @committed = nil
    end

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

    # The entry as read back with these root pages.
    def committed(roots)
      return @committed if @roots == roots

      committed = yield
      @roots = roots
      @committed = committed
    end
  end

  # The last export of each table (Persistence#export_table), shared by the sessions of a database.
  class ExportedTables
    def initialize
      @tables = {}
      @inputs = nil
    end

    # `inputs` as one object for as long as its content stays the same.
    def inputs(current)
      @inputs = current unless @inputs == current
      @inputs
    end

    # The export of `table`, made again when the table, a table it refers to or `inputs` changed.
    def fetch(table, referenced, inputs)
      known = @tables[table[:name]]
      return known.last if known && known[0].equal?(table) && known[1].equal?(inputs) &&
                           known[2].length == referenced.length && known[2].each_index.all? { |index| known[2][index].equal?(referenced[index]) }

      exported = yield
      @tables[table[:name]] = [table, inputs, referenced, exported]
      exported
    end

    # Forget the tables that are not among `names`.
    def retain(names)
      @tables = @tables.slice(*names)
    end
  end
end
