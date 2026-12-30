# frozen_string_literal: true

module JedNative
  # The durable floor of a `synchronous: :off` handle, and waiting for it (validated-cow.md §4.2). Many
  # sessions that commit at once share one barrier: a commit publishes, gives the writer gate back, and
  # only then waits for the barrier that covers it.
  module DurableCommits
    # How long a waiter lets other sessions commit before it runs the barrier, in seconds.
    WAITER_DELAY = 0.002

    # The txid of the newest commit to `name` known durable in its file: 0 from an open until this
    # handle's first barrier. An in-memory database answers its committed txid.
    def durable_version(name = 'main')
      storage, committed = floor_domain(name)
      storage ? storage.durable_version : committed
    end

    # Waits until `durable_version(name)` is at least `txid`, and runs the barrier that makes it so.
    # Answers false when `timeout_ms` (nil: no limit) passes first.
    def wait_durable(name, txid, timeout_ms: nil)
      raise Error.new('22023', 'txid must be a nonnegative integer') unless txid.is_a?(Integer) && txid >= 0
      unless timeout_ms.nil? || timeout_ms.is_a?(Integer) && timeout_ms >= 0
        raise Error.new('22023', 'timeout_ms must be a nonnegative integer or nil')
      end
      deadline = monotonic_seconds + timeout_ms / 1000.0 if timeout_ms
      raise Error.new('22023', "database #{name.to_s.inspect} has no commit #{txid} to wait for") if txid > data_version(name)

      storage, = floor_domain(name)
      return true if storage.nil? || storage.durable_version >= txid
      return false unless reach_floor(storage, txid, deadline)
      return true if storage.floor_txid >= txid

      raise Error.new('25006', "cannot make commit #{txid} of read-only database #{name.to_s.inspect} durable")
    end

    # Makes every commit to `name` durable now, a page client's included. It does nothing in memory and
    # on a read-only handle.
    def flush(name = 'main')
      storage, = floor_domain(name)
      storage&.flush_to_floor
      nil
    end

    # A `commit_durability: :local` commit returns only when it is durable, and a page client cannot
    # know that of a commit its owner batches. Its write is refused where it takes the writer gate.
    def shared_acquire(child)
      super
      return unless child.commit_durability == :local && service_storages(writable: true).any? { |storage| storage.page_client? && storage.relaxed? }

      shared_release(child)
      raise Error.new('0A000', 'commit_durability = local on a page client with synchronous = off')
    end

    def shared_publish(child)
      super
      child.note_commit_floors(changed_floors(child)) if child.commit_durability == :local
    end

    # Waits, with the writer gate released, for the floors that a commit noted.
    def await_commit_floors(floors)
      floors.each { |storage, txid| reach_floor(storage, txid) }
    rescue Error => error
      message = error.message.delete_prefix("#{error.sqlstate}: ")
      raise Error.new('58030', "the commit was published, but it may not be durable: #{message}")
    end

    private

    # The file of a database, or nil and the committed txid of an in-memory one.
    def floor_domain(name)
      name = String(name)
      @shared_mutex.synchronize do
        shared_open!
        committed = commit_domain_txid(name) || raise(Error.new('42704', 'database is not attached'))
        storage = name == 'main' ? @engine.instance_variable_get(:@storage) : @engine.instance_variable_get(:@attachments)[name][:storage]
        [storage, committed]
      end
    end

    # The files whose floor a commit waits for, and the txid it gave each. A commit does not record which
    # attachment it wrote, so one that wrote any waits for all of them, in the order of their names. A
    # page client's commit returned after its owner's barrier.
    def changed_floors(child)
      before = child.instance_variable_get(:@serialization_versions)
      main = @engine.instance_variable_get(:@storage)
      floors = []
      floors << [main, main.meta[:txid]] if main && main.meta[:txid] != before['main']
      attached = @engine.instance_variable_get(:@attachments).select { |_, attachment| attachment[:storage] && !attachment[:read_only] }
      if attached.any? { |name, attachment| attachment[:storage].meta[:txid] != before[name] }
        attached.sort_by { |name, _| name.b }.each { |_, attachment| floors << [attachment[:storage], attachment[:storage].meta[:txid]] }
      end
      floors.reject { |storage, _| storage.page_client? }
    end

    def reach_floor(storage, txid, deadline = nil)
      return true if storage.floor_txid >= txid

      limit = monotonic_seconds + (@waiter_delay || WAITER_DELAY)
      await_idle_writers(storage, deadline ? [limit, deadline].min : limit)
      storage.flush_to_floor(txid, deadline)
    end

    # Waits until no session holds or awaits a writer gate of the file, at most until `limit`. A session
    # of this process may queue while the page service's gate drains, so the first is looked at again.
    def await_idle_writers(storage, limit)
      loop do
        idle = @shared_mutex.synchronize do
          while (busy = @writer || @writers_waiting.positive?) && (remaining = limit - monotonic_seconds).positive?
            @writer_condition.wait(@shared_mutex, remaining)
          end
          !busy
        end
        return unless idle && storage.await_idle_gate(limit)
        return unless @shared_mutex.synchronize { @writer || @writers_waiting.positive? }
      end
    end

    def monotonic_seconds = Process.clock_gettime(Process::CLOCK_MONOTONIC)
  end
  Database.prepend(DurableCommits)

  # The waits of a session's own commits. They come after the commit's events, with no gate held.
  module SessionDurability
    COMMIT_DURABILITIES = %i[visible local].freeze

    attr_reader :commit_durability

    def initialize(database, commit_durability: :visible, **options)
      self.commit_durability = commit_durability
      super(database, **options)
    end

    # :visible returns from a commit once other sessions see it, and :local once it is durable in its own
    # file (session.md §3). Only the host sets it.
    def commit_durability=(value)
      value = value.to_sym if value.is_a?(String)
      raise Error.new('22023', 'commit_durability must be visible or local') unless COMMIT_DURABILITIES.include?(value)

      @commit_durability = value
    end

    def note_commit_floors(floors)
      @commit_floors = floors
    end

    def execute_prepared(statement, *params)
      return super if @commit_durability == :visible

      with_durable_commit { super }
    end

    def upgrade_collations
      return super if @commit_durability == :visible

      with_durable_commit { super }
    end

    def durable_version(name = 'main') = @database.durable_version(name)
    def wait_durable(name, txid, timeout_ms: nil) = @database.wait_durable(name, txid, timeout_ms: timeout_ms)
    def flush(name = 'main') = @database.flush(name)

    private

    # A commit hook that raises, or that runs a statement of this session, does not end the wait of the
    # commit it was told of.
    def with_durable_commit
      outer, @commit_floors = @commit_floors, nil
      begin
        yield
      ensure
        floors, @commit_floors = @commit_floors, outer
        @database.await_commit_floors(floors) if floors
      end
    end
  end
  Session.prepend(SessionDurability)
end
