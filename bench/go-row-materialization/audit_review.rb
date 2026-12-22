# frozen_string_literal: true

# Replay both earlier diagnostic sets, including the guardrail controls.
require_relative "audit_trace"
require_relative "audit_remaining"

file = File.join(CORPUS, "benchmarks.toml")
corpus = TomlRB.load_file(file).fetch("bench")
fixtures = corpus.select do |b|
  ["Go executor audit", "Go representation audit"].include?(b.fetch("description"))
end
abort "fixture drift" unless fixtures.length == 61

# Keep the same table, result and demand while moving a single expression
# or a materialization fence. Change join fanout without changing input size.
cte = "WITH c AS MATERIALIZED (SELECT id,v+1 AS x FROM a)"
extra = {
  "typed_residual" => "#{cte} SELECT sum(x) FROM c WHERE x<>0",
  "typed_operand" => "SELECT sum(CASE WHEN v<0 THEN -v ELSE v END) FROM a",
  "stage_direct" => "SELECT sum(z) FROM (SELECT v+1 AS z FROM a LIMIT 8000) d",
  "stage_owned" => "WITH d AS MATERIALIZED (SELECT v+1 AS z FROM a LIMIT 8000) SELECT sum(z) FROM d",
  "union_fold" => "#{cte} SELECT (SELECT sum(x) FROM c)+(SELECT sum(x) FROM c)",
  "join_one" => "SELECT count(*) FROM a JOIN b ON a.id=b.id",
  "join_sum" => "SELECT sum(a.v) FROM a JOIN b ON a.k=b.k",
  "join_filter" => "SELECT count(*) FROM a JOIN b ON a.k=b.k WHERE a.v+b.id>0",
  "join_group" => "SELECT a.v,count(*) FROM a JOIN b ON a.k=b.k GROUP BY a.v ORDER BY a.v",
  "join_pushed" => "WITH c AS MATERIALIZED (SELECT k FROM a WHERE v>0) SELECT count(*) FROM c JOIN b ON c.k=b.k",
  "top_groups" => "SELECT v,min(id) FROM a GROUP BY v ORDER BY v",
  "key_groups" => "SELECT DISTINCT ON (v) v,id FROM a ORDER BY v,id"
}
if MODE == "review-check"
  join = "FROM a JOIN b ON a.k=b.k"
  extra.merge!(
    "pushed_few" => "SELECT count(*) #{join} WHERE a.v=-49",
    "pushed_all" => "SELECT count(*) #{join} WHERE a.v>=-50",
    "pushed_other" => "SELECT count(*) #{join} WHERE b.k<=1250",
    "pushed_output" => "SELECT a.id,b.id #{join} WHERE a.v>0 ORDER BY a.id,b.id LIMIT 10"
  )
end
setups = {}
if POST_JOIN
  lookup = corpus.find { |b| b["name"] == "full_scan_relation_correlated" }
  groups = corpus.find { |b| b["name"] == "full_scan_group_hash_many" }
  {"point_bare" => lookup["sql"].sub("b.p+b.q", "b.p"),
   "point_miss" => lookup["sql"].sub("FROM t a", "FROM misses a"),
   "point_direct" => "SELECT p+q FROM t LIMIT 2000"}.each do |name, sql|
    extra[name] = sql
    setups[name] = lookup["setup_sql"]
  end
  setups["point_miss"] += ["CREATE TABLE misses (id integer PRIMARY KEY)",
                           "INSERT INTO misses SELECT g+100000 FROM generate_series(1,2000) AS g"]
  # Bound the work even when an expression prevents an index lookup.
  extra["small_point"] = lookup["sql"].sub("2000", "16")
  extra["small_expr"] = extra["small_point"].sub("a.id", "a.id+0")
  setups["small_point"] = setups["small_expr"] = lookup["setup_sql"].map { |q| q.sub("1, 100000)", "1, 1000)") }
  extra["groups_ten"] = groups["sql"] + " LIMIT 10"
  extra["groups_unordered"] = groups["sql"].delete_suffix(" ORDER BY k")
  setups["groups_ten"] = setups["groups_unordered"] = groups["setup_sql"]
end
setup = fixtures.find { |b| b["name"] == "numeric" }.fetch("setup_sql")
File.open(file, "a") do |f|
  extra.each do |name, sql|
    f.puts <<~TOML

      [[bench]]
      name = "#{name}"
      description = "Executor review"
      dataset = "scratch"
      kind = "query"
      sql = #{sql.to_json}
      warmup = 3
      iterations = 11
      seed = 4721
      engines = ["jed"]
      setup_sql = #{setups.fetch(name, setup).to_json}
    TOML
  end
end
controls = %w[
  full_scan_relation_chain full_scan_chainpipe_group full_scan_chainpipe_materialized
  full_scan_relation_shared full_scan_textmm_chain full_scan_typed_window full_scan_typed_sort
  full_scan_operand_product full_scan_operand_case full_scan_relation_derived
  full_scan_relation_correlated full_scan_relation_in full_scan_group_hash_many
  full_scan_textpipe_tuple full_scan_operand_mixed full_scan_typed_project
  control_owned_group control_owned_sort control_conditional control_cte_filtered
  control_distinct_computed control_count_distinct_base control_distinct_base control_win_spool
  control_key_pair control_key_float control_key_wide control_key_text
  decimal_filter_scan decimal_arith_scan decimal_group_by decimal_sum_scan
  pk_point_tiny point_lookup_pk_miss
]
if POST_JOIN
  controls += %w[control_union_shared control_union_top control_union_order control_carry_chain
                 control_arith_product control_dkey_count control_dkey_group control_djoin_cross
                 control_djoin_cte control_djoin_wide]
end
names = fixtures.map { |b| b.fetch("name") } + extra.keys + controls
iterations(names, 3, 11)
iterations(%w[pk_point_tiny point_lookup_pk_miss], 500, 20_000)
iterations(%w[decimal_filter_scan decimal_group_by decimal_sum_scan decimal_arith_scan], 1, 3)
iterations(%w[audit_in_hit audit_any_hit audit_any_null audit_in_null audit_in_repeat audit_any_repeat
  audit_dedup_count audit_distinct_count audit_group_count audit_rank audit_top audit_partition
  audit_rank_owned audit_rank_pk control_key_pair control_key_float control_key_wide control_key_text], 5, 60)

if MODE.start_with?("review-limits")
  require_relative "audit_limits"
  return
end

if MODE.end_with?("-profile")
  unpack(HEAD_REV, "impl/go")
  require_relative "audit_pprof"
  edit("bench/go/internal/bench/runner.go") do |s|
    s.sub!("runtime.MemProfileRate = 1", "runtime.MemProfileRate = 16384") or abort "sample rate"
    s.sub!('if strings.Contains(filter, ",")', 'if filter != ""') or abort "filter"
  end
  build("profile")
  # Use separate runs for CPU and allocation samples. Setup and warmup
  # are outside both profiles. Sampling keeps the large setup tables viable.
  counts = if POST_JOIN
    {"pushed" => 420, "base_join" => 320, "join_rows" => 100, "join_sum" => 180,
     "full_scan_chainpipe_materialized" => 270, "residual" => 2000, "mixed_stage" => 1800,
     "expr_operand" => 4200, "control_distinct_computed" => 260, "key_groups" => 240,
     "decimal_arith_scan" => 100, "control_djoin_cross" => 340,
     "full_scan_group_hash_many" => 110, "groups_ten" => 130,
     "full_scan_relation_correlated" => 280, "union" => 3000, "small_expr" => 500,
     "full_scan_textmm_chain" => 200}
  else
    {"pushed" => 150, "join_pushed" => 500, "base_join" => 320, "join_rows" => 95,
     "full_scan_chainpipe_materialized" => 150, "full_scan_chainpipe_group" => 600,
     "residual" => 620, "mixed_stage" => 1800, "control_distinct_computed" => 260,
     "decimal_filter_scan" => 80, "decimal_arith_scan" => 32, "decimal_group_by" => 70,
     "full_scan_group_hash_many" => 110, "full_scan_relation_correlated" => 280,
     "union" => 380, "full_scan_textmm_chain" => 200, "control_owned_group" => 180}
  end
  counts.each do |name, count|
    iterations([name], 3, count)
    profile("profile", name, "cpu")
    iterations([name], 3, 8)
    profile("profile", name, "mem")
  end
  return
end

unpack(POST_JOIN ? REVIEW_REV : "61b39fd58fd79e4f4055995a2b18cbd70c199e29", "impl/go")
build("before")
# A file renamed between revisions would otherwise survive the overlay.
File.rename(File.join(WORK, "impl/go"), File.join(WORK, "baseline-go")) if POST_JOIN
unpack(HEAD_REV, "impl/go")
build("after")
def pairs(labels, names, count)
  expected = nil
  count.times do |i|
    order = i.even? ? labels : labels.reverse
    order.each do |label|
      result = bench(label, "#{label}-#{i + 1}", names)
      expected ||= result
      abort "output mismatch" unless result == expected
    end
  end
  expected
end

if MODE == "review-joins-focus"
  longer = %w[full_scan_textmm_chain groups_ten groups_unordered full_scan_group_hash_many]
  iterations(longer, 7, 90)
  pairs(%w[before after], longer, 6)
elsif MODE == "review-joins-check"
  longer = %w[groups_unordered groups_ten full_scan_group_hash_many full_scan_textmm_chain
              full_scan_chainpipe_group full_scan_textpipe_tuple full_scan_operand_case
              point_direct projection mixed bare expr_operand audit_rank audit_dedup_count
              recursive audit_sum_narrow audit_bool_group audit_any_null audit_sum_int
              pk_point_tiny point_lookup_pk_miss]
  iterations(longer.first(7), 5, 30)
  iterations(longer.drop(7), 20, 420)
  iterations(%w[audit_sum_int], 200, 16_000)
  iterations(%w[pk_point_tiny point_lookup_pk_miss], 2000, 80_000)
  pairs(%w[before after], longer, 6)
end

if %w[review-joins-check review-joins-focus].include?(MODE)
  # Only the interval visitor in the disposable copy changes. A whole-key
  # point can yield at most one row, even when the projection is computed.
  FileUtils.cp(File.join(WORK, "after"), File.join(WORK, "stock"))
  if MODE == "review-joins-focus"
    # Check the bound after the cheap bare-column path. Direct cursors
    # pass nil so their eligibility stays exactly as before.
    edit("impl/go/exec_scan.go") do |s|
      s.sub!("bindStreamingScan(c.plan, c.scan.store, c.env, c.offset)",
             "bindStreamingScan(c.plan, c.scan.store, c.env, c.offset, nil)") or abort "direct cursor"
      s.sub!("bindStreamingScan(plan, store, env, offset)",
             "bindStreamingScan(plan, store, env, offset, &b)") or abort "interval"
    end
    edit("impl/go/typed_scan.go") do |s|
      s.sub!("offset int64) (*typedScan, *leafStream)", "offset int64, b *keyBound) (*typedScan, *leafStream)") or abort "binder"
      insert(s, /^\t} else if s := compileTypedScan/, "\t} else if b != nil && b.isPoint() {\n\t\treturn nil, nil")
    end
  else
    edit("impl/go/exec_scan.go") do |s|
      gate = "if db.explainActual == nil {"
      abort "scan gate" unless s.scan(gate).one?
      s.sub(gate, "if db.explainActual == nil && !b.isPoint() {")
    end
  end
  build("probe")
  names = %w[full_scan_relation_correlated point_miss point_bare point_direct small_point small_expr
             pk_point_tiny point_lookup_pk_miss full_scan_relation_derived]
  iterations(names, 5, 35)
  iterations(%w[small_point small_expr], 10, 70)
  iterations(%w[pk_point_tiny point_lookup_pk_miss], 2000, 80_000)
  expected = pairs(%w[stock probe], names, 6)
elsif MODE == "review-check"
  longer = %w[full_scan_relation_shared full_scan_textpipe_tuple full_scan_chainpipe_group
              identity projection mixed distinct audit_flag_owned audit_bool_unused audit_sum_int
              pk_point_tiny point_lookup_pk_miss]
  iterations(longer.first(3), 6, 30)
  iterations(longer.drop(3), 20, 160)
  iterations(%w[audit_sum_int], 200, 12_000)
  iterations(%w[pk_point_tiny point_lookup_pk_miss], 2000, 80_000)
  pairs(%w[before after], longer, 6)

  # Counterfactual in WORK only. Keep the pushed row predicate and
  # let the existing typed input collector accept its survivors.
  FileUtils.cp(File.join(WORK, "after"), File.join(WORK, "stock"))
  edit("impl/go/typed_join.go") do |s|
    gate = "\tif pushed && !distinct && p.rels[0].cte == nil && p.rels[1].cte == nil {\n\t\treturn nil\n\t}\n"
    s.sub!(gate, "") or abort "pushed join gate"
  end
  build("probe")
  names = %w[pushed pushed_few pushed_all pushed_other pushed_output base_join join_pushed]
  iterations(names, 4, 20)
  expected = pairs(%w[stock probe], names, 6)
  abort "join control mismatch" unless expected.fetch("pushed") == expected.fetch("join_pushed")
else
  expected = pairs(%w[before after], names, 4)
  [%w[numeric bare identity limited_cost limited_memory spill],
   %w[residual typed_residual], %w[stage mixed_stage], %w[expr_operand typed_operand],
   %w[nested stage_direct stage_owned], %w[union union_fold], %w[pushed join_pushed],
   %w[top_groups key_groups], %w[base_join cte_join cte_calc_join cte_pair],
   %w[full_scan_chainpipe_group full_scan_chainpipe_materialized],
   %w[audit_dedup_count audit_distinct_count audit_group_count],
   %w[audit_any_hit audit_in_hit], %w[audit_any_null audit_in_null],
   %w[audit_any_repeat audit_in_repeat], %w[audit_rank_pk audit_rank_owned]].each do |group|
    abort "control mismatch #{group}" unless group.map { |n| expected.fetch(n) }.uniq.one?
  end
end

require_relative "audit_probes"
probes(
  "format" => {"packedLeaf) rowInto" => "full_row"},
  "storage" => {"tableStore) readMasked" => "masked"},
  "typed_expr" => {"batchColumn) value" => "to_value"},
  "typed_relation" => {"typedBlock) row" => "expand", "typedRelation) appendRow" => "repack"},
  "typed_join" => {"typedRelation) readInto" => "join_expand", "typedMatches) emit" => ["match", "len(hits)"]},
  "pipeline" => {"pipelineStage) project" => "stage_row"},
  "leaf_expr_group" => {"leafExpressions) evaluate" => "operand_row"},
  "blocking_spill" => {"rowSpool) push" => "spool"},
  "spill" => {"spillWriteRow" => "spill_write", "spillReadRow" => "spill_read"},
  "eval" => {"rExpr) eval" => "eval"}
)
if POST_JOIN
  probes("typed_scan" => {"compileTypedScan" => "scan_compile"},
         "typed_relation" => {"typedReader) filterOrdered" => "ordered_filter"},
         "leaf_group_dense" => {"groupFold) finalizeDense" => "finalize_dense"})
  abort "arithmetic lookup mismatch" unless expected.fetch("small_point") == expected.fetch("small_expr")
  abort "point projection mismatch" unless expected.fetch("full_scan_relation_correlated") == expected.fetch("point_direct")
end
trace(names, expected, per_query: false)
puts "#{names.size} matching query traces"
