# frozen_string_literal: true

require_relative 'page_service_connection'

module JedNative
  class PageServiceOwner
    attr_reader :incarnation, :endpoint
    def initialize(storage, options)
      @storage, @options = storage, options
      @codec, @page_size = storage.instance_variable_get(:@codec), storage.page_size
      @incarnation = Random.urandom(16)
      @incarnation = Random.urandom(16) while @incarnation.bytes.all?(&:zero?)
      @mutex, @condition = Mutex.new, ConditionVariable.new
      @writers_waiting = 0
      @connections, @next_connection, @window, @resolution = {}, 1, [], {}
      @local_pins = {}
      @window_start = storage.meta[:txid]
      @meta_bytes = storage.instance_variable_get(:@image).byteslice(storage.meta[:slot] * @page_size, @page_size)
      @meta = storage.meta
      @resolution[@meta[:txid]] = @codec.resolution_digest(@meta_bytes)
      image = storage.instance_variable_get(:@image)
      previous_slot = @meta[:slot] ^ 1
      previous = @codec.read_meta(image, @page_size, previous_slot)
      @resolution[previous[:txid]] = @codec.resolution_digest(image.byteslice(previous_slot * @page_size, @page_size)) if previous && previous[:txid] + 1 == @meta[:txid]
      @endpoint = endpoint_path
    end

    def private_directory?(path)
      status = File.lstat(path)
      status.directory? && status.uid == Process.euid && status.mode & 0o7777 == 0o700
    rescue SystemCallError
      false
    end
    def ensure_private_directory(path)
      Dir.mkdir(path, 0o700) unless File.exist?(path)
      private_directory?(path)
    rescue SystemCallError
      false
    end
    def endpoint_path
      directory = "#{@storage.path}.lock/uid-#{Process.euid}"
      path = File.join(directory, 'endpoint')
      return path if path.bytesize <= 100 && ensure_private_directory(directory)
      candidates = []
      candidates << ENV['XDG_RUNTIME_DIR'] if RUBY_PLATFORM.include?('linux')
      candidates << ENV['TMPDIR'] if RUBY_PLATFORM.include?('darwin')
      fallback = "/tmp/jed-#{Process.euid}"
      candidates << fallback if ensure_private_directory(fallback)
      candidates.compact.each do |directory|
        path = File.join(directory, "jed-#{@incarnation.byteslice(0, 8).unpack1('H*')}.sock")
        return path if path.bytesize <= 100 && private_directory?(directory)
      end
      nil
    end

    def start
      @storage.send(:write_owner_record, @incarnation, @endpoint || '')
      return unless @endpoint
      File.unlink(@endpoint) if File.exist?(@endpoint)
      require 'socket'
      @listener = UNIXServer.new(@endpoint)
      @listener.close_on_exec = true
      @acceptor = Thread.new do
        loop do
          socket = @listener.accept
          socket.close_on_exec = true
          connection = @mutex.synchronize do
            id = @next_connection
            @next_connection += 1
            @connections[id] = OwnerConnection.new(self, socket, id)
          end
          connection.start
        end
      rescue IOError, SystemCallError
        nil
      end
      @acceptor.report_on_exception = false
      @timer = Thread.new do
        loop do
          sleep 0.05
          break if @closed
          @mutex.synchronize { @connections.values.dup }.each(&:expire)
        end
      end
      @timer.report_on_exception = false
    end

    def now = Process.clock_gettime(Process::CLOCK_MONOTONIC)
    def oldest_pin
      @mutex.synchronize { (@connections.values.flat_map { |connection| connection.pins.keys } + @local_pins.values).min || @meta[:txid] + 1 }
    end
    def pin_local(token)
      @mutex.synchronize do
        await_admission_locked unless @local_pins.key?(token)
        @local_pins[token] ||= @meta[:txid]
      end
    end
    def copy_local_pin(source, token)
      @mutex.synchronize do
        await_admission_locked unless @local_pins.key?(source) || @local_pins.key?(token)
        @local_pins[token] ||= @local_pins[source] || @meta[:txid]
      end
    end
    def unpin_local(token) = @mutex.synchronize { @local_pins.delete(token); @condition.broadcast }
    def draining? = @mutex.synchronize { !!@draining }
    def await_admission_locked
      @condition.wait(@mutex) while (@draining || @exclusive) && !@closed
      raise Error.new('08006', 'page-service owner left') if @closed
    end
    def acquire(token, timeout_ms)
      deadline = now + timeout_ms / 1000.0 if timeout_ms.positive?
      @mutex.synchronize do
        await_admission_locked unless @writer.equal?(token)
        while @writer && !@writer.equal?(token)
          remaining = deadline && deadline - now
          raise Error.new('55P03', 'could not obtain the database writer lock') if remaining && remaining <= 0
          raise Error.new('08006', 'page-service owner is closing') if @closed
          @writers_waiting += 1
          begin
            @condition.wait(@mutex, remaining)
          ensure
            @writers_waiting -= 1
          end
          await_admission_locked
        end
        @writer = token
      end
    end
    # Take the writer gate only if it is free (the idle flusher, validated-cow.md §4.1 rule 5).
    def try_acquire(token)
      @mutex.synchronize do
        next false if @closed || @writer || @draining || @exclusive

        @writer = token
        true
      end
    end
    def release(token)
      @mutex.synchronize do
        if @writer.equal?(token)
          @writer = nil
          @condition.broadcast
        end
      end
    end
    # Whether the writer gate became free, with no one in its queue, before `limit`.
    def await_idle_gate(limit)
      @mutex.synchronize do
        while @writer || @writers_waiting.positive?
          remaining = limit - now
          return false unless remaining.positive?
          @condition.wait(@mutex, remaining)
        end
        true
      end
    end
    def with_exclusive_operation
      token = Object.new
      @mutex.synchronize do
        busy = @closed || @writer || @draining || @exclusive || !@local_pins.empty? || @connections.values.any? { |connection| !connection.pins.empty? }
        raise Error.new('55006', 'database is in use') if busy
        @writer, @exclusive = token, true
      end
      begin
        yield
      ensure
        @mutex.synchronize do
          @exclusive = false
          @writer = nil if @writer.equal?(token)
          @condition.broadcast
        end
      end
    end
    def replace_image(meta, bytes)
      @mutex.synchronize do
        @meta, @meta_bytes = meta, bytes
        @window = []
        @window_start = meta[:txid]
        @resolution[meta[:txid]] = @codec.resolution_digest(bytes)
        @resolution.shift while @resolution.length > 256
      end
    end
    # notice: a reported commit's {txid, flags, tables} (README.md §3.8), queued on every watcher but
    # the committing connection under the lock that pins, so it precedes any later read_begun.
    def publish(meta, bytes, indices, notice: nil, origin: nil)
      @mutex.synchronize do
        if notice
          @connections.each_value { |connection| connection.queue_commit_notice(notice) if connection.watching? && !connection.equal?(origin) }
        end
        @meta, @meta_bytes = meta, bytes
        @window << [meta[:txid], indices.sort.uniq]
        @window_start = @window.shift[0] while @window.length > 256
        @resolution[meta[:txid]] = @codec.resolution_digest(bytes)
        @resolution.shift while @resolution.length > 256
      end
    end
    def snapshot(connection, request)
      @mutex.synchronize do
        await_admission_locked unless @writer.equal?(connection)
        txid = @meta[:txid]
        previous = request[:last_txid]
        all = request[:incarnation] != @incarnation || previous.zero? || previous > txid || previous < @window_start
        indices = all ? [] : @window.select { |version, _| version > previous }.flat_map(&:last).sort.uniq
        all, indices = true, [] if indices.length > 65_536
        pin = connection.pins[txid] ||= { count: 0, page_count: @meta[:page_count] }
        pin[:count] += 1
        { incarnation: @incarnation, txid: txid, invalidate: all ? 1 : 0, indices: indices, meta: @meta_bytes }
      end
    end
    def unpin(connection, txid)
      @mutex.synchronize do
        pin = connection.pins[txid] || raise(Error.new('08P01', 'snapshot is not pinned'))
        pin[:count] -= 1
        connection.pins.delete(txid) if pin[:count].zero?
        @condition.broadcast
      end
    end
    def read_pages(connection, txid, indices)
      count = @mutex.synchronize { connection.pins[txid]&.fetch(:page_count) }
      raise Error.new('08P01', 'invalid pinned page read') unless count && indices.length.between?(1, max_read_pages) && indices.all? { |page| page.between?(2, count - 1) }
      file = @storage.instance_variable_get(:@file)
      indices.map do |page|
        # An encrypted database's key block is answered from the owner's held copy, never the bytes at
        # pages 2 and 3, so a copy altered at rest reaches no client (encrypted.md §5, §14).
        next @codec.crypto.key_block_page(@page_size) if @codec.encrypted? && page < Crypto::FIRST_BODY

        bytes = file.pread(@page_size, page * @page_size)
        raise Error.new('58030', 'short database read') unless bytes.bytesize == @page_size
        bytes
      end
    end
    def max_read_pages = [1024, (PageServiceWire::MAX_FRAME - 9) / @page_size].min
    def remove(connection)
      cancel = @mutex.synchronize do
        @connections.delete(connection.id)
        connection.pins.clear
        cancellation = @yield_target == connection.id && !@releasing
        @draining = @yield_target = nil if cancellation
        @condition.broadcast
        cancellation
      end
      broadcast_notice(2, 0) if cancel
      release(connection)
    end
    def broadcast_notice(kind, connection)
      @mutex.synchronize { @connections.values.dup }.each do |peer|
        peer.send_frame(:notice, 0, kind: kind, connection_id: connection)
      rescue IOError, SystemCallError
        peer.close
      end
    end
    def watch_commits(connection, on)
      @mutex.synchronize do
        connection.watching = on
        @meta[:txid]
      end
    end
    # A client commit's finish (publication through its maintenance commit) holds every hello back
    # (README.md §3.1); ordinary begin_reads never wait for it.
    def finishing(on)
      @mutex.synchronize do
        @finishing = on
        @condition.broadcast unless on
      end
    end
    def await_finish
      @mutex.synchronize { @condition.wait(@mutex, 0.05) while @finishing && !@closed }
    end
    def request_ownership(connection)
      accepted = @mutex.synchronize do
        next true if @yield_target == connection.id
        next false if @draining || @closed || !(@options[:ownership] == :yield || @storage.read_only?)
        @draining, @yield_target = true, connection.id
        true
      end
      accepted
    end
    def begin_handoff(connection)
      unless @yield_thread&.alive?
        @yield_thread = Thread.new do
          broadcast_notice(1, connection.id)
          if drain(@options[:yield_grace_ms], cancellation: connection.id)
            @mutex.synchronize { @releasing = true }
            @storage.send(:yield_service_ownership, self)
          end
        end
        @yield_thread.report_on_exception = false
      end
    end
    def drain(milliseconds, cancellation: nil)
      deadline = now + milliseconds / 1000.0 if milliseconds.positive?
      @mutex.synchronize do
        @draining = true
        loop do
          return false if cancellation && @yield_target != cancellation
          active = @writer || !@local_pins.empty? || @connections.values.any? { |connection| !connection.pins.empty? || connection.committing? }
          return true unless active
          remaining = deadline && deadline - now
          return true if remaining && remaining <= 0 && @connections.values.none?(&:committing?)
          @condition.wait(@mutex, remaining && [remaining, 0.05].max)
        end
      end
    end
    def shutdown
      return if @closed
      broadcast_notice(3, 0)
      drain(@options[:shutdown_grace_ms])
    end
    def close
      return if @closed
      @closed = true
      @listener&.close
      connections = @mutex.synchronize { @condition.broadcast; @connections.values.dup }
      connections.each(&:close)
      @acceptor&.join unless Thread.current.equal?(@acceptor)
      @timer&.join unless Thread.current.equal?(@timer)
      File.unlink(@endpoint) if @endpoint && File.exist?(@endpoint)
    end

    def discard_inherited
      @closed = true
      @listener&.close unless @listener&.closed?
      @connections.each_value(&:discard_inherited)
      @connections.clear
      @local_pins.clear
    end

    class OwnerConnection
      attr_reader :id, :pins
      attr_writer :watching
      NOTICE_BACKLOG = 256
      def initialize(owner, socket, id)
        @owner, @socket, @id = owner, socket, id
        @notice_mutex, @notice_condition, @notices = Mutex.new, ConditionVariable.new, []
        @storage = owner.instance_variable_get(:@storage)
        @codec, @page_size = @storage.instance_variable_get(:@codec), @storage.page_size
        @options = owner.instance_variable_get(:@options)
        @send_mutex, @pins = Mutex.new, {}
        @last_active = owner.now
      end
      def start
        @thread = Thread.new { run }
        @thread.report_on_exception = false
      end
      def discard_inherited
        @socket.close unless @socket.closed?
        @pins.clear
      end
      def send_frame(name, request, values = {})
        @send_mutex.synchronize do
          write_notices
          @socket.write(PageServiceWire.encode(name, request, values, @page_size))
        end
      end
      def watching? = !!@watching
      # Queued apart from the committing path and written by this connection's notice writer, or
      # ahead of any later frame; past 256 the backlog folds into one unknown-tables notice.
      def queue_commit_notice(notice)
        @notice_mutex.synchronize do
          @notices << notice
          @notices = [{ txid: notice[:txid], flags: 2, tables: [] }] if @notices.length > NOTICE_BACKLOG
          @notice_writer ||= Thread.new { write_notices_loop }.tap { |thread| thread.report_on_exception = false }
          @notice_condition.signal
        end
      end
      def write_notices
        notices = @notice_mutex.synchronize { @notices.empty? ? nil : @notices.tap { @notices = [] } }
        notices&.each { |notice| @socket.write(PageServiceWire.encode(:commit_notice, 0, notice, @page_size)) }
      end
      def write_notices_loop
        loop do
          @notice_mutex.synchronize { @notice_condition.wait(@notice_mutex, 0.5) while @notices.empty? && !@closed }
          break if @closed
          @send_mutex.synchronize { write_notices }
        end
      rescue IOError, SystemCallError
        close
      end
      def fail_request(request, error, fatal = false)
        send_frame(:error, request, sqlstate: error.sqlstate, message: error.message.sub(/\A[A-Z0-9]{5}: /, ''), detail: '', flags: fatal ? 1 : 0)
        close if fatal
      rescue IOError, SystemCallError
        close
      end
      def run
        request = 0
        loop do
          name, request, fields = PageServiceWire.read(@socket, @page_size)
          @last_active = @owner.now
          if !@hello
            raise Error.new('08P01', 'first frame must be hello') unless name == :hello
            handshake(request, fields)
            next
          end
          raise Error.new('08P01', 'duplicate hello') if name == :hello
          if @delta && !%i[commit_pages commit_end].include?(name)
            raise Error.new('08P01', 'interleaved commit messages')
          end
          dispatch(name, request, fields)
        rescue Error => error
          fatal = %w[08P01 08006].include?(error.sqlstate)
          fail_request(request, error, fatal)
          break if fatal
        end
      rescue IOError, SystemCallError
        nil
      ensure
        close
      end
      def handshake(request, fields)
        protocol = PageServiceWire::PROTOCOL
        unless fields[:protocol_min] <= protocol && fields[:protocol_max] >= protocol && fields[:format_version] == FileFormat::VERSION
          return fail_request(request, Error.new('0A000', "owner supports protocol #{protocol} and its current file format"), true)
        end
        @owner.await_finish
        maximum = @options[:max_connections]
        count = @owner.instance_variable_get(:@mutex).synchronize { @owner.instance_variable_get(:@connections).length }
        return fail_request(request, Error.new('53300', 'page-service connection limit exceeded'), true) if maximum.positive? && count > maximum
        # A stream server strips the credential before an owner sees the hello (README.md §3.1).
        raise Error.new('08P01', 'an owner endpoint receives no credential') unless fields[:credential].nil?
        @read_only = fields[:flags] & 1 == 1
        @hello = true
        flags = (@read_only ? 1 : 0) | (@storage.read_only? ? 2 : 0) | (@options[:ownership] == :yield ? 4 : 0)
        send_frame(:hello_ok, request, protocol: protocol, format_version: FileFormat::VERSION, page_size: @page_size, connection_id: @id, flags: flags, max_read_pages: @owner.max_read_pages)
      end
      def dispatch(name, request, fields)
        case name
        when :begin_read
          if @owner.draining?
            Thread.new do
              send_frame(:read_begun, request, @owner.snapshot(self, fields))
            rescue Error, IOError, SystemCallError
              close
            end
          else
            send_frame(:read_begun, request, @owner.snapshot(self, fields))
          end
        when :end_read then @owner.unpin(self, fields[:txid])
        when :read_pages
          if @revoked && fields[:txid] == @revoked
            @revoked = nil
            raise Error.new('25P03', 'idle write transaction was revoked')
          end
          send_frame(:pages, request, pages: @owner.read_pages(self, fields[:txid], fields[:indices]))
        when :begin_write then begin_write(request, fields)
        when :abort
          raise Error.new('08P01', 'abort without writer gate') unless @writing || @revoked
          abort_write
        when :commit_begin then begin_commit(fields)
        when :commit_pages then receive_pages(fields[:pages])
        when :commit_end then end_commit(request, fields)
        when :watch_commits
          send_frame(:commits_watched, request, txid: @owner.watch_commits(self, fields[:flags] & 1 == 1))
        when :commit_status
          meta = @storage.meta
          digest = @owner.instance_variable_get(:@mutex).synchronize { @owner.instance_variable_get(:@resolution)[fields[:txid]] }
          status = digest ? (digest == fields[:digest] ? 0 : 1) : (fields[:txid] > meta[:txid] ? 1 : 2)
          send_frame(:commit_status_reply, request, status: status)
        when :request_ownership
          accepted = @owner.request_ownership(self)
          send_frame(:ownership_reply, request, status: accepted ? 0 : 1)
          @owner.begin_handoff(self) if accepted
        else raise Error.new('08P01', 'unsupported page-service operation')
        end
      end
      def begin_write(request, fields)
        raise Error.new('25006', 'read-only page-service connection') if @read_only || @storage.read_only?
        raise Error.new('08P01', 'writer already requested') if @writing || @waiting
        if @revoked
          @revoked = nil
          raise Error.new('25P03', 'idle write transaction was revoked')
        end
        @waiting = true
        @waiter = Thread.new do
          begin
            @owner.acquire(self, fields[:lock_timeout_ms])
            raise Error.new('08006', 'connection closed') if @closed
            @storage.flush(shrink: false)
            @writing, @waiting = true, false
            reply = @owner.snapshot(self, fields)
            @write_txid = reply[:txid]
            @base = @storage.meta.dup
            @grant = @storage.send(:effective_reader_watermark) >= @storage.instance_variable_get(:@free_generation)
            @granted_pages = @grant ? @storage.instance_variable_get(:@free_pages).to_set : Set.new
            # Every begin_write, relaxed or not, is answered with a flushed floor (the flush above), so
            # no pending set is named and the grant covers the committed free list (README.md §3.5).
            raise Error.new('08P01', 'reserved begin_write flags') unless (fields[:flags] & ~1).zero?
            send_frame(:write_begun, request, reply.merge(reuse_grant: @grant, pending: [], reuse: []))
          rescue Error => error
            @waiting = false
            @owner.release(self)
            @owner.close if @storage.instance_variable_get(:@poisoned)
            fail_request(request, error, error.sqlstate == '08006')
          rescue IOError, SystemCallError
            close
          end
        end
        @waiter.report_on_exception = false
      end
      def legal_page?(page, high)
        page >= @codec.first_body && page < high && (page >= @base[:page_count] || @granted_pages.include?(page))
      end
      def begin_commit(fields)
        return if @revoked
        raise Error.new('08P01', 'commit without writer gate') unless @writing
        @delta = { error: nil, received: Set.new }
        meta_bytes, txid = fields.values_at(:meta, :txid)
        high = meta_bytes.byteslice(24, 4).unpack1('N')
        raise Error.new('08P01', 'invalid commit generation') unless txid == @base[:txid] + 1 && high >= @base[:page_count]
        # The meta must name this file's variant (spec/pageservice/README.md §3.5): its suite byte is
        # zero for a plaintext file and the file's suite for an encrypted one.
        suite = meta_bytes.getbyte(6)
        unless @codec.encrypted? ? suite == Crypto::SUITE : suite.zero?
          raise Error.new('08P01', 'the commit meta names the other file variant')
        end
        image = PageBuffer.new(@page_size, high)
        image[0, @page_size] = meta_bytes
        manifest = fields[:manifest_pages]
        raise Error.new('08P01', 'duplicate manifest page') unless manifest.map(&:first).uniq.length == manifest.length
        manifest.each do |page, bytes|
          raise Error.new('08P01', 'manifest page is not reusable') unless legal_page?(page, high)
          image[page * @page_size, @page_size] = bytes
        end
        meta = @codec.read_meta(image, @page_size, 0, validate_body: false)
        raise Error.new('08P01', 'invalid commit manifest') unless meta && meta[:txid] == txid && !meta[:manifest].empty? && meta[:manifest_pages] == manifest.map(&:first)
        rejected = meta[:manifest].find { |page, _| !legal_page?(page, high) }
        raise Error.new('08P01', "body page #{rejected.first} is not reusable") if rejected
        # An encrypted client cannot know the slot the owner writes: its meta must authenticate under
        # either slot index before any page is written (encrypted.md §14).
        if @codec.encrypted? && [0, 1].none? { |slot| @codec.crypto.meta_authentic?(slot, meta_bytes, manifest) }
          raise Error.new('08P01', 'the meta does not authenticate under the database key')
        end
        @delta.merge!(meta: meta, bytes: meta_bytes, expected: meta[:manifest].to_h, manifest: manifest.map(&:first),
                      manifest_pages: manifest)
        manifest.each { |page, bytes| @storage.send(:write_at, @storage.instance_variable_get(:@file), bytes, page * @page_size) }
      rescue Error, ArgumentError, RuntimeError => error
        @delta[:error] = Error.new('08P01', error.message)
      rescue IOError, SystemCallError => error
        poison(error)
      end
      def receive_pages(pages)
        return if @revoked || @delta && @delta[:error]
        raise Error.new('08P01', 'body without commit_begin') unless @delta
        pages.each do |page, bytes|
          expected = @delta[:expected][page]
          # An encrypted body page is ciphertext, checked by its manifest identity alone.
          plain_ok = @codec.encrypted? || bytes.getbyte(0).between?(2, 7) && @codec.page_crc(bytes) == bytes.byteslice(12, 4).unpack1('N')
          unless expected && @delta[:received].add?(page) && bytes.bytesize == @page_size && plain_ok && @codec.listed_crc(bytes) == expected
            raise Error.new('08P01', 'commit page identity mismatch')
          end
          @storage.send(:write_at, @storage.instance_variable_get(:@file), bytes, page * @page_size)
        end
      rescue Error => error
        @delta[:error] = error
      rescue IOError, SystemCallError => error
        poison(error)
      end
      def end_commit(request, fields)
        if @revoked
          @revoked = nil
          raise Error.new('25P03', 'idle write transaction was revoked')
        end
        raise Error.new('08P01', 'commit_end without commit_begin') unless @delta
        error = @delta[:error]
        error ||= Error.new('08P01', 'commit pages are missing') unless @delta[:received].length == @delta[:expected]&.length
        # Check C's table set: non-empty names strictly ascending by bytes, none when unknown (bit 1).
        flags, tables = fields.values_at(:flags, :tables)
        ordered = tables.each_cons(2).all? { |left, right| (left.b <=> right.b).negative? }
        unless ordered && tables.none?(&:empty?) && (flags & 2).zero? || flags & 2 == 2 && tables.empty?
          error ||= Error.new('08P01', 'invalid commit table set')
        end
        if error
          abort_write
          return fail_request(request, error, true)
        end
        @committing = true
        @owner.finishing(true)
        @storage.send(:accept_service_commit, @delta.merge(set: [flags & 3, tables], connection: self))
        @owner.unpin(self, @write_txid) if @write_txid && @pins[@write_txid]
        @write_txid = nil
        published = true
        if @storage.instance_variable_get(:@service_crash_ack)
          exit! 197
        end
        if @storage.instance_variable_get(:@service_drop_ack)
          # The acknowledgement is lost, but the commit's finish still runs (README.md §3.1).
          @storage.instance_variable_set(:@service_drop_ack, false)
          @socket.close unless @socket.closed?
        else
          send_frame(:committed, request, txid: @delta[:meta][:txid])
        end
        @storage.send(:service_maintenance)
      rescue Error => error
        @owner.close if @storage.instance_variable_get(:@poisoned)
        raise error
      rescue IOError, SystemCallError => error
        poison(error)
      ensure
        abort_write if published
        @owner.finishing(false) if @committing
        @committing = false
        @owner.remove(self) if @closed
      end
      def abort_write
        @owner.unpin(self, @write_txid) if @write_txid && @pins[@write_txid]
        @write_txid, @writing, @delta, @revoked = nil, false, nil, nil
        @owner.release(self)
      end
      def expire
        return if @closed || @committing || @waiting
        elapsed = (@owner.now - @last_active) * 1000
        if @writing && @options[:idle_in_transaction_timeout_ms].positive? && elapsed >= @options[:idle_in_transaction_timeout_ms]
          txid = @write_txid
          abort_write
          @revoked = txid
        elsif @pins.empty? && @options[:idle_session_timeout_ms].positive? && elapsed >= @options[:idle_session_timeout_ms]
          close
        end
      end
      def committing? = !!@committing
      def poison(error)
        @storage.instance_variable_set(:@poisoned, true)
        @owner.close
        raise Error.new('58030', error.message)
      end
      def close
        return if @closed
        @closed = true
        @notice_mutex.synchronize { @notice_condition.broadcast }
        @socket.close unless @socket.closed?
        @owner.remove(self) unless @committing
      rescue IOError, SystemCallError
        @owner.remove(self) unless @committing
      end
    end
  end
end
