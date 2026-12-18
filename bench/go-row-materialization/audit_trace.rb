# frozen_string_literal: true

# Single-session diagnostic probes. The trace build supplies counts only.
# Run the identical queries without probes for times and allocations.
unpack(HEAD_REV, "impl/go")
controls = PAIR + %w[full_scan_chainpipe_materialized full_scan_relation_derived full_scan_relation_in
  full_scan_relation_correlated full_scan_operand_product full_scan_operand_case
  full_scan_typed_window full_scan_typed_sort full_scan_textmm_chain full_scan_sort_sparse
  hash_join_equijoin control_owned_group control_owned_sort control_conditional]
body = "WITH c AS MATERIALIZED (SELECT id,v+1 AS x FROM a)"
agg = "#{body} SELECT sum(x) FROM c WHERE x>0"
cases = {
  "numeric" => agg,
  "bare" => "WITH c AS MATERIALIZED (SELECT id,v FROM a) SELECT sum(v+1) FROM c WHERE v+1>0",
  "identity" => "WITH c AS MATERIALIZED (SELECT id,v+0 AS v FROM a) SELECT sum(v+1) FROM c WHERE v+1>0",
  "native_abs" => "#{body} SELECT id,x,CASE WHEN x<0 THEN -x ELSE x END FROM c ORDER BY x,id LIMIT 10",
  "projection" => "#{body} SELECT id,x FROM c ORDER BY x,id LIMIT 10",
  "expr_order" => "#{body} SELECT id,x FROM c ORDER BY x+0,id LIMIT 10",
  "mixed" => "#{body} SELECT id,x,abs(x) FROM c ORDER BY x,id LIMIT 10",
  "residual" => "#{body} SELECT sum(x) FROM c WHERE abs(x)>0",
  "bool" => "WITH c AS MATERIALIZED (SELECT id,v+1 AS x,v>=0 AS keep FROM a) SELECT sum(x) FROM c WHERE keep",
  "distinct" => "#{body} SELECT DISTINCT x FROM c ORDER BY x",
  "window" => "#{body} SELECT id,row_number() OVER (ORDER BY x,id) FROM c ORDER BY id LIMIT 10",
  "union" => "#{body} SELECT sum(x) FROM (SELECT x FROM c UNION ALL SELECT x FROM c) d",
  "cte_join" => "WITH c AS MATERIALIZED (SELECT id,k FROM a) SELECT count(*) FROM c JOIN b ON c.k=b.k",
  "cte_calc_join" => "WITH c AS MATERIALIZED (SELECT id,k+0 AS k FROM a) SELECT count(*) FROM c JOIN b ON c.k=b.k",
  "base_join" => "SELECT count(*) FROM a JOIN b ON a.k=b.k",
  "join_rows" => "SELECT a.id,b.id FROM a JOIN b ON a.k=b.k ORDER BY a.id,b.id LIMIT 10",
  "pushed" => "SELECT count(*) FROM a JOIN b ON a.k=b.k WHERE a.v>0",
  "cte_pair" => "WITH c AS MATERIALIZED (SELECT id,k FROM a), d AS MATERIALIZED (SELECT id,k FROM b) SELECT count(*) FROM c JOIN d ON c.k=d.k",
  "stage" => "SELECT sum(z) FROM (SELECT CASE WHEN v<0 THEN -v ELSE v END AS z FROM a LIMIT 8000) d",
  "nested" => "SELECT sum(z) FROM (SELECT v+1 AS z FROM (SELECT v FROM a LIMIT 9500) d LIMIT 8000) e",
  "recursive" => "WITH RECURSIVE r(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM r WHERE i<100) SELECT sum(i) FROM r",
  "expr_operand" => "SELECT sum(abs(v)) FROM a",
  "mixed_stage" => "SELECT sum(z) FROM (SELECT abs(v) AS z FROM a LIMIT 8000) d",
  "wide_sum" => "WITH c AS MATERIALIZED (SELECT v::bigint AS x FROM a) SELECT sum(x)::bigint FROM c",
  "limited_cost" => agg, "limited_memory" => agg, "spill" => agg
}
File.open(File.join(CORPUS, "benchmarks.toml"), "a") do |file|
  cases.each do |name, sql|
    file.puts <<~TOML

      [[bench]]
      name = "#{name}"
      description = "Go executor audit"
      dataset = "scratch"
      kind = "query"
      sql = #{sql.to_json}
      warmup = 3
      iterations = 11
      seed = 4721
      engines = ["jed"]
      setup_sql = [
        "CREATE TABLE a(id integer PRIMARY KEY, v integer, k integer)",
        "INSERT INTO a SELECT g,g%101-50,1+g%2500 FROM generate_series(1,10000) g",
        "CREATE TABLE b(id integer PRIMARY KEY, k integer)",
        "INSERT INTO b SELECT g,1+g%2500 FROM generate_series(1,10000) g"
      ]
    TOML
  end
end
iterations(controls, 3, 11)
names = controls + cases.keys
edit("bench/go/cmd/bench-jed/main.go") do |s|
  s.sub!("return n, nil\n}\n\nfunc (s *jedStmt) Close", "return n, rows.Err()\n}\n\nfunc (s *jedStmt) Close") or abort "drain"
  s + <<~GO

    func (e *engine) AuditLimits(name string) error {
      switch name {
      case "limited_cost": return e.sess.SetMaxCost(1000000000)
      case "limited_memory": return e.sess.SetMaxQueryMemoryBytes(1000000000)
      case "spill": return e.sess.SetWorkMem(65536)
      }
      return nil
    }
  GO
end
runner = "bench/go/internal/bench/runner.go"
edit(runner) do |s|
  insert(s, /stmt, err := eng.Prepare\(b.SQLFor\(cfg.Engine\)\)/,
    "if err := eng.(interface{AuditLimits(string) error}).AuditLimits(b.Name); err != nil { return res, err }")
end
build("plain")
expected = bench("plain", "plain", names)

# Each entry adds a counter at a named boundary in the isolated source tree.
# All events use the same unit across runs. Some nest inside others.
sites = {
  "format" => {"packedLeaf) value" => "packed", "packedLeaf) valueResolved" => "packed",
    "packedLeaf) rowInto" => "full_row"},
  "storage" => {"tableStore) readMasked" => "masked"},
  "typed_expr" => {"typedExpressions) load" => ["load", "rows"], "batchColumn) value" => "to_value",
    "typedComparison) eval" => ["tested", "selectedCount(active)"]},
  "typed_relation" => {"typedRelation) appendSlot" => "owned", "typedRelation) appendRow" => "repack",
    "typedBatch) row" => "expand", "typedReader) selectRows" => ["filter", "r.source.n"],
    "relationBuffer) readCTE" => ["cte_read", "r.count()"]},
  "typed_join" => {"typedRelation) readInto" => "join_expand", "typedMatches) emit" => ["match", "len(hits)"]},
  "typed_order" => {"typedRelation) gather" => ["gather", "len(positions)"]},
  "pipeline" => {"pipelineStage) project" => "stage_row"},
  "leaf_expr_group" => {"leafExpressions) evaluate" => "operand_row"},
  "leaf_project" => {"projectionLanes) appendRow" => "lane_row"},
  "blocking_spill" => {"rowSpool) push" => "spool"},
  "spill" => {"spillWriteRow" => "spill_write", "spillReadRow" => "spill_read"},
  "eval" => {"rExpr) eval" => "eval"}
}
sites.each do |file, probes|
  edit("impl/go/#{file}.go") do |s|
    probes.each do |fn, value|
      key, amount = Array(value)
      pattern = /^func .*?#{Regexp.escape(fn)}\(.*\{\n/
      abort "probe #{fn}" unless s.scan(pattern).size == 1
      s.sub!(pattern) { |match| match + "AuditCounts[\"#{key}\"] += #{amount || 1}\n" }
    end
    s
  end
end
edit("impl/go/typed_relation.go") do |s|
  insert(s, /cols\[j\]\.put\(at, em\.cols/, 'AuditCounts["lane_to_owned"]++')
end
edit("impl/go/pipeline_aggregate.go") do |s|
  insert(s, /c\.eng\.laneTools\(\)\.pipelineBatches\+\+/, 'AuditCounts["committed"] += n')
end
edit("impl/go/pipeline.go") do |s|
  insert(s, /for i := range p\.stages \{\n\s*stage := &p\.stages\[i\]\n\s*keep, err := stage\.project/, 'AuditCounts["pull"]++')
end
edit("impl/go/typed_batch.go") { |s| s + "\nvar AuditCounts = map[string]int{}\n" }
edit(runner) do |s|
  insert(s, /"runtime"/, %Q("encoding/json"\njed "github.com/jackc/jed/impl/go"))
  insert(s, /measure := os.Getenv/, "clear(jed.AuditCounts)")
  insert(s, /\/\/ Write kinds: the checksum/, <<~GO)
    for k,v := range jed.AuditCounts {
      if v % b.Iterations != 0 { panic(k) }
      jed.AuditCounts[k] = v / b.Iterations
    }
    counts,err := json.Marshal(jed.AuditCounts)
    if err != nil {panic(err)}
    if err := os.WriteFile(os.Getenv("TRACE_DIR")+"/"+b.Name+".json", counts, 0600); err != nil {panic(err)}
  GO
end
build("trace")
actual = bench("trace", "trace", names, "TRACE_DIR" => OUT)
abort "trace checksum or row count mismatch" unless actual == expected
[%w[numeric bare identity limited_cost limited_memory spill], %w[mixed native_abs],
 %w[base_join cte_join cte_calc_join cte_pair], %w[projection expr_order], %w[stage mixed_stage]].each do |group|
  abort "control mismatch #{group}" unless expected.values_at(*group).uniq.one?
end
puts "#{names.length} matching query traces"
