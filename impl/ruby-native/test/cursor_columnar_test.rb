# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# The shared corpus pins SQL thresholds. These tests pin the host cursor's
# ownership, first-pull execution, snapshots and early-close contract.
module NativeCursorColumnarTests
  module_function

  def assert(value, message) = (raise(message) unless value)

  def error(code)
    yield
    raise "expected #{code}"
  rescue JedNative::Error => failure
    assert(failure.sqlstate == code, "expected #{code}, got #{failure.sqlstate}")
  end

  def drain(session, sql, prepared: false, collect: false)
    cursor = prepared ? session.query_prepared(session.prepare(sql)) : session.query(sql)
    values = collect ? cursor.rows : cursor.each.to_a
    [values.map(&:to_a), cursor.columns, cursor.column_types, cursor.cost]
  ensure
    cursor&.close
  end

  class ObservedRow < Array
    def initialize(values, index, events, fail_at)
      super(values)
      @index, @events, @fail_at = index, events, fail_at
    end

    def [](column, *rest)
      @events << [@index, column]
      raise JedNative::Error.new('XX001', 'deferred row fault') if @fail_at == [@index, column]
      super
    end

    def values_at(*columns) = columns.map { |column| self[column] }
  end

  def observed_cursor(session, sql, events, fail_at: nil)
    cursor = session.query(sql)
    engine = cursor.instance_variable_get(:@engine)
    tables = engine.instance_variable_get(:@tables)
    stored = tables.fetch('numbers')
    rows = stored[:rows].each_with_index.map { |row, index| ObservedRow.new(row, index, events, fail_at) }
    engine.instance_variable_set(:@tables, tables.merge('numbers' => stored.merge(rows: rows)))
    cursor
  end

  def metadata(value)
    case value
    when JedNative::ArrayValue
      [value.class, value.element_type, value.dimensions, value.lower_bounds, value.map { |item| metadata(item) }]
    when Array then value.map { |item| metadata(item) }
    when JedNative::CollatedText then [value.class, String.new(value), value.collation_label.to_h]
    when String then [value.class, String.new(value)]
    else value
    end
  end

  def text_metadata(database)
    setup = database.session
    setup.execute('CREATE TABLE labels (id i32 PRIMARY KEY, c text COLLATE "C", u text COLLATE "unicode", a text[] COLLATE "unicode")')
    setup.execute("INSERT INTO labels VALUES (1, 'z', 'ä', ARRAY['z', NULL]), (2, NULL, NULL, NULL)")
    setup.close
    sql = 'SELECT u, c, a, u FROM labels'
    [0, 4096].each do |budget|
      session = database.session
      session.max_query_memory_bytes = budget
      session.engine.instance_variable_set(:@native_compilation_disabled, true)
      cursor = session.query(sql)
      engine = cursor.instance_variable_get(:@engine)
      tables = engine.instance_variable_get(:@tables)
      stored = tables.fetch('labels')
      wrong = JedNative::CollationLabel.new(conflict: true).freeze
      values = [1, JedNative::CollatedText.new('z', wrong), 'ä',
                JedNative::ArrayValue.new(['z', nil], element_type: 'text')]
      engine.instance_variable_set(:@tables, tables.merge('labels' => stored.merge(rows: [values, [2, nil, nil, nil]])))
      first, second = metadata(cursor.each.to_a)
      assert(first[0][2][:name] == 'unicode' && first[1][2][:name] == 'C', 'gathered text lost its declared collation')
      assert(second == [nil] * 4, 'gathered NULLs changed')
    ensure
      cursor&.close
      session&.close
    end
  end

  # A block of bare columns reads its whole scan before the first row leaves. A host that stops
  # early has paid for that and for the rows it took, however the block is run.
  def early_close
    JedNative.memory do |database|
      setup = database.session
      setup.execute('CREATE TABLE early (id i32 PRIMARY KEY, g i32, b boolean)')
      setup.execute('INSERT INTO early SELECT x, x % 7, x % 2 = 0 FROM generate_series(1, 300) x')
      setup.close
      modes = { evaluator: { :@native_compilation_disabled => true }, columns: { :@native_compilation_immediate => true },
                rows: { :@native_compilation_immediate => true, :@native_columns_disabled => true } }
      { 'SELECT b FROM early' => 301, 'SELECT id, g FROM early WHERE g > 1' => 601 }.each do |sql, scan|
        [0, 1000, 400, 302, 100].product([1, 2, 200, 257, 300]) do |ceiling, wanted|
          seen = modes.map do |mode, flags|
            session = database.session
            flags.each { |name, value| session.engine.instance_variable_set(name, value) }
            session.lifetime_max_cost = ceiling
            cursor = session.query(sql)
            taken = []
            state = begin
              cursor.each do |row|
                taken << row.to_a
                break if taken.length == wanted
              end
              nil
            rescue JedNative::Error => failure
              failure.sqlstate
            end
            cursor.close
            assert(session.lifetime_cost == scan + taken.length, "#{mode} did not charge what it delivered") if ceiling.zero?
            [taken, state, session.lifetime_cost]
          ensure
            session&.close
          end
          assert(seen.uniq.length == 1, "an early close under #{ceiling} depends on the lane")
        end
      end
    end
  end

  # Rows that were ready together are paid for by the time anyone reads a meter, also one of another
  # statement of the session.
  def meter_between_rows
    JedNative.memory do |database|
      session = database.session
      session.execute('CREATE TABLE metered (id i32 PRIMARY KEY)')
      session.execute('INSERT INTO metered SELECT x FROM generate_series(1, 300) x')
      { 'SELECT id FROM metered' => [301, 1], 'SELECT id + 1 FROM metered' => [1, 3] }.each do |sql, (scan, each)|
        before = session.lifetime_cost
        cursor = session.query(sql)
        1.upto(300) do |taken|
          cursor.next
          next unless [1, 2, 100, 256, 257, 300].include?(taken)
          assert(cursor.cost == scan + taken * each, "#{sql} cost #{cursor.cost} after #{taken} rows")
          assert(session.lifetime_cost == before + cursor.cost, 'the session did not count the rows taken')
        end
        cursor.close
        assert(cursor.cost == scan + 300 * each, 'closing changed the cost')
      end
      cursor = session.query('SELECT id FROM metered')
      cursor.next
      spent = session.lifetime_cost
      session.engine.lifetime_max_cost = spent + 5
      5.times { cursor.next }
      error('54P02') { session.execute('SELECT 1') }
    ensure
      cursor&.close
      session&.close
    end
  end

  # What the first row of a cursor costs. A walk of the primary tree hands its rows over as it reads them.
  # Any other read finishes the block for the first one, so a cursor shows no row of a block that fails.
  def check_prefixes
    JedNative.memory do |database|
      session = database.session
      session.execute('CREATE TABLE t (id i32 PRIMARY KEY, k i32, g i32[])')
      session.execute('CREATE INDEX by_k ON t (k)')
      session.execute('CREATE INDEX by_g ON t USING gin (g)')
      session.execute('INSERT INTO t SELECT i, i % 5, ARRAY[i % 5] FROM generate_series(1, 40) AS s(i)')
      ['id > 3', 'id < 30 LIMIT 9', 'id > 3 ORDER BY id DESC LIMIT 9'].each do |rest|
        full, first = first_cost(session, "SELECT k + 1 FROM t WHERE #{rest}")
        assert(first < full, "one row was charged for all: #{rest}")
      end
      ['id IN (2, 5, 9, 11)', 'k = 3', 'k IN (1, 2)', 'k = 3 ORDER BY id', 'k > 2 ORDER BY k LIMIT 5', 'id <> 7 ORDER BY k LIMIT 3',
       'g @> ARRAY[3]', 'g @> ARRAY[3] LIMIT 4'].each do |rest|
        sql = "SELECT k + 1 FROM t WHERE #{rest}"
        full, first = first_cost(session, sql)
        assert(first == full, "the first row was not charged for all: #{rest}")
        session.max_cost = full - 1
        cursor = session.query(sql)
        error('54P01') { cursor.next }
        session.max_cost = 0
      end
      session.close
    end
  end

  def first_cost(session, sql)
    full = session.query(sql).then { |cursor| cursor.each.to_a.then { cursor.cost } }
    cursor = session.query(sql)
    cursor.next
    cursor.close
    [full, cursor.cost]
  end

  # Counts the runs that a program prepared, and those that were read row by row.
  module Runs
    TAKEN = Hash.new(0)
    def prepared?(...) = super.tap { |done| TAKEN[done ? :program : :rows] += 1 }
  end

  # A scan from the end pays for the same rows in the same order from columns and row by row, wherever the
  # cursor or a ceiling stops it.
  def descending
    JedNative::ColumnStream.prepend(Runs)
    fill = lambda do |database|
      session = database.session
      session.execute('CREATE TABLE t (id i32 PRIMARY KEY, k i32, c text)')
      session.execute("INSERT INTO t SELECT i, CASE WHEN i % 9 <> 0 THEN i % 50 END, 'c' || i % 7 FROM generate_series(1, 1000) AS s(i)")
      session.close
    end
    JedNative.memory { |database| fill.call(database); compare_descending(database) }
    Dir.mktmpdir do |directory|
      JedNative.create("#{directory}/t.jed", &fill)
      JedNative.open("#{directory}/t.jed") { |database| compare_descending(database) }
    end
    assert(Runs::TAKEN[:program].positive? && Runs::TAKEN[:rows].positive?, "runs from the end: #{Runs::TAKEN}")
  end

  def compare_descending(database)
    ['id, c FROM t WHERE k = 3 ORDER BY id DESC LIMIT 5', 'id, k + 1 FROM t WHERE id < 700 ORDER BY id DESC LIMIT 300',
     "id FROM t WHERE c = 'c3' ORDER BY id DESC LIMIT 4 OFFSET 3", 'id, 100 / (k - 20) FROM t ORDER BY id DESC LIMIT 40',
     'id, k * 2 FROM t WHERE id > 100 AND id < 900 ORDER BY id DESC'].each do |rest|
      full = trail(database, rest, true)
      assert(full == trail(database, rest, false), "costs of rows from the end differ: #{rest}")
      cost = full.last
      [cost - 1, cost, cost + 1, cost / 2, cost / 7].each do |ceiling|
        assert(trail(database, rest, true, ceiling) == trail(database, rest, false, ceiling), "a ceiling of #{ceiling} fell elsewhere: #{rest}")
      end
    end
  end

  # Each row with what the session had paid when it was handed over, how the statement ended and its price.
  def trail(database, rest, columns, ceiling = 0)
    session = database.session
    session.engine.instance_variable_set(columns ? :@native_compilation_immediate : :@native_columns_disabled, true)
    runs = Runs::TAKEN.dup
    session.max_cost = ceiling
    seen = []
    begin
      session.query("SELECT #{rest}").each { |row| seen << [row.to_a, session.lifetime_cost] }
    rescue JedNative::Error => failure
      seen << failure.sqlstate
    end
    assert(columns ? ceiling.positive? || Runs::TAKEN != runs : Runs::TAKEN == runs, "#{columns ? 'no' : 'a'} program ran: #{rest}")
    seen << session.lifetime_cost
  ensure
    session&.close
  end

  def run
    early_close
    meter_between_rows
    descending
    calls = []
    environment = JedNative::Environment.new.load_unicode_data(File.binread(File.expand_path('../../../spec/collation/fixtures/unicode.jucd', __dir__)))
    environment = environment.register_function(name: 'columnar_probe', args: ['i32'], returns: 'i32', cost: 1) do |value|
      calls << value
      value
    end
    JedNative.memory(environment: environment) do |database|
      text_metadata(database)
      setup = database.session
      setup.execute('CREATE TABLE numbers (id i32 PRIMARY KEY, g i32)')
      setup.execute('INSERT INTO numbers SELECT x, x % 2 FROM generate_series(1, 6) x')
      setup.execute('CREATE TABLE empty_numbers (id i32 PRIMARY KEY)')
      setup.close
      session = database.session
      sql = 'SELECT id FROM numbers'
      expected = (1..6).map { |id| [id] }
      baseline = drain(session, sql)
      assert(baseline.take(3) == [expected, ['id'], ['i32']], 'plain cursor metadata or values changed')

      [false, true].each do |prepared|
        session.max_query_memory_bytes = 192
        assert(drain(session, sql, prepared: prepared) == baseline, 'raw cursor rejected exact gathered allowance')
        session.max_query_memory_bytes = 191
        error('54P05') { drain(session, sql, prepared: prepared) }
        session.max_query_memory_bytes = 576
        assert(drain(session, sql, prepared: prepared, collect: true) == baseline, 'owned collector lost its gathered lane')
        session.max_query_memory_bytes = 575
        error('54P05') { drain(session, sql, prepared: prepared, collect: true) }
      end
      session.max_query_memory_bytes = 192
      assert(session.execute(sql).rows == expected, 'eager lane disagrees at exact allowance')
      assert(session.execute_prepared(session.prepare(sql)).rows == expected, 'prepared eager lane disagrees')
      session.max_query_memory_bytes = 191
      error('54P05') { session.execute(sql) }

      # One gathered lane per source ordinal, even when the projection repeats
      # a column. Output collection still measures both copies in every row.
      duplicate = 'SELECT id AS a, id AS b FROM numbers'
      session.max_query_memory_bytes = 192
      assert(drain(session, duplicate)[0] == expected.map { |row| row * 2 }, 'duplicate projection charged a second input lane')
      assert(session.execute(duplicate).rows == expected.map { |row| row * 2 }, 'eager duplicate projection charged twice')
      session.max_query_memory_bytes = 768
      assert(drain(session, duplicate, collect: true)[0].length == 6, 'duplicate collector overcharged')
      session.max_query_memory_bytes = 767
      error('54P05') { drain(session, duplicate, collect: true) }
      session.max_query_memory_bytes = 384
      assert(drain(session, 'SELECT * FROM numbers')[0].length == 6, 'star did not gather both columns')
      session.max_query_memory_bytes = 383
      error('54P05') { drain(session, 'SELECT * FROM numbers') }
      session.max_query_memory_bytes = 1
      assert(drain(session, 'SELECT id FROM empty_numbers')[0].empty?, 'empty gather reserved bytes')
      assert(drain(session, 'SELECT id FROM numbers LIMIT 100')[0] == expected, 'LIMIT scan incorrectly gathered columns')

      # Every value is read on the first pull when an account must hold it.
      [0, 384].each do |budget|
        session.max_query_memory_bytes = budget
        events = []
        cursor = observed_cursor(session, 'SELECT g, id, g FROM numbers', events)
        engine = cursor.instance_variable_get(:@engine)
        assert(events.empty? && cursor.cost.zero?, 'cursor gathered before its first pull')
        assert(cursor.next == [1, 1, 1], 'gather projection order changed')
        assert(events.uniq.length == (budget.zero? ? 2 : 12), 'first pull read other values than it holds')
        account = engine.instance_variable_get(:@query_memory)
        assert(!account || account.used == 384, 'gather charge did not survive suspension')
        first_cost = cursor.cost
        cursor.close
        assert(cursor.cost == first_cost && first_cost < baseline[3], 'close charged unread output')
        assert(!account || account.used.zero?, 'close retained gathered ownership')
      end
      session.max_query_memory_bytes = 1
      events = []
      cursor = observed_cursor(session, sql, events, fail_at: [5, 0])
      assert(events.empty?, 'deferred storage fault was observed at open')
      error('XX001') { cursor.next }
      assert(events == (0...6).map { |i| [i, 0] }, 'gather memory rejection hid a later storage fault')
      assert(cursor.closed?, 'faulted columnar cursor stayed open')

      # Every ceiling stops the same work with and without a memory account.
      %i[max_cost lifetime_max_cost].each do |setting|
        (1..baseline[3] + 1).each do |ceiling|
          observations = [0, 192].map do |budget|
            probe = database.session
            probe.max_query_memory_bytes = budget
            probe.public_send("#{setting}=", ceiling)
            cursor = probe.query(sql)
            begin
              [:ok, cursor.each.to_a, cursor.cost]
            rescue JedNative::Error => failure
              [failure.sqlstate, cursor.cost]
            ensure
              cursor.close
              probe.close
            end
          end
          assert(observations.uniq.length == 1, "columnar admission changed #{setting} prefix #{ceiling}")
          assert(observations[0] == [setting == :max_cost ? '54P01' : '54P02', 4], 'metered scan bulk-charged unread rows') if ceiling == 4
        end
      end
      session.max_query_memory_bytes = 192
      old = session.query(sql)
      session.max_query_memory_bytes = 191
      error('54P05') { drain(session, sql) }
      assert(old.each.to_a == expected, 'live setting replaced captured gather allowance')
      session.max_query_memory_bytes = 384
      old = session.query('SELECT id, g FROM numbers')
      writer = database.session
      writer.execute('UPDATE numbers SET g = 9 WHERE id = 1')
      writer.close
      assert(old.next == [1, 1], 'gather did not retain its captured table generation')
      old.close

      # An arbitrary expression keeps its per-row projection. Closing after
      # one output must never call a host function for unread rows.
      session.max_query_memory_bytes = 0
      cursor = session.query('SELECT columnar_probe(id) FROM numbers')
      assert(calls.empty?, 'host projection ran at open')
      assert(cursor.next == [1] && calls == [1], 'host projection was gathered eagerly')
      cursor.close
      assert(calls == [1], 'close evaluated unread host projections')
      assert(database.instance_variable_get(:@pins).empty?, 'columnar cursor retained snapshot pins')
      assert((session.instance_variable_get(:@cursors) || {}).empty?, 'columnar cursor remained registered')
      session.close
    end
    check_prefixes
    puts 'ruby-native cursor columnar: shared lane/collector thresholds, unique lanes, deferred gather faults, cost prefixes and cleanup passed'
  end
end

NativeCursorColumnarTests.run
