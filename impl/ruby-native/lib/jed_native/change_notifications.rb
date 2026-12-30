# frozen_string_literal: true

module JedNative
  # One commit event (spec/design/change-notifications.md §2): tables is nil when unknown.
  CommitEvent = Struct.new(:database, :txid, :tables, :schema_changed, keyword_init: true)

  # data_version and the post-commit hook on the Database handle (change-notifications.md). The
  # notification state lives behind one lock: the hook, a queue of events, a delivering flag, and per
  # database the newest txid reported (seen).
  module ChangeNotifications
    def initialize(**options)
      @notify_mutex = Mutex.new
      @commit_hook, @commit_queue, @commit_delivering, @commit_seen = nil, [], false, {}
      @commit_engine_listener = method(:notify_engine_commit)
      super
    end

    # The txid of the newest commit to `name` this handle can see now, after catching up with other
    # processes as a read begin does (§1).
    def data_version(name = 'main')
      name = String(name)
      raise Error.new('42704', 'database is not attached') if name == 'temp'
      reader = read_session
      version = @shared_mutex.synchronize do
        shared_open!
        commit_domain_txid(name) || raise(Error.new('42704', 'database is not attached'))
      end
      reader.close
      reader = nil
      observe_commits
      deliver_commit_events
      version
    ensure
      reader&.close
    end

    # Install, replace (a proc or block) or remove (nil) the handle's one hook (§2.3).
    def set_commit_hook(hook = nil, &block)
      hook ||= block
      raise ArgumentError, 'a commit hook responds to call' unless hook.nil? || hook.respond_to?(:call)
      storages = commit_storages
      @notify_mutex.synchronize do
        @commit_hook = hook
        @commit_queue.clear
        @commit_seen = hook ? @shared_mutex.synchronize { commit_domain_names.to_h { |name| [name, commit_domain_txid(name) || 0] } } : {}
      end
      storages.each { |name, storage| storage.commit_listener = hook && commit_storage_listener(name) }
      # A page client with a hook watches its owner, and reports from the reply's txid (§2.2).
      main = @engine.instance_variable_get(:@storage)
      if main && (txid = main.service_watch_commits(!hook.nil?))
        @notify_mutex.synchronize { @commit_seen['main'] = [@commit_seen.fetch('main', 0), txid].max if @commit_hook }
      end
      nil
    end
    def commit_hook = @notify_mutex.synchronize { @commit_hook }

    def attach(name, source = :memory, mode = :read_write, **options)
      result = super
      name = String(name)
      storage = @engine.instance_variable_get(:@attachments)[name]&.dig(:storage)
      @notify_mutex.synchronize do
        next unless @commit_hook
        storage&.commit_listener = commit_storage_listener(name)
        @commit_seen[name] = @shared_mutex.synchronize { commit_domain_txid(name) } || 0
      end
      result
    end
    def detach(name)
      result = super
      @notify_mutex.synchronize { @commit_seen.delete(String(name)) }
      result
    end

    def shared_capture(child, pin: false, read: false)
      super
      child.engine.instance_variable_set(:@commit_listener, @commit_hook && @commit_engine_listener)
    end

    # Queue one event and raise seen. A commit at or below seen was already reported (§4).
    def notify_commit(database, txid, flags, tables, deliver_async: false)
      queued = @notify_mutex.synchronize do
        next false unless @commit_hook && @commit_seen.key?(database) && txid > @commit_seen[database]
        @commit_seen[database] = txid
        unknown = flags & 2 == 2
        event = CommitEvent.new(database: database, txid: txid, tables: unknown ? nil : tables.dup.freeze,
                                schema_changed: unknown || flags & 1 == 1).freeze
        hold = Thread.current[:jed_commit_hold]
        hold && hold[0].equal?(self) ? hold[1] << event : @commit_queue << event
        true
      end
      # Events no call is there to deliver (an owner's client commit, a watcher's notice) get a
      # delivery thread of their own, which ends when the queue is empty (§2.3).
      if queued && deliver_async
        Thread.new { deliver_commit_events rescue nil }.report_on_exception = false
      end
    end

    # Events queued by this thread while the block runs are released together, sorted main first,
    # then attachments by name (§2).
    def commit_hold
      # Without a hook nothing is queued, so nothing need be held.
      return yield if @commit_hook.nil? || Thread.current[:jed_commit_hold]
      Thread.current[:jed_commit_hold] = [self, []]
      begin
        yield
      ensure
        held = Thread.current[:jed_commit_hold][1]
        Thread.current[:jed_commit_hold] = nil
        unless held.empty?
          held = held.sort_by.with_index { |event, index| [event.database == 'main' ? 0 : 1, event.database.b, index] }
          @notify_mutex.synchronize { @commit_queue.concat(held) if @commit_hook }
        end
      end
    end

    # Deliver the queue one event at a time. A second deliverer (another thread, or a hook's own
    # commit) leaves its events to the first (§2.3).
    def deliver_commit_events
      return unless @commit_hook
      @notify_mutex.synchronize do
        return if @commit_delivering || @commit_queue.empty? || !@commit_hook
        @commit_delivering = true
      end
      begin
        loop do
          event, hook = @notify_mutex.synchronize do
            if @commit_queue.empty? || !@commit_hook
              @commit_delivering = false
              return
            end
            [@commit_queue.shift, @commit_hook]
          end
          hook.call(event)
        end
      rescue Exception
        @notify_mutex.synchronize { @commit_delivering = false }
        raise
      end
    end

    # An attached database served by another process is not watched: a newer txid seen at a begin
    # folds into one unknown-tables event (§2.2).
    def observe_commits
      return unless @commit_hook
      @engine.instance_variable_get(:@attachments).each do |name, attachment|
        storage = attachment[:storage]
        next unless storage&.instance_variable_get(:@service_remote)
        notify_commit(name, storage.meta[:txid], 2, [])
      end
    end

    private

    def notify_engine_commit(database, txid, flags, tables) = notify_commit(database, txid, flags, tables)

    def commit_storage_listener(name)
      lambda do |txid, flags, tables, origin|
        notify_commit(name, txid, flags, tables, deliver_async: %i[client notice reconnect].include?(origin))
      end
    end

    def commit_storages
      storages = []
      main = @engine.instance_variable_get(:@storage)
      storages << ['main', main] if main
      @engine.instance_variable_get(:@attachments).each { |name, attachment| storages << [name, attachment[:storage]] if attachment[:storage] }
      storages
    end

    def commit_domain_names = ['main'] + @engine.instance_variable_get(:@attachments).keys

    # A database's committed txid, read under the shared lock; nil when not attached.
    def commit_domain_txid(name)
      domains = @engine.instance_variable_get(:@memory_domains)
      if name == 'main'
        storage = @engine.instance_variable_get(:@storage)
        return storage ? storage.meta[:txid] : (domains['main']&.version || 0)
      end
      attachment = @engine.instance_variable_get(:@attachments)[name]
      return nil unless attachment
      attachment[:storage] ? attachment[:storage].meta[:txid] : (domains[name]&.version || 0)
    end
  end
  Database.prepend(ChangeNotifications)

  # The committing call delivers its events after releasing the writer gate (§2.3).
  module SessionNotifications
    def query_prepared(statement, *params) = with_commit_delivery { super }
    def execute_prepared(statement, *params) = with_commit_delivery { super }
    def with_commit_delivery
      result = @database.commit_hold { yield }
      unless @engine.transaction_open?
        @database.observe_commits
        @database.deliver_commit_events
      end
      result
    end
  end
  Session.prepend(SessionNotifications)

  class Session
    def data_version(name = 'main') = @database.data_version(name)
    def set_commit_hook(hook = nil, &block) = @database.set_commit_hook(hook, &block)
  end
end
