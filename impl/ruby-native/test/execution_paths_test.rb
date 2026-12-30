# frozen_string_literal: true

require 'json'
require_relative '../lib/jed_native'

# The paths of a read's `stats` (api.md "Native execution paths"): what each
# reports, and that observing a run changes nothing about it.
module RubyExecutionPathsTest
  module_function

  VOCABULARY = JSON.parse(File.read(File.expand_path('../../../spec/design/execution-paths.json', __dir__))).freeze
  EVERY = 1024
  # Each read with an entry it must report: the path, its rows and, where they
  # are known, the rows it made.
  QUERIES = {
    'SELECT amount FROM t WHERE id=4' => [['scan/point', 1, 0], ['filter/row', 1, 0], ['project/row', 1, 1]],
    'SELECT amount FROM t WHERE id=4000' => [['scan/point', 0, 0], ['project/row', 0, 0]],
    'SELECT amount+1 FROM t WHERE id=4' => [['scan/point', 1, 0]],
    'SELECT amount FROM t WHERE id>=1000' => [['scan/range', 25, 0], ['project/row', 25, 25]],
    'SELECT amount FROM t ORDER BY id LIMIT 3' => [['scan/stream', 3, 0], ['project/row', 3, 3]],
    'SELECT count(*),sum(amount) FROM t WHERE amount>10' => [['filter/row', EVERY, 0], ['aggregate/row', EVERY - 10, -1]],
    'SELECT amount%3,count(*) FROM t GROUP BY amount%3' => [['group/row', EVERY, -1], ['project/row', 3, 3]],
    'SELECT k,amount FROM t WHERE k=3' => [['scan/index', 16, 0]],
    'SELECT id FROM t WHERE k=3' => [['scan/covering', 16, 16]],
    'SELECT id FROM t WHERE k=3 LIMIT 3' => [['scan/covering', 3, 3]],
    'SELECT amount FROM t ORDER BY k DESC LIMIT 3' => [['scan/index', 3, 0]],
    'SELECT count(*) FROM t WHERE k=3' => [['scan/covering', 16, 0], ['aggregate/row', 16, -1]],
    'SELECT max(amount) FROM t WHERE k=3' => [['scan/index', 16, 0]],
    'SELECT min(k) FROM t' => [['scan/covering', 1, 1]],
    'SELECT id FROM docs WHERE tags @> ARRAY[7] ORDER BY id' => [['scan/covering', 2, 2]],
    'SELECT amount FROM t ORDER BY amount DESC LIMIT 5' => [['sort/top-k', EVERY, -1]],
    'SELECT amount FROM t ORDER BY amount' => [['sort/full', EVERY, -1]],
    'SELECT DISTINCT amount%4 FROM t ORDER BY 1' => [['sort/full', EVERY, -1], ['project/row', EVERY, EVERY]],
    'SELECT a.id FROM t a JOIN t b ON a.amount=b.amount' => [['join/hash', EVERY, -1]],
    'SELECT a.id FROM small b JOIN t a ON a.id=b.n' => [['join/index', 5, -1]],
    'SELECT a.n FROM small a JOIN small b ON a.n+b.n=6' => [['join/nested', 5, -1]],
    'SELECT id FROM t a WHERE EXISTS (SELECT 1 FROM t b WHERE b.amount=a.id)' => [['join/hash', EVERY, -1]],
    'SELECT v FROM (SELECT amount+1 AS v FROM t WHERE amount>0 LIMIT 40) d WHERE v>0 LIMIT 20' =>
      [['scan/stream', 20, 0], ['filter/row', 40, 0], ['project/row', 40, 40]],
    'SELECT count(*) FROM t, unnest(ARRAY[t.id,t.k]) u' => [['aggregate/row', 2 * EVERY, -1]],
    'SELECT n FROM small WHERE n=(SELECT max(amount)/512 FROM t)' => [['aggregate/row', EVERY, -1], ['filter/row', 5, 0]],
    'SELECT 1+1' => [['project/row', 1, 1]],
    'SELECT 1 WHERE 2<1' => [['project/row', 0, 0]],
    'SELECT 1 WHERE uuidv4()::text=\'\'' => [['filter/row', 1, 0], ['project/row', 0, 0]],
    'WITH w AS MATERIALIZED (SELECT amount FROM t) SELECT sum(amount) FROM w' => [['scan/row', EVERY, 0], ['aggregate/row', EVERY, -1]]
  }.freeze

  def assert(value, message) = value || raise(message)

  def drained(session, statement)
    rows = session.query_prepared(statement)
    assert(rows.stats.paths.empty?, "paths before the end: #{rows.stats.paths}")
    [rows.to_a.map(&:to_a), rows.stats]
  end

  # Runs each read twice, so that the second goes by its kept plan.
  def observed(sessions, sql, expected)
    statement = sessions[:plain].prepare(sql)
    2.times do
      runs = sessions.transform_values { |session| drained(session, statement) }
      rows, plain = runs[:plain]
      runs.each do |name, (got, stats)|
        assert(got == rows && stats.actual_cost == plain.actual_cost && stats.complete, "#{sql} with #{name}: #{got} for #{stats.actual_cost}")
        assert(stats.plan.any? == %i[plan both].include?(name) && stats.paths.any? == %i[paths both].include?(name), "#{sql} with #{name}: #{stats}")
      end
      paths = runs[:both].last.paths
      assert(runs[:plan].last.plan == runs[:both].last.plan && runs[:paths].last.paths == paths, "#{sql}: the captures depend on each other")
      expected.each do |path, count, built|
        entry = paths.find { |candidate| candidate.path == path }
        assert(entry && entry.calls.positive? && entry.rows == count && entry.materialized_rows == built, "#{sql}: #{path} #{count} #{built} in #{paths}")
      end
      assert(paths.all? { |entry| VOCABULARY.include?(entry.path) }, "#{sql}: #{paths}")
    end
  end

  def snapshots(session)
    rows = session.query('SELECT sum(amount) FROM t')
    rows.next
    rows.close
    assert(rows.stats.paths.empty?, "closed early: #{rows.stats}")

    rows = session.query('SELECT sum(amount) FROM t')
    rows.to_a
    before = rows.stats
    before.paths.first.path = 'changed'
    assert(rows.stats.paths.first.path == 'scan/row' || rows.stats.paths.first.path == 'scan/stream', 'a snapshot is shared')

    session.max_cost = 1
    rows = session.query('SELECT sum(amount) FROM t')
    code = begin
      rows.to_a
    rescue JedNative::Error => e
      e.sqlstate
    end
    assert(code == '54P01' && rows.stats.paths.empty?, "stopped by the cost limit: #{code} #{rows.stats}")
  end

  def totals
    paths = JedNative::PathCapture.new
    paths.add('scan/row', 2, 3)
    paths.add('scan/row', JedNative::PathCapture::MAXIMUM, -1)
    paths.add('scan/row', 1, 4)
    assert(paths.entries.map(&:to_a) == [['scan/row', 3, JedNative::PathCapture::MAXIMUM, -1, -1]], "totals: #{paths.entries}")
    assert((JedNative::PathCapture::LABELS.keys - VOCABULARY).empty?, 'a label outside the vocabulary')
  end

  def fill(database)
    database.execute('CREATE TABLE t (id integer PRIMARY KEY, amount integer, k integer)')
    database.execute("INSERT INTO t SELECT g, g, g%64 FROM generate_series(1,#{EVERY}) g")
    database.execute('CREATE INDEX t_k ON t (k)')
    database.execute('CREATE TABLE docs (id bigint PRIMARY KEY, tags integer[])')
    database.execute("INSERT INTO docs SELECT g, ARRAY[g,g+1] FROM generate_series(1,#{EVERY}) g")
    database.execute('CREATE INDEX docs_gin ON docs USING gin (tags)')
    database.execute('CREATE TABLE small (n integer PRIMARY KEY)')
    database.execute('INSERT INTO small VALUES (1),(2),(3),(4),(5)')
    database.execute('ANALYZE t')
    database.execute('ANALYZE small')
  end

  def run
    totals
    database = JedNative.memory
    fill(database)
    sessions = { plain: database.session, plan: database.session(capture_plan: true),
                 paths: database.session(capture_paths: true), both: database.session(capture_plan: true, capture_paths: true) }
    QUERIES.each { |sql, expected| observed(sessions, sql, expected) }
    snapshots(sessions[:paths])
    puts 'execution paths: ok'
  ensure
    database&.close
  end
end

RubyExecutionPathsTest.run
