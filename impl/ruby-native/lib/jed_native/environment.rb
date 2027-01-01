# frozen_string_literal: true

module JedNative
  class WallClock
    def now_micros
      time = Time.now
      time.to_i * 1_000_000 + time.nsec / 1000
    end
  end

  class ManualClock
    def initialize(micros) = (@micros = micros; @lock = Mutex.new)
    def now_micros = @lock.synchronize { @micros }
    def set(micros) = @lock.synchronize { @micros = micros }
    def advance(micros) = @lock.synchronize { @micros += micros }
  end

  class AdvancingClock
    def initialize(start, step) = (@micros = start; @step = step; @lock = Mutex.new)
    def now_micros
      @lock.synchronize do
        value = @micros
        @micros += @step
        value
      end
    end
    def reset(start, step) = @lock.synchronize { @micros, @step = start, step }
  end

  class OSRandom
    def bytes(length) = Random.urandom(length)
  end

  # The deterministic source is opt-in; production defaults draw OS entropy.
  class SeededRandom
    MASK = (1 << 64) - 1
    def initialize(seed) = (@state = seed & MASK; @lock = Mutex.new)
    def reseed(seed) = @lock.synchronize { @state = seed & MASK }
    def bytes(length)
      @lock.synchronize do
        output = +''.b
        while output.bytesize < length
          @state = (@state + 0x9E3779B97F4A7C15) & MASK
          value = @state
          value = ((value ^ (value >> 30)) * 0xBF58476D1CE4E5B9) & MASK
          value = ((value ^ (value >> 27)) * 0x94D049BB133111EB) & MASK
          value ^= value >> 31
          output << [value].pack('Q>')
        end
        output.byteslice(0, length)
      end
    end
  end

  # +default+ says whether new text columns of the database take the collation, and +verdict+ is
  # :skewed when the file records another version of it than the loaded data has (collation.md §12).
  CollationInfo = Struct.new(:name, :unicode_version, :cldr_version, :content_hash, :description, :default, :verdict, keyword_init: true)
  TimeZoneInfo = Struct.new(:name, :tzdata_version, keyword_init: true)

  class Environment
    attr_reader :clock, :random, :timezones, :collations, :unicode_properties, :functions, :host, :scope
    def initialize(clock: WallClock.new, random: OSRandom.new, timezones: {}, collations: {}, unicode_properties: nil, functions: [], host: HostRegistry::EMPTY, scope: '')
      @clock, @random, @timezones = clock, random, timezones.dup.freeze
      @collations, @unicode_properties = collations.dup.freeze, unicode_properties
      @functions = functions.dup.freeze
      @host, @scope = host, scope.dup.freeze
      freeze
    end
    def with(clock: @clock, random: @random, timezones: @timezones, collations: @collations, unicode_properties: @unicode_properties, functions: @functions, host: @host, scope: @scope)
      environment = self.class.new(clock: clock, random: random, timezones: timezones, collations: collations, unicode_properties: unicode_properties, functions: functions, host: host, scope: scope)
      @key_seed ? environment.send(:insecure_seeded_key_entropy, @key_seed) : environment
    end

    # The collations and the time zones that the loaded data provides, by name.
    def loaded_collations
      @collations.values.sort_by { |collation| collation.name.b }.map do |collation|
        CollationInfo.new(name: collation.name, unicode_version: collation.unicode_version, cldr_version: collation.cldr_version,
                          content_hash: collation.checksum, description: collation.description, default: false, verdict: :full).freeze
      end
    end

    def loaded_time_zones
      @timezones.sort_by { |name, _| name.b }.map { |name, zone| TimeZoneInfo.new(name: name, tzdata_version: zone.version).freeze }
    end

    # A fresh key-entropy stream for one encrypted database: each database opened or created through
    # the environment starts its own stream.
    def key_stream = @key_seed ? SeededRandom.new(@key_seed) : OSKeyRandom.new
    def load_time_zone_data(bytes)
      require_relative 'timezone_data'
      loaded = TimeZoneData.new(bytes).zones
      with(timezones: loaded.merge(@timezones))
    end
    def load_unicode_data(bytes)
      require_relative 'unicode_data'
      loaded = UnicodeData.new(bytes)
      with(collations: loaded.collations.merge(@collations), unicode_properties: @unicode_properties || loaded.properties)
    end

    private

    # Encrypted databases draw key material and nonces from an INSECURE splitmix64 stream seeded with
    # seed instead of the OS CSPRNG. Repository tooling for the golden files, reached with `send`: no
    # embedding API replaces the key stream (spec/fileformat/encrypted.md §8, environment.md §4).
    def insecure_seeded_key_entropy(seed)
      environment = dup
      environment.instance_variable_set(:@key_seed, seed)
      environment.freeze
    end
  end

  module HostInputs
    # The transaction clock cell (entropy.md §1): resolved by the
    # transaction's first clock read and shared by its every statement.
    TransactionClock = Struct.new(:instant)

    # One StmtRng per statement (entropy.md §5): Engine#run resets the
    # statement clock and uuidv7 counter; a transaction keeps its clock cell.
    def run(statement, params = [])
      native_transaction_clock unless @native_cursor_tx_clock
      @underway.cursor_statement_clock = @native_cursor_tx_clock ? @statement_clock : nil
      @native_cursor_tx_clock = false
      super
    end

    # A cursor's statement begins on the session engine, where typing may
    # already read the clock: a fresh cell in autocommit (the block's cell
    # inside one) and a fresh statement clock and uuidv7 counter. The cursor's
    # engine copy keeps both through its own run.
    def native_statement_clock
      native_transaction_clock
      @statement_clock, @uuid_counter = nil, 0
    end

    # The open transaction's clock cell, created on its first use. A cursor
    # opened in a block takes this cell before it copies the engine, so the
    # block's later statements see whatever instant the cursor resolves.
    def native_transaction_clock
      unless @transaction && @underway.tx_clock_owner.equal?(@transaction) && @underway.tx_clock
        @underway.tx_clock = TransactionClock.new
        @underway.tx_clock_owner = @transaction
      end
      @underway.tx_clock
    end

    def clock_value(name)
      @environment ||= Environment.new
      @underway.tx_clock ||= TransactionClock.new
      case name
      when 'clock_timestamp'
        instant = clock_read
        @underway.tx_clock.instant ||= instant
        instant
      when 'statement'
        # uuidv7 reads the statement clock, resolving the transaction clock too.
        @statement_clock ||= @underway.cursor_statement_clock || begin
          instant = clock_read
          @underway.tx_clock.instant ||= instant
          instant
        end
      else
        @underway.tx_clock.instant ||= begin
          instant = clock_read
          @statement_clock ||= @underway.cursor_statement_clock || instant
          instant
        end
      end
    end

    def clock_read = TimestampValue.new(@environment.clock.now_micros, zoned: true)

    def uuid_value(name, shift = nil)
      @environment ||= Environment.new
      if name == 'uuidv7'
        instant = clock_value('statement')
        instant = shift_zoned_timestamp(instant, shift) if shift
        milliseconds = instant.micros.div(1000)
        raise Error.new('22008', 'UUID timestamp outside its supported range') unless milliseconds.between?(0, (1 << 48) - 1)
        counter = (@uuid_counter || 0) & 0xfff
        @uuid_counter = (@uuid_counter || 0) + 1
        bytes = [milliseconds].pack('Q>').byteslice(2, 6) + [0x7000 | counter].pack('n') + @environment.random.bytes(8)
      else
        bytes = @environment.random.bytes(16).dup
        bytes.setbyte(6, (bytes.getbyte(6) & 0x0f) | 0x40)
      end
      raise Error.new('58000', 'random source returned the wrong byte count') unless bytes.bytesize == 16
      bytes.setbyte(8, (bytes.getbyte(8) & 0x3f) | 0x80)
      hex = bytes.unpack1('H*')
      UUID.new([hex[0, 8], hex[8, 4], hex[12, 4], hex[16, 4], hex[20, 12]].join('-'))
    end
  end
  Engine.prepend(HostInputs)
end
