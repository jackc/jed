# frozen_string_literal: true

require_relative "audit_pprof"

unpack(BASE_REV, "impl/go")
build("before")
unpack(HEAD_REV, "impl/go")
build("after")
PAIR.each do |name|
  {"cpu" => 3400, "mem" => 80}.each do |mode, count|
    iterations(PAIR, 20, count)
    expected = nil
    %w[before after].each do |label|
      result = profile(label, name, mode)
      expected ||= result
      abort "profile mismatch" unless expected == result
    end
  end
end
