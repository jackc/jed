# frozen_string_literal: true

module JedNative
  class PageAllocator
    attr_reader :high_water, :free
    def initialize(high_water, free = [])
      @high_water, @free = high_water, free.sort
      @position = 0
    end
    def allocate
      if @position < @free.length
        page = @free[@position]
        @position += 1
        page
      else
        raise Error.new('54000', 'database page count overflow') if @high_water >= 0xFFFF_FFFF
        page = @high_water
        @high_water += 1
        page
      end
    end
    def remaining = @free.drop(@position)
  end

  # The overflow chains of an in-memory domain's committed records, whose values stay resident. A
  # record that carries a column over from the record it replaces keeps that column's chain
  # (large-values.md §15.2).
  class RecordChains
    attr_reader :written, :kept_pages

    # `committed` maps a record to the pages of each of its chains by column.
    def initialize(committed)
      @committed, @written, @kept_pages = committed, {}.compare_by_identity, []
    end

    # Yields the first page of the chain the value keeps, or nil and what allocates its fresh one.
    def place(record, column, value, alloc)
      source, position = record.carried&.[](column) || [record, column]
      pages = @committed.dig(source, position)
      # A value read from a compacted image names its chain.
      pages ||= value.each_overflow_page.to_a if value.is_a?(StoredValue) && value.form == record.forms[column]
      if pages
        @kept_pages.concat(pages)
        bytes = yield pages.first, alloc
      else
        pages = []
        bytes = yield nil, -> { alloc.call.tap { |page| pages << page } }
      end
      (@written[record] ||= {})[column] = pages
      bytes
    end

    # The leaves of `replaced` left the tree, and this commit's records are committed.
    def adopt(replaced)
      replaced.each do |node|
        node[:recs].each { |record| @committed.delete(record) } if node[:children]&.empty? && node[:recs] && !(node.is_a?(Hash) && node[:inline])
      end
      @written.each_key { |record| record.carried = nil }
      @committed.merge!(@written)
    end
  end

  # What the entries of a committed catalog were made from. A commit that replaced no definition edits only
  # the state entries of the tables whose trees or row counts it changed.
  class CatalogSource
    # The page numbers of a table's trees and its row count. `table` is the table itself, as it was given to the
    # commit: one that is given to the next as well has not changed.
    State = Struct.new(:definition, :root, :index_roots, :rows) do
      attr_accessor :table
    end

    attr_reader :context, :states

    # `context`: everything but the tables that has catalog entries, the types first. `written` maps a table to the
    # pages of its trees. `settled` are the states that the source before has for the other tables, by name.
    def initialize(context, written, settled)
      # A host type's stand-in equals the built-in type of its class, so its descriptor is compared too.
      hosts = context.first.flat_map { |type| [type[:base], *type[:fields]&.map { |field| field[:type] }] }.grep(HostStandIn).map(&:host)
      @context = [*context, hosts]
      @written = written.to_h do |table, (root, index_roots)|
        state = State.new(table[:encoding]&.definition, root, index_roots, table[:row_count] || table[:rows].length)
        state.table = table
        [table[:name], state]
      end
      @states = settled.merge(@written)
    end

    # Forgets the tables that hold more than their committed pages do.
    def release(names) = names.each { |name| @states[name].table = nil }

    # The names of the tables whose state entries differ from those of `earlier`, or nil when another
    # entry may differ too.
    def changed_states(earlier)
      return unless earlier && @states.length == earlier.states.length && @context == earlier.context
      @written.filter_map do |name, state|
        before = earlier.states[name]
        return unless before && state.definition && state.definition.equal?(before.definition)
        name unless state == before
      end
    end
  end

  # Encoding is a preparation step: neither the file nor a node's committed page
  # identity changes until every page and manifest has been validated and synced.
  class CommitPlan
    attr_reader :retired, :live_pages, :pages, :root, :live, :allocator, :assignments, :table_catalog, :remap,
                :catalog_tree, :catalog_entries, :catalog_source, :catalog_grew

    # `catalog` is the committed catalog tree and its entries ({ tree:, entries: key => body, source: }); it
    # defaults to `previous`'s. `force_page`: the commit must write a page (a relaxed commit, or a
    # page client's), so with no tree page to write it puts the database entry (format.md *Catalog*,
    # *Commit* step 2). `committed_free` is the committed free list, against which the migration page
    # is chosen (format.md *Deferral* step 1); it defaults to the allocator's list. `committed` is the
    # committed generation's pages and how many there are; it defaults to `previous`'s. `chains` maps
    # the committed resident records to their overflow chains. A plan with `bytes: false` gives every
    # page its place and encodes none.
    def initialize(codec, snapshot, page_size, allocator, page_ids: {}.compare_by_identity, overflow_ids: {}.compare_by_identity,
                   previous: nil, force_page: false, catalog: nil, committed_free: nil, committed: nil, chains: nil, bytes: true)
      @bytes = bytes
      @chains = chains && RecordChains.new(chains)
      @codec, @page_size, @allocator = codec, page_size, allocator
      @retained, @forced = {}.compare_by_identity, {}.compare_by_identity
      @remap = {}
      committed_free ||= allocator.free
      @migration = previous && !committed_free.empty? && !committed_free.include?(allocator.high_water - 1) ? allocator.high_water - 1 : 0
      @page_ids, @next_page_ids = page_ids, {}.compare_by_identity
      @old_overflow_ids, @overflow_ids = overflow_ids, {}.compare_by_identity
      @committed, committed_live = committed || previous && [previous.fetch(:live_pages), previous[:meta].fetch(:live)]
      # The pages this commit writes or rewrites in place, and the clean subtrees it refers to.
      @live_pages = Set.new
      @kept = {}
      @disk = !previous.nil?
      @capacity = codec.payload_capacity(page_size)
      @body, @assignments, @live = {}, [], 0
      catalog ||= previous && previous[:catalog_tree] ? { tree: previous[:catalog_tree], entries: previous[:catalog_entries], source: previous[:catalog_source] } : nil
      @codec.set_types(snapshot.fetch(:types, []))
      types = snapshot.fetch(:types, []).sort_by { |type| type[:name].b }
      sequences = snapshot.fetch(:sequences, []).sort_by { |sequence| sequence[:name].b }
      collations = snapshot.fetch(:collations, []).sort_by { |collation| collation[:name].b }
      views = snapshot.fetch(:views, []).sort_by { |view| view[:name].b }
      @tables = tables = snapshot.fetch(:tables, [])
      settle_tables(catalog)
      prepare_deferral(tables, catalog && catalog[:tree]) if previous
      written = {}.compare_by_identity
      by_name(@unsettled).each do |table|
        tree = table.key?(:physical_tree) ? table[:physical_tree] : fresh_table_tree(table)
        data_root = write_tree(tree)
        roots = table.fetch(:indexes, []).map do |index|
          if index[:kind] == 'gist'
            operations = @codec.gist_opclasses_for(table, index)
            tree = index.key?(:physical_gist) ? index[:physical_gist] : fresh_gist_tree(table, index, operations)
            write_gist(tree, operations)
          else
            tree = index.key?(:physical_tree) ? index[:physical_tree] : fresh_index_tree(table, index)
            write_tree(tree)
          end
        end
        written[table] = [data_root, roots]
      end
      # v56: the catalog tree is edited once every other tree is allocated, since its table state
      # entries hold their roots (format.md *Catalog*, *Commit*), then planned and written last.
      definitions = snapshot.fetch(:definitions, [])
      @catalog_source = CatalogSource.new([types, sequences, collations, views, definitions], written, @settled)
      @table_catalog = by_name(tables).map { |table| table_entry(table, previous) } if previous
      changed = @catalog_source.changed_states(catalog && catalog[:source])
      @catalog_tree = if changed
        edit_catalog(catalog, state_edits(catalog[:entries], changed), force_page)
      else
        named = by_name(tables)
        roots = named.map { |table| @catalog_source.states[table[:name]] }
        records = @codec.catalog_records(types, sequences, collations, named, roots.map(&:root), roots.map(&:index_roots), views, definitions)
        @catalog_entries = records.to_h
        if catalog
          edit_catalog(catalog, catalog_edits(catalog[:entries]), force_page)
        else
          @catalog_grew = true
          @codec.build_catalog_tree(records, @capacity)
        end
      end
      plan_catalog(catalog && catalog[:tree]) if previous
      @root = write_tree(@catalog_tree)
      @live = @live_pages.size
      if @committed
        replaced = @committed.except(@kept, @settled)
        shared = committed_live - replaced.size
        raise Error.new('XX001', 'invalid live page count') if shared < @kept.size
        @live += shared
        @retired = replaced - @live_pages
      end
      return unless bytes
      @pages = PageBuffer.new(page_size, @allocator.high_water, compact: true)
      @body.each { |page, descriptor| @codec.write_descriptor(@pages, @page_size, page, descriptor) }
      @remap = (codec.remap || {}).reject { |(parent, _), (page, _)| @retired.include?(parent) || @retired.include?(page) } unless @fold
      @retained.each do |node, parent|
        node[:children].each_with_index do |child, slot|
          page = @next_page_ids[child] || @page_ids[child] || child[:page]
          old_child = node[:origin][:children][slot]
          old_page = @page_ids[old_child] || old_child[:page]
          @remap[[parent, slot]] = [page, codec.encrypted? ? codec.tag_of(page) : nil] if page != old_page
        end
      end
    end

    def page_count = @allocator.high_water

    # The page of each node this commit wrote, and of each interior it kept in place.
    def written_page(node) = @next_page_ids[node]

    # Whether the table is the committed one.
    def settled?(name) = @settled.key?(name)

    # Whether a committed page still roots an unchanged subtree. Not asked of the tables that are settled.
    def kept?(page) = @kept.key?(page)

    # Bring the resident nodes' pages and chains up to date.
    def adopt(page_ids, overflow_ids)
      @committed.walked.each do |node|
        page_ids.delete(node)
        overflow_ids.delete(node)
      end
      @chains&.adopt(@committed.walked)
      page_ids.merge!(@next_page_ids)
      overflow_ids.merge!(@overflow_ids)
    end

    # The repair exemption of a storage limit (memory.md §8.3): the commit frees records or replaces
    # definitions, and stores no new version of either. `committed` are the committed tables. Asked
    # only of a commit over its limit.
    def repairs?(committed)
      return false if @catalog_grew
      previous = committed.to_h { |table| [table[:name], table] }
      @tables.none? { |table| stages_records?(previous[table[:name]], table) }
    end

    # Every live page, for a full rebuild of the free list.
    def all_live_pages = @committed ? @live_pages + (@committed.to_set - @retired) : @live_pages

    private

    def page_of(node) = @page_ids[node] || node[:page]

    # Tells the tables that are the committed ones, whose trees need not be read, from the others. With the fold of
    # the deferred pointers a commit may write any tree.
    def settle_tables(catalog)
      states = catalog&.dig(:source)&.states || {}
      @settled = {}
      @unsettled = @tables.reject do |table|
        state = states[table[:name]]
        @settled[table[:name]] = state if state&.table.equal?(table)
      end
    end

    def by_name(tables) = tables.sort_by { |table| table[:name].b }

    # A table's entry as a reader of the committed file has it.
    def table_entry(table, previous)
      return previous[:table_sources].fetch(table[:name]) if @settled.key?(table[:name])
      state = @catalog_source.states[table[:name]]
      return committed_entry(table, state.root, state.index_roots) unless table[:encoding]
      table[:encoding].committed([state.root, *state.index_roots]) { |earlier| committed_entry(table, state.root, state.index_roots, earlier) }
    end

    # Whether a table's trees hold a record that the committed ones do not. A GiST entry is new only
    # beside a new row, unless the index was built again.
    def stages_records?(committed, table)
      return !table[:rows].empty? unless committed && table.key?(:physical_tree)
      indexes = table.fetch(:indexes, [])
      return true if table[:rebuild_generation] != committed[:rebuild_generation] && !table[:rows].empty? && !indexes.empty?
      return true if new_record?(tree_of(committed), table[:physical_tree])
      previous = committed.fetch(:indexes, []).to_h { |index| [index[:name], index] }
      indexes.any? do |index|
        index[:kind] != 'gist' && new_record?(previous[index[:name]] && tree_of(previous[index[:name]]), index[:physical_tree])
      end
    end

    def tree_of(entry)
      return entry[:rows].tree if entry[:rows].is_a?(PagedRows)
      entry.key?(:physical_tree) ? entry[:physical_tree] : entry.dig(:tree_profile, :tree)
    end

    def new_record?(committed, node)
      return false if node.nil? || page_of(node)
      return node[:children].any? { |child| new_record?(committed, child) } unless node[:children].empty?
      node[:recs].any? { |record| !held_record?(committed, record) }
    end

    # Whether the committed tree holds `record`: the same object, or, where it is read from its page,
    # the same values.
    def held_record?(node, record)
      return false unless node
      node = node[:children][@codec.child_slot(node, record.key)] until node[:children].empty?
      slot = node[:keys].bsearch_index { |key| key >= record.key }
      return false unless slot && node[:keys][slot] == record.key
      old = node[:recs][slot]
      return old.equal?(record) if node.is_a?(Hash)
      stored = ->(value) { value.is_a?(StoredValue) ? value.stored_bytes : value }
      old.row.map(&stored) == record.row.map(&stored)
    end

    # `earlier` is the entry of a commit with the same definition.
    def committed_entry(table, data_root, roots, earlier = nil)
      if earlier
        indexes = earlier[:indexes].each_with_index.map { |index, position| index.merge(root_page: roots[position]) }
        metadata = earlier.merge(root_data_page: data_root, row_count: table[:row_count] || table[:rows].length, indexes: indexes)
        metadata[:statistics] = table[:statistics] if table[:statistics]
        return metadata
      end
      metadata, = @codec.table_entry_round_trip(table, data_root, roots, table[:row_count] || table[:rows].length)
      metadata[:columns] = @codec.leaf_table_cols(metadata.merge(columns: @codec.erase_domain_columns(metadata[:columns])))
      fixed_key = @codec.tree_fixed_key?(metadata)
      metadata[:columns].each { |c| c[:tree_fixed_key] = fixed_key }
      metadata[:statistics] = table[:statistics] if table[:statistics]
      metadata
    end

    # The edits of a commit that changed only table states, and the entries it leaves.
    def state_edits(old, names)
      ops = names.map do |name|
        state = @catalog_source.states[name]
        [@codec.cat_key(FileFormat::CAT_STATE, name), @codec.table_state_body(state.root, state.rows, state.index_roots)]
      end
      ops.sort_by!(&:first)
      @catalog_entries = old.merge(ops.to_h)
      ops
    end

    # Commit step 1 of format.md *Catalog*: each committed key the new catalog lacks, with nil, and each
    # entry whose body bytes differ, in ascending key order.
    def catalog_edits(old)
      wanted = @catalog_entries
      (old.keys | wanted.keys).sort.filter_map do |key|
        body = wanted[key]
        [key, body] if old[key] != body
      end
    end

    # Commit steps 1–2 of format.md *Catalog*: delete or put each entry of `ops`; then, when the commit must
    # write a page and has no tree page to write, put the database entry unchanged. With no committed
    # catalog (a fresh store) the tree is built from scratch instead.
    def edit_catalog(catalog, ops, force_page)
      old = catalog[:entries]
      # The storage limit's repair exemption (memory.md §8.3): the edits add no entry and lengthen no body.
      @catalog_grew = ops.any? { |key, body| body && (old[key].nil? || body.bytesize > old[key].bytesize) }
      tree = catalog[:tree]
      ops.each do |key, body|
        tree = if body.nil?
                 @codec.delete_tree_key(tree, key, @capacity)
               else
                 @codec.grow_root(@codec.put_tree_key(tree, key, @codec.catalog_record(key, body, @capacity), @capacity), @capacity)
               end
      end
      if force_page && ops.empty? && @body.empty?
        record = @codec.catalog_record(FileFormat::DATABASE_KEY, old.fetch(FileFormat::DATABASE_KEY), @capacity)
        tree = @codec.grow_root(@codec.put_tree_key(tree, FileFormat::DATABASE_KEY, record, @capacity), @capacity)
      end
      tree
    end

    # format.md *Deferral* steps 5–7: the catalog tree is planned after its edit. Step 5 writes the
    # clean catalog node at the migration page M fresh when a lower page can take it; step 6 retains
    # the catalog's dirty interiors by the ordinary rule; step 7 retains none of them when that would
    # take the remap list past its capacity.
    def plan_catalog(committed)
      migrate_catalog
      return if @fold

      retained = {}.compare_by_identity
      kept = Set.new
      visit = lambda do |node|
        next if node.nil? || node[:children].empty?
        if (page = page_of(node))
          kept.add(page)
        else
          origin = node[:origin]
          if origin && origin[:keys] == node[:keys]
            old_page = page_of(origin)
            if old_page && old_page != @migration
              retained[node] = old_page
              kept.add(old_page)
            end
          end
        end
        node[:children].each { |child| visit.call(child) }
      end
      visit.call(@catalog_tree)
      # The committed catalog interiors this commit retires: their entries leave E.
      retired = Set.new
      walk = lambda do |node|
        next if node.nil? || node[:children].empty?
        page = page_of(node)
        retired.add(page) if page && !kept.include?(page)
        node[:children].each { |child| walk.call(child) }
      end
      walk.call(committed)
      keys = @deferral_keys.reject { |parent, _| retired.include?(parent) }.to_set
      retained.each do |node, parent|
        node[:children].each_with_index do |child, slot|
          old = node[:origin][:children][slot]
          page = page_of(child) || retained[child]
          keys.add([parent, slot]) if page.nil? || page != page_of(old)
        end
      end
      return if keys.length > @codec.remap_capacity(@page_size)

      @retained.merge!(retained)
    end

    # Step 5: the clean catalog node at M, when the allocator's next page is below M, is written fresh
    # with its content unchanged. An interior is copied as a node that replaces no page (it is not
    # retained); a leaf has its first entry put with the record it holds. Each ancestor is a copy that
    # may still keep its page.
    def migrate_catalog
      m = @migration
      return if m.zero? || @catalog_tree.nil?
      following = @allocator.remaining.first || @allocator.high_water
      return unless following < m

      leaf = nil
      move = lambda do |node|
        if page_of(node) == m
          if node[:children].empty?
            leaf = node
            return nil
          end
          return { keys: node[:keys], recs: [], children: node[:children] }
        end
        node[:children].each_with_index do |child, slot|
          copy = move.call(child)
          return nil if leaf
          next unless copy

          children = node[:children].dup
          children[slot] = copy
          return { keys: node[:keys], recs: [], children: children, origin: node[:origin] || (node if node[:page]) }
        end
        nil
      end
      copy = move.call(@catalog_tree)
      if copy
        @catalog_tree = copy
      elsif leaf
        key, record = leaf[:keys][0], leaf[:recs][0]
        @catalog_tree = @codec.grow_root(@codec.put_tree_key(@catalog_tree, key, record, @capacity), @capacity)
      end
    end

    # The committed interior pages that no node of the new `roots` is or stays on.
    def replaced_interiors(roots)
      kept = @retained.values.to_h { |page| [page, true] }
      clean = {}
      visit = lambda do |node|
        page = page_of(node)
        next clean[page] = true if page
        node[:children].each { |child| visit.call(child) }
      end
      roots.each { |root| visit.call(root) }
      gone = Set.new
      walk = lambda do |node|
        page = page_of(node)
        next if node[:children].empty? || clean.key?(page)
        gone.add(page) unless kept.key?(page)
        node[:children].each { |child| walk.call(child) }
      end
      @committed.data_roots(@settled).each { |root| walk.call(root) }
      gone
    end

    # Decide retention and the exact entry count before allocating. Origins
    # name the persisted one-for-one predecessor, never a chain of edits.
    def prepare_deferral(tables, catalog_root)
      roots = tree_roots(@unsettled)
      visit = lambda do |node|
        next if node[:children].empty? || page_of(node)
        origin = node[:origin]
        if origin && origin[:keys] == node[:keys]
          old_page = page_of(origin)
          @retained[node] = old_page if old_page && old_page != @migration
        end
        node[:children].each { |child| visit.call(child) }
      end
      roots.each { |root| visit.call(root) }
      # v56: the catalog tree is not yet edited; the entries its committed interiors key stay in E.
      gone = replaced_interiors(roots)
      keys = (@codec.remap || {}).keys.reject { |parent, _| gone.include?(parent) }.to_set
      @retained.each do |node, parent|
        node[:children].each_with_index do |child, slot|
          old = node[:origin][:children][slot]
          old_page = @page_ids[old] || old[:page]
          page = @page_ids[child] || child[:page] || @retained[child]
          keys.add([parent, slot]) if page.nil? || page != old_page
        end
      end
      @deferral_keys = keys
      return if keys.length <= @codec.remap_capacity(@page_size)
      @fold = true
      @retained.clear
      stale = (@codec.remap || {}).keys.map(&:first).to_set
      force = lambda do |node|
        next false if node[:children].empty?
        child_changed = node[:children].map { |child| force.call(child) }.any?
        page = @page_ids[node] || node[:page]
        changed = child_changed || stale.include?(page)
        @forced[node] = true if changed
        changed
      end
      tree_roots(tables).each { |root| force.call(root) }
      force.call(catalog_root) if catalog_root
      settle_tables(nil)
    end

    def tree_roots(tables)
      tables.flat_map do |table|
        [table[:physical_tree]] + table.fetch(:indexes, []).reject { |index| index[:kind] == 'gist' }.map { |index| index[:physical_tree] }
      end.compact
    end

    def fresh_table_tree(table)
      pairs = @codec.table_entries(table).map do |key, row|
        forms, comps, size = @codec.plan_record(table, key, row, @capacity)
        [key, LeafRecord.new(key, row, table, forms, comps, size, @codec.cap_tag(@capacity))]
      end
      @codec.build_tree(pairs, @capacity)
    end

    def fresh_index_tree(table, index)
      pairs = index[:kind] == 'gin' ? @codec.gin_index_entries(table, index) : @codec.index_entries(table, index)
      @codec.build_tree(pairs, @capacity)
    end

    def fresh_gist_tree(table, index, operations)
      entries = @codec.table_entries(table).filter_map do |key, row|
        next unless @codec.index_admits?(index, row)
        bound = @codec.gist_leaf_bound(operations, row, index[:cols])
        [bound, key] if bound
      end
      @codec.gist_build(operations, entries, @capacity)
    end

    def write_tree(node)
      return 0 unless node
      if !@forced[node] && (page = @page_ids[node] || node[:page])
        @kept[page] = node
        return page
      end
      children = node[:children].map { |child| write_tree(child) }
      if (page = @retained[node])
        @next_page_ids[node] = page
        @live_pages.add(page)
        return page
      end
      if children.empty?
        overflow = {}
        kept = []
        retain = ->(reference) { kept.concat(reference.each_overflow_page.to_a) }
        @chains&.kept_pages&.clear
        if @bytes
          payload = @codec.emit_leaf_pax(node, @capacity, -> { @allocator.allocate }, overflow, retain: retain, chains: @chains)
        else
          place_chains(node, overflow)
        end
        kept.concat(@chains.kept_pages) if @chains
        unless kept.all? { |id| @live_pages.add?(id) }
          raise Error.new('XX001', 'overflow chain belongs to multiple records')
        end
        overflow.each do |id, descriptor|
          @body[id] = descriptor
          @live_pages.add(id)
        end
        @overflow_ids[node] = (kept + overflow.keys).freeze
        kind = FileFormat::PAGE_LEAF
      else
        kind = FileFormat::PAGE_INTERIOR
        payload = @codec.emit_interior(node[:keys], children) if @bytes
      end
      # Incremental commits allocate a dirty leaf after its fresh chains. The
      # separate from-scratch writer allocates the leaf first, as the golden
      # image contract requires.
      page = @allocator.allocate
      @assignments << [node, page]
      @next_page_ids[node] = page
      @live_pages.add(page)
      put_body(page, kind, node[:keys].length, payload)
      page
    end

    def put_body(page, kind, count, payload)
      return @body[page] = true unless @bytes
      @codec.page_out(@body, @page_size, page, kind, count, payload)
    end

    # The overflow chains of a leaf whose bytes are not written, allocated as emit_leaf_pax does.
    def place_chains(node, overflow)
      return if node[:inline]
      # The leaf's next version takes the mark along (PersistentTrees#edited_leaf).
      node[:inline] = true if node.is_a?(Hash) && node[:recs].all?(&:inline?)
      slab = @codec.chain_capacity(@capacity)
      node[:recs].each do |record|
        next if record.inline?
        record.forms.each_with_index do |form, column|
          next unless form == :external || form == :external_comp
          value = record.row[column]
          length = if form == :external_comp then record.comps[column].bytesize
                   elsif value.is_a?(StoredValue) then value.stored_length
                   else @codec.value_payload(record.table[:columns][column][:type], value).bytesize
                   end
          @chains.place(record, column, value, -> { @allocator.allocate }) do |chain, allocate|
            ((length + slab - 1) / slab).times { overflow[allocate.call] = true } unless chain
          end
        end
      end
    end

    def write_gist(node, operations)
      return 0 unless node
      if (page = @page_ids[node] || node[:page])
        retain_gist(page, node)
        return page
      end
      # Decide each child first: its page takes part in the parent's comparison.
      children = node[:leaf] ? [] : node[:children].map { |_, child| write_gist(child, operations) }
      kind = node[:leaf] ? FileFormat::PAGE_GIST_LEAF : FileFormat::PAGE_GIST_INTERIOR
      count = (node[:leaf] ? node[:entries] : children).length
      if @disk && (origin = node[:origin])
        stored = origin.pool.page(origin.page)
        # A page read in the plaintext shape carries no tags, and a kept child keeps its tag.
        if stored[:type] == kind && stored[:item_count] == count &&
           stored[:payload].start_with?(@codec.gist_payload(operations, node, children.map { |page| [page].pack('N') }))
          retain_gist(origin.page, origin)
          return origin.page
        end
      end
      payload = @codec.gist_payload(operations, node, children.map { |page| @codec.pointer(page) })
      raise Error.new('0A000', 'GiST page exceeds capacity') if payload.bytesize > @capacity
      page = @allocator.allocate
      @assignments << [node, page]
      @next_page_ids[node] = page
      @live_pages.add(page)
      put_body(page, kind, count, payload)
      page
    end

    def retain_gist(page, node)
      raise Error.new('XX001', 'GiST indexes share a page') if @kept.key?(page)
      @kept[page] = node
    end
  end
end
