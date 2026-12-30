# frozen_string_literal: true

require_relative '../lib/jed_native'

# The measurements of a captured read are those of EXPLAIN ANALYZE (api.md
# "Native execution statistics").
module RubyExecutionStatsTest
  module_function

  QUERIES = [
    'SELECT id FROM orders',
    'SELECT id FROM orders WHERE amount > 0',
    'SELECT id FROM orders WHERE id = 3',
    'SELECT count(*), sum(amount) FROM orders WHERE amount > 0',
    'SELECT amount FROM orders WHERE amount > 0 LIMIT 2',
    'SELECT v FROM (SELECT amount+1 AS v FROM orders WHERE amount>0 LIMIT 4) d WHERE v>0 LIMIT 2',
    'SELECT id FROM orders ORDER BY amount LIMIT 2',
    'SELECT DISTINCT amount FROM orders ORDER BY amount',
    'SELECT a.id FROM orders a JOIN orders b ON a.amount=b.amount WHERE b.id>2',
    'SELECT id FROM orders WHERE amount=(SELECT max(amount) FROM orders)',
    'WITH a AS (SELECT id FROM orders) SELECT id FROM a',
    'SELECT id FROM orders UNION ALL SELECT id FROM orders',
    'SELECT * FROM generate_series(1,4) g WHERE g>2',
    'SELECT 1',
    'VALUES (1),(2)'
  ].freeze
  COUNTS = %i[actual_rows input_rows rows_removed loops hash_build_rows hash_probe_rows].freeze

  def assert(value, message) = value || raise(message)

  def unmeasured?(stats)
    !stats.complete && stats.plan.any? && stats.plan.all? { |node| node.actual_cost.zero? && COUNTS.all? { |count| node[count] == -1 } }
  end

  # Another cursor of the session runs between the rows.
  def measured(session, plain, sql)
    statement = session.prepare(sql)
    2.times do
      rows = session.query_prepared(statement)
      first = rows.stats
      assert(unmeasured?(first) && first.actual_rows.zero?, "#{sql} before the first row: #{first}")
      delivered = 0
      rows.each do
        delivered += 1
        assert(unmeasured?(rows.stats) && rows.stats.actual_rows == delivered, "#{sql} before the end: #{rows.stats}")
        session.query_prepared(session.prepare('SELECT * FROM orders ORDER BY amount')).to_a
      end
      stats = rows.stats
      assert(stats.complete && stats.actual_rows == delivered && stats.plan[0].actual_cost == stats.actual_cost, "#{sql}: #{stats}")
      assert(unmeasured?(first), "#{sql}: a snapshot changed")
      analyzed(plain, sql, stats)

      other = plain.query_prepared(statement)
      assert(other.to_a.length == delivered && other.cost == stats.actual_cost && other.stats.plan.empty?, "#{sql} without capture: #{other.stats}")
    end
  end

  def analyzed(plain, sql, stats)
    fields = %i[depth node detail estimated_rows estimated_cost actual_cost]
    lines = plain.execute("EXPLAIN ANALYZE #{sql}").rows.drop(1).map { |row| [row[0] - 1, *row[1..]] }
    nodes = stats.plan.map { |node| node.to_h.values_at(*fields) }
    assert(nodes == lines, "#{sql}: #{nodes} for #{lines}")
    counts = plain.execute("EXPLAIN (ANALYZE, VERBOSE) #{sql}").rows.drop(1).map { |row| row.last(COUNTS.length) }
    nodes = stats.plan.map { |node| node.to_h.values_at(*COUNTS) }
    assert(nodes == counts, "#{sql}: #{nodes} for #{counts}")
  end

  # A contradiction measures a zero at every step below its filter, and the
  # definition of an inlined common table reports nothing of its own.
  UNREAD = {
    'SELECT a.id FROM orders a JOIN orders b ON a.amount=b.amount WHERE a.id=1 AND a.id=2' =>
      [['Filter', 0, 0, 1, -1], ['Hash Join', 0, 0, 1, 0], ['Scan orders', 0, 0, 1, -1], ['Scan orders', 0, 0, 1, -1]],
    'WITH w AS NOT MATERIALIZED (SELECT id FROM orders) SELECT id FROM w UNION ALL SELECT id FROM w' =>
      [['WITH', 10, 10, 1, -1], ['CTE w', -1, -1, 1, -1], ['Scan orders', -1, -1, -1, -1],
       ['Union', 10, 10, 1, -1], ['CTE Scan w', 5, 5, 1, -1], ['CTE Scan w', 5, 5, 1, -1]]
  }.freeze

  def unread_steps(session)
    UNREAD.each do |sql, expected|
      rows = session.query(sql)
      rows.to_a
      got = rows.stats.plan.map { |node| [node.node, node.actual_rows, node.input_rows, node.loops, node.hash_probe_rows] }
      assert(got == expected, "#{sql}: #{got}")
    end
  end

  def unfinished(session)
    rows = session.query('SELECT id FROM orders')
    rows.next
    rows.close
    rows.to_a
    assert(unmeasured?(rows.stats) && rows.stats.actual_rows == 1, "closed early: #{rows.stats}")

    session.max_cost = 1
    rows = session.query('SELECT sum(amount) FROM orders')
    code = begin
      rows.to_a
    rescue JedNative::Error => e
      e.sqlstate
    end
    assert(code == '54P01' && unmeasured?(rows.stats) && rows.stats.actual_rows.zero?, "stopped by the cost limit: #{code} #{rows.stats}")
  end

  def run
    database = JedNative.memory
    database.execute('CREATE TABLE orders (id integer PRIMARY KEY, amount integer)')
    database.execute('INSERT INTO orders SELECT g, g*100 FROM generate_series(1,5) g')
    session, plain = database.session(capture_plan: true), database.session
    QUERIES.each { |sql| measured(session, plain, sql) }
    unread_steps(session)
    unfinished(session)
    puts 'execution stats: ok'
  ensure
    database&.close
  end
end

RubyExecutionStatsTest.run
