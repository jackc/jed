#!/usr/bin/env ruby
# frozen_string_literal: true

# Explicit opt-in: run the same SQL histories through the Go process actor and the Ruby one, each
# creating a file at the default page size, and compare the two files page for page up to the newest
# meta's page count (physical preallocation past it is slack). Every commit's tree edits, deferral,
# catalog-tree puts, migration and reclamation must leave byte-identical files (CLAUDE.md §8).
# synchronous = off is left out: its time-based flush (validated-cow.md §4.1) batches by wall clock.
# Needs the Go actor: `mise run ruby-native:process:build`. usage: go_byte_parity.rb [scenario...]
require 'open3'
require 'tmpdir'

ROOT = File.expand_path('../../..', __dir__)
GO = [ENV.fetch('JED_GO_PROCESS_ACTOR', File.join(ROOT, 'impl/go/process_actor'))].freeze
RUBY = [RbConfig.ruby, File.join(ROOT, 'impl/ruby-native/bin/process_actor.rb')].freeze
PAGE = 8192

def run_actor(command, path, statements, extra)
  Open3.popen3(*command, 'create', path, '5000', *extra) do |stdin, stdout, stderr, wait|
    line = stdout.gets
    raise "#{command.last}: #{line.inspect} #{stderr.read}" unless line&.start_with?('READY')

    statements.each do |sql|
      stdin.puts "EXEC\t#{sql.unpack1('H*')}"
      reply = stdout.gets
      next if reply&.start_with?('OK')

      parts = reply.to_s.chomp.split("\t")
      raise "#{File.basename(command.last)}: #{sql[0, 80]}: #{parts[1]} #{[parts[2].to_s].pack('H*')}"
    end
    stdin.puts 'CLOSE'
    stdin.close
    stdout.read
    wait.value
  end
end

def newest_page_count(image)
  [0, 1].map { |slot| image.byteslice(slot * PAGE, 32) }
        .max_by { |meta| meta.byteslice(12, 8).unpack1('Q>') }
        .byteslice(24, 4).unpack1('N')
end

# Histories that exercise format v56's catalog tree (multi-level catalogs, state-entry puts, drops,
# the migration page) beside v53 deferral and v54 leaf regions. A statement that
# changes nothing a page holds (setval to the current value) is left out: the Ruby engine commits
# only when its exported state changed, where the supported cores commit every write statement.
SCENARIOS = {
  'many_tables' => lambda {
    s = (0...150).map { |i| format('CREATE TABLE t%03d (id i32 PRIMARY KEY, a text, c%03d i64)', i, i) }
    s += (0...150).step(7).map { |i| format("INSERT INTO t%03d VALUES (1, 'x', 2), (2, 'y', 3)", i) }
    s << "UPDATE t007 SET a = 'z' WHERE id = 1"
    s += (10...40).map { |i| format('DROP TABLE t%03d', i) }
    s << 'CREATE INDEX t070_a ON t070 (a)'
    s << 'ANALYZE t070'
    s << "INSERT INTO t070 VALUES (3, 'q', 4)"
    s << 'CREATE VIEW v1 AS SELECT id FROM t070'
    s << 'CREATE SEQUENCE sq'
    s << "SELECT setval('sq', 5)"
    s += (40...60).map { |i| format('DROP TABLE t%03d', i) }
    s + (200...230).map { |i| format('CREATE TABLE t%03d (id i32 PRIMARY KEY, d%03d text)', i, i) }
  },
  'deep_table' => lambda {
    s = ['CREATE TABLE big (id i32 PRIMARY KEY, v text)']
    s += (0...40).map { |b| "INSERT INTO big SELECT g, 'value-' || g::text FROM generate_series(#{b * 500 + 1}, #{b * 500 + 500}) g" }
    s += (1..60).map { |i| "UPDATE big SET v = 'edited-#{i}' WHERE id = #{i * 311}" }
    s << 'DELETE FROM big WHERE id > 15000'
    s += (1..30).map { |i| "UPDATE big SET v = 'again-#{i}' WHERE id = #{i * 97}" }
    s += (0...120).map { |i| format('CREATE TABLE s%03d (id i32 PRIMARY KEY, k%03d i64)', i, i) }
    s += (1..40).map { |i| "UPDATE big SET v = 'third-#{i}' WHERE id = #{i * 53}" }
    s += (0...120).step(3).map { |i| format('INSERT INTO s%03d VALUES (%d, %d)', i, i, i) }
    s += (0...60).map { |i| format('DROP TABLE s%03d', i) }
    s + (1..20).map { |i| "UPDATE big SET v = 'fourth-#{i}' WHERE id = #{i * 41}" }
  },
  # large-values.md §15.2: a root leaf's rows keep their overflow chains when a later commit
  # rewrites the leaf.
  'root_leaf_chains' => lambda {
    ['CREATE TABLE u (id i64 PRIMARY KEY, body text)',
     "INSERT INTO u SELECT g, (SELECT string_agg(md5((g * 1000 + k)::text), '') FROM generate_series(1, 200) k) FROM generate_series(1, 10) g",
     'DELETE FROM u WHERE id > 5',
     "INSERT INTO u VALUES (20, 'short')",
     "UPDATE u SET body = 'edited' WHERE id = 2",
     'DELETE FROM u WHERE id = 3']
  },
  'catalog_deep' => lambda {
    s = (0...400).map { |i| format('CREATE TABLE wide_table_name_%03d (id i32 PRIMARY KEY, a_long_column_name text, another_long_column_%03d i64, third_column_with_a_name_%03d text)', i, i, i) }
    s += (0...400).step(5).map { |i| format("INSERT INTO wide_table_name_%03d VALUES (1, 'x', 2, 'y')", i) }
    s += (0...400).step(2).map { |i| format('DROP TABLE wide_table_name_%03d', i) }
    s += (1...400).step(10).map { |i| format("INSERT INTO wide_table_name_%03d VALUES (7, 'q', 8, 'r')", i) }
    s += (1...400).step(10).map { |i| format("UPDATE wide_table_name_%03d SET a_long_column_name = 'u' WHERE id = 7", i) }
    s += (1...200).step(2).map { |i| format('DROP TABLE wide_table_name_%03d', i) }
    s += (201...400).step(20).map { |i| format('DELETE FROM wide_table_name_%03d', i) }
    s + (0...50).map { |i| format('CREATE TABLE late_%03d (id i32 PRIMARY KEY)', i) }
  }
}.freeze

abort "no Go actor at #{GO.first}; run mise run ruby-native:process:build" unless File.executable?(GO.first)
failed = false
(ARGV.empty? ? SCENARIOS.keys : ARGV).each do |name|
  Dir.mktmpdir('ruby-native-go-parity') do |dir|
    statements = SCENARIOS.fetch(name).call
    go_path = File.join(dir, 'go.jed')
    ruby_path = File.join(dir, 'ruby.jed')
    run_actor(GO, go_path, statements, [])
    run_actor(RUBY, ruby_path, statements, [])
    a = File.binread(go_path)
    b = File.binread(ruby_path)
    count = [newest_page_count(a), newest_page_count(b)].max
    a = a.byteslice(0, count * PAGE).ljust(count * PAGE, "\0")
    b = b.byteslice(0, count * PAGE).ljust(count * PAGE, "\0")
    if a == b
      puts "#{name}: #{statements.length} statements, #{count} pages identical"
    else
      failed = true
      differ = (0...count).reject { |page| a.byteslice(page * PAGE, PAGE) == b.byteslice(page * PAGE, PAGE) }
      puts "#{name}: pages differ: #{differ.first(20).inspect}"
    end
  end
end
exit(failed ? 1 : 0)
