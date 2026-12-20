# frozen_string_literal: true

require_relative "../../scripts/lib/bundle_setup"
require "toml-rb"

# Screen the pinned workload before adding diagnostic cases. Include possible
# wide SUMs even when a different column supplies the wide type in the DDL.
file = File.join(CORPUS, "benchmarks.toml")
queries = TomlRB.load_file(file).fetch("bench").select do |b|
  b["dataset"] == "scratch" && b["kind"] == "query" && b.fetch("engines", ["jed"]).include?("jed")
end
screen = {}
queries.each do |b|
  sql = b.dig("sql_override", "jed") || b.fetch("sql")
  source = [sql, *(b.dig("setup_sql_override", "jed") || b["setup_sql"])].join(" ")
  hits = []
  hits << "distinct" if sql.match?(/\bdistinct\b/i)
  hits << "window" if sql.match?(/\bover\s*\(/i)
  hits << "boolean" if source.match?(/\bbool(?:ean)?\b/i)
  hits << "membership" if sql.match?(/\b(?:in|any|all)\s*\(/i)
  hits << "sum" if sql.match?(/\bsum\s*\(/i) && source.match?(/\b(?:bigint|numeric|decimal|i64|int8)\b/i)
  screen[b["name"]] = hits.join(",") unless hits.empty?
end
puts "#{screen.size} candidates among #{queries.size} scratch reads"

# Same physical input for all diagnostic cases. The nullable integer
# flag and Boolean encode exactly the same three states.
cte = "WITH c AS MATERIALIZED (SELECT id,v FROM t)"
cases = {
  "dedup" => "#{cte} SELECT DISTINCT v FROM c ORDER BY v",
  "group" => "#{cte} SELECT v FROM c GROUP BY v ORDER BY v",
  "dedup_dense" => "#{cte} SELECT DISTINCT id FROM c ORDER BY id LIMIT 10",
  "dedup_on" => "#{cte} SELECT DISTINCT ON (v) v,id FROM c ORDER BY v,id",
  "dedup_count" => "#{cte} SELECT count(DISTINCT v) FROM c",
  "distinct_count" => "#{cte} SELECT count(v) FROM (SELECT DISTINCT v FROM c) d",
  "group_count" => "#{cte} SELECT count(v) FROM (SELECT v FROM c GROUP BY v) d",
  "top" => "#{cte} SELECT id,v FROM c ORDER BY v,id LIMIT 10",
  "rank" => "#{cte} SELECT id,v,row_number() OVER (ORDER BY v,id) FROM c ORDER BY v,id LIMIT 10",
  "partition" => "#{cte} SELECT id,row_number() OVER (PARTITION BY v ORDER BY id) FROM c ORDER BY id LIMIT 10",
  "rank_pk" => "SELECT id,row_number() OVER (ORDER BY id) FROM t ORDER BY id LIMIT 10",
  "rank_owned" => "#{cte} SELECT id,row_number() OVER (ORDER BY id) FROM c ORDER BY id LIMIT 10",
  "bool_scan" => "SELECT count(*),sum(v) FROM t WHERE keep",
  "flag_scan" => "SELECT count(*),sum(v) FROM t WHERE flag=1",
  "bool_group" => "SELECT count(*) FROM t GROUP BY keep ORDER BY keep",
  "flag_group" => "SELECT count(*) FROM t GROUP BY flag ORDER BY flag",
  "bool_owned" => "WITH c AS MATERIALIZED (SELECT v,keep FROM t) SELECT count(*),sum(v) FROM c WHERE keep",
  "flag_owned" => "WITH c AS MATERIALIZED (SELECT v,flag FROM t) SELECT count(*),sum(v) FROM c WHERE flag=1",
  "bool_expr" => "WITH c AS MATERIALIZED (SELECT v,v>=0 AS ok FROM t) SELECT sum(v) FROM c WHERE ok",
  "bool_pred" => "#{cte} SELECT sum(v) FROM c WHERE v>=0",
  "bool_unused" => "WITH c AS MATERIALIZED (SELECT v,keep FROM t) SELECT sum(v)::bigint FROM c",
  "flag_unused" => "WITH c AS MATERIALIZED (SELECT v,flag FROM t) SELECT sum(v)::bigint FROM c",
  "in_hit" => "SELECT (1 IN (SELECT v FROM t))::text",
  "any_hit" => "SELECT (1 = ANY(SELECT v FROM t))::text",
  "in_null" => "SELECT (999 IN (SELECT v FROM t))::text",
  "any_null" => "SELECT (999 = ANY(SELECT v FROM t))::text",
  "in_repeat" => "SELECT count(*) FROM t WHERE id<=32 AND v IN (SELECT v FROM t)",
  "any_repeat" => "SELECT count(*) FROM t WHERE id<=32 AND v = ANY(SELECT v FROM t)",
  "sum_int" => "SELECT sum(v) FROM t",
  "sum_wide" => "SELECT sum(w)::bigint FROM t",
  "sum_fixed" => "SELECT sum(d)::bigint FROM t",
  "sum_owned" => "WITH c AS MATERIALIZED (SELECT w FROM t) SELECT sum(w)::bigint FROM c",
  "sum_narrow" => "WITH c AS MATERIALIZED (SELECT v FROM t) SELECT sum(v) FROM c",
  "sum_decimal_owned" => "WITH c AS MATERIALIZED (SELECT d FROM t) SELECT sum(d)::bigint FROM c"
}.transform_keys { |name| "audit_#{name}" }
v = "CASE WHEN g%19=0 THEN NULL ELSE g%101-50 END"
File.open(file, "a") do |f|
  cases.each do |name, sql|
    f.puts <<~TOML

      [[bench]]
      name = "#{name}"
      description = "Go representation audit"
      dataset = "scratch"
      kind = "query"
      sql = #{sql.to_json}
      warmup = 3
      iterations = 17
      seed = 4721
      engines = ["jed"]
      setup_sql = [
        "CREATE TABLE t(id integer PRIMARY KEY, v integer, keep boolean, flag integer, w bigint, d numeric(12,2))",
        "INSERT INTO t SELECT g,#{v},CASE WHEN g%7=0 THEN NULL ELSE g%3=0 END,CASE WHEN g%7=0 THEN NULL WHEN g%3=0 THEN 1 ELSE 0 END,#{v},#{v} FROM generate_series(1,10000) g"
      ]
    TOML
  end
end
return if MODE.start_with?("review")

unpack(HEAD_REV, "impl/go")
iterations(screen.keys, 1, 3)
edit("bench/go/cmd/bench-jed/main.go") do |s|
  s.sub!("return n, nil\n}\n\nfunc (s *jedStmt) Close", "return n, rows.Err()\n}\n\nfunc (s *jedStmt) Close") or abort "drain"
end
if MODE == "remaining-profile"
  require_relative "audit_pprof"
  # The standard single-name filter also matches longer names. Each
  # profile must cover exactly one query, including audit_rank.
  edit("bench/go/internal/bench/runner.go") do |s|
    s.sub!('if strings.Contains(filter, ",")', 'if filter != ""') or abort "filter"
  end
  build("profile")
  # Keep full allocation sampling on the small fixtures. It also
  # instruments setup, even though the baseline subtracts that work.
  {"audit_dedup" => 500, "audit_rank" => 500, "audit_bool_owned" => 1500,
   "audit_in_hit" => 8000, "audit_sum_owned" => 6000, "audit_sum_fixed" => 8000,
   "audit_sum_wide" => 12_000, "bool_group_by" => 120, "bool_filter_scan" => 900,
   "derived_body_in_subquery_pk_fallback" => 80, "decimal_sum_bigint" => 500}.each do |name, count|
    iterations([name], 5, count)
    profile("profile", name, "cpu")
    next unless cases.key?(name)

    iterations([name], 3, 12)
    profile("profile", name, "mem")
  end
  return
end

names = screen.keys + cases.keys
build("plain")
expected = bench("plain", "plain", names)
[%w[dedup group], %w[dedup_count distinct_count group_count], %w[rank_pk rank_owned],
 %w[bool_scan flag_scan bool_owned flag_owned], %w[bool_group flag_group], %w[bool_expr bool_pred],
 %w[in_hit any_hit], %w[in_null any_null], %w[in_repeat any_repeat],
 %w[bool_unused flag_unused sum_int sum_wide sum_fixed sum_owned sum_narrow sum_decimal_owned]].each do |group|
  results = group.map { |name| expected.fetch("audit_#{name}") }
  abort "control mismatch #{group}: #{results}" unless results.uniq.one?
end

# Count inside the query loop only. Keep totals because parameter streams
# can visit a different number of rows in each execution.
sites = {
  "format" => {"packedLeaf) value" => "packed", "packedLeaf) valueResolved" => "packed",
    "packedLeaf) rowInto" => "full_row"},
  "leaf_bits" => {"bitValue" => "bit_value"},
  "storage" => {"tableStore) readMasked" => "masked"},
  "typed_expr" => {"batchColumn) value" => "to_value"},
  "typed_relation" => {"typedRelation) appendSlot" => "owned", "typedBlock) row" => "expand",
    "relationBuffer) values" => ["flat", "r.count()"], "relationBuffer) readCTE" => ["cte", "r.count()"]},
  "blocking_spill" => {"rowSpool) push" => "spool", "stateMap) insert" => "set_insert"},
  "spill" => {"spillWriteRow" => "spill_write"},
  "window" => {"applyWindowStage" => ["window", "len(rows)"], "distinctOnRun) newRun" => "run_test"},
  "exec_emit" => {"inMembership" => ["in_elements", "len(list)"]},
  "aggregate" => {"acc) addDecimal" => "decimal", "foldDecimal" => "via_value"},
  "leaf_wide" => {"acc) addWide" => "wide"},
  "eval" => {"rExpr) eval" => "eval"}
}
require_relative "audit_probes"
probes(sites)
edit("impl/go/exec_emit.go") do |s|
  pattern = /func quantifiedMembership\(.*?for _, e := range av.arrayVal\(\).Elements \{\n/m
  s.sub!(pattern) { |match| match + "AuditCounts[\"quantified\"]++\n" } or abort "quantified"
end
edit("impl/go/typed_relation.go") do |s|
  insert(s, /db.laneTools\(\).typed.materializedRows \+=/, 'AuditCounts["row_result"] += len(r.rows)')
end
trace(names, expected, per_query: false)

# Repeat the fixed cases separately from the parameterized census.
2.times do |i|
  run = bench("plain", "repeat#{i}", cases.keys)
  abort "repeat mismatch" unless run == expected.slice(*cases.keys)
end
runs = %w[plain repeat0 repeat1].map do |run|
  File.readlines(File.join(OUT, run, "go.jsonl")).to_h do |line|
    b = JSON.parse(line)
    [b.fetch("bench"), b]
  end
end
counts = names.to_h { |name| [name, JSON.parse(File.read(File.join(OUT, "#{name}.json")))] }
events = (sites.values.flat_map(&:values).map { |v| Array(v).first } + %w[quantified row_result]).uniq.sort
abort "unknown counter" unless (counts.values.flat_map(&:keys) - events).empty?
File.open(File.join(OUT, "remaining.tsv"), "w") do |f|
  f.puts (%w[category bench iterations rows_total checksum] + %w[ns1 ns2 ns3 bytes allocs] + events).join("\t")
  names.each do |name|
    b = runs.first.fetch(name)
    times = runs.map { |r| r.dig(name, "ns_per_op") }
    f.puts ([screen.fetch(name, "fixture"), name, *b.values_at("iterations", "rows_total", "checksum"),
      *times, b["bytes_per_op"].round, b["allocs_per_op"].round] +
      events.map { |e| counts[name].fetch(e, 0) }).join("\t")
  end
end
puts "#{names.length} matching query traces"
