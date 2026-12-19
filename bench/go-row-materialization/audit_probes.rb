# frozen_string_literal: true

# The counter map is private to a single-session build.
def probes(sites)
  sites.each do |file, probes|
    edit("impl/go/#{file}.go") do |s|
      probes.each do |fn, value|
        key, amount = Array(value)
        pattern = /^func .*?#{Regexp.escape(fn)}\(.*\{\n/
        abort "probe #{fn}" unless s.scan(pattern).size == 1
        s.sub!(pattern) { |match| match + "AuditCounts[\"#{key}\"] += #{amount || 1}\n" }
      end
      s
    end
  end
end

def trace(names, expected, per_query:)
  edit("impl/go/typed_batch.go") { |s| s + "\nvar AuditCounts = map[string]int{}\n" }
  edit("bench/go/internal/bench/runner.go") do |s|
    insert(s, /"runtime"/, %Q("encoding/json"\njed "github.com/jackc/jed/impl/go"))
    insert(s, /measure := os.Getenv/, "clear(jed.AuditCounts)")
    insert(s, /\/\/ Write kinds: the checksum/, <<~GO)
      if #{per_query} {
        for k,v := range jed.AuditCounts {
          if v % b.Iterations != 0 { panic(k) }
          jed.AuditCounts[k] = v / b.Iterations
        }
      }
      counts,err := json.Marshal(jed.AuditCounts)
      if err != nil {panic(err)}
      if err := os.WriteFile(os.Getenv("TRACE_DIR")+"/"+b.Name+".json", counts, 0600); err != nil {panic(err)}
    GO
  end
  build("trace")
  actual = bench("trace", "trace", names, "TRACE_DIR" => OUT)
  abort "trace checksum or row count mismatch" unless actual == expected
end
