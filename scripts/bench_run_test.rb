# frozen_string_literal: true

require "tmpdir"
require "stringio"
require_relative "lib/bench_cost_report"
require_relative "lib/bench_paths"
require_relative "lib/bench_join_inputs"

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

# A typed final fold alone can conceal row reconstruction earlier.
# Count index hits before the residual, then surviving pairs and
# extensions, and finally the positions accepted by the group stage.
inputs = BenchJoinInputs.cases
test = inputs.fetch("join_cover_residual_group_filtered_direct_lane")
plan = [[0, 4, 0, 0, "Aggregate", "", [4, 176]], [1, 176, 0, 0, "Nested Loop", "", [176, 320]],
        [2, 128, 0, 0, "Scan s", "", [128, 128]], [2, 192, 0, 0, "Scan d", "", [192, 192]]]
events = [["scan/covering", 126, 192, 0, -1], ["scan/column", 1, 128, 0, -1], ["join/index", 1, 128, -1, -1],
          ["join/typed", 1, 176, 0, -1], ["group/typed", 1, 176, 0, -1]]
failure = ->(paths) { BenchJoinInputs.failure(test, plan, paths) }
check(!failure.call(events), "complete typed join")
check(failure.call(events.drop(1)), "accepted missing inner access")
check(failure.call(events + [["project/row", 1, 176, 176, -1]]), "accepted row handover")
check(failure.call(events + [["fallback/join", 1, 0, 0, -1]]), "accepted fallback")
check(failure.call(events + [["scan/row", 1, 128, 128, -1]]), "accepted rebuilt scan input")
check(failure.call(events[0...-1] + [["group/typed", 1, 175, 0, -1]]), "accepted partial fold")
check(failure.call(events.reject { |e| e.first == "join/typed" }), "accepted missing match counts")
check(test.checksum == inputs.fetch("join_hash_residual_group_filtered_materialized_sql").checksum,
      "equivalent joins disagree")

# The last stage receives 384 matches, the second index probes all
# 192 matches of the first and both stages together read 576 hits.
chain = inputs.fetch("join_multi_cover_group_filtered_direct_lane")
nodes = [[0, 4, 0, 0, "Aggregate", "", [4, 384]],
         [1, 384, 0, 0, "Nested Loop", "", [384, 576]],
         [2, 192, 0, 0, "Nested Loop", "", [192, 320]],
         [3, 128, 0, 0, "Scan s", "Full scan", [128, 128, 0, 1]],
         [3, 192, 0, 0, "Scan d", "Index-nested-loop", [192, 192, 0, 128]],
         [2, 384, 0, 0, "Scan d", "Index-nested-loop", [384, 384, 0, 192]]]
paths = [["scan/column", 1, 128, 0, -1], ["scan/covering", 318, 576, 0, -1],
         ["join/index", 2, 320, -1, -1], ["join/typed", 2, 576, 0, -1], ["group/typed", 1, 384, 0, -1]]
reason = -> { BenchJoinInputs.failure(chain, nodes, paths) }
check(!reason.call, "complete multiway handover")
[[2, 2, 128], [3, 1, 1], [3, 2, 384], [3, 3, 192], [0, 2, 64], [4, 2, 576]].each do |path, field, wrong|
  saved = paths[path][field]
  paths[path][field] = wrong
  check(reason.call, "accepted incomplete joined path #{path}, field #{field}")
  paths[path][field] = saved
end
name = chain.query.fetch("name")
plans = {name => nodes * 2, chain.pair => nodes * 2}
sample = [4, 0, paths]
verify = ->(samples) { BenchJoinInputs.sample_failure([chain, chain], plans, samples) }
check(!verify.call([sample, sample]), "complete parameter stream")
check(verify.call([sample]), "accepted a missing parameter sample")
check(verify.call([sample, [4, 0, sample[2].take(4)]]).include?("sample 2"), "ignored a late fallback")
plans[chain.pair] = nodes
check(verify.call([sample, sample]), "unequal callback profiles")

nodes[2][6][0] = 191
check(reason.call, "accepted the wrong intermediate cardinality")
check(inputs.fetch("join_multi_nullable_whole_plain_direct_sql").matches == 320, "lost NULL extensions")

# A missing position has NULL bodies, never the zero-length bodies of
# a present match. Check actual bytes separately from presence counts.
payload = BenchJoinInputs.match(7, [5, 11, nil], :both)
check(payload.bodies == ["", "\x00".b, "", "\xff".b, "é3", "".b, nil, nil], "payload validity or ordering")
check(inputs.count { |name, _| name.start_with?("join_payload_") } == 798, "incomplete payload matrix")
counts = inputs.fetch("join_payload_hash_left_whole_plain_direct_counts")
check(counts.query["sql"].start_with?("SELECT count(s.t),count(s.r),count(d.l),count(d.m),count(*) FROM"),
      "count-only control must not depend on another expression")
owned = inputs.fetch("join_payload_hash_left_whole_filtered_materialized_lane")
check(owned.checksum == inputs.fetch("join_payload_fetch_left_whole_filtered_inline_sql").checksum,
      "fetch or CTE changed the expected answer")
nodes = [[0, 1, 0, 0, "Aggregate", "", [1, 224]], [1, 224, 0, 0, "CTE p", "materialized", [224]],
         [2, 224, 0, 0, "Hash Join", "", [224, 224]],
         [3, 128, 0, 0, "Scan s", "", [128, 128]], [3, 96, 0, 0, "Scan d", "", [96, 96]]]
paths = [["scan/column", 2, 224, 0, -1], ["join/hash", 1, 128, -1, -1], ["join/typed", 1, 224, 0, -1],
         ["aggregate/typed", 1, 224, 0, -1], ["project/typed", 1, 224, 0, -1]]
reason = -> { BenchJoinInputs.failure(owned, nodes, paths) }
check(!reason.call, "complete projected payload")
paths.last[2] = 223
check(reason.call, "accepted incomplete payload projection")
paths.pop
check(reason.call, "accepted missing payload projection")

check(inputs.count { |name, _| name.start_with?("join_key_") } == 966, "incomplete variable-key matrix")
check(BenchJoinInputs.body_keys(%w[k t r]) == %w[k t r], "duplicated a semi-join grouping slot")
keyed = inputs.fetch("join_key_hash_left_group_filtered_derived_sql")
check(keyed.checksum == inputs.fetch("join_key_raw_left_group_filtered_inline_lane").checksum,
      "registered binary equality classes differ from bytea")
check(inputs.fetch("join_key_cover_inner_whole_plain_direct_sql").access == "scan/index",
      "mistook a variable-key fetch for an integer covering read")
compound = inputs.fetch("join_key_compound_inner_whole_plain_direct_sql")
nodes = [[0, 1, 0, 0, "Aggregate", "", [1, 192]], [1, 192, 0, 0, "Hash Join", "inner; keys=2; on:conjuncts=2", [192, 224]],
         [2, 128, 0, 0, "Scan s", "", [128, 128]], [2, 96, 0, 0, "Scan d", "", [96, 96]]]
paths = [["scan/column", 2, 224, 0, -1], ["join/hash", 1, 128, -1, -1], ["join/typed", 1, 192, 0, -1],
         ["aggregate/typed", 1, 192, 0, -1]]
reason = -> { BenchJoinInputs.failure(compound, nodes, paths) }
check(!reason.call, "complete mixed equality key")
nodes[1][5] = "inner; keys=1; on:conjuncts=2"
check(reason.call, "accepted an incomplete mixed equality key")
boundaries = inputs.select { |name, _| name.start_with?("join_boundary_") }
check(boundaries.size == 60, "incomplete join boundary matrix")
boundaries.each_value { |entry| check(entry.checksum == inputs.fetch(entry.pair).checksum, "SQL/callback mismatch") }
check(inputs.fetch("join_boundary_single_semi_sql").matches == 3024, "ignored rejected candidates")
check(inputs.fetch("join_boundary_hash_semi_sql").matches == 3072, "lost the second candidate")
check(inputs.fetch("join_boundary_index_left_reject_sql").matches == 128, "missing NULL extensions")
prefix = inputs.fetch("join_boundary_index_prefix_sql")
check(prefix.steps == [["index", 128, 192], ["index", 192, 162]], "lost a sibling or ignored a rejected point")
{"deep" => [174_912, 1536], "hybrid" => [39_180, 288], "fetch" => [43_728, 384],
 "preserved" => [13_218, 224]}.each do |name, answer|
  narrow = inputs.fetch("join_boundary_narrow_#{name}_sql")
  check(narrow.checksum == BenchJoinInputs.checksum([answer]), "incorrect final operand or fanout for #{name}")
  check(narrow.matches == narrow.steps.last.last, "wrong final cardinality for #{name}")
end
{"adjacent" => 782_805, "spaced" => 779_439, "unique" => 991_773}.each do |name, sum|
  probe = inputs.fetch("join_boundary_probe_#{name}_sql")
  check(probe.checksum == BenchJoinInputs.checksum([[sum, 896]]), "wrong sibling residual for #{name} probes")
  check(probe.hits == 768 && probe.probes == 1408 && probe.matches == 896, "incorrect #{name} probe counts")
end
primary = inputs.fetch("join_boundary_probe_primary_sql")
check(primary.checksum == BenchJoinInputs.checksum([[297_792, 192, 512]]), "ignored changing point residual")
check(primary.probes == 512 && primary.hits == 384 && primary.matches == 512, "wrong primary probe counts")
check(inputs.fetch("join_boundary_input_materialized_sql").materialized_input == 4096, "lost the owned input")

# A small first parameter can hide an expensive fallback on the last one.
entries = BenchJoinInputs::TRACKER.keys.map { |name| {"name" => name, "sql" => "SELECT 1"} }
tracker = BenchJoinInputs.tracker_controls(entries)
check(tracker.size == 8, "incomplete application join coverage")
series = tracker.fetch("issues_statistics")
check(series.size == 8 && series.last.matches == 934, "missing high fan-out statistics sample")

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

# Cost profiles must sample the same bindings, without applying EXPLAIN
# to the statement the timing harness runs.
b = {"name" => "x", "kind" => "query", "iterations" => 200, "warmup" => 5,
     "check_iterations" => 8, "sql" => "SELECT $1", "param" => [{"gen" => "serial", "start" => 1}]}
probe = BenchCost.probe(b)
check(probe.values_at("warmup", "iterations") == [5, 8], "cost sample window")
check(probe["step"] == [{"sql" => "SELECT $1", "args" => [1]}], "cost statement")
check(b["sql"] == "SELECT $1", "original SQL retained")
writes = BenchCost.probe(b.merge("kind" => "write_rollback", "batch" => 11, "sql" => "DELETE FROM t WHERE id=$1"))
check(writes["step"][0]["sql"] == "EXPLAIN (ANALYZE, VERBOSE) DELETE FROM t WHERE id=$1", "DML fallback")
check(writes.values_at("warmup", "iterations", "setup_sql") == [0, 11, ["BEGIN"]], "cost write batch")
cte = BenchCost.probe(b.merge("sql" => "WITH u AS (UPDATE t SET i=$1 RETURNING i) SELECT i FROM u"))
check(cte["step"][0]["sql"].start_with?("EXPLAIN (ANALYZE, VERBOSE) WITH"), "DML in a read-shaped CTE")
check(BenchCost.ranks([1, 3, 3, 2]) == [0, 2.5, 2.5, 1], "tied ranks")
check(BenchCost.pearson([1, 1], [1, 2]).nil?, "degenerate sample")
pairs = [[0, 1], [nil, 2], [1, 4], [2, 2], [4, 1]].map { |x, y| {x: x, y: y} }
n, raw, log, rank = BenchCost.metrics(pairs, :x, :y)
check(n == 3 && (raw + 13.0 / 14).abs < 1e-10 && (log + 1).abs < 1e-10 && rank == -1, "pair selection")
Dir.mktmpdir do |dir|
  path = "#{dir}/profile.jsonl"
  programs = {"x" => probe.merge("iterations" => 1)}
  nodes = [[0, 1, 38, 38, "Limit", "limit=1"], [1, 1, 35, 35, "Join", ""],
           [2, 1, 8, 8, "Scan a", ""], [2, 1, 22, 22, "Scan b", ""]]
  nodes.each { |row| row << [1, 1, 0, 1, -1, -1] }
  paths = [["scan/point", 1, 1, 1, -1]]
  [["stats", [], []], ["paths", [], paths], ["plan_paths", nodes, paths]].each do |mode, plan, observed|
    samples = [[1, 38, observed]]
    File.write(path, JSON.generate(["x", plan, samples]) + "\n")
    check(BenchPaths.verify(path, mode, {"x" => nodes}) == {"x" => samples}, "verified #{mode}")
  end
  File.write(path, JSON.generate(["x", [], [[1, 39, paths]]]) + "\n")
  rejected("changed totals") { BenchPaths.verify(path, "paths", {"x" => nodes}) }
  rejected("changed plan") { BenchPaths.verify(path, "plan_paths", {"x" => nodes}) }
  rejected("lost early join exit") { BenchPaths.check_control("join_inl_topn", [["join/index", 1, 1000, 0, -1]], "x") }
  single = ["decode/integer", 1, 1_000_000, 0, 4_000_000]
  pair = ["decode/integer", 1, 2_000_000, 0, 8_000_000]
  group = ["group/typed", 1, 1_000_000, 0, -1]
  BenchPaths.check_control("group_by_agg", [single, group], "x")
  BenchPaths.check_control("group_by_agg_multi_key", [pair, group], "x")
  rejected("unexpected bucket decode") { BenchPaths.check_control("group_by_agg", [pair, group], "x") }
  rejected("lost direct grouping") do
    BenchPaths.check_control("group_by_agg", [single, ["group/column", 1, 1_000_000, 1_000_000, -1]], "x")
  end
  direct = ["group/packed", 1, 100_000, 0, -1]
  BenchPaths.check_control("full_scan_egroup_case", [direct], "x")
  rejected("lost direct grouping") do
    BenchPaths.check_control("full_scan_egroup_case_pair", [direct, ["fallback/group", 1, -1, -1, -1]], "x")
  end
  rejected("lost direct grouping") do
    BenchPaths.check_control("control_pkeys_case", [["group/typed", 1, 100_000, 1, -1]], "x")
  end
  [paths * 2, [["bogus", 1, 1, 1, -1]], [["scan/point", 0, 1, 1, -1]],
   [["scan/point", 1, 1, 1, -2]]].each do |bad|
    rejected("invalid execution paths") { BenchPaths.check_paths(bad, "x") }
  end
  parents, own = BenchCost.operator_costs(nodes)
  check(parents == [nil, 0, 1, 1] && own == [3, 5, 8, 22] && own.sum == 38, "own cost attribution")
  check(BenchCost.operator_costs([nodes[2].dup.tap { |r| r[0] = 0 }, nodes[1]]).last.nil?, "negative residual")
  csv = []
  BenchCost.write_operators(csv, "test", "x", "go", probe, nodes * 2)
  check(csv[4][3..7] == [2, 1, "native", 1, nil] && csv[7][14] == 22, "new binding resets tree")
  check(csv[7].last(6) == [1, 1, 0, 1, nil, nil], "zero and unavailable counts")
  legacy = nodes.map { |row| row.take(6) }
  File.write(path, JSON.generate(["x", legacy]) + "\n")
  check(BenchCost.profile(path, programs, version: 2)["x"] == legacy, "historical cost-only profiles")
  rejected("invalid cost profile") { BenchCost.profile(path, programs) }
  [[1], [1, 1, 0, -2, 0, 0], [1, 1, 0, "1", 0, 0]].each do |bad|
    File.write(path, JSON.generate(["x", [legacy[0] + [bad]]]) + "\n")
    rejected("invalid cost profile") { BenchCost.profile(path, programs) }
  end
  line = JSON.generate(["x", nodes]) + "\n"
  File.write(path, line + "[")
  rejected("incomplete profile") { BenchCost.profile(path, programs) }
  check(BenchCost.profile(path, programs, repair: true) == {"x" => nodes}, "torn profile recovery")
  File.write(path, line + line)
  rejected("invalid cost profile") { BenchCost.profile(path, programs) }
end
puts "Benchmark scheduling, calibration and checkpoint checks passed"
