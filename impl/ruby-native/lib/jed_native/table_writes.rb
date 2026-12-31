# frozen_string_literal: true

require_relative 'tree_writer'
require_relative 'gin_maintenance'

module JedNative
  # A statement edits its table's trees while it runs: first the row tree, then each index, in the
  # order format.md and gin.md §5 fix. The stored bytes a transaction holds (memory.md §7) are those of
  # the records these edits write. refresh_primary_indexes then publishes the edited trees.
  module TableWrites
    # One row a statement writes: its versions, storage keys, record and the record's stored bytes.
    WrittenRow = Struct.new(:before, :after, :rowid, :old_key, :new_key, :record, :stored_bytes, :compress_units) do
      def moved? = old_key != new_key
    end

    # The private trees of a table this statement has written. `spilled`: some record it placed holds a
    # value that is not plain inline.
    class StagedTable
      attr_accessor :primary, :spilled
      attr_reader :base, :indexes
      # `current`: the base's trees hold its rows. Otherwise a TRUNCATE or REFRESH emptied the table
      # earlier in the statement.
      def initialize(base, current)
        @base, @indexes, @current = base, {}, current
        @primary = base[:native_primary_tree] if current
      end

      def index_root(name, metadata)
        @indexes.fetch(name) { (metadata[:physical_tree] || metadata[:tree]) if @current }
      end
    end

    # One written row's entries in one index: those it no longer has and those it gains.
    IndexMove = Struct.new(:removals, :insertions)

    def run(statement, params = [])
      @underway.staged_tables = {}
      # New row => column => the stored record it carries that column's value from, and its place there.
      @underway.carried_values = {}.compare_by_identity
      # New row, made for one table with a primary key => its storage key.
      @underway.written_keys = {}.compare_by_identity
      super
    ensure
      @underway.staged_tables = @underway.carried_values = @underway.written_keys = nil
    end

    def restore(state)
      @underway.staged_tables&.clear
      super
    end

    private

    # The rows a statement writes, before it writes them.
    def written_rows(table, changes)
      return [] if changes.empty?
      codec = statistics_codec
      capacity = storage_capacity(table)
      shape = table.slice(:name, :columns, :constraints)
      primary = table_parts(table).primary
      rowid_of = existing_rowids(table) if primary.empty?
      next_id = primary.empty? && changes.any? { |before, _| before.nil? } ? next_written_rowid(table) : 0
      changes.map do |before, after|
        rowid = 0
        if primary.empty?
          rowid = before ? rowid_of.call(before) : next_id
          next_id += 1 unless before
        end
        old_key = before && written_key(table, codec, primary, before, rowid)
        next WrittenRow.new(before, nil, rowid, old_key, nil, nil, 0, 0) unless after
        new_key = @underway.written_keys[after] || written_key(table, codec, primary, after, rowid)
        @underway.written_keys[after] = new_key.freeze unless primary.empty?
        values, forms, comps, size, units = storage_record_plan(table, new_key, after, codec, capacity)
        record = LeafRecord.new(new_key, values, shape, forms, comps, size, codec.cap_tag(capacity))
        record.carried = carried_chains(after, forms)
        WrittenRow.new(before, after, rowid, old_key, new_key, record, stored_record_bytes(table, record, codec), units)
      end
    end

    def written_key(table, codec, primary, row, rowid)
      return codec.encode_int(8, rowid) if primary.empty?
      return row.storage_key if row.is_a?(PagedRow)
      resident_storage_key(table, codec, row, 0, primary)
    end

    # Under a writable WITH a statement reads the pinned table but allocates row ids from the one its
    # predecessors wrote (writable-cte.md §7).
    def next_written_rowid(table)
      working = @underway.cte_mutation && @underway.cte_mutation[:working][table[:name]] || table
      working[:next_rowid]
    end

    # Row → rowid for the stored rows of a table without a primary key.
    def existing_rowids(table)
      rows = table[:rows]
      return ->(row) { rows.rowid_for(row) } if rows.is_a?(PendingRows)
      ->(row) { stored_rowid(stored_row_key(table, row)) }
    end

    # A record's bytes with its out-of-line values (memory.md §7).
    def stored_record_bytes(table, record, codec)
      bytes = record.size
      return bytes if record.inline?
      record.forms.each_with_index do |form, index|
        if form == :external
          value = record.row[index]
          bytes += value.is_a?(StoredValue) ? value.payload_length : codec.value_payload(table[:columns][index][:type], value).bytesize
        elsif form == :external_comp
          bytes += record.comps[index].bytesize
        end
      end
      bytes
    end

    # Edit the table's trees for the rows a statement writes. `operation` is :insert, :insert_batch,
    # :upsert, :update, :rekey, :delete or :merge: each has its own edit order.
    def stage_table_writes(table, writes, operation)
      return if writes.empty?
      if @tables.dig(table[:name], :native_primary_metadata) || table[:native_primary_metadata]
        staged = @underway.staged_tables[table[:name]] ||= StagedTable.new(table, trees_hold_rows?(table))
        stage_table_rows(staged, table, writes, operation)
        staged_index_metadata(staged.base).each { |name, metadata| stage_index_writes(staged, table, name, metadata, writes, operation) }
      elsif !table[:temporary]
        # A new table's trees are built whole at the end of the statement.
        writes.each { |write| stage_record([table[:name], :primary, write.new_key], write.stored_bytes) if write.after }
      end
      query_memory_check_pending unless table[:temporary]
    end

    # The pending bytes of indexes that DDL built whole: every record of their trees.
    def stage_built_indexes(name, index_names)
      refresh_primary_indexes
      table = @tables[name]
      index_names.each do |index_name|
        metadata = table[:native_secondary_metadata]&.[](index_name) || table[:native_auxiliary_indexes]&.[](index_name)
        next unless metadata
        if metadata[:kind] == 'gist'
          codec = statistics_codec
          each_gist_entry(metadata[:tree]) do |bound, key|
            entry = codec.gist_encode_bound(metadata[:opclasses], bound) + key
            stage_record([name, :index, index_name, entry], entry.bytesize)
          end
        else
          each_tree_key(metadata[:physical_tree] || metadata[:tree]) { |key| stage_record([name, :index, index_name, key], key.bytesize) }
        end
      end
    end

    def stage_added_indexes(original, stored)
      return if stored[:temporary]
      added = catalog_indexes(stored).map { |index| index[:name] } - catalog_indexes(original).map { |index| index[:name] }
      stage_built_indexes(stored[:name], added) unless added.empty?
    end

    def each_tree_key(node, &block)
      return unless node
      return node[:keys].each(&block) if node[:children].empty?
      node[:children].each { |child| each_tree_key(child, &block) }
    end

    def each_gist_entry(node, &block)
      return unless node
      node = node.load if node.is_a?(PagedGistNode)
      return node[:entries].each { |bound, key| block.call(bound, key) } if node[:leaf]
      node[:children].each { |_, child| each_gist_entry(child, &block) }
    end

    def trees_hold_rows?(table)
      return true if trees_current?(table) || table[:rows].is_a?(PendingRows)
      raise Error.new('XX001', 'a written table has no tree') unless table[:rows].empty?
      false
    end

    def staged_index_metadata(base)
      (base[:native_secondary_metadata] || {}).merge(base[:native_auxiliary_indexes] || {}).sort_by { |name, _| name.b }
    end

    def stage_record(key, bytes)
      return stage_unnamed([*key[0...-1], :earlier], bytes) unless @query_memory
      @query_memory_pending += bytes - (@query_memory_versions[key] || 0)
      @query_memory_versions[key] = bytes
    end

    # Bytes whose keys are not remembered: only replacing their whole tree returns them.
    def stage_unnamed(tree, bytes)
      @query_memory_pending += bytes
      @query_memory_versions[tree] = (@query_memory_versions[tree] || 0) + bytes
    end

    # The same of bytes that are pending already.
    def stage_earlier(key, bytes)
      tree = [*key[0...-1], :earlier]
      @query_memory_versions[tree] = (@query_memory_versions[tree] || 0) + bytes
    end

    def unstage_record(key) = @query_memory_pending -= @query_memory_versions.delete(key) || 0

    # The hooks of a tree's writer: its pending bytes, and the limits between bounded groups of edits.
    def staging_hooks(table, *owner)
      hooks = { checkpoint: -> { guard } }
      return hooks if table[:temporary]
      earlier = [table[:name], *owner, :earlier].freeze
      hooks.merge(staged: ->(key, bytes) { @query_memory ? stage_record([table[:name], *owner, key], bytes) : stage_unnamed(earlier, bytes) },
                  unstaged: ->(key) { unstage_record([table[:name], *owner, key]) })
    end

    # A moved row leaves its old key before any row is placed, so that rows can exchange keys.
    def stage_table_rows(staged, table, writes, operation)
      writer = TreeWriter.new(statistics_codec, staged.primary, storage_capacity(table), **staging_hooks(table, :primary))
      if operation == :delete
        writer.remove_all(writes.map(&:old_key))
      else
        moved = rekeyed?(writes, operation)
        writes.each do |write|
          next unless write.before
          writer.remove(write.old_key) if write.after.nil? || (operation == :merge ? write.moved? : moved)
        end
        placed_writes(writes, operation).each do |write|
          writer.put(write.new_key, write.record, write.stored_bytes)
          staged.spilled ||= !write.record.inline?
        end
      end
      staged.primary = writer.root
    end

    # An UPDATE that assigns a key column moves every row it writes, even one that keeps its key; ON
    # CONFLICT does so when some row has another key (upsert.md §5).
    def rekeyed?(writes, operation)
      operation == :rekey || operation == :upsert && writes.any? { |write| write.before && write.moved? }
    end

    def update_operation(table, columns) = primary_ordinals(table).intersect?(columns) ? :rekey : :update

    # MERGE places rows in action order. ON CONFLICT places every new row before the updated ones.
    def placed_writes(writes, operation)
      placed = writes.select(&:after)
      operation == :upsert ? placed.reject(&:before) + placed.select(&:before) : placed
    end

    def stage_index_writes(staged, table, name, metadata, writes, operation)
      # An INSERT computed the keys of an index that is no constraint when it validated its rows.
      computed = %i[insert insert_batch].include?(operation) && staged.base[:indexes].any? { |index| index[:name] == name && !index[:unique] }
      if metadata[:kind] == 'gist'
        moves = index_moves(writes, computed: computed) { |row, key| gist_index_entry(staged.base, metadata, row, key) }
        return if moves.empty?
        staged.indexes[name] = stage_gist_writes(table, name, metadata.merge(tree: staged.index_root(name, metadata)), moves, operation)
        return
      end
      gin = metadata[:kind] == 'gin'
      moves = index_moves(writes, computed: computed) do |row, key|
        gin ? gin_index_entries(staged.base, name, metadata, row, key) : [secondary_index_entry(staged.base, name, metadata, row, key)].compact
      end
      return if moves.empty?
      root = staged.index_root(name, metadata)
      writer = (gin ? GinWriter : IndexWriter).new(statistics_codec, root, storage_capacity(table), **staging_hooks(table, :index, name))
      gin ? edit_gin_index(writer, moves, operation) : edit_ordered_index(writer, moves, operation)
      staged.indexes[name] = writer.root
    end

    # Each written row's IndexMove, in write order, for the rows whose entries changed. The block gives
    # a row version's entries, ascending.
    def index_moves(writes, computed: false)
      unmetered_index_entries do
        writes.filter_map do |write|
          old = write.before ? yield(write.before, write.old_key) : []
          new = if write.after.nil? then []
                elsif computed then rederived { yield(write.after, write.new_key) }
                else yield(write.after, write.new_key)
                end
          removals, insertions = old - new, new - old
          next if removals.empty? && insertions.empty?
          [write, IndexMove.new(removals, insertions)]
        end
      end
    end

    # Computing entries belongs to the write, which row_write already pays.
    # The keys a check has seen are no part of the statement's account either.
    def unmetered_index_entries
      cost, lifetime, maximum, lifetime_maximum = @cost, @session_cost.total, @max_cost, @lifetime_max_cost
      @max_cost = @lifetime_max_cost = 0
      unaccounted { yield }
    ensure
      @cost, @session_cost.total, @max_cost, @lifetime_max_cost = cost, lifetime, maximum, lifetime_maximum
    end

    def unaccounted
      account, @query_memory = @query_memory, nil
      yield
    ensure
      @query_memory = account
    end

    # Values this statement computed before and computes again reserve no more of its scalar allowance.
    def rederived
      used, limit, @max_scalar_bytes = @scalar_bytes, @max_scalar_bytes, 0
      yield
    ensure
      @scalar_bytes, @max_scalar_bytes = used, limit
    end

    # Apply `moves` in the operation's order: UPDATE takes each row's old entries away just before it adds
    # the new ones; every other order removes all old entries first. ON CONFLICT adds new rows' entries
    # before the updated ones'.
    def each_index_edit(moves, operation)
      writes = moves.map(&:first)
      apart = operation != :merge && operation != :delete && !rekeyed?(writes, operation)
      moves.each { |_, move| move.removals.each { |entry| yield :remove, entry } } unless apart
      if operation == :upsert
        added, moves = moves.partition { |write, _| write.before.nil? }
        added.each { |_, move| move.insertions.each { |entry| yield :insert, entry } }
      end
      moves.each do |_, move|
        move.removals.each { |entry| yield :remove, entry } if apart
        move.insertions.each { |entry| yield :insert, entry }
      end
    end

    def edit_ordered_index(writer, moves, operation)
      return writer.remove_all(moves.flat_map { |_, move| move.removals }) if operation == :delete
      each_index_edit(moves, operation) { |action, entry| action == :insert ? writer.add(entry) : writer.remove(entry) }
    end

    # gin.md §5.1: a batch INSERT, a DELETE and an UPDATE with enough entries edit in sorted windows.
    def edit_gin_index(writer, moves, operation)
      removed = moves.sum { |_, move| move.removals.length }
      added = moves.sum { |_, move| move.insertions.length }
      batched = case operation
                when :insert_batch, :update, :rekey, :delete then [removed, added].max >= GinWriter::BATCH_MIN
                else false
                end
      if batched
        writer.remove_entries(moves.flat_map { |_, move| move.removals })
        fresh = writer.insert_entries(moves.flat_map { |_, move| move.insertions })
        raise Error.new('XX001', 'index entry keys are unique (storage-key suffix)') unless fresh
        return
      end
      each_index_edit(moves, operation) do |action, entry|
        next writer.remove_entry(entry) if action == :remove
        raise Error.new('XX001', 'index entry keys are unique (storage-key suffix)') unless writer.insert_entry(entry)
      end
    end

    def secondary_index_entry(table, name, metadata, row, key)
      return nil if metadata[:predicate] && evaluate(metadata[:predicate], row) != true
      values = metadata[:expressions].map { |expression| evaluate(expression, row) }
      secondary_prefix_key(table, name, values) + key
    end

    def gin_index_entries(table, name, metadata, row, key)
      terms = metadata[:columns].each_with_index.flat_map do |column, position|
        gin_terms(table, name, position, row[column], empty_item: true)
      end
      terms.uniq.sort.map { |term| [term + key, term.bytesize] }
    end

    def gist_index_entry(table, metadata, row, key)
      bound = gist_row_bound(table[:native_auxiliary_codec], metadata[:opclasses], metadata, row)
      bound ? [[bound, key]] : []
    end

    # A GiST index's edits walk and charge each page of the changed paths. An empty index is built from
    # its new entries at once.
    def stage_gist_writes(table, name, metadata, moves, operation)
      codec = statistics_codec
      operations, tree, capacity = metadata[:opclasses], metadata[:tree], storage_capacity(table)
      hooks = staging_hooks(table, :index, name)
      staged = lambda do |action, bound, key|
        next unless hooks[:staged]
        entry = codec.gist_encode_bound(operations, bound) + key
        action == :insert ? hooks[:staged].call(entry, entry.bytesize) : hooks[:unstaged].call(entry)
      end
      if tree.nil?
        entries = moves.flat_map { |_, move| move.insertions }
        entries.each do |bound, key|
          codec.check_gist_staged_entry(operations, bound, key, capacity)
          staged.call(:insert, bound, key)
        end
        tree = codec.gist_build(operations, entries, capacity)
      else
        each_index_edit(moves, operation) do |action, (bound, key)|
          tree = edit_gist_path(codec, operations, tree, capacity, action, bound, key)
          staged.call(action, bound, key)
        end
      end
      tree unless tree.nil? || codec.gist_empty_node?(tree)
    end

    def edit_gist_path(codec, operations, tree, capacity, action, bound, key)
      visited = query_memory_owner
      seen = Set.new
      codec.public_send(action == :insert ? :gist_insert : :gist_remove, operations, tree, bound, key, capacity) do |node, phase, &work|
        charge_checked(CostSchedule::PAGE_READ)
        frame = query_memory_owner
        begin
          if @query_memory
            query_memory_add(frame, capacity)
            query_memory_add(visited, MemorySchedule::ENTRY + 4)
          end
          raise Error.new('XX001', 'GiST page reached twice') if phase != :promotion && node[:page] && !seen.add?(node[:page])
          node = node.load if node.is_a?(PagedGistNode)
          charge_checked(CostSchedule::GIST_DESCENT * node[:children].length) unless node[:leaf]
          work.call
        ensure
          query_memory_release(frame)
        end
      end
    ensure
      query_memory_release(visited)
    end
  end
  Engine.prepend(TableWrites)
end
