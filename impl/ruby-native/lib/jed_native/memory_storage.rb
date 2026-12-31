# frozen_string_literal: true

require_relative 'commit_plan'
require_relative 'free_list_plan'

module JedNative
  # The in-memory host gives its trees the pages a file would, which its limits and its reported size
  # count. Its nodes stay resident, so it keeps no page's bytes and writes them only when asked for
  # them. Its free list stays in RAM, so it has no free-list or manifest pages and no durability
  # barrier. Each commit lists the pages it orphans, and later commits reuse them
  # (incremental-reclaim.md §10).
  class MemoryStorage
    attr_reader :page_size, :page_count, :state, :root, :version, :live, :generations
    # The storage signature of `state`, or nil before the first commit.
    attr_reader :signature

    # `meta`: the meta of an image that a file could have written. Such an image has a free-list chain and
    # manifest pages, which the first commit orphans, and dead pages that no list names.
    def initialize(codec, page_size: 8192, image: nil, state: nil, version: 0, meta: {}, free_pages: [])
      @codec, @page_size = codec, page_size
      image ||= codec.build_image([], [], [], page_size)
      # The bytes of a file may end with preallocated pages, which its meta does not count. The root is
      # the image's until a commit moves it.
      @page_count, @root = codec.select_meta(image, page_size).values_at(:page_count, :root_page)
      # The free pages are the base, which a commit may reuse, and one generation for each commit whose
      # orphans a reader may still see. @listed holds the pages of both.
      @base, @generations, @listed = free_pages.sort, [], free_pages.to_set
      @image_pages = (meta[:free_chain] || []) + (meta[:manifest_pages] || [])
      reader = codec.reader
      @catalog = reader.load_catalog_tree(LeafPool.new(reader, image, page_size, @page_count), @root)
      @catalog = { tree: @catalog[:tree], entries: @catalog[:entries].to_h }
      @page_ids, @overflow_ids, @chains = {}.compare_by_identity, {}.compare_by_identity, {}.compare_by_identity
      @version = version
      @state = state || { tables: [], types: [], sequences: [], views: [], collations: [], definitions: [] }
      @live = meta[:live] || @page_count - @codec.first_body
    end

    # Plans a commit, before any page is written. The generations up to version `merge` are ones that no
    # reader needs. `name` names the domain in the error of its storage limit.
    def prepare(state, merge:, limit: 0, name: 'main')
      merge_generations(merge)
      plan = CommitPlan.new(@codec, state, @page_size, PageAllocator.new(@page_count, @base), page_ids: @page_ids, overflow_ids: @overflow_ids,
                            chains: @chains, catalog: @catalog, committed: [live_pages, @live], bytes: false)
      unless fits?(plan, limit) || plan.repairs?(@state[:tables])
        raise Error.new('54P06', "storage of database #{name.inspect} exceeded the limit of #{limit} bytes")
      end
      # Only a corrupt image has a free list that names a live page.
      if (plan.retired.to_a + @image_pages).any? { |page| @listed.include?(page) }
        raise Error.new('XX001', 'a referenced page is on the free list')
      end
      plan
    end

    # Adopts a prepared commit whose root is now the committed one. `quiet`: no reader holds an older one.
    def adopt(plan, state, signature, quiet: true)
      rebuild = leaks_due?
      @page_count, @root, @live = plan.page_count, plan.root, plan.live
      remaining = plan.allocator.remaining
      @base.first(@base.length - remaining.length).each { |page| @listed.delete(page) }
      @base = remaining
      plan.adopt(@page_ids, @overflow_ids)
      @catalog = { tree: plan.catalog_tree, entries: plan.catalog_entries, source: plan.catalog_source }
      @state, @signature = state, signature
      @version += 1
      orphans = plan.retired.to_a.concat(@image_pages)
      @image_pages = []
      unless orphans.empty?
        @generations << [@version, orphans]
        @listed.merge(orphans)
      end
      rebuild_free_list if rebuild && quiet
    end

    def live_pages = LivePages.new(@state[:tables], @catalog[:tree], page_ids: @page_ids, overflow_ids: @overflow_ids)

    # Every free page, in order.
    def free_pages = @listed.sort

    # The dead pages that no list names. Only an image read from the bytes of a file has any.
    def leaked = @page_count - @codec.first_body - @listed.length - @live - @image_pages.length

    # The bytes of the committed pages, by page.
    def pages
      buffer = PageBuffer.new(@page_size, @page_count, compact: true)
      @codec.set_types(@state.fetch(:types, []))
      write_node(buffer, @catalog[:tree])
      @state[:tables].each do |table|
        write_node(buffer, table[:physical_tree])
        table.fetch(:indexes, []).each do |index|
          next write_node(buffer, index[:physical_tree]) unless index[:kind] == 'gist'
          write_gist_node(buffer, index[:physical_gist], @codec.gist_opclasses_for(table, index))
        end
      end
      buffer.pages
    end

    private

    # The chains of the committed records, written again on the pages they have.
    WrittenChains = Struct.new(:committed) do
      def place(record, column, value, _alloc)
        pages = committed.dig(record, column) || value.each_overflow_page.to_a
        yield nil, pages.dup.method(:shift)
      end
    end

    def page_of(node) = @page_ids[node] || node[:page]

    def write_node(buffer, node)
      return unless node
      node[:children].each { |child| write_node(buffer, child) }
      body = {}
      kind, payload = if node[:children].empty?
        [FileFormat::PAGE_LEAF, @codec.emit_leaf_pax(node, @codec.payload_capacity(@page_size), nil, body, chains: WrittenChains.new(@chains))]
      else
        [FileFormat::PAGE_INTERIOR, @codec.emit_interior(node[:keys], node[:children].map { |child| page_of(child) })]
      end
      @codec.page_out(body, @page_size, page_of(node), kind, node[:keys].length, payload)
      body.each { |page, descriptor| @codec.write_descriptor(buffer, @page_size, page, descriptor) }
    end

    def write_gist_node(buffer, node, operations)
      return unless node
      children = node[:leaf] ? [] : node[:children].map(&:last)
      children.each { |child| write_gist_node(buffer, child, operations) }
      body = {}
      payload = @codec.gist_payload(operations, node, children.map { |child| @codec.pointer(page_of(child)) })
      @codec.page_out(body, @page_size, page_of(node), node[:leaf] ? FileFormat::PAGE_GIST_LEAF : FileFormat::PAGE_GIST_INTERIOR,
                      (node[:leaf] ? node[:entries] : children).length, payload)
      body.each { |page, descriptor| @codec.write_descriptor(buffer, @page_size, page, descriptor) }
    end

    def merge_generations(version)
      merged = @generations.take_while { |generation, _| generation <= version }
      return if merged.empty?
      @generations.shift(merged.length)
      @base = @base.dup.concat(*merged.map(&:last)).sort!
    end

    def leaks_due? = leaked > Reclamation::COMPACT_MIN_PAGES && leaked * Reclamation::LEAK_DEN > @live

    def rebuild_free_list
      reached = live_pages.to_set
      @base = (@codec.first_body...@page_count).reject { |page| reached.include?(page) }
      @generations, @listed, @live = [], @base.to_set, reached.length
    end

    def fits?(plan, limit)
      limit <= 0 || plan.page_count <= @page_count || plan.page_count * @page_size <= limit
    end
  end
end
