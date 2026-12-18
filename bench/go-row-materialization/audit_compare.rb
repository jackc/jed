# frozen_string_literal: true

# Change only the body of the comparison loop for the third binary.
iterations(PAIR, 20, 400)
file = "impl/go/typed_expr.go"
comparison = /^func \(x \*typedComparison\) eval\(.*?^\}/m
unpack(BASE_REV, "impl/go")
build("before")
original = File.read(File.join(WORK, file))[comparison] or abort "missing comparison"
unpack(HEAD_REV, "impl/go")
build("after")
edit(file) { |s| s.sub(comparison) { original } }
build("inline")
expected = nil
%w[before after inline].permutation.each_with_index do |order, i|
  order.each do |label|
    result = bench(label, "#{label}-#{i}", PAIR)
    expected ||= result
    abort "checksum or row count mismatch" unless expected == result
  end
  %w[after inline].each do |label|
    Tasks.sh("mise", "run", "bench:diff", File.join(OUT, "#{label}-#{i}"), File.join(OUT, "before-#{i}"))
  end
end
