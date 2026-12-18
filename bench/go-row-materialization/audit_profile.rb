# frozen_string_literal: true

# Collect CPU samples only inside the measured loop. Use a separate run
# with full allocation sampling, subtracting a snapshot taken after warmup.
edit("bench/go/internal/bench/runner.go") do |s|
  insert(s, /"runtime"/, '"runtime/pprof"')
  insert(s, /^func Run\(/, <<~GO)
    func init() {
      if os.Getenv("MODE") == "mem" { runtime.MemProfileRate = 1 }
    }

    func snapshot(path string) {
      runtime.GC()
      runtime.GC()
      f, err := os.Create(path)
      if err != nil { panic(err) }
      defer f.Close()
      if err := pprof.Lookup("allocs").WriteTo(f, 0); err != nil { panic(err) }
    }
  GO
  insert(s, /measure := os.Getenv/, <<~GO)
    label := os.Getenv("PROFILE")
    cpu := os.Getenv("MODE") == "cpu"
    if cpu {
      f, err := os.Create(label+".prof")
      if err != nil { panic(err) }
      defer f.Close()
      if err := pprof.StartCPUProfile(f); err != nil { panic(err) }
    } else { snapshot(label+".base") }
  GO
  insert(s, /if measure \{\s*runtime.ReadMemStats\(&after\)/,
    'if cpu { pprof.StopCPUProfile() } else { snapshot(label+".prof") }')
end
unpack(BASE_REV, "impl/go")
build("before")
unpack(HEAD_REV, "impl/go")
build("after")
PAIR.each do |name|
  {"cpu" => 3400, "mem" => 80}.each do |mode, count|
    iterations(PAIR, 20, count)
    expected = nil
    %w[before after].each do |label|
      run = "#{name}-#{mode}-#{label}"
      path = File.join(OUT, run)
      result = bench(label, run, [name], "MODE" => mode, "PROFILE" => path)
      expected ||= result
      abort "profile mismatch" unless expected == result
      options = mode == "cpu" ? [] : ["-alloc_space", "-unit=bytes", "-base", "#{path}.base"]
      Tasks.sh("go", "tool", "pprof", "-top", "-nodefraction=0", "-output=#{path}.txt",
        *options, File.join(WORK, label), "#{path}.prof")
    end
  end
end
