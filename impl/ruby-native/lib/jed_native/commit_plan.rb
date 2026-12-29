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

  # Encoding is a preparation step: neither the file nor a node's committed page
  # identity changes until every page and manifest has been validated and synced.
  class CommitPlan
    attr_reader :previous_live_pages, :new_gist_pages, :retained_gist
    attr_reader :pages, :root, :live, :allocator, :assignments, :live_pages, :overflow_ids, :table_catalog, :remap,
                :catalog_tree, :catalog_entries, :catalog_grew

    # `catalog` is the committed catalog tree and its entries ({ tree:, entries: key => body }); it
    # defaults to `previous`'s. `force_page`: the commit must write a page (a relaxed commit, or a
    # page client's), so with no tree page to write it puts the database entry (format.md *Catalog*,
    # *Commit* step 2). `committed_free` is the committed free list, against which the migration page
    # is chosen (format.md *Deferral* step 1); it defaults to the allocator's list.
    def initialize(codec, snapshot, page_size, allocator, page_ids: {}.compare_by_identity, overflow_ids: {}.compare_by_identity,
                   previous: nil, force_page: false, catalog: nil, committed_free: nil)
      @codec, @page_size, @allocator = codec, page_size, allocator
      @retained, @forced = {}.compare_by_identity, {}.compare_by_identity
      @remap = {}
      committed_free ||= allocator.free
      @migration = previous && !committed_free.empty? && !committed_free.include?(allocator.high_water - 1) ? allocator.high_water - 1 : 0
      @page_ids, @next_page_ids = page_ids, {}.compare_by_identity
      @old_overflow_ids, @overflow_ids = overflow_ids, {}.compare_by_identity
      @live_pages = Set.new
      @new_gist_pages = Set.new
      @retained_gist = {}
      @disk = !previous.nil?
      @capacity = codec.payload_capacity(page_size)
      @body, @assignments, @live = {}, [], 0
      catalog ||= previous && previous[:catalog_tree] ? { tree: previous[:catalog_tree], entries: previous[:catalog_entries] } : nil
      @codec.set_types(snapshot.fetch(:types, []))
      types = snapshot.fetch(:types, []).sort_by { |type| type[:name].b }
      sequences = snapshot.fetch(:sequences, []).sort_by { |sequence| sequence[:name].b }
      collations = snapshot.fetch(:collations, []).sort_by { |collation| collation[:name].b }
      views = snapshot.fetch(:views, []).sort_by { |view| view[:name].b }
      tables = snapshot.fetch(:tables, []).sort_by { |table| table[:name].b }
      @table_catalog = []
      prepare_deferral(tables, catalog && catalog[:tree]) if previous
      data_roots = []
      index_roots = []
      tables.each do |table|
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
        data_roots << data_root
        index_roots << roots
        metadata, = @codec.table_entry_round_trip(table, data_root, roots, table[:row_count] || table[:rows].length)
        metadata[:columns] = @codec.leaf_table_cols(metadata.merge(columns: @codec.erase_domain_columns(metadata[:columns])))
        fixed_key = @codec.tree_fixed_key?(metadata)
        metadata[:columns].each { |c| c[:tree_fixed_key] = fixed_key }
        metadata[:statistics] = table[:statistics] if table[:statistics]
        @table_catalog << metadata
      end
      # v56: the catalog tree is edited once every other tree is allocated, since its table state
      # entries hold their roots (format.md *Catalog*, *Commit*), then planned and written last.
      records = @codec.catalog_records(types, sequences, collations, tables, data_roots, index_roots, views, snapshot.fetch(:definitions, []))
      @catalog_entries = records.to_h
      @catalog_tree = edit_catalog(catalog, records, force_page)
      plan_catalog(catalog && catalog[:tree]) if previous
      @root = write_tree(@catalog_tree)
      if previous && !@retained_gist.empty?
        @previous_live_pages = previous.fetch(:live_pages).except_gist(@retained_gist)
        shared = previous[:meta].fetch(:live) - @previous_live_pages.size
        raise Error.new('XX001', 'invalid GiST live count') if shared < @retained_gist.size
        @live += shared
      end
      @pages = PageBuffer.new(page_size, @allocator.high_water, compact: true)
      @body.each { |page, descriptor| @codec.write_descriptor(@pages, @page_size, page, descriptor) }
      @remap = (codec.remap || {}).select { |(parent, _), (page, _)| @live_pages.include?(parent) && @live_pages.include?(page) } unless @fold
      @retained.each do |node, parent|
        node[:children].each_with_index do |child, slot|
          page = @next_page_ids[child] || @page_ids[child] || child[:page]
          old_child = node[:origin][:children][slot]
          old_page = @page_ids[old_child] || old_child[:page]
          @remap[[parent, slot]] = [page, codec.encrypted? ? codec.tag_of(page) : nil] if page != old_page
        end
      end
    end

    def adopt
      @next_page_ids
    end

    # Full free-list rebuilds also need the pages below retained roots.
    def all_live_pages
      return @live_pages if @retained_gist.empty?
      DeferredLivePages.new(@live_pages, [], @retained_gist.values)
    end

    private

    def page_of(node) = @page_ids[node] || node[:page]

    # Commit steps 1–2 of format.md *Catalog*: delete each committed key the new catalog lacks and put
    # each entry whose body bytes differ, together in ascending key order; then, when the commit must
    # write a page and has no tree page to write, put the database entry unchanged. With no committed
    # catalog (a fresh store) the tree is built from scratch.
    def edit_catalog(catalog, records, force_page)
      unless catalog
        @catalog_grew = true
        return @codec.build_catalog_tree(records, @capacity)
      end
      old = catalog[:entries]
      wanted = @catalog_entries
      ops = []
      (old.keys | wanted.keys).sort.each do |key|
        body = wanted[key]
        if body.nil?
          ops << [key, nil]
        elsif old[key] != body
          ops << [key, body]
        end
      end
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

    # Decide retention and the exact entry count before allocating. Origins
    # name the persisted one-for-one predecessor, never a chain of edits.
    def prepare_deferral(tables, catalog_root)
      roots = tables.flat_map do |table|
        [table[:physical_tree]] + table.fetch(:indexes, []).reject { |index| index[:kind] == 'gist' }.map { |index| index[:physical_tree] }
      end.compact
      parents = Set.new
      visit = lambda do |node|
        next if node[:children].empty?
        page = @page_ids[node] || node[:page]
        origin = node[:origin]
        if !page && origin && origin[:keys] == node[:keys]
          old_page = @page_ids[origin] || origin[:page]
          @retained[node] = old_page if old_page && old_page != @migration
        end
        parents.add(page || @retained[node]) if page || @retained[node]
        node[:children].each { |child| visit.call(child) }
      end
      roots.each { |root| visit.call(root) }
      # v56: the catalog tree is not yet edited; the entries its committed interiors key stay in E.
      visit.call(catalog_root) if catalog_root
      keys = (@codec.remap || {}).keys.select { |parent, _| parents.include?(parent) }.to_set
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
      roots.each { |root| force.call(root) }
      force.call(catalog_root) if catalog_root
    end

    def fresh_table_tree(table)
      pairs = @codec.table_entries(table).map do |key, row|
        forms, comps, size = @codec.plan_record(table, key, row, @capacity)
        [key, { key: key, row: row, table: table, forms: forms, comps: comps, size: size, pointer_tag: (@codec.cap_tag(@capacity)) }]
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
        @live += remember_tree(node)
        return page
      end
      children = node[:children].map { |child| write_tree(child) }
      if (page = @retained[node])
        @next_page_ids[node] = page
        @live_pages.add(page)
        @live += 1
        return page
      end
      if children.empty?
        overflow = {}
        kept = []
        retain = lambda do |reference|
          reference.each_overflow_page do |id|
            raise Error.new('XX001', 'overflow chain belongs to multiple records') unless @live_pages.add?(id)
            kept << id
          end
        end
        payload = @codec.emit_leaf_pax(node, @capacity, -> { @allocator.allocate }, overflow, retain: retain)
        overflow.each do |id, descriptor|
          @body[id] = descriptor
          @live_pages.add(id)
        end
        @overflow_ids[node] = (kept + overflow.keys).freeze
        @live += kept.length + overflow.length
        kind = FileFormat::PAGE_LEAF
      else
        kind = FileFormat::PAGE_INTERIOR
        payload = @codec.emit_interior(node[:keys], children)
      end
      # Incremental commits allocate a dirty leaf after its fresh chains. The
      # separate from-scratch writer allocates the leaf first, as the golden
      # image contract requires.
      page = @allocator.allocate
      @assignments << [node, page]
      @next_page_ids[node] = page
      @overflow_ids[page] = @overflow_ids[node] if children.empty?
      @live_pages.add(page)
      @live += 1
      @codec.page_out(@body, @page_size, page, kind, node[:keys].length, payload)
      page
    end

    def write_gist(node, operations)
      return 0 unless node
      if (page = @page_ids[node] || node[:page])
        if @disk
          retain_gist(page, node)
        else
          @live += remember_tree(node, gist: true)
        end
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
      @new_gist_pages.add(page)
      @codec.page_out(@body, @page_size, page, kind, count, payload)
      @live += 1
      page
    end

    def retain_gist(page, node)
      raise Error.new('XX001', 'GiST indexes share a page') if @retained_gist.key?(page)
      @retained_gist[page] = node
    end

    def remember_tree(node, gist: false)
      page = @page_ids[node] || node[:page]
      if gist && node.is_a?(PagedGistNode)
        retain_gist(page, node)
        return 0
      end
      @next_page_ids[node] = page if page
      @live_pages.add(page) if page
      children = gist ? (node[:leaf] ? [] : node[:children].map(&:last)) : node[:children]
      count = page ? 1 : 0
      if !gist && children.empty?
        cache_key = node.is_a?(PagedLeaf) ? page : node
        overflow = @old_overflow_ids[cache_key] || @old_overflow_ids[node] || node[:overflow_pages] || []
        overflow = overflow.freeze
        @overflow_ids[cache_key] = overflow
        @live_pages.merge(overflow)
        count += overflow.length
      end
      children.each { |child| count += remember_tree(child, gist: gist) }
      count
    end
  end
end
