# frozen_string_literal: true
require_relative '../../../scripts/lib/bundle_setup'
require 'toml-rb'
require_relative '../lib/jed_native'

vectors = TomlRB.load_file(File.expand_path('../../../spec/cost/memory_sizes.toml', __dir__)).fetch('vector')
vectors.each do |vector|
  JedNative.memory do |database|
    database = database.session
    (vector['setup'] || []).each { |sql| database.execute(sql) }
    result = database.query(vector.fetch('sql'))
    bytes = if vector['measure'] == 'row'
      JedNative::LogicalMemory.row_bytes(result.rows.fetch(0), result.column_types)
    else
      JedNative::LogicalMemory.value_bytes(result.rows.fetch(0).fetch(0), result.column_types.fetch(0))
    end
    raise "#{vector['sql']}: expected #{vector['bytes']} logical bytes, got #{bytes}" unless bytes == vector['bytes']
  end
end
# A mask hides the payload of a column that is never read, not of a slot appended past it.
engine = JedNative::Engine.new
whole, masked = [nil, [true, false]].map { |mask| engine.query_memory_row_bytes(%w[ab cde fghi], nil, mask) }
raise "a masked row holds #{masked} of #{whole} bytes" unless masked == whole - 3
puts "ruby-native logical memory: #{vectors.length} shared vectors passed"
