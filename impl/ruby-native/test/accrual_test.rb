# frozen_string_literal: true

require_relative '../lib/jed_native'

# What a refused or failed statement has already spent. The corpus pins the cost of statements that
# succeed. The other cores give the same numbers.
module NativeAccrualTests
  UNIT = 1000

  module_function

  def spent(session, sql)
    before = session.lifetime_cost
    session.execute(sql)
    [nil, session.lifetime_cost - before]
  rescue JedNative::Error => error
    [error.sqlstate, session.lifetime_cost - before]
  end

  def check(session, expected)
    expected.each do |sql, outcome|
      actual = spent(session, sql)
      raise "#{sql} gave #{actual.inspect}, not #{outcome.inspect}" unless actual == outcome
    end
  end

  # Several arguments are one row value, charged before its parts (cost.md §3).
  def failing_folds
    JedNative.memory do |db|
      session = db.session
      session.execute('CREATE TABLE t (id i32 PRIMARY KEY, tx text)')
      session.execute("INSERT INTO t SELECT g, 'a' || g FROM generate_series(1, 8) AS g")
      check(session, {
              "SELECT string_agg((1 / (id - 3))::text, ',') FROM t" => ['22012', 24],
              'SELECT max((1 / (id - 3))::text) FROM t' => ['22012', 21],
              'SELECT corr(id, 1 / (id - 3)) FROM t' => ['22012', 27],
              'SELECT json_object_agg((1 / (id - 3))::text, 1) FROM t' => ['22012', 26]
            })
    end
  end

  # A row folds into every aggregate before the next, so an overflow owes only the rows it reached.
  def overflowing_moments
    JedNative.memory do |db|
      session = db.session
      session.execute('CREATE TABLE f (id i32 PRIMARY KEY, k i32, x f64)')
      session.execute('INSERT INTO f VALUES (1, 1, 1), (2, 1, 1e200), (3, 2, 2), (4, 2, 3e300), (5, 1, 1e308), (6, 1, -1e308)')
      check(session, {
              'SELECT stddev(x) FROM f' => ['22003', 9],
              'SELECT stddev(x), count(*) FROM f' => ['22003', 10],
              'SELECT k, stddev(x), count(*) FROM f GROUP BY k' => ['22003', 22],
              'SELECT k, corr(x, x), count(*) FROM f GROUP BY k' => ['22003', 24]
            })
    end
  end

  # A conversion to the session's zone is charged before the unit is looked at.
  def unknown_units
    JedNative.memory do |db|
      session = db.session
      session.execute('CREATE TABLE z (id i32 PRIMARY KEY, u text, t timestamptz)')
      session.execute("INSERT INTO z VALUES (1, 'day', '2024-01-01 00:00+00'), (2, 'xx', '2024-01-01 00:00+00')")
      check(session, {
              'SELECT date_trunc(u, t) FROM z WHERE id = 1' => [nil, 6],
              'SELECT date_trunc(u, t) FROM z WHERE id = 2' => ['22023', 6],
              "SELECT date_trunc(u, t, 'UTC') FROM z WHERE id = 2" => ['22023', 6],
              'SELECT date_part(u, t) FROM z WHERE id = 2' => ['22023', 6]
            })
    end
  end

  # The square of a long value keeps every digit, and so does the sum of squares.
  def long_moments
    JedNative.memory do |db|
      session = db.session
      session.execute('CREATE TABLE d (id i32 PRIMARY KEY, n decimal)')
      session.execute('INSERT INTO d VALUES (1, 1.5), (2, 2.5), (3, 3.25), (4, 0)')
      check(session, {
              'SELECT stddev(round(n, 8191)) FROM d' => [nil, 12_607_491],
              'SELECT stddev(round(n, 10000)) FROM d' => [nil, 18_795_014]
            })
    end
  end

  # How many units of scalar output a statement reserves: the evaluations of an index key that count.
  def reserved_units(setup, sql)
    (0..40).find do |units|
      JedNative.memory do |db|
        session = db.session
        session.execute('CREATE TABLE t (id i32 PRIMARY KEY, n i32, v text)')
        session.execute("INSERT INTO t SELECT g, g, 'a' FROM generate_series(1, 5) AS g")
        session.execute(setup) if setup
        session.max_scalar_bytes = units * UNIT + UNIT / 2
        session.execute(sql)
        true
      rescue JedNative::Error => error
        raise unless error.sqlstate == '54P04'
        false
      end
    end
  end

  def index_keys
    key = "length(repeat('x', #{UNIT} + 0 * n))"
    plain, unique = "CREATE INDEX ix ON t ((#{key}))", "CREATE UNIQUE INDEX ix ON t (id, (#{key}))"
    { [nil, plain] => 5, [nil, unique] => 10, [plain, 'REINDEX TABLE t'] => 5,
      [plain, "INSERT INTO t VALUES (10, 10, 'b')"] => 1, [unique, "INSERT INTO t VALUES (10, 10, 'b')"] => 2,
      [plain, "INSERT INTO t VALUES (10, 10, 'b'), (11, 11, 'b')"] => 2,
      [plain, "INSERT INTO t VALUES (10, 10, 'b') ON CONFLICT (id) DO UPDATE SET v = 'c'"] => 1,
      [plain, 'ALTER TABLE t ALTER COLUMN n TYPE i64'] => 5, [unique, 'ALTER TABLE t ALTER COLUMN n TYPE i64'] => 10 }.each do |(setup, sql), units|
      actual = reserved_units(setup, sql)
      raise "#{setup}: #{sql} reserved #{actual} units, not #{units}" unless actual == units
    end
  end

  # A columnar scan owes for its rows when it ends, so one that keeps none may finish past its
  # ceiling (cost.md §6).
  def ceilings
    JedNative.memory do |db|
      session = db.session
      session.execute('CREATE TABLE t (id i32 PRIMARY KEY, n i32)')
      session.execute('INSERT INTO t SELECT g, g FROM generate_series(1, 9) g')
      full = session.execute('SELECT id FROM t WHERE n > 99').cost
      session.max_cost = full - 1
      check(session, 'SELECT id FROM t WHERE n > 99' => [nil, full - 1],
                     'SELECT id FROM t WHERE n > 0' => ['54P01', full - 1])
      session.max_cost = 5
      check(session, 'SELECT id FROM t WHERE n > 99' => ['54P01', 5])
    end
  end

  # The ceiling is tested before each lookup of a join, also where none of them finds a row, and before
  # what is left of an expression after a subquery, as in Go and Rust. The shared corpus holds none of
  # these: TypeScript runs the join to its end, and whether a statement that costs exactly its ceiling may
  # finish is a matter of where a core looks.
  def tested_before_more_work
    JedNative.memory do |db|
      session = db.session
      session.execute('CREATE TABLE probes (id i32 PRIMARY KEY, k i32)')
      session.execute('INSERT INTO probes SELECT g, 1000 + g FROM generate_series(1, 20) g')
      session.execute('CREATE TABLE looked (id i32 PRIMARY KEY, v i32)')
      session.execute('INSERT INTO looked SELECT g, g FROM generate_series(1, 40) g')
      { 'SELECT a.id, b.id FROM probes a JOIN looked b ON b.id = a.k' => [41, 24],
        'SELECT CASE WHEN (SELECT b.k = 6 FROM probes b WHERE b.id = a.id) THEN 1 END FROM probes a WHERE a.id = 1' => [11, 11],
        'SELECT greatest(k, 1, (SELECT b.k FROM probes b WHERE b.id = a.id)) FROM probes a WHERE a.id = 1' => [10, 10] }.each do |sql, (cost, ceiling)|
        session.max_cost = 0
        check(session, sql => [nil, cost])
        session.max_cost = ceiling
        check(session, sql => ['54P01', ceiling])
      end
    end
  end

  def run
    ceilings
    tested_before_more_work
    failing_folds
    overflowing_moments
    unknown_units
    long_moments
    index_keys
    puts 'ruby-native accrual: ceilings, failed folds, overflowing and long moments, unknown units and index key reservations passed'
  end
end

NativeAccrualTests.run
