# frozen_string_literal: true

module Workloads
  module_function

  def bounded(command, seconds, **options)
    pid = Process.spawn(*command, **options)
    waiter = Process.detach(pid)
    if waiter.join(seconds)
      return waiter.value.success? ? "ok" : "error"
    end
    begin
      Process.kill("KILL", pid)
    rescue Errno::ESRCH
      # The child exited just as the deadline passed.
    end
    waiter.join
    "timeout"
  end

  def timeout
    seconds = Integer(ENV.fetch("WORKLOAD_TIMEOUT", "60"))
    abort "WORKLOAD_TIMEOUT must be positive" unless seconds.positive?
    seconds
  end

  def run(dir, data, cases, expected)
    seconds = timeout
    if expected && cases.map { |b| b.fetch("name") }.sort != expected.keys.sort
      abort "smoke cases differ from pinned PostgreSQL answers"
    end
    analytical = cases.select { |b| b["kind"] == "query" && b["param"].to_a.empty? && !b["name"].start_with?("issues_first_") }
    outcomes = []
    FileUtils.mkdir_p("#{dir}/plans")
    analytical.each do |b|
      name = b.fetch("name")
      status = bounded(["bench/go/bin/bench-plans", dir, data, name], seconds, out: "#{dir}/plans/#{name}.json")
      if status == "ok"
        plans = JSON.parse(File.read("#{dir}/plans/#{name}.json"))
        status = "plan error" unless plans.keys.sort == %w[jed postgres sqlite] && plans.values.all? { |rows| rows.is_a?(Array) && !rows.empty? }
      end
      outcomes << {driver: "plans", bench: name, status: status}
    end
    # The fixtures are tiny. External analytical cases run in isolated processes
    # so one expensive join cannot swallow the rest of the comparison.
    groups = if expected || analytical.empty?
               [[nil, cases]]
             else
               cases.map { |b| [b.fetch("name"), [b]] }
             end
    %w[go rust ts].each do |lang|
      %w[bench-pg bench-jed bench-sqlite].each do |bin|
        command = case lang
                  when "go" then ["bench/go/bin/#{bin}"]
                  when "rust" then ["bench/rust/target/release/#{bin}"]
                  when "ts" then ["node", "bench/ts/src/#{bin}.ts"]
                  end
        driver = "#{lang}-#{bin}"
        checksums = {}
        File.open("#{dir}/#{driver}.jsonl", "w") do |out|
          groups.each do |filter, entries|
            path = "#{dir}/#{driver}.partial"
            cmd = [*command, dir, data, path, filter].compact
            status = bounded(cmd, filter ? seconds : [seconds, 300].max, err: ["#{dir}/#{driver}.log", "a"])
            results = status == "ok" ? File.readlines(path).map { |line| JSON.parse(line) } : []
            if status == "ok" && results.map { |r| r.fetch("bench") } != entries.map { |b| b.fetch("name") }
              status = "missing results"
            end
            results.each do |r|
              if expected && expected.fetch(r.fetch("bench")) != r.fetch("checksum")
                abort "fixture mismatch in #{driver} for #{r['bench']}"
              end
              checksums[r.fetch("bench")] = r.fetch("checksum")
              out.puts JSON.generate(r)
            end
            File.delete(path) if File.exist?(path)
            outcomes << {driver: driver, bench: filter || "suite", status: status}
            warn "#{driver} #{filter} #{status} (#{dir}/#{driver}.log)" unless status == "ok"
          end
        end
        %w[issues_first issues].each do |prefix|
          next if checksums["#{prefix}_team_cte"] == checksums["#{prefix}_team_flat"]
          outcomes << {driver: driver, bench: prefix, status: "CTE and flat reports disagree"}
        end
      end
    end
    File.write("#{dir}/outcomes.json", JSON.pretty_generate(outcomes))
    if Dir.glob("#{dir}/*.jsonl").any? { |p| File.size?(p) }
      Tasks.sh "ruby", "scripts/bench_html.rb", dir, "--no-baseline"
      Tasks.sh "ruby", "scripts/bench_report.rb", dir, "-v"
    end
    abort "incomplete comparison — see #{dir}/outcomes.json" if outcomes.any? { |r| r[:status] != "ok" }
  end
end
