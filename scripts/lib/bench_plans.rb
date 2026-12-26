# frozen_string_literal: true

require "open3"
require "tmpdir"
require_relative "bench_run"

# The drivers time fresh preparation and reuse separately. A diagnostic
# may compare SQL shapes even when the root cannot be replayed (LEFT JOIN).
module BenchPlans
  module_function

  DRIVERS = {
    "go" => ["bench/go/bin/plan-replay"],
    "rust" => ["bench/rust/target/release/plan-replay"],
    "ts" => %w[node bench/ts/src/plan-replay.ts]
  }.freeze

  def build
    Tasks.sh("go", "build", "-o", "bin/plan-replay", "./cmd/plan-replay", env: {"CGO_ENABLED" => "0"}, chdir: "bench/go")
    Tasks.sh("cargo", "build", "--release", "--quiet", "--locked", "--manifest-path", "bench/rust/Cargo.toml",
             "--bin", "plan-replay")
    Tasks.npm_ci_if_stale("bench/ts")
  end

  # Verify the actual choices independently, including partial requests. The
  # access field can contain spaces and bare inl allows any N-way probe source.
  def matches?(request, choices)
    return false if choices.first != "v1" || choices.size < 2 || choices.size < request.size
    request.drop(1).each_with_index.all? do |step, i|
      ordinal, method, access = step.split(/ /, 3)
      o, m, a = choices[i + 1].split(/ /, 3)
      ordinal == o && (access == "*" || access == a) &&
        (method == "*" || method == m || (method == "inl" && m.start_with?("inl@")))
    end
  end

  def complete?(choices, sources)
    ordinals = choices.drop(1).map do |step|
      ordinal, method, access = step.split(/ /, 3)
      return false unless method && access && method != "*" && access != "*"
      return false if sources > 2 && method == "inl"
      ordinal
    end
    ordinals.sort == (1..sources).map(&:to_s).sort
  end

  # Each pair measures first use including parse and a hot cached execution. The
  # residual estimates planning overhead, and can be negative due to timing noise.
  def summary(times)
    return [] if times.empty?
    passes = times.each_slice(2).map do |pair|
      fresh, reuse = pair.sort_by { |t| t.fetch(:fresh) ? 0 : 1 }
      abort "missing phase" unless fresh[:fresh] && !reuse[:fresh]
      first = fresh[:elapsed].fdiv(fresh[:count])
      parse = fresh[:prepare].fdiv(fresh[:count])
      hot = reuse[:elapsed].fdiv(reuse[:count])
      [parse, first - parse - hot, first, hot]
    end
    passes.transpose.map { |ns| format("%.2f", ns.sort.fetch(1) / 1000) }
  end

  def run(driver, env, ms, query, request, label)
    out = Dir.mktmpdir("plan-", "bench/data") do |dir|
      path = query[:path] || "#{dir}/scratch.jed"
      setup = query.fetch(:setup)
      stdout, stderr, status = Open3.capture3(env, *driver, path, ms.to_s, query.fetch(:sql),
                                            setup.size.to_s, *setup, *request)
      abort "#{label} failed\n#{stderr}" unless status.success?
      stdout
    end
    lines = out.lines(chomp: true).map { |line| line.split("\t", -1) }
    tag, rows, checksum, cost, *choices = lines.shift
    abort "#{label} failed to capture the requested choices" unless tag == "answer" && (request.empty? || matches?(request, choices))
    choices = [] if choices == [""]
    nodes = lines.take_while { |fields| fields.first == "node" }.map do |_, *fields|
      abort "invalid operator profile" unless fields.size == 12
      fields.each_with_index.map { |v, i| [4, 5].include?(i) ? v : Integer(v) }
    end
    abort "#{label} inconsistent root profile" unless nodes.first&.values_at(0, 3, 6) == [0, Integer(cost), Integer(rows)]
    times = lines.drop(nodes.size).map do |kind, fresh, count, elapsed, prepare|
      abort "invalid timing row" unless kind == "time" && %w[true false].include?(fresh)
      {fresh: fresh == "true", count: Integer(count), elapsed: Integer(elapsed), prepare: Integer(prepare)}
    end
    abort "missing timing rows" unless times.size == (ms.zero? ? 0 : 6)
    [{rows: Integer(rows), checksum: checksum, choices: choices, nodes: nodes}, times]
  end
end
