# frozen_string_literal: true

# Repeat the December 21 session review and exercise both limits together.
names = %w[
  pk_point_tiny point_lookup_pk_miss control_update full_scan_operand_product
  full_scan_relation_chain full_scan_chainpipe_group full_scan_chainpipe_materialized
  full_scan_relation_shared full_scan_textmm_chain full_scan_relation_correlated
  numeric limited_cost limited_memory spill stage mixed_stage expr_operand typed_operand
  audit_rank audit_dedup_count audit_in_repeat control_distinct_computed key_groups
  top_groups union base_join pushed join_rows join_group join_sum control_djoin_cross
  small_point small_expr groups_ten groups_unordered full_scan_group_hash_many
  control_counts_scan control_iavg_scan control_reuse_three control_textpred_computed
  control_utfcheck_shared control_keyagg_group control_textwin_pair control_ordinal_text
  control_gorder_cte
]
sources = {
  "chain" => "full_scan_relation_chain", "join" => "join_rows", "group" => "groups_ten",
  "avg" => "control_reuse_three", "window" => "audit_rank", "distinct" => "audit_dedup_count",
  "hash" => "base_join", "cte" => "control_gorder_cte", "sum" => "numeric"
}
baseline = "09a4a6700a791f22077b6c3715153bb15589340d"
readers = MODE.start_with?("review-limits-readers")
joins = MODE.start_with?("review-limits-joins")
pipelines = MODE.start_with?("review-limits-pipeline")
derived = MODE.start_with?("review-limits-derived")
if derived
  baseline = "c424eb1522bee63d06ea368dadb65a799c4f4e12"
  sources = sources.slice("cte", "sum").merge(
    "owned" => "full_scan_chainpipe_materialized", "text" => "full_scan_textpipe_materialized",
    "layers" => "derived_layers", "decimal" => "derived_decimal", "distinct" => "derived_distinct",
    "inline" => "full_scan_chainpipe_group"
  )
  names = sources.values + %w[limited_cost limited_memory]
elsif pipelines
  baseline = "74cf3bc1de822080253c5f9d088c2c7b4bdc3401"
  sources = sources.slice("chain", "sum").merge(
    "group" => "full_scan_chainpipe_group", "float" => "full_scan_chainpipe_float",
    "owned" => "full_scan_chainpipe_materialized", "text" => "full_scan_textmm_chain",
    "keys" => "full_scan_textpipe_group", "tuple" => "full_scan_textpipe_tuple",
    "plain" => "full_scan_textpipe_plain", "decimal" => "control_carry_chain",
    "totals" => "control_totals_pipeline", "shared" => "control_pipeline_shared",
    "lazy" => "full_scan_pipe_derived"
  )
  names = sources.values + %w[limited_cost limited_memory]
elsif joins
  baseline = "c907136b42a4d92e87414bbdfa28dc57ddd8893a"
  sources = sources.slice("hash", "join", "sum").merge(
    "pushed" => "pushed", "one" => "cte_join", "two" => "cte_pair",
    "left" => "control_join_left", "decimal" => "control_djoin_cte",
    "total" => "join_sum", "group" => "join_group", "full" => "control_join_full",
    "residual" => "control_join_residual", "nulls" => "control_join_nulls", "text" => "control_join_cte_order"
  )
  names = sources.values + %w[limited_cost limited_memory]
elsif readers
  baseline = "04ce8743e06e03c2a777c41e8302ebf606ef1b2a"
  sources = sources.slice("distinct", "window", "sum").merge(
    "text" => "control_count_distinct_text", "order" => "control_distinct_order",
    "tuple" => "control_distinct_tuple", "partition" => "control_win_partition",
    "other" => "control_win_other", "top" => "audit_top", "mixed" => "control_mixed_offset",
    "total" => "typed_residual"
  )
  names = sources.values + %w[limited_cost limited_memory]
elsif MODE.start_with?("review-limits-cte")
  baseline = "af0f303ff40b3fee40850a58995634fe99adac2e"
  sources = sources.slice("cte", "sum", "group").merge(
    "having" => "control_ghaving_cte", "keys" => "control_gkeys_cte",
    "text" => "control_gtext_cte", "decimal" => "control_totals_cte",
    "filter" => "control_textscratch_cte"
  )
  names = sources.values + %w[limited_cost limited_memory]
end
groups = {}
edit("bench/corpus/benchmarks.toml") do |s|
  blocks = s.split(/(?=^\[\[bench\]\]$)/).to_h { |b| [b[/^name = "([^"]+)"/, 1], b] }
  if derived
    # Retain the original setup and expected row count in each variant.
    {
      "derived_layers" => ["control_ghaving_cte", "FROM (SELECT k,w+2 AS v FROM (SELECT k,v-2 AS w FROM c WHERE k<>0 OFFSET 13) a LIMIT 90000) b"],
      "derived_decimal" => ["control_totals_cte", "FROM (SELECT k,price*2 AS price FROM c LIMIT 90000 OFFSET 19) a"],
      "derived_distinct" => ["control_count_distinct_text", "FROM (SELECT tag FROM c WHERE v>0 OFFSET 17) a"]
    }.each do |name, (base, input)|
      block = blocks.fetch(base).sub(%(name = "#{base}"), %(name = "#{name}"))
      block.sub!(/FROM c\b/, input) or abort "missing CTE in #{base}"
      blocks[name] = block
      s << "\n" << block
    end
  end
  sources.each do |suffix, source|
    variants = groups[source] = [source]
    %w[cost mem both].each do |setting|
      if suffix == "sum" && setting != "both"
        variants << (setting == "cost" ? "limited_cost" : "limited_memory")
        next
      end
      name = "#{setting}_#{suffix}"
      names << name
      variants << name
      s << "\n" << blocks.fetch(source).sub(%(name = "#{source}"), %(name = "#{name}"))
    end
  end
  s
end
edit("bench/go/cmd/bench-jed/main.go") do |s|
  insert(s, /switch name \{\s*case "limited_cost"/, <<~GO)
    if len(name) >= 5 && name[:5] == "both_" {
      if err := e.sess.SetMaxCost(1000000000); err != nil { return err }
      return e.sess.SetMaxQueryMemoryBytes(1000000000)
    }
    if len(name) >= 5 && name[:5] == "cost_" { return e.sess.SetMaxCost(1000000000) }
    if len(name) >= 4 && name[:4] == "mem_" { return e.sess.SetMaxQueryMemoryBytes(1000000000) }
  GO
end
iterations(names, 2, 7)
iterations(%w[pk_point_tiny point_lookup_pk_miss], 500, 30_000)
iterations(%w[control_update], 100, 1600)
iterations(%w[small_point typed_operand expr_operand stage mixed_stage] +
  groups.values_at("numeric", "audit_rank", "audit_dedup_count").compact.flatten, 3, 25)
iterations(names, 5, 40) if readers
iterations(names, 3, 10) if joins || pipelines || derived
if MODE.end_with?("-trace")
  unpack(HEAD_REV, "impl/go")
  names = groups.values.flatten
  names += %w[stage mixed_stage join_sum small_point small_expr control_distinct_computed] if MODE == "review-limits-trace"
  iterations(names, 2, 1)
  build("plain")
  expected = bench("plain", "plain", names)
  require_relative "audit_probes"
  probes(
    "typed_relation" => {"typedBlock) row" => "block_rows", "typedReader) reduceBatch" => ["batch_rows", "n"]},
    "typed_expr" => {"batchColumn) value" => "to_value"},
    "typed_group_result" => {"groupFold) writeDense" => "typed_groups"},
    "typed_join" => {"typedMatches) emit" => ["matches", "len(hits)"]},
    "typed_window" => {"typedReader) rowNumber" => "typed_windows"},
    "typed_distinct" => {"typedReader) deduplicate" => "typed_dedup"},
    "aggregate" => {"acc) fold" => "row_folds"},
    "pipeline_aggregate" => {"foldPipelineRow" => "pipeline_rows"},
    "blocking_spill" => {"rowSpool) push" => "spool_rows"},
    "spillhost" => {"osSpillHost) create" => "spill_files"},
    "cost" => {"costMeter) Charge" => "charges"}
  )
  if derived
    probes("pipeline_group" => {"pipelineGroups) accumulate" => ["group_rows", "kept"]},
           "typed_relation" => {"typedReader) appendSelection" => "output_batches"},
           "typed_distinct" => {"typedReader) foldDistinct" => "distinct_folds"})
  end
  if pipelines
    probes("pipeline_group" => {"pipelineGroups) accumulate" => ["group_rows", "kept"]},
           "pipeline" => {"inlinePipeline) nextInput" => "pulls"})
    edit("impl/go/pipeline_aggregate.go") do |s|
      insert(s, /tools\.pipelineBatches\+\+/, 'AuditCounts["pipeline_batches"]++')
    end
  end
  if joins
    probes("cost" => {"costMeter) guardLimits" => "limit_guards", "costMeter) headroom" => "headroom"},
           "typed_join_order" => {"rowSpool) orderedPairs" => "ordered_pairs"})
    edit("impl/go/typed_join.go") do |s|
      insert(s, /db\.laneTools\(\)\.typed\.joined\+\+/, 'AuditCounts["joined"]++')
    end
  end
  edit("bench/go/cmd/bench-jed/main.go") do |s|
    s + "\nfunc (e *engine) AuditCost() int64 { return e.sess.LifetimeCost() }\n"
  end
  edit("bench/go/internal/bench/runner.go") do |s|
    insert(s, /measure := os.Getenv/, "meter := eng.(interface{ AuditCost() int64 }); startCost := meter.AuditCost()")
    insert(s, /\/\/ Write kinds: the checksum/, 'jed.AuditCounts["cost"] = int(meter.AuditCost()-startCost)')
  end
  trace(names, expected, per_query: true)
  counts = names.to_h { |name| [name, JSON.parse(File.read(File.join(OUT, "#{name}.json")))] }
  groups.each_value do |variants|
    abort "cost mismatch for #{variants}" unless variants.map { |n| counts[n].fetch("cost") }.uniq.one?
  end
  if derived
    sources.except("cte", "sum", "inline").each do |suffix, source|
      groups.fetch(source).each do |name|
        row = counts.fetch(name)
        abort "row expansion for #{name}" unless row.fetch("block_rows", 0).zero?
        abort "no typed output for #{name}" unless row.fetch("output_batches", 0).positive?
        counter = suffix == "distinct" ? "distinct_folds" : "group_rows"
        abort "consumer declined for #{name}" unless row.fetch(counter, 0).positive?
      end
    end
  end
  if pipelines
    sources.except("sum", "lazy").each_value do |source|
      groups.fetch(source).each do |name|
        row = counts.fetch(name)
        abort "pipeline declined for #{name}" unless row.fetch("pipeline_batches", 0).positive?
        abort "ordered pulls for #{name}" unless row.fetch("pulls", 0).zero?
      end
    end
  end
  if joins
    sources.except("sum").each do |suffix, source|
      groups.fetch(source).each do |name|
        row = counts.fetch(name)
        abort "resident join declined for #{name}" unless row["joined"] == 1
        if %w[join full residual nulls text].include?(suffix)
          abort "ordered positions declined for #{name}" unless row["ordered_pairs"] == 1
        end
      end
    end
  end
  if readers
    # A high finite budget must exercise the same typed readers. Check
    # this independently of timings so a representation change is visible.
    sources.each do |suffix, source|
      expected = {"block_rows" => 0}
      expected["typed_dedup"] = 1 if %w[distinct text order tuple].include?(suffix)
      expected["typed_windows"] = 1 if %w[window partition other].include?(suffix)
      groups.fetch(source).each do |name|
        expected.each do |counter, value|
          actual = counts.fetch(name).fetch(counter, 0)
          abort "#{name}: #{counter} was #{actual}, expected #{value}" unless actual == value
        end
      end
    end
  end
  keys = counts.values.flat_map(&:keys).uniq.sort
  File.open(File.join(OUT, "trace.tsv"), "w") do |f|
    f.puts (["case"] + keys).join("\t")
    counts.each { |name, row| f.puts ([name] + keys.map { |k| row.fetch(k, 0) }).join("\t") }
  end
  return
end
if MODE == "review-limits-profile"
  unpack(HEAD_REV, "impl/go")
  require_relative "audit_pprof"
  edit("bench/go/internal/bench/runner.go") do |s|
    s.sub!("runtime.MemProfileRate = 1", "runtime.MemProfileRate = 8192") or abort "sample rate"
    s.sub!('if strings.Contains(filter, ",")', 'if filter != ""') or abort "filter"
    s
  end
  build("profile")
  {"both_cte" => 45, "mem_cte" => 600, "both_join" => 120, "mem_join" => 500,
   "cost_chain" => 300, "mem_avg" => 175, "control_reuse_three" => 440,
   "mixed_stage" => 3000, "control_distinct_computed" => 550, "full_scan_textmm_chain" => 300,
   "join_sum" => 580, "small_expr" => 900}.each do |name, count|
    iterations([name], 3, count)
    profile("profile", name, "cpu")
    iterations([name], 3, 12)
    profile("profile", name, "mem")
  end
  return
end
if MODE == "review-limits-cte-check"
  groups = groups.slice("groups_ten")
  names = groups.values.flatten
  iterations(names, 12, 160)
elsif MODE == "review-limits-check"
  names = %w[full_scan_relation_correlated key_groups union full_scan_operand_product
             control_textwin_pair control_utfcheck_shared groups_ten control_djoin_cross
             pk_point_tiny point_lookup_pk_miss control_update]
  iterations(names, 8, 80)
  iterations(%w[pk_point_tiny point_lookup_pk_miss], 1000, 100_000)
  iterations(%w[control_update], 100, 3000)
  iterations(%w[union full_scan_operand_product], 24, 600)
  groups.clear
end

unpack(baseline, "impl/go")
build("before")
File.rename(File.join(WORK, "impl/go"), File.join(WORK, "baseline-go"))
unpack(HEAD_REV, "impl/go")
build("after")

expected = nil
6.times do |i|
  labels = i.even? ? %w[before after] : %w[after before]
  labels.each do |label|
    results = bench(label, "#{label}-#{i}", names)
    expected ||= results
    abort "results changed" unless results == expected
    groups.each_value do |variants|
      abort "limit mismatch for #{variants}" unless results.values_at(*variants).uniq.one?
    end
  end
  Tasks.sh("mise", "run", "bench:diff", File.join(OUT, "after-#{i}"), File.join(OUT, "before-#{i}"))
end
