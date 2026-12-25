# frozen_string_literal: true

require "csv"
require_relative "bench_cost"

module BenchCost
  module_function

  # Average ranks for ties. No rounding until display.
  def ranks(xs)
    sorted = xs.each_index.sort_by { |i| xs[i] }
    out = Array.new(xs.length)
    i = 0
    while i < sorted.length
      j = i + 1
      j += 1 while j < sorted.length && xs[sorted[i]] == xs[sorted[j]]
      i.upto(j - 1) { |k| out[sorted[k]] = (i + j - 1) / 2.0 }
      i = j
    end
    out
  end

  def centered(xs)
    mean = xs.sum.fdiv(xs.size)
    xs.map { |x| x - mean }
  end

  def pearson(x, y)
    return nil if x.size < 2 || x.min == x.max || y.min == y.max

    a, b = centered(x), centered(y)
    a.zip(b).sum { |u, v| u * v } / Math.sqrt(a.sum { |v| v * v } * b.sum { |v| v * v })
  end

  def metrics(entries, left, right)
    xs, ys = entries.map { |r| r.values_at(left, right) }
                    .select { |a, b| a&.positive? && b&.positive? }.transpose
    return [0, nil, nil, nil] unless xs

    [xs.size, pearson(xs, ys), pearson(xs.map { |x| Math.log(x) }, ys.map { |y| Math.log(y) }),
     pearson(ranks(xs), ranks(ys))]
  end

  # Preorder plus depth determines each edge. The root's total is already
  # inclusive, so only direct child costs are removed at each parent.
  def operator_costs(tree)
    parents = []
    own = tree.map { |row| row[3] }
    stack = []
    tree.each_with_index do |row, i|
      depth = row[0]
      parent = stack[depth - 1] if depth.positive?
      parents << parent
      own[parent] -= row[3] if parent
      stack[depth] = i
    end
    [parents, own.any?(&:negative?) ? nil : own]
  end

  def write_operators(csv, suite, name, lang, program, nodes)
    steps = program.fetch("step")
    invalid = 0
    nodes.slice_before { |n| n.first.zero? }.each_with_index do |tree, index|
      binding, step = index.divmod(steps.size)
      sql = steps[step].fetch("sql")
      source = if sql.start_with?("EXPLAIN ANALYZE ", "EXPLAIN (ANALYZE, VERBOSE) ")
                 "dml_analyze"
               elsif sql.start_with?("ALTER ")
                 "cursor"
               else
                 "native"
               end
      parents, own = operator_costs(tree)
      invalid += 1 unless own
      tree.each_with_index do |(depth, n, est, cost, node, detail, counts), i|
        observed = (counts || Array.new(COUNT_FIELDS.size, -1)).map { |v| v.negative? ? nil : v }
        csv << [suite, name, lang, binding + 1, step + 1, source, i + 1, parents[i]&.succ,
                depth, node, detail, n.negative? ? nil : n, est.negative? ? nil : est, cost, own&.at(i), *observed]
      end
    end
    invalid
  end

  def rows_for(dir, suite, operators)
    path = "#{dir}/#{suite}"
    return [] unless File.directory?(path)
    abort "incomplete timings in #{path}" unless BenchResults.complete?(path)
    programs = TomlRB.load_file("#{path}/profiles/benchmarks.toml").fetch("bench").to_h { |b| [b["name"], b] }
    cases = TomlRB.load_file("#{path}/benchmarks.toml").fetch("bench")
    version = JSON.parse(File.read("#{path}/run.json")).fetch("profile_version")
    timings = {}
    profiles = {}
    DRIVERS.each do |driver|
      timings[driver.lang] = File.readlines("#{path}/#{driver.key}.jsonl").to_h do |line|
        r = JSON.parse(line)
        [r.fetch("bench"), r]
      end
      profiles[driver.lang] = profile("#{path}/profiles/#{driver.key}.jsonl", programs, version: version)
    end
    cases.flat_map do |b|
      name = b.fetch("name")
      plans = profiles.values.map { |p| p.fetch(name) }
      shape_match = plans.map { |nodes| nodes.map { |n| n.values_at(0, 4, 5) } }.uniq.size == 1
      match = plans.map { |nodes| nodes.map { |n| n[3] } }.uniq.size == 1
      counts_match = plans.map { |nodes| nodes.map { |n| n[6] } }.uniq.size == 1 if version >= 3
      estimates_match = plans.map { |nodes| nodes.map { |n| n.take(3) } }.uniq.size == 1
      verified = timings.values.map { |p| p.fetch(name).fetch("checksum") }.uniq.size == 1
      kind = b.fetch("kind")
      # Only the depth-zero roots count. Nested costs are inclusive.
      DRIVERS.map do |d|
        row = timings.fetch(d.lang).fetch(name)
        nodes = profiles.fetch(d.lang).fetch(name)
        roots = nodes.select { |node| node.first.zero? }
        samples = %w[query concurrent_read cold_open].include?(kind) ? roots.size : 1
        est = roots.any? { |r| r[2].negative? } ? nil : roots.sum { |r| r[2] }.fdiv(samples)
        actual = roots.sum { |r| r[3] }.fdiv(samples)
        invalid = write_operators(operators, suite, name, d.lang, programs.fetch(name), nodes)
        ns = row["total_ns"].fdiv(row["iterations"])
        ratio = est&.positive? && actual.positive? ? est / actual : nil
        {suite: suite, bench: name, kind: kind, lang: d.lang, plan_agrees: shape_match, invalid_trees: invalid,
         estimate_agrees: estimates_match, cost_agrees: match, cardinality_agrees: counts_match, checksum_agrees: verified,
         samples: samples, iterations: row["iterations"], estimate: est, actual: actual, ns_per_op: ns,
         estimate_over_actual: ratio, ns_per_unit: actual.positive? ? ns / actual : nil}
      end
    end
  end

  def report(dir)
    rows = CSV.open("#{dir}/operators.csv", "w") do |csv|
      csv << %w[suite bench lang binding step source id parent depth node detail estimated_rows estimated_cost actual_cost own_cost] + COUNT_FIELDS
      %w[standard applications].flat_map { |suite| rows_for(dir, suite, csv) }
    end
    raise "no benchmark results" if rows.empty?

    CSV.open("#{dir}/costs.csv", "w") do |csv|
      csv << rows.first.keys
      rows.each { |row| csv << row.values }
    end
    valid, rejected = rows.partition do |r|
      r[:plan_agrees] && r[:cost_agrees] && r[:cardinality_agrees] != false && r[:checksum_agrees]
    end
    bad = rejected.map { |r| r[:bench] }.uniq
    different = rows.reject { |r| r[:estimate_agrees] }.map { |r| r[:bench] }.uniq
    reads = valid.select { |r| r[:kind] == "query" }
    groups = {"All cases" => valid, "Reads" => reads,
              "Standard reads" => reads.select { |r| r[:suite] == "standard" },
              "Application reads" => reads.select { |r| r[:suite] == "applications" },
              "Taxi reads" => reads.select { |r| r[:bench].start_with?("taxi_") },
              "Tracker reads" => reads.select { |r| r[:bench].start_with?("issues_") },
              "Writes" => valid.select { |r| %w[write_rollback write_durable transaction].include?(r[:kind]) }}
    lines = ["# Cost calibration", "",
             "#{rows.size / DRIVERS.size} cases on three Jed cores. #{bad.size} excluded for differing plans, actual charges, cardinalities or checksums.",
             "", "Each pair includes only positive values. Each case contributes one observation per core. " \
             "Pearson uses raw values, log Pearson uses both variables on a log scale and Spearman uses average ranks for ties.",
             "", "| Group | Core | Pair | N | Pearson | Log Pearson | Spearman |",
             "|---|---|---|---:|---:|---:|---:|"]
    groups.each do |group, entries|
      entries.group_by { |r| r[:lang] }.each do |lang, selected|
        { "Estimate vs actual" => %i[estimate actual], "Actual vs time" => %i[actual ns_per_op],
          "Estimate vs time" => %i[estimate ns_per_op] }.each do |title, keys|
          n, *values = metrics(selected, *keys)
          lines << "| #{group} | #{lang} | #{title} | #{n} | #{values.map { |v| v ? format('%.4f', v) : '—' }.join(' | ')} |"
        end
      end
    end
    invalid = rows.select { |r| r[:invalid_trees].positive? }.map { |r| r[:bench] }.uniq
    lines.concat(["", "## Operator profiles", "",
      "In operators.csv each statement has a preorder tree. The actual cost includes descendants. " \
      "Blank row counts are unavailable. The own cost subtracts only immediate child totals. Operator timings are unavailable. " \
      "Projection, repeated execution and fused work follow EXPLAIN attribution. " \
      "Own costs are omitted for trees with negative residuals (#{invalid.size} cases).",
      *invalid.map { |name| "- #{name}" }])
    lines.concat(["", "## Scope", "",
      "Timed runs use the unmodified SQL. Read profiles use separate prepared executions with native capture, " \
      "with one sample for constant reads and up to eight post-warmup bindings for parameterized reads. " \
      "Each operation time averages all timed iterations. Cold opens and concurrent timings include host work. " \
      "Writes sample the first operation on freshly prepared data, summing all SQL steps in a batch. " \
      "DML uses EXPLAIN ANALYZE. ALTER has cursor cost only. Commit, rollback and durability are excluded from charges. " \
      "See costs.csv for zero or absent estimates, individual timings, sample counts and validation flags."])
    lines.concat(["", "## Excluded cases", "", *bad.map { |name| "- #{name}" }]) unless bad.empty?
    lines.concat(["", "## Different estimates across cores", "",
                  "These cases use each core's measured estimate.", "", *different.map { |name| "- #{name}" }]) unless different.empty?
    File.write("#{dir}/calibration.md", lines.join("\n") + "\n")
    puts lines.first(25)
    warn "Different estimates: #{different.join(', ')}" unless different.empty?
    abort "plan, cost, cardinality or checksum differences: #{bad.join(', ')}" unless bad.empty?
  end
end
