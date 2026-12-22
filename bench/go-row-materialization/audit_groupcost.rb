# frozen_string_literal: true

# Reuse the audited statement limit and cursor drain in both private builds.
require_relative "audit_trace"

edit("bench/go/internal/bench/runner.go") do |s|
  s.sub!("AuditLimits(b.Name)", 'AuditLimits(os.Getenv("JED_AUDIT_LIMIT"))') or abort "missing limit hook"
  s
end

cases = %w[control_gorder_top full_scan_group_hash_many control_gorder_unordered
           control_ghaving_rank control_ghaving_scalar control_gkeys_rank control_gtext_sum
           control_reuse_three control_mixed_order full_scan_typed_project]
iterations(cases, 3, 12)
unpack("31ca779f54cfb87e4960bac01b6e65da29c4ff93", "impl/go")
build("before")
File.rename(File.join(WORK, "impl/go"), File.join(WORK, "baseline-go"))
unpack(HEAD_REV, "impl/go")
build("after")

expected = nil
6.times do |i|
  labels = i.even? ? %w[before after] : %w[after before]
  {"default" => "", "ceiling" => "limited_cost"}.each do |setting, limit|
    labels.each do |label|
      result = bench(label, "#{setting}-#{label}-#{i}", cases, "JED_AUDIT_LIMIT" => limit)
      expected ||= result
      abort "checksum or row count mismatch" unless result == expected
    end
    Tasks.sh("mise", "run", "bench:diff", File.join(OUT, "#{setting}-after-#{i}"),
      File.join(OUT, "#{setting}-before-#{i}"))
  end
end
