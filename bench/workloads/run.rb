# frozen_string_literal: true

require_relative "../../scripts/lib/bench_run"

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

  def run(run, data, cases, expected)
    dir = run.dir
    seconds = timeout
    if expected && cases.map { |b| b.fetch("name") }.sort != expected.keys.sort
      abort "smoke cases differ from pinned PostgreSQL answers"
    end
    analytical = cases.select { |b| b["kind"] == "query" && b["param"].to_a.empty? && !b["name"].start_with?("issues_first_") }
    outcomes = []
    FileUtils.mkdir_p("#{dir}/plans")
    analytical.each do |b|
      name = b.fetch("name")
      path = "#{dir}/plans/#{name}.json"
      status = "ok"
      unless File.file?(path)
        status = bounded(["bench/go/bin/bench-plans", dir, data, name], seconds, out: "#{path}.tmp")
      end
      if status == "ok"
        plans = JSON.parse(File.read(File.file?(path) ? path : "#{path}.tmp"))
        if plans.keys.sort == %w[jed postgres sqlite] && plans.values.all? { |rows| rows.is_a?(Array) && !rows.empty? }
          File.rename("#{path}.tmp", path) unless File.file?(path)
        else
          status = "plan error"
        end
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
    BenchRun::NATIVE.each do |driver|
      rows = run.rows(driver)
      groups.each do |filter, entries|
        names = entries.map { |b| b.fetch("name") }
        status = "ok"
        unless names.all? { |name| rows.key?(name) }
          cmd = [{"JED_BENCH_DONE" => rows.keys.join(",")}, *driver.command, dir, data, run.path(driver), filter].compact
          log = "#{dir}/#{driver.key}.log"
          status = bounded(cmd, filter ? seconds : [seconds, 300].max, err: [log, "a"])
          rows = run.rows(driver)
          status = "missing results" if status == "ok" && !names.all? { |name| rows.key?(name) }
          warn "#{driver.key} #{filter} #{status} (#{log})" unless status == "ok"
        end
        outcomes << {driver: driver.key, bench: filter || "suite", status: status}
      end
      checksums = rows.transform_values { |r| r.fetch("checksum") }
      if expected
        checksums.each do |name, checksum|
          abort "fixture mismatch in #{driver.key} for #{name}" unless expected.fetch(name) == checksum
        end
      end
      %w[issues_first issues].each do |prefix|
        next if checksums["#{prefix}_team_cte"] == checksums["#{prefix}_team_flat"]
        outcomes << {driver: driver.key, bench: prefix, status: "CTE and flat reports disagree"}
      end
      next if run.done?(driver) || rows.size != cases.size

      # A retry can fill a hole in the middle. Restore corpus order for compare.
      ordered = cases.map { |b| rows.fetch(b.fetch("name")).to_json + "\n" }.join
      BenchRun.write(run.path(driver), ordered)
      run.mark_done(driver)
    end
    BenchRun.write("#{dir}/outcomes.json", JSON.pretty_generate(outcomes))
    abort "incomplete comparison — see #{dir}/outcomes.json" if outcomes.any? { |r| r[:status] != "ok" }
    run.finish(BenchRun::NATIVE)
    Tasks.sh "ruby", "scripts/bench_html.rb", dir, "--no-baseline"
    Tasks.sh "ruby", "scripts/bench_report.rb", dir, "-v"
  end
end
