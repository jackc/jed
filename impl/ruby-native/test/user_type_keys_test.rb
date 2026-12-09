# frozen_string_literal: true

# The enum sort-key pin and enum key bytes (spec/encoding/enum.toml) and the jsonb order-preserving
# key (spec/encoding/jsonb.toml), checked against the shared vectors.
require 'toml-rb'
require_relative '../lib/jed_native'

root = File.expand_path('../../..', __dir__)
unhex = ->(hex) { hex && [hex].pack('H*') }

enum = TomlRB.load_file(File.join(root, 'spec/encoding/enum.toml'))
enum.fetch('key_between').each do |group|
  group.fetch('cases').each do |entry|
    got = JedNative::EnumKeys.between(unhex.(entry['lo']), unhex.(entry['hi'])).unpack1('H*')
    raise "enum key_between mismatch: #{entry.inspect} got #{got}" unless got == entry.fetch('key')
  end
end
enum.fetch('create').each do |entry|
  type = JedNative::EnumType.create('e', (1..entry.fetch('labels')).map { |i| "l#{i}" })
  keys = type.labels.map { |_, key| key.unpack1('H*') }
  raise "enum create keys mismatch: #{entry.inspect}" if entry['keys'] && keys != entry['keys']
  raise "enum create first keys mismatch: #{entry.inspect}" if entry['first'] && keys.first(entry['first'].size) != entry['first']
  raise "enum create last keys mismatch: #{entry.inspect}" if entry['last'] && keys.last(entry['last'].size) != entry['last']
end

db = JedNative.memory
engine = db.engine
codec = engine.send(:statistics_codec)
enum.fetch('bare').each do |group|
  group.fetch('cases').each do |entry|
    key = unhex.(entry.fetch('sort_key'))
    codec.set_types([{ name: 'e', labels: [['x', key]] }])
    got = codec.key_body('e', 'x').unpack1('H*')
    raise "enum key body mismatch: #{entry.inspect} got #{got}" unless got == entry.fetch('bytes')
  end
end

cases = File.read(File.join(root, 'spec/encoding/jsonb.toml')).scan(/^doc = '(.*)'\nkey = "([0-9a-f]*)"/)
raise 'no jsonb key vectors' if cases.empty?
cases.each do |doc, hex|
  node = engine.send(:statistics_value, 'jsonb', engine.cast_value(doc, 'jsonb'))
  got = codec.jsonb_order_key(node).unpack1('H*')
  raise "jsonb key mismatch: #{doc} want #{hex} got #{got}" unless got == hex
end
db.close
puts 'user type key vectors ok'
