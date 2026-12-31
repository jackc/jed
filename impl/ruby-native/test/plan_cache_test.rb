# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'
require_relative 'cached_plans'
require_relative 'ordinary_cursor'

# The corpus prepares each statement anew. These probes keep statements, and
# hold a reused plan to the rows and costs of a fresh one.
module NativePlanCacheTests
  module_function

  APIS = %i[execute query execute_prepared query_prepared].freeze
  STATEMENTS = [
    'SELECT a.id, b.v FROM pc_a a JOIN pc_b b ON b.id = a.k WHERE a.id >= $1 ORDER BY a.id',
    'SELECT a.id, b.id FROM pc_a a LEFT JOIN pc_b b ON b.k = a.k AND b.v > $1 ORDER BY a.id, b.id',
    'SELECT a.id, b.id FROM pc_a a FULL JOIN pc_b b ON b.id = a.k AND a.id > $1 ORDER BY a.id, b.id',
    'SELECT a.id, b.id, c.id FROM pc_a a JOIN pc_b b ON b.id = a.k JOIN pc_c c ON c.id = b.k WHERE a.id > $1 ORDER BY 1, 2, 3',
    'SELECT a.id, b.id, c.id, d.id FROM pc_a a JOIN pc_b b ON b.id = a.k JOIN pc_c c ON c.id = b.k JOIN pc_a d ON d.id = c.id WHERE d.id > $1 ORDER BY 1, 2, 3, 4',
    'SELECT a.id, n.total FROM pc_a a CROSS JOIN LATERAL (SELECT sum(b.v) total FROM pc_b b WHERE b.k = a.k AND b.id > $1) n ORDER BY a.id',
    'SELECT a.id, u.x FROM pc_a a CROSS JOIN unnest(ARRAY[a.k, $1]) u(x) ORDER BY a.id, u.x',
    'SELECT b.k, count(*), sum(a.id) FROM pc_a a JOIN pc_b b ON b.id = a.k WHERE a.id >= $1 GROUP BY b.k ORDER BY b.k',
    'SELECT id, (SELECT max(b.v) FROM pc_b b WHERE b.k = a.k AND b.id > $1) FROM pc_a a ORDER BY id',
    'SELECT id FROM pc_a a WHERE EXISTS (SELECT 1 FROM pc_b b WHERE b.id = a.k AND b.v > $1) ORDER BY id',
    'SELECT id, sum(k) OVER (PARTITION BY k % 2 ORDER BY id) FROM pc_a WHERE id > $1 ORDER BY id',
    'WITH w AS MATERIALIZED (SELECT id, k FROM pc_a WHERE id > $1) SELECT x.id, y.k FROM w x JOIN w y ON x.id = y.id ORDER BY 1',
    'SELECT k FROM pc_a WHERE id > $1 UNION SELECT k FROM pc_b ORDER BY 1'
  ].freeze
  # These find at most one row, by integer keys.
  KEYED = [
    'SELECT b.v, a.id FROM pk_a a JOIN pk_b b ON b.id = a.k WHERE a.id = $1',
    'SELECT a.id + 1, c.w FROM pk_a a JOIN pk_b b ON b.id = a.k LEFT JOIN pk_c c ON c.id = b.k AND b.v > 10 WHERE a.id = $1 ORDER BY c.w LIMIT 1',
    'SELECT a.id, b.id FROM pk_a a LEFT JOIN pk_b b ON b.id = a.k AND b.v <> 30 WHERE a.id = $1 AND a.k < 4 ORDER BY b.v DESC, a.id',
    'SELECT 10 / (k - 3), id FROM pk_a WHERE id = $1 AND k IS NOT NULL',
    'SELECT upper(w) FROM pk_c WHERE $1 = id ORDER BY w',
    # One that a filter rejects may end on the ceiling, since a projection of columns settles its scan last.
    'SELECT w, id FROM pk_c WHERE id = $1 AND length(w) > 2',
    'SELECT a.k, c.w, d.w FROM pk_a a LEFT JOIN pk_b b ON b.id = a.k AND b.v > 10 LEFT JOIN pk_c c ON c.id = b.k JOIN pk_c d ON d.id = a.id WHERE a.id = $1'
  ].freeze

  # The same by keys of other types, of several columns and of unique indexes.
  TUPLES = {
    'SELECT v, w FROM pt_t WHERE k = $1' => %w[k1 k2 k9 k250 zz],
    'SELECT upper(w), k FROM pt_t WHERE k = $1 AND v > 1 ORDER BY v' => %w[k1 k2 k250 zz],
    'SELECT * FROM pt_c WHERE a = $1 AND b = 2' => [1, 2, 7, 999, 2**31 - 1],
    'SELECT w FROM pt_c WHERE b = 1 AND a = $1 AND w <> \'w3\' LIMIT 1' => [1, 2, 3, 999],
    'SELECT c.w, t.v, t.w FROM pt_c c LEFT JOIN pt_t t ON t.k = c.w AND t.v < 90 WHERE c.a = $1 AND c.b = 1' => [1, 2, 3, 99, 999],
    'SELECT d.v FROM pt_d d WHERE d.k = $1' => [1, 2, JedNative::Decimal.parse('2.50'), JedNative::Decimal.parse('9.1')],
    'SELECT u.v, c.w FROM pt_u u JOIN pt_c c ON c.a = u.v AND c.b = 1 WHERE u.k = $1' => %w[00000000-0000-4000-8000-000000000001 00000000-0000-4000-8000-000000000003 10000000-0000-4000-8000-000000000003],
    'SELECT * FROM pt_i WHERE e = $1' => %w[e1 e2 e4 e300 zz],
    'SELECT upper(e), w FROM pt_i WHERE e = $1 AND id > 1 LIMIT 1' => %w[e1 e2 e4 zz],
    'SELECT w FROM pt_i WHERE b = 2 AND a = $1' => [1, 4, 5, 300, 999],
    'SELECT i.id, t.v, j.w FROM pt_i i LEFT JOIN pt_t t ON t.k = i.w JOIN pt_i j ON j.e = i.e AND j.id < 200 WHERE i.e = $1' => %w[e1 e2 e4 e201 zz]
  }.freeze

  def assert(value, message) = (raise(message) unless value)

  def setup(database)
    database.execute_script(<<~SQL)
      CREATE TABLE pc_a(id i32 PRIMARY KEY, k i32);
      CREATE TABLE pc_b(id i32 PRIMARY KEY, k i32, v i32);
      CREATE TABLE pc_c(id i32 PRIMARY KEY, w text);
      INSERT INTO pc_a SELECT g, CASE WHEN g = 7 THEN NULL ELSE g % 5 END FROM generate_series(1, 12) g;
      INSERT INTO pc_b SELECT g, g % 4, g * 10 FROM generate_series(1, 6) g;
      INSERT INTO pc_c SELECT g, 'w' || g::text FROM generate_series(1, 4) g;
      CREATE INDEX pc_b_k ON pc_b(k);
    SQL
  end

  def outcome(session, api, statement, sql, params)
    before = session.lifetime_cost
    result = api.to_s.end_with?('_prepared') ? session.public_send(api, statement, *params) : session.public_send(api, sql, *params)
    rows = result.is_a?(JedNative::Rows) ? result.each.map(&:to_a) : result.rows
    [rows, result.columns, result.column_types, result.cost, session.lifetime_cost - before]
  rescue JedNative::Error => error
    [error.sqlstate, error.message, session.lifetime_cost - before]
  ensure
    result.close if result.is_a?(JedNative::Rows)
  end

  def fresh(database, sql, params, api: :query_prepared, **limits)
    session = database.session
    limits.each { |name, value| session.public_send("#{name}=", value) }
    outcome(session, api, session.prepare(sql), sql, params)
  ensure
    session&.close
  end

  def reuse(database)
    APIS.each do |api|
      session = database.session
      STATEMENTS.each do |sql|
        statement = session.prepare(sql)
        [[1], [1], [2], [nil], [99], [1]].each do |params|
          assert(outcome(session, api, statement, sql, params) == fresh(database, sql, params, api: api), "a kept plan changed #{api} #{params.inspect}: #{sql}")
        end
        next unless api == :query_prepared
        kept = NativeCachedPlans.plans(session)
        outcome(session, api, statement, sql, [1])
        assert(NativeCachedPlans.plans(session).zip(kept).all? { |now, was| now.equal?(was) }, "the same binding was planned again: #{sql}")
      end
      session.close
    end
  end

  # A read of one row by key skips the general cursor once its statement has run, for the same rows and
  # price under any ceiling, and reads the snapshot it was opened on.
  def keyed(database)
    database.execute_script(<<~SQL)
      CREATE TABLE pk_a(id i32 PRIMARY KEY, k i32);
      CREATE TABLE pk_b(id i32 PRIMARY KEY, k i32, v i32);
      CREATE TABLE pk_c(id i32 PRIMARY KEY, w text);
      INSERT INTO pk_a SELECT g, CASE WHEN g = 7 THEN NULL ELSE g % 5 END FROM generate_series(1, 300) g;
      INSERT INTO pk_b SELECT g, g % 4, g * 10 FROM generate_series(1, 300) g;
      INSERT INTO pk_c SELECT g, 'w' || g::text FROM generate_series(2, 300) g;
    SQL
    keyed_reads(database, KEYED.to_h { |sql| [sql, [1, 2, 3, 4, 5, 7, 8, nil, 99, 2**31 - 1]] }, %w[pk_a pk_b pk_c])
  end

  def tuples(database)
    database.execute_script(<<~SQL)
      CREATE TABLE pt_t(k text PRIMARY KEY, v i32, w text);
      CREATE TABLE pt_c(a i32, b i16, w text, PRIMARY KEY (a, b));
      CREATE TABLE pt_d(k numeric PRIMARY KEY, v i32);
      CREATE TABLE pt_u(k uuid PRIMARY KEY, v i32);
      CREATE TABLE pt_i(id i32 PRIMARY KEY, e text UNIQUE, a i32, b i16, w text);
      CREATE UNIQUE INDEX pt_i_ab ON pt_i (a DESC, b);
      INSERT INTO pt_t SELECT 'k' || g::text, g, repeat('w', g % 50) FROM generate_series(1, 300) g;
      INSERT INTO pt_c SELECT g / 2, g % 2 + 1, 'k' || (g / 4)::text FROM generate_series(2, 301) g;
      INSERT INTO pt_d SELECT g / 2.0, g FROM generate_series(1, 300) g;
      INSERT INTO pt_u SELECT ('00000000-0000-4000-8000-' || lpad(g::text, 12, '0'))::uuid, g FROM generate_series(1, 300) g;
    SQL
    database.execute("INSERT INTO pt_i SELECT g, CASE WHEN g % 10 <> 0 THEN 'e' || g::text END, g, g % 3 + 1, 'k' || (g % 7)::text FROM generate_series(1, 300) g")
    keyed_reads(database, TUPLES.transform_values { |keys| [*keys, nil] }, %w[pt_t pt_c pt_d pt_u pt_i], step: 331)
  end

  def keyed_reads(database, queries, tables, step: 113)
    session, writer = database.session, database.session
    queries.each do |sql, keys|
      statement, one = session.prepare(sql), keys.first
      assert(!session.query_prepared(statement, one).tap(&:to_a).is_a?(JedNative::KeyedRows), "a statement that had not run was read by key: #{sql}")
      keys.each do |key|
        expected = fresh(database, sql, [key])
        assert(outcome(session, :query_prepared, statement, sql, [key]) == expected, "a read by key changed #{key.inspect}: #{sql}")
        (1..(expected.last + 1)).each do |ceiling|
          session.max_cost = ceiling
          assert(outcome(session, :query_prepared, statement, sql, [key]) == fresh(database, sql, [key], max_cost: ceiling), "a read by key stopped elsewhere at #{ceiling}: #{sql}")
          session.max_cost = 0
        end
        # The least limit that lets a statement pass is the peak of its account.
        [*(key.to_s.sum % step).step(1000, step), 1 << 20].each do |bytes|
          [0, expected.last].uniq.each do |ceiling|
            limits = { max_query_memory_bytes: bytes, max_cost: ceiling }
            limits.each { |name, value| session.public_send("#{name}=", value) }
            %i[query_prepared execute_prepared].each do |api|
              assert(outcome(session, api, statement, sql, [key]) == fresh(database, sql, [key], api: api, **limits), "a read by key held otherwise with #{key.inspect} under #{limits}, #{api}: #{sql}")
            end
          end
        end
        session.max_query_memory_bytes = session.max_cost = 0
      end
      cursor = session.query_prepared(statement, one)
      assert(cursor.is_a?(JedNative::KeyedRows), "a read by key took the general cursor: #{sql}")
      eager = session.send(:eager_cursor, statement, [one])
      assert(eager.is_a?(JedNative::KeyedRows), "an eager read by key took the general executor: #{sql}")
      eager.close
      expected = fresh(database, sql, [one])
      writer.execute('BEGIN')
      tables.each { |table| writer.execute("DELETE FROM #{table}") }
      assert(cursor.map(&:to_a) == expected.first, "a write reached a read by key: #{sql}")
      writer.execute('ROLLBACK')
      session.query_prepared(statement, one).close
    end
  ensure
    session&.close
    writer&.close
  end

  # Reads by key between the writes of a block, of the table versions that those leave, under both limits.
  def keyed_in_blocks(database)
    ways = [true, false].map do |ordinary|
      session, seen = database.session, []
      statements = [*KEYED, 'SELECT v, k FROM pk_b WHERE id = $1', 'SELECT $1::i32 + 1'].map { |sql| [session.prepare(sql), sql] }
      read = lambda do |api, key|
        statements.each { |statement, sql| seen << NativeOrdinaryCursor.when(ordinary) { outcome(session, api, statement, sql, [key]) } }
      end
      [0, 1 << 20].each do |limit|
        read.call(:query_prepared, 4)
        session.max_cost = session.max_query_memory_bytes = limit
        session.execute('BEGIN')
        held = statements.map { |statement, _| NativeOrdinaryCursor.when(ordinary) { session.query_prepared(statement, 4) } }
        ['UPDATE pk_b SET v = v + 1 WHERE id = 4', 'DELETE FROM pk_c WHERE id = 4', 'UPDATE pk_a SET k = 5 WHERE id = 4', "INSERT INTO pk_c VALUES (1000, 'x')"].each do |write|
          session.execute(write)
          %i[query_prepared execute_prepared].each { |api| read.call(api, 4) }
        end
        seen << held.map { |cursor| [cursor.block_bound?, cursor.map(&:to_a)] }
        session.execute('ROLLBACK')
        session.max_cost = session.max_query_memory_bytes = 0
        # A failing read aborts its block.
        session.execute('BEGIN')
        session.max_cost = 2
        statements.each { |statement, sql| seen << [NativeOrdinaryCursor.when(ordinary) { outcome(session, :query_prepared, statement, sql, [4]) }, session.status] }
        session.max_cost = 0
        session.execute('ROLLBACK')
      end
      session.close
      seen
    end
    ways.transpose.each_with_index { |(ordinary, direct), index| assert(ordinary == direct, "read #{index} of a block differs: #{ordinary} and #{direct}") }
  end

  # A program made for a LIMIT that is NULL, which does not stream, is not that of one that does.
  def absent_limit(database)
    session = database.session
    sql = 'SELECT k, id FROM pc_a WHERE id > 2 AND k <> 9 LIMIT $1'
    statement = session.prepare(sql)
    [nil, nil, nil, 2, 2, 2, nil].each do |limit|
      assert(outcome(session, :query_prepared, statement, sql, [limit]) == fresh(database, sql, [limit]), "a kept program changed LIMIT #{limit.inspect}")
    end
  ensure
    session&.close
  end

  # Every ceiling stops a kept plan where it stops a new one.
  def ceilings(database)
    session = database.session
    STATEMENTS.each do |sql|
      statement = session.prepare(sql)
      3.times { outcome(session, :query_prepared, statement, sql, [1]) }
      total = fresh(database, sql, [1])[3]
      [*(1..12), total / 2, total - 1, total, total + 1].uniq.each do |ceiling|
        session.max_cost = ceiling
        assert(outcome(session, :query_prepared, statement, sql, [1]) == fresh(database, sql, [1], max_cost: ceiling), "a kept plan stopped elsewhere at #{ceiling}: #{sql}")
      end
      session.max_cost = 0
      [64, 256, 1024, 65_536].each do |bytes|
        session.max_query_memory_bytes = bytes
        assert(outcome(session, :execute_prepared, statement, sql, [1]) == fresh(database, sql, [1], api: :execute_prepared, max_query_memory_bytes: bytes), "a kept plan reserved otherwise under #{bytes}: #{sql}")
      end
      session.max_query_memory_bytes = 0
    end
  ensure
    session&.close
  end

  def changes(database)
    reader, writer = database.session, database.session
    kept = STATEMENTS.to_h { |sql| [sql, reader.prepare(sql)] }
    steps = ['UPDATE pc_b SET v = v + 1 WHERE id = 2', 'INSERT INTO pc_a VALUES (20, 3)', 'DROP INDEX pc_b_k', 'ANALYZE pc_a',
             'CREATE INDEX pc_a_k ON pc_a(k)', 'DELETE FROM pc_c WHERE id = 1', 'ALTER TABLE pc_b ALTER COLUMN v TYPE i64']
    steps.each do |change|
      kept.each { |sql, statement| 2.times { outcome(reader, :query_prepared, statement, sql, [1]) } }
      suspended = kept.map do |sql, statement|
        cursor, expected = reader.query_prepared(statement, 1), fresh(database, sql, [1]).first
        [cursor, [cursor.next.to_a], expected]
      end
      writer.execute(change)
      suspended.each { |cursor, first, expected| assert(first + cursor.map(&:to_a) == expected, "#{change} reached an open cursor") }
      kept.each do |sql, statement|
        assert(outcome(reader, :query_prepared, statement, sql, [1]) == fresh(database, sql, [1]), "#{change} left a stale plan: #{sql}")
      end
    end
    assert(NativeCachedPlans.statements(reader).length <= STATEMENTS.length, 'a stale plan was kept beside its replacement')
  ensure
    reader&.close
    writer&.close
  end

  # A key range is planned once for every range that may hold a key, and once for those that cannot. The
  # estimates of a join also tell a NULL bound from an empty range.
  def ranges(database)
    [false, true].each do |analyzed|
      database.execute('ANALYZE pc_a') if analyzed
      key_ranges(database, 'SELECT id, k FROM pc_a WHERE id >= $1 AND id < $2 AND k <> $3')
    end
    database.execute('CREATE TABLE pc_d(id i32 PRIMARY KEY, k i32)')
    database.execute('INSERT INTO pc_d SELECT g, g % 5 FROM generate_series(1, 12) g')
    key_ranges(database, 'SELECT d.id, b.v FROM pc_d d JOIN pc_b b ON b.id = d.k WHERE d.id >= $1 AND d.id < $2 AND b.v <> $3 ORDER BY d.id', most: 4)
  end

  def key_ranges(database, sql, most: 2)
    session, captured = database.session, database.session(capture_plan: true)
    statement, watched = session.prepare(sql), captured.prepare(sql)
    plans = [[1, 5, 9], [2, 9, 1], [9, 2, 1], [3, 3, 1], [nil, 4, 1], [2, 4, nil], [-1, 90, 3], [1, 5, 9]].map do |params|
      assert(outcome(session, :query_prepared, statement, sql, params) == fresh(database, sql, params), "a shared plan changed #{params.inspect}")
      assert(estimates(captured, watched, params) == estimates(other = database.session(capture_plan: true), other.prepare(sql), params), "a shared plan is explained otherwise for #{params.inspect}")
      other.close
      NativeCachedPlans.plans(session).length
    end
    assert(plans.first(4) == [1, 1, 2, 2] && plans.last == most, "key ranges took #{plans.inspect} plans")
    session.close
    captured.close
  end

  # On an analyzed table a plan serves every range that the histogram gives as many rows. Its rows, cost and
  # estimates are those of a statement planned for the range.
  def analyzed_ranges(database)
    session, captured = database.session, database.session(capture_plan: true)
    session.execute('CREATE TABLE pc_h (id i32 PRIMARY KEY, v i32)')
    session.execute('INSERT INTO pc_h SELECT g, CASE WHEN g > 900 THEN 5000 + g * g ELSE g END FROM generate_series(1, 1000) g')
    session.execute('ANALYZE pc_h')
    ['SELECT h.id, i.v FROM pc_h h JOIN pc_h i ON i.id = h.v WHERE h.id >= $1 AND h.id < $2 ORDER BY h.id',
     'SELECT count(*) FROM pc_h h JOIN pc_h i ON i.id = h.id WHERE h.v > $1 AND h.v <= $2'].each do |sql|
      statement, watched = session.prepare(sql), captured.prepare(sql)
      near = (100..140).map { |low| [low, low + 10] }
      far = [[10, 800], [40, 30], [nil, 50], [880, 920], [6000, 900_000], [-5, 3], [990, 2_000_000]]
      (near + far + near.first(3)).each do |params|
        known = outcome(session, :query_prepared, statement, sql, params)
        assert(known == fresh(database, sql, params), "#{sql} #{params}: a kept plan answers otherwise")
        planned = estimates(captured, captured.prepare(sql), params)
        assert(planned.first.any? && planned == estimates(captured, watched, params), "#{sql} #{params}: a kept plan is estimated otherwise")
      end
    end
    statement = session.prepare('SELECT h.id FROM pc_h h JOIN pc_h i ON i.id = h.v WHERE h.id >= $1 AND h.id < $2')
    8.times { |low| session.query_prepared(statement, 100 + low * 7, 110 + low * 7).rows }
    plans = NativeCachedPlans.statements(session).last.plans.length
    assert(plans < 4, "ranges of one size were planned #{plans} times")
    session.execute('DROP TABLE pc_h')
  ensure
    session&.close
    captured&.close
  end

  # A plan that finds rows by a set of values serves every set with as many of them that the planner counts
  # alike: a repeated, absent or neighbouring key counts otherwise.
  def members(database)
    session, captured = database.session, database.session(capture_plan: true)
    session.execute('CREATE TABLE pc_m (id i32 PRIMARY KEY, v i32, w text)')
    session.execute("INSERT INTO pc_m SELECT g * 2, CASE WHEN g > 900 THEN 5 ELSE g END, 'w' || (g % 40)::text FROM generate_series(1, 1000) g")
    three = [[4, 6, 8], [10, 20, 30], [4, 4, 4], [4, 4, 8], [4, 5, 6], [4, nil, 6], [2**31 - 1, 4, 6], [7, 9, 11], [-5, 0, 40], [100, 40, 12]]
    [false, true].each do |analyzed|
      session.execute('ANALYZE pc_m') if analyzed
      { 'SELECT id, v FROM pc_m WHERE id IN ($1, $2, $3)' => three, 'SELECT id, w FROM pc_m WHERE id = ANY($1)' => [*three.map { |set| [set] }, [nil], [[]], [[4]], [[6]], [[4, 6]]],
        'SELECT count(*) FROM pc_m WHERE v = $1' => [[1], [2], [5], [2000], [nil], [3]], 'SELECT a.id, b.w FROM pc_m a JOIN pc_m b ON b.id = a.v WHERE a.id IN ($1, $2, $3) ORDER BY a.id' => three,
        'SELECT id FROM pc_m WHERE w = ANY($1) AND id > $2' => [[%w[w1 w2], 0], [%w[w3 w4], 9], [%w[w3 w3], 2], [['w1', nil], 7], [%w[w1], 7]] }.each do |sql, sets|
        statement, watched = session.prepare(sql), captured.prepare(sql)
        (sets + sets.first(2)).each do |params|
          known = outcome(session, :query_prepared, statement, sql, params)
          assert(known == fresh(database, sql, params), "#{sql} #{params}: a kept plan answers otherwise")
          assert(estimates(captured, captured.prepare(sql), params) == estimates(captured, watched, params), "#{sql} #{params}: a kept plan is estimated otherwise")
        end
      end
    end
    statement = session.prepare('SELECT v FROM pc_m WHERE id IN ($1, $2, $3)')
    20.times { |low| session.query_prepared(statement, 100 + low * 2, 300 + low * 2, 500 + low * 6).rows }
    plans = NativeCachedPlans.statements(session).last.plans.length
    assert(plans == 1, "sets of one size were planned #{plans} times")
    session.execute('DROP TABLE pc_m')
  ensure
    session&.close
    captured&.close
  end

  # One plan serves the pages for which the planner would choose it, and none that it would not.
  def pages(database)
    session, captured = database.session, database.session(capture_plan: true)
    session.execute('CREATE TABLE pc_p (id i32 PRIMARY KEY, v i32, w i32, at i32)')
    session.execute('CREATE INDEX pc_p_w ON pc_p (w, at)')
    session.execute('INSERT INTO pc_p SELECT g, g % 300 + 1, g % 7, g * 37 % 1000 FROM generate_series(1, 1500) g')
    turned = [[5, 0], [5, 5], [5, 40], [1, 0], [200, 0], [5, 10], [900, 900], [5, 0], [2000, 1], [0, 0], [nil, 3], [4, nil], [-1, 2], [3, -1], [2**62, 2**62], [2**63 - 1, 1], [5, 5]]
    { 'SELECT id, v FROM pc_p' => 1, 'SELECT id, v FROM pc_p ORDER BY id DESC' => 1, 'SELECT id, at FROM pc_p ORDER BY w, at, id' => 2, 'SELECT id FROM pc_p WHERE w = 3 ORDER BY id DESC' => 2,
      'SELECT v, count(*) FROM pc_p GROUP BY v ORDER BY v' => 1, 'SELECT a.id, b.at FROM pc_p a JOIN pc_p b ON b.id = a.v ORDER BY a.id' => 2, 'SELECT a.id, b.at FROM pc_p a LEFT JOIN pc_p b ON b.id = a.v ORDER BY a.at, a.id' => 1,
      'SELECT a.id, b.at, c.at FROM pc_p a JOIN pc_p b ON b.id = a.v JOIN pc_p c ON c.id = b.v ORDER BY a.id' => 2, 'SELECT id, (SELECT b.at FROM pc_p b WHERE b.id = a.v), count(*) OVER () FROM pc_p a WHERE w = 3 ORDER BY id' => 1,
      'SELECT q.id FROM (SELECT id, v FROM pc_p WHERE w = 3) q ORDER BY q.v, q.id' => 1, 'WITH q AS (SELECT id, v FROM pc_p) SELECT q.id, b.at FROM q JOIN pc_p b ON b.id = q.v ORDER BY q.id' => 1 }.each do |query, most|
      sql = "#{query} LIMIT $1 OFFSET $2"
      statement, watched = session.prepare(sql), captured.prepare(sql)
      turned.each do |params|
        known = outcome(session, :query_prepared, statement, sql, params)
        assert(known == fresh(database, sql, params), "#{sql} #{params}: a kept plan answers otherwise")
        next unless known.first.is_a?(Array)
        assert(estimates(captured, captured.prepare(sql), params) == estimates(captured, watched, params), "#{sql} #{params}: a kept plan is estimated otherwise")
      end
      statement = session.prepare(sql)
      30.times { |page| session.query_prepared(statement, 5, page * 40).rows }
      plans = NativeCachedPlans.statements(session).last.plans.length
      assert(plans <= most, "the pages of #{query} were planned #{plans} times")
      # An open page keeps its counts while the plan goes on to others, and a write leaves the plan its page.
      first = session.query_prepared(statement, 3, 1)
      second = session.query_prepared(statement, 2, 7)
      assert([first, second].map { |cursor| cursor.map(&:to_a).length } == [3, 2], "#{query}: a page took the counts of another")
      session.execute('UPDATE pc_p SET at = at WHERE id = 9')
      [[2, 7], [2, 9]].each { |params| assert(outcome(session, :query_prepared, statement, sql, params) == fresh(database, sql, params), "#{sql} #{params}: a rested plan answers otherwise") }
    end
    session.execute('DROP TABLE pc_p')
  ensure
    session&.close
    captured&.close
  end

  # The rows of a table that a statement does not read are no reason to plan it again.
  def unrelated(database)
    session = database.session
    sql = 'SELECT a.id, b.v FROM pc_a a JOIN pc_b b ON b.id = a.k WHERE a.id > $1 ORDER BY a.id'
    statement = session.prepare(sql)
    tried = lambda do
      assert(outcome(session, :query_prepared, statement, sql, [2]) == fresh(database, sql, [2]), 'a plan kept over a change elsewhere differs')
      NativeCachedPlans.plans(session).last
    end
    plan = tried.call
    database.execute('UPDATE pc_c SET w = w WHERE id = 1')
    assert(tried.call.equal?(plan), 'a change elsewhere dropped a plan')
    ['UPDATE pc_b SET v = v WHERE id = 1', 'ALTER TABLE pc_c ADD COLUMN x i32', 'ALTER TABLE pc_c DROP COLUMN x'].each do |change|
      database.execute(change)
      assert(!tried.call.equal?(plan), "#{change} left a plan")
      plan = tried.call
    end
  ensure
    session&.close
  end

  # Counts the statements that are planned.
  module Planned
    TALLY = [0]
    def plan(...) = (TALLY[0] += 1; super)
  end
  JedNative::QueryPlanner.prepend(Planned)

  # An UPDATE that changes no number the planner reads leaves the plans over its table, which then answer and
  # are explained as new ones. An INSERT does not. An open cursor keeps the version it began on.
  def renewals(database)
    session, captured = database.session, database.session(capture_plan: true)
    touch = -> { %w[pc_a pc_b pk_a pk_b].each { |table| database.execute("UPDATE #{table} SET k = k WHERE id = 1") } }
    # The first write after an ANALYZE makes its statistics stale, which the planner reads.
    touch.call
    [*STATEMENTS.first(5), STATEMENTS[7], *KEYED, 'SELECT id, k FROM pk_a WHERE id > $1 ORDER BY id LIMIT 3', 'SELECT count(*) FROM pc_b WHERE k = $1',
     'SELECT k FROM pk_a WHERE id IN ($1, 5, 9)'].each do |sql|
      kept = [session, captured].map { |own| own.prepare(sql) }
      read = lambda do
        [outcome(session, :query_prepared, kept[0], sql, [2]), estimates(captured, kept[1], [2])]
      end
      anew = lambda do
        other = database.session(capture_plan: true)
        [fresh(database, sql, [2]), estimates(other, other.prepare(sql), [2])].tap { other.close }
      end
      2.times { read.call }
      touch.call
      open, rows = session.query_prepared(kept[0], 2), fresh(database, sql, [2]).first
      before = Planned::TALLY[0]
      read.call
      assert(Planned::TALLY[0] == before, "an update of one row dropped the plan of #{sql}")
      database.execute('UPDATE pc_a SET k = 3 WHERE id = 2')
      database.execute('UPDATE pk_a SET k = 9 WHERE id = 2')
      assert(open.map(&:to_a) == rows, "a renewed plan moved an open cursor: #{sql}")
      assert(read.call == anew.call, "a renewed plan differs: #{sql}")
      %w[pc_a pk_a].each { |table| database.execute("INSERT INTO #{table} VALUES (1000, 2)") }
      assert(read.call == anew.call, "an insert left a stale plan: #{sql}")
      %w[pc_a pk_a].each { |table| database.execute("DELETE FROM #{table} WHERE id = 1000") }
    end
  ensure
    session&.close
    captured&.close
  end

  def estimates(session, statement, params)
    rows = session.query_prepared(statement, *params)
    rows.each {}
    [rows.stats.plan.map(&:to_a), rows.stats.plan_choices]
  end

  def bounds(database)
    session = database.session
    statement = session.prepare(STATEMENTS.first)
    (1..3 * JedNative::PlanExecution::CUSTOM_PLANS).each { |value| session.query_prepared(statement, value).rows }
    assert(NativeCachedPlans.statements(session).all? { |cached| cached.plans.length <= JedNative::PlanExecution::CUSTOM_PLANS }, 'plans of one statement are unbounded')
    (2 * JedNative::StatementMemory::ENTRIES).times { |value| session.query("SELECT a.id + #{value} FROM pc_a a JOIN pc_c c ON c.id = a.id").rows }
    assert(NativeCachedPlans.statements(session).length <= JedNative::StatementMemory::ENTRIES, 'planned statements are unbounded')
  ensure
    session&.close
  end

  def check(database)
    setup(database)
    reuse(database)
    ranges(database)
    analyzed_ranges(database)
    members(database)
    pages(database)
    unrelated(database)
    keyed(database)
    tuples(database)
    keyed_in_blocks(database)
    renewals(database)
    absent_limit(database)
    ceilings(database)
    bounds(database)
    changes(database)
  end

  def run
    JedNative.memory { |database| check(database) }
    Dir.mktmpdir('jed-ruby-plan-cache') do |directory|
      JedNative.create(File.join(directory, 'db'), page_size: 512, locking: :exclusive) { |database| check(database) }
    end
    puts 'ruby-native plan cache: reuse, bindings, ceilings, catalog changes, open cursors and bounds passed'
  end
end

NativePlanCacheTests.run
