# frozen_string_literal: true

require_relative '../lib/jed_native'

# When a block's key-bound sources run (cost.md §3 "Subqueries"), and how a
# columnar projection that fails under a cost ceiling ends (cost.md §6.1).
module NativeKeyBoundSourceTests
  module_function

  DIVIDES = 'IN (SELECT 1 / (y - y) FROM c)'
  CONVERTS = "IN (SELECT ('x' || y)::i32 FROM c)"

  # The first source in ON-then-WHERE order fails, before any scan of its block.
  FAILURES = {
    "SELECT 1 FROM a JOIN b ON a.id = b.id AND b.k #{DIVIDES} WHERE a.k #{CONVERTS}" => '22012',
    "SELECT 1 FROM a JOIN b ON a.id = b.id AND b.k #{CONVERTS} WHERE a.k #{DIVIDES}" => '22P02',
    "SELECT 1 FROM a WHERE k = 1 AND k = 2 AND k #{DIVIDES}" => '22012',
    "DELETE FROM a WHERE k = 1 AND k = 2 AND k #{DIVIDES}" => '22012',
    "MERGE INTO b USING (SELECT id, 1 / (id - id) AS z FROM a) s ON b.id = s.id AND b.k #{CONVERTS} WHEN MATCHED THEN DELETE" => '22P02',
    "UPDATE b SET n = 1 FROM (SELECT id, 1 / (id - id) AS z FROM a) s WHERE b.id = s.id AND b.k #{CONVERTS}" => '22P02'
  }.freeze

  # A source inside an expression's subquery runs with the statement's blocks, so
  # it fails or costs the same whether or not a row reaches the subquery.
  UNREACHED = {
    "SELECT * FROM a WHERE 1 / (id - id) > 5 AND EXISTS (SELECT 1 FROM b WHERE b.id = a.id AND b.k #{CONVERTS})" => '22P02',
    "SELECT 1 / (id - id) FROM a UNION ALL SELECT id FROM b WHERE k #{CONVERTS}" => '22P02',
    "SELECT z FROM (SELECT 1 / (id - id) AS z FROM a UNION ALL SELECT id FROM b WHERE k #{CONVERTS}) s" => '22012',
    "WITH w AS (SELECT 1) SELECT id FROM a WHERE id > 5 AND (SELECT max(k) FROM b WHERE k #{CONVERTS}) = 1" => '22P02',
    "SELECT a.id FROM a, LATERAL (SELECT max(k) FROM b WHERE b.id = a.id AND k #{CONVERTS}) s WHERE a.id > 5" => nil,
    "UPDATE a SET k = (SELECT max(k) FROM b WHERE b.id = a.id AND k #{CONVERTS}) WHERE id > 5" => '22P02',
    "DELETE FROM a WHERE id > 5 RETURNING (SELECT max(k) FROM b WHERE b.id = a.id AND k #{CONVERTS})" => '22P02',
    "INSERT INTO a VALUES (1, 1) ON CONFLICT DO NOTHING RETURNING (SELECT max(k) FROM b WHERE k #{CONVERTS})" => '22P02',
    "INSERT INTO a VALUES (1 / (5 - 5), 1) RETURNING (SELECT max(k) FROM b WHERE k #{CONVERTS})" => '22012'
  }.freeze

  def assert(condition, message) = (raise(message) unless condition)

  def state(session, sql)
    session.query(sql).to_a
    nil
  rescue JedNative::Error => error
    error.sqlstate
  end

  def fill(database)
    database.execute('CREATE TABLE a (id i32 PRIMARY KEY, k i32)')
    database.execute('CREATE TABLE b (id i32 PRIMARY KEY, k i32, n i32)')
    database.execute('CREATE TABLE c (x i32 PRIMARY KEY, y i32)')
    database.execute('INSERT INTO a VALUES (1, 1), (2, 2)')
    database.execute('INSERT INTO b VALUES (1, 7, 1), (2, 2, 2)')
    database.execute('INSERT INTO c VALUES (1, 7), (2, 2)')
  end

  def sources(session)
    FAILURES.merge(UNREACHED).each do |sql, expected|
      got = state(session, sql)
      assert(got == expected, "#{sql}: expected #{expected}, got #{got.inspect}")
    end
    body = session.execute('SELECT y FROM c').cost
    cost = session.execute('SELECT id FROM a WHERE k = 1 AND k = 2 AND k IN (SELECT y FROM c)').cost
    assert(cost == body, "a contradiction ran its key-bound source for #{cost}, not #{body}")
    nested = 'SELECT (SELECT max(k) FROM b WHERE b.id = a.id AND k IN (SELECT y FROM c)) FROM a WHERE id > 5'
    cost = session.execute(nested).cost - session.execute('SELECT k FROM a WHERE id > 5').cost
    assert(cost == body, "an unreached subquery ran its key-bound source for #{cost}, not #{body}")
  end

  # The condition of a WHEN clause is no key bound: its subquery runs when a row reaches it.
  def merge_conditions(session)
    session.execute('BEGIN')
    result = session.execute('MERGE INTO b USING a ON b.n = a.k AND a.id = 1 WHEN MATCHED THEN DO NOTHING ' \
                             'WHEN NOT MATCHED BY SOURCE AND b.k IN (SELECT x FROM c) THEN DELETE RETURNING b.id')
    assert(result.rows == [[2]], "MERGE deleted #{result.rows.inspect}")
    session.execute('ROLLBACK')
    assert(state(session, "MERGE INTO b USING a ON b.n = a.k WHEN MATCHED THEN DO NOTHING WHEN NOT MATCHED BY SOURCE AND b.k #{DIVIDES} THEN DELETE").nil?,
           'a WHEN condition no row reaches ran its subquery')
  end

  # A check option's subqueries run their sources after RETURNING's and ON CONFLICT's, whether or
  # not the write has a row (views.md §15.6). Its own membership test is no key bound.
  def view_checks(session)
    session.execute("CREATE VIEW v AS SELECT * FROM a WHERE EXISTS (SELECT 1 FROM b WHERE b.id = a.id AND b.k #{CONVERTS}) WITH CHECK OPTION")
    session.execute("CREATE VIEW own AS SELECT * FROM a WHERE k #{CONVERTS} WITH CHECK OPTION")
    returning = "RETURNING (SELECT max(k) FROM b WHERE k #{DIVIDES})"
    {
      'INSERT INTO v SELECT 9, 9 WHERE false' => '22P02',
      "INSERT INTO v SELECT 9, 9 WHERE false #{returning}" => '22012',
      "INSERT INTO v SELECT 9, 9 WHERE false ON CONFLICT (id) DO UPDATE SET k = (SELECT max(k) FROM b WHERE k #{DIVIDES})" => '22P02',
      "INSERT INTO a SELECT 9, 9 WHERE false ON CONFLICT (id) DO UPDATE SET k = (SELECT max(k) FROM b WHERE k #{DIVIDES}) " \
      "RETURNING (SELECT max(k) FROM b WHERE k #{CONVERTS})" => '22P02',
      'INSERT INTO own SELECT 9, 9 WHERE false' => nil
    }.each { |sql, expected| assert((got = state(session, sql)) == expected, "#{sql}: expected #{expected}, got #{got.inspect}") }

    session.execute('CREATE VIEW kept AS SELECT * FROM a WHERE EXISTS (SELECT 1 FROM b WHERE b.id = a.id AND b.k IN (SELECT y FROM c)) WITH CHECK OPTION')
    body = session.execute('SELECT y FROM c').cost
    statement = session.prepare('INSERT INTO kept SELECT 9, 9 WHERE false')
    costs = Array.new(3) { session.execute_prepared(statement).cost }
    assert(costs == [body] * 3, "a check without a row cost #{costs}, not #{body} each time")
    base = session.execute('DELETE FROM a WHERE EXISTS (SELECT 1 FROM b WHERE b.id = a.id AND b.k IN (SELECT y FROM c)) AND id = 5').cost
    cost = session.execute('DELETE FROM kept WHERE id = 5').cost
    assert(cost == base, "a DELETE through the view cost #{cost}, not #{base}")
    update = 'UPDATE kept SET k = 1 WHERE id = 5'
    cost = session.execute(update).cost
    assert(cost == base + body, "an UPDATE through the view cost #{cost}, not #{base + body}")
    analyzed = session.execute("EXPLAIN ANALYZE #{update}").rows.first[2]
    assert(analyzed.start_with?("cost=#{cost} "), "EXPLAIN ANALYZE measured #{analyzed}, not #{cost}")
  end

  # Without a ceiling the projection reserves its columns once all are gathered.
  # Under one it is an attempt, and the rows replace it one by one.
  def limited_projection(session)
    session.execute('CREATE TABLE wide (id i32 PRIMARY KEY, v i32)')
    session.execute('INSERT INTO wide SELECT i, i FROM generate_series(1, 500) i')
    session.max_query_memory_bytes = 1000
    spent = [0, 1_000_000].map do |ceiling|
      session.max_cost = ceiling
      before = session.lifetime_cost
      assert(state(session, 'SELECT id, v FROM wide UNION ALL SELECT id, v FROM wide') == '54P05', 'the projection fit its budget')
      session.lifetime_cost - before
    end
    assert(spent.first > 500 && spent.last < 50, "the projection spent #{spent.inspect}")
  end

  def run
    JedNative.memory do |database|
      fill(database)
      session = database.session
      sources(session)
      merge_conditions(session)
      view_checks(session)
      limited_projection(session)
    end
    puts 'ruby-native key-bound sources: ON before WHERE, contradictions, unreached subqueries, MERGE conditions, view checks and limited projections passed'
  end
end

NativeKeyBoundSourceTests.run if $PROGRAM_NAME == __FILE__
