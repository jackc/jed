# frozen_string_literal: true

# Same archived runner, database setup, statement and drain on both sides.
# The only setting varied is the session's live query-memory account.
require_relative "audit_trace"
unpack(HEAD_REV, "impl/go")
edit("bench/go/internal/bench/runner.go") do |s|
  s.sub!("AuditLimits(b.Name)", 'AuditLimits(os.Getenv("JED_AUDIT_LIMIT"))') or abort "limit hook"
  s.sub!('if strings.Contains(filter, ",")', 'if filter != ""') or abort "exact filter"
  s
end
names = %w[full_scan_relation_chain full_scan_typed_sort full_scan_group_dense_64
           control_gorder_top control_gorder_unordered control_ghaving_rank control_gorder_inline
           control_gorder_cte control_bounds_pair control_textwin_pair control_totals_scan
           control_totals_pair control_reuse_three control_reuse_expr control_reuse_mixed
           numeric control_owned_sort control_pipeline_owned control_win_top control_win_same
           control_distinct_order control_count_distinct_cte control_distinct_base
           base_join pushed join_rows cte_join control_join_cte_order]
settings = {"default" => "", "finite" => "limited_memory"}

if MODE.end_with?("-trace")
  names << "control_totals_pipeline" if MODE == "memory-decimal-trace"
  # One measured query after warmup. Keep counters out of timing and pprof builds.
  iterations(names, 2, 1)
  require_relative "audit_probes"
  probes(
    "aggregate" => {"newAcc" => "accumulators", "acc) fold" => "row_folds"},
    "batch" => {"aggregateReuse) finalizeRow" => "row_groups"},
    "pmap" => {"pnode) foldDecimalAt" => "decimal_visits"},
    "leaf_group_dense" => {"denseGroups) accumulate" => ["dense_rows", "selectedCount(&d.selected)"]},
    "typed_decimal" => {"decimalSum) addSlot" => "slot_adds"},
    "typed_group_result" => {"groupFold) writeDense" => "typed_groups"},
    "typed_relation" => {"typedBlock) row" => "block_rows", "typedReader) reduceBatch" => ["batch_rows", "n"]},
    "typed_join" => {"typedMatches) emit" => ["matches", "len(hits)"]},
    "typed_order" => {"typedRelation) orderPositions" => "typed_orders"},
    "typed_window" => {"typedReader) rowNumber" => "typed_windows"},
    "typed_distinct" => {"typedReader) deduplicate" => "typed_dedup"},
    "blocking_spill" => {"rowSpool) push" => "spool_rows"},
    "spillhost" => {"osSpillHost) create" => "spill_files"}
  )
  edit("impl/go/cost.go") do |s|
    insert(s, /^\s*if bytes > a.limit-\*a.used \{/, "\nAuditCounts[\"admissions\"]++\n")
    insert(s, /^\s*\*a.used -= bytes$/, "\nAuditCounts[\"releases\"]++\n")
    s.sub!("if bytes > a.limit-*a.used {", 'if bytes > a.limit-*a.used { AuditCounts["rejected"]++')
    s + <<~GO

      var AuditCounts = map[string]int{}
      func (s *Session) AuditStart() {
        clear(AuditCounts)
        resetQueryMemoryPeak()
        AuditCounts["cost"] = -int(s.LifetimeCost())
      }
      func (s *Session) AuditEnd() map[string]int {
        AuditCounts["cost"] += int(s.LifetimeCost())
        AuditCounts["peak"] = int(queryMemoryPeakForTooling())
        if queryMemoryUnderflowsForTooling() != 0 { panic("query memory underflow") }
        return AuditCounts
      }
    GO
  end
  edit("bench/go/cmd/bench-jed/main.go") do |s|
    s + <<~GO
      func (e *engine) AuditBudget(bytes int64) error { return e.sess.SetMaxQueryMemoryBytes(bytes) }
      func (e *engine) AuditStart() { e.sess.AuditStart() }
      func (e *engine) AuditEnd() map[string]int { return e.sess.AuditEnd() }
    GO
  end
  edit("bench/go/internal/bench/runner.go") do |s|
    insert(s, /"runtime"/, '"encoding/json"')
    insert(s, /measure := os.Getenv/, 'eng.(interface{AuditStart()}).AuditStart()')
    insert(s, /\/\/ Write kinds: the checksum/, <<~GO)
      audit := eng.(interface{
        AuditStart()
        AuditEnd() map[string]int
        AuditBudget(int64) error
      })
      save := func(label string, v map[string]int) {
        data, err := json.Marshal(v)
        if err != nil { panic(err) }
        if err := os.WriteFile(os.Getenv("TRACE_DIR")+"/"+b.Name+label+".json", data, 0600); err != nil { panic(err) }
      }
      counts := audit.AuditEnd()
      save("", counts)
      // All these statements are parameterless and read-only. A rejected
      // reservation can select a spill implementation instead of failing.
      if os.Getenv("JED_AUDIT_LIMIT") == "limited_memory" {
        peak, cost := counts["peak"], counts["cost"]
        if peak < 2 || counts["spill_files"] != 0 || counts["rejected"] != 0 { panic(b.Name) }
        for i, label := range []string{"-peak", "-below"} {
          if err := audit.AuditBudget(int64(peak-i)); err != nil { return res, err }
          audit.AuditStart()
          check := NewChecksum()
          n, err := stmt.Query(nil, check)
          v := audit.AuditEnd()
          if err != nil {
            var sqlErr interface{ Code() string }
            if i == 0 || !errors.As(err, &sqlErr) || sqlErr.Code() != "54P05" { return res, err }
            v["failed"] = 1
          } else if n != int(res.RowsTotal) || check.Hex() != sum.Hex() || v["cost"] != cost {
            return res, fmt.Errorf("boundary mismatch: %s %s", b.Name, label)
          }
          if v["peak"] > peak-i || i == 0 && (v["peak"] != peak || v["spill_files"] != 0 || v["rejected"] != 0) {
            return res, fmt.Errorf("unexpected memory peak: %s %s", b.Name, label)
          }
          save(label, v)
        }
      }
    GO
  end
  build("trace")
  expected = nil
  costs = {}
  rows = []
  settings.each do |label, setting|
    actual = bench("trace", label, names, "JED_AUDIT_LIMIT" => setting, "TRACE_DIR" => File.join(OUT, label))
    expected ||= actual
    abort "trace mismatch" unless actual == expected
    names.each do |name|
      counts = JSON.parse(File.read(File.join(OUT, label, "#{name}.json")))
      costs[name] ||= counts.fetch("cost")
      abort "cost mismatch: #{name}" unless costs[name] == counts.fetch("cost")
      rows << counts.merge("bench" => name, "setting" => label)
    end
  end
  names.each do |name|
    %w[peak below].each do |label|
      counts = JSON.parse(File.read(File.join(OUT, "finite", "#{name}-#{label}.json")))
      rows << counts.merge("bench" => name, "setting" => label)
    end
  end
  fields = %w[bench setting cost peak admissions releases rejected spill_files failed]
  fields += (rows.flat_map(&:keys).uniq - fields).sort
  File.open(File.join(OUT, "trace.tsv"), "w") do |f|
    f.puts fields.join("\t")
    rows.each { |row| f.puts fields.map { |k| row.fetch(k, 0) }.join("\t") }
  end
  return
end

if MODE == "memory-profile"
  # Separate CPU and allocation samples. The runner subtracts the warm heap.
  require_relative "audit_pprof"
  edit("bench/go/internal/bench/runner.go") do |s|
    s.sub!("runtime.MemProfileRate = 1", "runtime.MemProfileRate = 8192") or abort "sample rate"
    s
  end
  build("profile")
  ENV["JED_AUDIT_LIMIT"] = "limited_memory"
  {"control_gorder_top" => 250, "control_reuse_three" => 60, "control_reuse_mixed" => 25,
   "control_gorder_cte" => 30, "join_rows" => 95, "numeric" => 1400}.each do |name, n|
    iterations([name], 3, n)
    profile("profile", name, "cpu")
    iterations([name], 3, 8)
    profile("profile", name, "mem")
  end
  return
end

# Measure the paths independently by declining optimizations in an
# unlimited session. The finite case always uses the ordinary gates.
if MODE == "memory-focus"
  names = %w[control_gorder_top control_reuse_three control_reuse_mixed control_totals_scan]
  settings = {"default" => "", "rows" => "1", "separate" => "2", "records" => "3", "finite" => "limited_memory"}
  edit("bench/go/cmd/bench-jed/main.go") do |s|
    insert(s, /switch name \{\n  case "limited_cost"/, "jed.AuditStage, _ = strconv.Atoi(name)")
  end
  edit("impl/go/typed_group_result.go") do |s|
    insert(s, /^func typedGroupOutput\(/, "var AuditStage int\n")
    s.sub!("m.queryMemoryActive() ||", "AuditStage >= 1 || m.queryMemoryActive() ||") or abort "group gate"
    s
  end
  edit("impl/go/aggregate_reuse.go") do |s|
    s.sub!("if len(specs) < 2", "if AuditStage >= 2 || len(specs) < 2") or abort "reuse gate"
    s
  end
  edit("impl/go/batch.go") do |s|
    s.sub!("bounded && charge.active()", "bounded && (AuditStage >= 3 || charge.active())") or abort "prefix gate"
    s
  end
  iterations(names, 3, 12)
else
  iterations(names, 3, 8)
end

build("plain")
expected = nil
labels = settings.keys
# Alternate pairs in the survey. In the five-way control, rotate
# through every starting position so each setting runs first once.
rounds = labels.size == 2 ? 6 : labels.size
File.open(File.join(OUT, "runs.tsv"), "w") do |f|
  fields = %w[bench warmup iterations ns_per_op bytes_per_op allocs_per_op rows_total checksum fingerprint]
  f.puts (["round", "position", "setting"] + fields).join("\t")
  rounds.times do |i|
    order = labels.rotate(i)
    order.each_with_index do |label, j|
      run = "#{label}-#{i}"
      result = bench("plain", run, names, "JED_AUDIT_LIMIT" => settings.fetch(label))
      expected ||= result
      abort "result mismatch: #{run}" unless result == expected
      File.foreach(File.join(OUT, run, "go.jsonl")) do |line|
        row = JSON.parse(line)
        f.puts ([i + 1, j + 1, label] + fields.map { |k| row.fetch(k) }).join("\t")
      end
    end
    Tasks.sh("mise", "run", "bench:diff", File.join(OUT, "finite-#{i}"), File.join(OUT, "default-#{i}"))
  end
end
