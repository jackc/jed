# frozen_string_literal: true

require "json"
require_relative "tasks"
require_relative "../bench_results"

# A completed JSONL line is the checkpoint for one driver and case. The worker
# never decides which rows to trust. Only this controller authorizes append.
class BenchRun
  Driver = Struct.new(:key, :command, :engine, :lang, :variant)

  NATIVE = %w[go rust ts].flat_map do |lang|
    variants = {"go" => %w[core pgx modernc], "rust" => %w[core postgres-crate rusqlite],
                "ts" => %w[core porsager node-sqlite]}.fetch(lang)
    %w[jed pg sqlite].zip(variants).map do |bin, variant|
      command = case lang
                when "go" then ["bench/go/bin/bench-#{bin}"]
                when "rust" then ["bench/rust/target/release/bench-#{bin}"]
                when "ts" then ["node", "bench/ts/src/bench-#{bin}.ts"]
                end
      Driver.new("#{lang}-bench-#{bin}", command, bin == "pg" ? "postgres" : bin, lang, variant)
    end
  end.freeze
  ALL = (NATIVE.dup.insert(3, Driver.new("go-bench-sqlite-cgo", ["bench/go/bin/bench-sqlite-cgo"], "sqlite", "go", "mattn-cgo")) + [
    Driver.new("node-rust-bench-jed", ["node", "bench/ts/src/bench-node-rust.ts"], "jed", "node", "rust-wrap"),
    Driver.new("ruby-bench-jed", ["ruby", "bench/ruby/bench_jed.rb"], "jed", "ruby", "wrap"),
    Driver.new("wasm-bench-jed", ["node", "--experimental-wasi-unstable-preview1", "bench/ts/src/bench-wasm.ts"], "jed", "wasm", "wrap")
  ]).freeze

  LIMITS = {"max_cost" => 250_000_000, "lifetime_max_cost" => 1_000_000_000,
            "max_query_memory_bytes" => 64 * 1024 * 1024}.freeze

  def self.limits(limited, memory_mib)
    return limited ? LIMITS : nil unless memory_mib
    abort "--memory-mib requires --limited" unless limited
    mib = Integer(memory_mib, 10, exception: false)
    abort "--memory-mib must be a positive integer up to 4096" unless mib && (1..4096).cover?(mib)
    LIMITS.merge("max_query_memory_bytes" => mib * 1024 * 1024)
  end

  def driver_env(driver, completed)
    env = {"JED_BENCH_DONE" => completed.keys.join(",")}
    LIMITS.each_key do |key|
      env["JED_BENCH_#{key.upcase}"] = @limits && driver.engine == "jed" ? @limits.fetch(key).to_s : nil
    end
    env
  end

  def self.time_ms(value)
    ms = Integer(value, 10, exception: false)
    abort "--time-ms must be a positive integer up to 3600000" unless ms && (1..3_600_000).cover?(ms)
    ms
  end

  # Only ordinary reads and rollbacks can vary the length of the timed
  # sequence. All drivers receive exactly this same corpus and verification prefix.
  def self.schedule(cases, budget)
    cases.each do |b|
      next if budget.zero? || !%w[query write_rollback].include?(b["kind"])
      next if b.fetch("iterations") == 1
      next if %w[point_lookup_pk point_lookup_pk_ramp].include?(b["name"])
      next if b.fetch("param", []).any? { |p| p["gen"] == "serial" }

      b["time_ms"] = budget
      b["warmup"] = [5, b.fetch("warmup", 0)].min
      sample = b["kind"] == "query" && !b.fetch("param", []).empty? ? 8 : 1
      b["check_iterations"] = [sample, b.fetch("iterations")].min
    end
  end

  def self.lock
    FileUtils.mkdir_p("bench/data")
    File.open("bench/data/benchmark.lock", "a") do |f|
      abort "another benchmark run is active" unless f.flock(File::LOCK_EX | File::LOCK_NB)
      yield
    end
  end

  def self.saved(dir, suite)
    run = JSON.parse(File.read("#{dir}/run.json"))
    abort "wrong benchmark task for #{dir}" unless run["suite"] == suite
    run
  end

  def self.write(path, data)
    File.binwrite("#{path}.tmp", data)
    File.rename("#{path}.tmp", path)
  end

  # Also distinguish two builds from different uncommitted edits at the same HEAD.
  def self.source
    revision = `git rev-parse HEAD`.strip
    abort "cannot identify benchmark revision" if revision.empty?
    diff = Digest::SHA256.new << `git diff --binary HEAD -- impl bench scripts mise-tasks mise.toml`
    `git ls-files --others --exclude-standard -z -- impl bench scripts mise-tasks`.split("\0").each do |path|
      diff << path << "\0" << Digest::SHA256.file(path).digest
    end
    {"revision" => revision, "changes_sha256" => diff.hexdigest,
     "environment" => ENV.to_h.slice("JED_BENCH_LOCKING", "JED_BENCH_ALLOCS")}
  end

  attr_reader :dir

  def initialize(dir, metadata, sql, datasets, cases, resume:)
    @dir = dir
    @limits = metadata["jed_limits"]
    if @limits
      bytes = @limits.is_a?(Hash) && @limits["max_query_memory_bytes"]
      abort "unsupported Jed limits" unless bytes.is_a?(Integer) &&
        @limits == BenchRun.limits(true, (bytes / (1024 * 1024)).to_s)
    end
    @cases = cases.to_h { |b| [b.fetch("name"), b] }
    abort "empty, duplicate or ambiguous benchmark name" if @cases.empty? || @cases.size != cases.size ||
      @cases.keys.any? { |name| name.empty? || name.include?(",") }
    @fingerprint = Digest::SHA256.hexdigest(datasets)
    meta = metadata.merge(BenchRun.source, "workload_sha256" => Digest::SHA256.hexdigest(sql),
                          "datasets_sha256" => @fingerprint, "protocol" => 1)
    @checkpoint = "#{dir}/checkpoint.json"
    if resume
      abort "benchmark inputs, settings or revision changed since #{dir}" unless
        JSON.parse(File.read("#{dir}/run.json")) == meta &&
        File.binread("#{dir}/benchmarks.toml") == sql.b && File.binread("#{dir}/datasets.toml") == datasets.b
      @state = JSON.parse(File.read(@checkpoint))
      actual = Dir.glob("#{dir}/*.jsonl").map { |path| File.basename(path, ".jsonl") }
      abort "unexpected benchmark files in #{dir}" unless (actual - ALL.map(&:key)).empty?
    else
      FileUtils.mkdir_p(File.dirname(dir))
      Dir.mkdir(dir)
      @state = {"complete" => false, "drivers" => {}}
      checkpoint
      BenchRun.write("#{dir}/run.json", JSON.pretty_generate(meta))
      BenchRun.write("#{dir}/benchmarks.toml", sql)
      BenchRun.write("#{dir}/datasets.toml", datasets)
    end
    warn "results: #{dir}"
  end

  def checkpoint
    BenchRun.write(@checkpoint, JSON.pretty_generate(@state))
  end

  def path(driver) = "#{dir}/#{driver.key}.jsonl"

  def rows(driver)
    file = path(driver)
    saved = @state["drivers"][driver.key]
    if saved && (!File.file?(file) || saved != Digest::SHA256.file(file).hexdigest)
      abort "modified completed results in #{file}"
    end
    return {} unless File.file?(file)

    records = {}
    File.open(file, "r+b") do |io|
      io.each_line do |line|
        unless line.end_with?("\n")
          # Only an unterminated last line can be a torn write.
          io.truncate(io.pos - line.bytesize)
          break
        end
        r = JSON.parse(line)
        name = r.fetch("bench")
        b = @cases.fetch(name)
        count = r.fetch("iterations")
        allowed = b.fetch("check_iterations", b.fetch("iterations"))..b.fetch("iterations")
        valid = r.values_at("engine", "lang", "variant") == [driver.engine, driver.lang, driver.variant] &&
          b.fetch("engines", [driver.engine]).include?(driver.engine) &&
          r["dataset"] == b["dataset"] && r["fingerprint"] == @fingerprint &&
          r["warmup"] == b.fetch("warmup", 0) && count.is_a?(Integer) && allowed.cover?(count) &&
          r.fetch("checksum").match?(/\A[0-9a-f]{16}\z/) && r["schema"] == 2 &&
          %w[total_ns ns_per_op rows_total min_ns p50_ns p90_ns p99_ns].all? { |k| r[k].is_a?(Integer) && r[k] >= 0 } &&
          r["readers"] == b.fetch("readers", 0) && r["total_ns"] / count == r["ns_per_op"] &&
          (count == b["iterations"] || r["total_ns"] >= b.fetch("time_ms") * 1_000_000)
        abort "invalid or duplicate result for #{name} in #{file}" unless valid && !records.key?(name)
        records[name] = r
      end
    end
    records
  end

  def done?(driver) = @state["drivers"].key?(driver.key)

  def mark_done(driver)
    @state["drivers"][driver.key] = Digest::SHA256.file(path(driver)).hexdigest
    checkpoint
  end

  def finish(drivers)
    abort "unfinished benchmark drivers" unless drivers.all? { |d| done?(d) }
    results = drivers.flat_map { |driver| rows(driver).values }
    missing = @cases.keys - results.map { |r| r["bench"] }
    abort "no results for #{missing.join(', ')}" unless missing.empty?
    errors = BenchResults.verification_failures(results, nil)
    abort errors.join("\n") unless errors.empty?
    @state["complete"] = true
    checkpoint
  end
end
