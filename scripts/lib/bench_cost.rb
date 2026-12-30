# frozen_string_literal: true

require_relative "bench_run"
require_relative "bundle_setup"
require "toml-rb"

module BenchCost
  module_function

  DRIVERS = BenchRun::NATIVE.select { |d| d.engine == "jed" }.freeze

  # The diagnostic corpus reuses each driver's parameter generator and setup.
  # Warmup advances the stream only. Writes sample one initial operation inside
  # an uncommitted transaction, rolled back when the diagnostic session closes.
  def probe(b)
    params = b.fetch("param", [])
    sql = b.dig("sql_override", "jed") || b["sql"]
    setup = (b.dig("setup_sql_override", "jed") || b.fetch("setup_sql", [])).dup
    steps = b.fetch("step", [{"sql" => sql, "args" => (1..params.size).to_a}])
    warmup = 0
    case b.fetch("kind")
    when "query", "concurrent_read", "cold_open"
      warmup = b.fetch("warmup", 0)
      count = params.empty? ? 1 : [8, b.fetch("check_iterations", b.fetch("iterations"))].min
    when "transaction", "write_rollback", "write_durable", "concurrent_write"
      setup << "BEGIN"
      count = b.fetch("batch", 1)
      # A separate observer sees the pre-edit state in this first transaction.
      steps = [{"sql" => b["observer_sql"], "args" => []}, *steps] if b["observer_sql"]
    else
      raise "unsupported benchmark kind"
    end
    program = steps.map do |step|
      text = step.fetch("sql")
      # Read steps (including transaction reads) use the original prepared SQL.
      # Only DML lacks a native cursor plan and needs a diagnostic wrapper.
      # The corpus also exercises data-modifying CTEs as kind=query.
      dml = /(?:UPDATE|INSERT|DELETE|MERGE)\b/i
      if text.match?(/\A\s*#{dml}/) || (text.match?(/\A\s*WITH\b/i) && text.match?(/\bAS\s*\(\s*#{dml}/i))
        step.merge("sql" => "EXPLAIN (ANALYZE, VERBOSE) #{text}")
      else
        step
      end
    end
    b.slice("name", "dataset", "seed", "param", "cache_bytes", "relaxed")
     .merge("kind" => "cost", "setup_sql" => setup, "step" => program, "iterations" => count, "warmup" => warmup)
  end

  PROFILE_VERSION = 3
  COUNT_FIELDS = %w[actual_rows input_rows rows_removed loops hash_build_rows hash_probe_rows].freeze

  def profile(path, programs, repair: false, version: PROFILE_VERSION)
    # Older saved runs have cost-only tuples. New runs always require counts.
    abort "unsupported cost profile version #{version}" unless [2, PROFILE_VERSION].include?(version)
    width = version == 2 ? 6 : 7
    result = {}
    return result unless File.file?(path)
    File.open(path, repair ? "r+b" : "rb") do |f|
      f.each_line do |line|
        unless line.end_with?("\n")
          abort "incomplete profile #{path}" unless repair
          f.truncate(f.pos - line.bytesize)
          break
        end
        name, nodes = JSON.parse(line)
        program = programs.fetch(name)
        expected = program.fetch("iterations") * program.fetch("step").size
        last_depth = -1
        index = -1
        steps = program.fetch("step")
        valid = nodes.all? do |row|
          next false unless row.is_a?(Array) && row.size == width && row.take(4).all?(Integer)
          depth, n, estimate, actual, node, detail, counts = row
          if version >= 3
            next false unless counts.is_a?(Array) && counts.size == COUNT_FIELDS.size
            next false unless counts.all? { |c| c.is_a?(Integer) && c >= -1 }
          end
          next false unless depth.between?(0, last_depth + 1)
          last_depth = depth
          index += 1 if depth.zero?
          ddl = steps[index % steps.size].fetch("sql").start_with?("ALTER ")
          actual >= 0 && node.is_a?(String) && !node.empty? && detail.is_a?(String) &&
            (ddl ? depth.zero? && n == -1 && estimate == -1 && node == "Alter" : n >= 0 && estimate >= 0)
        end
        abort "invalid cost profile #{path} #{name}" unless valid && !result.key?(name) && index + 1 == expected
        result[name] = nodes
      end
    end
    result
  end

  def collect(dir, source, data, budget, filter, resume, paths: false)
    corpus = TomlRB.load_file("#{source}/benchmarks.toml")
    cases = corpus.fetch("bench")
    cases.select! { |b| b.fetch("engines", ["jed"]).include?("jed") && (filter.empty? || filter.include?(b["name"])) }
    return if cases.empty?
    cases.each { |b| b.delete("time_ms"); b.delete("check_iterations") }
    BenchRun.schedule(cases, budget)
    sql = TomlRB.dump(corpus)
    abort "cost manifest roundtrip" unless TomlRB.parse(sql) == corpus
    datasets = File.binread("#{source}/datasets.toml")
    metadata = {"suite" => "cost", "profile_version" => PROFILE_VERSION, "time_ms" => budget, "jed_limits" => BenchRun.limits(true, "512")}
    metadata["capture_paths"] = true if paths
    run = BenchRun.new(dir, metadata, sql, datasets, cases, resume: resume && File.exist?("#{dir}/run.json"))
    probes = cases.map { |b| probe(b) }
    programs = probes.to_h { |b| [b.fetch("name"), b] }
    path = "#{dir}/profiles"
    FileUtils.mkdir_p(path)
    BenchRun.write("#{path}/datasets.toml", datasets)
    BenchRun.write("#{path}/benchmarks.toml", TomlRB.dump({"schema_version" => 1, "bench" => probes}))
    DRIVERS.each do |driver|
      unless run.done?(driver)
        rows = run.rows(driver)
        Tasks.sh(*driver.command, dir, data, run.path(driver), env: run.driver_env(driver, rows).merge("JED_BENCH_INSTRUMENTATION" => nil))
        abort "incomplete timings" unless run.rows(driver).size == cases.size
        run.mark_done(driver)
      end
      file = "#{path}/#{driver.key}.jsonl"
      saved = profile(file, programs, repair: true)
      next if saved.size == cases.size
      warn "Profiling #{driver.key} (#{cases.size - saved.size} cases)"
      cmd = [*driver.command, path, data, File::NULL]
      mode = paths ? "plan_paths" : "plan"
      abort "cost probe failed" unless system(run.driver_env(driver, saved).merge("JED_BENCH_INSTRUMENTATION" => mode), *cmd, out: [file, "a"])
      abort "incomplete profile" unless profile(file, programs).size == cases.size
    end
    run.finish(DRIVERS)
  end
end
