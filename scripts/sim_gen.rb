# frozen_string_literal: true

# scripts/sim_gen.rb — the deterministic-simulation trace generator (spec/design/simulation-testing.md).
#
# Emits a `.sim` trace: a seeded, multi-session history of SQL, commits, faults, and crashes that
# every core's simulation runner executes against a fault-injecting simulated disk. The trace holds
# no expected results — the runners' oracles (generation history, durability floor, integrity check)
# decide pass/fail, and the driver (scripts/sim.rb) compares transcripts across cores.
#
# The generator is the ONE author of traces (CLAUDE.md §5): the per-core runners only execute them.
# It keeps a model of the schema, the open sessions, and the writer gate, so it emits mostly valid
# statements. After a faulted commit it cannot know whether the commit landed, so every table the
# transaction changed becomes "maybe": its next use re-establishes it idempotently
# (CREATE TABLE IF NOT EXISTS, ADD COLUMN IF NOT EXISTS, CREATE INDEX IF NOT EXISTS). So does every
# table a crash may have rolled back under synchronous = off, and every commit the model cannot be
# sure ran (a service writer cut off from its owner, a revocation still armed).
#
#   ruby scripts/sim_gen.rb --profile mixed --seed 7               # print one trace
#   ruby scripts/sim_gen.rb --profile mixed --seed 7 --steps 2000  # a longer one
#
# Determinism: the generator's only randomness is its splitmix64 stream seeded from --seed, so a
# (profile, seed, steps) triple always yields the same trace.

require "optparse"
require_relative "lib/bundle_setup"
require "toml-rb"

module SimGen
  REPO = File.expand_path("..", __dir__)
  PROFILE_DIR = File.join(REPO, "spec/conformance/sim/profiles")
  MASK64 = 0xFFFF_FFFF_FFFF_FFFF

  # The built-in defaults; spec/conformance/sim/profiles/mixed.toml states the same values.
  DEFAULTS = {
    "page_sizes" => [256, 512, 1024],
    "cache_bytes" => [0, 2048, 8192],
    "work_mem" => [0],
    "temp_buffers" => [0],
    "max_query_memory_bytes" => [0],
    "max_storage_bytes" => [0],
    "synchronous" => ["on"],
    "flush_interval_ms" => [0], # the time-based flush of a relaxed batch (validated-cow.md §4.1)
    "encrypted" => [0],
    "conversion" => 0,   # S13: the permille chance a rekey decrypts its database instead
    "gist" => 0,         # S13: i32range columns with GiST indexes, for the GiST child pointer
    "gist_partial" => 0, # partial GiST (format v65): the permille chance a GiST index is partial (WHERE id % 3 <> 0)
    "gist_multicol" => 0, # multi-column GiST (gist.md §5.2): the permille chance a GiST index also keys an integer column
    "enum" => 0,         # enum types (format v57): a `mood` enum created at bootstrap, `mood` columns, ADD VALUE
    "domain" => 0,       # domains (format v58): a `posint` domain created at bootstrap, `posint` / `posint[]` columns, ALTER DOMAIN
    "array_typmod" => 0, # array element typmods (format v59): `decimal(5,2)[]` / `varchar(8)[]` columns, also added by ADD COLUMN
    "bpchar" => 0,       # bpchar (format v60): `char(12)` / `bpchar` / `char(4)[]` columns, also added by ADD COLUMN and indexed
    "decimal_wide" => 0, # wide and signed-scale numeric (format v61): 16-byte slots, negative and above-precision scales
    "time" => 0,         # time (format v66): `time` / `time(2)` / `time(0)[]` columns holding 24:00:00, also added by ADD COLUMN and indexed
    "host_inet" => 0,    # host types (format v67): the inet extension's `inet` / `cidr` / `inet[]` columns in main, GiST-indexed (inet_ops), also added by ADD COLUMN
    "host_layouts" => 0, # host layout classes (format v69/v70): the layouts extension's `icase` (custom key, uniquely indexed) / `bounded(8)` / `step64(10)` / `bounded(4)[]` (typmods) columns in main, B-tree-indexed, also added by ADD COLUMN
    "host_class_rule" => 0, # a host type's class follows its typmod (format v73): the layouts extension's `tag(3)` (bytes(3)) / `scaled(4)` (int16) / `scaled(12)` / `tag(2)[]` columns in main, B-tree-indexed, also added by ADD COLUMN
    "host_class_lanes" => 0, # host types of the float, decimal, interval and jsonb classes (format v83): the layouts extension's `celsius` (float64) / `money2(8,2)` (decimal_io) / `lapse(1)` (interval_io) / `doc` (jsonb_io) / `tod` (time_io) / `celsius[]` columns in main, B-tree-indexed (but `doc`), also added by ADD COLUMN
    "jsonpath" => 0,     # storable jsonpath (format v75): `jsonpath` / `jsonpath[]` columns holding canonical path text (some past a page, spilled), also added by ADD COLUMN, read back through the digest
    "bool" => 0,         # one bit per bool value (format v72): `boolean` / `flag` (main only) columns, also added by ADD COLUMN and indexed; the permille chance a new table is bool-heavy (every column a bool)
    "gin" => 0,          # GIN (format v64): `i32[]` columns holding `{}`, NULL and element arrays, GIN-indexed
    "generated" => 0,    # generated columns (format v55/v62): stored and virtual columns over id, created and added, never written
    "host_persisted" => 0, # host functions in persisted expressions (format v84): stored generated columns over the layouts extension's i64_plus / shout and an `hpos` domain whose check calls i64_plus, in main, created and added
    "host_persisted_generic" => 0, # generic host functions in persisted expressions (format v85): stored generated columns over the layouts extension's fam_double / first_elem / fam_max (family, polymorphic and container slots) and an `hgen` domain whose check calls fam_max, in main, created and added; on in ddl-churn
    "host_int_gist" => 0, # the layouts extension's band64 columns use the default band_ops or the named band_eq_ops for whole, partial and multi-column GiST indexes in ddl-churn
    "host_gist_exclude" => 0, # EXCLUDE over inet / cidr (`&&`) or band64 (`=` with either class) beside the primary key in ddl-churn, so writes probe the recorded host operator under faults without a possible conflict
    "host_gin" => 0, # host GIN opclasses (format v88): `wordset` columns of the layouts extension in main, created, added, updated and GIN-indexed with its own `wordset_ops` (the `gin` knob's index, grown a host column), so the index's recorded opclass and its framed terms ride the table entry and the posting tree; on in ddl-churn
    "replay_after_commit" => 0, # S13: the permille chance an encrypted trace replays right after a commit
    "steps" => 300,
    "max_tables" => 3,
    "max_rows" => 300,
    "batch" => [1, 40],
    "max_readers" => 3,
    "processes" => "single",
    "max_procs" => 3,
    "attachments" => 0,
    "attached_writes" => 0,
    "weights" => {
      "open_write" => 10, "open_read" => 6, "close_read" => 5, "read_query" => 8,
      "insert" => 14, "update" => 9, "delete" => 5, "upsert" => 4, "update_narrow" => 0, "truncate" => 0,
      "create_table" => 2, "drop_table" => 1, "create_index" => 2, "drop_index" => 1,
      "add_column" => 1, "drop_column" => 0, "analyze" => 1, "reindex" => 1, "sequence" => 1, "invalid" => 1,
      "commit" => 9, "rollback" => 2, "check" => 2, "reopen" => 1, "clock" => 1,
      "crash_power" => 1, "crash_process" => 1, "compact" => 0, "backup" => 0, "flush" => 0,
      "spawn" => 0, "exit" => 0, "kill" => 0, "disconnect" => 0,
      "attach" => 0, "corrupt" => 0, "temp_table" => 0, "temp_insert" => 0, "temp_read" => 0,
      "change_key" => 0, "rekey" => 0, "replay" => 0, "restore" => 0, "enum_label" => 0,
      "domain_alter" => 0, "matview" => 0, "catalog_split" => 0, "noop" => 0, "revoke" => 0
    },
    "values" => {
      "short" => 10, "long_compressible" => 3, "long_incompressible" => 3, "null" => 2, "uuid" => 1,
      "long_repeated" => 0, "long_chain" => 0
    },
    "faults" => {
      "commit_fault" => 150, "chain" => 150, "power_loss" => 5, "process_crash" => 3,
      "io_error_write" => 1, "io_error_sync" => 1, "read_error" => 0, "enospc" => 0, "disconnect" => 0,
      "compact_fault" => 300, "backup_fault" => 0, "nth_max" => 1, "attach_fault" => 0, "spill_fault" => 0,
      "key_fault" => 0,
      "survive" => [100, 900], "tear" => [0, 400], "issue" => [200, 900], "io_p" => [50, 500],
      "flips" => [1, 3], "reseal" => 0, "frames_max" => 8
    }
  }.freeze

  # Load a profile by name and merge it over the defaults (one level deep for the weight tables).
  def self.profile(name)
    path = File.join(PROFILE_DIR, "#{name}.toml")
    raise ArgumentError, "unknown simulation profile #{name.inspect} (#{path})" unless File.exist?(path)

    over = TomlRB.load_file(path)
    merged = DEFAULTS.transform_values { |v| v.is_a?(Hash) ? v.dup : v }
    over.each do |k, v|
      merged[k] = v.is_a?(Hash) && merged[k].is_a?(Hash) ? merged[k].merge(v) : v
    end
    merged["name"] = name
    merged
  end

  def self.profile_names
    Dir[File.join(PROFILE_DIR, "*.toml")].map { |p| File.basename(p, ".toml") }.sort
  end

  # The pointer kinds a `replay` step targets (simulation-testing.md §14 S13; encrypted.md §2): the page
  # each names. A kind with no candidate page when the step runs is skipped.
  REPLAY_KINDS = %w[catalog catalog_next free free_next manifest root child gist_child
                    overflow overflow_lz4 overflow_next].freeze

  # splitmix64 — the same stream the entropy seam pins (spec/encoding/prng.toml).
  class Rng
    def initialize(seed)
      @state = seed & MASK64
    end

    def next_u64
      @state = (@state + 0x9E37_79B9_7F4A_7C15) & MASK64
      z = @state
      z = ((z ^ (z >> 30)) * 0xBF58_476D_1CE4_E5B9) & MASK64
      z = ((z ^ (z >> 27)) * 0x94D0_49BB_1331_11EB) & MASK64
      z ^ (z >> 31)
    end

    # A uniform integer in [lo, hi] (inclusive).
    def range(lo, hi)
      lo + (next_u64 % (hi - lo + 1))
    end

    def pick(list) = list[next_u64 % list.length]

    def chance(permille) = (next_u64 % 1000) < permille

    # Draw a key from a { key => weight } hash; zero-weight keys are never drawn.
    def weighted(weights)
      live = weights.select { |_, w| w.positive? }
      total = live.values.sum
      return nil if total.zero?

      r = next_u64 % total
      live.each do |k, w|
        return k if r < w

        r -= w
      end
    end
  end

  # One table in the model. cols are [name, type, role]; role :key marks the immutable i64 column
  # derived from id (safe under a UNIQUE index); role :generated a generated column (type holds its
  # whole declaration), which no write names. orig is how many cols CREATE TABLE declared.
  # matviews are the materialized views over the table (materialized-views.md), name => MatView: each
  # reads this table alone, so a DROP TABLE … CASCADE drops them with it.
  Table = Struct.new(:name, :cols, :orig, :next_id, :indexes, :maybe, :matviews, keyword_init: true) do
    def deep_dup
      Table.new(name: name, cols: cols.map(&:dup), orig: orig, next_id: next_id,
                indexes: indexes.transform_values(&:dup), maybe: maybe,
                matviews: (matviews || {}).transform_values(&:dup))
    end

    def same?(other)
      cols == other.cols && indexes == other.indexes && next_id == other.next_id && maybe == other.maybe &&
        (matviews || {}) == (other.matviews || {})
    end
  end

  # A materialized view in the model: its body shape (MATVIEW_SHAPES), whether it is populated, and
  # whether it has its unique index (which REFRESH … CONCURRENTLY needs).
  MatView = Struct.new(:shape, :populated, :unique, keyword_init: true)

  class Generator
    def initialize(profile, seed, steps: nil)
      @p = profile
      @seed = seed
      @rng = Rng.new(seed)
      @steps = steps || @p["steps"]
      @lines = []
      @committed = {}       # table name => Table (the last known committed schema)
      @working = nil        # the open write transaction's schema, or nil
      @aborted = false      # the open write transaction hit an error (commands now 25P02)
      @writer = nil         # the open write session id, or nil
      @readers = {}         # reader session id => table names visible at its open
      @sequences = []       # sequence names ever created
      @next = Hash.new(0)   # name counters
      @service = @p["processes"] == "service" # an owner and page clients over one file (slice S8)
      @procs = [0]          # the running processes
      @pid_of = {}          # session id => its process
      # File attachments (slice S4): name => :yes (attached, its file durable) or :maybe (a create
      # that crashed: the file may or may not exist). Tables in an attachment are keyed `aN.tM`.
      @attached = {}
      @txdb = nil           # the durable database the open write transaction writes, once it writes one
      @temps = {}           # the write session's temp tables: name => next id
      @knobs = {}           # the handle settings drawn for the header
      @backups = 0          # backup steps emitted: a restore needs one (the runner skips it otherwise)
      @catviews = []        # catalog_split's views on main that may exist (catalog-tree.md §8 step 4)
      @tx_dirty = false     # the open write transaction has issued a statement
      @posint_array_dropped = false # a dropped table held a posint[] column (its drop may be lost)
      # Under synchronous = off an acknowledged commit is durable only once a flush covers it, so a
      # crash may lose every commit since the last flush the model knows of (simulation-testing.md
      # §8.2). @unflushed is the union of every schema the model held since that flush, which a crash
      # folds back into @committed as maybe. It starts empty: the bootstrap commit is not flushed.
      @relaxed = false
      @unflushed = {}
      # A fault killed some service process the model cannot name (the owner), so a process it thinks
      # runs may be dead and every step of a session opened in it skipped: until every process ends,
      # no commit is certain to have run.
      @lost_owner = false
      # The open writer outlived a step that may have cut it off from main's owner (an exit or kill of
      # another process, which may have been the owner, or a lost connection): its statements and
      # commit may fail 08006, so its commit is uncertain.
      @writer_cut = false
      # Service processes that may hold a stale data key after a credential change or rekey: the next
      # session opened in one may fail 28P04 (or 28P02), and the host then reopens that process, ending
      # its sessions (simulation-testing.md §8.3). The key step runs in the lowest running process.
      @stale_pids = []
      # An armed `revoke commit` fires at the next page-client commit, which need not be the one the
      # generator follows it with (an owner's own commit leaves it armed); it can do harm only while
      # the owner that armed it runs, so until every process restarts no commit is certain.
      @revoke_armed = false
    end

    def generate
      page_size = @rng.pick(@p["page_sizes"])
      @page_size = page_size
      cache = @rng.pick(@p["cache_bytes"])
      header = ["# format: simulation", "# profile: #{@p['name']}", "# seed: #{@seed}",
                "# page_size: #{page_size}"]
      header << "# cache_bytes: #{cache}" if cache.positive?
      # Handle settings (slice S3). A single-valued list draws nothing, so profiles that leave them at
      # the default generate exactly the traces they did before the settings existed.
      %w[work_mem temp_buffers max_query_memory_bytes max_storage_bytes].each do |knob|
        value = knob_value(@p[knob])
        header << "# #{knob}: #{value}" if value.positive?
        @knobs[knob] = value
        # Under a storage or memory limit a commit can fail for reasons the model cannot predict
        # (54P06, or a 54P05 that aborted the block), so every commit is as uncertain as a faulted one.
        @limited ||= value.positive? && !%w[work_mem temp_buffers].include?(knob)
      end
      # The durability mode (validated-cow.md §4). Drawn like the handle settings above, so a profile
      # that leaves it at "on" generates exactly the traces it did before the mode existed.
      synchronous = knob_value(@p["synchronous"])
      header << "# synchronous: #{synchronous}" if synchronous != "on"
      @relaxed = synchronous == "off"
      # Its time-based flush (§4.1), on the simulated clock: drawn only for a relaxed trace, so a profile
      # that leaves it at 0 generates exactly the traces it did before the knob existed.
      if synchronous == "off"
        interval = knob_value(@p["flush_interval_ms"])
        header << "# flush_interval_ms: #{interval}" if interval.positive?
      end
      # Encryption at rest (slice S12): main is encrypted under host key 0, its key entropy seeded by the
      # trace's seed, so the cores' images stay byte-identical.
      @encrypted = knob_value(@p["encrypted"]) == 1
      header << "# encrypted: 1" if @encrypted
      header << "# processes: service" if @service
      header << "# clock: 1700000000000000"
      staged_growth if @p["growth_rows"]
      bootstrap
      step_once while @lines.length < @steps
      finish
      (header + @lines).join("\n") + "\n"
    end

    private

    def emit(line) = @lines << line

    def knob_value(choices) = choices.length == 1 ? choices.first : @rng.pick(choices)

    def fresh(prefix)
      @next[prefix] += 1
      "#{prefix}#{@next[prefix]}"
    end

    # The enum type the `enum` knob's `mood` columns use (enum.md): its first labels are never removed,
    # so an ADD VALUE neighbor always exists; values draw from enum_range(), so they also take the
    # labels ADD VALUE added (whose commits the model may not know landed).
    ENUM_LABELS = %w[lo mid hi].freeze

    # The `array_typmod` knob's column types (array.md §13).
    ARRAY_TYPMOD_TYPES = %w[decimal(5,2)[] varchar(8)[]].freeze

    # The `bpchar` knob's column types (bpchar.md): a padded char(n), an unbounded bpchar that may
    # hold a large value, and a char(n)[] with its element typmod.
    BPCHAR_TYPES = %w[char(12) bpchar char(4)[]].freeze

    # The `decimal_wide` knob's column types (decimal.md §2, §6a): a 16-byte slot, a 16-byte slot at a
    # negative scale, a 2-byte slot at a negative scale, a slot whose scale exceeds its precision, and
    # an array whose element typmod has a negative scale.
    DECIMAL_WIDE_TYPES = %w[numeric(30,4) numeric(38,-3) numeric(5,-2) numeric(3,5) numeric(4,-1)[]].freeze

    # The `time` knob's column types (time.md): a plain time (the 8-byte slot, base plus offsets, and
    # the 24:00:00 end of day), a time(2) rounded on assignment, and a time(0)[] with its element typmod.
    TIME_TYPES = %w[time time(2) time(0)[]].freeze

    # The `host_inet` knob's column types (host-types.md §11): the inet extension every core's
    # simulation environment registers. The generator keeps host-typed columns in main (an attached
    # database admits them from format v74, layout-classes.md §13.8 item 8, which the corpus and the
    # per-core unit tests cover).
    HOST_INET_TYPES = %w[inet cidr inet[]].freeze

    # The `host_layouts` knob's column types (host-types.md §2.3, §2.5, §11.1): the layouts extension
    # every core's simulation environment also registers. An `icase` (custom key: ASCII-lowered) made
    # at CREATE TABLE is the immutable key column, safe under a UNIQUE index; a `bounded(8)` and a
    # `bounded(4)[]` carry a varbytes typmod, a `step64(10)` an int64 one. Main only, as inet.
    HOST_LAYOUTS_TYPES = %w[icase bounded(8) step64(10) bounded(4)[]].freeze

    # The `host_class_rule` knob's column types (host-types.md §2.5, §8, §11.1; layout-classes.md §13.7
    # 7i): uses of the layouts extension's class-rule types, each stored in its typmod's class — a
    # tag(3) as bytes(3), a scaled(4) as int16, a scaled(12) as the registered int64, a tag(2)[]
    # element as bytes(2) — so a per-use class rides the descriptor, the leaves and the keys. Main
    # only, as inet.
    HOST_CLASS_RULE_TYPES = %w[tag(3) scaled(4) scaled(12) tag(2)[]].freeze
    # The `host_class_lanes` knob's column types (builtin-registration.md §7 step 6c item 6d;
    # host-types.md §11.1): a host type of each class whose values are the class's built-in value — a
    # float64, a decimal under numeric's (p,s) typmod, an interval under its precision, a jsonb — and a
    # time_io type, whose 24:00:00 end of day rides the leaves; each stored as the built-in of its class.
    HOST_CLASS_LANES_TYPES = %w[celsius money2(8,2) lapse(1) doc tod celsius[]].freeze

    # The `host_persisted` knob's stored generated expressions (builtin-registration.md §7 step 7a,
    # format v84): over the layouts extension's engine-kernel functions, immutable and versioned, so
    # each column records a host-function dependency list. Its `hpos` domain (created at bootstrap)
    # checks through i64_plus. Main only, as inet.
    HOST_PERSISTED_EXPRS = [["i64", "i64_plus(id, 5)"], ["text", "shout('k' || id::text)"]].freeze

    # The `host_persisted_generic` knob's (§7 step 7b, format v85): generic functions, whose dependency
    # lists record their slots by spelling. Its `hgen` domain checks through fam_max. Main only.
    HOST_PERSISTED_GENERIC_EXPRS = [["i64", "fam_double(id)"], ["i64", "first_elem(ARRAY[id, 7])"],
                                    ["i64", "fam_max(id, 3)"]].freeze

    # The `jsonpath` knob's column types (jsonpath.md §1, format v75): a path stored as its canonical text
    # exactly as a json value is (inline, or past the record cap through overflow and LZ4), and an array
    # of paths. Never keyed (a jsonpath has no equality), so never indexed. Any database may hold them:
    # the type is preloaded.
    JSONPATH_TYPES = %w[jsonpath jsonpath[]].freeze

    # The `bool` knob's column types (format.md "Leaf node" kind 7, layout-classes.md §13.7 7e): a
    # boolean, and the layouts extension's flag (a bool-class host type, main only, as inet), stored
    # one bit per value from two rows a leaf on.
    BOOL_TYPES = %w[boolean flag].freeze

    def bool_types(db) = @p["bool"].positive? ? (db == "main" ? BOOL_TYPES : %w[boolean]) : []

    # A bulk write against the fresh file must extend it. Vary the number of
    # body and manifest pages and the slack left at the final barrier. The
    # throwaway table may or may not have survived when the next writer opens.
    def staged_growth
      rows = @rng.range(*@p.fetch("growth_rows"))
      open_write
      on("CREATE TABLE grow_probe (id i64 PRIMARY KEY, payload text)")
      on("INSERT INTO grow_probe SELECT g, md5(g::text) FROM generate_series(1, #{rows}) g")
      emit(fault_line)
      emit("commit #{@writer}")
      kill_sessions
      open_write
      on("DROP TABLE IF EXISTS grow_probe")
      commit(fault: false)
    end

    # The first transaction creates one table so most draws have something to act on. Under the `enum`
    # knob it first creates the enum type, so every later table may use it.
    def bootstrap
      open_write
      if @p["enum"].positive?
        @txdb = "main"
        on("CREATE TYPE mood AS ENUM (#{ENUM_LABELS.map { |l| "'#{l}'" }.join(', ')})")
      end
      if @p["domain"].positive?
        @txdb = "main"
        on("CREATE DOMAIN posint AS i32 CHECK (VALUE >= 0)")
      end
      if @p["host_persisted"].positive?
        @txdb = "main"
        on("CREATE DOMAIN hpos AS i64 CHECK (i64_plus(VALUE, 1) > 0)")
      end
      if @p["host_persisted_generic"].positive?
        @txdb = "main"
        on("CREATE DOMAIN hgen AS i64 CHECK (fam_max(VALUE, 0) = VALUE)")
      end
      create_table
      insert
      commit(fault: false)
    end

    def finish
      commit(fault: false) if @writer
      @readers.keys.each { |sid| emit("close #{sid}") }
      @readers.clear
      emit("reopen")
      emit("check")
    end

    def step_once
      action = @rng.weighted(@p["weights"])
      case action
      when "open_write" then open_write unless @writer
      when "open_read" then open_read
      when "close_read" then close_read
      when "read_query" then read_query
      when "commit" then commit if @writer
      when "rollback" then rollback if @writer
      when "check" then emit("check")
      when "reopen" then reopen
      when "clock" then emit("clock +#{@rng.range(1, 5_000_000)}")
      when "crash_power" then crash_power
      when "crash_process" then crash_process
      when "compact" then compact
      when "flush" then flush
      when "change_key" then key_step("change_key") if @encrypted
      when "rekey" then key_step("rekey") if @encrypted
      when "replay" then replay if @encrypted
      when "restore" then restore
      when "backup" then backup
      when "spawn" then spawn if @service
      when "exit" then exit_process if @service
      when "kill" then kill_process_step if @service
      when "disconnect" then disconnect if @service
      when "revoke" then revoke if @service
      when "attach" then attach
      when "corrupt" then corrupt
      when "temp_table", "temp_insert", "temp_read" then temp_statement(action)
      else
        writer_statement(action)
      end
    end

    # --- sessions -------------------------------------------------------------------------------

    def open_write
      @writer = fresh("w")
      @working = @committed.transform_values(&:deep_dup)
      @aborted = false
      @txdb = nil
      @temps = {}
      @tx_dirty = false
      @writer_cut = false
      emit("open #{@writer} write#{in_process(@writer)}")
    end

    def open_read
      return if @readers.length >= @p["max_readers"]

      sid = fresh("r")
      @readers[sid] = @committed.keys.sort + readable_matviews(@committed)
      emit("open #{sid} read#{in_process(sid)}")
    end

    # In a service trace a session opens in a random running process (` p<N>`); otherwise in p0, with
    # no suffix and no draw.
    def in_process(sid)
      return "" unless @service

      pid = @rng.pick(@procs)
      @pid_of[sid] = pid
      # A stale key fails this open and reopens the process, so a writer there, this one or an older
      # one, may be gone; after that the process holds the current key.
      @writer_cut = true if @stale_pids.delete(pid) && @writer && @pid_of[@writer] == pid
      " p#{pid}"
    end

    # --- processes (slice S8) ---------------------------------------------------------------------

    # A process spawns as the owner when none runs, otherwise as a page client of the owner.
    def spawn
      free = (0...@p["max_procs"]).reject { |pid| @procs.include?(pid) }
      return if free.empty?

      pid = @rng.pick(free)
      @procs = (@procs + [pid]).sort
      emit("spawn p#{pid}")
    end

    # A clean exit rolls back the process's writer and closes its readers. The last process stays.
    def exit_process
      return if @procs.length < 2

      pid = @rng.pick(@procs)
      emit("exit p#{pid}")
      end_process(pid)
      @writer_cut = true if @writer # an exiting owner ends its clients' connections too
    end

    def kill_process_step
      pid = @rng.pick(@procs)
      emit("kill p#{pid}")
      crashed
      end_process(pid)
      @writer_cut = true if @writer
    end

    # A process loses its connection to main's owner: a writer there fails 08006 from then on.
    def disconnect
      pid = @rng.pick(@procs)
      emit("disconnect p#{pid}")
      @writer_cut = true if @writer && @pid_of[@writer] == pid
    end

    # end_process forgets pid's sessions. When no process is left, the runner reopens p0.
    def end_process(pid)
      @readers.delete_if { |sid, _| @pid_of[sid] == pid }
      if @writer && @pid_of[@writer] == pid
        @writer = nil
        @working = nil
      end
      @procs.delete(pid)
      @stale_pids.delete(pid)
      @procs = [0] if @procs.empty?
    end

    # A fault on a step kills the owner, the only process that touches the file; a power loss kills
    # them all (S8). The model does not track which process owns, so it forgets only the faulted
    # writer; the runner skips any later step that names a session of the dead owner. A disconnect
    # kills no process. In a single-process trace every fault ends every session.
    def fault_kills(line, pid)
      if line.start_with?("fault disconnect")
        return
      elsif !@service || line.start_with?("fault power_loss") || @procs.length < 2
        kill_sessions
      else
        owner_crashed
        if @writer && @pid_of[@writer] == pid
          @writer = nil
          @working = nil
        end
      end
    end

    def close_read
      return if @readers.empty?

      sid = @rng.pick(@readers.keys.sort)
      @readers.delete(sid)
      emit("close #{sid}")
    end

    # After a crash, the first commit is the one whose barrier stabilizes the recovered generation
    # (validated-cow.md §3); `chain` is the chance that commit is faulted too.
    def commit(fault: true)
      rate = @after_crash ? @p.dig("faults", "chain") : @p.dig("faults", "commit_fault")
      faulted = fault && @rng.chance(rate)
      @after_crash = faulted
      line = fault_line if faulted
      emit(line) if faulted
      emit("commit #{@writer}")
      if faulted
        merge_uncertain
        fault_kills(line, @pid_of[@writer])
        @writer = nil
        @working = nil
      elsif @limited || @lost_owner || @writer_cut || @revoke_armed
        merge_uncertain
        @writer = nil
        @working = nil
      else
        @committed = @working unless @aborted
        remember_unflushed
        @writer = nil
        @working = nil
        # Right after a commit the newest manifest is that commit's, so a big commit's overflow pages
        # and its many listed pages are there to replay (S13).
        # After a drop or a delete, half of them target the free list it just grew.
        rate = @p["replay_after_commit"]
        if @encrypted && rate.positive? && @rng.chance(rate)
          replay(@freed && @rng.chance(500) ? @rng.pick(%w[free free_next]) : nil)
        end
      end
      @freed = false
    end

    def rollback
      emit("rollback #{@writer}")
      @writer = nil
      @working = nil
    end

    def reopen
      # The runner rolls back an open writer and closes readers before the clean close.
      @writer = nil
      @working = nil
      @readers.clear
      @procs = [0]
      processes_restarted
      emit("reopen")
      flushed # a clean close flushes every database's batch (validated-cow.md §4)
    end

    # The host's flush of one database (api.md §2.11; validated-cow.md §4.2). In one process it always
    # runs, so the model learns that database is durable. In a service trace the step names a process:
    # the runner skips it while another process writes, and a page client is refused, so the model
    # learns nothing there.
    def flush
      dbs = @attached.select { |_, v| v == :yes }.keys.sort
      db = dbs.empty? || @rng.chance(600) ? nil : @rng.pick(dbs)
      if @service
        emit(["flush", db, "p#{@rng.pick(@procs)}"].compact.join(" "))
        return
      end
      emit(db ? "flush #{db}" : "flush")
      return unless @relaxed

      # Tables of an attachment are keyed `aN.tM`; main's have no prefix.
      in_db = ->(table) { db ? table.start_with?("#{db}.") : !table.include?(".") }
      kept = @unflushed.reject { |table, _| in_db.call(table) }
      @unflushed = kept.merge(@committed.select { |table, _| in_db.call(table) }.transform_values(&:deep_dup))
    end

    # Host compaction (api.md §2.6). An open session makes it fail 55006, which is worth seeing too. A
    # fault may land at any of its barriers: the temp file's sync, then the directory's.
    def compact
      faulted = @rng.chance(@p.dig("faults", "compact_fault"))
      if faulted
        kind = @rng.chance(500) ? "power_loss survive=#{draw('survive')} tear=#{draw('tear')}" : "process_crash issue=#{draw('issue')}"
        line = "fault #{kind} nth=#{@rng.range(1, 3)}"
        emit(line)
      end
      dbs = @attached.select { |_, v| v == :yes }.keys.sort
      db = dbs.empty? || @rng.chance(500) ? nil : @rng.pick(dbs)
      emit(db ? "compact #{db}" : "compact")
      fault_kills_owner(line) if faulted
    end

    # A fault on a host step that runs in the lowest running process (compaction, a key step) kills the
    # owner of whichever database it touched, or with one process or a power loss every process. The
    # model cannot name that owner, so it forgets sessions only when every process dies: a writer in a
    # process that died is then skipped by the runner, which costs only the steps that name it.
    def fault_kills_owner(line)
      if !@service || line.start_with?("fault power_loss") || @procs.length < 2
        kill_sessions
      else
        owner_crashed
      end
    end

    # A credential change or a rekey (slice S12, encryption.md §5) to host key 1–3 of main or, half the
    # time when one is attached, a file attachment (S13). A rekey may instead decrypt the database
    # (`plain`, the profile's `conversion` chance), and a rekey of a plaintext database encrypts it. A
    # fault may land at any of the change's barriers (between its two key-block writes) or the rekey's
    # (as compaction's); recovery must then open with exactly one of the old and new keys. A rekey fails
    # 55006 with a session open, and a credential change of a plaintext database 28P03, which the model
    # records like any outcome.
    def key_step(kind)
      faulted = @rng.chance(@p.dig("faults", "key_fault"))
      if faulted
        k = @rng.chance(500) ? "power_loss survive=#{draw('survive')} tear=#{draw('tear')}" : "process_crash issue=#{draw('issue')}"
        line = "fault #{k} nth=#{@rng.range(1, 3)}"
        emit(line)
      end
      dbs = @attached.select { |_, v| v == :yes }.keys.sort
      db = dbs.empty? || @rng.chance(500) ? nil : @rng.pick(dbs)
      target = kind == "rekey" && @p["conversion"].positive? && @rng.chance(@p["conversion"]) ? "plain" : @rng.range(1, 3)
      emit(["#{kind} #{target}", db].compact.join(" "))
      @stale_pids |= @procs - [@procs.min] if @service
      fault_kills_owner(line) if faulted
    end

    # Replace a genuine page of main with an older genuine version of it, at a page the given pointer
    # kind names (S13, encrypted.md §2). Like corrupt, the runner ends every session cleanly first and
    # puts the page back afterwards.
    def replay(kind = nil)
      return if @service

      emit("replay #{kind || @rng.pick(REPLAY_KINDS)}")
      @writer = nil
      @working = nil
      @readers.clear
    end

    # Copy one of main's earlier backups over it (S13): the j-th newest that succeeded, or the oldest.
    # Every process ends cleanly first. Main goes back to the backup's generation, so every later
    # commit diverges from the history the backup was taken in; whatever the model knew of main's
    # tables since is uncertain.
    def restore
      return if @backups.zero?

      emit("restore #{@rng.range(1, 3)}")
      @writer = nil
      @working = nil
      @readers.clear
      @procs = [0]
      processes_restarted
      @committed.each_value { |t| t.maybe = true if db_of(t.name) == "main" }
      flushed # every process ended cleanly, and the copy replaced main durably
    end

    # A backup of main (page-service.md §9) in either form, from a random running process: it pins
    # like a reader and never waits for the writer. A fault may land in its file writes (the temp
    # file's sync, the directory's) or, in a service trace, end the connection its page reads use.
    def backup
      form = @rng.chance(500) ? "page_identical" : "compacted"
      @backups += 1
      pid = @service ? @rng.pick(@procs) : 0
      faulted = @rng.chance(@p.dig("faults", "backup_fault"))
      if faulted
        kind = if @service && @rng.chance(400)
                 "disconnect nth=#{@rng.range(1, @p.dig("faults", "frames_max") || 8)}"
               elsif @rng.chance(500) || (@service && @procs.length > 1)
                 # With several processes a process crash kills only the owner, which the model
                 # cannot name, so it would lose track of the running processes; a power loss kills
                 # them all.
                 "power_loss survive=#{draw('survive')} tear=#{draw('tear')} nth=#{@rng.range(1, 2)}"
               else
                 "process_crash issue=#{draw('issue')} nth=#{@rng.range(1, 2)}"
               end
        line = "fault #{kind}"
        emit(line)
      end
      # A faulted backup runs in the lowest running process (no ` p<N>`), so the step never skips and
      # its fault always fires: the model must not forget sessions a skipped step left alive.
      emit(@service && !faulted ? "backup #{form} p#{pid}" : "backup #{form}")
      return unless faulted

      # The fault kills the owner (or, on a power loss or with one process, every process), not
      # necessarily the backup's process, so a writer elsewhere may live on: forget the sessions only
      # when every process dies.
      if line.start_with?("fault disconnect")
        @writer_cut = true if @writer # a lost connection kills no process, but may be the writer's
      elsif !@service || line.start_with?("fault power_loss") || @procs.length < 2
        kill_sessions
      else
        owner_crashed
      end
    end

    def crash_power
      emit("crash power survive=#{draw('survive')} tear=#{draw('tear')}")
      kill_sessions
    end

    # --- attachments, corruption, and temp tables -----------------------------------------------

    def db_of(name) = name.include?(".") ? name.split(".").first : "main"

    # A database a write may target: main, or an attachment known to be attached.
    def usable?(db) = db == "main" || @attached[db] == :yes

    # Attach a file database (creating its file if it does not exist). Attaching takes the writer gate,
    # so it waits for no writer; a fault may crash create at its temp-file or directory barrier. In a
    # service trace every running process attaches it, main's owner first (page-service.md §5.5), and a
    # fault kills that owner like any other.
    def attach
      return if @writer || @p["attachments"].zero?

      name = "a#{@rng.range(1, @p['attachments'])}"
      faulted = @attached[name] != :yes && @rng.chance(@p.dig("faults", "attach_fault"))
      if faulted
        kind = @rng.chance(500) ? "power_loss survive=#{draw('survive')} tear=#{draw('tear')}" : "process_crash issue=#{draw('issue')}"
        line = "fault #{kind} nth=#{@rng.range(1, 3)}"
        emit(line)
      end
      emit("attach #{name}")
      was = @attached[name]
      if faulted
        @service ? fault_kills(line, nil) : kill_sessions
        @attached[name] = :maybe
      else
        @attached[name] = :yes
      end
      # A crashed create may have left no file: whatever the model knew of its tables is uncertain.
      return if was == :yes

      @committed.each_value { |t| t.maybe = true if db_of(t.name) == name }
    end

    # Bit rot in the main file (simulation-testing.md §6.3): the runner ends every session cleanly,
    # flips bits, reads everything back, and repairs the bits.
    def corrupt
      return if @service

      reseal = @rng.chance(@p.dig("faults", "reseal")) ? " reseal=1" : ""
      emit("corrupt flips=#{@rng.range(*@p.dig('faults', 'flips'))}#{reseal}")
      @writer = nil
      @working = nil
      @readers.clear
    end

    # Session-local temp tables in the write session: past temp_buffers they spill to a scratch file
    # (temp-tables.md §6), whose operations a spill fault can fail.
    def temp_statement(action)
      return unless @writer && !@aborted

      case action
      when "temp_table"
        return if @temps.length >= 2

        name = fresh("tmp")
        @temps[name] = 1
        on("CREATE TEMP TABLE #{name} (id i64 PRIMARY KEY, v text)")
      when "temp_insert"
        return if @temps.empty?

        name = @rng.pick(@temps.keys.sort)
        lo = @temps[name]
        hi = lo + @rng.range(10, 120) - 1
        @temps[name] = hi + 1
        spill_on("INSERT INTO #{name} SELECT g, #{text_expr('g')} FROM generate_series(#{lo}, #{hi}) g")
      else
        return if @temps.empty?

        name = @rng.pick(@temps.keys.sort)
        # The last shape sorts every row, so a small work_mem spills its runs.
        sql = case @rng.range(0, 2)
              when 0 then "SELECT count(*), sum(length(v)) FROM #{name}"
              when 1 then "SELECT id, v FROM #{name} ORDER BY md5(v) LIMIT #{@rng.range(5, 40)}"
              else "SELECT id, md5(v) FROM #{name} ORDER BY md5(v), id"
              end
        spill_on(sql)
      end
    end

    # A statement that may spill, armed with a spill fault at the profile's rate. A fault ends the
    # process, like every fault.
    def spill_on(sql, sid = @writer, knob = "temp_buffers")
      rate = @p.dig("faults", "spill_fault")
      faulted = rate.positive? && @knobs[knob].to_i.positive? && @rng.chance(rate)
      emit("fault spill_error p=#{draw('io_p')}") if faulted
      emit("on #{sid} #{sql}")
      fault_kills("fault spill_error", @pid_of[sid]) if faulted
    end

    def crash_process
      emit("crash process")
      kill_sessions
    end

    # Every crash ends every session of the crashed Database (simulation-testing.md §5).
    def kill_sessions
      crashed
      processes_restarted
      @writer = nil
      @working = nil
      @readers.clear
      @procs = [0]
    end

    # A permille fault parameter. A quarter of the draws take the range's extreme — every write lands
    # (survive/issue 1000) or none is torn (tear 0) — so complete in-flight generations, which a
    # random subset rarely produces, are recovered often enough to exercise that path.
    def draw(key)
      lo, hi = @p.dig("faults", key)
      if @rng.chance(250)
        return key == "tear" ? 0 : 1000 if %w[survive issue tear].include?(key)
      end
      @rng.range(lo, hi)
    end

    # ` nth=K` for a commit's crash fault, so it can land at a later barrier than the first (after a
    # stabilization sync, say). Drawn only when the profile asks, so other traces are unchanged.
    def nth
      max = @p.dig("faults", "nth_max")
      max > 1 ? " nth=#{@rng.range(1, max)}" : ""
    end

    def fault_line
      kinds = %w[power_loss process_crash io_error_write io_error_sync read_error enospc disconnect]
      case @rng.weighted(@p["faults"].slice(*kinds))
      when "power_loss" then "fault power_loss survive=#{draw('survive')} tear=#{draw('tear')}#{nth}"
      when "process_crash" then "fault process_crash issue=#{draw('issue')}#{nth}"
      when "io_error_write" then "fault io_error op=write p=#{draw('io_p')}"
      when "read_error" then "fault read_error p=#{draw('io_p')}"
      when "enospc" then "fault enospc"
      when "disconnect" then "fault disconnect nth=#{@rng.range(1, @p.dig("faults", "frames_max") || 8)}"
      else "fault io_error op=sync nth=#{@rng.range(1, 2)}"
      end
    end

    # After a faulted commit the outcome is unknown: anything the transaction changed may or may not
    # have landed. Keep the union of both schemas, every difference marked maybe.
    def merge_uncertain
      return if @aborted || @working.nil?

      @committed = union_schemas(@committed, @working)
      remember_unflushed
    end

    # The union of two schemas: a table in both alike stays as it is; any other is kept with every
    # column, index and materialized view either side has, the larger next_id, and maybe set.
    def union_schemas(committed, working)
      merged = {}
      (committed.keys | working.keys).sort.each do |name|
        c = committed[name]
        w = working[name]
        if c && w && c.same?(w)
          merged[name] = c.deep_dup
          next
        end
        base = (w || c).deep_dup
        if c && w
          c.cols.each { |col| base.cols << col.dup unless base.cols.any? { |b| b[0] == col[0] } }
          c.indexes.each { |n, d| base.indexes[n] ||= d.dup }
          (c.matviews || {}).each { |n, m| (base.matviews ||= {})[n] ||= m.dup }
          base.next_id = [c.next_id, w.next_id].max
        end
        base.maybe = true
        merged[name] = base
      end
      merged
    end

    # A crash ended a process. In a relaxed trace it may have lost every commit since the last flush
    # (the owner's, in a service trace: the model cannot name it, so any crash counts), so every table
    # changed since then becomes maybe, a dropped one comes back as maybe, and a writer that lived on
    # in another process sees the same uncertainty.
    def crashed
      @after_crash = true
      return unless @relaxed

      @committed = union_schemas(@unflushed, @committed)
      @working = union_schemas(@unflushed, @working) if @working
      remember_unflushed
    end

    # Every process ended (a reopen, a restore, a crash of them all), so none is dead unbeknownst to the
    # model, holds a stale key, or can fire an armed revocation.
    def processes_restarted
      @lost_owner = false
      @stale_pids = []
      @revoke_armed = false
    end

    # A fault killed the owner of a database, which the model cannot name, while other processes ran.
    def owner_crashed
      crashed
      @lost_owner = true
    end

    # Fold the committed schema into the union since the last flush, so a later crash can bring back
    # any state it passed through (a table dropped since keeps the largest next_id it reached).
    def remember_unflushed
      @unflushed = union_schemas(@unflushed, @committed) if @relaxed
    end

    # A known flush point: everything committed is durable.
    def flushed
      @unflushed = @committed.transform_values(&:deep_dup) if @relaxed
    end

    # --- statements in the write session --------------------------------------------------------

    def writer_statement(action)
      return unless @writer
      return if @aborted # only commit/rollback make sense in a failed block

      # A transaction that has not chosen its database may open an attachment with a new table.
      rate = @p["attached_writes"]
      if @txdb.nil? && rate.positive? && @attached.value?(:yes) && @rng.chance(rate / 4) &&
         @working.keys.none? { |n| db_of(n) != "main" && usable?(db_of(n)) }
        return create_table
      end
      case action
      when "insert" then insert
      when "update" then update
      when "update_narrow" then update_narrow
      when "delete" then delete
      when "truncate" then truncate
      when "upsert" then upsert
      when "create_table" then create_table
      when "drop_table" then drop_table
      when "create_index" then create_index
      when "drop_index" then drop_index
      when "add_column" then add_column
      when "drop_column" then drop_column
      when "analyze" then analyze
      when "reindex" then reindex
      when "sequence" then sequence
      when "invalid" then invalid
      when "enum_label" then enum_label
      when "domain_alter" then domain_alter
      when "matview" then matview
      when "catalog_split" then catalog_split
      when "noop" then noop
      end
    end

    def on(sql)
      @tx_dirty = true
      emit("on #{@writer} #{sql}")
    end

    # Catalog-splitting DDL (catalog-tree.md §8 step 4): views on main whose definitions are long
    # literals, sized against the page, created and dropped several at a time, so the catalog tree's
    # leaves split and merge (and its bodies take the compressed and out-of-line forms). The views read
    # no table, so no other statement depends on them; IF [NOT] EXISTS keeps every statement valid
    # whether or not an uncertain commit landed. A dropped view whose transaction rolls back is
    # forgotten, which only leaves it in the catalog.
    def catalog_split
      return unless @txdb.nil? || @txdb == "main"

      @txdb = "main"
      if @catviews.empty? || (@catviews.length < 12 && @rng.chance(600))
        @rng.range(1, 4).times do
          name = fresh("cv")
          pad = Array.new(@rng.range(@page_size / 8, @page_size * 3 / 2)) { "0123456789abcdef"[@rng.range(0, 15)] }.join
          pad = pad[0, pad.length / 2] * 2 if @rng.chance(400) # compressible
          on("CREATE VIEW IF NOT EXISTS #{name} AS SELECT '#{pad}' AS pad")
          @catviews << name
        end
      else
        names = @catviews.sort.select { @rng.chance(500) }
        names = [@rng.pick(@catviews.sort)] if names.empty?
        on("DROP VIEW IF EXISTS #{names.join(', ')}")
        @catviews -= names
      end
    end

    # A commit that changes no page (catalog-tree.md §13.1): re-adding a column that exists, as the first
    # statement of its transaction, then committing. Through a page client such a commit puts the
    # database entry unchanged, so its delta still lists a page. Re-establishing an uncertain table
    # first makes the commit an ordinary one.
    def noop
      return if @tx_dirty

      t = pick_table
      return unless t

      on("ALTER TABLE #{t.name} ADD COLUMN IF NOT EXISTS id i64")
      commit
    end

    # The owner revokes the write transaction a page client holds through it, as its idle-in-transaction
    # timeout would (page-service.md §11.1; the simulation runs with owner timers off): the client's
    # next write-path request fails 25P03, and so does its commit. The model does not track which
    # process owns, and an owner's own writer is not revoked, so the transaction's changes become
    # uncertain, as a faulted commit's do.
    def revoke
      return unless @writer && @tx_dirty && !@aborted && @procs.length > 1

      if @rng.chance(500)
        # Armed: the owner revokes the next page-client commit once it has planned, with its remap
        # list installed (deferred-interior.md §9.11). A commit through the owner itself leaves it
        # armed for a later client commit.
        emit("revoke commit")
        emit("commit #{@writer}")
        @revoke_armed = true
      else
        emit("revoke")
        emit(@rng.chance(800) ? "commit #{@writer}" : "rollback #{@writer}")
      end
      merge_uncertain
      @writer = nil
      @working = nil
    end

    # A table the working transaction can use, re-established first if its existence is uncertain.
    def pick_table(only_main: false)
      names = @working.keys.select do |n|
        db = db_of(n)
        usable?(db) && (@txdb.nil? || db == @txdb) && (!only_main || db == "main")
      end
      return nil if names.empty?

      # A transaction that has not chosen its database yet prefers the attachments' tables.
      rate = @p["attached_writes"]
      if @txdb.nil? && rate.positive? && names.any? { |n| db_of(n) != "main" } && @rng.chance(rate)
        names = names.reject { |n| db_of(n) == "main" }
      end
      t = @working[@rng.pick(names.sort)]
      @txdb = db_of(t.name)
      ensure_table(t)
      t
    end

    def ensure_table(t)
      return unless t.maybe

      on("CREATE TABLE IF NOT EXISTS #{t.name} (#{column_defs(t.cols.first(t.orig))})")
      t.cols.drop(t.orig).each do |name, type, _|
        on("ALTER TABLE #{t.name} ADD COLUMN IF NOT EXISTS #{name} #{type}")
      end
      t.indexes.sort.each { |n, index| on(index_sql(n, t.name, *index)) }
      # A materialized view of an uncertain table may or may not exist, and may be unpopulated: it is
      # re-created if missing, its index likewise, and refreshed so it is populated for certain.
      (t.matviews || {}).sort.each do |name, m|
        on("CREATE MATERIALIZED VIEW IF NOT EXISTS #{name} AS #{matview_body(m.shape, t.name)}")
        on(matview_index_sql(name, m.shape)) if m.unique
        on("REFRESH MATERIALIZED VIEW #{name}")
        m.populated = true
      end
      t.maybe = false
    end

    def column_defs(cols)
      cols.map { |name, type, _| name == "id" ? "id i64 PRIMARY KEY" : "#{name} #{type}" }.join(", ")
    end

    # am: nil (B-tree), true (GiST) or :gin; where: a partial index's predicate, or nil.
    # A named GiST class applies to the last key, after any additional integer key.
    def index_sql(name, table, col, unique, am, where, opclass)
      using = am == :gin ? " USING gin" : am ? " USING gist" : ""
      col = "#{col} #{opclass}" if opclass
      "CREATE #{unique ? 'UNIQUE ' : ''}INDEX IF NOT EXISTS #{name} ON #{table}#{using} (#{col})" +
        (where ? " WHERE #{where}" : "")
    end

    # max_tables bounds each database's tables.
    def create_table
      dbs = @attached.select { |_, v| v == :yes }.keys.sort
      db = @txdb || (dbs.empty? || !@rng.chance(@p["attached_writes"]) ? "main" : @rng.pick(dbs))
      return if @working.keys.count { |n| db_of(n) == db } >= @p["max_tables"]

      @txdb = db
      name = db == "main" ? fresh("t") : "#{db}.#{fresh('t')}"
      cols = [["id", "i64", :key]]
      n = @rng.range(1, 4)
      types = @p["gist"].positive? ? %w[i32 i64 text text bytea i32range] : %w[i32 i64 text text bytea]
      # An enum column lives in main only: an attached database has no `mood` type.
      types += %w[mood mood[]] if @p["enum"].positive? && db == "main"
      # A domain column likewise lives in main only (domain.md §1).
      types += %w[posint posint[]] if @p["domain"].positive? && db == "main"
      # Array element typmods (array.md §13) need no catalog object, so any database may hold them.
      types += ARRAY_TYPMOD_TYPES if @p["array_typmod"].positive?
      types += BPCHAR_TYPES if @p["bpchar"].positive?
      types += DECIMAL_WIDE_TYPES if @p["decimal_wide"].positive?
      types += TIME_TYPES if @p["time"].positive?
      types += HOST_INET_TYPES if @p["host_inet"].positive? && db == "main"
      types += %w[i32[]] if @p["gin"].positive?
      types += HOST_LAYOUTS_TYPES if @p["host_layouts"].positive? && db == "main"
      types += HOST_CLASS_RULE_TYPES if @p["host_class_rule"].positive? && db == "main"
      types += HOST_CLASS_LANES_TYPES if @p["host_class_lanes"].positive? && db == "main"
      types += %w[hpos] if @p["host_persisted"].positive? && db == "main"
      types += %w[hgen] if @p["host_persisted_generic"].positive? && db == "main"
      types += %w[band64] if @p["host_int_gist"].positive? && db == "main"
      types += %w[wordset] if @p["host_gin"].positive? && db == "main"
      types += JSONPATH_TYPES if @p["jsonpath"].positive?
      types += bool_types(db)
      # A bool-heavy table (the `bool` knob): every column a bool, so a leaf holds many rows of bits.
      types = bool_types(db) if !bool_types(db).empty? && @rng.chance(@p["bool"])
      n.times do |i|
        type = @rng.pick(types)
        cols << ["c#{i + 1}", type, %w[i64 icase].include?(type) ? :key : :plain]
      end
      # A generated column (generated-columns.md): its slot is computed (stored) or NULL (virtual).
      cols << ["g#{n + 1}", generated_decl, :generated] if @p["generated"].positive? && @rng.chance(600)
      cols << ["h#{n + 1}", host_generated_decl, :generated] if host_persisted?(db) && @rng.chance(600)
      t = Table.new(name: name, cols: cols, orig: cols.length, next_id: 1, indexes: {}, maybe: false,
                    matviews: {})
      @working[name] = t
      on("CREATE TABLE #{name} (#{column_defs(cols)})")
    end

    # DROP TABLE and DROP INDEX name main's objects only (the grammar takes no database qualifier).
    def drop_table
      return if @working.length <= 1 || (@txdb && @txdb != "main")

      names = @working.keys.select { |n| db_of(n) == "main" }
      return if names.empty?

      t = @working[@rng.pick(names.sort)]
      @txdb = "main"
      @working.delete(t.name)
      @posint_array_dropped ||= t.cols.any? { |_, type, _| type == "posint[]" }
      @freed = true
      # CASCADE drops the table's materialized views with it (the only objects that depend on it).
      on("DROP TABLE IF EXISTS #{t.name}#{@p.dig('weights', 'matview').positive? ? ' CASCADE' : ''}")
    end

    # Materialized views (materialized-views.md, format v63) over one main table: create (with or
    # without data), refresh (with or without data, CONCURRENTLY once it has its unique index and is
    # populated), index, analyze, and drop, interleaved with the DML on the table. A fill empties the
    # table half's trees and refills them, so commits reclaim the old pages.
    MATVIEW_SHAPES = %w[filter group].freeze

    def matview_body(shape, table)
      case shape
      when "filter" then "SELECT id, id % 7 AS g FROM #{table} WHERE id % 3 <> 0"
      else "SELECT id % 5 AS k, count(*) AS n, max(id) AS top FROM #{table} GROUP BY 1"
      end
    end

    def matview_index_sql(name, shape)
      "CREATE UNIQUE INDEX IF NOT EXISTS #{name}_u ON #{name} (#{shape == 'filter' ? 'id' : 'k'})"
    end

    def matview
      t = pick_table(only_main: true) or return
      t.matviews ||= {}
      if t.matviews.empty? || (t.matviews.length < 2 && @rng.chance(250))
        name = fresh("mv")
        shape = @rng.pick(MATVIEW_SHAPES)
        data = @rng.chance(800)
        t.matviews[name] = MatView.new(shape: shape, populated: data, unique: false)
        return on("CREATE MATERIALIZED VIEW #{name} AS #{matview_body(shape, t.name)}#{data ? '' : ' WITH NO DATA'}")
      end
      name = @rng.pick(t.matviews.keys.sort)
      m = t.matviews[name]
      case @rng.range(0, 9)
      when 0..3
        concurrently = m.populated && m.unique && @rng.chance(400) ? " CONCURRENTLY" : ""
        m.populated = true
        on("REFRESH MATERIALIZED VIEW#{concurrently} #{name}")
      when 4
        m.populated = false
        on("REFRESH MATERIALIZED VIEW #{name} WITH NO DATA")
      when 5, 6
        return on("ANALYZE #{name}") if m.unique

        m.unique = true
        on(matview_index_sql(name, m.shape).sub(" IF NOT EXISTS", ""))
      when 7
        on("ANALYZE #{name}")
      else
        t.matviews.delete(name)
        @freed = true
        on("DROP MATERIALIZED VIEW #{name}")
      end
    end

    # GiST result descriptors (v90) for queries as well as DDL. Every table has an i64 id.
    GIST_EXPRESSIONS = {
      "(id % 500)" => "i64",
      "i32range((id % 500)::i32, (id % 500)::i32 + 7)" => "i32range",
      "band64(id % 500)" => "band64"
    }.freeze

    # A GiST index on a range column or expression, a GIN index on an `i32[]` one (the `gin` knob), otherwise a
    # B-tree on an integer one or a host type's (`icase` by its custom key, `step64(10)` and
    # `bounded(8)` by their bodies, `tag(3)` and `scaled(4)` by their uses' class keys). A key column (i64 or icase) may be uniquely indexed.
    def create_index
      t = pick_table or return
      cols = t.cols.drop(1).select { |_, type, _| %w[i32 i64 i32range mood posint char(12) numeric(30,4) time i32[] inet cidr icase step64(10) bounded(8) tag(3) scaled(4) boolean flag celsius money2(8,2) lapse(1) tod band64 wordset].include?(type) }
      return if cols.empty?

      col, type, role = @rng.pick(cols)
      # Keep the class separate from the column name used in GiST probes, and replay it
      # unchanged if a fault leaves the index's existence uncertain.
      opclass = "band_eq_ops" if type == "band64" && @rng.chance(500)
      # An exclusion over a host operator (builtin-registration.md §7 step 7d): inet_ops' `&&`, or
      # band64's `=`, beside the key's `=`, so no two rows ever conflict (the generator cannot
      # predict a 23P01, which would abort its transaction) while every write probes the host
      # component. Not recorded as an index: its backing index goes with the constraint.
      if @p["host_gist_exclude"].positive? && db_of(t.name) == "main" && %w[inet cidr band64].include?(type) && @rng.chance(500)
        key = opclass ? "#{col} #{opclass}" : col
        on("ALTER TABLE #{t.name} ADD CONSTRAINT #{fresh('xc')} EXCLUDE USING gist (id WITH =, #{key} WITH #{type == 'band64' ? '=' : '&&'})")
        return
      end
      am = { "i32range" => true, "inet" => true, "cidr" => true, "band64" => true, "i32[]" => :gin, "wordset" => :gin }[type]
      unique = role == :key && @rng.chance(500)
      if @p["gist"].positive? && @rng.chance(250)
        choices = GIST_EXPRESSIONS.keys
        choices = choices.reject { |k| GIST_EXPRESSIONS[k] == "band64" } unless @p["host_int_gist"].positive? && db_of(t.name) == "main"
        col = @rng.pick(choices)
        am, unique = true, false
        opclass = GIST_EXPRESSIONS[col] == "band64" ? "band_eq_ops" : nil
      end
      name = fresh("ix")
      # A partial GiST index (gist.md §5.1) holds only the rows its predicate admits.
      where = am == true && @p["gist_partial"].positive? && @rng.chance(@p["gist_partial"]) ? "id % 3 <> 0" : nil
      # A multi-column GiST index (gist.md §5.2) adds an integer key column (the scalar `=` opclass).
      if am == true && @p["gist_multicol"].positive? && @rng.chance(@p["gist_multicol"])
        ints = t.cols.drop(1).select { |_, ty, _| %w[i32 i64].include?(ty) }
        col = "#{@rng.pick(ints)[0]}, #{col}" unless ints.empty?
      end
      t.indexes[name] = [col, unique, am, where, opclass]
      on(index_sql(name, t.name, *t.indexes[name]).sub(" IF NOT EXISTS", ""))
    end

    def drop_index
      t = pick_table(only_main: true) or return
      return if t.indexes.empty?

      name = @rng.pick(t.indexes.keys.sort)
      t.indexes.delete(name)
      on("DROP INDEX #{name}")
    end

    def add_column
      t = pick_table or return
      return if t.cols.length >= 7

      type = @rng.pick(%w[i32 text] + (@p["array_typmod"].positive? ? ARRAY_TYPMOD_TYPES : []) +
                       (@p["bpchar"].positive? ? BPCHAR_TYPES : []) +
                       (@p["decimal_wide"].positive? ? DECIMAL_WIDE_TYPES : []) +
                       (@p["time"].positive? ? TIME_TYPES : []) +
                       (@p["host_inet"].positive? && db_of(t.name) == "main" ? HOST_INET_TYPES : []) +
                       (@p["gin"].positive? ? %w[i32[]] : []) +
                       (@p["host_layouts"].positive? && db_of(t.name) == "main" ? HOST_LAYOUTS_TYPES : []) +
                       (@p["host_class_rule"].positive? && db_of(t.name) == "main" ? HOST_CLASS_RULE_TYPES : []) +
                       (@p["host_class_lanes"].positive? && db_of(t.name) == "main" ? HOST_CLASS_LANES_TYPES : []) +
                       (@p["host_persisted"].positive? && db_of(t.name) == "main" ? %w[hpos] : []) +
                       (@p["host_persisted_generic"].positive? && db_of(t.name) == "main" ? %w[hgen] : []) +
                       (@p["host_int_gist"].positive? && db_of(t.name) == "main" ? %w[band64] : []) +
                       (@p["host_gin"].positive? && db_of(t.name) == "main" ? %w[wordset] : []) +
                       (@p["jsonpath"].positive? ? JSONPATH_TYPES : []) +
                       bool_types(db_of(t.name)))
      name = "c#{t.cols.length}x#{@next['col'] += 1}"
      if @p["generated"].positive? && @rng.chance(400)
        t.cols << [name, generated_decl, :generated]
        return on("ALTER TABLE #{t.name} ADD COLUMN #{name} #{generated_decl_of(t.cols.last)}")
      end
      if host_persisted?(db_of(t.name)) && @rng.chance(300)
        t.cols << [name, host_generated_decl, :generated]
        return on("ALTER TABLE #{t.name} ADD COLUMN #{name} #{generated_decl_of(t.cols.last)}")
      end
      t.cols << [name, type, :plain]
      on("ALTER TABLE #{t.name} ADD COLUMN #{name} #{type}")
    end

    # ALTER TABLE … DROP COLUMN of a column ADD COLUMN added that no index keys. With add_column it moves
    # types in and out of the file's type directory (format v74, layout-classes.md §13.8 item 2): the
    # drop of a type's last use removes its entry and renumbers the types after it, rewriting every
    # catalog entry that references them, under faults; each reopen's digest (jed_columns renders
    # every column's type and typmod) checks that they read back.
    def drop_column
      t = pick_table or return
      keyed = t.indexes.values.map { |col, *| col.to_s }
      names = t.cols.drop(t.orig).map(&:first).reject { |n| keyed.any? { |k| k.include?(n) } }
      return if names.empty?

      name = @rng.pick(names.sort)
      t.cols.reject! { |c| c[0] == name }
      on("ALTER TABLE #{t.name} DROP COLUMN #{name}")
    end

    # A generated column's declaration over the immutable id: virtual (the bare form) or stored, an
    # i64 or a text one (generated-columns.md §1).
    def generated_decl
      kind = @rng.pick(["", " VIRTUAL", " STORED"])
      expr = @rng.pick(["id * 3", "id % 7 + 1", "'k' || id::text"])
      type = expr.start_with?("'") ? "text" : "i64"
      "#{type} GENERATED ALWAYS AS (#{expr})#{kind}"
    end

    def generated_decl_of(col) = col[1]

    # Whether a table in db may take a stored generated column over a layouts host function (the
    # `host_persisted` and `host_persisted_generic` knobs, main only).
    def host_persisted?(db)
      db == "main" && (@p["host_persisted"].positive? || @p["host_persisted_generic"].positive?)
    end

    # A stored generated column over a layouts host function, concrete (`host_persisted`) or generic
    # (`host_persisted_generic`).
    def host_generated_decl
      exprs = (@p["host_persisted"].positive? ? HOST_PERSISTED_EXPRS : []) +
              (@p["host_persisted_generic"].positive? ? HOST_PERSISTED_GENERIC_EXPRS : [])
      type, expr = @rng.pick(exprs)
      "#{type} GENERATED ALWAYS AS (#{expr}) STORED"
    end

    def analyze
      t = pick_table or return
      on("ANALYZE #{t.name}")
    end

    # REINDEX TABLE rebuilds every index of the table in place (indexes.md §10): fresh index trees,
    # the old ones left as orphans for the commit's free-list reclamation.
    def reindex
      t = pick_table or return
      on("REINDEX TABLE #{t.name}")
    end

    # A sequence may have been lost with a rolled-back or faulted transaction, so every use
    # re-establishes it first; nextval is transactional (sequences.md), so its value needs no model.
    def sequence
      return if @txdb && @txdb != "main"

      @txdb = "main"
      name = @sequences.empty? || @rng.chance(300) ? fresh("s") : @rng.pick(@sequences.sort)
      @sequences << name unless @sequences.include?(name)
      on("CREATE SEQUENCE IF NOT EXISTS #{name}")
      on("SELECT nextval('#{name}')")
    end

    # ALTER TYPE … ADD VALUE (enum.md §1.1): a fresh label appended, or placed before / after one of the
    # first labels. IF NOT EXISTS keeps it valid when a faulted commit's label may or may not exist.
    # ADD VALUE writes main's catalog, so it joins only a transaction that writes main.
    def enum_label
      return unless @p["enum"].positive?
      return if @txdb && @txdb != "main"

      @txdb = "main"
      label = fresh("l")
      position = case @rng.range(0, 2)
                 when 0 then ""
                 when 1 then " BEFORE '#{@rng.pick(ENUM_LABELS)}'"
                 else " AFTER '#{@rng.pick(ENUM_LABELS)}'"
                 end
      on("ALTER TYPE mood ADD VALUE IF NOT EXISTS '#{label}'#{position}")
    end

    # ALTER DOMAIN (domain.md §5), rewriting the domain's catalog entry under faults: a check every
    # generated value satisfies (added NOT VALID, or validated by a scan of the posint columns), a
    # check dropped, the default set or dropped. IF EXISTS / fresh names keep each statement valid
    # whether or not a faulted commit landed. ALTER DOMAIN writes main's catalog. A validated ADD is
    # refused 0A000 while any column holds posint inside an array, so it is NOT VALID whenever a
    # posint[] column may exist: in a table of the model, or in one whose drop a fault may have lost.
    def domain_alter
      return unless @p["domain"].positive?
      return if @txdb && @txdb != "main"

      @txdb = "main"
      case @rng.range(0, 3)
      when 0
        not_valid = @rng.chance(500) || posint_array_may_exist?
        on("ALTER DOMAIN posint ADD CONSTRAINT #{fresh('dc')} CHECK (VALUE < 1000000)#{' NOT VALID' if not_valid}")
      when 1 then on("ALTER DOMAIN posint DROP CONSTRAINT IF EXISTS dc#{@rng.range(1, [@next['dc'], 1].max)}")
      when 2 then on("ALTER DOMAIN posint SET DEFAULT #{@rng.range(0, 999)}")
      else on("ALTER DOMAIN posint DROP DEFAULT")
      end
    end

    def posint_array_may_exist?
      @posint_array_dropped || @working.each_value.any? { |t| t.cols.any? { |_, type, _| type == "posint[]" } }
    end

    def invalid
      on(@rng.pick(["INSERT INTO no_such_table VALUES (1)", "SELECT 1 / 0",
                    "INSERT INTO #{@working.keys.min || 'no_such_table'} (id) VALUES (NULL)"]))
      @aborted = true
    end

    def insert
      t = pick_table or return
      return if t.next_id > @p["max_rows"]

      lo = t.next_id
      hi = lo + @rng.range(*@p["batch"]) - 1
      t.next_id = hi + 1
      written = t.cols.reject { |_, _, role| role == :generated }
      cols = written.map(&:first).join(", ")
      exprs = written.map { |name, type, role| value_expr(name, type, role, "g") }.join(", ")
      on("INSERT INTO #{t.name} (#{cols}) SELECT #{exprs} FROM generate_series(#{lo}, #{hi}) g")
    end

    def upsert
      t = pick_table(only_main: true) or return # ON CONFLICT is 0A000 on an attachment table
      return if t.next_id > @p["max_rows"]

      lo = @rng.range(1, t.next_id)
      hi = lo + @rng.range(*@p["batch"]) - 1
      t.next_id = [t.next_id, hi + 1].max
      written = t.cols.reject { |_, _, role| role == :generated }
      cols = written.map(&:first)
      exprs = written.map { |name, type, role| value_expr(name, type, role, "g") }.join(", ")
      sets = written.drop(1).reject { |_, _, role| role == :key }.map { |name, _, _| "#{name} = excluded.#{name}" }
      action = sets.empty? ? "DO NOTHING" : "DO UPDATE SET #{sets.join(', ')}"
      on("INSERT INTO #{t.name} (#{cols.join(', ')}) SELECT #{exprs} FROM generate_series(#{lo}, #{hi}) g " \
         "ON CONFLICT (id) #{action}")
    end

    def update
      t = pick_table or return
      targets = t.cols.drop(1).reject { |_, _, role| %i[key generated].include?(role) }
      return if targets.empty? || t.next_id <= 1

      chosen = targets.select { @rng.chance(600) }
      chosen = [@rng.pick(targets)] if chosen.empty?
      sets = chosen.map { |name, type, role| "#{name} = #{update_expr(name, type, role)}" }.join(", ")
      on("UPDATE #{t.name} SET #{sets} WHERE #{range_predicate(t)}")
      probe = index_probe_sql(t)
      read_on(@writer, probe) if probe
    end

    # An UPDATE that assigns only a fixed-width column of a table that also has variable-width ones:
    # the rewrite carries each large value over in its stored form and keeps its overflow chain
    # (large-values.md §15). Half the time the WHERE also reads a variable-width column, which must
    # not stop the chain from being kept.
    def update_narrow
      t = pick_table or return
      return if t.next_id <= 1

      wide = t.cols.select { |_, type, _| %w[text bytea].include?(type) }
      narrow = t.cols.drop(1).select { |_, type, role| type == "i32" && role == :plain }
      return if wide.empty? || narrow.empty?

      name = @rng.pick(narrow)[0]
      where = range_predicate(t)
      where = "(#{where}) AND #{@rng.pick(wide)[0]} IS NOT NULL" if @rng.chance(500)
      on("UPDATE #{t.name} SET #{name} = (#{name} + 1) % 1000 WHERE #{where}")
    end

    def delete
      t = pick_table or return
      return if t.next_id <= 1

      @freed = true
      # Also cross run and leaf boundaries, with occasional surviving holes.
      predicate = if t.next_id > 513 && @rng.chance(250)
                    lo = @rng.range(1, t.next_id - 513)
                    span = "id BETWEEN #{lo} AND #{lo + @rng.range(512, 4096)}"
                    @rng.chance(500) ? "#{span} AND id % 257 <> 0" : span
                  else
                    range_predicate(t)
                  end
      on("DELETE FROM #{t.name} WHERE #{predicate}")
      read_on(@writer, "SELECT count(*) FROM #{t.name} WHERE #{predicate}")
      probe = index_probe_sql(t)
      read_on(@writer, probe) if probe
    end

    # TRUNCATE (grammar.md §65) replaces every tree of the table with an empty one and frees the old
    # pages without visiting a row: the leaf, overflow and index pages of a whole table at once.
    def truncate
      t = pick_table or return
      return if t.next_id <= 1

      @freed = true
      on("TRUNCATE #{t.name}")
    end

    def range_predicate(t)
      if @rng.chance(300)
        m = @rng.range(2, 7)
        "id % #{m} = #{@rng.range(0, m - 1)}"
      else
        lo = @rng.range(1, t.next_id - 1)
        "id BETWEEN #{lo} AND #{lo + @rng.range(0, 30)}"
      end
    end

    # --- value expressions ----------------------------------------------------------------------

    def value_expr(name, type, role, x)
      return x if name == "id"

      case type
      when "i32" then "(#{x} * #{@rng.range(1, 97)} + #{@rng.range(0, 50)}) % 1000"
      when "i64" then role == :key ? "#{x} * 7" : "#{x} * #{@rng.range(2, 1_000_003)}"
      when "text" then text_expr(x)
      when "bytea" then bytea_expr(x)
      when "i32range" then range_expr(x)
      when "mood" then enum_expr(x)
      when "mood[]" then "ARRAY[#{enum_expr(x)}, #{enum_expr("(#{x} + 1)")}]"
      when "posint", "hpos", "hgen" then "(#{x} * #{@rng.range(1, 97)} + #{@rng.range(0, 50)}) % 1000"
      when "posint[]" then "ARRAY[(#{x} % 1000)::posint, NULL]"
      # An array value must already have the column's array type (array.md §4: no element-wise
      # assignment cast, unlike PostgreSQL), so integer elements are cast to its element type.
      # Stored through the element typmod: decimals round to scale 2; a text element is cut to 8 by
      # the explicit cast, or fits on assignment (array.md §13).
      when "decimal(5,2)[]" then "ARRAY[(#{x} % 1000) / 7.0, NULL, (#{x} % 997)::decimal]"
      when "varchar(8)[]"
        @rng.chance(500) ? "ARRAY[md5(#{x}::text), NULL]::varchar(8)[]" : "ARRAY[substr(md5(#{x}::text), 1, 8)]"
      # A char(12) value is padded on assignment, or cut by the explicit cast (bpchar.md §3); a
      # bpchar keeps its padding and may be large; a char(4)[] pads each element.
      when "char(12)"
        @rng.chance(500) ? "md5(#{x}::text)::char(12)" : "substr(md5(#{x}::text), 1, 1 + #{x} % 12)"
      when "bpchar" then "(#{text_expr(x)} || '  ')::bpchar"
      when "char(4)[]" then "ARRAY[substr(md5(#{x}::text), 1, 2), NULL]::char(4)[]"
      # Each is stored through its typmod (decimal.md §2) and always fits: a negative scale rounds to
      # its power of ten, a scale above the precision keeps a small fraction.
      when "numeric(30,4)" then "(#{x}) % 100000 * 1234567890123.45678"
      when "numeric(38,-3)" then "(#{x}) % 1000003 * 98765432109876543210.0"
      when "numeric(5,-2)" then "(#{x}) % 9999900"
      when "numeric(3,5)" then "(#{x}) % 999 / 100000.0"
      when "numeric(4,-1)[]" then "ARRAY[((#{x}) % 99990)::numeric, NULL]"
      # Seconds and milliseconds of the day (time.md §6 wraps modulo a day); every 97th row is the
      # 24:00:00 end of day, the largest value. time(2) rounds the milliseconds on assignment; a
      # time(0)[] rounds each element.
      when "time"
        "CASE WHEN (#{x}) % 97 = 0 THEN time '24:00' ELSE time '00:00' + (#{x}) * interval '#{@rng.range(1, 86_399)} seconds' END"
      when "time(2)" then "time '00:00' + (#{x}) * interval '#{@rng.range(1, 86_399_999)} milliseconds'"
      when "time(0)[]" then "ARRAY[time '00:00' + (#{x}) * interval '1.5 seconds', NULL, time '24:00']"
      # Host types (host-types.md §11): an IPv4 address with host bits under a mask, every fifth an
      # IPv6 one; a cidr (the network of one); an inet[] with a NULL element.
      when "inet" then inet_expr(x)
      when "cidr" then "network(#{inet_expr(x)})"
      when "inet[]" then "ARRAY[#{inet_expr(x)}, NULL]"
      # band64 (builtin-registration.md §7 step 7c): signed values spread over many bands.
      when "band64" then "band64((#{x})::i64 * #{@rng.range(1, 97)} - #{@rng.range(0, 5000)})"
      # wordset (builtin-registration.md §7 step 7e): a few words drawn from a small vocabulary, so
      # rows share terms.
      when "wordset" then "('w' || ((#{x}) % #{@rng.range(3, 40)})::text || ',v' || ((#{x}) % #{@rng.range(2, 9)})::text)::text::wordset"
      # The layouts extension's types (host-types.md §11.1), each always valid for a store. An icase
      # key mixes the case of a prefix before the unique id, so two rows never fold to one key; a plain
      # icase repeats every 23 rows in either case. A bounded(8) is cut by its explicit cast, or fits
      # on assignment; a step64(10) takes the assignment cast from i64, rounded toward zero (negative
      # values too), or the explicit one; a bounded(4)[] cuts each element by the explicit cast.
      when "icase"
        if role == :key
          "(CASE WHEN (#{x}) % 2 = 0 THEN 'Key' ELSE 'kEY' END || (#{x})::text)::icase"
        else
          "(CASE WHEN (#{x}) % 3 = 0 THEN 'ROW' ELSE 'row' END || ((#{x}) % 23)::text)::icase"
        end
      when "bounded(8)"
        @rng.chance(500) ? "md5((#{x})::text)::bounded(8)" : "substr(md5((#{x})::text), 1, 1 + (#{x}) % 8)::bounded"
      when "step64(10)"
        k = @rng.range(1, 997)
        @rng.chance(500) ? "(#{x})::i64 * #{k} - #{@rng.range(0, 5000)}" : "((#{x})::i64 * #{k})::step64(10)"
      when "bounded(4)[]" then "ARRAY[md5((#{x})::text), NULL, 'ab']::bounded(4)[]"
      # The class-rule types (host-types.md §11.1), each always valid for a store: a tag(3) of one to
      # three digits, padded to three bytes on assignment; a scaled(4) within ±9999 and a scaled(12)
      # past the 32-bit range; a tag(2)[] whose elements are padded or cut by the explicit cast.
      when "tag(3)" then "substr(md5((#{x})::text), 1, 1 + (#{x}) % 3)::tag"
      when "scaled(4)" then "('#' || ((#{x}) * #{@rng.range(1, 997)} % 19999 - 9999))::scaled"
      when "scaled(12)" then "('#' || ((#{x})::i64 * #{@rng.range(1, 99_999)} - 4000000000))::scaled"
      when "tag(2)[]" then "ARRAY[md5((#{x})::text), NULL, 'a']::tag(2)[]"
      # The class-lane types (§7 step 6c item 6d), each always valid for a store and read through its
      # input: a celsius with one decimal, a money2 within its (8,2) typmod (rounded to cents on
      # assignment), a lapse cut to its precision, a doc, a tod up to 24:00:00, a celsius[] with a NULL.
      when "celsius" then "(((#{x}) % 2000 - 500)::text || '.' || ((#{x}) % 10)::text)::celsius"
      when "money2(8,2)" then "(((#{x}) * #{@rng.range(1, 997)} % 1999999 - 999999)::text || '.125')::money2"
      when "lapse(1)" then "(((#{x}) % 1000)::text || ' hours ' || ((#{x}) % 60)::text || '.37 seconds')::lapse"
      when "doc" then "('{\"k\": ' || (#{x})::text || ', \"a\": [true, null]}')::doc"
      when "tod" then "(((#{x}) % 25)::text || ':' || CASE WHEN (#{x}) % 25 = 24 THEN '00:00' ELSE ((#{x}) % 60)::text || ':07.5' END)::tod"
      when "celsius[]" then "('{' || ((#{x}) % 100)::text || ',NULL}')::celsius[]"
      when "jsonpath" then jsonpath_expr(x)
      when "jsonpath[]" then "ARRAY[#{jsonpath_expr(x)}, NULL, 'strict $ . b [*]'::jsonpath]"
      # A bool (the `bool` knob): NULL every few rows, otherwise a run-length or a scattered pattern.
      # A flag takes the boolean by its assignment cast.
      when "boolean", "flag" then bool_expr(x)
      # A GIN-indexed array (gin.md §2, §4): an empty array carries the empty item, a NULL array or an
      # all-NULL one no entry, the rest one entry per distinct element.
      when "i32[]"
        m = @rng.range(1, 9)
        "CASE (#{x}) % 6 WHEN 0 THEN '{}'::i32[] WHEN 1 THEN NULL WHEN 2 THEN ARRAY[NULL::i32] " \
          "ELSE ARRAY[(#{x}) % #{m}, (#{x} * 3) % 11, (#{x}) % #{m}]::i32[] END"
      end
    end

    # A jsonpath (the `jsonpath` knob, jsonpath.md §1): built at run time through the text → jsonpath
    # cast, so the stored value is the compiler's canonical text, not the input (`$ . k3` is stored as
    # `$."k3"`); NULL every few rows, a filter or a predicate now and then, and a path past the record
    # cap (a long string literal, compressible) that takes the overflow path.
    def jsonpath_expr(x)
      case @rng.range(0, 5)
      when 0 then "CASE WHEN (#{x}) % 7 = 0 THEN NULL ELSE ('$ . k' || ((#{x}) % 97)::text)::jsonpath END"
      when 1 then "('lax $.a[*] ? (@ > ' || (#{x})::text || ')')::jsonpath"
      when 2 then "('$.n == ' || ((#{x}) % 13)::text)::jsonpath"
      when 3 then "('$.s ? (@ == \"' || repeat(md5((#{x})::text), #{@rng.range(8, 40)}) || '\")')::jsonpath"
      else "('strict $.k' || (#{x})::text || '[last]')::jsonpath"
      end
    end

    def bool_expr(x)
      m = @rng.range(2, 9)
      body = if @rng.chance(500)
               "(#{x}) % #{m} < #{@rng.range(1, m)}"
             else
               "(#{x}) / #{@rng.range(5, 60)} % 2 = 0"
             end
      @rng.chance(700) ? "CASE WHEN (#{x}) % #{@rng.range(3, 13)} = 0 THEN NULL ELSE #{body} END" : body
    end

    # An enum value picked from every label the type has when the statement runs, now and then NULL.
    def inet_expr(x)
      "CASE WHEN (#{x}) % 5 = 0 THEN ('2001:db8:' || to_hex((#{x}) % 65536) || '::1/' || (48 + (#{x}) % 80)::text)::inet " \
        "ELSE ('10.' || ((#{x}) % 256)::text || '.' || ((#{x}) / 256 % 256)::text || '.7/' || (8 + (#{x}) % 25)::text)::inet END"
    end

    def enum_expr(x)
      return "NULL::mood" if @rng.chance(100)

      "(enum_range(NULL::mood))[1 + (#{x} * #{@rng.range(1, 97)}) % cardinality(enum_range(NULL::mood))]"
    end

    def update_expr(name, type, _role)
      case type
      when "i32" then @rng.chance(500) ? "(#{name} + 1) % 1000" : "(id * #{@rng.range(1, 97)}) % 1000"
      when "i64" then "id * #{@rng.range(2, 1_000_003)}"
      when "text" then @rng.chance(300) ? "#{name} || '#{'x' * @rng.range(1, 40)}'" : text_expr("id")
      when "bytea" then bytea_expr("id")
      when "i32range" then range_expr("id")
      when "mood" then enum_expr("id")
      when "mood[]" then "ARRAY[#{enum_expr('id')}]"
      when "posint", "hpos", "hgen" then @rng.chance(500) ? "(#{name} + 1) % 1000" : "(id * #{@rng.range(1, 97)}) % 1000"
      when "posint[]" then "ARRAY[(id % 1000)::posint]"
      when "decimal(5,2)[]" then "ARRAY[(id * #{@rng.range(1, 97)} % 1000) / 3.0]"
      when "varchar(8)[]" then "ARRAY[md5(id::text), 'x']::varchar(8)[]"
      when "char(12)" then "substr(md5(id::text), 1, 1 + id % 12)"
      when "bpchar" then "(#{text_expr('id')} || ' ')::bpchar"
      when "char(4)[]" then "ARRAY['x', substr(md5(id::text), 1, 4)]::char(4)[]"
      when "numeric(30,4)" then "id % 100000 * #{@rng.range(1, 999_999)}.0001"
      when "numeric(38,-3)" then "id * #{@rng.range(1, 999_999)}0000000000000000.0"
      when "numeric(5,-2)" then "id * #{@rng.range(1, 97)} % 9999900"
      when "numeric(3,5)" then "-(id % 999) / 100000.0"
      when "numeric(4,-1)[]" then "ARRAY[(id * #{@rng.range(1, 97)} % 99990)::numeric]"
      when "time" then @rng.chance(500) ? "#{name} + interval '#{@rng.range(1, 600)} minutes'" : "time '24:00'"
      when "time(2)" then "#{name} - interval '#{@rng.range(1, 9999)} milliseconds'"
      when "time(0)[]" then "ARRAY[time '12:00:00.5']::time(0)[]"
      # set_masklen keeps an inet's address; on a cidr it masks to the new length. Both stay valid for
      # either family.
      when "inet" then @rng.chance(500) ? "set_masklen(#{name}, #{@rng.range(8, 32)})" : inet_expr("id")
      when "cidr" then "set_masklen(#{name}, #{@rng.range(0, 16)})"
      when "inet[]" then "ARRAY[#{inet_expr('id')}]"
      when "band64" then "band64(id * #{@rng.range(1, 97)} - #{@rng.range(0, 5000)})"
      when "wordset" then "('u' || (id % #{@rng.range(2, 30)})::text)::text::wordset"
      # An icase rewritten through text (its I/O casts), a bounded(8) grown and cut back by the explicit
      # cast, a step64(10) moved through its i64 value, a bounded(4)[] replaced.
      when "icase" then @rng.chance(500) ? "(upper(#{name}::text) || 'x')::icase" : "('Upd' || (id % 17)::text)::icase"
      when "bounded(8)"
        @rng.chance(500) ? "(#{name}::text || '#{'z' * @rng.range(1, 9)}')::bounded(8)" : "substr(md5(id::text), 1, 1 + id % 8)::bounded"
      when "step64(10)" then "step_value(#{name}) + #{@rng.range(-500, 500)}"
      when "bounded(4)[]" then "ARRAY[substr(md5(id::text), 1, 1 + id % 6)]::bounded(4)[]"
      # A tag(3) grown through text and cut back by the explicit cast, or rewritten shorter (padded); a
      # scaled moved within its use's range; a tag(2)[] replaced.
      when "tag(3)"
        @rng.chance(500) ? "(#{name}::text || 'z')::tag(3)" : "substr(md5(id::text), 1, 1 + id % 3)::tag"
      when "scaled(4)" then "('#' || (id * #{@rng.range(1, 997)} % 19999 - 9999))::scaled"
      when "scaled(12)" then "('#' || (id::i64 * #{@rng.range(1, 99_999)} - 4000000000))::scaled"
      when "tag(2)[]" then "ARRAY[substr(md5(id::text), 1, 1 + id % 4)]::tag(2)[]"
      # A class-lane value rewritten through its text (its I/O casts), or replaced.
      when "celsius" then "((id % 900)::text || '.5')::celsius"
      when "money2(8,2)" then @rng.chance(500) ? "(#{name}::text || '9')::money2(8,2)" : "((id * #{@rng.range(1, 997)} % 1999999 - 999999)::text || '.995')::money2"
      when "lapse(1)" then "(#{@rng.range(1, 30)}::text || ' days ' || (id % 60)::text || '.04 seconds')::lapse"
      when "doc" then "('[' || (id % 1000)::text || ', \"u\"]')::doc"
      when "tod" then "((id % 24)::text || ':' || (id % 60)::text || ':59.999999')::tod"
      when "celsius[]" then "('{-' || (id % 100)::text || '.25}')::celsius[]"
      # A path extended through its text (NULL stays NULL), or rewritten; an array appended to or replaced.
      when "jsonpath" then @rng.chance(500) ? "(#{name}::text || '.z')::jsonpath" : jsonpath_expr("id")
      when "jsonpath[]"
        @rng.chance(500) ? "#{name} || ('$.u' || (id % 5)::text)::jsonpath" : "ARRAY[#{jsonpath_expr('id')}]"
      # Flip the bits (NULL stays NULL), turn NULLs true and trues false, clear, or rewrite them.
      when "boolean", "flag"
        cur = type == "flag" ? "#{name}::boolean" : name
        case @rng.range(0, 3)
        when 0 then "NOT #{cur}"
        when 1 then "COALESCE(NOT #{cur}, true)"
        when 2 then "NULL"
        else bool_expr("id")
        end
      when "i32[]"
        case @rng.range(0, 3)
        when 0 then "'{}'::i32[]"
        when 1 then "#{name} || (id % 13)::i32"
        when 2 then "array_remove(#{name}, (id % 7)::i32)"
        else "ARRAY[id % #{@rng.range(2, 20)}]::i32[]"
        end
      end
    end

    def text_expr(x)
      case @rng.weighted(@p["values"])
      when "short" then "md5(#{x}::text)"
      when "long_compressible" then "repeat(md5(#{x}::text), #{@rng.range(4, 60)})"
      when "long_unicode_tail" then "repeat(md5(#{x}::text), #{@rng.range(32, 128)}) || '😀'"
      when "long_incompressible"
        salt = @rng.range(0, 999)
        (1..@rng.range(4, 24)).map { |i| "md5(#{x}::text || '#{salt}.#{i}')" }.join(" || ")
      when "uuid" then "uuidv4()::text"
      when "long_repeated"
        # Hex digests repeated a few times: LZ4 halves it or better, yet the compressed value still
        # outgrows the record, so it is stored compressed out of line (the 0x04 external pointer).
        salt = @rng.range(0, 999)
        parts = (1..@rng.range(16, 60)).map { |i| "md5(#{x}::text || '#{salt}.#{i}')" }.join(" || ")
        "repeat(#{parts}, #{@rng.range(2, 4)})"
      when "long_chain"
        # Incompressible and several pages long, so its overflow chain has successors.
        salt = @rng.range(0, 999)
        (1..@rng.range(40, 100)).map { |i| "md5(#{x}::text || '#{salt}.#{i}')" }.join(" || ")
      else "NULL"
      end
    end

    # A short range whose bounds follow the row (S13: the GiST index's keys), now and then empty.
    def range_expr(x)
      return "'empty'::i32range" if @rng.chance(50)

      lo = "(#{x} * #{@rng.range(1, 97)}) % 1000"
      "i32range(#{lo}, #{lo} + #{@rng.range(1, 40)})"
    end

    def bytea_expr(x)
      case @rng.weighted(@p["values"].slice("short", "long_compressible", "null"))
      when "short" then "decode(md5(#{x}::text), 'hex')"
      when "long_compressible" then "decode(repeat(md5(#{x}::text), #{@rng.range(4, 40)}), 'hex')"
      else "NULL"
      end
    end

    # --- reads ----------------------------------------------------------------------------------

    # The populated materialized views of tables whose state the model knows (reading an unpopulated one
    # is 55000, which would abort a write block the model thinks is healthy).
    def readable_matviews(tables)
      tables.values.reject(&:maybe).flat_map do |t|
        (t.matviews || {}).select { |_, m| m.populated }.keys
      end.sort
    end

    def read_query
      if @writer && !@aborted && (@readers.empty? || @rng.chance(300))
        mvs = @txdb.nil? || @txdb == "main" ? readable_matviews(@working) : []
        if !mvs.empty? && @rng.chance(250)
          @txdb = "main"
          return read_on(@writer, read_sql(@rng.pick(mvs)))
        end
        t = pick_table or return
        read_on(@writer, index_probe_sql(t) || text_count_probe_sql(t) || read_sql(t.name))
        return
      end
      return if @readers.empty?

      sid = @rng.pick(@readers.keys.sort)
      names = @readers[sid]
      return if names.empty?

      read_on(sid, read_sql(@rng.pick(names)))
    end

    # Compare a direct aggregate operand with the same input forced
    # through ordinary text decoding in the same writer snapshot.
    def text_count_probe_sql(table)
      return unless @p["name"] == "large-values"

      columns = table.cols.filter_map { |name, type, _| name if type == "text" }
      return if columns.empty? || !@rng.chance(500)

      col = @rng.pick(columns)
      "SELECT 1 AS text_count_mismatch WHERE (SELECT sum(length(#{col})) FROM #{table.name}) " \
        "IS DISTINCT FROM (SELECT sum(length(#{col} || '')) FROM #{table.name})"
    end

    # Compare an indexed probe with per-row evaluation inside the same writer
    # snapshot, including edits made after reopening a file.
    def index_probe_sql(table)
      candidates = table.indexes.sort.filter_map do |_, (col, _, am, where)|
        if am == :gin && table.cols.any? { |name, type, _| name == col && type == "i32[]" }
          next [col, "i32[]", where]
        end
        next unless am == true
        next [col, GIST_EXPRESSIONS[col], where] if GIST_EXPRESSIONS.key?(col)

        column = table.cols.find { |name, type, _| name == col && %w[i32range band64 inet cidr].include?(type) }
        [col, column[1], where] if column
      end
      return if candidates.empty? || !@rng.chance(500)

      name, type, where = @rng.pick(candidates)
      key = @rng.range(1, 500)
      predicate = case type
                  when "i32[]" then "#{name} @> '{#{key % 11}}'::i32[]"
                  when "i32range" then "#{name} && i32range(#{key},#{key + 1})"
                  when "band64" then "#{name} = '##{key}'::band64"
                  when "inet", "cidr"
                    # Match the two address families generated by inet_expr.
                    net = (key % 5).zero? ? "2001:db8:#{key.to_s(16)}::/48" : "10.#{key % 256}.0.0/16"
                    "#{name} && '#{net}'"
                  when "i64" then "#{name} = #{key}"
                  end
      predicate = "#{where} AND #{predicate}" if where
      index = type == "i32[]" ? "gin" : "gist"
      "SELECT 1 AS #{index}_count_mismatch WHERE (SELECT count(*) FROM #{table.name} WHERE #{predicate}) <> " \
        "(SELECT count(CASE WHEN #{predicate} THEN 1 END) FROM #{table.name})"
    end

    # The sorting and grouping shapes spill under a small work_mem, so a spill fault may arm them.
    def read_on(sid, sql)
      return emit("on #{sid} #{sql}") unless sql.include?("ORDER BY md5") || sql.include?("GROUP BY")

      spill_on(sql, sid, "work_mem")
    end

    # The last two shapes sort and group on a non-key expression, so a small work_mem spills them.
    def read_sql(table)
      if table.start_with?("mv")
        # Both materialized-view shapes lead with a unique column.
        return @rng.chance(500) ? "SELECT count(*), sum(1) FROM #{table}" : "SELECT * FROM #{table} ORDER BY 1 LIMIT #{@rng.range(1, 10)}"
      end
      case @rng.range(0, 5)
      when 0 then "SELECT count(*), sum(id) FROM #{table}"
      when 1 then "SELECT * FROM #{table} WHERE id = #{@rng.range(1, 300)}"
      when 2 then "SELECT * FROM #{table} WHERE id BETWEEN #{(lo = @rng.range(1, 300))} AND #{lo + 20} ORDER BY id"
      when 3 then "SELECT * FROM #{table} ORDER BY id LIMIT #{@rng.range(1, 10)}"
      when 4 then "SELECT * FROM #{table} ORDER BY md5(id::text) LIMIT #{@rng.range(5, 40)}"
      else "SELECT id % #{@rng.range(2, 9)} AS k, count(*), max(id) FROM #{table} GROUP BY 1"
      end
    end
  end

  def self.generate(profile_name, seed, steps: nil)
    Generator.new(profile(profile_name), seed, steps: steps).generate
  end
end

if $PROGRAM_NAME == __FILE__
  opts = { profile: "mixed", seed: 1, steps: nil }
  OptionParser.new do |o|
    o.banner = "usage: ruby scripts/sim_gen.rb [--profile NAME] [--seed N] [--steps N]"
    o.on("--profile NAME", "workload profile (#{SimGen.profile_names.join(', ')})") { |v| opts[:profile] = v }
    o.on("--seed N", Integer) { |v| opts[:seed] = v }
    o.on("--steps N", Integer) { |v| opts[:steps] = v }
  end.parse!
  print SimGen.generate(opts[:profile], opts[:seed], steps: opts[:steps])
end
