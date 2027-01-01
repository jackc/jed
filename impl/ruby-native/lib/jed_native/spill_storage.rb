# frozen_string_literal: true

module JedNative
  # An object that scratch values name but do not copy, such as a host type or a
  # collation. The scratch file that holds the value holds the object.
  module ScratchShared
    TABLE = :jed_native_scratch_objects

    class Table
      def initialize
        @objects, @positions = [], {}.compare_by_identity
      end

      def position(object)
        @positions[object] ||= @objects.push(object).length - 1
      end

      def [](position) = @objects[position]

      def dump(value) = active { Marshal.dump(value) }
      def load(bytes) = active { Marshal.load(bytes) }

      private

      def active
        enclosing, Thread.current[TABLE] = Thread.current[TABLE], self
        yield
      ensure
        Thread.current[TABLE] = enclosing
      end
    end

    module Loading
      def _load(position) = Thread.current[TABLE][position.unpack1('L')]
    end

    def self.included(type) = type.extend(Loading)
    def _dump(_level) = [Thread.current[TABLE].position(self)].pack('L')
  end
  CollationLabel.include(ScratchShared)
  HostType.include(ScratchShared)

  # Scratch is private to one statement. Marshal is used only on bytes written by
  # this process to its exclusively created file, never on database or host input.
  class ScratchFile
    attr_reader :count
    # sealed: the handle's scratch stream when scratch encryption is on (encrypted.md §11).
    def initialize(sealed: nil)
      require 'tempfile'
      @file = Tempfile.new(['jed-ruby-', '.scratch'])
      @file.binmode
      @file = SealedScratchIO.new(@file, sealed) if sealed
      @count = 0
      @objects = ScratchShared::Table.new
    rescue SystemCallError, IOError => error
      raise Error.new('58030', error.message)
    end

    def append(value)
      data = @objects.dump(value)
      @file.seek(0, IO::SEEK_END)
      position = @file.pos
      @file.write([data.bytesize].pack('Q<'))
      @file.write(data)
      @count += 1
      position
    rescue SystemCallError, IOError => error
      raise Error.new('58030', error.message)
    end

    def read(position)
      @file.seek(position)
      header = @file.read(8)
      return nil unless header
      raise Error.new('58030', 'truncated scratch header') unless header.bytesize == 8
      length = header.unpack1('Q<')
      bytes = @file.read(length)
      raise Error.new('58030', 'truncated scratch row') unless bytes && bytes.bytesize == length
      [@objects.load(bytes), position + 8 + length]
    rescue SystemCallError, IOError => error
      raise Error.new('58030', error.message)
    end

    def each
      return enum_for(:each) unless block_given?
      position = 0
      @count.times do
        row, position = read(position)
        yield row
      end
    end

    # Rows that are taken `count` at a time come back into memory together, so a run of large ones ends early.
    def each_slice(count)
      return enum_for(:each_slice, count) unless block_given?
      position = first = 0
      slice = []
      @count.times do
        row, position = read(position)
        slice << row
        next if slice.length < count && position - first < PlanColumns::RUN_VALUES
        yield slice
        slice, first = [], position
      end
      yield slice unless slice.empty?
    end

    def close
      @file&.close!
      @file = nil
    end
  end

  # Fixed partition metadata bounds lookup memory even for a single skewed key.
  # Forward links preserve insertion order; reverse links find the newest state.
  # A record is its two links, its length and the room it has, then its bytes.
  class ScratchBuckets
    PARTITIONS = 4096
    HEADER = 32
    def initialize(sealed: nil)
      require 'tempfile'
      @file = Tempfile.new(['jed-ruby-', '.buckets'])
      @file.binmode
      @file = SealedScratchIO.new(@file, sealed) if sealed
      @heads, @tails = Array.new(PARTITIONS), Array.new(PARTITIONS)
      @objects = ScratchShared::Table.new
    rescue SystemCallError, IOError => error
      raise Error.new('58030', error.message)
    end

    def append(key, value) = add(key, @objects.dump([key, value]), 0)

    # Stores the one value of `key`. A replaced value keeps its place while it
    # fits, so a state folded once per row does not grow the file.
    def put(key, value)
      data = @objects.dump([key, value])
      position, room = locate(key)
      return add(key, data, data.bytesize / 4) unless position && data.bytesize <= room
      @file.seek(position + 16)
      @file.write([data.bytesize].pack('Q<'))
      @file.seek(position + HEADER)
      @file.write(data)
    rescue SystemCallError, IOError => error
      raise Error.new('58030', error.message)
    end

    def add(key, data, spare)
      partition = key.hash % PARTITIONS
      previous = @tails[partition]
      @file.seek(0, IO::SEEK_END)
      position = @file.pos
      @file.write([previous ? previous + 1 : 0, 0, data.bytesize, data.bytesize + spare].pack('Q<4'))
      @file.write(data)
      @file.write("\0" * spare) if spare.positive?
      if previous
        @file.seek(previous + 8)
        @file.write([position + 1].pack('Q<'))
      else
        @heads[partition] = position
      end
      @tails[partition] = position
    rescue SystemCallError, IOError => error
      raise Error.new('58030', error.message)
    end

    def get(key)
      _, _, value = found = locate(key)
      [!found.nil?, value]
    end

    # The newest record of `key`: its position, its room and its value.
    def locate(key)
      position = @tails[key.hash % PARTITIONS]
      while position
        previous, _, room, stored_key, value = read(position)
        return [position, room, value] if stored_key.eql?(key)
        position = previous
      end
    end

    def each(key)
      return enum_for(:each, key) unless block_given?
      position = @heads[key.hash % PARTITIONS]
      while position
        _, following, _, stored_key, value = read(position)
        yield value if stored_key.eql?(key)
        position = following
      end
    end

    def read(position)
      @file.seek(position)
      header = @file.read(HEADER)
      raise Error.new('58030', 'truncated scratch chain') unless header && header.bytesize == HEADER
      previous, following, length, room = header.unpack('Q<4')
      data = @file.read(length)
      raise Error.new('58030', 'truncated scratch value') unless data && data.bytesize == length
      key, value = @objects.load(data)
      [previous.zero? ? nil : previous - 1, following.zero? ? nil : following - 1, room, OrderUnits.shared_nan(key), value]
    rescue SystemCallError, IOError => error
      raise Error.new('58030', error.message)
    end

    def close
      @file&.close!
      @file = @heads = @tails = @objects = nil
    end
  end

  # Rows or keyed state measured as they are held (memory.md §6.6). Where the
  # engine may spill, a refused reservation sends them to scratch; elsewhere it
  # ends the statement.
  class SpillOwner
    attr_reader :resident_bytes
    def initialize(engine)
      @engine = engine
      @budget = engine.work_mem
      @resident = !engine.spill_available?
      @account = engine.instance_variable_get(:@query_memory)
      @charged = @resident_bytes = 0
    end

    def reserve(bytes)
      @resident_bytes += bytes
      if bytes.negative?
        @account&.release(-bytes)
        @charged += bytes
        return true
      end
      accepted = !@account || @account.reserve(bytes)
      @engine.query_memory_guard if @resident && !accepted
      @charged += bytes if accepted
      accepted && (@resident || @resident_bytes <= @budget)
    end

    def release
      @account&.release(@charged)
      @charged = @resident_bytes = 0
    end

    def close = release

    # The scratch stream to seal this owner's scratch files with, or nil for plaintext scratch.
    def scratch_seal
      @engine.respond_to?(:scratch_sealed?) && @engine.scratch_sealed? ? @engine.scratch_stream : nil
    end
  end

  class RowSpool < SpillOwner
    include Enumerable
    attr_reader :length
    def initialize(engine)
      super
      @rows, @length = [], 0
    end

    def push(row)
      unless @file
        unless reserve(LogicalMemory.row_bytes(row))
          @file = ScratchFile.new(sealed: scratch_seal)
          @rows.each { |old| @file.append(old) }
          @rows = nil
          release
        end
      end
      @file ? @file.append(row) : @rows.push(row)
      @length += 1
      self
    end
    alias << push

    # Takes rows that measure `bytes` together, or answers nil where they do not all stay in memory.
    def append(rows, bytes)
      return if @file || @resident_bytes + bytes > @budget || @account && bytes > @account.limit - @account.used
      reserve(bytes)
      @rows.concat(loaded(rows))
      @length += rows.length
      self
    end

    # Takes all its rows at once, which measure `bytes` and stay resident.
    def hold(rows, bytes)
      reserve(bytes)
      @rows, @length = loaded(rows), rows.length
    end

    def empty? = @length.zero?
    def spilled? = !@file.nil?
    # The rows while all of them are in memory.
    def resident = @rows
    def each(&block)
      return enum_for(:each) unless block
      @file ? @file.each(&block) : @rows.each(&block)
    end
    def each_slice(count, &) = (@file || @rows).each_slice(count, &)
    def close
      release
      @file&.close
      @file = @rows = nil
    end

    private

    # A spool has the values of its rows: a stage joins them as arrays, and scratch cannot hold the leaf that loads them.
    def loaded(rows) = rows.any?(LoadedOnDemand) ? rows.map(&:to_a) : rows
  end

  class SpillStateMap < SpillOwner
    def initialize(engine)
      super
      @entries = {}
    end
    def get(key) = @disk ? @disk.get(key) : [@entries.key?(key), @entries[key]]
    # `measured` are the values the map is charged for where `key` is their encoding.
    def put(key, value, measured = key)
      return @disk.put(key, value) if @disk
      had = @entries.key?(key)
      old = @entries[key]
      delta = value.sum { |item| LogicalMemory.value_bytes(item) }
      delta -= old.sum { |item| LogicalMemory.value_bytes(item) } if had
      delta += MemorySchedule::ENTRY + measured.sum { |item| LogicalMemory.value_bytes(item) } unless had
      @entries[key] = value
      unless reserve(delta)
        @disk = ScratchBuckets.new(sealed: scratch_seal)
        @entries.each { |entry_key, entry_value| @disk.put(entry_key, entry_value) }
        @entries = nil
        release
      end
    end
    def insert(key, measured = key)
      return false if get(key).first
      put(key, [], measured)
      true
    end
    def close
      release
      @disk&.close
      @disk = @entries = nil
    end
  end

  class SpillHashRows < SpillOwner
    def initialize(engine)
      super
      @rows = {}
    end
    def push(key, row)
      return @disk.append(key, row) if @disk
      (@rows[key] ||= []) << row
      unless reserve(MemorySchedule::ENTRY + LogicalMemory.row_bytes(row))
        @disk = ScratchBuckets.new(sealed: scratch_seal)
        @rows.each { |stored_key, rows| rows.each { |stored_row| @disk.append(stored_key, stored_row) } }
        @rows = nil
        release
      end
    end
    def each(key, &block)
      return enum_for(:each, key) unless block
      @disk ? @disk.each(key, &block) : (@rows[key] || []).each(&block)
    end
    def close
      release
      @disk&.close
      @disk = @rows = nil
    end
  end

  class ExternalSorter < SpillOwner
    include Enumerable
    attr_reader :length
    # `order` answers the numbers of some rows in the order of the sort, or nil where only comparing them
    # finds it.
    def initialize(engine, measure: nil, order: nil, &compare)
      super(engine)
      @order = order
      @compare = lambda do |left, right|
        ordering = compare.call(left[0], right[0])
        ordering.zero? ? left[1] <=> right[1] : ordering
      end
      @measure = measure || LogicalMemory.method(:row_bytes)
      @rows, @runs, @length = [], [], 0
    end

    def push(row)
      @rows << [row, @length]
      @length += 1
      flush unless reserve(@measure.call(row))
      self
    end
    alias << push

    def flush
      return if @rows.empty?
      run = ScratchFile.new(sealed: scratch_seal)
      sort_resident
      @rows.each { |row| run.append(row) }
      @rows = []
      release
      level = 0
      while @runs[level]
        older = @runs[level]
        @runs[level] = nil
        merged = ScratchFile.new(sealed: scratch_seal)
        merge([older, run]) { |row| merged.append(row) }
        older.close
        run.close
        run = merged
        level += 1
      end
      @runs[level] = run
    rescue Exception
      run&.close
      merged&.close
      older&.close
      raise
    end

    def each
      return enum_for(:each) unless block_given?
      sort_resident
      if @runs.compact.empty?
        @rows.each { |row| yield row[0] }
      else
        merge([*@runs.reverse.compact, ResidentRun.new(@rows)]) { |row| yield row[0] }
      end
    end

    def sort_resident
      order = @order.call(@rows.map(&:first)) if @order && !@rows.empty?
      order ? @rows = KeyOrder.gather(@rows, order) : @rows.sort!(&@compare)
    end

    # The run still in memory, whose rows hold their reservation already.
    ResidentRun = Struct.new(:rows) do
      def read(position)
        row = rows[position]
        row && [row, position + 1]
      end
    end

    def merge(runs)
      heads = runs.map { |run| run.read(0) }
      charges = heads.each_with_index.map { |head, index| head ? reserve_head(runs[index], head[0]) : 0 }
      loop do
        index = nil
        heads.each_index do |candidate|
          next unless heads[candidate]
          index = candidate if index.nil? || @compare.call(heads[candidate][0], heads[index][0]).negative?
        end
        break unless index
        row, position = heads[index]
        following = runs[index].read(position)
        charged = following ? reserve_head(runs[index], following[0]) : 0
        @account&.release(charges[index])
        heads[index], charges[index] = following, charged
        yield row
      end
    ensure
      charges&.each { |bytes| @account&.release(bytes) }
    end

    def reserve_head(run, row)
      return 0 if run.is_a?(ResidentRun)
      bytes = @measure.call(row[0])
      !@account || @account.reserve(bytes) ? bytes : 0
    end

    def close
      release
      @runs&.compact&.each(&:close)
      @rows = @runs = nil
    end
  end

  module WorkMemory
    DEFAULT_WORK_MEM = 256 * 1024 * 1024
    attr_accessor :work_mem
    def initialize(work_mem: DEFAULT_WORK_MEM, **options)
      @work_mem = work_mem.zero? ? DEFAULT_WORK_MEM : work_mem
      super(**options)
    end
    def spill_available? = @storage && @work_mem.positive?
  end
  Engine.prepend(WorkMemory)
end
