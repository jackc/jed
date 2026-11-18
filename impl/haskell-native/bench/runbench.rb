#!/usr/bin/env ruby
# Run each benchmark workload file on the Haskell, Go, and Rust conformance runners (in-memory),
# alternating cores per repeat, and print median wall-clock seconds per file plus the per-workload
# time net of the setup-only file.
require "open3"
S = "/tmp/claude-1000/-home-jack-dev-jed--claude-worktrees-experimental-cores-discussion-e29371/d3f207f5-0109-43df-98f1-9f3ea571dda7/scratchpad"
ROOT = "/home/jack/dev/jed/.claude/worktrees/experimental-cores-discussion-e29371"
HS = "#{ROOT}/impl/haskell-native/dist-newstyle/build/x86_64-linux/ghc-9.10.3/jed-haskell-0.1.0.0/x/jed-hs/build/jed-hs/jed-hs"
RUST = "#{ROOT}/impl/rust/target/release/conformance"
GO = "#{S}/goconf"
works = %w[setup point range secondary scan_agg group_by join sort]
repeats = (ARGV[0] || "3").to_i

def timed(cmd, env = {}, dir = ROOT)
  t0 = Process.clock_gettime(Process::CLOCK_MONOTONIC)
  out, st = Open3.capture2e(env, *cmd, chdir: dir)
  t = Process.clock_gettime(Process::CLOCK_MONOTONIC) - t0
  ok = st.success? && out !~ /FAIL|[1-9]\d* failed/
  abort "failed: #{cmd.join(' ')}\n#{out[-500..]}" unless ok
  t
end

def run(core, w)
  case core
  when "haskell" then timed([HS, "conformance", "#{S}/benchq/#{w}.test"])
  when "rust" then timed([RUST], { "JED_CONFORMANCE_FILTER" => "zz_hsbench/#{w}.test" })
  when "go"
    scratch = "#{S}/fake/spec/conformance/suites/scratch"
    Dir.glob("#{scratch}/*.test").each { |f| File.delete(f) }
    File.write("#{scratch}/x.test", File.read("#{S}/benchq/#{w}.test"))
    timed([GO], {}, "#{S}/fake")
  end
end

res = Hash.new { |h, k| h[k] = [] }
repeats.times do |i|
  cores = %w[haskell go rust].rotate(i)
  works.each { |w| cores.each { |c| res[[c, w]] << run(c, w) } }
end
med = ->(xs) { s = xs.sort; n = s.size; n.odd? ? s[n / 2] : (s[n / 2 - 1] + s[n / 2]) / 2 }
printf("%-10s %12s %12s %12s %10s %10s\n", "workload", "haskell s", "go s", "rust s", "hs/go", "hs/rust")
works.each do |w|
  m = %w[haskell go rust].map { |c| med.(res[[c, w]]) }
  net = w == "setup" ? m : m.zip(%w[haskell go rust].map { |c| med.(res[[c, "setup"]]) }).map { |a, b| [a - b, 0.0005].max }
  printf("%-10s %12.3f %12.3f %12.3f %10.1f %10.1f\n", w == "setup" ? w : w + "*", net[0], net[1], net[2], net[0] / net[1], net[0] / net[2])
end
puts "(* net of the setup-only file; median of #{repeats} alternating runs; wall clock incl. harness)"
