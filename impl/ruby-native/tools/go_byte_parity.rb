#!/usr/bin/env ruby
# frozen_string_literal: true

# Explicit opt-in: run the same SQL histories through the Go process actor and the Ruby one, each
# creating a file at the default page size, and compare the two files after every statement, page for
# page up to the newest meta's page count (physical preallocation past it is slack). Every commit's tree edits, deferral,
# catalog-tree puts, migration and reclamation must leave byte-identical files (CLAUDE.md §8).
# synchronous = off is left out: its time-based flush (validated-cow.md §4.1) batches by wall clock.
# Needs the Go actor: `mise run ruby-native:process:build`.
# usage: go_byte_parity.rb [scenario...] | go_byte_parity.rb corpus [path-substring...] | go_byte_parity.rb random|alter [first-seed [last-seed]]
# `corpus` runs the statements of the conformance files instead, each in a session of its own, and
# compares each one's SQLSTATE and the file it leaves. It leaves out files that load a host extension,
# time zones or collations. `random` runs seeded histories (write_histories.rb) on small pages, where trees
# are deep and long values spill, and reopens the files every REOPEN_EVERY statements. `alter` does the
# same with ALTER TABLE statements of several actions (alter_histories.rb).
require 'digest'
require 'open3'
require 'fileutils'
require 'tmpdir'
require_relative '../lib/jed_native'
require_relative 'write_histories'
require_relative 'alter_histories'

ROOT = File.expand_path('../../..', __dir__)
GO = [ENV.fetch('JED_GO_PROCESS_ACTOR', File.join(ROOT, 'impl/go/process_actor'))].freeze
RUBY = [RbConfig.ruby, File.join(ROOT, 'impl/ruby-native/bin/process_actor.rb')].freeze
REOPEN_EVERY = 25
PAGE_SIZES = [256, 512, 1024, 4096].freeze

# The digest of each live page after each statement.
def run_actor(command, path, statements, action: 'create', errors: false)
  images = []
  Open3.popen3(*command, action, path, '5000') do |stdin, stdout, stderr, wait|
    line = stdout.gets
    raise "#{command.last}: #{line.inspect} #{stderr.read}" unless line&.start_with?('READY')

    statements.each do |sql|
      stdin.puts "EXEC\t#{sql.unpack1('H*')}"
      reply = stdout.gets
      parts = reply.to_s.chomp.split("\t")
      if parts[0] == 'OK' || errors && parts[1]
        images << (errors ? [parts[0] == 'OK' ? '' : parts[1], *live_pages(path)] : live_pages(path))
        next
      end

      raise "#{File.basename(command.last)}: #{sql[0, 80]}: #{parts[1]} #{[parts[2].to_s].pack('H*')}"
    end
    stdin.puts 'CLOSE'
    stdin.close
    stdout.read
    wait.value
  end
  images
end

def live_pages(path)
  image = File.binread(path)
  size = image.byteslice(8, 4).unpack1('N')
  Array.new(newest_page_count(image, size)) { |page| Digest::MD5.digest(image.byteslice(page * size, size) || '') }
end

def newest_page_count(image, size)
  [0, 1].map { |slot| image.byteslice(slot * size, 32) }
        .max_by { |meta| meta.byteslice(12, 8).unpack1('Q>') }
        .byteslice(24, 4).unpack1('N')
end

# Histories that exercise format v56's catalog tree (multi-level catalogs, state-entry puts, drops,
# the migration page) beside v53 deferral and v54 leaf regions.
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
  # Statement edit orders over ordered indexes: DELETE runs, re-keys, ON CONFLICT, MERGE and cascades.
  'indexes' => lambda {
    s = ['CREATE TABLE p (id i64 PRIMARY KEY, a i64, b text)',
         'CREATE INDEX p_a ON p (a)', 'CREATE UNIQUE INDEX p_b ON p (b)',
         "INSERT INTO p SELECT g, g * 7919 % 1000, 'b' || g::text FROM generate_series(1, 8192) g",
         'CREATE TABLE c (id i64 PRIMARY KEY, p i64 REFERENCES p (id) ON DELETE CASCADE)',
         'CREATE INDEX c_p ON c (p)',
         'INSERT INTO c SELECT g, g % 4000 + 1 FROM generate_series(1, 6000) g']
    s += (1..40).map { |i| "UPDATE p SET a = a + #{i} WHERE id % 97 = #{i}" }
    s << 'UPDATE p SET id = id + 10000 WHERE id > 4000 AND id % 3 = 0'
    s << 'UPDATE p SET id = -id, a = a + 1 WHERE id > 12000'
    # An assigned key moves the row even when it stays the same.
    s << 'UPDATE p SET id = id WHERE id % 5 = 1'
    s << 'DELETE FROM p WHERE id BETWEEN 100 AND 3500 AND id % 1024 <> 0'
    s += (1..30).map { |i| "INSERT INTO p VALUES (#{20_000 + i * 13}, #{i}, 'n#{i}')" }
    s << "INSERT INTO p SELECT g, g, 'c' || g::text FROM generate_series(3400, 3700) g ON CONFLICT (id) DO UPDATE SET a = excluded.a + 5"
    s << 'DELETE FROM c WHERE p <= 60'
    s << "INSERT INTO p SELECT g, g, 'd' || g::text FROM generate_series(1, 60) g ON CONFLICT (id) DO UPDATE SET id = p.id + 50000, a = 3"
    s << 'MERGE INTO p USING (SELECT g AS k FROM generate_series(3300, 3900) g) AS s ON p.id = s.k ' \
         "WHEN MATCHED AND s.k % 3 = 0 THEN DELETE WHEN MATCHED AND s.k % 3 = 1 THEN UPDATE SET a = p.a * 2, b = 'm' || s.k::text " \
         "WHEN NOT MATCHED THEN INSERT VALUES (s.k, s.k, 'i' || s.k::text)"
    s << 'DELETE FROM p WHERE a > 200'
    s << 'DELETE FROM p'
    s << "INSERT INTO p VALUES (1, 1, 'last'), (2, 2, 'two')"
  },
  # GIN runs: batch INSERT, UPDATE and DELETE windows, single postings and tail fill (gin.md §5).
  'gin' => lambda {
    s = ['CREATE TABLE g (id i64 PRIMARY KEY, tags i64[], doc jsonb)',
         'CREATE INDEX g_tags ON g USING gin (tags)', 'CREATE INDEX g_doc ON g USING gin (doc)',
         "INSERT INTO g SELECT n, ARRAY[n % 11, n % 503, n], jsonb_build_object('k', n % 13, 't', 'v' || (n % 40)::text) FROM generate_series(1, 4000) n"]
    s += (1..40).map { |i| "UPDATE g SET tags = ARRAY[#{i}, 5000 + #{i}] WHERE id = #{i * 91}" }
    s << 'UPDATE g SET tags = tags || 77::i64 WHERE id % 5 = 0'
    s << 'UPDATE g SET id = id + 9000 WHERE id % 17 = 0'
    s << 'DELETE FROM g WHERE id % 3 = 1'
    s += (1..40).map { |i| "INSERT INTO g VALUES (#{30_000 - i}, ARRAY[3, #{i}], '{\"k\": 3}')" }
    s += (1..30).map { |i| "DELETE FROM g WHERE id = #{i * 9}" }
    s << "INSERT INTO g SELECT n, ARRAY[8, n], NULL FROM generate_series(1, 200) n ON CONFLICT (id) DO UPDATE SET tags = ARRAY[8]"
    s << 'DELETE FROM g WHERE id < 6000'
    s << "INSERT INTO g VALUES (5, '{}', '{}'), (6, NULL, NULL), (7, '{NULL}', '[]')"
  },
  'gist' => lambda {
    s = ['CREATE TABLE r (id i64 PRIMARY KEY, room i32, span i32range)',
         'CREATE INDEX r_span ON r USING gist (span)', 'CREATE INDEX r_both ON r USING gist (room, span)',
         'INSERT INTO r SELECT g, (g % 9)::i32, i32range((g * 37 % 5000)::i32, (g * 37 % 5000 + g % 20 + 1)::i32) FROM generate_series(1, 1500) g']
    s += (1..60).map { |i| "UPDATE r SET span = i32range(#{i}, #{i * 3 + 5}) WHERE id = #{i * 23}" }
    s << 'UPDATE r SET id = id + 5000 WHERE id % 50 = 0'
    s += (1..60).map { |i| "INSERT INTO r VALUES (#{8000 + i}, #{i % 4}, i32range(#{i * 11}, #{i * 11 + 4}))" }
    s << 'DELETE FROM r WHERE id % 4 <> 0'
    s << 'DELETE FROM r WHERE room < 5'
    s << 'DELETE FROM r'
    s << "INSERT INTO r VALUES (1, 1, '[1,4)'), (2, 1, 'empty'), (3, 2, NULL)"
  },
  # Rows without a primary key are stored under a counter (format.md *Table key*).
  'no_key' => lambda {
    s = ['CREATE TABLE n (a i64, b text)', "INSERT INTO n VALUES (1, 'x')", 'CREATE INDEX n_a ON n (a)',
         "INSERT INTO n SELECT g, 'v' || g::text FROM generate_series(1, 3000) g"]
    s += (1..30).map { |i| "UPDATE n SET a = a + 1, b = 'u#{i}' WHERE a = #{i * 71}" }
    s << 'DELETE FROM n WHERE a % 7 <> 0'
    s << "INSERT INTO n VALUES (9, 'y'), (10, 'z')"
    s << 'CREATE TABLE m AS SELECT a, b FROM n WHERE a < 500'
    s << "INSERT INTO m VALUES (4, 'after')"
    s << 'TRUNCATE n'
    s << "INSERT INTO n VALUES (5, 'fresh')"
    s << 'CREATE MATERIALIZED VIEW mv AS SELECT a FROM m'
    s << 'REFRESH MATERIALIZED VIEW mv'
    s << 'CREATE TABLE k (id i64 PRIMARY KEY, v text)'
    s << "INSERT INTO k VALUES (9, 'nine'), (4, 'four'), (7, 'seven')"
    s << 'ALTER TABLE k DROP PRIMARY KEY'
    s << "INSERT INTO k VALUES (1, 'one')"
  },
  # No index reads a virtual column, so a new type for one leaves the trees of the indexes alone.
  'virtual_retype' => lambda {
    ['CREATE TABLE v (a text UNIQUE, b i32, c i32, CONSTRAINT v_b CHECK (b > 0))', 'CREATE INDEX v_c ON v (c)',
     "INSERT INTO v SELECT 'k' || g::text, g, g % 7 FROM generate_series(1, 900) g",
     "ALTER TABLE v ADD COLUMN f text GENERATED ALWAYS AS (a || 'x') VIRTUAL", 'ALTER TABLE v ALTER f TYPE varchar(6)',
     'ALTER TABLE v DROP COLUMN b CASCADE, ALTER f TYPE text', 'ALTER TABLE v ALTER f TYPE varchar(9), ALTER c TYPE i64']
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

# The statements of each conformance file that uses no loaded environment.
def corpus_scenarios(substrings)
  root = File.join(ROOT, 'spec/conformance/suites')
  Dir[File.join(root, '**/*.test')].sort.filter_map do |path|
    name = path.delete_prefix("#{root}/")
    text = File.read(path)
    next if text.match?(/^#\s*(load-|fixture|attach|seed)/) || !(substrings.empty? || substrings.any? { |part| name.include?(part) })
    statements = text.split(/\n{2,}/).filter_map do |record|
      # Unbounded, a statement the file runs under a cost ceiling need not end.
      next if record.match?(/^#\s*max_cost:/)
      lines = record.lines.map(&:chomp).reject { |line| line.start_with?('#') }.drop_while { |line| !line.start_with?('statement ', 'query ') }
      sql = lines.drop(1).take_while { |line| line != '----' }.join("\n")
      sql unless sql.empty? || sql.match?(/\$\d/) || sql.match?(/\A\s*(select|with|explain|values|table)\b/i) && !sql.match?(/\b(nextval|setval|into|insert|update|delete|merge)\b/i)
    end
    [name, -> { statements }] unless statements.empty?
  end.to_h
end

def random_scenarios(histories, first = 1, last = first.to_i + 19)
  (first.to_i..last.to_i).to_h { |seed| ["seed #{seed}", -> { histories.statements(seed) }] }
end

# Both files start as copies of one empty file, since the actors create files at the default page size only.
def run_reopened(command, path, statements, page_size)
  unless File.exist?(base = File.join(File.dirname(path), 'base.jed'))
    JedNative.create(base, page_size: page_size).close
  end
  FileUtils.cp(base, path)
  statements.each_slice(REOPEN_EVERY).flat_map { |part| run_actor(command, path, part, action: 'open', errors: true) }
end

abort "no Go actor at #{GO.first}; run mise run ruby-native:process:build" unless File.executable?(GO.first)
failed = false
mode = ARGV.first if %w[corpus random alter].include?(ARGV.first)
scenarios = case mode
            when 'corpus' then corpus_scenarios(ARGV.drop(1))
            when 'random' then random_scenarios(WriteHistory, *ARGV.drop(1))
            when 'alter' then random_scenarios(AlterHistory, *ARGV.drop(1))
            else SCENARIOS
            end
(mode || ARGV.empty? ? scenarios.keys : ARGV).each do |name|
  Dir.mktmpdir('ruby-native-go-parity') do |dir|
    statements = scenarios.fetch(name).call
    go, ruby = [GO, RUBY].map do |command|
      path = File.join(dir, "#{command.equal?(GO) ? 'go' : 'ruby'}.jed")
      %w[random alter].include?(mode) ? run_reopened(command, path, statements, PAGE_SIZES[name[/\d+/].to_i % PAGE_SIZES.length]) : run_actor(command, path, statements, errors: !mode.nil?)
    end
    if (at = go.each_index.find { |index| go[index] != ruby[index] })
      failed = true
      pages = (0...[go[at].length, ruby[at].length].max).reject { |page| go[at][page] == ruby[at][page] }
      what = mode && go[at][0] != ruby[at]&.first ? "the outcomes #{go[at][0].inspect} and #{ruby[at]&.first.inspect}" : "pages #{pages.map { |page| mode ? page - 1 : page }.first(16).inspect}"
      puts "#{name}: after statement #{at + 1} #{what} differ: #{statements[at][0, 160]}"
    else
      puts "#{name}: identical after each of #{statements.length} statements, up to #{go.map(&:length).max} pages"
    end
  rescue RuntimeError => error # an actor that aborted, or cannot open its file again
    failed = true
    puts "#{name}: #{error.message.lines.first.chomp}"
  end
end
exit(failed ? 1 : 0)
