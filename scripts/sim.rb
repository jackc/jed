# frozen_string_literal: true

# scripts/sim.rb — the deterministic-simulation driver (spec/design/simulation-testing.md §10–§11).
#
# Generates traces (scripts/sim_gen.rb), runs them on each core's simulation runner, and fails on
# any oracle violation or any cross-core transcript disagreement. A failing trace can be shrunk to a
# minimal one for spec/conformance/sim/regress/.
#
#   ruby scripts/sim.rb sweep [--profile P|all] [--seeds 1..200] [--steps N] [--cores go,rust,ts]
#   ruby scripts/sim.rb regress [--cores go,rust,ts]          # the committed regression corpus
#   ruby scripts/sim.rb replay TRACE.sim [--cores ...]         # rerun one trace, print transcripts
#   ruby scripts/sim.rb shrink TRACE.sim --core go [-o OUT]    # ddmin over steps
#   ruby scripts/sim.rb shrink TRACE.sim --core go,rust        # ... keeping a cross-core disagreement
#
# Results land in bench/results/sim/<stamp>/: every trace, each core's transcript, and a crash
# image for a failed recovery. The mise tasks sim:sweep / sim:regress / sim:replay wrap this.

require "etc"
require "fileutils"
require "json"
require "open3"
require "optparse"
require "time"
require_relative "lib/jobs"
require_relative "sim_gen"

module Sim
  REPO = File.expand_path("..", __dir__)
  REGRESS_DIR = File.join(REPO, "spec/conformance/sim/regress")
  ALL_CORES = %w[go rust ts].freeze

  # Each core's runner: how to build it once and how to invoke it. Runners read JED_SIM_IN (a .sim
  # file, a directory, or a list file) and write transcripts + a results JSONL under JED_SIM_OUT.
  RUNNERS = {
    "go" => {
      build: [%w[go test -c -o bin/sim.test .], File.join(REPO, "impl/go")],
      run: [["./bin/sim.test", "-test.run", "^TestSimRunner$", "-test.count=1"], File.join(REPO, "impl/go")]
    },
    "rust" => {
      build: [%w[cargo build --release --quiet --features sim --bin sim], File.join(REPO, "impl/rust")],
      run: [["target/release/sim"], File.join(REPO, "impl/rust")]
    },
    "ts" => {
      build: [["ruby", File.join(REPO, "scripts/npm_ci.rb"), "impl/ts"], REPO],
      run: [["node", "src/bin/sim.ts"], File.join(REPO, "impl/ts")]
    }
  }.freeze

  module_function

  def build(cores)
    cores.each do |core|
      cmd, dir = RUNNERS.fetch(core)[:build]
      next unless cmd

      _out, err, st = Open3.capture3(*cmd, chdir: dir)
      abort "sim: building the #{core} runner failed:\n#{err}" unless st.success?
    end
  end

  # Run every trace in `list` (a file of paths) on `core`, split across `jobs` processes. Returns
  # { trace name => result hash }.
  def run_core(core, paths, out, jobs: 1, images: false)
    cmd, dir = RUNNERS.fetch(core)[:run]
    chunks = paths.each_slice([(paths.size.to_f / jobs).ceil, 1].max).to_a
    threads = chunks.each_with_index.map do |chunk, i|
      Thread.new do
        list = File.join(out, "#{core}.list.#{i}")
        File.write(list, chunk.join("\n") + "\n")
        env = { "JED_SIM_IN" => list, "JED_SIM_OUT" => out,
                "JED_SIM_RESULTS" => File.join(out, "#{core}.results.#{i}.jsonl") }
        env["JED_SIM_IMAGES"] = "1" if images
        _o, e, _st = Open3.capture3(env, *cmd, chdir: dir)
        [i, e]
      end
    end
    threads.each(&:join)
    results = {}
    Dir[File.join(out, "#{core}.results.*.jsonl")].each do |f|
      File.readlines(f, chomp: true).reject(&:empty?).each do |line|
        r = JSON.parse(line)
        results[r["trace"]] = r
      end
    end
    results
  end

  # A trace with a per-core fault (simulation-testing.md §6.3) is checked by every core's oracles but
  # not compared across cores: whether a read, a file growth, or a spill happens at all is host
  # policy, and which pages a corrupted open reads is the core's own.
  def per_core?(path)
    File.foreach(path).any? { |line| line.start_with?("fault read_error", "fault enospc", "fault spill_error", "corrupt") }
  end

  def transcript(out, name, core)
    path = File.join(out, "#{name}.#{core}.jsonl")
    File.exist?(path) ? File.read(path) : nil
  end

  # SQLSTATEs the generator's model should make impossible (simulation-testing.md §9), each with what
  # it means. A malformed or ill-typed statement fails these whatever the database holds: a datatype
  # mismatch, no such function or operator, an impossible coercion, a syntax error, an undeterminable
  # or ambiguous type. A missing column or index means the model lost track of the schema: every
  # uncertain outcome (a faulted, revoked or cut-off commit, a relaxed commit a crash may have lost)
  # marks the table maybe, and its next use re-establishes it. A missing table (42P01) stays
  # tolerated: the generator emits some on purpose, and a reader may name a maybe table. Any of these
  # is a generator bug, or an engine one, that would abort its write block silently; it fails the run.
  REJECTED = {
    "42804" => "an ill-typed statement", "42883" => "an ill-typed statement",
    "42846" => "an ill-typed statement", "42601" => "a malformed statement",
    "42P18" => "an ill-typed statement", "42725" => "an ill-typed statement",
    "42703" => "a column the model lost track of", "42704" => "an object the model lost track of"
  }.freeze

  # The first statement of `text` (a transcript) that failed with a REJECTED code, as a failure string
  # quoting the step from the trace at `path`; nil when there is none.
  def rejected(path, core, text)
    text.each_line do |line|
      next unless line.include?('"op":"on"') && line.include?('"error"')

      r = JSON.parse(line)
      what = REJECTED[r["error"]] or next

      steps = File.readlines(path, chomp: true).reject { |l| l.start_with?("#") || l.strip.empty? }
      stmt = steps[r["i"]].to_s
      stmt = "#{stmt[0, 300]}…" if stmt.size > 300
      return "#{File.basename(path, '.sim')} [#{core}]: step #{r['i']} failed #{r['error']}, " \
             "#{what}, which the generator should never emit: #{stmt}"
    end
    nil
  end

  # Successful GIN and GiST NoREC probes return a row only on a mismatch. Check this
  # independently of cross-core agreement, including in single-core runs.
  def index_count_failures(path, transcripts)
    steps = File.readlines(path, chomp: true).reject { |l| l.start_with?("#") || l.strip.empty? }
    checks = steps.each_index.select { |i| steps[i].match?(/\Aon \S+ SELECT 1 AS (?:gist|gin)_count_mismatch WHERE /) }
    return [] if checks.empty?

    transcripts.flat_map do |core, text|
      text.each_line.filter_map do |line|
        r = JSON.parse(line)
        next unless checks.include?(r["i"])

        label = "#{File.basename(path, '.sim')} [#{core}]"
        next "#{label}: invalid index probe input at step #{r['i']}" if r["error"] == "22P02"
        next unless r.fetch("rows", 0).positive?

        "#{label}: indexed count disagrees with row evaluation at step #{r['i']}"
      end
    end
  end

  # A dropped extension can leave the logical image unchanged even if the pager
  # durably allocated the entire file before the fault. Check physical bytes too.
  def staged_growth_failures(path, transcripts, out, images)
    return [] unless File.foreach(path).any? { |line| line.strip == "# staged_growth: 1" }

    name = File.basename(path, ".sim")
    transcripts.filter_map do |core, text|
      label = "#{name} [#{core}]"
      events = text.each_line.map { |line| JSON.parse(line) }
      crashes = events.select { |r| r["op"] == "crash" }
      fired = crashes.map { |r| r["fired"] }
      next "#{label}: missed a growth fault (#{fired.join(', ')})" unless fired == %w[none barrier enospc none sync]

      old, lost, full, retry_image = crashes
      version = old.fetch("recovered")
      unless lost["recovered"] == version && full["recovered"] == version && retry_image["recovered"] == version + 1
        next "#{label}: failed growth changed the generation or the durable retry was lost"
      end
      errors = events.select { |r| r["op"] == "commit" }.map { |r| r["error"] }
      next "#{label}: wrong growth commit errors #{errors.inspect}" unless errors == [nil, "58030", "58030", nil, "58030"]
      next unless images

      before, dropped, grown = [old, lost, retry_image].map { |r| File.join(out, "#{name}.#{core}.step#{r['i']}.img") }
      next "#{label}: missing growth images" unless [before, dropped, grown].all? { |f| File.file?(f) }
      next "#{label}: the dropped extension reached disk" unless FileUtils.compare_file(before, dropped)

      size = File.binread(before, 4, 8).unpack1("N")
      target = File.size(before) / size
      pages = retry_image.fetch("pages")
      next "#{label}: retry did not grow the file" unless pages > target

      target += target.clamp([1, 16_384 / size].max, 1_048_576 / size) while target < pages
      next "#{label}: wrong physical length after growth" unless File.size(grown) == target * size
      next "#{label}: nonzero growth slack" unless File.binread(grown, nil, pages * size) == "\0" * ((target - pages) * size)

      nil
    end
  end

  # Run `paths` on `cores` and report. Returns the list of failure strings. With `images`, every
  # recovery's image is also decoded by the independent checker (check_images).
  def run_and_compare(paths, cores, out, jobs:, images: false)
    results = cores.to_h { |core| [core, run_core(core, paths, out, jobs: jobs, images: images)] }
    failures = []
    paths.each do |path|
      name = File.basename(path, ".sim")
      cores.each do |core|
        r = results[core][name]
        if r.nil?
          failures << "#{name} [#{core}]: the runner produced no result (crashed?)"
        elsif r["status"] != "pass"
          failures << "#{name} [#{core}]: #{r['violation']}"
        end
      end
      transcripts = cores.to_h { |core| [core, transcript(out, name, core)] }.compact
      transcripts.each { |core, text| (f = rejected(path, core, text)) && failures << f }
      failures.concat(index_count_failures(path, transcripts))
      failures.concat(staged_growth_failures(path, transcripts, out, images))
      next if transcripts.values.uniq.size <= 1
      next if per_core?(path)

      a, b = transcripts.keys.first(2).map { |c| [c, transcripts[c].lines] }
      diff = a[1].each_with_index.find { |line, i| line != b[1][i] }
      at = diff ? "first difference at transcript line #{diff[1] + 1}:\n      #{a[0]}: #{diff[0].strip}\n      #{b[0]}: #{b[1][diff[1]]&.strip}" : "lengths differ"
      failures << "#{name}: CROSS-CORE TRANSCRIPT DISAGREEMENT (#{transcripts.keys.join(', ')}) — #{at}"
    end
    failures.concat(check_images(paths, cores.first, out)) if images
    failures
  end

  # The independent fourth voice (simulation-testing.md §12, S6): spec/fileformat/verify.rb decodes
  # every image a recovery opened and must select the same generation — version, live pages, page
  # count, and free-list size — that the core's transcript reports. Equal transcripts mean equal
  # images across cores, so one core's images suffice.
  def check_images(paths, core, out)
    expected = {}
    reuse = {}
    paths.each do |path|
      name = File.basename(path, ".sim")
      text = transcript(out, name, core) or next
      checks = File.readlines(path).filter_map { |l| l[/\A# gist_reuse: (.+)/, 1]&.split }
      crashes = []
      reuse[name] = [checks, crashes] unless checks.empty?
      text.each_line do |line|
        j = JSON.parse(line)
        if j["op"] == "backup" && j["version"]
          # A backup's file (page-service.md §9), decoded like a recovery's image.
          img = File.join(out, "#{name}.#{core}.step#{j['i']}.backup.img")
          expected[img] = j.merge("recovered" => j["version"]) if File.exist?(img)
          next
        end
        next unless j["op"] == "crash"

        img = File.join(out, "#{name}.#{core}.step#{j['i']}.img")
        crashes << img unless checks.empty?
        expected[img] = j if File.exist?(img)
        # Each recovered file attachment's image too (S4), named by its database.
        (j["dbs"] || {}).each do |db, state|
          img = File.join(out, "#{name}.#{core}.step#{j['i']}.#{db}.img")
          expected[img] = state if File.exist?(img)
        end
      end
    end
    return [] if expected.empty? && reuse.empty?

    failures = []
    # Only retain decoded page lists across batches for explicit reuse checks.
    decoded = reuse.values.flat_map(&:last).to_h { |path| [path, nil] }
    expected.keys.each_slice(200) do |batch|
      stdout, _err, _st = Open3.capture3("ruby", File.join(REPO, "spec/fileformat/verify.rb"), "--check-image", *batch)
      stdout.each_line do |line|
        r = JSON.parse(line)
        want = expected[r["file"]]
        label = "#{File.basename(r['file'], '.img')}"
        if r["error"]
          failures << "#{label}: the independent checker rejects the image #{core} recovered: #{r['error']}"
          next
        end
        decoded[r["file"]] = r if decoded.key?(r["file"])
        got = [r["version"], r["live"], r["pages"], r["free"]]
        have = [want["recovered"], want["live"], want["pages"], want["free"]]
        next if got == have

        failures << "#{label}: the independent checker selects version/live/pages/free #{got.join('/')}, " \
                    "#{core} recovered #{have.join('/')}"
      end
    end
    reuse.each do |name, (checks, crashes)|
      checks.each do |index, *modes|
        unless crashes.length == modes.length + 1 && crashes.all? { |f| decoded[f] }
          failures << "#{name}: missing crash images for GiST #{index}"
          next
        end
        crashes.each_cons(2).with_index do |(a, b), i|
          old, cur = decoded.values_at(a, b)
          before, after = [old, cur].map { |r| r.fetch("gist").fetch(index, []) }
          shared = before & after
          valid = case modes[i]
                  when "all" then !before.empty? && before == after
                  when /\A\d+\z/ then shared.size == modes[i].to_i && !before.empty? && !after.empty?
                  end
          unless valid && cur["version"] == old["version"] + 1 && same_pages?(a, b, shared)
            failures << "#{name}: #{index} at version #{cur['version']} expected #{modes[i]} pages reused, " \
                        "got #{shared.size} shared (#{before.size} before, #{after.size} after)"
          end
        end
      end
    end
    puts "sim: the independent checker decoded #{expected.size} crash and backup image(s)"
    failures
  end

  def same_pages?(a, b, pages)
    File.open(a, "rb") do |left|
      File.open(b, "rb") do |right|
        size = left.pread(4, 8).unpack1("N")
        pages.all? { |p| left.pread(size, p * size) == right.pread(size, p * size) }
      end
    end
  end

  def stamp_dir(kind)
    dir = File.join(REPO, "bench/results/sim", "#{Time.now.strftime('%Y%m%d-%H%M%S')}-#{kind}")
    FileUtils.mkdir_p(dir)
    dir
  end

  def parse_seeds(text)
    lo, hi = text.split("..").map(&:to_i)
    (lo..(hi || lo)).to_a
  end

  def sweep(opts)
    cores = opts[:cores]
    build(cores)
    out = opts[:out] || stamp_dir("sweep")
    profiles = opts[:profile] == "all" ? SimGen.profile_names : [opts[:profile]]
    paths = []
    profiles.each do |profile|
      opts[:seeds].each do |seed|
        path = File.join(out, "#{profile}-#{seed}.sim")
        File.write(path, SimGen.generate(profile, seed, steps: opts[:steps]))
        paths << path
      end
    end
    puts "sim: #{paths.size} traces (#{profiles.join(', ')}) on #{cores.join(', ')} → #{out}"
    failures = run_and_compare(paths, cores, out, jobs: opts[:jobs], images: opts[:images])
    report(failures, paths.size, out)
  end

  def regress(opts)
    paths = Dir[File.join(REGRESS_DIR, "*.sim")].sort
    if paths.empty?
      puts "sim: no regression traces in #{REGRESS_DIR}"
      return
    end
    build(opts[:cores])
    out = opts[:out] || stamp_dir("regress")
    puts "sim: #{paths.size} regression traces on #{opts[:cores].join(', ')}"
    report(run_and_compare(paths, opts[:cores], out, jobs: opts[:jobs], images: true), paths.size, out)
  end

  def replay(opts, trace)
    build(opts[:cores])
    out = opts[:out] || stamp_dir("replay")
    path = File.join(out, File.basename(trace))
    FileUtils.cp(trace, path) unless File.expand_path(trace) == File.expand_path(path)
    failures = run_and_compare([path], opts[:cores], out, jobs: 1)
    opts[:cores].each do |core|
      puts "--- #{core} transcript: #{File.join(out, "#{File.basename(path, '.sim')}.#{core}.jsonl")}"
    end
    report(failures, 1, out)
  end

  def report(failures, total, out)
    if failures.empty?
      puts "sim OK: #{total} trace(s) passed every oracle#{' and agree across cores' if total.positive?}"
      return
    end
    puts "\nsim FAILED (#{failures.size}):"
    failures.first(40).each { |f| puts "  - #{f}" }
    puts "  … #{failures.size - 40} more" if failures.size > 40
    puts "artifacts: #{out}"
    exit 1
  end

  # --- shrinking (simulation-testing.md §10) -----------------------------------------------------

  # The class of a violation: its message with the step/line location and any numbers removed, so a
  # shrunk trace that fails "the same way" at a different step still matches.
  def violation_class(msg)
    msg.to_s.sub(/\Astep \d+ \(line \d+\): /, "").gsub(/\d+/, "N").gsub(/[0-9a-f]{16}/, "H")[0, 80]
  end

  def run_one(core, header, steps, out, tag)
    path = File.join(out, "shrink-#{tag}.sim")
    File.write(path, (header + steps).join("\n") + "\n")
    Dir[File.join(out, "#{core}.results.*.jsonl")].each { |f| File.delete(f) }
    run_core(core, [path], out)[File.basename(path, ".sim")]
  end

  # The class of a cross-core disagreement: the first pair of transcript lines that differ, with
  # step indexes and numbers removed as violation_class does. nil when the transcripts agree.
  def disagreement_class(out, tag, cores)
    a, b = cores.map { |c| (transcript(out, "shrink-#{tag}", c) || "").lines }
    i = (0...[a.size, b.size].max).find { |k| a[k] != b[k] } or return nil
    violation_class("#{a[i]} | #{b[i]}".gsub(/"i":\d+,/, ""))
  end

  # Shrink a disagreement between two cores (`--core go,rust`): a candidate is kept while their
  # transcripts still first differ the same way.
  def shrink_disagreement(cores, header, steps, out)
    run = lambda do |candidate, tag|
      Dir[File.join(out, "shrink-#{tag}.*.jsonl")].each { |f| File.delete(f) }
      cores.each { |c| run_one(c, header, candidate, out, tag) }
      disagreement_class(out, tag, cores)
    end
    target = run.call(steps, "base") or abort "sim shrink: #{cores.join(' and ')} agree; nothing to shrink"
    puts "sim shrink: #{steps.size} steps, target #{target.inspect}"
    tries = 0
    steps = ddmin(steps, lambda { |candidate|
      tries += 1
      run.call(candidate, "try") == target
    })
    [steps, tries]
  end

  def shrink(opts, trace)
    core = opts[:core] or abort "sim shrink: --core is required"
    cores = core.split(",")
    abort "sim shrink: --core takes one core, or two whose disagreement to shrink" if cores.size > 2
    build(cores)
    out = opts[:out] || stamp_dir("shrink")
    lines = File.readlines(trace, chomp: true).reject { |l| l.strip.empty? }
    header = lines.take_while { |l| l.start_with?("#") }
    steps = lines.drop(header.size)
    if cores.size == 2
      steps, tries = shrink_disagreement(cores, header, steps, out)
      return write_shrunk(opts, header, steps, tries)
    end
    base = run_one(core, header, steps, out, "base")
    abort "sim shrink: the trace passes on #{core}; nothing to shrink" if base.nil? || base["status"] == "pass"
    target = violation_class(base["violation"])
    puts "sim shrink: #{steps.size} steps, target #{target.inspect}"
    tries = 0
    fails = lambda do |candidate|
      tries += 1
      r = run_one(core, header, candidate, out, "try")
      r && r["status"] == "fail" && violation_class(r["violation"]) == target
    end
    write_shrunk(opts, header, ddmin(steps, fails), tries)
  end

  def write_shrunk(opts, header, steps, tries)
    result = (header + steps).join("\n") + "\n"
    puts "sim shrink: #{steps.size} steps after #{tries} runs"
    if opts[:output]
      File.write(opts[:output], result)
      puts "wrote #{opts[:output]}"
    else
      print result
    end
  end

  # Zeller & Hildebrandt's ddmin over a list: the smallest subsequence for which `fails` holds.
  def ddmin(items, fails)
    n = 2
    while items.size >= 2
      chunk = (items.size.to_f / n).ceil
      subsets = items.each_slice(chunk).to_a
      reduced = false
      subsets.each_with_index do |_, i|
        complement = subsets.each_with_index.reject { |_, j| j == i }.flat_map(&:first)
        next unless fails.call(complement)

        items = complement
        n = [n - 1, 2].max
        reduced = true
        break
      end
      next if reduced
      break if n >= items.size

      n = [n * 2, items.size].min
    end
    items
  end
end

if $PROGRAM_NAME == __FILE__
  command = ARGV.shift
  opts = { profile: "mixed", seeds: (1..50).to_a, steps: nil, cores: Sim::ALL_CORES.dup,
           jobs: Jobs.cap([Etc.nprocessors, 8].min) }
  parser = OptionParser.new do |o|
    o.banner = "usage: ruby scripts/sim.rb sweep|regress|replay TRACE|shrink TRACE [options]"
    o.on("--profile NAME", "a profile, or `all` (#{SimGen.profile_names.join(', ')})") { |v| opts[:profile] = v }
    o.on("--seeds RANGE", "e.g. 1..200") { |v| opts[:seeds] = Sim.parse_seeds(v) }
    o.on("--steps N", Integer) { |v| opts[:steps] = v }
    o.on("--cores LIST", "comma-separated subset of go,rust,ts") { |v| opts[:cores] = v.split(",") }
    o.on("--core NAME", "the core to shrink against, or two (go,rust) to shrink their disagreement") { |v| opts[:core] = v }
    o.on("--jobs N", Integer, "runner processes per core") { |v| opts[:jobs] = v }
    o.on("--out DIR", "results directory") { |v| opts[:out] = v }
    o.on("-o FILE", "shrink: write the minimal trace here") { |v| opts[:output] = v }
    o.on("--check-images", "sweep: decode every crash image with spec/fileformat/verify.rb too") { opts[:images] = true }
  end
  parser.parse!
  bad = opts[:cores] - Sim::ALL_CORES
  abort "sim: unknown core(s) #{bad.join(', ')}" unless bad.empty?
  case command
  when "sweep" then Sim.sweep(opts)
  when "regress" then Sim.regress(opts)
  when "replay" then Sim.replay(opts, ARGV.shift || abort(parser.banner))
  when "shrink" then Sim.shrink(opts, ARGV.shift || abort(parser.banner))
  else abort parser.banner
  end
end
