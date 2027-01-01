# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# The shared corpus pins rows, errors and cost. These tests pin what it cannot see: that typed columns
# hold what the rows hold, that the column lane answers exactly as the row lanes do wherever a limit
# falls, what a cursor has paid between pulls, and the bounds of the decoded columns.
module NativeCompiledColumnsTests
  module_function

  Off = { :@native_compilation_disabled => true }.freeze
  On = { :@native_compilation_immediate => true }.freeze
  # The row lanes in their compiled form.
  Rows = { :@native_compilation_immediate => true, :@native_columns_disabled => true }.freeze

  # Counts how the column lane left each block it was asked about.
  module Observed
    TALLY = Hash.new(0)
    PLANS = []
    def column_plan(plan)
      super.tap do |columnar|
        TALLY[columnar ? columnar.bulk? ? :bulk : :compiled : :declined] += 1
        PLANS << columnar if columnar && !columnar.bulk?
      end
    end
    def discard_column_run(attempt) = (TALLY[:discarded] += 1; super)
    def resumed_groups(*) = (TALLY[:resumed] += 1; super)
  end
  JedNative::Engine.prepend(Observed)

  # Counts how the groups of one table were made.
  module Grouped
    TALLY = Hash.new(0)
    %i[column_groups held_groups staged_groups value_set_groups column_distinct column_sort fused_groups buffer_fold].each do |lane|
      define_method(lane) { |*arguments| super(*arguments).tap { |done| TALLY[lane] += 1 if done } }
    end
  end
  JedNative::Engine.prepend(Grouped)

  # The memory account of the last statement. A cursor runs its statement on an engine of its own.
  module Accounts
    LAST = []
    def initialize(...)
      super
      LAST[0] = self
    end
  end
  JedNative::QueryMemoryAccount.prepend(Accounts)

  def assert(value, message) = (raise(message) unless value)

  def lanes(*names)
    before = Observed::TALLY.dup
    yield
    names.each { |name| assert(Observed::TALLY[name] > before[name], "no block was #{name}") }
  end

  TABLE = <<~SQL
    CREATE TABLE t (id i32 PRIMARY KEY, a i32, b i64, s i16, c text, d numeric(12,2), e numeric(20,6), day date,
      at timestamp, zoned timestamptz, flag boolean, f f64, r f32, name varchar(12), long text, blob bytea, free numeric)
  SQL

  def value(random, nulls, text) = nulls && random.rand(5).zero? ? 'NULL' : text

  def row(random, id, nulls)
    large = random.rand(30).zero? ? "repeat('long#{id % 3}', #{[100, 700, 3000][random.rand(3)]})" : "'#{%w[a bb Ab été xxxxxxxxxxxxxxxxx].sample(random: random)}#{id % 7}'"
    values = [random.rand(1000) - 300, [random.rand(100), -random.rand(10**13), 9 * 10**17].sample(random: random), random.rand(50), "'#{%w[aa bb cc].sample(random: random)}'",
              ["#{random.rand(2000) - 500}.25", '0', '12345678.90'].sample(random: random), "#{random.rand(10**9)}.123456", "'2024-0#{1 + random.rand(9)}-11'",
              "'2024-01-01 0#{random.rand(9)}:00:00'", "'2024-01-01 0#{random.rand(9)}:00:00+00'", random.rand(2).zero?.to_s,
              ['0', '1.5', "'-0'", "'nan'", "'inf'", random.rand.to_s].sample(random: random), '2.25', "'name#{random.rand(4)}'", large, "'\\x0102'", '1.234']
    "(#{id}, #{values.map { |text| value(random, nulls, text) }.join(', ')})"
  end

  def fill(database, count, nulls)
    random = Random.new(count)
    session = database.session
    session.execute(TABLE)
    (1..count).each_slice(100) { |ids| session.execute("INSERT INTO t VALUES #{ids.map { |id| row(random, id * 2, nulls) }.join(', ')}") }
    session.close
  end

  def stores(count, nulls)
    JedNative.memory do |database|
      fill(database, count, nulls)
      yield database, :memory
    end
    Dir.mktmpdir('jed-compiled-columns-') do |directory|
      path = File.join(directory, 'columns.jed')
      JedNative.create(path) { |database| fill(database, count, nulls) }
      JedNative.open(path) { |database| yield database, :file }
    end
  end

  # A value with what `==` does not compare: the bits of a float, and the collation of a text.
  def spell(value)
    case value
    when Float then [value].pack('G')
    when Array then value.map { |part| spell(part) }
    when JedNative::CollatedText then [String.new(value), value.collation_label.to_h]
    when String then [value, value.class]
    else value
    end
  end

  def typed_columns_hold_the_rows
    [[700, true], [700, false], [3, true]].each do |count, nulls|
      stores(count, nulls) do |database, store|
        session = database.session
        session.query('SELECT count(*) FROM t').rows
        engine = session.engine
        stored = engine.instance_variable_get(:@tables).fetch('t')
        full = JedNative::ScanBounds::KeyBound.new
        source = JedNative::ColumnSource.open(stored, [full])
        names = stored[:columns].map { |column| column[:name] }
        seen = Hash.new(0)
        source.each do |batch, first, last|
          names.each_with_index do |name, ordinal|
            typed = batch.column(ordinal)
            assert(typed, "#{store} #{name} has no column")
            assert((typed.form == :engine) == %w[blob free].include?(name), "#{store} #{name} has the form #{typed.form}")
            seen[:codes] += 1 if typed.codes
            slots = (first...last).to_a
            expected = slots.map { |slot| batch.row(slot)[ordinal] }
            assert(spell(batch.values(ordinal, slots)) == spell(expected), "#{store} #{name} differs from its rows")
            # A value the column leaves in storage also takes the variant that tests for one.
            loaded = typed.values.none? { |held| held.nil? || held.is_a?(JedNative::StoredReference) }
            assert(typed.dense == loaded && !(loaded && expected.include?(nil)), "#{store} #{name} has the wrong NULL flag")
            seen[:references] += 1 if typed.values.any?(JedNative::StoredReference)
            assert(typed.codes.map { |code| code && typed.entries[code] } == typed.values, "#{store} #{name} has wrong codes") if typed.codes
            widest = expected.grep(String).map(&:bytesize).max || 0
            assert(typed.widest >= widest, "#{store} #{name} understates its widest value") if typed.form == :text
          end
        end
        assert(source.lengths.sum == count && source.rows(count - 2).map { |row| row[0] } == [(count - 1) * 2, count * 2], "#{store} source lost rows")
        assert(count < 100 || store == :memory || seen[:codes].positive? && seen[:references].positive?, 'no dictionary or no stored value was read')
        session.close
      end
    end
  end

  QUERIES = [
    'SELECT id, c, c COLLATE "C" FROM t WHERE a < 500',
    'SELECT id, a, c, d FROM t WHERE a < 100 AND b > 1000',
    "SELECT long, day FROM t WHERE c = 'aa' OR long LIKE 'bb%'",
    'SELECT id FROM t WHERE id > 40 AND id <= 900 AND (a BETWEEN 5 AND 300 OR s IN (1, 2, NULL))',
    'SELECT id FROM t WHERE id > 700 AND 1000 / (a - a % 7) > 3',
    'SELECT count(*), count(a), sum(a), min(b), max(b), sum(d), avg(e), min(day) FROM t',
    "SELECT count(*), sum(a * 2 + 1), sum(d * 2), max(long), avg(a) FROM t WHERE at > '2024-01-01 02:00:00' AND flag",
    'SELECT sum(b * b) FROM t WHERE a > 5',
    'SELECT sum(f), min(f), max(f), avg(f) FROM t WHERE s > 10',
    'SELECT c, count(*), max(a), sum(b), avg(d) FROM t WHERE a > 0 OR flag GROUP BY c',
    'SELECT a, count(*), sum(e) FROM t GROUP BY a',
    'SELECT c, flag, d, min(name), sum(f) FROM t WHERE f < 1e100 GROUP BY c, flag, d',
    'SELECT long, count(*), min(long) FROM t WHERE NOT (a = 3) GROUP BY long',
    'SELECT a % 7, CASE WHEN flag THEN s ELSE a END, count(*) FROM t WHERE coalesce(d, 0) >= -100 GROUP BY 1, 2',
    # Streamed by the row.
    'SELECT id * 2, d + 1, a IS NULL, length(c) FROM t WHERE a > 10',
    'SELECT id, 5000 / (a - 100) FROM t WHERE b > 0',
    'SELECT id, long FROM t WHERE s < 30 LIMIT 70',
    'SELECT id, c FROM t WHERE a > 0 ORDER BY id LIMIT 9 OFFSET 90',
    'SELECT a + 1 FROM t WHERE id > 100 AND id < 480 LIMIT 1000',
    # Text, dates and decimals of several scales, and parts that only the evaluator computes.
    "SELECT id, upper(c) || '-' || lpad(a::text, 6, '0'), replace(long, 'a', '\\\\0'), substr(c, 2, s) FROM t WHERE a > 0",
    "SELECT max(day + a), min(at + s * interval '1 day'), count(*) FROM t WHERE extract(month FROM day) < 6 AND date_trunc('hour', at) > '2024-01-01'",
    "SELECT id, extract(year FROM at), at::date - day, day - 3, zoned + interval '1 day' FROM t WHERE at + interval '90 minutes' > day",
    'SELECT sum(CASE WHEN a % 3 = 0 THEN d * 2 WHEN flag THEN round(e, 1) ELSE coalesce(nullif(d, 0), 7) END), sum(greatest(d, 5)) FROM t',
    "SELECT md5(c), d / 3, f * 0.5 FROM t WHERE sqrt(a::f64 + 300) > 9 AND initcap(name) <> 'Name1'",
    "SELECT nullif(c, 'aa'), sum(length(repeat(c, s))) FROM t GROUP BY 1",
    'SELECT id, repeat(long, a) FROM t WHERE a > 0 LIMIT 3',
    # Rows for the stages above a scan.
    "SELECT id, long FROM t WHERE a > 0 AND lower(c) > 'aa' AND s < 45 ORDER BY b, id",
    'SELECT id, sum(a) OVER (PARTITION BY s ORDER BY id) FROM t ORDER BY id',
    'SELECT DISTINCT c, flag FROM t WHERE a > 5 ORDER BY 1, 2',
    "SELECT c, string_agg(name, ',' ORDER BY id) FROM t WHERE 100 / (a - 7) >= 0 GROUP BY c ORDER BY c",
    'SELECT s, array_agg(long ORDER BY id), sum(d) FROM t WHERE a > 100 GROUP BY s ORDER BY s',
    'SELECT id, d, row_number() OVER (PARTITION BY c ORDER BY long, id) FROM t WHERE b * 2 < 100 ORDER BY id',
    'SELECT x.id, y.d FROM t x JOIN t y ON x.a = y.a WHERE x.s > 20 AND y.b > 5 ORDER BY 1, 2'
  ].freeze

  def outcome(database, sql, api, options)
    session = database.session
    options.each { |name, value| name.start_with?('@') ? session.engine.instance_variable_set(name, value) : session.public_send("#{name}=", value) }
    rows = []
    result = begin
      if api == :query
        cursor = session.query(sql)
        cursor.each { |row| rows << row.to_a }
      else
        cursor = session.execute(sql)
        rows = cursor.rows.map(&:to_a)
      end
      [:ok, cursor.cost]
    rescue JedNative::Error => error
      [error.sqlstate]
    end
    [*result, session.lifetime_cost, spell(rows)]
  ensure
    session&.close
  end

  def same_answers(database, sql, api, options)
    expected = outcome(database, sql, api, Off.merge(options))
    actual = outcome(database, sql, api, On.merge(options))
    # Which rows a cursor hands out before a ceiling stops it depends on the lane.
    expected = outcome(database, sql, api, Rows.merge(options)) if api == :query && expected != actual && expected[0] != :ok
    assert(actual == expected, "#{sql} with #{options} through #{api}: #{actual.inspect[0, 300]} is not #{expected.inspect[0, 300]}")
    actual
  end

  def limits_fall_where_they_did
    random = Random.new(7)
    lanes(:bulk, :compiled, :discarded, :resumed) do
      [[300, true], [260, false], [0, false]].each do |count, nulls|
        stores(count, nulls) do |database, _|
          QUERIES.each do |sql|
            (count == 300 ? %i[query execute] : %i[query]).each do |api|
              cost = same_answers(database, sql, api, {})[-2]
              ceilings = [cost, cost + 1, 1 + random.rand(cost + 1), 1 + random.rand(cost + 1)]
              ceilings.each { |ceiling| same_answers(database, sql, api, max_cost: ceiling) }
              next if count.zero?
              same_answers(database, sql, api, max_scalar_bytes: 5000)
              [3000, 30_000, 10_000_000].each { |bytes| same_answers(database, sql, api, max_query_memory_bytes: bytes) }
              same_answers(database, sql, api, max_query_memory_bytes: 10_000, max_cost: ceilings.last)
              [256, 5000].each do |bytes|
                same_answers(database, sql, api, work_mem: bytes)
                same_answers(database, sql, api, work_mem: bytes, max_query_memory_bytes: 60_000)
              end
            end
          end
        end
      end
    end
  end

  # Blocks over one table and the lane that takes them under a limit.
  SCANNED = {
    column_distinct: ['SELECT DISTINCT a, c FROM t', 'SELECT DISTINCT c, d FROM t ORDER BY 2 DESC, 1', 'SELECT DISTINCT c, a % 3 FROM t ORDER BY 1, 2',
                      'SELECT DISTINCT s FROM t WHERE a > 5 ORDER BY s LIMIT 7', 'SELECT DISTINCT name, d FROM t WHERE a > 5 ORDER BY 2, 1'],
    value_set_groups: ['SELECT count(DISTINCT a), count(*) FROM t', 'SELECT c, count(DISTINCT s), max(a) FROM t GROUP BY c', 'SELECT a % 5, count(DISTINCT long) FROM t WHERE s < 40 GROUP BY 1'],
    staged_groups: ['SELECT c, sum(sum(a)) OVER (ORDER BY c) FROM t GROUP BY c', "SELECT s, rank() OVER (ORDER BY sum(d) DESC) FROM t WHERE c > 'aa' GROUP BY s"],
    column_groups: ['SELECT c, sum(e), max(a) FROM t WHERE id > 40 GROUP BY c', 'SELECT s, min(long), max(d) FROM t GROUP BY s',
                    'SELECT d, flag, sum(d), min(c) FROM t GROUP BY d, flag', 'SELECT c, avg(d * 1.5) FROM t WHERE s < 40 GROUP BY c'],
    held_groups: ['SELECT s, sum(free), min(free) FROM t GROUP BY s', 'SELECT flag, sum(free), avg(a), max(c) FROM t WHERE a > 0 GROUP BY flag'],
    column_sort: ['SELECT DISTINCT ON (c) c, a, d FROM t ORDER BY c, d DESC, id', 'SELECT DISTINCT ON (a % 5) c, id FROM t WHERE s < 40 ORDER BY a % 5, c DESC, id'],
    fused_groups: ['SELECT k, min(name), sum(m) FROM (SELECT a % 5 AS k, c AS name, d AS m FROM t) x GROUP BY k'],
    buffer_fold: ['WITH x AS MATERIALIZED (SELECT id, d FROM t) SELECT id, avg(d), sum(d) FROM x GROUP BY id']
  }.freeze

  def groups_account_for_their_scan
    stores(300, true) do |database, store|
      SCANNED.each do |lane, queries|
        queries.product([{ max_cost: 10_000_000 }, { max_query_memory_bytes: 10_000_000 }]).each do |sql, options|
          next if lane == :buffer_fold && options.key?(:max_cost)
          Grouped::TALLY.clear
          outcome(database, sql, :query, On.merge(options))
          assert(Grouped::TALLY[lane] == 1, "#{store} ran #{sql} with #{options} by #{Grouped::TALLY}")
        end
      end
      SCANNED.values.flatten.each do |sql|
        [{}, *([{ work_mem: 3000 }, { work_mem: 20_000 }] if store == :file)].each do |options|
          peaks = [Off, On].map do |lane|
            outcome(database, sql, :query, lane.merge(options, max_query_memory_bytes: 10_000_000))
            Accounts::LAST[0].peak
          end
          assert(peaks.uniq.length == 1, "#{store} held at most #{peaks} for #{sql} with #{options}")
          [-1, 0].each { |change| same_answers(database, sql, :query, options.merge(max_query_memory_bytes: peaks[0] + change)) }
        end
      end
    end
  end

  # A group notes a key once for each time that GROUP BY names it.
  def keys_named_twice_are_held_twice
    database = JedNative.memory
    database.execute('CREATE TABLE r (id i32 PRIMARY KEY, a i32, c text)')
    database.execute("INSERT INTO r SELECT x, x % 40, repeat('k', x % 7 + 30) FROM generate_series(1, 400) x")
    ['SELECT c, c, count(DISTINCT id) FROM r GROUP BY 1, 2', "SELECT c || a, max(id) FROM r GROUP BY 1, c || a",
     'SELECT a, count(*) FROM (SELECT * FROM r OFFSET 1) r GROUP BY GROUPING SETS ((a, c, a), (c, c))'].each do |sql|
      peaks = [Off, On].map do |options|
        outcome(database, sql, :query, options.merge(max_query_memory_bytes: 10_000_000))
        Accounts::LAST[0].peak
      end
      assert(peaks.uniq.length == 1, "held at most #{peaks} for #{sql}")
    end
  end

  # A read in a block whose writes are pending has the same peak in every lane, also where it holds nothing itself.
  def reads_that_hold_nothing_have_no_peak
    Dir.mktmpdir('jed-pending') do |directory|
      database = JedNative.create(File.join(directory, 'pending.jed'))
      session = database.session
      session.execute('CREATE TABLE r (id i32 PRIMARY KEY, c text)')
      session.execute('CREATE TABLE w (id i32 PRIMARY KEY, c text)')
      session.max_query_memory_bytes = 10_000_000
      session.execute('BEGIN')
      session.execute("INSERT INTO w SELECT x, repeat('p', 30) FROM generate_series(1, 200) x")
      ['SELECT c, count(*) FROM r GROUP BY c', 'SELECT DISTINCT c FROM r', 'SELECT c FROM r ORDER BY c', 'SELECT count(*) FROM w GROUP BY c'].each do |sql|
        peaks = [true, false].map do |disabled|
          session.engine.instance_variable_set(:@native_compilation_disabled, disabled)
          session.engine.instance_variable_set(:@native_compilation_immediate, !disabled)
          session.query(sql).to_a
          Accounts::LAST[0].peak
        end
        assert(peaks.uniq.length == 1, "held at most #{peaks} for #{sql}")
      end
      session.execute('ROLLBACK')
      database.close
    end
  end

  # Running values that shrink: each group folds wide values first and then takes them back, or meets shorter ones.
  SHRINKING = ['sum(p.d)', 'sum(p.b), min(p.c)', 'min(p.c), sum(p.b), max(p.c)', 'max(p.n)', 'avg(p.e), max(p.d), count(*)', 'sum(DISTINCT p.b), sum(p.d) FILTER (WHERE p.id > 5)',
               Array.new(9) { |factor| "sum(p.e + #{factor})" }.join(', ')].freeze
  SHRINKING_INPUTS = {
    'p' => :column_groups, '(SELECT * FROM p WHERE id >= 0) p' => :fused_groups, 'p WHERE sid IN (SELECT id FROM s)' => nil,
    'p JOIN s ON s.id = p.sid' => nil, 'p JOIN s ON s.z = p.sid' => nil, '(SELECT * FROM p ORDER BY id LIMIT 280) p' => nil
  }.freeze

  def groups_that_shrink_held_more
    Dir.mktmpdir('jed-shrinking') do |directory|
      database = JedNative.create(File.join(directory, 'groups.jed'))
      database.execute('CREATE TABLE s (id i32 PRIMARY KEY, z i32)')
      database.execute('INSERT INTO s SELECT x, x % 3 FROM generate_series(0, 49) x')
      database.execute('CREATE TABLE p (id i32 PRIMARY KEY, a i32, sid i32, d numeric(12,2), e numeric(38,0), b i64, n numeric, c text)')
      wide = '9' * 36
      rounds = [['9999999999.99', wide, 9_223_372_036_854_775_807, '9.99999999', "'m'"],
                ['-9999999999.99', "-#{wide}", -9_223_372_036_854_775_807, '10', "'b#{'x' * 60}'"], ['0.01', '5', '1', '3', "'A'"]]
      database.execute("INSERT INTO p VALUES #{Array.new(300) { |id| "(#{id}, #{id % 100}, #{id % 50}, #{rounds[id / 100].join(', ')})" }.join(', ')}")
      SHRINKING_INPUTS.each do |input, lane|
        SHRINKING.product(['p.a', nil]).each do |folds, key|
          sql = "SELECT #{"#{key}, " if key}#{folds} FROM #{input}#{" GROUP BY #{key}" if key}"
          Grouped::TALLY.clear
          peaks = [Off, On].map do |options|
            outcome(database, sql, :query, options.merge(max_query_memory_bytes: 10_000_000))
            Accounts::LAST[0].peak
          end
          assert(peaks.uniq.length == 1, "a file held at most #{peaks} for #{sql}")
          assert(Grouped::TALLY[lane] == 1, "ran #{sql} by #{Grouped::TALLY}") if lane && key && folds == SHRINKING[0]
          [-1, 0].each { |change| same_answers(database, sql, :query, max_query_memory_bytes: peaks[0] + change) }
          [peaks[0] / 2, 20_000].each { |bytes| same_answers(database, sql, :query, work_mem: bytes, max_query_memory_bytes: 10_000_000) }
        end
      end
    end
  end

  # A cost ceiling that the scan of a derived table reaches comes before a limit without room for the one group.
  def the_first_limit_is_reported
    stores(300, false) do |database, store|
      ['SELECT count(*) FROM (SELECT id, a FROM t WHERE id > 5) x', 'SELECT max(a) FROM (SELECT id, a FROM t) x WHERE a < 9'].each do |sql|
        assert(outcome(database, sql, :query, On.merge(max_cost: 1, max_query_memory_bytes: 1))[0] == '54P01', "#{store} ran out of memory first for #{sql}")
        [1, 2, 5, 60].product([1, 31, 32, 64]).each { |cost, bytes| same_answers(database, sql, :query, max_cost: cost, max_query_memory_bytes: bytes) }
      end
    end
  end

  # A typed column belongs to one version of the rows.
  def writes_are_seen
    stores(300, true) do |database, store|
      session = database.session
      reader = database.session
      [session, reader].each { |one| one.engine.instance_variable_set(:@native_compilation_immediate, true) }
      total = -> (one) { one.query('SELECT count(*), sum(a), max(c) FROM t WHERE id > 0').rows.map(&:to_a) + one.query('SELECT sum(a), min(a) FROM t').rows.map(&:to_a) }
      check = lambda do |one|
        rows = one.query('SELECT a, c FROM t ORDER BY id').rows.map(&:to_a)
        values = rows.filter_map(&:first)
        assert(total.call(one) == [[rows.length, values.sum, rows.filter_map(&:last).max], [values.sum, values.min]], "#{store} folded another version")
      end
      check.call(session)
      before = total.call(reader)
      session.execute('BEGIN')
      session.execute('UPDATE t SET a = 5000 WHERE id = 20')
      check.call(session)
      session.execute("INSERT INTO t (id, a, c) VALUES (1, -9000, 'zz')")
      check.call(session)
      assert(total.call(reader) == before, "#{store} showed pending rows")
      session.execute('ROLLBACK')
      check.call(session)
      assert(total.call(session) == before, "#{store} kept rolled back rows")
      session.execute('DELETE FROM t WHERE id > 100')
      check.call(reader)
      session.execute('ALTER TABLE t DROP COLUMN b')
      check.call(reader)
      [session, reader].each(&:close)
    end
  end

  PROJECTED = 'SELECT id, a FROM t WHERE a < 5000'
  STREAMED = "SELECT id, a + 1, CASE WHEN flag THEN d * 2 END FROM t WHERE a > -290 AND c <> 'cc'"

  # Rows that wait for the host are paid for as it takes them, where the row lanes pay by the row.
  def cursors_pay_by_the_row
    stores(600, false) do |database, store|
      [[PROJECTED, {}], [PROJECTED, { max_query_memory_bytes: 10_000_000 }], [STREAMED, {}], [STREAMED, { max_cost: 1_000_000 }],
       ["#{STREAMED} LIMIT 310", { max_query_memory_bytes: 10_000_000 }]].each do |sql, limit|
        paid = [limit.empty? ? Rows : Off, On].map do |options|
          session = database.session
          options.merge(limit).each { |name, value| name.start_with?('@') ? session.engine.instance_variable_set(name, value) : session.public_send("#{name}=", value) }
          before = session.lifetime_cost
          cursor = session.query(sql)
          seen = Array.new(300) { [cursor.next.to_a, cursor.cost, session.lifetime_cost - before] }
          cursor.close
          [seen, session.lifetime_cost - before].tap { session.close }
        end
        next assert(paid[0] == paid[1], "#{store} cursor with #{limit} paid at another time") unless limit.empty? && sql == PROJECTED
        # Without a limit the filter of one run of rows is paid for before its first row leaves.
        ahead = paid[1][0].zip(paid[0][0]).map { |(row, cost), (expected, spent)| row == expected ? cost - spent : 1000 }
        assert(ahead.all?(0..256), "#{store} cursor paid too far ahead")
      end
      session = database.session
      session.engine.instance_variable_set(:@native_compilation_immediate, true)
      cursor = session.query('SELECT id, c FROM t')
      first = cursor.next
      session.execute('DELETE FROM t WHERE id > 10')
      assert([first, *cursor].length == 600, "#{store} cursor lost its snapshot")
      session.close
    end
  end

  # A ceiling stops a cursor after the same rows, though the leaves of a file end between checkpoints.
  def ceilings_stop_cursors_after_the_same_rows
    stores(300, false) do |database, store|
      sql = "SELECT a, id FROM t WHERE NOT (c NOT IN ('aa', 'cc'))"
      whole = outcome(database, sql, :query, On)[2]
      (1..whole + 1).step(119) do |ceiling|
        rows, columns = [Rows, On].map { |options| outcome(database, sql, :query, options.merge('max_cost' => ceiling)) }
        assert(rows == columns, "#{store} cursor stopped elsewhere at #{ceiling}")
      end
    end
  end

  def decoded_leaves_stay_within_their_limit
    leaf = -> { { keys: [], regions: [], count: 0 } }
    weight = JedNative::DecodedLeafCache.weight(leaf.call)
    leaves = Array.new(4) { leaf.call }
    cache = JedNative::DecodedLeafCache.new(4, bytes: 3 * weight + 100)
    keys = [1, 2, 3, 4].map { |page| JedNative::DecodedLeafCache.key(page, leaves) }
    keys.first(3).each_with_index do |key, index|
      cache.fetch(key) { leaves[index] }
      leaves[index][:decoded] = { 0 => :column }
      cache.hold(key, leaves[index], 40)
    end
    assert(cache.size == 3 && cache.held_bytes == 3 * weight + 80 && !leaves[0].key?(:decoded) && leaves[1].key?(:decoded), 'the first columns did not go first')
    cache.fetch(keys[3]) { leaves[3] }
    assert(cache.size == 3 && cache.held_bytes == 3 * weight && leaves.none? { |each| each.key?(:decoded) }, 'a leaf went before the columns, or none did')
    read = nil
    cache.fetch(keys[0]) { read = leaves[0] }
    assert(read && cache.size == 3, 'the leaf read longest ago stayed')
    leaves[0][:decoded] = { 0 => :column }
    cache.hold(keys[0], leaves[0], 40)
    cache.invalidate([4])
    assert(cache.held_bytes == 2 * weight + 40, 'an invalidated leaf kept its bytes')
    cache.hold(keys[3], leaves[3], 40)
    assert(cache.held_bytes == 2 * weight + 40, 'columns of a leaf that left the cache are held')
    cache.fetch(keys[1]) { leaf.call.merge(keys: ['k'] * 1000) }
    assert(cache.size == 1 && cache.held_bytes > 3 * weight, 'a leaf larger than the limit was not kept alone')
    cache.invalidate
    assert(cache.held_bytes.zero?, 'an emptied cache holds bytes')
  end

  def generated_source_holds_no_sql
    JedNative.memory do |database|
      fill(database, 20, false)
      session = database.session
      Observed::PLANS.clear
      session.engine.instance_variable_set(:@native_compilation_immediate, true)
      session.query("SELECT sum(a), max(c) FROM t WHERE c <> 'secret''} text' AND a < 987654 AND name LIKE 'secret%'").rows
      source = Observed::PLANS.flat_map { |columnar| [true, false].map { |dense| columnar.layout(dense).program.source } }
      assert(source.length == 2 && source.none? { |text| text.match?(/secret|987654|name|'t'/) }, 'generated source holds SQL text')
      session.close
    end
  end

  def run
    decoded_leaves_stay_within_their_limit
    typed_columns_hold_the_rows
    generated_source_holds_no_sql
    writes_are_seen
    cursors_pay_by_the_row
    ceilings_stop_cursors_after_the_same_rows
    limits_fall_where_they_did
    groups_account_for_their_scan
    keys_named_twice_are_held_twice
    reads_that_hold_nothing_have_no_peak
    groups_that_shrink_held_more
    the_first_limit_is_reported
    puts 'ruby-native compiled columns: decoding, versions, limits, spilling, cursors and cache bounds passed'
  end
end

NativeCompiledColumnsTests.run
