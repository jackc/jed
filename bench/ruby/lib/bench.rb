# frozen_string_literal: true

# Shared plumbing for the Ruby benchmark harness (spec/design/benchmarks.md). A faithful port of
# bench/rust/src/lib.rs: the splitmix64 param stream, the FNV-1a answer checksum, corpus/dataset
# parsing, the fingerprint gate, and the engine-agnostic run loop. bench_jed.rb supplies the driver.
#
# This module measures the **Ruby gem's overhead** by running the shared corpus through the gem
# (engine=jed, lang=ruby, variant=wrap); the report lines `jed/ruby/wrap` up against `jed/rust/core`,
# and the per-bench delta is the binding tax. The cross-engine answer checksum doubles as a
# correctness gate — the gem must return byte-identical rows to the core.

require "json"
require "digest"
require "toml-rb"

module Bench
  MASK64 = 0xFFFF_FFFF_FFFF_FFFF

  # splitmix64 (benchmarks.md §4). Ruby integers are arbitrary-precision, so every wrapping op is
  # masked back to 64 bits to match the Rust/Go/TS ports bit-for-bit.
  class Prng
    def initialize(seed)
      @z = seed & MASK64
    end

    def next_u64
      @z = (@z + 0x9E37_79B9_7F4A_7C15) & MASK64
      x = @z
      x = ((x ^ (x >> 30)) * 0xBF58_476D_1CE4_E5B9) & MASK64
      x = ((x ^ (x >> 27)) * 0x94D0_49BB_1331_11EB) & MASK64
      (x ^ (x >> 31)) & MASK64
    end

    # Bounded draw in [lo, hi] — modulo bias accepted, identical everywhere.
    def int_uniform(lo, hi)
      lo + (next_u64 % (hi - lo + 1))
    end

    # Lowercase ASCII string, length in [min_len, max_len].
    def text(min_len, max_len)
      n = int_uniform(min_len, max_len)
      s = +""
      n.times { s << (97 + (next_u64 % 26)).chr }
      s
    end
  end

  # FNV-1a 64 answer checksum (benchmarks.md §6).
  class Checksum
    FNV_OFFSET = 0xcbf2_9ce4_8422_2325
    FNV_PRIME  = 0x0000_0100_0000_01b3

    def initialize(unordered_rows: false, real_text: 0)
      @unordered_rows = unordered_rows
      @real_text = real_text.positive?
      @total = 0
      @h = FNV_OFFSET
    end

    def add_bytes(str)
      str.each_byte { |b| @h = ((@h ^ b) * FNV_PRIME) & MASK64 }
    end

    def sep(byte)
      @h = ((@h ^ byte) * FNV_PRIME) & MASK64
    end

    def null
      add_bytes("NULL")
      sep(0x1F)
    end

    def int(n)
      add_bytes(n.to_s)
      sep(0x1F)
    end

    def text(s)
      if @real_text
        unless /\A[+-]?(?:\d+(?:\.\d+)?|\.\d+)(?:[eE][+-]?\d+)?\z/.match?(s)
          raise ArgumentError, "expected finite real text"
        end
        packed = [Float(s)].pack("g")
        raise ArgumentError, "expected finite real text" unless packed.unpack1("g").finite?
        s = packed.unpack1("N").to_s
      end
      add_bytes(s)
      sep(0x1F)
    end

    def end_row
      sep(0x1E)
      if @unordered_rows
        @total = (@total + @h) & MASK64
        @h = FNV_OFFSET
      end
    end

    def hex
      format("%016x", @unordered_rows ? @total : @h)
    end
  end

  # int_window: base is the 0-based index of an EARLIER param; the value is that param's value +
  # int_uniform(off_min, off_max) — a selective fixed-width range around a base param.
  Param = Struct.new(:generator, :min, :max, :start, :min_len, :max_len, :base, :off_min, :off_max)

  Workload = Struct.new(
    :name, :dataset, :kind, :sql, :warmup, :iterations, :seed, :expect_rows_per_iter,
    :engines, :batch, :setup_sql, :sql_override, :setup_sql_override, :params, :host_functions,
    :relaxed, :time_ms, :check_iterations, :unordered_rows, :real_text
  ) do
    def checksum = Checksum.new(unordered_rows: unordered_rows, real_text: real_text)
    def sql_for(engine) = sql_override[engine] || sql
    def setup_sql_for(engine) = setup_sql_override[engine] || setup_sql
    def runs_on?(engine) = engines.empty? || engines.include?(engine)
  end

  module_function

  def load_corpus(corpus_dir)
    root = TomlRB.load_file(File.join(corpus_dir, "benchmarks.toml"))
    raise "benchmarks.toml: unsupported schema_version" unless root["schema_version"] == 1

    (root["bench"] || []).map do |t|
      params = (t["param"] || []).map do |p|
        Param.new(p["gen"] || "", p["min"] || 0, p["max"] || 0, p["start"] || 0,
          p["min_len"] || 0, p["max_len"] || 0, p["base"] || 0, p["off_min"] || 0, p["off_max"] || 0)
      end
      Workload.new(
        t["name"] || "", t["dataset"] || "", t["kind"] || "", t["sql"] || "",
        t["warmup"] || 0, t["iterations"] || 0, t["seed"] || 0, t["expect_rows_per_iter"],
        t["engines"] || [], t["batch"] || 0, t["setup_sql"] || [],
        t["sql_override"] || {}, t["setup_sql_override"] || {}, params, t["host_functions"] == true,
        t["relaxed"] == true, t["time_ms"] || 0, t["check_iterations"] || 0,
        t["unordered_rows"] == true, t.fetch("real_text", 0)
      )
    end
  end

  def dataset_table_rows(corpus_dir, dataset, table)
    root = TomlRB.load_file(File.join(corpus_dir, "datasets.toml"))
    ds = (root["dataset"] || []).find { |d| d["name"] == dataset } or
      raise "datasets.toml: no dataset #{dataset}"
    tb = (ds["table"] || []).find { |t| t["name"] == table } or
      raise "datasets.toml: no table #{table} in dataset #{dataset}"
    tb["rows"]
  end

  # benchmarks.md §5: the fingerprint is SHA-256 of datasets.toml; the sidecar pins the engine's
  # generated data to it. The gem reuses the "jed" datasets + sidecars (same byte format).
  def corpus_fingerprint(corpus_dir)
    Digest::SHA256.hexdigest(File.binread(File.join(corpus_dir, "datasets.toml")))
  end

  def read_sidecar(data_dir, dataset, engine)
    path = File.join(data_dir, "#{dataset}.#{engine}.fingerprint")
    File.exist?(path) ? File.read(path).strip : ""
  end

  # Whether a write bench's statement adds one row per iteration (an INSERT) rather than changing
  # rows in place (an UPDATE).
  def insert?(sql)
    sql.split.first.to_s.casecmp?("INSERT")
  end

  # The target table of a write statement — the word after INTO (INSERT), UPDATE, FROM (DELETE), or
  # TABLE (ALTER TABLE) — for the post-run count.
  def write_table(sql)
    fields = sql.split
    fields.each_with_index do |f, i|
      if (f.casecmp?("INTO") || f.casecmp?("UPDATE") || f.casecmp?("FROM") || f.casecmp?("TABLE")) && i + 1 < fields.length
        return fields[i + 1].split("(").first
      end
    end
    raise "write bench SQL has no INSERT / UPDATE / DELETE / ALTER TABLE target table: #{sql}"
  end

  # One stream of args across warmup + measured iterations (benchmarks.md §3) — a serial counter or
  # a PRNG draw per param. Returns plain Integers/Strings (the gem binds them directly).
  class ParamStream
    def initialize(workload)
      @params = workload.params
      @prng = Prng.new(workload.seed)
      @serials = @params.map(&:start)
    end

    def next_args
      # Built incrementally (not .map) so int_window can reference an EARLIER arg in the same row.
      args = []
      @params.each_with_index do |p, i|
        args << case p.generator
        when "serial" then (v = @serials[i]; @serials[i] += 1; v)
        when "int_uniform" then @prng.int_uniform(p.min, p.max)
        when "int_window" then args[p.base] + @prng.int_uniform(p.off_min, p.off_max)
        when "text" then @prng.text(p.min_len, p.max_len)
        else raise "unknown param gen #{p.generator}"
        end
      end
      args
    end
  end

  ResultLine = Struct.new(
    :bench, :dataset, :iterations, :warmup, :total_ns, :ns_per_op, :min_ns, :p50_ns,
    :p90_ns, :p99_ns,
    :rows_total, :checksum, :fingerprint, :started_at
  ) do
    # The JSONL contract (benchmarks.md §6) — field order matches the other harnesses exactly.
    def to_json_line(cfg)
      %({"schema":2,"bench":"#{bench}","dataset":"#{dataset}","engine":"#{cfg[:engine]}",) +
        %("lang":"#{cfg[:lang]}","variant":"#{cfg[:variant]}","iterations":#{iterations},) +
        %("warmup":#{warmup},"readers":0,"total_ns":#{total_ns},"ns_per_op":#{ns_per_op},"min_ns":#{min_ns},) +
        %("p50_ns":#{p50_ns},"p90_ns":#{p90_ns},"p99_ns":#{p99_ns},) +
        %("rows_total":#{rows_total},"checksum":"#{checksum}",) +
        %("fingerprint":"#{fingerprint}","started_at":"#{started_at}"})
    end
  end

  def now_ns = Process.clock_gettime(Process::CLOCK_MONOTONIC, :nanosecond)

  def run(cfg, corpus_dir, data_dir, filter, done)
    want = corpus_fingerprint(corpus_dir)
    load_corpus(corpus_dir).each do |w|
      next if done.include?(w.name)
      next if !filter.empty? && !w.name.include?(filter)
      next unless w.runs_on?(cfg[:engine])
      # concurrent_read needs the host session API + true parallelism; the gem is autocommit
      # with no Session handle and Ruby's GIL precludes parallel readers, so it opts out
      # (spec/design/benchmarks.md §8.1). The native cores carry that bench.
      if w.kind == "concurrent_read" || w.kind == "concurrent_write"
        warn "  skip: #{cfg[:engine]}/#{cfg[:lang]}/#{cfg[:variant]} has no #{w.kind} support"
        next
      end
      # The gem harness binds Integers and Strings only, so it skips a bench with an int_array
      # parameter (spec/design/benchmarks.md §3).
      if w.params.any? { |p| p.generator == "int_array" }
        warn "  skip: #{cfg[:engine]}/#{cfg[:lang]}/#{cfg[:variant]} binds no array parameters"
        next
      end
      # The gem environment registers only the integer row and batch callbacks (§8.2).
      if w.host_functions && !w.name.match?(/\Ahost_function_(?:stream_)?(?:none|row|batch)\z/)
        warn "  skip: Ruby gem has no callback for #{w.name}"
        next
      end
      # A relaxed lane needs synchronous = off at open (benchmarks.md §8), which the gem's open does
      # not take; the native cores carry it.
      if w.relaxed
        warn "  skip: #{cfg[:engine]}/#{cfg[:lang]}/#{cfg[:variant]} has no relaxed durability mode"
        next
      end
      warn "#{cfg[:engine]}/#{cfg[:lang]}/#{cfg[:variant]}: #{w.name} (#{w.dataset}) ..."
      yield run_one(cfg, w, corpus_dir, data_dir, want).to_json_line(cfg)
    end
  end

  def run_one(cfg, w, corpus_dir, data_dir, want)
    eng = cfg[:open].call(data_dir, w.dataset)
    if w.dataset != "scratch" && eng.stored_fingerprint != want
      raise "stale benchmark data for #{w.dataset}/#{cfg[:engine]}: run 'mise run bench:setup'"
    end
    if w.kind == "cold_open"
      # The fingerprint handle is closed before measuring, so every iteration opens a file no handle
      # in this process holds (benchmarks.md §8.3).
      eng.close
      return run_cold_open(cfg, w, data_dir, want)
    end

    w.setup_sql_for(cfg[:engine]).each { |sql| eng.exec(sql) }
    # A scratch write_rollback table is built by setup_sql, so its expected post-run count is the
    # count observed now rather than a dataset spec row count (benchmarks.md §8).
    scratch_rows = (eng.query_int("SELECT count(*) FROM #{write_table(w.sql)}") if w.kind != "query" && w.dataset == "scratch")
    eng.prepare(w.sql_for(cfg[:engine]))

    started_at = Time.now.utc.strftime("%Y-%m-%dT%H:%M:%SZ")
    stream = ParamStream.new(w)
    sum = w.checksum
    elapsed = []
    checked = nil
    total_ns = 0
    rows_total = 0
    alloc0 = GC.stat(:total_allocated_objects)

    (w.warmup + w.iterations).times do |i|
      measured = i >= w.warmup
      case w.kind
      when "query"
        args = stream.next_args
        t0 = now_ns
        n = eng.query_prepared(args, measured ? sum : nil)
        d = now_ns - t0
        if measured
          elapsed << d
          rows_total += n
          if w.expect_rows_per_iter && n != w.expect_rows_per_iter
            raise "expected #{w.expect_rows_per_iter} rows per iteration, got #{n}"
          end
        end
      when "write_rollback"
        t0 = now_ns
        eng.exec("BEGIN")
        w.batch.times { eng.exec_prepared(stream.next_args) }
        eng.exec("ROLLBACK")
        elapsed << (now_ns - t0) if measured
      when "write_durable"
        if w.batch > 1
          # `batch` statements as one durable commit (the batch-size sweep, benchmarks.md §8).
          t0 = now_ns
          eng.exec("BEGIN")
          w.batch.times { eng.exec_prepared(stream.next_args) }
          eng.exec("COMMIT")
        else
          args = stream.next_args
          t0 = now_ns
          eng.exec_prepared(args)
        end
        elapsed << (now_ns - t0) if measured
      else
        raise "unknown bench kind #{w.kind}"
      end
      next unless measured
      total_ns += elapsed.last
      if w.time_ms.positive?
        checked = sum.hex if w.kind == "query" && elapsed.size == w.check_iterations
        break if elapsed.size >= w.check_iterations && total_ns >= w.time_ms * 1_000_000
      end
    end

    # Allocations/op — a DETERMINISTIC overhead metric (unlike wall-clock); printed to stderr only,
    # never the JSONL (keeps the cross-engine contract identical).
    allocs_per_op = (GC.stat(:total_allocated_objects) - alloc0) / (w.warmup + elapsed.size)

    if w.kind != "query"
      table = write_table(w.sql)
      n = eng.query_int("SELECT count(*) FROM #{table}")
      expect = if w.kind != "write_rollback" then scratch_rows.to_i + (insert?(w.sql) ? (w.warmup + w.iterations) * [w.batch, 1].max : 0)
               elsif w.dataset == "scratch" then scratch_rows
               else dataset_table_rows(corpus_dir, w.dataset, table)
               end
      raise "post-run count(*) of #{table}: got #{n}, want #{expect}" if n != expect

      sum.int(n)
      sum.end_row
    end

    eng.close if eng.respond_to?(:close)

    elapsed.sort!
    ns_per_op = total_ns / elapsed.size
    p50 = percentile(elapsed, 50)
    p90 = percentile(elapsed, 90)
    p99 = percentile(elapsed, 99)
    warn "  → #{ns_per_op} ns/op, #{allocs_per_op} allocs/op (p50/p90/p99 #{p50}/#{p90}/#{p99})"
    ResultLine.new(
      w.name, w.dataset, elapsed.size, w.warmup, total_ns, ns_per_op,
      elapsed[0], p50, p90, p99, rows_total, checked || sum.hex, want, started_at
    )
  end

  # run_cold_open runs a cold_open bench (benchmarks.md §8.3): every iteration opens a fresh handle
  # onto the dataset through the driver's own open, prepares the bench SQL, and runs it once — the
  # time to a first answer. The handle is closed after the timed span, so close cost is not measured
  # and no two handles are ever open at once.
  def run_cold_open(cfg, w, data_dir, want)
    started_at = Time.now.utc.strftime("%Y-%m-%dT%H:%M:%SZ")
    stream = ParamStream.new(w)
    sum = w.checksum
    elapsed = []
    rows_total = 0
    sql = w.sql_for(cfg[:engine])

    (w.warmup + w.iterations).times do |i|
      measured = i >= w.warmup
      args = stream.next_args
      t0 = now_ns
      eng = cfg[:open].call(data_dir, w.dataset)
      begin
        eng.prepare(sql)
        n = eng.query_prepared(args, measured ? sum : nil)
        d = now_ns - t0
      ensure
        eng.close
      end
      next unless measured

      elapsed << d
      rows_total += n
      if w.expect_rows_per_iter && n != w.expect_rows_per_iter
        raise "expected #{w.expect_rows_per_iter} rows per iteration, got #{n}"
      end
    end

    elapsed.sort!
    total_ns = elapsed.sum
    ns_per_op = total_ns / w.iterations
    p50 = percentile(elapsed, 50)
    p90 = percentile(elapsed, 90)
    p99 = percentile(elapsed, 99)
    warn "  → #{ns_per_op} ns/op (p50/p90/p99 #{p50}/#{p90}/#{p99})"
    ResultLine.new(
      w.name, w.dataset, w.iterations, w.warmup, total_ns, ns_per_op,
      elapsed[0], p50, p90, p99, rows_total, sum.hex, want, started_at
    )
  end

  # Lower sample percentile from an already-sorted, non-empty distribution. This
  # preserves the historical lower-median definition for p50.
  def percentile(sorted, pct) = sorted[(sorted.length - 1) * pct / 100]

  # Uniform entrypoint: bench_jed.rb <corpus_dir> <data_dir> <out_path> [name_filter].
  def main_with(cfg)
    if ARGV.length < 3 || ARGV.length > 4
      warn "usage: #{$PROGRAM_NAME} <corpus_dir> <data_dir> <out_path> [name_filter]"
      exit 2
    end
    corpus_dir, data_dir, out_path, filter = ARGV[0], ARGV[1], ARGV[2], (ARGV[3] || "")
    done = ENV.fetch("JED_BENCH_DONE", "").split(",")
    File.open(out_path, done.empty? ? "w" : "a") do |out|
      out.sync = true
      run(cfg, corpus_dir, data_dir, filter, done) { |line| out.puts(line) }
    end
  rescue => e
    warn "error: #{e.message}"
    exit 1
  end
end
