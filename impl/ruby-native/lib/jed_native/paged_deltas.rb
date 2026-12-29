# frozen_string_literal: true

module JedNative
  module PagedDeltas
    def refresh_primary_indexes
      @tables.each do |name, table|
        @tables[name] = publish_pending_rows(table) if table[:rows].is_a?(PendingRows)
      end
      super
    end

    private

    def publish_pending_rows(table)
      pending = table[:rows]
      base = pending.base_table
      codec = statistics_codec
      capacity = storage_capacity(table)
      cost, lifetime, maximum, lifetime_maximum = @cost, @session_cost.total, @max_cost, @lifetime_max_cost
      @max_cost = @lifetime_max_cost = 0
      changes = pending.each_change.map do |before, after, rowid|
        [before, after, before&.storage_key, after && query_memory_storage_key(table, after, rowid, codec)]
      end
      tree = base[:native_primary_tree]
      changes.each { |_, _, old_key, key| tree = codec.delete_tree_key(tree, old_key, capacity) if old_key && old_key != key }
      shape = table.slice(:name, :columns, :constraints)
      changes.each do |_, after, _, key|
        next unless after
        values, forms, comps, size = storage_record_plan(table, key, after, codec, capacity)
        record = { key: key, row: values, table: shape, forms: forms, comps: comps, size: size, pointer_tag: (codec.cap_tag(capacity)) }
        tree = pending_tree_put(codec, tree, key, record, capacity)
      end
      raise Error.new('XX001', 'persisted row count does not match empty tree') unless tree.nil? == pending.length.zero?
      raw = PagedRows.new(base[:rows].pool, 0, codec.leaf_table_cols(table), pending.length, tree: tree)
      rows = raw.converted { |type, value| from_storage_value(type, value) }
      indexes = table[:indexes].map do |index|
        name = index[:name]
        metadata = base[:native_secondary_metadata]&.[](name) || base[:native_auxiliary_indexes]&.[](name)
        next index unless metadata
        if metadata[:kind] == 'gist'
          @cost, @session_cost.total, @max_cost, @lifetime_max_cost = cost, lifetime, maximum, lifetime_maximum
          begin
            updated = @staged_gist&.[](metadata) || pending_gist_tree(base, metadata, changes, codec)
          ensure
            cost, lifetime = @cost, @session_cost.total
            @max_cost = @lifetime_max_cost = 0
          end
          index.merge(storage_gist_profile: updated)
        else
          updated = metadata[:physical_tree] || metadata[:tree]
          if metadata[:kind] == 'gin'
            updated = pending_gin_tree(base, name, metadata, changes, codec, capacity)
          else
            changed_keys = changes.map do |before, after, old_key, new_key|
              [pending_secondary_key(base, name, metadata, before, old_key), pending_secondary_key(base, name, metadata, after, new_key)]
            end
            changed_keys.each { |old, current| updated = codec.delete_tree_key(updated, old, capacity) if old && old != current }
            changed_keys.each do |old, current|
              next unless current && old != current
              updated = pending_tree_put(codec, updated, current, codec.index_record(current), capacity)
            end
          end
          old_rows = metadata[:paged_rows]
          raw_index = PagedRows.new(old_rows.pool, 0, codec.index_leaf_columns(metadata[:kind]), nil, tree: updated)
          index.merge(storage_tree_profile: raw_index.profile)
        end
      end
      rowids = base[:native_primary_metadata][:columns].empty? ? rows.rowids(codec) : PageSequence.new(rows.length, ->(index) { index })
      table.merge(rows: rows, rowids: rowids, indexes: indexes,
        native_primary_tree: rows.tree, storage_tree_rows: rows, storage_rows: rows,
        storage_tree_profile: rows.profile, storage_keys: rows.keys)
    ensure
      @cost, @session_cost.total, @max_cost, @lifetime_max_cost = cost, lifetime, maximum, lifetime_maximum
    end

    def pending_tree_put(codec, tree, key, record, capacity)
      singleton = { keys: [key], recs: [record], children: [] }
      raise Error.new('0A000', 'record exceeds page capacity after spilling') unless codec.leaf_fits?(singleton, capacity)
      return singleton unless tree
      result = codec.put_tree_key(tree, key, record, capacity)
      codec.grow_root(result, capacity)
    end

    def pending_secondary_key(table, name, metadata, row, key)
      return nil unless row
      return nil if metadata[:predicate] && evaluate(metadata[:predicate], row) != true
      values = metadata[:expressions].map { |expression| evaluate(expression, row) }
      secondary_prefix_key(table, name, values) + key
    end

    def pending_gin_tree(table, name, metadata, changes, codec, capacity)
      tree = metadata[:physical_tree] || metadata[:tree]
      runs = {}
      edits = changes.map do |before, after, old_key, key|
        terms = [before, after].map do |row|
          row ? metadata[:columns].each_with_index.flat_map { |column, position| gin_terms(table, name, position, row[column], empty_item: true) }.uniq.sort : []
        end
        [old_key, key, *terms]
      end
      load_runs = lambda do |term|
        runs[term] ||= metadata[:paged_rows].each_entry(lower: term, upper: prefix_successor(term)).map(&:first)
      end
      edits.sort_by { |old_key, _, _, _| old_key || ''.b }.each do |old_key, key, before, after|
        (old_key == key ? before - after : before).each do |term|
          tree = codec.gin_edit_posting(tree, load_runs.call(term), term, old_key, false, capacity)
        end
      end
      edits.each do |old_key, key, before, after|
        (old_key == key ? after - before : after).each do |term|
          tree = codec.gin_edit_posting(tree, load_runs.call(term), term, key, true, capacity)
        end
      end
      tree
    end

    def gist_entry_changes(codec, operations, metadata, changes)
      # Projection costs belong to the write, not the maintenance walk.
      cost, lifetime, maximum, lifetime_maximum = @cost, @session_cost.total, @max_cost, @lifetime_max_cost
      @max_cost = @lifetime_max_cost = 0
      changes.filter_map do |before, after, old_key, key|
        old = gist_row_bound(codec, operations, metadata, before)
        bound = gist_row_bound(codec, operations, metadata, after)
        next if old_key == key && old == bound
        [old, old_key, bound, key]
      end
    ensure
      @cost, @session_cost.total, @max_cost, @lifetime_max_cost = cost, lifetime, maximum, lifetime_maximum
    end

    def pending_gist_tree(table, metadata, changes, codec)
      operations = metadata[:opclasses]
      tree = metadata[:tree]
      edits = gist_entry_changes(codec, operations, metadata, changes)
      capacity = storage_capacity(table)
      if tree.nil?
        entries = edits.filter_map { |_, _, bound, key| [bound, key] if bound }
        entries.each { |bound, key| codec.check_gist_staged_entry(operations, bound, key, capacity) }
        tree = codec.gist_build(operations, entries, capacity)
      else
        edit = lambda do |action, bound, key|
          visited = query_memory_owner
          seen = Set.new
          tree = codec.public_send(action, operations, tree, bound, key, capacity) do |node, phase, &work|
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
        rekey = edits.any? { |_, from, _, to| from && to && from != to }
        edits.each do |old, old_key, bound, key|
          edit.call(:gist_remove, old, old_key) if old
          edit.call(:gist_insert, bound, key) if bound && !rekey
        end
        edits.each { |_, _, bound, key| edit.call(:gist_insert, bound, key) if bound } if rekey
      end
      tree = nil if tree && codec.gist_empty_node?(tree)
      count = height = 0
      walk = lambda do |node, depth|
        next if !node || node.is_a?(PagedGistNode)
        count += 1
        height = [height, depth].max
        node[:children].each { |_, child| walk.call(child, depth + 1) } unless node[:leaf]
      end
      walk.call(tree, 1)
      { tree: tree, node_count: count, height: height, opclasses: operations }
    end
  end
  Engine.prepend(PagedDeltas)
end
