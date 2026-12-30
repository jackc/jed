# frozen_string_literal: true

require_relative 'commit_plan'
require_relative 'free_list_plan'

module JedNative
  # The in-memory host stores the same packed pages. Its free list stays in RAM,
  # so it emits no free-list or manifest pages and has no durability barrier.
  # Each commit lists the pages it orphans, and later commits reuse them
  # (incremental-reclaim.md §10).
  class MemoryStorage
    attr_reader :page_size, :page_count, :state, :root, :version, :live, :generations

    # `meta`: the meta of an image that a file could have written. Such an image has a free-list chain and
    # manifest pages, which the first commit orphans, and dead pages that no list names.
    def initialize(codec, page_size: 8192, image: nil, state: nil, version: 0, meta: {}, free_pages: [])
      @codec, @page_size = codec, page_size
      image ||= codec.build_image([], [], [], page_size)
      @pages = PendingPages.new(page_size)
      # The bytes of a file may end with preallocated pages, which its meta does not count. The root is
      # the image's until a commit moves it.
      @page_count, @root = codec.select_meta(image, page_size).values_at(:page_count, :root_page)
      @page_count.times { |page| @pages[page] = image.byteslice(page * page_size, page_size) }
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
                            chains: @chains, catalog: @catalog, committed: [live_pages, @live])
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
    def adopt(plan, state, quiet: true)
      rebuild = leaks_due?
      @pages.merge!(plan.pages.pages)
      @page_count, @root, @live = plan.pages.page_count, plan.root, plan.live
      remaining = plan.allocator.remaining
      @base.first(@base.length - remaining.length).each { |page| @listed.delete(page) }
      @base = remaining
      plan.adopt(@page_ids, @overflow_ids)
      @catalog = { tree: plan.catalog_tree, entries: plan.catalog_entries }
      @state = state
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

    private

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
      limit <= 0 || plan.pages.page_count <= @page_count || plan.pages.page_count * @page_size <= limit
    end
  end
end
