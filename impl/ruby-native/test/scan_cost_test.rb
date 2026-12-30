# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# The SQL corpus owns successful query semantics. These host checks use small
# pages to pin multi-leaf charge blocks, pull/fault ordering and cost ceilings
# across the eager and lazy APIs.
module NativeScanCostTests
  module_function

  def assert(condition, message) = (raise(message) unless condition)

  def with_database(mode)
    if mode == :memory
      JedNative.memory(page_size: 256) { |database| yield database }
    else
      Dir.mktmpdir('jed-native-scan-cost') do |directory|
        path = File.join(directory, 'db')
        JedNative.create(path, page_size: 256, locking: :exclusive) { |database| yield database }
      end
    end
  end

  def populate(database)
    session = database.session
    session.execute('CREATE TABLE t(id i32 PRIMARY KEY, v i32)')
    session.execute('INSERT INTO t SELECT g::i32, g::i32 FROM generate_series(1,120) g')
    session
  end

  def run_api(session, api, sql)
    result = if api.to_s.end_with?('_prepared')
               session.public_send(api, session.prepare(sql))
             else
               session.public_send(api, sql)
             end
    rows = result.is_a?(JedNative::Rows) ? result.each.to_a : result.rows
    [rows, result.cost]
  ensure
    result&.close if result.is_a?(JedNative::Rows)
  end

  def ordered_page_blocks(database)
    session = populate(database)
    table = session.engine.tables.fetch('t')
    engine = session.engine
    full = engine.primary_page_count(table)
    assert(full > table[:native_primary_metadata][:height], 'fixture needs leaves beyond the first descent')
    lower = engine.primary_prefix_key(table, [40])
    upper = engine.primary_prefix_key(table, [80])
    bounded = engine.primary_page_count(table, lower)
    before = engine.primary_page_count(table, nil, upper)
    cases = [
      ['SELECT id FROM t ORDER BY id LIMIT 2', [[1], [2]], full + 4],
      ['SELECT id FROM t ORDER BY id DESC LIMIT 2', [[120], [119]], full + 4],
      ['SELECT id FROM t ORDER BY id LIMIT 2 OFFSET 31', [[32], [33]], full + 35],
      ['SELECT id FROM t WHERE id >= 40 ORDER BY id LIMIT 2', [[40], [41]], bounded + 6],
      ['SELECT id FROM t WHERE id < 80 ORDER BY id DESC LIMIT 2 OFFSET 3', [[76], [75]], before + 12],
      ['SELECT id FROM t ORDER BY id LIMIT 0', [], full]
    ]
    %i[execute query execute_prepared query_prepared].each do |api|
      cases.each do |sql, rows, cost|
        assert(run_api(session, api, sql) == [rows, cost], "#{api} changed logical page block: #{sql}")
      end
    end
  ensure
    session&.close
  end

  def payload_blocks(database)
    session = database.session
    session.execute('CREATE TABLE payload(id i32 PRIMARY KEY, body text)')
    session.execute("INSERT INTO payload VALUES (1, 'small'), (2, '#{'x' * 600}')")
    # Row 2 needs three decompression slabs even when LIMIT emits only row 1,
    # emits no rows, or starts at the other end of the primary-key walk.
    ['ORDER BY id LIMIT 1', 'ORDER BY id DESC LIMIT 1', 'ORDER BY id LIMIT 0'].each do |tail|
      %i[execute query execute_prepared query_prepared].each do |api|
        _, untouched = run_api(session, api, "SELECT id FROM payload #{tail}")
        _, touched = run_api(session, api, "SELECT body FROM payload #{tail}")
        assert(touched - untouched == 3, "#{api} LIMIT skipped the bound's payload block: #{tail}")
      end
    end
  ensure
    session&.close
  end

  # A statement its page block stops looks at one row at most.
  def pages_before_rows(database)
    session = database.session
    pages = session.engine.primary_page_count(session.engine.tables.fetch('t'))
    rows = 0
    trace = TracePoint.new(:call) { |event| rows += 1 if event.defined_class == JedNative::PagedRow && event.method_id == :initialize }
    trace.enable do
      (1..pages).each do |ceiling|
        session.max_cost, rows = ceiling, 0
        begin
          session.execute('SELECT id + 1 FROM t')
          raise 'expected page-block ceiling failure'
        rescue JedNative::Error => error
          assert(error.sqlstate == '54P01' && session.engine.cost == ceiling && rows <= 1, 'page block was not paid before its rows')
        end
      end
    end
  ensure
    session&.close
  end

  def cost_outcome(database, api, sql, setting, ceiling)
    session = database.session
    prior = session.lifetime_cost
    session.public_send("#{setting}=", setting == :lifetime_max_cost ? prior + ceiling : ceiling)
    result = nil
    begin
      result = api.to_s.end_with?('_prepared') ? session.public_send(api, session.prepare(sql)) : session.public_send(api, sql)
      rows = result.is_a?(JedNative::Rows) ? result.each.to_a : result.rows
      [:ok, result.cost, session.lifetime_cost - prior, rows]
    rescue JedNative::Error => error
      [error.sqlstate, result&.cost || session.engine.cost, session.lifetime_cost - prior]
    ensure
      result&.close if result.is_a?(JedNative::Rows)
      session.close
    end
  end

  def correlated_budget_prefixes(database)
    session = database.session
    session.execute_script('CREATE TABLE s(id i32 PRIMARY KEY, v i32); INSERT INTO s VALUES (1,10),(2,20); ' \
                           'CREATE TABLE o(id i32 PRIMARY KEY, v i32); INSERT INTO o VALUES (1,10),(2,20)')
    sql = 'SELECT (SELECT count(*) FROM s WHERE s.v = o.v) FROM o'
    assert(run_api(session, :execute, sql) == [[[1], [1]], 21], 'correlated baseline changed')
    session.close
    %i[max_cost lifetime_max_cost].each do |setting|
      (1..22).each do |ceiling|
        expected = cost_outcome(database, :execute, sql, setting, ceiling)
        %i[query execute_prepared query_prepared].each do |api|
          actual = cost_outcome(database, api, sql, setting, ceiling)
          assert(actual == expected, "#{api} changed #{setting}=#{ceiling}: #{actual.inspect} != #{expected.inspect}")
        end
        # A session whose lifetime budget is spent stops even at a drained statement.
        next unless ceiling == 21
        assert(expected[0] == (setting == :max_cost ? :ok : '54P02'), 'exact final unguarded output must complete')
      end
    end
  ensure
    session&.close
  end

  def run
    %i[memory file].each do |mode|
      with_database(mode) do |database|
        ordered_page_blocks(database)
        payload_blocks(database)
        pages_before_rows(database)
        correlated_budget_prefixes(database)
      end
    end
    puts 'ruby-native scan cost: full bound blocks, lazy row access, payload slabs and correlated budget prefixes passed'
  end
end

NativeScanCostTests.run
