# frozen_string_literal: true

# Reuse the audited session limits and cursor drain in both private builds.
require_relative "audit_trace"

edit("bench/go/internal/bench/runner.go") do |s|
  s.sub!("AuditLimits(b.Name)", 'AuditLimits(os.Getenv("JED_AUDIT_LIMIT"))') or abort "missing limit hook"
  s
end

if MODE == "groupcost-window"
  baseline = "03b183248b059e7f5e2c006de917d6789c74170f"
  cases = %w[control_win_same control_win_other control_win_partition control_win_owned
             control_win_top control_win_prefix control_win_spool control_distinct_order]
elsif MODE == "groupcost-distinct"
  baseline = "ae1f260f6254ddb98765814cff4152c3ece6cab5"
  cases = %w[control_count_distinct_cte control_count_distinct_base control_count_distinct_dense
             control_count_distinct_text control_distinct_count control_distinct_sort_count
             control_distinct_order control_distinct_dense control_distinct_base control_distinct_text
             control_distinct_tuple control_dkey_order control_dkey_count control_dkey_count_unique
             control_distinct_computed base_join]
elsif MODE.start_with?("groupcost-join")
  baseline = "9351214998e3219a8bf201688bc594c07161389e"
  cases = %w[base_join pushed cte_join cte_pair control_join_left control_djoin_cte
             join_rows control_join_full control_join_residual control_join_nulls
             control_join_cte_order control_gorder_cte]
elsif MODE == "groupcost-cte"
  baseline = "15d85e11ddeb31271c530642bb3822fd1ae366db"
  cases = %w[numeric wide_sum control_textscratch_cte control_gorder_cte control_ghaving_cte
             control_gkeys_cte control_ckeys_cte control_gtext_cte control_totals_cte
             control_bounds_cte control_gorder_top control_reuse_mixed]
elsif MODE.start_with?("groupcost-output")
  baseline = "dbf98a0cf2a472b7033007e9ca6810e7b8a9fdd7"
  cases = %w[control_gorder_top control_gorder_unordered control_gorder_inline control_ghaving_rank
             control_gtext_sum control_ghaving_scalar control_totals_pipeline control_reuse_three
             control_reuse_expr control_reuse_mixed control_textwin_pair control_totals_scan]
elsif MODE == "groupcost-memory"
  baseline = "eb1684d1cb3d81e7acdff295a7fa8ab96483249b"
  cases = %w[control_reuse_mixed control_reuse_three control_reuse_expr control_totals_pair
             control_totals_wide control_totals_expr control_totals_pipeline control_iavg_mixed
             control_gorder_top control_bounds_pair control_textwin_pair control_totals_scan]
elsif MODE.start_with?("groupcost-extrema")
  baseline = "fd79211ff36870e0613fecd878e21b1e171466fd"
  cases = %w[control_reuse_mixed control_bounds_pair control_bounds_wide control_bounds_expr
             control_bounds_scan control_textwin_pair control_textwin_long control_textwin_expr
             control_textwidth_wide control_textwidth_ties control_textwidth_group control_totals_pair]
elsif MODE.start_with?("groupcost-decimal")
  baseline = "66ca3bc786e8ae53fc0249bc48e694da4e1148e8"
  cases = %w[control_reuse_three control_reuse_expr control_totals_pair control_totals_wide
             control_totals_expr control_counts_pair control_counts_expr control_totals_scan
             control_counts_scan control_iavg_mixed control_reuse_mixed control_gorder_top]
else
  baseline = "31ca779f54cfb87e4960bac01b6e65da29c4ff93"
  cases = %w[control_gorder_top full_scan_group_hash_many control_gorder_unordered
             control_ghaving_rank control_ghaving_scalar control_gkeys_rank control_gtext_sum
             control_reuse_three control_mixed_order full_scan_typed_project]
end
settings = if %w[groupcost-memory groupcost-output groupcost-cte groupcost-join groupcost-distinct groupcost-window].include?(MODE)
  {"default" => "", "finite" => "limited_memory"}
else
  {"default" => "", "ceiling" => "limited_cost"}
end
if %w[groupcost-distinct groupcost-window].include?(MODE)
  iterations(cases, 8, 64)
elsif MODE == "groupcost-join-check"
  settings = {"default" => ""}
  cases = %w[join_rows control_join_cte_order base_join control_join_residual]
  iterations(cases, 12, 160)
elsif MODE == "groupcost-output-check"
  settings = {"default" => ""}
  cases = %w[control_ghaving_rank control_ghaving_scalar control_gorder_top]
  iterations(cases, 16, 256)
elsif MODE == "groupcost-extrema-check"
  cases = %w[control_totals_pair control_bounds_pair control_textwidth_ties]
  iterations(cases, 9, 96)
elsif MODE == "groupcost-decimal-check"
  settings.delete("ceiling")
  scans = %w[control_counts_scan control_totals_scan]
  groups = %w[control_iavg_mixed control_totals_pair control_reuse_three control_gorder_top]
  cases = scans + groups
  iterations(groups, 9, 96)
  iterations(scans, 24, 384)
else
  iterations(cases, 3, 12)
end
unpack(baseline, "impl/go")
build("before")
File.rename(File.join(WORK, "impl/go"), File.join(WORK, "baseline-go"))
unpack(HEAD_REV, "impl/go")
build("after")

expected = nil
6.times do |i|
  labels = i.even? ? %w[before after] : %w[after before]
  settings.each do |setting, limit|
    labels.each do |label|
      result = bench(label, "#{setting}-#{label}-#{i}", cases, "JED_AUDIT_LIMIT" => limit)
      expected ||= result
      abort "checksum or row count mismatch" unless result == expected
    end
    Tasks.sh("mise", "run", "bench:diff", File.join(OUT, "#{setting}-after-#{i}"),
      File.join(OUT, "#{setting}-before-#{i}"))
  end
end
