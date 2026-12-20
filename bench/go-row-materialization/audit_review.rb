# frozen_string_literal: true

# Replay both earlier diagnostic sets, including the guardrail controls.
require_relative "audit_trace"
require_relative "audit_remaining"

file = File.join(CORPUS, "benchmarks.toml")
fixtures = TomlRB.load_file(file).fetch("bench").select do |b|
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
      setup_sql = #{setup.to_json}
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
names = fixtures.map { |b| b.fetch("name") } + extra.keys + controls
iterations(names, 3, 11)
iterations(%w[pk_point_tiny point_lookup_pk_miss], 500, 20_000)
iterations(%w[decimal_filter_scan decimal_group_by decimal_sum_scan decimal_arith_scan], 1, 3)
iterations(%w[audit_in_hit audit_any_hit audit_any_null audit_in_null audit_in_repeat audit_any_repeat
  audit_dedup_count audit_distinct_count audit_group_count audit_rank audit_top audit_partition
  audit_rank_owned audit_rank_pk control_key_pair control_key_float control_key_wide control_key_text], 5, 60)

if MODE == "review-profile"
  unpack(HEAD_REV, "impl/go")
  require_relative "audit_pprof"
  edit("bench/go/internal/bench/runner.go") do |s|
    s.sub!("runtime.MemProfileRate = 1", "runtime.MemProfileRate = 16384") or abort "sample rate"
    s.sub!('if strings.Contains(filter, ",")', 'if filter != ""') or abort "filter"
  end
  build("profile")
  # Use separate runs for CPU and allocation samples. Setup and warmup
  # are outside both profiles. Sampling keeps the large setup tables viable.
  {"pushed" => 150, "join_pushed" => 500, "base_join" => 320, "join_rows" => 95,
   "full_scan_chainpipe_materialized" => 150, "full_scan_chainpipe_group" => 600,
   "residual" => 620, "mixed_stage" => 1800, "control_distinct_computed" => 260,
   "decimal_filter_scan" => 80, "decimal_arith_scan" => 32, "decimal_group_by" => 70,
   "full_scan_group_hash_many" => 110, "full_scan_relation_correlated" => 280,
   "union" => 380, "full_scan_textmm_chain" => 200, "control_owned_group" => 180}.each do |name, count|
    iterations([name], 3, count)
    profile("profile", name, "cpu")
    iterations([name], 3, 8)
    profile("profile", name, "mem")
  end
  return
end

unpack("61b39fd58fd79e4f4055995a2b18cbd70c199e29", "impl/go")
build("before")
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

if MODE == "review-check"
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
trace(names, expected, per_query: false)
puts "#{names.size} matching query traces"
