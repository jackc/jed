# frozen_string_literal: true

require 'thread'

module JedNative
  ScriptSummary = Struct.new(:statements_run, :rows_affected_total, :cost, keyword_init: true)
  StatementSpan = Struct.new(:text, :offset, keyword_init: true)

  # This scanner only finds boundaries. Parsing and limits remain per statement.
  def self.split_statements(sql)
    return enum_for(__method__, sql) unless block_given?
    start = i = 0
    content = false
    length = sql.bytesize
    while i < length
      byte = sql.getbyte(i)
      if byte == 45 && sql.getbyte(i + 1) == 45
        i += 2
        i += 1 while i < length && sql.getbyte(i) != 10
      elsif byte == 47 && sql.getbyte(i + 1) == 42
        depth = 1
        i += 2
        while i < length && depth.positive?
          if sql.byteslice(i, 2) == '/*'
            depth += 1
            i += 2
          elsif sql.byteslice(i, 2) == '*/'
            depth -= 1
            i += 2
          else
            i += 1
          end
        end
        raise Error.new('42601', 'unterminated comment') unless depth.zero?
      elsif byte == 39 || byte == 34
        content = true
        quote = byte
        # An e that ends a longer word (date'...') opens no escape string.
        escaped = quote == 39 && i > start && [69, 101].include?(sql.getbyte(i - 1)) &&
                  !(i - 1 > start && sql.byteslice(i - 2, 1).match?(/[A-Za-z0-9_]/n))
        i += 1
        closed = false
        while i < length
          if escaped && sql.getbyte(i) == 92
            i += 2
          elsif sql.getbyte(i) == quote
            i += 1
            if sql.getbyte(i) == quote
              i += 1
            else
              closed = true
              break
            end
          else
            i += 1
          end
        end
        raise Error.new('42601', 'unterminated quoted string') unless closed
      elsif byte == 36 && (delimiter = /\A\$(?:[a-zA-Z_][a-zA-Z_0-9]*)?\$/.match(sql.byteslice(i, length - i)))
        content = true
        finish = sql.b.index(delimiter[0], i + delimiter[0].bytesize)
        raise Error.new('42601', 'unterminated dollar quote') unless finish
        i = finish + delimiter[0].bytesize
      elsif byte == 59
        yield StatementSpan.new(text: sql.byteslice(start, i - start), offset: start) if content
        i += 1
        start, content = i, false
      else
        content ||= ![9, 10, 11, 12, 13, 32].include?(byte)
        i += 1
      end
    end
    yield StatementSpan.new(text: sql.byteslice(start, i - start), offset: start) if content
  end

  # Database owns publication and the writer gate; it never lends its Engine to
  # an executing session. Catalog containers are private, immutable row versions
  # and the file pager are shared. Readers retain their old roots until unpin.
  module SharedDatabase
    CATALOGS = %i[@tables @views @types @sequences @enums @domains].freeze
    STORAGE = %i[@stored_definitions @storage @persisted_snapshot @storage_limits @native_page_size @storage_collations @default_collation @exported_tables @derived_tables].freeze

    def initialize(**options)
      @session_defaults = options.dup
      @session_setting_overrides = {}
      @shared_mutex, @writer_condition = Mutex.new, ConditionVariable.new
      @native_statement_cache = StatementCache.new
      # Bound methods retain only this database, not a capture frame containing
      # a session and its catalog roots. The watermark itself remains live.
      @shared_reader_watermark_provider = method(:shared_reader_watermark)
      @attachment_watermark_provider = method(:attachment_watermark)
      @sessions, @pins = {}, {}
      # @writers_waiting: the sessions that await the writer gate.
      @writer, @writers_waiting = nil, 0
      @logical_version = @publication_generation = 0
      @database_closed = false
      super
      @session_defaults[:default_privileges] = @engine.default_privileges.dup.freeze if options.key?(:default_privileges)
    end

    def session(**options)
      defaults, overrides, grants, revokes = @shared_mutex.synchronize do
        shared_open!
        [@session_defaults.merge(options),
         @session_setting_overrides.reject { |name, _| options.key?(name == :timezone ? :time_zone : name) },
         @engine.instance_variable_get(:@privilege_grants).transform_values(&:dup),
         @engine.instance_variable_get(:@privilege_revokes).transform_values(&:dup)]
      end
      child = Session.new(self, **defaults)
      overrides.each { |name, value| child.send(:configure_session_setting, name, value) }
      child.engine.instance_variable_set(:@privilege_grants, grants)
      child.engine.instance_variable_set(:@privilege_revokes, revokes)
      child
    rescue Exception
      child&.close
      raise
    end
    def read_session(**options) = session(**options, read_only: true, pinned: true)
    def write_session(**options)
      child = session(**options)
      child.begin(true)
      child
    rescue Exception
      child&.close
      raise
    end
    def query(sql, *params) = with_session { |child| child.query(sql, *params) }
    def execute(sql, *params) = with_session { |child| child.execute(sql, *params) }
    def query_prepared(statement, *params) = with_session { |child| child.query_prepared(statement, *params) }
    def execute_prepared(statement, *params) = with_session { |child| child.execute_prepared(statement, *params) }
    def execute_script(sql) = with_session { |child| child.execute_script(sql) }
    def upgrade_collations = with_session { |child| child.upgrade_collations }
    def default_collation = with_session(&:default_collation)
    def set_default_collation(name) = with_session { |child| child.set_default_collation(name) }
    def collations = with_session(&:collations)
    def environment = @engine.environment
    def set_max_storage_bytes(bytes, database = 'main')
      @shared_mutex.synchronize do
        shared_open!
        super
      end
    end
    def storage_bytes(name = 'main')
      name = String(name)
      reader = read_session
      @shared_mutex.synchronize do
        shared_open!
        attachment = @engine.instance_variable_get(:@attachments)[name] unless name == 'main'
        raise Error.new('42704', 'database is not attached') unless name == 'main' || attachment
        storage = attachment ? attachment[:storage] : @engine.instance_variable_get(:@storage)
        if storage
          storage.meta.fetch(:live) * storage.page_size
        elsif (domain = @engine.instance_variable_get(:@memory_domains)[name])
          domain.page_count * domain.page_size
        else
          # Empty memory domains are allocated lazily, but logically already
          # contain both meta slots and the empty catalog page.
          3 * page_size
        end
      end
    ensure
      reader&.close
    end
    def to_image(page_size: self.page_size, txid: 0)
      reader = read_session
      image_from_engine(reader.engine, page_size, txid)
    ensure
      reader&.close
    end
    def transaction(&block) = with_session { |child| child.transaction(&block) }
    def view(&block) = with_session { |child| child.view(&block) }
    def update(&block) = with_session { |child| child.update(&block) }
    def with_session
      child = session
      yield child
    ensure
      child&.close
    end

    def current_logical_version = @shared_mutex.synchronize { @logical_version }
    alias version current_logical_version
    def oldest_live_txid = @shared_mutex.synchronize { @pins.values.map(&:first).min || @logical_version }
    def reader_watermark(file = false)
      @shared_mutex.synchronize do
        file ? (@pins.values.map(&:last).min || shared_file_txid + 1) : (@pins.values.map(&:first).min || @logical_version)
      end
    end
    def writer_held? = @shared_mutex.synchronize { !@writer.nil? }

    def shared_open!
      raise Error.new('55000', 'database is closed') if @database_closed
    end
    def shared_file_txid = @engine.instance_variable_get(:@storage)&.instance_variable_get(:@meta)&.fetch(:txid, 0).to_i
    # The committed version of the main database.
    def shared_tag
      return shared_file_txid if @engine.instance_variable_get(:@storage)
      @engine.instance_variable_get(:@memory_domains)['main']&.version || 0
    end
    # A catalog for another owner. A table version is never changed, so it is shared: what a commit or a
    # plan keeps for it then serves every session.
    # A definition replaces the whole container of these, so sessions share it, and the plans that depend
    # on it last until a definition changes.
    REPLACED_CATALOGS = %i[@types @enums @domains].freeze

    def shared_catalog(name, values)
      return values.freeze if REPLACED_CATALOGS.include?(name)
      # A sequence advances in place.
      return values.transform_values(&:dup) if name == :@sequences
      values.each_value { |table| table[:columns].freeze } if name == :@tables
      values.transform_values(&:freeze)
    end
    def shared_capture(child, pin: false, read: false)
      @shared_mutex.synchronize do
        shared_open!
        destination = child.engine
        # Catalog copies are private to a session, but stay valid until a local
        # or foreign publication changes. Preserving their identity lets resolved
        # plans and index metadata survive repeated reads of the same roots.
        if child.instance_variable_get(:@captured_generation) != @publication_generation
          CATALOGS.each do |name|
            next destination.instance_variable_set(name, @engine.instance_variable_get(name)) if REPLACED_CATALOGS.include?(name)
            previous = destination.instance_variable_get(name) || {}
            temporary = previous.select { |_, value| value.is_a?(Hash) && value[:temporary] }
            shared = @engine.instance_variable_get(name)
            copy = shared_catalog(name, shared || {})
            if name == :@tables
              # Another writer can publish a table whose name is already
              # private here. Keep both roots and route main.t explicitly.
              collisions = temporary.keys & copy.keys
              if collisions.any? || previous.any? { |_, table| table[:shadowed_main] }
                destination.instance_variable_set(:@native_domain_routes, nil)
              end
              collisions.each do |local|
                slot = Domains.main_slot(local)
                copy[slot] = copy.delete(local).merge(name: slot, local_name: local, shadowed_main: true)
              end
            end
            destination.instance_variable_set(name, copy.merge(temporary))
          end
          destination.forget_stale_plans
          attachments = @engine.instance_variable_get(:@attachments).transform_values(&:dup)
          destination.instance_variable_set(:@attachments, attachments)
        end
        STORAGE.each { |name| destination.instance_variable_set(name, @engine.instance_variable_get(name)) }
        domains = @engine.instance_variable_get(:@memory_domains).dup
        own_temp = destination.instance_variable_get(:@memory_domains)['temp']
        domains['temp'] = own_temp if own_temp
        destination.instance_variable_set(:@memory_domains, domains)
        destination.instance_variable_set(:@dirty, false)
        child.instance_variable_set(:@captured_generation, @publication_generation)
        @pins[child.object_id] = [@logical_version, shared_file_txid] if pin
        versions = @domain_versions ? @domain_versions.dup : {}
        versions['main'] = @engine.instance_variable_get(:@storage) ? shared_file_txid : @logical_version
        destination.instance_variable_get(:@attachments).each do |name, attachment|
          versions[name] = attachment[:storage].meta[:txid] if attachment[:storage]
        end
        child.instance_variable_set(:@serialization_versions, versions)
        @sessions[child.object_id] = child
        @engine.instance_variable_get(:@storage)&.reader_watermark_provider = @shared_reader_watermark_provider
      end
    end
    # The readers a commit of this session's in-memory domains must wait for.
    def shared_readers(child)
      @shared_mutex.synchronize { [@pins.values.map(&:first).min, child.open_cursors?] }
    end
    def shared_unpin(child) = @shared_mutex.synchronize { @pins.delete(child.object_id) }
    def shared_acquire(child)
      deadline = child.lock_timeout_ms.positive? ? Process.clock_gettime(Process::CLOCK_MONOTONIC) + child.lock_timeout_ms / 1000.0 : nil
      @shared_mutex.synchronize do
        shared_open!
        while @writer && !@writer.equal?(child)
          remaining = deadline && deadline - Process.clock_gettime(Process::CLOCK_MONOTONIC)
          raise Error.new('55P03', 'could not obtain the database writer lock') if remaining && remaining <= 0
          @writers_waiting += 1
          begin
            @writer_condition.wait(@shared_mutex, remaining)
          ensure
            @writers_waiting -= 1
          end
          shared_open!
        end
        @writer = child
        @pins.delete(child.object_id)
      end
    end
    def shared_publish(child)
      @shared_mutex.synchronize do
        before = @main_publication_tag
        private_tables = false
        @domain_versions ||= {}
        child.engine.instance_variable_get(:@memory_domains).each do |name, domain|
          next if name == 'main' || name == 'temp'
          @domain_versions[name] = domain.version
        end
        CATALOGS.each do |name|
          values = child.engine.instance_variable_get(name)
          if name == :@tables
            tables = published_tables(values)
            private_tables = tables.nil?
            next @engine.instance_variable_set(name, tables) if tables
          end
          values = values.reject { |_, value| value.is_a?(Hash) && value[:temporary] } unless REPLACED_CATALOGS.include?(name)
          if name == :@tables
            values = values.to_h do |key, table|
              next [key, table] unless table[:shadowed_main]
              local = table[:local_name]
              [local, table.except(:shadowed_main).merge(name: local)]
            end
          end
          @engine.instance_variable_set(name, shared_catalog(name, values))
        end
        STORAGE.each { |name| @engine.instance_variable_set(name, child.engine.instance_variable_get(name)) }
        @engine.instance_variable_set(:@memory_domains, child.engine.instance_variable_get(:@memory_domains).reject { |name, _| name == 'temp' })
        @engine.instance_variable_set(:@attachments, child.engine.instance_variable_get(:@attachments).transform_values(&:dup))
        current = shared_tag
        @logical_version = current if before != current
        @main_publication_tag = current
        # The child has what it published, unless it sees tables of its own beside that.
        if !private_tables && child.instance_variable_get(:@captured_generation) == @publication_generation
          child.instance_variable_set(:@captured_generation, @publication_generation + 1)
        end
        @publication_generation += 1
      end
    end

    # The tables of a session as the others get them, or nil when it has temporary ones. Those that the
    # others have already need no look.
    def published_tables(tables)
      known, published = @engine.instance_variable_get(:@tables), {}
      tables.each do |name, table|
        unless table.equal?(known[name])
          return if table[:temporary] || table[:shadowed_main]
          table[:columns].freeze
          table.freeze
        end
        published[name] = table
      end
      published
    end

    def shared_release(child)
      @shared_mutex.synchronize do
        if @writer.equal?(child)
          @writer = nil
          @writer_condition.broadcast
        end
      end
    end
    def shared_register(child)
      @shared_mutex.synchronize { @main_publication_tag = shared_tag if @sessions.empty? && @main_publication_tag.nil? }
      shared_capture(child, pin: child.pinned?)
    end
    def shared_forget(child)
      shared_unpin(child)
      shared_release(child)
      @shared_mutex.synchronize { @sessions.delete(child.object_id) }
    end
    def attach(name, source = :memory, mode = :read_write, **options)
      @shared_mutex.synchronize do
        raise Error.new('55006', 'cannot attach a database while a write transaction is open') if @writer
        result = super
        storage = @engine.instance_variable_get(:@attachments)[String(name)][:storage]
        storage&.reader_watermark_provider = @attachment_watermark_provider
        @domain_versions&.delete(name)
        @publication_generation += 1
        result
      end
    end
    def detach(name)
      @shared_mutex.synchronize do
        raise Error.new('55006', 'attachment is in use') unless @pins.empty? && @writer.nil?
        result = super
        @domain_versions&.delete(name)
        @publication_generation += 1
        result
      end
    end
    def close
      return if @database_closed
      @shared_mutex.synchronize do
        raise Error.new('55006', 'database has an open write transaction') if @writer
      end
      @sessions.values.dup.each(&:close)
      @shared_mutex.synchronize do
        @database_closed = true
        @writer_condition.broadcast
      end
      @native_statement_cache.close
      super
    end

    private

    def shared_reader_watermark = reader_watermark(true)

    # A reader pins every attached root, so an attachment's free pages wait until no reader is live
    # (attached-databases.md §5).
    def attachment_watermark = @shared_mutex.synchronize { @pins.empty? ? Float::INFINITY : 0 }

    def configure_session_setting(name, value)
      @shared_mutex.synchronize do
        shared_open!
        applied = apply_session_setting(name, value)
        applied = applied.dup.freeze if applied.is_a?(Array) || applied.is_a?(String)
        @session_defaults[name == :timezone ? :time_zone : name] = applied
        # Constructor work_mem: 0 means default; the setter's 0 means unlimited.
        # Apply explicit setters after construction to preserve that distinction.
        @session_setting_overrides[name] = applied
        applied
      end
    end

    def configure_privileges(operation, *arguments)
      @shared_mutex.synchronize do
        shared_open!
        super
      end
    end
  end

  class Session < Database
    attr_reader :database
    attr_accessor :lock_timeout_ms

    def initialize(database, read_only: false, pinned: false, lock_timeout_ms: 0, time_zone: nil, **options)
      @database, @session_read_only, @pinned = database, read_only || database.read_only?, pinned
      @lock_timeout_ms, @session_closed, @gate = lock_timeout_ms, false, false
      # Database initialization is intentionally bypassed: a session is not a
      # second owner of storage or of a writer gate.
      @max_sql_length = options.delete(:max_sql_length) || 1_048_576
      @engine = Engine.new(**options)
      @engine.timezone = time_zone if time_zone
      @engine.readers_provider = -> { @database.shared_readers(self) }
      @database.shared_register(self)
      @engine.instance_variable_set(:@read_only, true) if @session_read_only
    end
    def pinned? = @pinned
    def open_cursors? = false
    def read_only? = @session_read_only
    def lifetime_cost = @engine.lifetime_cost
    def status = @engine.instance_variable_get(:@failed) ? :failed : (@engine.transaction_open? ? :open : :idle)
    def set_max_storage_bytes(bytes, database = 'main')
      raise Error.new('55000', 'session is closed') if @session_closed
      @database.set_max_storage_bytes(bytes, database)
    end
    def storage_bytes(name = 'main')
      raise Error.new('55000', 'session is closed') if @session_closed
      @database.storage_bytes(name)
    end
    def to_image(page_size: self.page_size, txid: 0)
      raise Error.new('55000', 'session is closed') if @session_closed
      @database.shared_open!
      return @database.to_image(page_size: page_size, txid: txid) unless @pinned || @engine.transaction_open?
      # A transaction's working set is private. Serialize the committed view
      # captured at BEGIN, leaving pending rows, DDL, and temporary state out.
      snapshot = @engine.dup
      snapshot.restore(@engine.instance_variable_get(:@transaction)) if @engine.transaction_open?
      image_from_engine(snapshot, page_size, txid)
    end
    def begin(writable = nil)
      query(writable.nil? ? 'BEGIN' : writable ? 'BEGIN READ WRITE' : 'BEGIN READ ONLY')
      self
    end
    def commit
      raise Error.new('2D000', 'cannot end a transaction closure') if @transaction_closure
      query('COMMIT')
    end
    def rollback
      raise Error.new('2D000', 'cannot end a transaction closure') if @transaction_closure
      query('ROLLBACK')
    end
    def query(sql, *params)
      query_prepared(cached_statement(sql), *params)
    rescue Error
      @engine.instance_variable_set(:@failed, true) if @engine.transaction_open? && !$!.sqlstate.eql?('25001')
      raise
    end
    def execute(sql, *params) = query(sql, *params)
    def query_prepared(statement, *params)
      raise Error.new('55000', 'session is closed') if @session_closed
      @database.shared_open!
      ast, was_open = statement.tree, @engine.transaction_open?
      kind = ast[:kind]
      if @transaction_closure && %i[commit rollback].include?(kind)
        @engine.instance_variable_set(:@failed, true)
        raise Error.new('2D000', 'cannot end a transaction closure')
      end
      if @session_read_only && kind == :begin && !was_open
        raise Error.new('25006', 'cannot set transaction read-write mode on a read-only database') if ast[:mode] == :read_write
        ast = ast.merge(mode: :read_only, read_only: true)
      end
      @engine.refuse_in_aborted_transaction(ast)
      writing = statement.writes?
      if @session_read_only && writing && !@engine.temporary_statement?(ast)
        raise StatementTags.read_only_error(ast)
      end
      if !was_open && !@pinned
        # A read-write block holds the gate from its BEGIN (transactions.md §4.3).
        if writing || kind == :begin && ast[:mode] != :read_only
          @database.shared_acquire(self)
          @gate = true
        end
        @database.shared_capture(self, pin: !@gate)
        # The views to look in are known only once the snapshot is captured.
        if !@gate && @engine.writes_through_view?(ast)
          @database.shared_acquire(self)
          @gate = true
          @database.shared_capture(self)
        end
      end
      @engine.instance_variable_set(:@read_only, true) if @session_read_only
      @engine.instance_variable_set(:@read_only, false) if @session_read_only && kind == :begin && !was_open
      result = @engine.run(ast, params.map { |value| HostValues.copy(value) }).detach
      if !@engine.transaction_open?
        @database.shared_publish(self) if @gate && kind != :rollback
        @database.shared_release(self)
        @gate = false
        @database.shared_unpin(self) unless @pinned
      end
      result
    rescue Exception
      unless @engine.transaction_open?
        @database.shared_release(self)
        @gate = false
        @database.shared_unpin(self) unless @pinned
      end
      raise
    end
    def execute_prepared(statement, *params) = query_prepared(statement, *params)

    WRITING_KINDS = %i[insert update delete merge truncate create_table drop_table alter_table create_view alter_view drop_view create_matview refresh_matview drop_matview alter_matview create_type drop_type alter_type create_enum create_domain alter_domain drop_domain create_function alter_function drop_function create_cast drop_cast create_operator drop_operator create_aggregate drop_aggregate create_index drop_index reindex analyze create_sequence drop_sequence alter_sequence].to_h { |kind| [kind, true] }.freeze

    # Whether running the statement can write.
    # A nested query is as deep as the parser allows, and a cursor's Fiber has a small stack.
    def self.statement_writes?(statement)
      pending = [statement]
      while (node = pending.pop)
        if node.is_a?(Array)
          node.each { |item| pending << item if item.is_a?(Hash) || item.is_a?(Array) }
          next
        end
        next unless node.is_a?(Hash)
        kind = node[:kind]
        next if kind == :explain && !node[:analyze]
        return true if WRITING_KINDS.key?(kind) || kind == :call && (node[:name] == 'nextval' || node[:name] == 'setval')
        node.each_value { |value| pending << value if value.is_a?(Hash) || value.is_a?(Array) }
      end
      false
    end

    def execute_script(sql)
      owns = !@engine.transaction_open?
      self.begin if owns
      summary = ScriptSummary.new(statements_run: 0, rows_affected_total: 0, cost: 0)
      JedNative.split_statements(sql).each do |span|
        statement = prepare_span(sql, span)
        if %i[begin commit rollback rollback_to savepoint release].include?(statement.tree[:kind])
          @engine.instance_variable_set(:@failed, true)
          raise Error.new('0A000', 'transaction control in execute_script')
        end
        result = begin
          execute_prepared(statement)
        rescue Error => error
          raise SourcePosition.shift(error, sql, span.offset)
        end
        summary.statements_run += 1
        summary.rows_affected_total += result.rows_affected.to_i
        summary.cost += result.cost
      end
      commit if owns
      summary
    rescue Exception
      @engine.instance_variable_set(:@failed, true) if @engine.transaction_open?
      rollback if owns && @engine.transaction_open?
      raise
    end
    def prepare_span(sql, span)
      prepare(span.text)
    rescue Error => error
      raise SourcePosition.shift(error, sql, span.offset)
    end
    private :prepare_span

    def transaction(writable = nil)
      self.begin(writable)
      owns = true
      @transaction_closure = true
      result = yield self
      @transaction_closure = false
      raise Error.new('25P02', 'transaction closure returned with an aborted block') if @engine.instance_variable_get(:@failed)
      commit
      result
    rescue Exception
      @transaction_closure = false if owns
      rollback if owns && @engine.transaction_open?
      raise
    end
    def view(&block) = transaction(false, &block)
    def update(&block) = transaction(true, &block)
    def attach(name, source = :memory, mode = :read_write, **options)
      raise Error.new('25001', 'cannot attach during transaction') if @engine.transaction_open?
      @database.attach(name, source, mode, **options)
      @database.shared_capture(self, pin: @pinned)
    end
    def detach(name)
      raise Error.new('55006', 'cannot detach during transaction') if @engine.transaction_open?
      @database.detach(name)
      @database.shared_capture(self, pin: @pinned)
    end
    def environment = @engine.environment
    def default_collation = @engine.default_collation
    def collations = @engine.collations
    def set_default_collation(name) = write_collations { @engine.set_default_collation(name) }
    def upgrade_collations = write_collations { @engine.upgrade_collations }
    private def write_collations
      raise Error.new('55000', 'session is closed') if @session_closed
      raise Error.new('25006', 'read-only session or transaction') if @session_read_only || @engine.instance_variable_get(:@read_only)
      unless @gate
        @database.shared_acquire(self)
        @gate = true
        @database.shared_capture(self) unless @engine.transaction_open? || @pinned
      end
      result = yield
      @database.shared_publish(self) unless @engine.transaction_open?
      result
    ensure
      unless @engine.transaction_open?
        @database.shared_release(self)
        @gate = false
      end
    end
    def close
      return if @session_closed
      # Cleanup cannot consume a spent session allowance or keep its writer
      # gate held merely because SQL admission is now closed. ROLLBACK itself
      # is unmetered and never refunds the work already performed.
      budget = @engine.lifetime_max_cost
      begin
        @engine.lifetime_max_cost = 0
        @engine.run(kind: :rollback) if @engine.transaction_open?
      ensure
        @engine.lifetime_max_cost = budget
        @session_closed = true
        @engine.instance_variable_set(:@closed, true)
        @database.shared_forget(self)
      end
      nil
    end

    private

    def configure_session_setting(name, value)
      raise Error.new('55000', 'session is closed') if @session_closed
      apply_session_setting(name, value)
    end

    def configure_privileges(operation, *arguments)
      raise Error.new('55000', 'session is closed') if @session_closed
      @engine.public_send(operation, *arguments)
    end
  end
  Database.prepend(SharedDatabase)
end
