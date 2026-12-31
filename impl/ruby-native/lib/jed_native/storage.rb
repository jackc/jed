# frozen_string_literal: true

require_relative "error"
require_relative "file_format"
require_relative "paged_rows"
require_relative "paged_auxiliary"
require_relative "commit_plan"
require_relative "free_list_plan"

module JedNative
  # Experimental local-file host. It owns protocol-v2's crash-clean exclusive
  # lock or accesses the owner through ServiceStorage, using the shared format.
  # Commits encode dirty B+tree paths, preserve clean pages, and reclaim obsolete
  # generations under the validated-COW manifest protection contract.
  class Storage
    OPEN_PATHS = {}
    @registry_pid = Process.pid
    @path_mutex = Mutex.new
    PAGE_SIZES = (8..16).map { |exponent| 1 << exponent }.freeze

    # A rewrite's or backup's temp file (api.md §2.6, encrypted.md §12): whatever is at the name is
    # removed first, the file is created exclusively (never through a symlink, never by truncating a
    # file someone else made), and a rewrite's permission bits (the database's) are set before a byte
    # is written. A backup's takes the platform's default bits for a new file (mode nil).
    def self.open_temporary(path, mode = nil)
      begin
        File.unlink(path)
      rescue Errno::ENOENT
        nil
      end
      File.open(path, File::WRONLY | File::CREAT | File::EXCL | File::NOFOLLOW, mode || 0o666) do |file|
        file.chmod(mode) if mode
        yield file
      end
    end

    def self.path_mutex
      if @registry_pid != Process.pid
        inherited = OPEN_PATHS.values
        OPEN_PATHS.clear
        @registry_pid, @path_mutex = Process.pid, Mutex.new
        inherited.each { |storage| storage.send(:discard_inherited) }
      end
      @path_mutex
    end

    # floor_txid: the newest generation known durable (validated-cow.md §4.2). It is 0 from an open until
    # the first barrier, and it never moves back.
    attr_reader :path, :page_size, :meta, :floor_txid
    attr_writer :reader_watermark_provider
    def read_only? = @read_only
    def encrypted? = @codec.encrypted?
    def crypto = @codec.crypto
    def max_storage_bytes=(bytes)
      raise Error.new('22023', 'max_storage_bytes must be an integer') unless bytes.is_a?(Integer)
      @max_storage_bytes = [bytes, 0].max
    end

    def collation_key=(provider)
      @codec.instance_variable_set(:@collation_key, provider)
    end

    def initialize(path:, create: false, page_size: 8192, locking: :auto,
                   file_lock_timeout_ms: 5000, fsync: true, synchronous: :on, read_only: false,
                   max_storage_bytes: 0, cache_bytes: FileImage::DEFAULT_CACHE_BYTES, collation_key: nil, expression: nil,
                   flush_interval_ms: 1000, clock: nil, credential: nil, kdf: nil, key_random: nil)
      @codec = FileFormat.new(collation_key: collation_key, expression: expression)
      unless credential.nil? || credential.is_a?(Credential)
        raise Error.new('22023', 'a credential must be a JedNative::Credential')
      end
      # The credential unlocks the file; only the data key it unwraps is kept (encrypted.md §9).
      @credential = credential
      @key_random = key_random || OSKeyRandom.new
      @pid = Process.pid
      @sync = fsync
      raise Error.new('22023', 'synchronous must be on or off') unless %i[on off].include?(synchronous.to_sym)
      @synchronous = synchronous.to_sym
      @durability_pending = {}
      @floor_txid = 0
      # @floor_flushing: a waiter is running the flush that the others wait for.
      @floor_mutex, @floor_condition, @floor_flushing = Mutex.new, ConditionVariable.new, false
      unless flush_interval_ms.is_a?(Integer) && flush_interval_ms >= 0
        raise Error.new('22023', 'flush_interval_ms must be a nonnegative integer')
      end
      # The time-based flush (validated-cow.md §4.1): a relaxed batch pending for this long on the
      # environment's clock is flushed by the next commit, or by the idle flusher.
      @flush_interval_ms = flush_interval_ms
      @clock = clock
      @flush_deadline = nil
      @read_only = read_only
      unless cache_bytes.is_a?(Integer) && cache_bytes >= 0
        raise Error.new('22023', 'cache_bytes must be a nonnegative integer')
      end
      # 0 selects the default budget, never a one-leaf cache (api.md §2.1, spill.md §3).
      @cache_bytes = cache_bytes.zero? ? FileImage::DEFAULT_CACHE_BYTES : cache_bytes
      self.max_storage_bytes = max_storage_bytes
      @mutex = Mutex.new
      @closed = false
      @poisoned = false
      @claimed = false
      @creating = create
      @locking = locking.to_sym
      unless %i[auto exclusive none].include?(@locking)
        raise Error.new("22023", "unknown file locking mode")
      end
      unless file_lock_timeout_ms.is_a?(Integer) && file_lock_timeout_ms >= 0
        raise Error.new("22023", "file_lock_timeout_ms must be nonnegative")
      end
      unless @max_storage_bytes.is_a?(Integer) && @max_storage_bytes >= 0
        raise Error.new("22023", "max_storage_bytes must be nonnegative")
      end

      @path = if create
                File.join(File.realpath(File.dirname(path)), File.basename(path))
              else
                File.realpath(path)
              end
      claim_path
      acquire_lock(file_lock_timeout_ms) unless @locking == :none
      if @service_remote
        service_open_client
        return
      end
      # A writable open removes the temp file a crashed rewrite left (api.md §2.6; after a crashed
      # decrypt it is the database in plaintext, encrypted.md §12), before it writes anything else.
      # Best effort: the removal becomes durable with the directory's next sync.
      unless @read_only
        begin
          File.unlink("#{@path}.jedtmp")
        rescue Errno::ENOENT, Errno::EISDIR, Errno::EPERM, Errno::EACCES
          nil
        end
      end
      if create
        raise Error.new("25006", "cannot create a read-only database") if @read_only
        raise Error.new("0A000", "invalid page size") unless @codec.valid_page_size?(page_size)
        raise Error.new("58P02", "database file already exists") if File.exist?(@path)

        @page_size = page_size
        if @credential
          raise Error.new('0A000', 'an encrypted database needs a page size of at least 1024') if @page_size < Crypto::MIN_PAGE_SIZE
          @codec.crypto = PageCodec.create(@credential, kdf, @key_random)
        end
        if @max_storage_bytes.positive? && @page_size > @max_storage_bytes
          raise Error.new("54P06", "database storage limit exceeded")
        end
        publish_new(@codec.build_pages([], [], [], @page_size))
      end
      @file = File.open(@path, @read_only ? "rb" : "r+b")
      @file.close_on_exec = true
      if @locking != :none && @file.stat.nlink != 1
        raise Error.new("55006", "coordinated access rejects hard-linked database files")
      end
      @page_size ||= discover_page_size
      unlock_file unless create
      @credential = nil
      @snapshot = decode_file
      @meta = @snapshot.fetch(:meta)
      @free_generation = @meta[:txid]
      @free_pages = @snapshot.fetch(:free_pages)
      @live_at_compaction = create ? 0 : @meta[:page_count] - @free_pages.length
      # A created image was made durable before it got its name.
      raise_floor if create
      @needs_stabilization = !create
      @needs_directory_sync = !create
      initialize_service_owner if @locking == :auto
    rescue Error
      release_resources
      raise
    rescue Errno::ENOENT => error
      release_resources
      raise Error.new("58P01", error.message)
    rescue SystemCallError, IOError => error
      release_resources
      raise Error.new("58030", error.message)
    rescue StandardError => error
      release_resources
      raise Error.new("XX001", error.message)
    end

    def load
      ensure_open
      @snapshot
    end

    def to_image(snapshot = @snapshot)
      ensure_open
      build(snapshot).to_s
    end

    def flush(shrink: true)
      return if @service_remote
      @mutex.synchronize do
        ensure_open
        flush_pending(shrink: shrink)
      end
    end

    # Whether another process owns the file, so that its barriers and their floor are not seen here.
    def page_client? = !!@service_remote

    def relaxed? = @synchronous == :off

    # The floor, as the host may see it.
    def durable_version
      ensure_open
      refuse_page_client
      @floor_txid
    end

    # A waiter flush (validated-cow.md §4.2): afterwards the newest generation is the floor, unless the
    # handle is read-only and runs no barrier. It answers false when `deadline` passes first.
    #
    # One waiter at a time runs the flush, and the others wait for what it makes durable. They must not
    # wait for the lock of the file itself: a Ruby mutex is not fair, so a thread that commits again at
    # once keeps it from waiters whose own commits are durable already.
    def flush_to_floor(txid = nil, deadline = nil)
      @floor_mutex.synchronize do
        while @floor_flushing
          return true if txid && @floor_txid >= txid
          remaining = deadline && deadline - Process.clock_gettime(Process::CLOCK_MONOTONIC)
          return false if remaining && remaining <= 0
          @floor_condition.wait(@floor_mutex, remaining)
        end
        return true if txid && @floor_txid >= txid
        @floor_flushing = true
      end
      begin
        run_waiter_flush(txid, deadline)
      ensure
        @floor_mutex.synchronize do
          @floor_flushing = false
          @floor_condition.broadcast
        end
      end
    end

    # Waits until no writer holds or awaits the page service's gate, at most until `limit`.
    def await_idle_gate(limit) = @service_owner.nil? || @service_owner.await_idle_gate(limit)

    # Serialization completes before the first storage mutation. A size/codec
    # error leaves the handle usable; an I/O failure poisons it until reopen.
    def commit(snapshot)
      # The engine names a reported commit's table set just before committing it (a maintenance
      # commit names none and is not reported; change-notifications.md §2.2).
      commit_set, @service_commit_set = @service_commit_set, nil
      return @service_remote.commit(snapshot, commit_set) if @service_remote
      @mutex.synchronize do
        ensure_open(write: true)
        # §4.1 rule 1: a relaxed commit reads the clock once, before planning; past the batch's
        # deadline it flushes the batch first (rule 3) and starts the next batch with this reading.
        reading = flush_clock_reading
        flush_pending if reading && !@durability_pending.empty? && @flush_deadline && reading >= @flush_deadline
        starts_batch = @durability_pending.empty?
        @durability_floor_slot ||= @meta[:slot] || (@meta[:txid] & 1)
        plan = plan_commit(snapshot)
        pages, root, live = plan.pages, plan.root, plan.live
        if @max_storage_bytes.positive? && live > @meta[:live] && live * @page_size > @max_storage_bytes &&
           !plan.repairs?(@snapshot[:tables])
          raise Error.new("54P06", "database storage limit exceeded")
        end
        txid = @meta.fetch(:txid) + 1
        raise Error.new("54000", "transaction id overflow") if txid > 0xFFFF_FFFF_FFFF_FFFF

        slot = (@durability_floor_slot || @meta[:slot] || (@meta[:txid] & 1)) ^ 1
        pending = @durability_pending
        retired = plan.retired
        unless @snapshot[:foreign_commit]
          retired.merge(@meta[:manifest_pages] || [])
        else
          # A foreign commit forgets the owner's auxiliary retirement inventory.
          # Those pages are leaks recovered by the shared backstop threshold. The catalog tree (v56)
          # is one more B-tree in the orphan walk, so its replaced nodes are listed.
          # A page held back earlier may since have become live again.
          @held_orphans -= @snapshot.fetch(:live_pages).to_a if @held_orphans&.any?
          visit_gist = lambda do |node|
            next if !node || plan.kept?(node[:page])
            retired.delete(node[:page])
            node[:children].each { |_, child| visit_gist.call(child) } unless node[:leaf]
          end
          @snapshot[:tables].each do |table|
            table[:indexes].each { |index| visit_gist.call(index.dig(:gist_profile, :tree)) }
          end
        end
        orphans = retired.to_a + (@meta[:free_chain] || [])
        free_plan = FreeListPlan.new(@codec, plan, @page_size, @live_at_compaction, txid, slot,
                                    truncate: pending.empty?, pending: pending,
                                    deferred_free: @durability_deferred_free || [], orphans: orphans, held_orphans: @held_orphans || [], rebuild: reclamation_due? && effective_reader_watermark > @meta[:txid])
        overlay = PageOverlay.new(@image, pages)
        kept_leaves = []
        prepared_snapshot = published_snapshot(snapshot, plan, overlay, kept_leaves)
        begin
          stabilize
          body = pages.pages.keys.select { |page| page >= 2 }.sort
          high = [pages.page_count, body.last.to_i + 1].max
          allocated = @file.size / @page_size
          target = growth_target(allocated, high)
          grows = target > allocated
          # A relaxed batch allocates its extension first; its flush is a later barrier (pager.md §7).
          if grows && @synchronous == :off
            write_zeros(allocated, target)
            @file.fsync if @sync
          end
          body.slice_when { |page, following| following != page + 1 }.each do |run|
            write_at(@file, run.map { |page| pages.pages.fetch(page) }.join, run.first * @page_size)
          end
          if grows && @synchronous == :on
            write_zeros(high, target)
            @grown = true
          end
          write_at(@file, pages.pages.fetch(slot), slot * @page_size)
          if @sync && @synchronous == :on
            # A file whose length is already durable needs only its data flushed.
            @grown ? durable_sync(@file) : sync_data(@file)
            @grown = false
          end
          @shrink_pending ||= pages.page_count < @meta[:page_count]
          trim_slack(pages.page_count) if @synchronous == :on && @shrink_pending
        rescue SystemCallError, IOError => error
          revoke(error)
        end
        @meta = { txid: txid, root_page: root, page_count: pages.page_count,
                  free_head: free_plan.head, live: live, slot: slot, protected: free_plan.protected, remap: free_plan.remap, free_chain: free_plan.free_chain, manifest_pages: free_plan.manifest_ids }
        @held_orphans = free_plan.held_orphans
        known = (@free_retirements || {}).slice(*free_plan.free)
        @free_retirements = known.length == free_plan.free.length ? known : free_plan.free.to_h { |page| [page, txid] }.merge!(known)
        @retirement_txid = txid
        @free_pages, @live_at_compaction = free_plan.free, free_plan.live_at_compaction
        @free_generation = @free_retirements.values.max || txid
        @image.invalidate(pages.pages.keys)
        overlay.publish
        kept_leaves.each { |leaf, node| leaf.keep(@codec.leaf_data(node, leaf.columns), node) }
        @snapshot = prepared_snapshot.merge(meta: @meta, free_pages: @free_pages)
        if @synchronous == :on
          reset_durability_floor(@meta)
          raise_floor
        else
          manifest = free_plan.manifest_ids.to_set
          pages.pages.each { |page, bytes| @durability_pending[page] = @codec.listed_crc(bytes) if page >= 2 && !manifest.include?(page) }
          if reading && starts_batch && !@durability_pending.empty?
            @flush_deadline = [reading + @flush_interval_ms * 1000, (1 << 63) - 1].min
            start_idle_flusher
          end
        end
        notice = commit_set && { txid: txid, flags: commit_set[0], tables: commit_set[1] }
        service_commit_observed(txid, commit_set[0], commit_set[1], :local) if commit_set && respond_to?(:service_commit_observed, true)
        @service_owner&.publish(@meta, pages.pages.fetch(slot), pages.pages.keys.reject { |page| page < 2 }, notice: notice)
        if @synchronous == :off && @durability_pending.length >= @codec.inline_manifest_capacity(@page_size)
          begin
            flush_pending
          rescue Error
            # This commit has published. A failed cap flush revokes the handle;
            # subsequent operations and close surface the durability failure.
          end
        end
        @meta
      end
    end

    def close
      return if @closed

      ensure_pid
      stop_idle_flusher
      begin
        flush unless @poisoned
      rescue Error => error
        failure = error
      end
      @closed = true
      poisoned = @poisoned
      release_resources
      raise failure if failure
      raise Error.new("58030", "storage handle failed; reopen through recovery") if poisoned
    end

    private

    def refuse_page_client
      raise Error.new('0A000', 'the durable floor of a database reached as a page client') if @service_remote
    end

    # The flush excludes commits. The owner flushes before it lets a page client plan a commit, so this
    # one never has to wait for a client.
    def run_waiter_flush(txid, deadline)
      return false unless lock_file_until(deadline)

      begin
        ensure_open
        refuse_page_client
        return true if @read_only || txid && @floor_txid >= txid

        stabilize
        flush_pending
        # With nothing pending, only a barrier of this handle proves an adopted image durable.
        if @floor_txid < @meta[:txid]
          durable_sync(@file) if @sync
          raise_floor
        end
        true
      rescue SystemCallError, IOError => error
        revoke(error)
      ensure
        @mutex.unlock
      end
    end

    # Takes the lock that commits and barriers hold, or answers false at `deadline`.
    def lock_file_until(deadline)
      if deadline
        until @mutex.try_lock
          return false if Process.clock_gettime(Process::CLOCK_MONOTONIC) >= deadline
          sleep 0.001
        end
      else
        @mutex.lock
      end
      true
    end

    # The handle's newest generation is durable: one of its barriers has covered it.
    def raise_floor
      @floor_txid = @meta[:txid] if @meta[:txid] > @floor_txid
    end

    # The barriers an adopted image needs before anything is written over it (validated-cow.md §3).
    def stabilize
      if @needs_directory_sync
        sync_directory if @sync
        @needs_directory_sync = false
      end
      return unless @needs_stabilization
      durable_sync(@file) if @sync
      @needs_stabilization = false
      raise_floor
    end

    # A failed barrier or write leaves the file's durable state unknown until it is reopened.
    def revoke(error)
      @poisoned = true
      @service_owner&.close
      raise Error.new('58030', error.message)
    end

    def reset_durability_floor(meta = @meta)
      @durability_floor_slot = meta[:slot] || (meta[:txid] & 1)
      @durability_pending = {}
      @durability_floor_free = nil
      @durability_deferred_free = nil
      @flush_deadline = nil
    end

    # The file holds another image, in which the pages this handle held back mean something else.
    def reset_durability_image
      reset_durability_floor
      @held_orphans = []
    end

    def flush_clock_reading
      return nil unless @synchronous == :off && @flush_interval_ms.positive? && @clock

      @clock.now_micros
    end

    # §4.1 rule 5: the idle flusher does early only the flush the next commit would do. It wakes about
    # when the deadline should pass, excludes commits, reads the clock, and flushes at or past the
    # deadline; on a page-service owner it first takes the writer gate without waiting.
    def start_idle_flusher
      return if @idle_flusher&.alive?

      @stop_idle_flusher = false
      @idle_flusher = Thread.new do
        loop do
          sleep([@flush_interval_ms / 1000.0, 0.01].max)
          done = @mutex.synchronize do
            next true if @stop_idle_flusher || @closed || @poisoned
            next true if @durability_pending.empty? || @flush_deadline.nil?

            token = Object.new
            next false if @service_owner && !@service_owner.try_acquire(token)

            begin
              if @clock.now_micros >= @flush_deadline
                flush_pending
                true
              else
                false
              end
            rescue Error
              true
            ensure
              @service_owner&.release(token)
            end
          end
          break if done
        end
      end
      @idle_flusher.report_on_exception = false
    end

    def stop_idle_flusher
      flusher = @idle_flusher
      return unless flusher

      @stop_idle_flusher = true
      flusher.wakeup if flusher.alive? && flusher.stop?
      flusher.join(5) unless flusher.equal?(Thread.current)
      @idle_flusher = nil
    rescue ThreadError
      @idle_flusher = nil
    end

    # The pages one allocation step adds to a file of `pages` (pager.md §7).
    def growth_step(pages) = pages.clamp([16_384 / @page_size, 1].max, [1_048_576 / @page_size, 1].max)

    # The length, in pages, a file of `allocated` pages grows to so that it holds `needed`.
    def growth_target(allocated, needed)
      allocated = [allocated + growth_step(allocated), 0xFFFF_FFFF].min while allocated < needed
      allocated
    end

    def write_zeros(from, to)
      write_at(@file, "\0".b * ((to - from) * @page_size), from * @page_size) if to > from
    end

    # A durable shrink leaves one growth step. Failure is harmless slack after the already completed
    # commit barrier.
    def trim_slack(page_count)
      @shrink_pending = false
      target = [page_count + growth_step(page_count), 0xFFFF_FFFF].min * @page_size
      return unless @file.size > target
      @file.truncate(target)
      @grown = true
    rescue SystemCallError, IOError
      nil
    end

    def flush_pending(shrink: true)
      return if @durability_pending.empty?
      durable_sync(@file) if @sync
      reset_durability_floor
      raise_floor
      trim_slack(@meta[:page_count]) if shrink && @shrink_pending
    rescue SystemCallError, IOError => error
      revoke(error)
    end

    # Adopt the already validated commit roots directly. The owner foreground
    # path neither rereads meta pages nor reparses SQL after its own publication.
    # `kept_leaves` takes each new leaf whose decoded page the cache can have without reading it, with its
    # node: a leaf that replaces one read from its page.
    def published_snapshot(snapshot, plan, image, kept_leaves = [])
      reader = @codec.reader
      reader.instance_variable_set(:@remap, plan.remap)
      reader.set_types(snapshot.fetch(:types, []))
      pool = LeafPool.new(reader, image, @page_size, image.cache_pages)
      previous = @snapshot.fetch(:tables, []).to_h { |table| [table[:name], table] }
      exported = snapshot.fetch(:tables, []).to_h { |table| [table[:name], table] }
      # A commit that applies the deferred pointers also writes the interiors of trees it did not edit.
      in_place = ->(before, tree) { before.equal?(tree) && !(tree && plan.written_page(tree)) }
      sources = @snapshot[:table_sources] || {}
      # What was given for a table that was written also holds its new leaves, so that is not kept.
      replaced = []
      tables = plan.table_catalog.map do |source|
        entry, old, table = source, previous[source[:name]], exported.fetch(source[:name])
        next old if old && (plan.settled?(source[:name]) || same_entry?(sources[source[:name]], source) && stays_in_place?(old, table, in_place))
        replaced << source[:name]
        tree = table[:physical_tree]
        known = old && same_columns?(old[:columns], entry[:columns]) && old[:rows].is_a?(PagedRows)
        entry = entry.merge(columns: old[:columns]) if known
        rows = if known && in_place.call(old[:rows].tree, tree)
                 old[:rows]
               elsif tree && tree[:children].empty? && !tree[:recs].is_a?(ColumnarRecords) && !tree[:recs].any? { |record| !record.inline? && record.forms.any? { |form| form == :external || form == :external_comp } }
                 # large-values.md §15.2: a root leaf is re-read from the page the commit just wrote,
                 # so a value that went to an overflow chain keeps that chain at the next rewrite. A
                 # leaf with no chain is byte-identical either way and stays resident.
                 PagedRows.new(pool, 0, entry[:columns], entry[:row_count], tree: ResidentLeaf.new(pool, entry[:root_data_page], entry[:columns], tree[:recs]))
               elsif known
                 PagedRows.new(pool, 0, entry[:columns], entry[:row_count], tree: published_tree(plan, pool, entry[:columns], tree, kept_leaves))
               else
                 PagedRows.new(pool, entry[:root_data_page], entry[:columns], entry[:row_count])
               end
        written = table.fetch(:indexes, []).to_h { |index| [index[:name], index] }
        indexes = entry[:indexes].map do |index|
          if index[:kind] == 'gist'
            operations = reader.gist_opclasses_for(entry, index)
            next index.merge(gist_profile: PagedGistNode.profile(pool, index[:root_page], operations))
          end
          prior = old && old[:indexes].find { |item| item[:name] == index[:name] && item[:kind] == index[:kind] }&.dig(:tree_profile)
          tree = written.dig(index[:name], :physical_tree)
          next index.merge(tree_profile: prior) if prior && in_place.call(prior[:tree], tree)
          columns = reader.index_leaf_columns(index[:kind])
          index.merge(tree_profile: PagedRows.new(pool, 0, columns, nil, tree: published_tree(plan, pool, columns, tree, kept_leaves)).profile)
        end
        entry.merge(pk_order: entry[:pk], indexes: indexes, rows: rows, storage_keys: rows.keys, tree_profile: rows.profile)
      end
      catalog = published_tree(plan, LeafPool.new(reader, image, @page_size, FileFormat::CATALOG_POOL_LEAVES, private_cache: true), FileFormat::CATALOG_COLS, plan.catalog_tree, kept_leaves)
      plan.catalog_source.release(replaced)
      snapshot.merge(tables: tables, meta: @meta, free_pages: @free_pages, live_pages: LivePages.new(tables, catalog), catalog_tree: catalog, catalog_entries: plan.catalog_entries, catalog_source: plan.catalog_source, foreign_commit: false,
                     table_sources: plan.table_catalog.to_h { |source| [source[:name], source] })
    end

    # Whether a table's committed entry says what it said before, its root pages included.
    def same_entry?(before, after)
      before.equal?(after) || !before.nil? && same_columns?(before[:columns], after[:columns]) && before == after
    end

    # Whether every tree of a table is the committed one, on its committed pages.
    def stays_in_place?(old, table, in_place)
      indexes = table.fetch(:indexes, []).to_h { |index| [index[:name], index] }
      in_place.call(old[:rows].tree, table[:physical_tree]) && old[:indexes].all? do |index|
        next indexes[index[:name]][:physical_gist].equal?(index[:gist_profile][:tree]) if index[:kind] == 'gist'
        in_place.call(index[:tree_profile][:tree], indexes[index[:name]][:physical_tree])
      end
    end

    # A host type's stand-in equals the built-in type of its class, so the descriptors are compared too.
    def same_columns?(old, new)
      descriptor = ->(column) { column[:type].host if column[:type].is_a?(HostStandIn) }
      old == new && old.map(&descriptor) == new.map(&descriptor)
    end

    # A tree over the pages the commit gave its new nodes. The subtrees it kept stay as they are.
    def published_tree(plan, pool, columns, node, kept_leaves)
      return unless node
      page = plan.written_page(node) or return node
      if node[:children].empty?
        leaf = PagedLeaf.new(pool, page, columns)
        kept_leaves << [leaf, node] if node[:recs].is_a?(ColumnarRecords) && !node[:recs].own_values?
        return leaf
      end
      children = node[:children].map { |child| published_tree(plan, pool, columns, child, kept_leaves) }
      { page: page, keys: node[:keys], recs: [], children: children, adopted: true }
    end

    def reclamation_due?
      leaked = @meta[:page_count] - @codec.first_body - @free_pages.length - @meta[:live] -
               (@meta[:free_chain] || []).length - (@meta[:manifest_pages] || []).length - (@held_orphans || []).length
      @live_at_compaction.zero? || leaked > Reclamation::COMPACT_MIN_PAGES && leaked * Reclamation::LEAK_DEN > @meta[:live]
    end

    def plan_commit(snapshot)
      @codec.instance_variable_set(:@remap, @meta[:remap] || {})
      @codec.stamp_txid = @meta.fetch(:txid) + 1
      if @retirement_txid != @meta[:txid]
        @free_retirements = @free_pages.to_h { |page| [page, @free_generation] }
        @retirement_txid = @meta[:txid]
      end
      watermark = effective_reader_watermark
      @durability_floor_free = @free_pages if @durability_pending.empty?
      # Without a reader behind the last commit every free page may be used.
      allowed = @free_generation <= watermark ? @free_pages : @free_pages.select { |page| @free_retirements.fetch(page) <= watermark }
      allowed &= @durability_floor_free unless @durability_pending.empty?
      @durability_deferred_free = @free_pages - allowed
      CommitPlan.new(@codec, snapshot, @page_size, PageAllocator.new(@meta.fetch(:page_count), allowed),
                     previous: @snapshot, force_page: @synchronous == :off, committed_free: @free_pages)
    rescue NotImplementedError => error
      raise Error.new('0A000', error.message)
    end

    def effective_reader_watermark
      # Service pins already include every local session and cursor. Avoid
      # taking Database's publication mutex while holding the storage mutex:
      # foreign-root adoption necessarily takes those locks in the other order.
      return @service_owner.oldest_pin if @service_owner
      local = @reader_watermark_provider ? @reader_watermark_provider.call : @meta[:txid] + 1
      local
    end

    def build(snapshot, start_page: FileFormat::ROOT_PAGE)
      @codec.build_pages(snapshot[:types] || [], snapshot[:sequences] || [],
                         snapshot[:tables] || [], @page_size, snapshot[:collations] || [],
                         start_page: start_page, definitions: snapshot.fetch(:definitions, []), views: snapshot[:views] || [])
    rescue NotImplementedError => error
      raise Error.new("0A000", error.message)
    end

    def discover_page_size
      PAGE_SIZES.each do |size|
        next if @file.size < size * 3

        image = FileImage.new(@file, size)
        next unless [0, 1].any? do |slot|
          @codec.read_meta(image, size, slot, manifest: false) ||
            size >= Crypto::MIN_PAGE_SIZE && @codec.reader(crypto: PageCodec.layout).read_meta(image, size, slot, manifest: false)
        end

        return size
      end
      raise Error.new("XX001", "no valid meta page")
    end

    # Learn the variant from the meta slots and unlock an encrypted file with the credential
    # (encrypted.md §9): 28P02 without one, 28P03 for a plaintext file, 28P01 when it does not unwrap.
    def unlock_file
      slots = [0, 1].map { |slot| @file.pread(@page_size, slot * @page_size) }
      suite = JedNative.file_suite(*slots)
      if suite.zero?
        raise Error.new('28P03', 'a credential was given for a database that is not encrypted') if @credential
        return
      end
      raise Error.new('28P02', 'the database is encrypted; a credential is required') unless @credential
      if @page_size < Crypto::MIN_PAGE_SIZE || @file.size < Crypto::FIRST_BODY * @page_size
        raise Error.new('XX001', 'encrypted file too small for its key block')
      end
      pages = [2, 3].map { |page| @file.pread(@page_size, page * @page_size) }
      @codec.crypto = PageCodec.unlock(*pages, @credential, @key_random)
      repair_key_block(pages)
    end

    # A writable open whose key-block pages differ writes the selected copy over the other between
    # two barriers (encrypted.md §5).
    def repair_key_block(pages)
      return if @read_only
      selected = @codec.crypto.key_block_page(@page_size)
      return if pages.all?(selected)
      durable_sync(@file) if @sync
      [2, 3].each_with_index { |page, index| write_at(@file, selected, page * @page_size) unless pages[index] == selected }
      durable_sync(@file) if @sync
    end

    def decode_file
      image = @image = FileImage.new(@file, @page_size, cache_bytes: @cache_bytes)
      reader = @codec.reader
      snapshot = reader.decode_image(image, page_size: @page_size, lazy: true)
      a = @codec.read_meta(image, @page_size, 0)
      b = @codec.read_meta(image, @page_size, 1)
      snapshot[:meta][:slot] = if a && b && a[:txid] == b[:txid]
                                a[:txid] & 1
                              elsif a && (!b || a[:txid] >= b[:txid])
                                0
                              else
                                1
                              end
      snapshot
    end

    def publish_new(pages)
      temporary = "#{@path}.ruby-create-#{@pid}-#{object_id}"
      begin
        File.open(temporary, File::WRONLY | File::CREAT | File::EXCL, 0o600) do |file|
          pages.pages.keys.sort.each { |page| write_at(file, pages.pages.fetch(page), page * @page_size) }
          durable_sync(file) if @sync
        end
        # Linking publishes without clobbering a competing creator's path. The
        # temporary second name is removed while presence EX is still held.
        File.link(temporary, @path)
        File.unlink(temporary)
        sync_directory if @sync
      rescue Errno::EEXIST
        raise Error.new("58P02", "database file already exists")
      ensure
        File.unlink(temporary) if File.exist?(temporary)
      end
    end

    def write_at(file, bytes, offset)
      written = 0
      while written < bytes.bytesize
        count = file.pwrite(bytes.byteslice(written..), offset + written)
        raise IOError, "short database write" if count.zero?

        written += count
      end
    end

    def durable_sync(file)
      file.fsync
      # Ruby exposes fcntl directly; Darwin's full device-cache barrier is part
      # of the shared host contract and does not require a native extension.
      file.fcntl(51, 0) if RUBY_PLATFORM.include?("darwin") # F_FULLFSYNC
    end

    def sync_data(file)
      RUBY_PLATFORM.include?("darwin") ? durable_sync(file) : file.fdatasync
    end

    def sync_directory
      File.open(File.dirname(@path), File::RDONLY) { |directory| directory.fsync }
    rescue Errno::EINVAL, Errno::ENOTSUP
      # Directory synchronization is best effort on hosts that do not expose it.
      nil
    end

    def claim_path
      Storage.path_mutex.synchronize do
        raise Error.new("55006", "database is already open in this process") if OPEN_PATHS[@path]

        OPEN_PATHS[@path] = self
        @claimed = true
      end
    end

    def acquire_lock(timeout_ms)
      unless File.const_defined?(:NOFOLLOW) && File.method_defined?(:flock)
        raise Error.new("0A000", "host lacks crash-clean file locking")
      end
      @bundle = "#{@path}.lock"
      begin
        Dir.mkdir(@bundle, 0o700)
      rescue Errno::EEXIST
        raise Error.new("58030", "lock bundle must be a directory without a symlink") unless File.lstat(@bundle).directory?
      end
      flags = File::RDWR | File::CREAT | File::NOFOLLOW
      @arrival = File.open(File.join(@bundle, "arrival"), flags, 0o600)
      @presence = File.open(File.join(@bundle, "presence"), flags, 0o600)
      @arrival.close_on_exec = @presence.close_on_exec = true
      @arrival.flock(File::LOCK_SH)
      unknown = Dir.children(@bundle).grep(/\Aprotocol-v/).reject { |name| %w[protocol-v1 protocol-v2].include?(name) }
      raise Error.new("0A000", "unsupported lock-bundle protocol") unless unknown.empty?

      File.open(File.join(@bundle, "protocol-v2"), flags, 0o600) { |marker| marker.close_on_exec = true }
      deadline = Process.clock_gettime(Process::CLOCK_MONOTONIC) + timeout_ms / 1000.0
      until (@creating || (!@service_options || @service_options[:ownership] != :never) && (!@service_pause_until || Process.clock_gettime(Process::CLOCK_MONOTONIC) >= @service_pause_until)) && @presence.flock(File::LOCK_EX | File::LOCK_NB)
        if @locking == :auto && !@creating && try_page_service_client
          @arrival.close
          @presence.close
          @arrival = @presence = nil
          return
        end
        raise Error.new("55006", "database is owned by another process") if Process.clock_gettime(Process::CLOCK_MONOTONIC) >= deadline

        sleep 0.005
      end
      @owns_presence = true
      @arrival.flock(File::LOCK_UN)
      @arrival.close
      @arrival = nil
      write_owner_record(Random.urandom(16), '')
    end

    def write_owner_record(incarnation, endpoint)
      record = "JEDOWNER".b + [1, endpoint.empty? ? 0 : 1, Process.euid].pack("nCN") + incarnation + [@pid, endpoint.bytesize].pack("N2") + endpoint.b
      record << [@codec.crc32(record)].pack("N")
      temporary = File.join(@bundle, "owner.tmp-#{incarnation.unpack1('H*')}")
      begin
        File.open(temporary, File::WRONLY | File::CREAT | File::EXCL | File::NOFOLLOW, 0o600) do |owner|
          owner.write(record)
        end
        File.rename(temporary, File.join(@bundle, "owner"))
      ensure
        File.unlink(temporary) if File.exist?(temporary)
      end
    end

    def ensure_pid
      raise Error.new("55006", "database handle was inherited across fork; reopen it") unless @pid == Process.pid
    end

    def ensure_open(write: false)
      ensure_pid
      raise Error.new("55000", "database is closed") if @closed
      ensure_unrevoked
      raise Error.new("25006", "database is read-only") if write && @read_only
    end

    # A failed barrier or write ends the use of the file until it is reopened.
    def ensure_unrevoked
      raise Error.new("58030", "storage handle failed; reopen through recovery") if @poisoned
    end

    def release_resources
      @service_owner&.close
      @service_remote&.close
      @file&.close unless @file&.closed?
      if @owns_presence
        begin
          File.unlink(File.join(@bundle, "owner"))
        rescue Errno::ENOENT
          nil
        end
      end
      @arrival&.close unless @arrival&.closed?
      @presence&.close unless @presence&.closed?
      @owns_presence = false
      Storage.path_mutex.synchronize { OPEN_PATHS.delete(@path) } if @claimed
      @claimed = false
    end

    # fork copies descriptors that refer to the parent's open-file descriptions.
    # Closing only the child's copies preserves the parent's flock. Do not run
    # ordinary shutdown, send service messages, unlock, or unlink owner paths.
    def discard_inherited
      @service_owner&.discard_inherited
      @service_remote&.discard_inherited
      [@file, @arrival, @presence].compact.each { |file| file.close unless file.closed? }
      @service_owner = @service_remote = nil
      @claimed = @owns_presence = false
      @closed = true
    end
  end
end

require_relative 'page_service_storage'
