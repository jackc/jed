# frozen_string_literal: true

require "tmpdir"
require "stringio"
require_relative "lib/bench_run"
require_relative "lib/bundle_setup"
require "toml-rb"

def check(condition, message)
  raise message unless condition
end

def rejected(message)
  saved = $stderr
  $stderr = StringIO.new
  yield
  raise "accepted #{message}"
rescue SystemExit => e
  raise if e.success? || !$stderr.string.include?(message)
ensure
  $stderr = saved
end

check(BenchRun.time_ms("100") == 100, "time budget")
%w[0 -1 0.5 3600001 junk].each { |s| rejected("--time-ms") { BenchRun.time_ms(s) } }
corpus = TomlRB.load_file("bench/corpus/benchmarks.toml")
cases = corpus.fetch("bench")
original = cases.map(&:dup)
BenchRun.schedule(cases, 0)
check(original == cases, "fixed mode modified counts")
BenchRun.schedule(cases, 700)
check(TomlRB.parse(TomlRB.dump(corpus)) == corpus, "run snapshot changed SQL")
by_name = cases.to_h { |b| [b["name"], b] }
%w[where_contradiction dml_contradiction].each do |name|
  b = by_name.fetch(name)
  check(b.values_at("warmup", "check_iterations", "time_ms") == [5, 1, 700], "unbounded #{name}")
end
check(by_name.fetch("constant_folding_scan_bound")["check_iterations"] == 8, "lost parameter stream")
check(!by_name.fetch("point_lookup_pk").key?("time_ms"), "lost hot cache")
cases.zip(original).each do |b, before|
  if b["time_ms"]
    check(%w[query write_rollback].include?(b["kind"]), "stateful case changed")
    check(b["check_iterations"].between?(1, b["iterations"]), "invalid check length")
    check(b.fetch("param", []).none? { |p| p["gen"] == "serial" }, "serial stream changed")
  else
    check(b == before, "changed fixed case")
  end
end

Dir.mktmpdir do |root|
  dir = "#{root}/run"
  defn = by_name.fetch("where_contradiction")
  sql = TomlRB.dump({"schema_version" => 1, "bench" => [defn]})
  datasets = "schema_version = 1\n"
  args = [dir, {"suite" => "standard"}, sql, datasets, [defn]]
  run = BenchRun.new(*args, resume: false)
  check(!BenchResults.complete?(dir), "partial run selected as a baseline")
  driver = BenchRun::NATIVE.first
  limited_args = ["#{root}/limited", {"suite" => "standard", "jed_limits" => BenchRun::LIMITS}, sql, datasets, [defn]]
  limited = BenchRun.new(*limited_args, resume: false)
  env = limited.driver_env(driver, {"test" => {}})
  check(env.values_at("JED_BENCH_MAX_COST", "JED_BENCH_LIFETIME_MAX_COST", "JED_BENCH_MAX_QUERY_MEMORY_BYTES",
                      "JED_BENCH_DONE") == %w[250000000 1000000000 67108864 test], "finite session limits")
  check(limited.driver_env(BenchRun::NATIVE[1], {}) == run.driver_env(driver, {}), "limits leaked to PostgreSQL")
  check(BenchRun.new(*limited_args, resume: true).driver_env(driver, {"test" => {}}) == env, "resume lost limits")
  rejected("settings") { BenchRun.new(limited_args[0], args[1], sql, datasets, [defn], resume: true) }
  wide = BenchRun.limits(true, "512")
  wide_args = ["#{root}/wide", {"suite" => "standard", "jed_limits" => wide}, sql, datasets, [defn]]
  BenchRun.new(*wide_args, resume: false)
  wide_env = BenchRun.new(*wide_args, resume: true).driver_env(driver, {"test" => {}})
  check(wide_env == env.merge("JED_BENCH_MAX_QUERY_MEMORY_BYTES" => "536870912"), "memory override changed cost limits")
  rejected("requires --limited") { BenchRun.limits(false, "512") }
  %w[0 -1 1.5 4097].each { |v| rejected("positive integer") { BenchRun.limits(true, v) } }
  rejected("unsupported Jed limits") do
    BenchRun.new("#{root}/bad", {"jed_limits" => wide.merge("max_cost" => 0)}, sql, datasets, [defn], resume: false)
  end
  path = run.path(driver)
  row = {"schema" => 2, "engine" => driver.engine, "lang" => driver.lang, "variant" => driver.variant,
         "bench" => defn["name"], "dataset" => defn["dataset"], "warmup" => 5,
         "fingerprint" => Digest::SHA256.hexdigest(datasets), "checksum" => "123456789abcdef0",
         "readers" => 0, "rows_total" => 100, "iterations" => 100, "total_ns" => 700_000_000,
         "ns_per_op" => 7_000_000, "min_ns" => 7_000_000, "p50_ns" => 7_000_000,
         "p90_ns" => 7_000_000, "p99_ns" => 7_000_000}
  line = JSON.generate(row) + "\n"
  File.binwrite(path, line + '{"bench":')
  run = BenchRun.new(*args, resume: true)
  check(run.rows(driver).values == [row] && File.binread(path) == line, "torn tail recovery")
  rejected("inputs") { BenchRun.new(dir, args[1], sql + " ", datasets, [defn], resume: true) }
  File.binwrite(path, line + line)
  rejected("duplicate") { run.rows(driver) }
  %w[lang engine variant dataset fingerprint checksum iterations warmup].each do |field|
    File.write(path, row.merge(field => "wrong").to_json + "\n")
    rejected("invalid") { run.rows(driver) }
  end
  File.binwrite(path, line)
  run.mark_done(driver)
  run.finish([driver])
  check(BenchResults.complete?(dir), "completed run hidden")
  File.binwrite(path, "")
  rejected("modified completed") { run.rows(driver) }
end
puts "Benchmark scheduling and checkpoint checks passed"
