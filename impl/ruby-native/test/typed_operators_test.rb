# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# Sorts, DISTINCT, windows, derived tables and set operations over typed columns and Integer keys. The
# corpus pins their rows and cost. This test pins that random queries answer as the row operators do,
# wherever a limit falls.
module NativeTypedOperatorsTests
  module_function

  ROW_OPERATORS = { :@native_compilation_disabled => true }.freeze
  TYPED = { :@native_compilation_immediate => true }.freeze

  TABLE = <<~SQL
    CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i64, n numeric(12,2), free numeric, f f64, c text, day date, at timestamp,
      flag boolean, name varchar(8), pad char(4), g f64)
  SQL
  VALUES = {
    a: -> (r) { r.rand(12) - 4 }, b: -> (r) { [r.rand(5), -r.rand(10**13), 9 * 10**17, -(2**63)].sample(random: r) },
    n: -> (r) { ["#{r.rand(2000) - 900}.25", '0', '12345678.90', '1.50'].sample(random: r) },
    free: -> (r) { ['1.5', '1.50', '0', '-0.001', '123456789012345678901234', r.rand(9).to_s].sample(random: r) },
    f: -> (r) { ['0', "'-0'", "'nan'", "'inf'", "'-inf'", '1.5', r.rand.to_s].sample(random: r) },
    c: -> (r) { "'#{%w[a bb Ab été é].sample(random: r)}#{r.rand(4)}'" },
    day: -> (r) { ["'2024-0#{1 + r.rand(9)}-11'", "'infinity'", "'-infinity'"].sample(random: r) },
    at: -> (r) { ["'2024-01-01 0#{r.rand(9)}:00:00'", "'infinity'"].sample(random: r) },
    flag: -> (r) { r.rand(2).zero?.to_s }, name: -> (r) { "'n#{r.rand(5)}'" }, pad: -> (r) { "'p#{r.rand(3)}'" },
    # Without the values that a Hash and SQL group differently.
    g: -> (r) { ['0', "'inf'", "'-inf'", '1.5', '-2.25', (r.rand(5) / 4.0).to_s].sample(random: r) }
  }.freeze
  COLUMNS = ['id', *VALUES.keys.map(&:to_s)].freeze
  NUMBERS = %w[id a b n free f g].freeze

  def assert(value, message) = (raise(message) unless value)

  def fill(database, count, nulls)
    random = Random.new(count)
    session = database.session
    session.execute(TABLE)
    (1..count).each_slice(100) do |ids|
      rows = ids.map { |id| "(#{[id * 2, *VALUES.values.map { |value| nulls && random.rand(6).zero? ? 'NULL' : value.call(random) }].join(', ')})" }
      session.execute("INSERT INTO t VALUES #{rows.join(', ')}")
    end
    session.close
  end

  def stores(count, nulls)
    JedNative.memory do |database|
      fill(database, count, nulls)
      yield database, :memory
    end
    Dir.mktmpdir('jed-typed-operators-') do |directory|
      path = File.join(directory, 'operators.jed')
      JedNative.create(path) { |database| fill(database, count, nulls) }
      JedNative.open(path) { |database| yield database, :file }
    end
  end

  def spell(value)
    case value
    when Float then [value.nan? ? Float::NAN : value].pack('G')
    when Array then value.map { |part| spell(part) }
    when JedNative::Decimal then value.to_s
    when String then [String.new(value), value.class]
    else value
    end
  end

  # Writes random queries.
  class Writer
    def initialize(random) = @random = random
    def pick(*choices) = choices[@random.rand(choices.length)]
    def some(list, most = 3) = list.sample(1 + @random.rand(most), random: @random)
    def direction = "#{pick('', '', ' DESC')}#{pick('', '', ' NULLS FIRST', ' NULLS LAST')}"
    def order(list) = list.map { |item| "#{item}#{direction}" }.join(', ')
    def limit = pick('', '', " LIMIT #{@random.rand(20)}", " LIMIT #{@random.rand(20)} OFFSET #{@random.rand(9)}")

    def condition(prefix = '')
      case @random.rand(12)
      when 0, 1 then "#{prefix}a #{pick('<', '>', '=')} #{@random.rand(8) - 3}"
      when 2 then "#{prefix}c > 'b'"
      when 3 then "#{prefix}id BETWEEN #{@random.rand(100)} AND #{100 + @random.rand(400)}"
      when 4 then "#{prefix}n > 0 AND #{prefix}flag"
      when 5 then "100 / (#{prefix}a + #{pick(1, 40)}) > 2"
      when 6 then "lower(#{prefix}c) <> 'a1'"
      when 7, 8 then pattern(prefix)
      when 9, 10
        free = "#{prefix}free #{pick('', '', '* 2', '- 0.75', "+ #{prefix}n", "* #{prefix}a", '/ 3')}"
        "#{free} #{pick('<', '>=', '=', '<>')} #{pick('1', '2.5', '-3', "#{prefix}n", "#{prefix}a", "#{prefix}free")}#{pick('', " AND 100 / (#{prefix}a + #{pick(1, 40)}) > 2")}"
      else "#{prefix}b IS NOT NULL OR #{prefix}flag"
      end
    end

    # A pattern is paid for by the first row that meets it, wherever a run ends.
    def pattern(prefix = '')
      match = "#{prefix}#{pick('c', 'name')} #{pick('~', '!~', '~*', '!~*')} #{pick("'b[0-2]'", "'^[a-c]+1$'", "'(n|b)[^3]'")}"
      pick(match, "#{prefix}a > 3 AND #{match}", "#{match} AND 100 / (#{prefix}a + #{pick(1, 40)}) > 2", "#{match} OR #{prefix}id < 90",
           "#{prefix}name ~ ('n' || #{prefix}a::text)", "regexp_replace(#{prefix}c, '[0-9]', '#') <> 'a#'")
    end

    # The table, or a block over it with the same columns.
    def table
      pick('t', 't', 't', "(SELECT * FROM t#{where}) AS t",
           "(SELECT id, a + 1 AS a, b, n * 2 AS n, free, f, c, day, at, NOT flag AS flag, name, pad, g * 2 AS g FROM (SELECT * FROM t#{where}) y) AS t")
    end

    def where = pick('', " WHERE #{condition}", " WHERE #{condition}", " WHERE #{pick('a', 'b')} IN (SELECT a FROM t WHERE id < #{@random.rand(60)})",
                     " WHERE #{single_value}")

    # A comparison with a scalar subquery, whose value may be NULL or an error.
    def single_value
      column = pick(*%w[a b n free f day at])
      value = "(SELECT #{pick('min', 'max', *(%w[avg sum] unless %w[day at].include?(column)))}(#{column}) FROM t WHERE id < #{pick(0, 30, 400)})"
      value = "(SELECT #{column} FROM t WHERE id < #{pick(2, 2, 2, 3)})" if @random.rand(4).zero?
      return "a < 5 AND NOT EXISTS (SELECT 1 FROM t WHERE id < 0)" if @random.rand(8).zero?
      operator = pick(*%w[= <> < <= > >=])
      pick("#{column} #{operator} #{value}", "#{value} #{operator} #{column}", "a > 20 AND #{column} #{operator} #{value}")
    end

    def window
      partition = pick('', "PARTITION BY #{some(COLUMNS, 2).join(', ')} ")
      keys = pick('', "ORDER BY #{order(some(COLUMNS, 2))}", "ORDER BY #{order(['id'])}")
      frame = " #{pick('RANGE', 'GROUPS', 'ROWS')} BETWEEN #{pick('1 PRECEDING', 'CURRENT ROW')} AND #{pick('CURRENT ROW', '1 FOLLOWING', 'UNBOUNDED FOLLOWING')}"
      frame = '' if keys.empty? || frame.include?('RANGE') && frame.match?(/1 /)
      frame = pick(frame, frame, '', '', '', ' ROWS UNBOUNDED PRECEDING', ' ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING',
                   " ROWS BETWEEN #{@random.rand(3)} PRECEDING AND CURRENT ROW", ' ROWS BETWEEN 1 PRECEDING AND 2 FOLLOWING',
                   ' ROWS BETWEEN 2 FOLLOWING AND 3 FOLLOWING', ' ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING EXCLUDE CURRENT ROW')
      if @random.rand(4).zero?
        # Distances between keys, of which only integers are read by column.
        keys = "ORDER BY #{order([pick('a', 'a', 'id', 'b', 'n', 'f')])}"
        frame = " RANGE BETWEEN #{pick('2 PRECEDING', '0 PRECEDING', '1 FOLLOWING', 'CURRENT ROW', 'UNBOUNDED PRECEDING')} AND #{pick('1 FOLLOWING', '3 FOLLOWING', 'UNBOUNDED FOLLOWING')}"
      end
      call = case @random.rand(12)
             when 11 then "nth_value(#{pick(*COLUMNS)}, #{pick(1, 2, 2, 5)})"
             when 9 then "#{pick('sum', 'min', 'max', 'count', 'avg')}(#{pick('a * 2', 'a + id', 'a % 3', 'n * 2', '100 / a')})"
             when 10 then "#{pick('sum(a)', 'count(*)', 'count(c)', 'min(b)', 'avg(n)', 'sum(a + 1)')} FILTER (WHERE #{pick('a > 5', 'flag', 'id % 3 = 1 AND b > 0', '10 / a > 1')})"
             when 0 then "#{pick('row_number', 'rank', 'dense_rank', 'percent_rank', 'cume_dist')}()"
             when 1 then "ntile(#{pick(1, 3, 7, 1000)})"
             when 2 then "#{pick('lag', 'lead')}(#{pick(*COLUMNS)}#{pick('', ', 2', ', 0', ', -1')})"
             when 3 then "lag(a, 1, 77)"
             when 4 then "#{pick('first_value', 'last_value')}(#{pick(*COLUMNS)})"
             when 5 then "count(#{pick('*', *COLUMNS)})"
             when 6 then "#{pick('min', 'max')}(#{pick(*(COLUMNS - ['flag']))})"
             else "#{pick('sum', 'avg')}(#{pick(*NUMBERS)})"
             end
      "#{call} OVER (#{partition}#{keys}#{frame})"
    end

    def fold
      order = " ORDER BY #{order(some(COLUMNS, 2))}"
      call = case @random.rand(12)
             when 0 then "count(#{pick('*', *COLUMNS)})"
             when 1, 2 then "#{pick('sum', 'avg', 'sum', 'stddev_pop')}(#{pick(*NUMBERS, 'a + 1', 'free * 2')})"
             when 3 then "#{pick('min', 'max')}(#{pick(*(COLUMNS - ['flag']), 'upper(c)')})"
             when 4 then "string_agg(c, #{pick("','", "''", 'name', 'NULL')}#{pick('', order, order)})"
             when 5 then "array_agg(#{pick(*COLUMNS, 'n * 2')}#{pick('', order, order)})"
             when 6 then "array_agg(DISTINCT #{pick('a', 'c', 'free', 'f', 'day')})"
             when 7 then "#{pick('jsonb_agg', 'json_agg')}(#{pick('a', 'free', 'c', 'at')}#{pick('', order)})"
             when 8 then "percentile_cont(#{pick('0', '0.5', '0.9')}) WITHIN GROUP (ORDER BY #{pick(*NUMBERS)}#{direction})"
             when 9 then "percentile_disc(#{pick('0', '0.5', '0.9', '1')}) WITHIN GROUP (ORDER BY #{pick(*COLUMNS)}#{direction})"
             when 10 then "mode() WITHIN GROUP (ORDER BY #{pick(*COLUMNS)}#{direction})"
             else "#{pick('sum', 'count', 'avg')}(DISTINCT #{pick('a', 'b', 'free', 'n')})"
             end
      "#{call}#{" FILTER (WHERE #{pick('a > 3', 'flag', '10 / a > 1')})" if @random.rand(5).zero?}"
    end

    def folds
      keys = some(COLUMNS - ['id'] + ['a % 3', 'upper(c)'], 3)
      list = keys.join(', ')
      sets = pick(list, list, "ROLLUP (#{list})", "CUBE (#{list})", "GROUPING SETS ((#{list}), (#{keys.last}), ())")
      calls = Array.new(1 + @random.rand(3)) { fold }
      return "SELECT #{calls.join(', ')} FROM #{table}#{where}" if @random.rand(5).zero?
      calls << "grouping(#{list})" unless sets == list
      "SELECT #{list}, #{calls.join(', ')} FROM #{table}#{where} GROUP BY #{sets}#{pick('', '', ' HAVING count(*) > 1')}"
    end

    # An expression over a row and, if given, over a number computed beside it.
    def computed(value = nil)
      number = value || pick(*%w[a b n free id])
      other = pick('nullif(a, 0)', 'nullif(n, 0)', 'nullif(free, 0)', 'id', 'id', '3', '0.5', '100.0', '(a + 100)', 'a')
      case @random.rand(value ? 9 : 14)
      when 0 then "#{number} / #{other}::numeric"
      when 1 then "round(100.0 * #{number} / #{other}, #{pick(0, 2, 5)})"
      when 2 then "#{other} #{pick('+', '-', '*')} #{number}"
      when 3 then "CASE WHEN #{pick('a > 3', 'flag', "#{number} IS NULL")} THEN #{number} / 7.0 ELSE #{other} END"
      when 4 then "coalesce(#{number}, #{other}) * 2"
      when 5 then "round(#{other}::numeric, 1) - #{number}"
      when 6 then "#{number} #{pick('<', '>=', '=', '<>')} #{other}"
      when 7 then "#{number}::text || c"
      when 8 then "round(#{number} / 3.0, 1) / #{other}"
      when 9 then pick("c || '-' || a::text", 'upper(c) || name', "lpad(c, 6, '0')", 'name || c', 'length(c) + a')
      when 10 then pick("jsonb_build_object('k', a, 'n', #{number}, 't', c)", "json_build_array(#{number}, day, name)", 'to_jsonb(at)', "jsonb_build_object(c, #{number})", 'day + a', 'day', 'at', "extract(year FROM day)", "coalesce(day, '2020-01-01')")
      when 11 then pick('f * 2', 'g + 0.5', 'g * g', 'f > g', 'pad', 'name')
      when 12 then pick(pattern, "CASE WHEN #{pattern} THEN a END", "regexp_replace(c, '[a-b]+', 'z') || name")
      else pick('10 / a', 'a % 3', '-b', 'abs(a)', 'greatest(a, id)', 'a IN (1, 2, 5)', 'flag AND a > 2')
      end
    end

    # Projections that are computed after a sort, a join, a window or a grouping.
    def projected
      list = Array.new(pick(1, 1, 2, 3)) { computed }.join(', ')
      rows = "#{table}#{where}"
      case @random.rand(5)
      when 0 then "SELECT id, #{list} FROM #{rows} ORDER BY #{order(some(COLUMNS + ['a % 3'], 2))}#{limit}"
      when 1 then "SELECT id, #{computed(window)}#{pick('', ", #{list}")} FROM #{rows}#{pick('', ' ORDER BY id', ' ORDER BY id LIMIT 90')}"
      when 2 then "SELECT t.id, #{list} FROM #{table} JOIN (SELECT id AS key, a AS w FROM t) u ON u.key = t.#{pick('id', 'a')}#{where}#{pick('', ' ORDER BY t.id')}"
      when 3
        key = pick('id', 'id', 'id % 97', 'a', 'c')
        value = pick('sum(b)', 'sum(n)', 'sum(free)', 'count(*)', 'avg(n)', 'max(free)', 'max(b) - min(a)')
        "SELECT #{key} AS k, #{value} / #{pick('count(*)', 'sum(a)', '3.0')}, round(#{value} * 1.0 / #{pick('count(*)', 'nullif(sum(a), 0)')}, 2) FROM #{rows} GROUP BY #{key}"
      else "SELECT DISTINCT #{list} FROM #{rows}"
      end
    end

    def query
      return folds if @random.rand(5).zero?
      return projected if @random.rand(4).zero?
      case @random.rand(19)
      when 0, 1, 2
        "SELECT #{some(COLUMNS + ['a + 1', 'length(c)'], 4).join(', ')} FROM #{table}#{where} ORDER BY #{order(some(COLUMNS + ['a % 3'], 3))}#{limit}"
      when 3, 4, 5 then "SELECT id, #{Array.new(pick(1, 1, 2)) { window }.join(', ')} FROM #{table}#{where}#{pick('', ' ORDER BY id')}"
      when 6, 7
        columns = some(COLUMNS - ['id'], 3)
        "SELECT DISTINCT #{columns.join(', ')} FROM #{table}#{where}#{pick('', " ORDER BY #{order(columns)}")}#{limit}"
      when 12
        keys = some(COLUMNS - ['id'], 2)
        "SELECT DISTINCT ON (#{keys.join(', ')}) #{some(COLUMNS).join(', ')} FROM #{table}#{where} ORDER BY #{order(keys + pick([], ['id']))}#{limit}"
      when 8 then "SELECT x.k, x.s FROM (SELECT a AS k, id + a AS s FROM #{table}#{where}) x WHERE x.s > #{@random.rand(200)}#{pick('', ' ORDER BY x.k, x.s')}"
      when 9
        "WITH x AS (SELECT a % 5 AS k, b AS v, n, c FROM #{table}#{where}) SELECT k, count(*), min(v), sum(n), max(c) FROM x#{pick('', ' WHERE k > 0')} GROUP BY k"
      when 17, 18
        value = "#{pick('count', 'count', 'sum', 'max')}(DISTINCT #{pick('a', 'b', 'a % 5', 'g', 'f')})"
        value = "count(DISTINCT #{pick('c', 'name', 'flag', 'upper(c)')})" if @random.rand(3).zero?
        calls = [value, *some(['count(*)', 'sum(a)', 'min(b)', 'max(id)', 'count(c)', 'sum(b)', 'avg(a)'], 2)].shuffle(random: @random)
        key = pick(nil, 'a', 'c', 'flag, day', 'a % 3', 'g')
        "SELECT #{[key, *calls].compact.join(', ')} FROM #{table}#{where}#{" GROUP BY #{key}" if key}"
      when 15, 16
        key = pick('a', 'c', 'a % 5', 'day', 'g', 'g * 2', 'f')
        having = pick('', ' HAVING count(*) > 1')
        pick("SELECT #{key} AS k, #{pick('sum(sum(b))', 'sum(count(*))', 'rank()')} OVER (ORDER BY #{key}) FROM #{table}#{where} GROUP BY #{key}#{having}",
             "SELECT DISTINCT count(*), min(a) FROM #{table}#{where} GROUP BY #{key}#{having}",
             "SELECT #{key} AS k, sum(b) AS s, count(*) AS n, max(free) AS m FROM #{table}#{where} GROUP BY #{key}#{having} ORDER BY #{pick('s DESC, k', 'm, k', 'n, k DESC', 'k')}#{limit}")
      when 14
        text = pick("upper(c)", "c || 'x'", 'lower(name)', "coalesce(c, name)")
        pick("SELECT #{text} AS k, count(*), max(b), min(#{pick('c', text)}) FROM #{table}#{where} GROUP BY 1",
             "SELECT DISTINCT #{text} AS k#{pick('', ', a')} FROM #{table}#{where}#{pick('', ' ORDER BY 1')}",
             "SELECT id, #{text} AS k FROM #{table}#{where} ORDER BY #{text}, id#{limit}")
      when 13
        inner = "SELECT a AS k, c, count(*) AS n, sum(b) AS s, avg(n) AS v, min(day) AS d FROM #{table}#{where} GROUP BY a, c"
        inner = "SELECT a AS k, c, b AS n, n AS s, free AS v, day AS d FROM t UNION ALL SELECT a, 'x', id, n + 1, 1.5, day FROM #{table}" if @random.rand(2).zero?
        inner = "SELECT a AS k, name AS c, b AS n, n AS s, free AS v, day AS d FROM #{table}" if @random.rand(4).zero?
        "WITH x AS #{pick('MATERIALIZED', 'MATERIALIZED', 'NOT MATERIALIZED')} (#{inner}) SELECT #{pick('k', 'c', 'd', "upper('z' || c)", "coalesce(c, k::text)")}, count(*), sum(#{pick('n', 's', 'v')}), max(#{pick('n', 's', 'v', 'c')}) FROM x#{pick('', ' WHERE k > 0', ' WHERE s > 1', ' WHERE s > (SELECT avg(s) FROM x)', ' WHERE k IN (SELECT a FROM t WHERE id < 30)')} GROUP BY 1"
      when 10 then "WITH x AS (SELECT a, n FROM #{table}#{where}) SELECT count(*), sum(n), min(a) FROM x WHERE a < (SELECT max(a) FROM x)"
      else
        columns = some(COLUMNS - ['id'], 2)
        names = columns.join(', ')
        sets = "SELECT #{names} FROM #{table}#{where} #{pick('UNION', 'UNION', 'UNION ALL', 'INTERSECT', 'INTERSECT ALL', 'EXCEPT', 'EXCEPT ALL')} SELECT #{names} FROM #{table}#{where}"
        sets + pick('', " ORDER BY #{order(columns)}#{limit}")
      end
    end
  end

  # The memory account of the last statement, whose peak is part of its answer.
  module Accounts
    LAST = []
    def initialize(*) = (super; LAST.replace([self]))
  end
  JedNative::QueryMemoryAccount.prepend(Accounts)

  def outcome(database, sql, api, options)
    session = database.session
    Accounts::LAST.clear
    options.each { |name, value| name.start_with?('@') ? session.engine.instance_variable_set(name, value) : session.public_send("#{name}=", value) }
    rows = []
    result = begin
      cursor = api == :query ? session.query(sql) : session.execute(sql)
      cursor.each { |row| rows << row.to_a }
      [:ok, cursor.cost]
    rescue JedNative::Error => error
      [error.sqlstate]
    end
    # How many rows a cursor hands out before a limit stops it depends on the operator.
    rows = [] unless result[0] == :ok
    # An operator may owe a whole run of rows when its error comes.
    [*result, *([session.lifetime_cost, Accounts::LAST[0]&.peak] if result[0] == :ok), spell(rows)]
  ensure
    session&.close
  end

  def same_answers(database, sql, api, options)
    expected, actual = [ROW_OPERATORS, TYPED].map { |mode| outcome(database, sql, api, mode.merge(options)) }
    assert(actual == expected, "#{sql} with #{options} through #{api}: #{actual.inspect[0, 400]} is not #{expected.inspect[0, 400]}")
    actual
  end

  # Each store has a process of its own, as they take the longest here.
  def random_queries_answer_as_the_row_operators_do(seed, queries)
    processes = %i[memory file].map { |store| fork { random_queries_in(store, seed, queries) } }
    assert(processes.map { |pid| Process.wait2(pid).last.success? }.all?, 'a random query answered otherwise')
  end

  def random_queries_in(only, seed, queries)
    random = Random.new(seed)
    writer = Writer.new(random)
    [[260, true], [120, false], [1, true]].each do |count, nulls|
      stores(count, nulls) do |database, store|
        next unless store == only
        (count == 1 ? 40 : queries).times do
          sql = writer.query
          api = writer.pick(:query, :execute)
          outcome = same_answers(database, sql, api, {})
          next unless outcome[0] == :ok
          cost = outcome[1]
          [cost, cost + 1, 1 + random.rand(cost + 1), 1 + random.rand(cost + 1)].each { |ceiling| same_answers(database, sql, api, max_cost: ceiling) }
          peak = same_answers(database, sql, api, max_query_memory_bytes: 10_000_000)[-2]
          [1000 + random.rand(60_000), peak, peak - 1].each { |bytes| same_answers(database, sql, api, max_query_memory_bytes: bytes) if bytes.positive? }
          [256, 5000].each { |bytes| same_answers(database, sql, api, work_mem: bytes) }
          same_answers(database, sql, api, work_mem: 256, max_query_memory_bytes: 60_000)
        end
      end
    end
  end

  # Shapes that once charged or ran otherwise than the row operators.
  NAMED = [
    'SELECT x.id, y.a, x.free / 3 FROM t x JOIN t y ON x.a = y.a AND x.id > 100 ORDER BY y.day DESC, x.id, y.id LIMIT 90 OFFSET 5',
    'SELECT id, b * 100.0 / sum(b) OVER (PARTITION BY a), round(100.0 * a / count(*) OVER (), 1) FROM t WHERE id > 400',
    'SELECT id, free / 3, n / nullif(a, 0), day FROM t ORDER BY b, id',
    "SELECT id FROM t WHERE f = (SELECT avg(f) FROM t WHERE id < 90)",
    "SELECT upper('z' || k::text) AS label, count(*) FROM (SELECT a + 1 AS k FROM t) x GROUP BY 1 ORDER BY 1 LIMIT 4",
    "SELECT a, count(DISTINCT c), sum(id), count(*) FROM t GROUP BY a",
    'SELECT g, a, count(*), sum(id) FROM t GROUP BY g, a ORDER BY g, a',
    'SELECT f, count(*), sum(id) FROM t GROUP BY f ORDER BY f',
    'SELECT DISTINCT g FROM t ORDER BY g DESC',
    'SELECT DISTINCT f FROM t ORDER BY f',
    'SELECT id, sum(h) OVER (PARTITION BY a ORDER BY id), avg(h) OVER (ORDER BY day) FROM (SELECT id, a, day, id / 7.0::f64 AS h FROM t) x',
    "SELECT id, sum(a * 2) OVER (ORDER BY id), count(*) FILTER (WHERE a > 5) OVER (ORDER BY id) FROM t",
    'SELECT flag, mode() WITHIN GROUP (ORDER BY free) FROM t GROUP BY flag',
    'SELECT a, mode() WITHIN GROUP (ORDER BY flag), mode() WITHIN GROUP (ORDER BY flag DESC) FROM t GROUP BY a',
    'SELECT id, sum(free) OVER (PARTITION BY a ORDER BY id), avg(free) OVER (ORDER BY id) FROM t',
    'SELECT DISTINCT free, a / 2 FROM t',
    'SELECT a, min(c) FROM (SELECT * FROM t) x WHERE a + 40 < 2 GROUP BY a',
    # The scan owes its page only after the last row, so a subquery of the first row may spend the rest of a ceiling.
    'SELECT a % 3, count(*) FROM t WHERE EXISTS (SELECT 1 FROM t WHERE id > 9000) GROUP BY a % 3'
  ].freeze

  def named_queries_answer_as_the_row_operators_do
    stores(260, true) do |database, _|
      NAMED.each do |sql|
        cost = same_answers(database, sql, :query, {})[1]
        ceilings = sql.include?('EXISTS') ? [1, 2, 3] : [cost, cost - 1, cost / 2]
        ceilings.each { |ceiling| same_answers(database, sql, :query, max_cost: ceiling) }
        same_answers(database, sql, :query, work_mem: 256)
      end
    end
  end

  # Columns that a program takes as the evaluator reads them.
  UNTYPED = [
    'SELECT * FROM u', 'SELECT id, doc, list FROM u WHERE id % 3 = 0', "SELECT doc ->> 'a', list[1] + 1, lower(span) FROM u",
    "SELECT count(*) FROM u WHERE doc @> '{\"a\": 3}'", 'SELECT count(*), sum(array_length(list, 1)) FROM u WHERE 5 = ANY(list)',
    'SELECT id, raw, wait * 2, text FROM u WHERE wait > interval \'50 minutes\'', 'SELECT span, pad || \'x\', doc || \'{"z": 1}\' FROM u LIMIT 40',
    'SELECT id, doc, words FROM u ORDER BY id DESC LIMIT 7', 'SELECT list, count(*) FROM u GROUP BY list', 'SELECT id, list || id, ARRAY[id, 1] FROM u WHERE list IS NOT NULL',
    'SELECT x.id, y.doc, y.list FROM u x JOIN u y ON y.id = x.id + 1', 'SELECT id, lag(doc) OVER (ORDER BY id), count(list) OVER (PARTITION BY id % 5) FROM u',
    'SELECT id, 10 / (id - 211), doc FROM u',
    'SELECT count(*), count(place) FROM u WHERE place IS NOT NULL', "SELECT id, state, (place).x FROM u WHERE state > 'open'", 'SELECT state, count(*), max(id) FROM u GROUP BY state', 'SELECT id, place, state FROM u ORDER BY state, id LIMIT 30'
  ].freeze

  def fill_untyped(database)
    session = database.session
    session.execute("CREATE TYPE phase AS ENUM ('open', 'held', 'shut')")
    session.execute('CREATE TYPE spot AS (x i32, name text)')
    session.execute('CREATE TABLE u (id i32 PRIMARY KEY, doc jsonb, text json, list i32[], words text[], span i32range, wait interval, raw bytea, pad char(5), state phase, place spot)')
    rows = (1..420).map do |id|
      # The last rows have values that are compressed or kept outside the leaf.
      long = 'xyz ' * (id > 380 ? 900 : 1)
      values = ["'{\"a\": #{id % 9}, \"t\": \"#{long}é\"}'", "'[#{id}, {\"b\": 1.50}]'", id % 4 == 0 ? "'[2:3]={5,6}'" : "'{#{id % 6},NULL,#{id}}'", "'{a#{id % 5},\"b,\"}'",
                id % 7 == 0 ? "'empty'" : "'[#{id % 40},#{id % 40 + 5})'", "interval '#{id} minutes'", "decode('#{format('%06x', id * 977)}', 'hex')", "'p#{id % 3}'", "'#{%w[open held shut][id % 3]}'", "ROW(#{id % 5}, #{id % 6 == 0 ? 'NULL' : "'#{long}'"})"]
      "(#{[id, *values.each_with_index.map { |value, index| (id + index) % 11 == 0 ? 'NULL' : value }].join(', ')})"
    end
    session.execute("INSERT INTO u VALUES #{rows.join(', ')}")
    session.close
  end

  def columns_without_a_typed_form_answer_as_rows_do
    Dir.mktmpdir('jed-typed-operators-') do |directory|
      path = File.join(directory, 'untyped.jed')
      JedNative.create(path) { |database| fill_untyped(database) }
      JedNative.memory do |resident|
        fill_untyped(resident)
        JedNative.open(path) do |paged|
          [resident, paged].product(UNTYPED).each do |database, sql|
            outcome, cost = same_answers(database, sql, :query, {})
            next unless outcome == :ok
            ceilings = sql.include?('EXISTS') ? [1, 2, 3] : [cost, cost - 1, cost / 2]
        ceilings.each { |ceiling| same_answers(database, sql, :query, max_cost: ceiling) }
            [2_000, 60_000].each { |bytes| same_answers(database, sql, :execute, max_query_memory_bytes: bytes) }
            same_answers(database, sql, :query, work_mem: 256)
          end
        end
      end
    end
  end

  # Timestamps read in the session's zone, f64 functions and values as text.
  ZONED = [
    "SELECT id, date_trunc('day', tz), date_trunc('month', tz), date_trunc('week', at), date_trunc('hour', tz) FROM z",
    'SELECT id, extract(hour FROM tz), extract(day FROM tz), extract(year FROM tz), extract(dow FROM at) FROM z',
    'SELECT id, tz::text, at::text, day::text, tz::date, tz::timestamp, at::timestamptz, day::timestamptz FROM z',
    "SELECT id, date_trunc('millennium', tz)::text, extract(epoch FROM at)::text FROM z",
    "SELECT date_trunc('quarter', tz) AS q, count(*), min(tz) FROM z GROUP BY 1 ORDER BY 1",
    "SELECT count(*) FROM z WHERE tz::date > '2021-06-01' AND extract(minute FROM tz) < 40",
    "SELECT id, tz AT TIME ZONE 'America/New_York', at AT TIME ZONE 'Australia/Lord_Howe', date_trunc('day', tz AT TIME ZONE '+05:30') FROM z",
    "SELECT id, tz + interval '1 day', tz - interval '36 hours', interval '2 days 5 minutes' * (id % 3) + tz, tz + interval '1 month' FROM z",
    'SELECT id, f::text, (id % 2 = 0)::text, (id / 4.0)::text FROM z', 'SELECT id, f / (id % 9 + 1), abs(f), floor(f), ceil(f) FROM z',
    'SELECT id, sqrt(f), ln(f), exp(f), log10(f) FROM z WHERE f > 0 AND f < 300', 'SELECT id, sqrt(f) FROM z', 'SELECT id, 1 / f FROM z', 'SELECT id, exp(f) FROM z'
  ].freeze

  def the_session_zone_reaches_a_program
    root = File.expand_path('../../..', __dir__)
    zones = JedNative::Environment.new.load_time_zone_data(File.binread(File.join(root, 'spec/tz/fixtures/tzdata.jtz')))
    JedNative.memory(environment: zones) do |database|
      session = database.session
      session.execute('CREATE TABLE z (id i32 PRIMARY KEY, tz timestamptz, at timestamp, day date, f f64)')
      # Half an hour apart around the days on which New York changes its offset.
      { 0 => '2021-03-13 22:00:00', 100 => '2021-11-06 20:00:00', 200 => '1969-12-31 12:00:00.000001' }.each do |first, start|
        session.execute("INSERT INTO z SELECT g, (timestamp '#{start}' + g % 100 * interval '30 minutes') AT TIME ZONE 'UTC', timestamp '#{start}' + g * interval '7 hours', " \
                        "date '2021-01-01' + g, (g - 20) / 3.0 FROM generate_series(#{first + 1}, #{first + 100}) AS s(g)")
      end
      finite = ZONED.map { |sql| ['UTC', 'America/New_York', 'Australia/Lord_Howe', '+03:30'].map { |zone| answers_in(database, sql, zone) } }
      assert(finite[0].uniq.length == 4, 'the zone of the session did not reach date_trunc')
      session.execute("INSERT INTO z VALUES (900, 'infinity', '-infinity', 'infinity', 'NaN'), (901, NULL, NULL, NULL, NULL), (902, '-infinity', 'infinity', '-infinity', '-Infinity')")
      ZONED.each { |sql| answers_in(database, sql, 'America/New_York') }
      session.close
      programs_need_no_evaluator(database)
    end
  end

  # Tallies the windows that the entry operators compute, what programs leave to the evaluator, and the rows
  # that a filter or a sort takes one by one.
  module Rows
    TALLY = Hash.new(0)
    def evaluate_apart(*) = (TALLY[:evaluated] += 1; super)
    def evaluate_window_partition(*) = (TALLY[:partitions] += 1; super)
    def keep_rows(*) = (TALLY[:filtered] += 1; super)
    def sort_rows(*) = (TALLY[:sorted] += 1; super)
  end
  JedNative::Engine.prepend(Rows)

  PROGRAMS = [
    "SELECT date_trunc('day', tz AT TIME ZONE 'America/New_York'), tz - interval '7 days', tz + (id % 3) * interval '1 day' FROM z WHERE id < 900",
    "SELECT date_trunc('day', tz), date_trunc('month', tz), extract(hour FROM tz), tz::text, tz::date, at::timestamptz FROM z WHERE id < 900",
    'SELECT f::text, at::text, (id / 4.0)::text, sqrt(abs(f)), exp(f / 100), ln(abs(f) + 1), floor(f), f / 2.0::f64 FROM z WHERE id < 900'
  ].freeze
  PASSES = [
    'SELECT id, sum(id) OVER (ORDER BY id RANGE BETWEEN 5 PRECEDING AND CURRENT ROW), avg(f) OVER (ORDER BY id ROWS 6 PRECEDING) FROM z WHERE id < 900',
    'SELECT id, nth_value(f, 2) OVER (ORDER BY id), sum(id * 2) OVER (ORDER BY id ROWS 3 PRECEDING) FROM z',
    'SELECT id FROM z WHERE id > 3 ORDER BY id % 7, f LIMIT 9',
    'SELECT x.id, x.g FROM (SELECT id, f * 2 AS g FROM z WHERE id < 900) x WHERE x.g > 5'
  ].freeze

  # The answers of the row operators are the same, so only a tally shows which of them ran.
  def programs_need_no_evaluator(database)
    (PROGRAMS + PASSES).product([{}, { max_cost: 10_000_000, max_query_memory_bytes: 100_000_000 }]).each do |sql, limits|
      Rows::TALLY.clear
      result = outcome(database, sql, :query, TYPED.merge(limits, timezone: 'America/New_York'))
      assert(result[0] == :ok && Rows::TALLY.empty?, "#{sql} with #{limits} was left to #{Rows::TALLY}, #{result[0]}")
    end
  end

  def answers_in(database, sql, zone)
    outcome, cost, *rest = same_answers(database, sql, :query, timezone: zone)
    [cost - 1, cost / 2].each { |ceiling| same_answers(database, sql, :query, timezone: zone, max_cost: ceiling) } if outcome == :ok
    [outcome, cost, rest]
  end

  def run
    the_session_zone_reaches_a_program
    columns_without_a_typed_form_answer_as_rows_do
    named_queries_answer_as_the_row_operators_do
    random_queries_answer_as_the_row_operators_do(Integer(ENV.fetch('SEED', '1')), Integer(ENV.fetch('QUERIES', '60')))
    puts 'ruby-native typed operators: random queries, ceilings, query memory and spilling passed'
  end
end

NativeTypedOperatorsTests.run
