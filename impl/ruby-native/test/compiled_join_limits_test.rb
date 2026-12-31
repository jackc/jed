# frozen_string_literal: true

require_relative 'compiled_joins_test'

# The queries of compiled_joins_test.rb under limits, which take the longest of all host tests. Processes share
# them, so that they stay within a file's deadline on a busy machine.
PARTS = 2
workers = %i[memory file].product((0...PARTS).to_a).map do |store, part|
  fork { NativeCompiledJoinsTests.limits_fall_where_they_did(store, part, PARTS) }
end
raise 'a limit fell elsewhere' unless workers.map { |pid| Process.wait2(pid).last.success? }.all?
puts 'ruby-native compiled joins: ceilings, memory limits and spilling passed'
