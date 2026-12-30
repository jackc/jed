# frozen_string_literal: true

require_relative "bench_cost"

# Check the same statement and bindings in each diagnostic mode before timing.
# SQL answers and logical plans agree across implementations. Physical work can
# differ between cores, but enabling plan capture must not change the paths.
module BenchPaths
  module_function

  LABELS = JSON.parse(File.read(File.expand_path("../../spec/design/execution-paths.json", __dir__))).freeze

  # Same table and 64 groups as the hash-key audit. Inputs v and o hold
  # identical integers. The aggregate casts let the drivers checksum i64s.
  KERNEL_SETUP = [
    "CREATE TABLE s(id i32 PRIMARY KEY, k i32 NOT NULL, v i64 NOT NULL, a inet NOT NULL, " \
    "c cidr NOT NULL, o ord64 NOT NULL, t text NOT NULL, b bytea NOT NULL)",
    "INSERT INTO s SELECT g, g%64, (g%64)::i64, ('10.'||(g%64)::text||'.0.7')::inet, " \
    "('10.'||(g%64)::text||'.0.0/16')::cidr, ord64((g%64)::i64), (g%64)::text, " \
    "((g%64)::text)::bytea FROM generate_series(1,4096) g",
    "CREATE FUNCTION add32(i32,i32) RETURNS i32 LANGUAGE internal AS 'int32_add'",
    "CREATE FUNCTION chars(text) RETURNS i32 LANGUAGE internal AS 'text_length'"
  ].freeze

  def lane_fixture(key = "g%64")
    [
      "CREATE TABLE s(id i32 PRIMARY KEY, k i32, v i64, w i32, short_key ord16, o ord64, " \
      "x f32, y f64, l label, b bool)",
      "INSERT INTO s SELECT g, #{key}, CASE WHEN g%7<>0 THEN (g-2048)::i64 END, " \
      "CASE WHEN g%11<>0 THEN g%13 END, ('#'||(g%64)::text)::ord16, " \
      "CASE WHEN g%7<>0 THEN ord64((g-2048)::i64) END, (g%64)::f32, (1+g%2)::f64, " \
      "('Ab'||(g%64)::text)::label, g%2=0 FROM generate_series(1,4096) g"
    ]
  end

  def check_paths(paths, context)
    valid = paths.is_a?(Array) && paths.all? do |entry|
      next false unless entry.is_a?(Array) && entry.size == 5
      label, calls, *counts = entry
      LABELS.include?(label) && calls.is_a?(Integer) && calls.positive? &&
        counts.all? { |n| n.is_a?(Integer) && n >= -1 }
    end
    abort "invalid execution paths for #{context}" unless valid && paths.map(&:first).uniq.size == paths.size
  end

  # Agreement between two diagnostic modes alone would miss a shared
  # deoptimization. These controls have independently known work bounds.
  def check_control(name, paths, context)
    by_label = paths.to_h { |label, _, *counts| [label, counts] }
    case name
    when "control_live_repeated"
      abort "lost packed float grouping in #{context}" unless by_label["group/packed"]&.take(2) == [100_000, 0] &&
        !by_label.key?("group/row") && !by_label.key?("fallback/group")
    when "full_scan_foperand_shared"
      aggregate = by_label["aggregate/typed"] || by_label["aggregate/packed"]
      abort "lost typed float reductions in #{context}" unless aggregate&.take(2) == [100_000, 0]
    when "control_gkeys_cte", "full_scan_grouppipe_reader",
         "control_live_cte", "control_live_real_cte", "control_live_mixed_cte"
      abort "lost typed CTE grouping in #{context}" unless by_label["group/typed"]&.take(2) == [100_000, 0] &&
        !by_label.key?("group/row") && !by_label.key?("fallback/group")
    when "group_by_agg", "group_by_agg_multi_key", "full_scan_egroup_case", "control_pkeys_case", "full_scan_egroup_case_pair"
      rows = name.start_with?("group_by_agg") ? 1_000_000 : 100_000
      grouped = by_label["group/packed"] || by_label["group/typed"]
      abort "lost direct grouping in #{context}" unless grouped&.take(2) == [rows, 0] &&
        !by_label.key?("fallback/group") && !by_label.key?("group/column")
      return unless name.start_with?("group_by_agg")
      inputs = name == "group_by_agg" ? 1_000_000 : 2_000_000
      abort "unexpected bucket decode in #{context}" unless by_label["decode/integer"] == [inputs, 0, inputs * 4]
    when "full_scan_offset_u16_filter"
      abort "lost packed filter in #{context}" unless by_label["aggregate/packed"]&.take(2) == [100_000, 0] &&
        by_label["decode/integer"] == [100_000, 0, 200_000]
    when "int_array_cardinality_mixed"
      abort "lost packed array lengths in #{context}" unless by_label["aggregate/packed"]&.take(2) == [200_000, 0]
    when "gin_overlaps"
      covering = by_label["scan/covering"]
      abort "lost covering GIN scan in #{context}" unless covering && covering[0].positive? && covering[1].zero?
    when "gin_overlaps_recheck", "gin_overlaps_window"
      index = by_label["scan/index"]
      abort "lost packed GIN recheck in #{context}" unless index && index[0].positive? && index[1].zero?
      abort "lost GIN early exit in #{context}" if name == "gin_overlaps_window" && index[0] != 150
    when "join_inl_topn"
      abort "lost early join exit in #{context}" unless by_label["join/index"]&.first == 10
    when "hash_join_equijoin"
      abort "lost hash join in #{context}" unless by_label["join/hash"]&.first == 1000
    end
  end

  def verify(path, mode, plans)
    result = {}
    File.foreach(path) do |line|
      name, nodes, samples = JSON.parse(line)
      context = "#{name} in #{path}"
      plan = plans.fetch(name)
      roots = plan.select { |n| n[0].zero? }
      abort "changed plan for #{context}" unless nodes == (mode == "plan_paths" ? plan : [])
      abort "missing observations for #{context}" unless samples&.size == roots.size && !result.key?(name)
      samples.zip(roots).each do |(rows, cost, paths), root|
        abort "changed totals for #{context}" unless rows == root[6][0] && cost == root[3]
        check_paths(paths, context)
        abort "unexpected path capture for #{context}" unless paths.empty? == (mode == "stats")
        check_control(name, paths, context) unless mode == "stats"
      end
      result[name] = samples
    end
    abort "incomplete observations in #{path}" unless result.keys.sort == plans.keys.sort
    result
  end

  def collect(dir, limits, programs)
    expected = nil
    table = [%w[core case binding actual_rows actual_cost path calls rows materialized_rows decoded_bytes]]
    BenchCost::DRIVERS.each do |driver|
      cmd = [*driver.command, dir, "bench/data", File::NULL]
      physical = nil
      %w[plan stats paths plan_paths].each do |mode|
        path = "#{dir}/#{driver.key}#{mode == 'plan' ? '' : "-#{mode}"}.jsonl"
        env = limits.merge("JED_BENCH_INSTRUMENTATION" => mode)
        abort "#{mode} probe failed for #{driver.lang}" unless system(env, *cmd, out: path)
        if mode == "plan"
          actual = BenchCost.profile(path, programs)
          expected ||= actual
          abort "native profile mismatch in #{path}" unless actual == expected && actual.keys.sort == programs.keys.sort
          next
        end
        samples = verify(path, mode, expected)
        next if mode == "stats"
        physical ||= samples
        samples.each do |name, rows|
          abort "plan capture changed physical work for #{name} in #{path}" unless physical.fetch(name) == rows
        end
      end
      physical.each do |name, samples|
        samples.each_with_index do |(rows, cost, paths), i|
          paths.each { |entry| table << [driver.lang, name, i + 1, rows, cost, *entry] }
        end
      end
    end
    BenchRun.write("#{dir}/paths.tsv", table.map { |row| row.join("\t") + "\n" }.join)
  end
end
