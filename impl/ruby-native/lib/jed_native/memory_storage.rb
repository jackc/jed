# frozen_string_literal: true

require_relative 'commit_plan'
require_relative 'free_list_plan'

module JedNative
  # The in-memory host stores the same packed pages. Its free list stays in RAM,
  # so it emits no free-list or manifest pages and has no durability barrier.
  class MemoryStorage
    attr_reader :page_size, :page_count, :state, :root, :version

    def initialize(codec, page_size: 8192, image: nil, state: nil, version: nil)
      @codec, @page_size = codec, page_size
      image ||= codec.build_image([], [], [], page_size)
      @pages = PendingPages.new(page_size)
      @page_count = image.bytesize / page_size
      # The catalog root, for the integrity check: the image's meta names it until a commit moves it.
      @root = (codec.select_meta(image, page_size)[:root_page] rescue FileFormat::ROOT_PAGE)
      @page_count.times { |page| @pages[page] = image.byteslice(page * page_size, page_size) }
      @free = state ? state.fetch(:free_pages, []) : []
      @last_written = []
      @live_at_compaction = @page_count - @free.length
      reader = codec.reader
      @catalog = reader.load_catalog_tree(LeafPool.new(reader, image, page_size, @page_count), @root)
      @catalog = { tree: @catalog[:tree], entries: @catalog[:entries].to_h }
      @page_ids, @overflow_ids = {}.compare_by_identity, {}.compare_by_identity
      @version = version || state&.dig(:meta, :txid) || 0
      @state = state || { tables: [], types: [], sequences: [], views: [], collations: [], definitions: [] }
      @live = state&.dig(:meta, :live)
      @free_version = 0
    end

    # `oldest` is the oldest version a reader pins, nil when none gates this domain. The free list
    # may be reused once no reader is older than the version it was computed at (transactions.md §8).
    # `compact`: the committed root is the only one read, so an over-limit commit may reclaim.
    def prepare(state, limit: 0, oldest: nil, compact: true, version: 0, stages_rows: -> { true })
      plan = build(state, reuse: oldest.nil? || oldest >= @free_version)
      unless fits?(plan, limit)
        reached = live_pages.to_set | @last_written.to_set
        free = compact ? (2...@page_count).reject { |page| reached.include?(page) } : @free
        if free.length > @free.length
          @free, @free_version = free, version
          @live_at_compaction = reached.length
          plan = build(state, reuse: true)
        end
        # The repair exemption (memory.md §8.3): no record version staged and no catalog entry added or
        # lengthened, judged against the committed catalog.
        unless fits?(plan, limit) || !plan.catalog_grew && !stages_rows.call
          raise Error.new('54P06', 'database storage limit exceeded')
        end
      end
      plan
    end

    def adopt(plan, state, compact: true, version: 0)
      @pages.merge!(plan.pages.pages)
      @page_count = plan.pages.page_count
      @free = plan.allocator.remaining if @reused
      @root = plan.root
      @live, @last_written = plan.live, plan.pages.pages.keys
      plan.adopt(@page_ids, @overflow_ids)
      @catalog = { tree: plan.catalog_tree, entries: plan.catalog_entries }
      @state = state
      @version += 1
      unlisted = @page_count - @free.length
      if compact && unlisted > FreeListPlan::COMPACT_MIN_PAGES && unlisted > FreeListPlan::COMPACT_GROWTH * @live_at_compaction
        reached = live_pages.to_set | @last_written.to_set
        @free = (2...@page_count).reject { |page| reached.include?(page) }
        @live_at_compaction, @free_version = reached.length, version
      end
    end

    def live_pages = LivePages.new(@state[:tables], @catalog[:tree], page_ids: @page_ids, overflow_ids: @overflow_ids)

    private

    def build(state, reuse:)
      @reused = reuse
      CommitPlan.new(@codec, state, @page_size, PageAllocator.new(@page_count, reuse ? @free : []), page_ids: @page_ids, overflow_ids: @overflow_ids, catalog: @catalog, committed: [live_pages, @live ||= live_pages.count])
    end

    def fits?(plan, limit)
      limit <= 0 || plan.pages.page_count <= @page_count || plan.pages.page_count * @page_size <= limit
    end
  end
end
