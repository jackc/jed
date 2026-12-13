# frozen_string_literal: true

require 'toml-rb'
require_relative '../lib/jed_native'

root = File.expand_path('../../..', __dir__)
image = File.binread(File.join(root, 'spec/tz/fixtures/tzdata.jtz'))
data = JedNative::TimeZoneData.new(image)
raise 'timezone bundle round-trip changed bytes' unless data.bytes == image
cases = TomlRB.load_file(File.join(root, 'spec/tz/vectors/tzif.toml')).fetch('case')
cases.each do |entry|
  zone = JedNative::TimeZoneData.fixed(entry.fetch('zone')) || data.zones.fetch(entry.fetch('zone'))
  actual = zone.offset_at(entry.fetch('instant_micros').div(1_000_000))
  expected = entry.values_at('utoff_secs', 'abbrev', 'is_dst')
  raise "timezone vector failed: #{entry.inspect}; got #{actual.inspect}" unless actual == expected
end
environment = JedNative::Environment.new
loaded = environment.load_time_zone_data(image)
raise 'environment was mutated' unless environment.timezones.empty?
raise 'loaded timezone data missing' unless loaded.timezones.key?('America/New_York')
altered = image.dup
altered.setbyte(-1, altered.getbyte(-1) ^ 1)
begin
  JedNative::TimeZoneData.new(altered)
  raise 'corrupted timezone bundle accepted'
rescue JedNative::Error => error
  raise unless error.sqlstate == 'XX001'
end
# Format 32 pins the requested spelling even for aliases. A dependency
# mismatch suppresses just the index and is repairable by REINDEX.
def zone_error(code)
  yield
  raise "expected #{code}"
rescue JedNative::Error => error
  raise unless error.sqlstate == code
end

golden = File.binread(File.join(root, 'spec/fileformat/fixtures/timezone_index_table.jed'))
JedNative.memory(page_size: 256, environment: loaded) do |db|
  db.execute('CREATE TABLE t (id i32 PRIMARY KEY, ts timestamptz)')
  db.execute("CREATE INDEX t_zone_idx ON t ((ts AT TIME ZONE 'US/Eastern'), (ts AT TIME ZONE 'America/New_York')) WHERE ts IS NOT NULL")
  raise 'timezone index catalog bytes differ' unless db.to_image(page_size: 256, txid: 1) == golden
end
JedNative.from_image(golden) do |db|
  raise 'no timezone data required for base rows' unless db.query('SELECT count(*) FROM t').rows == [[0]]
  raise 'missing time zone data was not reported' unless db.integrity_check.skipped.map(&:reason) == ['missing_loaded_data']
  zone_error('XX002') { db.execute('INSERT INTO t VALUES (1, NULL)') }
  zone_error('22023') { db.execute('REINDEX INDEX t_zone_idx') }
  zone_error('XX002') { db.execute('INSERT INTO t VALUES (1, NULL)') }
  db.execute('DROP INDEX t_zone_idx')
  db.execute('INSERT INTO t VALUES (1, NULL)')
end

# A changed alias target invalidates a static dependency even when the
# canonical name still resolves to the expected version and checksum.
other = loaded.timezones.values.find { |zone| zone.checksum != loaded.timezones['US/Eastern'].checksum }
skewed = loaded.with(timezones: loaded.timezones.merge('US/Eastern' => other))
JedNative.from_image(golden, environment: skewed) do |db|
  zone_error('XX002') { db.execute("INSERT INTO t VALUES (1, '2024-01-01 00:00:00+00')") }
  db.execute('REINDEX INDEX t_zone_idx')
  db.execute("INSERT INTO t VALUES (1, '2024-01-01 00:00:00+00')")
  report = db.integrity_check
  raise 'reindexed static time zone check failed' unless report.ok? && report.skipped.empty?
end

# The UTC-only row may be written without loaded zones after adopting an
# empty environment. Adding a named zone invalidates that dynamic pin too.
dynamic = JedNative.memory(page_size: 1024) do |db|
  db.execute('CREATE TABLE t (id i32 PRIMARY KEY, ts timestamptz, zone text)')
  db.execute('CREATE INDEX t_dynamic ON t ((ts AT TIME ZONE zone))')
  db.to_image(page_size: 1024, txid: 1)
end
single = loaded.with(timezones: loaded.timezones.slice('America/New_York'))
JedNative.from_image(dynamic, environment: single) do |db|
  write = "INSERT INTO t VALUES (1, '2024-01-01 00:00:00+00', 'UTC')"
  zone_error('XX002') { db.execute(write) }
  writer = db.write_session
  begin
    writer.execute('REINDEX INDEX t_dynamic')
    writer.rollback
  ensure
    writer.close
  end
  zone_error('XX002') { db.execute(write) }
  db.execute('REINDEX INDEX t_dynamic')
  db.execute(write)
  raise 'reindexed dynamic time zone data skipped' unless db.integrity_check.skipped.empty?
end
puts "Ruby native timezone: #{cases.length} shared vectors, immutable environment, bundle checksum and byte round-trip pass"
