# frozen_string_literal: true

require_relative '../lib/jed_native'

# A view and a created table take their column types from the static pass over the
# query, which must agree with the types its plan gives the same expressions.
module NativeOutputTypeTests
  module_function

  EXPRESSIONS = <<~'SQL'.lines.map(&:chomp)
    s IS JSON
    s IS NOT JSON OBJECT WITH UNIQUE
    i - '10:00'
    '1 day' - i
    d - '2023-01-01'
    ts - '2023-01-01'
    '1 day' + ts
    -i
    d + i
    2 * i
    nullif(k, 0.5::f64)
    nullif(k, 1.5)
    nullif(k, 3)
    nullif(n, 1::f32)
    nullif(c, 'x')
    a || 1.5
    a || 1::i64
    a || NULL
    array_append(NULL, NULL)
    array_cat(NULL, NULL)
    ARRAY[NULL]
    ARRAY(SELECT NULL)
    (ARRAY[NULL])[1]
    jsonb_path_query_array('[1]', '$[*]', silent => true)
    jsonb_path_exists(path => '$', target => '1')
    (SELECT z FROM (SELECT o.id AS z) q)
    (SELECT max(q) FROM (SELECT x.r AS q FROM t x WHERE x.id = o.id) q)
  SQL
  AGGREGATES = <<~'SQL'.lines.map(&:chomp)
    stddev(r)
    var_pop(r)
    variance(id)
    avg(r)
    sum(r)
    string_agg(',', b)
    string_agg(b, ',')
    string_agg(c, ',')
    percentile_disc(0.5) WITHIN GROUP (ORDER BY n)
  SQL
  QUERIES = [
    'SELECT * FROM t x (k1, r1) NATURAL JOIN (SELECT 1 AS id, id AS k1 FROM t) y',
    'SELECT * FROM (SELECT s, id FROM t) x RIGHT JOIN (SELECT id, n FROM t) y USING (id)',
    'SELECT * FROM (SELECT id AS e FROM t) x JOIN (SELECT id AS f FROM t) y ON e = f, (SELECT s FROM t) z',
    'WITH RECURSIVE a(n) AS (SELECT n FROM b), b(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM b WHERE n < 3) SELECT n FROM a',
    'WITH RECURSIVE q(v) AS (SELECT 1.5 UNION ALL SELECT n FROM t, q WHERE false) SELECT v FROM q'
  ].freeze

  def texts(result)
    result.rows.map { |row| row.each_with_index.map { |value, index| value.nil? ? 'NULL' : JedNative::Types.format(value, result.column_types[index]) } }.sort
  end

  def check(session, query)
    expected = session.query(query)
    rows, types = texts(expected), expected.column_types
    names = types.each_index.map { |index| "c#{index}" }.join(', ')
    { 'VIEW' => "SELECT * FROM (#{query}) q (#{names})", 'TABLE' => query }.each do |kind, body|
      list = " (#{names})" if kind == 'TABLE'
      session.execute("CREATE #{kind} made#{list} AS #{body}")
      made = session.query('SELECT * FROM made')
      actual = [made.column_types, texts(made)]
      raise "#{kind} over #{query}: #{actual}, not #{[types, rows]}" unless actual == [types, rows]
      session.execute("DROP #{kind} made")
    end
  end

  def run
    JedNative.memory do |database|
      session = database.session
      session.execute('CREATE TABLE t (id i32 PRIMARY KEY, r f32, i interval, d date, ts timestamp, n decimal(6,2), k i16, a i32[], s varchar(5), c char(3), b bytea)')
      session.execute("INSERT INTO t VALUES (1, 1.5, '1 day', '2024-01-02', '2024-01-02', 1.5, 3, '{1,2}', '1', 'cd', '\\x01')")
      EXPRESSIONS.each { |expression| check(session, "SELECT #{expression} FROM t o") }
      AGGREGATES.each { |expression| check(session, "SELECT #{expression} FROM t o") }
      QUERIES.each { |query| check(session, query) }
    end
    puts 'ruby-native output types: a view and a created table have the types of their query'
  end
end

NativeOutputTypeTests.run
