# frozen_string_literal: true

require_relative "setup"

puts "Bank and issue tracker are generated locally. Smoke includes synthetic taxi rows."
Workloads::Taxi::COUNTS.each_key do |scale|
  dir = Workloads::Taxi.source(scale)
  if File.file?("#{dir}/source.json")
    info = JSON.parse(File.read("#{dir}/source.json"))
    puts "Taxi #{scale}: #{info.fetch('rows')} trips in #{dir} (#{File.size("#{dir}/taxi.csv")} bytes)"
    puts "  #{info.fetch('source')}"
    Workloads::Taxi.check(dir).each { |file, hash| puts "  #{file}: #{hash}" }
  else
    puts "Taxi #{scale}: absent. Use mise run bench:workloads:fetch taxi --scale #{scale}"
  end
end
