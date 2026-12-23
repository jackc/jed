# frozen_string_literal: true

require_relative "setup"

candidate, baseline = ARGV
runs = [candidate, baseline].map do |dir|
  abort "missing workload run in #{dir}" unless File.file?("#{dir}/run.json")
  abort "unfinished workload run in #{dir}" unless BenchResults.complete?(dir)
  outcomes = JSON.parse(File.read("#{dir}/outcomes.json"))
  abort "failed cases in #{dir}" unless outcomes.all? { |item| item.fetch("status") == "ok" }
  inputs = File.binread("#{dir}/datasets.toml")
  sql = File.binread("#{dir}/benchmarks.toml")
  meta = JSON.parse(File.read("#{dir}/run.json"))
  abort "changed queries in #{dir}" unless Digest::SHA256.hexdigest(sql) == meta.fetch("workload_sha256")
  cases = TomlRB.load_file("#{dir}/benchmarks.toml").fetch("bench").map { |b| b.fetch("name") }
  fingerprint = Digest::SHA256.hexdigest(inputs)
  answers = {}
  %w[go rust ts].product(%w[jed pg sqlite]).each do |lang, engine|
    file = "#{dir}/#{lang}-bench-#{engine}.jsonl"
    rows = File.readlines(file).map { |line| JSON.parse(line) }
    abort "incomplete run in #{file}" unless rows.map { |r| r.fetch("bench") } == cases
    rows.each do |r|
      abort "changed data in #{file}" unless r.fetch("fingerprint") == fingerprint
      answers[[r["lang"], r["engine"], r["variant"], r["bench"]]] = r.fetch("checksum")
    end
  end
  [sql, inputs, answers]
end
abort "incompatible SQL, input, driver or answer sets" unless runs.first == runs.last
exec RbConfig.ruby, "scripts/bench_diff.rb", candidate, baseline
