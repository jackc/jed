# frozen_string_literal: true

# Instrument disposable copies only. Each worker runs each statement exactly once.
# Reset at the execution boundary so open, prepare and fixture setup do not count.
module TypedTrace
  HEADER = %w[packed_rows spool_pushes scratch_files pipeline_batches pipeline_batch_rows owned_rows reader_rows group_rows decimal_ops total_adds key_slots integer_reads integer_value_reads terminal_inputs session_delta].freeze

  def self.check_pipelines(traces, checks)
    traces.each do |lang, results|
      files = ->(name) { Integer(results.fetch(name).fetch("scratch_files")) }
      abort "spill controls failed for #{lang}" unless files["spill"].positive? && files["resident"].zero?
      unless lang == "go"
        # The row cursor used to expand exactly these prefixes. Do not
        # read another position after filling the final window.
        { "tiny_limit" => 3, "full_scan_pipe_derived" => 305, "window_offset" => 17_536,
          "window_reverse" => 17_847, "window_chain" => 17_870,
          "window_text" => 28_347, "window_text_filter" => 20_250, "window_text_chain" => 20_805,
          "window_decimal" => 12_149, "window_decimal_chain" => 15_299,
          "window_decimal_wide" => 8_100, "window_decimal_filter" => 18_575,
          "window_decimal_product" => 10_549, "window_decimal_alias" => 10_848,
          "window_decimal_columns" => 6_475 }.each do |name, n|
          counts = results.fetch(name)
          abort "#{lang} #{name}: unexpected terminal pull #{counts}" unless
            Integer(counts.fetch("terminal_inputs")) == n && Integer(counts.fetch("packed_rows")).zero? &&
            Integer(counts.fetch("spool_pushes")).zero? && files[name].zero?
        end
        # The reverse chain shares 14,999 products, adds at 9,500
        # middle positions and subtracts only for the 100 outputs.
        { "window_decimal" => 12_149 + 100, "window_decimal_chain" => 14_999 + 9_500 + 100,
          "window_decimal_wide" => 2 * 100, "window_decimal_filter" => 0,
          "window_decimal_product" => 10_549, "window_decimal_alias" => 10_848 - 300,
          "window_decimal_columns" => 2 * 6_475 }.each do |name, ops|
          abort "#{lang} #{name}: unexpected decimal projections" unless
            Integer(results.fetch(name).fetch("decimal_ops")) == ops
        end
        # The product is needed for every input, including rejected
        # positions. Only survivors should reach the SUM transition.
        { "decimal_filter_group" => [100_000, 75_799], "decimal_alias_group" => [50_000, 37_900] }.each do |name, (scanned, kept)|
          counts = results.fetch(name)
          abort "#{lang} #{name}: unexpected decimal filter #{counts}" unless
            Integer(counts.fetch("pipeline_batch_rows")) == scanned && Integer(counts.fetch("decimal_ops")) == scanned &&
            Integer(counts.fetch("total_adds")) == kept && Integer(counts.fetch("group_rows")) == 10 &&
            Integer(counts.fetch("packed_rows")).zero? && Integer(counts.fetch("spool_pushes")).zero? && files[name].zero?
        end
        # One update per non-NULL price. The nested operands use two
        # binary operations per row, including NULL propagation.
        { "control_totals_pair" => 0, "control_totals_pipeline" => 100_000,
          "control_totals_expr" => 100_000, "decimal_sum_only" => 100_000,
          "decimal_few" => 100_000, "decimal_repeated" => 200_000,
          "decimal_aliases" => 200_000 }.each do |name, ops|
          counts = results.fetch(name)
          abort "#{lang} #{name}: unexpected decimal work #{counts}" unless
            Integer(counts.fetch("decimal_ops")) == ops && Integer(counts.fetch("total_adds")) == 94_737
        end
        pair = results.fetch("groups_totals")
        abort "#{lang}: unexpected double fold #{pair}" unless
          Integer(pair.fetch("decimal_ops")) == 100_000 && Integer(pair.fetch("total_adds")) == 189_474
        wide = results.fetch("decimal_wide_slots")
        abort "#{lang}: unexpected wide fold #{wide}" unless
          Integer(wide.fetch("decimal_ops")).zero? && Integer(wide.fetch("total_adds")) == 9_474
        # Count arithmetic once across MIN/MAX and other consumers.
        # The alias query adds only after filtering the 50,000 products.
        { "whole" => [100_000, 0], "product" => [100_000, 47_360],
          "wide" => [10_000, 0], "rank" => [100_000, 100_000],
          "mixed" => [100_000, 100_000], "alias" => [50_000, 50_000 + 47_364] }.each do |suffix, (scanned, ops)|
          name = "decimal_extrema_#{suffix}"
          counts = results.fetch(name)
          abort "#{lang} #{name}: unexpected extrema #{counts}" unless
            Integer(counts.fetch("pipeline_batch_rows")) == scanned && Integer(counts.fetch("decimal_ops")) == ops &&
            Integer(counts.fetch("total_adds")) == (suffix == "mixed" ? 94_737 : 0) &&
            Integer(counts.fetch("group_rows")) == checks.fetch(name).fetch(:rows) &&
            Integer(counts.fetch("packed_rows")).zero? && Integer(counts.fetch("spool_pushes")).zero? && files[name].zero?
        end
        # One product feeds both a group key and SUM. The final
        # projection above an alias adds one operation per input.
        { "price" => [100_000, 0, 100_000], "wide" => [10_000, 0, 0],
          "product" => [100_000, 100_000, 94_737], "alias" => [50_000, 50_000, 0],
          "shift" => [50_000, 100_000, 0] }.each do |suffix, (scanned, ops, adds)|
          name = "decimal_key_#{suffix}"
          counts = results.fetch(name)
          abort "#{lang} #{name}: unexpected decimal grouping #{counts}" unless
            Integer(counts.fetch("pipeline_batch_rows")) == scanned && Integer(counts.fetch("decimal_ops")) == ops &&
            Integer(counts.fetch("total_adds")) == adds &&
            Integer(counts.fetch("group_rows")) == checks.fetch(name).fetch(:rows) &&
            Integer(counts.fetch("packed_rows")).zero? && Integer(counts.fetch("spool_pushes")).zero? && files[name].zero?
        end
        # The owned reader must consume its blocks directly. The product
        # key and SUM share one operation, including NULL propagation.
        { "integer" => [100_000, 0], "mixed" => [100_000, 0],
          "wide" => [10_000, 0], "product" => [100_000, 100_000],
          "inline" => [50_000, 100_000], "text" => [100_000, 0],
          "owned" => [0, 0] }.each do |suffix, (scanned, ops)|
          name = "tuple_#{suffix}"
          counts = results.fetch(name)
          owned = suffix == "owned" ? 100_000 : 0
          abort "#{lang} #{name}: unexpected tuple grouping #{counts}" unless
            Integer(counts.fetch("pipeline_batch_rows")) == scanned && Integer(counts.fetch("decimal_ops")) == ops &&
            Integer(counts.fetch("total_adds")) == (suffix == "product" ? 94_737 : 0) &&
            Integer(counts.fetch("owned_rows")) == owned && Integer(counts.fetch("reader_rows")) == owned &&
            Integer(counts.fetch("group_rows")) == checks.fetch(name).fetch(:rows) &&
            Integer(counts.fetch("packed_rows")).zero? && Integer(counts.fetch("spool_pushes")).zero? && files[name].zero?
        end
      end
      { "resident" => 10_000, "base_filtered" => 80_000, "control_ghaving_rank" => 100_000,
        "control_totals_pair" => 100_000, "control_totals_expr" => 100_000,
        "decimal_repeated" => 100_000, "decimal_aliases" => 100_000,
        "decimal_few" => 100_000, "decimal_sum_only" => 100_000, "decimal_wide_slots" => 10_000,
        "groups_few" => 100_000, "groups_integer" => 100_000,
        "groups_text" => 100_000, "groups_totals" => 100_000,
        "base_text_rank" => 100_000 }.each do |name, scanned|
        counts = results.fetch(name)
        # Small Go group windows still spool three rows per group.
        pushes = lang == "go" ? { "groups_few" => 48, "decimal_few" => 48, "decimal_wide_slots" => 111 }.fetch(name, 0) : 0
        abort "#{lang} #{name}: expected resident group columns, got #{counts}" unless
          Integer(counts.fetch("packed_rows")).zero? && Integer(counts.fetch("spool_pushes")) == pushes &&
          files[name].zero? &&
          (lang == "go" || (Integer(counts.fetch("group_rows")) == checks.fetch(name).fetch(:rows) &&
                            Integer(counts.fetch("pipeline_batch_rows")) == scanned))
      end
      if lang == "ts"
        # Count elided keys and all integer reads, including NULLs. In
        # reuse_guard only rows passing p > 0 need q and eventually id.
        { "base_filtered" => [80_000, 197_888], "resident" => [10_000, 20_000],
          "reuse_key" => [100_000, 100_000], "reuse_column" => [0, 100_000],
          "reuse_guard" => [47_360, 194_720], "reuse_inline" => [0, 100_000],
          "reuse_owned" => [0, 100_000], "derived" => [0, 147_360],
          "empty" => [0, 147_360], "inline" => [0, 147_360],
          "owned" => [0, 147_360] }.each do |name, (keys, reads)|
          counts = results.fetch(name)
          abort "#{name}: unexpected source reads #{counts}" unless
            Integer(counts.fetch("key_slots")) == keys && Integer(counts.fetch("integer_reads")) == reads &&
            Integer(counts.fetch("integer_value_reads")).zero? && Integer(counts.fetch("packed_rows")).zero?
        end
        %w[key_group column_group key_project column_project groups_few groups_integer].each do |name|
          counts = results.fetch(name)
          keys = name.start_with?("column_") ? 0 : 100_000
          abort "#{name}: unexpected integer reads #{counts}" unless
            Integer(counts.fetch("key_slots")) == keys && Integer(counts.fetch("integer_value_reads")).zero? &&
            Integer(counts.fetch("pipeline_batch_rows")) == 100_000 && Integer(counts.fetch("packed_rows")).zero? &&
            Integer(counts.fetch("spool_pushes")).zero? && files[name].zero?
        end
      end
      %w[derived inline empty].each do |name|
        counts = results.fetch(name)
        next if Integer(counts.fetch("packed_rows")).zero? &&
                Integer(counts.fetch("pipeline_batches")).positive? &&
                Integer(counts.fetch("pipeline_batch_rows")) == 100_000

        abort "#{lang} #{name}: expected the full fixture through typed batches, got #{counts}"
      end
      { "owned" => [47_360, 1], "full_scan_relation_shared" => [100_000, 2] }.each do |name, (n, readers)|
        counts = results.fetch(name)
        abort "#{lang} #{name}: expanded input" unless Integer(counts.fetch("packed_rows")).zero? &&
          Integer(counts.fetch("spool_pushes")) <= readers * 2
        next if lang == "go"
        abort "#{lang} #{name}: expected one producer and #{readers} full scans" unless
          Integer(counts.fetch("owned_rows")) == n && Integer(counts.fetch("reader_rows")) == n * readers
      end
      { "full_scan_relation_chain" => [100_000, 0], "full_scan_chainpipe_group" => [83_986, 192],
        "full_scan_chainpipe_materialized" => [38_000, 192], "full_scan_textmm_chain" => [91_776, 96],
        "control_totals_pipeline" => [100_000, 0], "control_ghaving_cte" => [100_000, 0],
        "decimal_rank" => [100_000, 0], "text_rank" => [100_000, 0] }.each do |name, (n, go_pushes)|
        counts = results.fetch(name)
        pushes = lang == "go" ? go_pushes : 0
        if lang != "go" && name != "full_scan_relation_chain"
          abort "#{lang} #{name}: boxed groups outside output window" unless
            Integer(counts.fetch("group_rows")) == checks.fetch(name).fetch(:rows)
        end
        abort "#{lang} #{name}: unexpected conversion #{counts}" unless
          Integer(counts.fetch("packed_rows")).zero? && Integer(counts.fetch("spool_pushes")) == pushes
        if %w[full_scan_chainpipe_materialized control_ghaving_cte].include?(name)
          next if lang == "go"
          abort "#{lang} #{name}: expected one producer and reader" unless
            Integer(counts.fetch("owned_rows")) == n && Integer(counts.fetch("reader_rows")) == n
        else
          abort "#{lang} #{name}: expected #{n} typed inputs" unless
            Integer(counts.fetch("pipeline_batch_rows")) == n
        end
      end
    end
  end

  # Verify both production and consumption. A zero spool count alone
  # cannot distinguish a typed reader from an eager row reconstruction.
  def self.check_resident(traces)
    owned = { "owned_integer" => 47_360, "owned_decimal" => 100_000,
              "owned_text" => 100_000, "union_top" => 20_000 }
    lists = %w[membership_in membership_any one_in many_in one_any many_any]
    (lists + %w[owned_window owned_join derived_mixed partitioned owned_distinct owned_count]).each do |name|
      owned[name] = 10_000
    end
    traces.each do |lang, results|
      next if lang == "go"
      results.each do |name, counts|
        no_spool = lists.include?(name) || name == "owned_integer" || Integer(counts.fetch("spool_pushes")).zero?
        abort "#{lang} #{name}: unexpected row expansion #{counts}" unless no_spool &&
          Integer(counts.fetch("packed_rows")).zero? && Integer(counts.fetch("scratch_files")).zero?
        next unless (rows = owned[name])
        abort "#{lang} #{name}: expected #{rows} values through owned blocks, got #{counts}" unless
          Integer(counts.fetch("owned_rows")) == rows && Integer(counts.fetch("reader_rows")) == rows
      end
    end
  end

  def self.report(out, traces, checks, timing_dir)
    checks.each do |name, stats|
      deltas = traces.values.map { |t| Integer(t.fetch(name).fetch("session_delta")) }.uniq
      abort "session cost mismatch for #{name}: #{deltas}" unless deltas.one?
      abort "#{name}: session delta #{deltas.first}, cursor cost #{stats[:cost]}" if deltas.first != stats[:cost]
    end
    if timing_dir
      expected = traces.flat_map { |lang, results| results.keys.map { |name| [lang, name] } }
      File.foreach(File.join(timing_dir, "summary.jsonl")) do |line|
        row = JSON.parse(line)
        name = row.fetch("bench")
        abort "unexpected timing record" unless expected.delete([row.fetch("lang"), name])
        checks.fetch(name).each do |key, value|
          abort "#{name}: #{key} differs from timing run" unless row.fetch(key.to_s) == value
        end
      end
      abort "missing timing records: #{expected}" unless expected.empty?
    end
    FileUtils.mkdir_p(out)
    fields = %i[rows cost peak checksum]
    File.open("#{out}/trace.tsv", "w") do |f|
      f.puts ["bench", "lang", *HEADER, *fields].join("\t")
      traces.each do |lang, results|
        results.each do |name, counts|
          f.puts [name, lang, *counts.fetch_values(*HEADER), *checks.fetch(name).fetch_values(*fields)].join("\t")
        end
      end
    end
  end

  def self.insert(file, pattern, code, count: 1)
    source = File.read(file)
    abort "stale probe #{file}: #{pattern}" unless source.scan(pattern).length == count
    File.write(file, source.gsub(pattern) { |hit| "#{hit}\n#{code}\n" })
  end

  def self.copy(root)
    files = IO.popen(%w[git ls-files -z impl/rust impl/go impl/ts/src impl/ts/package.json bench/go/go.mod bench/go/go.sum], &:read)
    abort "cannot list sources" unless $?.success?
    (files.split("\0") + Dir["bench/typed-execution/worker.*"]).each do |file|
      dest = File.join(root, file)
      FileUtils.mkdir_p(File.dirname(dest))
      FileUtils.cp(file, dest)
    end
    FileUtils.ln_s(File.expand_path("impl/ts/node_modules"), "#{root}/impl/ts/node_modules")
    Dir.chdir(root) do
      rust
      typescript
      go
    end
  end

  def self.rust
    File.open("impl/rust/src/lib.rs", "a") do |f|
      f.puts "\npub static AUDIT: [std::sync::atomic::AtomicU64; 11] = [const { std::sync::atomic::AtomicU64::new(0) }; 11];"
    end
    increment = ->(i) { "crate::AUDIT[#{i}].fetch_add(1, std::sync::atomic::Ordering::Relaxed);" }
    insert("impl/rust/src/format.rs", /pub\(crate\) fn row(?:_masked|_into)?\(&self, i: usize,?.*\{$/, increment[0], count: 3)
    insert("impl/rust/src/spill_buffer.rs", /fn push\(&mut self, row: Row\) -> Result<\(\)> \{/, increment[1])
    insert("impl/rust/src/spillhost.rs", /fn create\(&self, kind: SpillKind\).* \{/, increment[2])
    insert("impl/rust/src/executor/pipeline.rs", /meter\.charge\(total\);/,
           "#{increment[3]} crate::AUDIT[4].fetch_add(scanned as u64, std::sync::atomic::Ordering::Relaxed);")
    insert("impl/rust/src/executor/pipeline/chain/output.rs", /fn take_row.*\{/, increment[7])
    fixed = "impl/rust/src/executor/pipeline/fixed.rs"
    insert(fixed, /Op::Binary\(.*\) => \{/, increment[8])
    insert(fixed, /pub fn add\(&mut self, x: i128, slot: Slot\).* \{/, increment[9])
    chain = "impl/rust/src/executor/pipeline/chain.rs"
    insert(chain, /meter\.charge\(pending\);(?=\n        Ok\(!fold.done\))/,
           "#{increment[3]} crate::AUDIT[4].fetch_add(scanned as u64, std::sync::atomic::Ordering::Relaxed);")
    insert(chain, /meter\.charge\(pending\);(?=\n                for stage in &mut self\.stages)/, increment[10])
    insert(chain, /meter\.charge\(scan\);/,
           "crate::AUDIT[6].fetch_add(data.len as u64, std::sync::atomic::Ordering::Relaxed);")
    insert("impl/rust/src/executor/pipeline/chain/mixed.rs", /data\.mixed = Some\(m\);/,
           "crate::AUDIT[5].fetch_add(data.len as u64, std::sync::atomic::Ordering::Relaxed);")
    owned = "impl/rust/src/executor/pipeline/owned.rs"
    insert(owned, /let mut list = Vec::with_capacity\(data\.len\);/,
           "crate::AUDIT[6].fetch_add(data.len as u64, std::sync::atomic::Ordering::Relaxed);")
    insert(owned, /meter\.release_query\(held .*;/,
           "crate::AUDIT[5].fetch_add(data.len as u64, std::sync::atomic::Ordering::Relaxed);")
    insert(owned, /meter\.release_query\(filtered\);/,
           "crate::AUDIT[6].fetch_add(self.len as u64, std::sync::atomic::Ordering::Relaxed);")
    insert("impl/rust/src/executor/pipeline/positions.rs", /let blocks = Positions::new.*;/,
           "crate::AUDIT[6].fetch_add(blocks.slots.len() as u64, std::sync::atomic::Ordering::Relaxed);", count: 2)
    insert("impl/rust/src/executor/pipeline/resident.rs", /data\.n = d\.len;/,
           "crate::AUDIT[6].fetch_add(d.len as u64, std::sync::atomic::Ordering::Relaxed);")
    worker = "bench/typed-execution/worker.rs"
    insert(worker, /tooling::reset_query_memory_peak\(\);/, "before = session.lifetime_cost(); for c in &jed::AUDIT { c.store(0, Ordering::Relaxed); }")
    insert(worker, /let mut stats = None;/, "let mut before = 0;")
    insert(worker, /let \(count, cost, peak\) = stats.unwrap\(\);/, 'for c in &jed::AUDIT[..10] { print!("{}\t", c.load(Ordering::Relaxed)); } print!("-\t-\t-\t{}\t{}\t", jed::AUDIT[10].load(Ordering::Relaxed), session.lifetime_cost() - before);')
  end

  def self.typescript
    insert("impl/ts/src/format.ts", /row\(i: number\): Row \{/, "globalThis.audit[0]++;")
    insert("impl/ts/src/format.ts", /paxFixedSpan\(payload, dirs, reg, i, sp, FIXED_SPAN_SCRATCH\);/, "globalThis.audit[10]++;")
    insert("impl/ts/src/format.ts", /return function readOffset\(i: number\) \{/, "globalThis.audit[11]++;")
    insert("impl/ts/src/integer_pipeline.ts", /const slot = colNumSlot.*;/, "globalThis.audit[11]++;")
    insert("impl/ts/src/integer_pipeline.ts", /const v = colAtNow.*;/, "globalThis.audit[12]++;")
    insert("impl/ts/src/blocking.ts", /push\(row: Row\): void \{(?=\n    if \(this.file !== null\))/, "globalThis.audit[1]++;")
    insert("impl/ts/src/spillfile.ts", /(?:createScratch\(\)|writeRun\(bytes: Uint8Array\)): .* \{/, "globalThis.audit[2]++;", count: 2)
    insert("impl/ts/src/integer_pipeline.ts", /meter\.charge\(total\);/,
           "globalThis.audit[3]++; globalThis.audit[4] += end - first;")
    insert("impl/ts/src/typed_chain.ts", /meter\.charge\(pending\);/,
           "if (data) globalThis.audit[6] += scanned; else { globalThis.audit[3]++; globalThis.audit[4] += scanned; }")
    insert("impl/ts/src/typed_chain.ts", /const reached = project\(leaf\.node, i\);/, "globalThis.audit[13]++;")
    insert("impl/ts/src/group_output.ts", /function groupRow.*\{/, "globalThis.audit[7]++;")
    decimal = "impl/ts/src/pipeline_decimal.ts"
    insert(decimal, /ops\.push\(\(\) => \{(?=\n    const x = a\.value)/, "globalThis.audit[8]++;")
    insert(decimal, /add\(i: number, x: bigint\) \{/, "globalThis.audit[9]++;")
    insert("impl/ts/src/typed_chain.ts", /if \(gather\) meter\.releaseQuery\(data\.length .*;/,
           "globalThis.audit[5] += data.length;")
    owned = "impl/ts/src/integer_cte.ts"
    insert(owned, /function\* integerListSteps.*\{/, "globalThis.audit[6] += data.length;")
    insert(owned, /meter\.releaseQuery\(held .*;/, "globalThis.audit[5] += data.length;")
    insert(owned, /meter\.releaseQuery\(filtered\);/, "globalThis.audit[6] += data.length;")
    insert("impl/ts/src/typed_positions.ts", /const n = arms\.reduce.*;/, "globalThis.audit[6] += n;")
    insert("impl/ts/src/resident.ts", /data\.n = d\.length;/, "globalThis.audit[6] += d.length;")
    worker = "bench/typed-execution/worker.ts"
    insert(worker, /const \[path, plan, costLimit, memoryLimit\].*;/, "globalThis.audit = Array(14).fill(0);")
    insert(worker, /let stats: string .*;/, "let before = 0n;")
    insert(worker, /queryMemoryPeak.value = 0;/, "globalThis.audit.fill(0); before = session.lifetimeCost();")
    insert(worker, /    console.log\(\[/, '...globalThis.audit, session.lifetimeCost() - before,')
  end

  def self.go
    File.open("impl/go/format.go", "a") { |f| f.puts "\nvar Audit [5]int" }
    insert("impl/go/format.go", /func \(p \*packedLeaf\) rowInto.*\{/, "Audit[0]++")
    insert("impl/go/blocking_spill.go", /func \(s \*rowSpool\) push\(row storedRow\) error \{/, "Audit[1]++")
    insert("impl/go/spillhost.go", /func \(h osSpillHost\) create.*\{/, "Audit[2]++")
    insert("impl/go/pipeline_aggregate.go", /tools.pipelineBatches\+\+/, "Audit[3]++; Audit[4] += n")
    worker = "bench/typed-execution/worker.go"
    insert(worker, /jed.ResetQueryMemoryPeak\(\)/, "clear(jed.Audit[:]); before := session.LifetimeCost()")
    insert(worker, /stats = current/, 'for _, n := range jed.Audit { fmt.Printf("%d\t", n) }; fmt.Printf("-\t-\t-\t-\t-\t-\t-\t-\t-\t%d\t", session.LifetimeCost() - before)')
  end
end
