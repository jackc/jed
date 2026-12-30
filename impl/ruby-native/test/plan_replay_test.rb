# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# Plan choices and requests (plan-replay.md) at the planner. The corpus sees
# only the plan a statement gets without a request.
module RubyPlanReplayTest
  module_function

  PAIR = 'SELECT count(*) FROM orders a JOIN orders b ON a.id=b.id'
  THREE = "#{PAIR} JOIN orders c ON b.id=c.id"

  def assert(condition, message) = condition || raise(message)

  def plan(database, sql, request = nil, params = [])
    statement = JedNative::Parser.new(sql).parse.first
    statement = statement.merge(plan_request: request) if request
    engine = database.engine
    binding = JedNative::ParameterBindings.new(engine, statement).tap(&:resolve)
    engine.instance_variable_set(:@native_binding_types, binding.types)
    engine.instance_variable_set(:@params, binding.bind(params))
    planner = JedNative::QueryPlanner.new(engine, params)
    planner.plan_choices(planner.plan(statement))
  end

  def refused(code, suffix = '')
    yield
  rescue JedNative::Error => e
    assert(e.sqlstate == code && e.message.end_with?(suffix), "expected #{code} #{suffix}, got #{e.message}")
  else
    raise "expected #{code} #{suffix}"
  end

  def captures(database)
    ['SELECT id FROM orders WHERE id=2', 'SELECT id FROM orders ORDER BY id DESC LIMIT 4', 'SELECT id FROM orders ORDER BY amount DESC LIMIT 4',
     PAIR, THREE, 'SELECT count(*) FROM orders a, orders b, orders c WHERE a.id=b.id AND b.id=c.id',
     'SELECT count(*) FROM orders WHERE id=(SELECT max(id) FROM orders)'].each do |sql|
      choices = plan(database, sql)
      assert(choices && plan(database, sql, choices) == choices, "#{sql}: #{choices.inspect}")
    end
    assert(plan(database, 'SELECT id FROM orders ORDER BY id DESC LIMIT 4') == ['v1', '1 reverse full'], 'storage key order')
    assert(plan(database, 'SELECT id FROM orders ORDER BY amount DESC LIMIT 4') == ['v1', '1 reverse btree:order amount'], 'index order')
    ['SELECT max(amount) FROM orders', 'SELECT id FROM (SELECT id FROM orders) o', 'SELECT 1', 'SELECT a.id FROM orders a LEFT JOIN orders b ON a.id=b.id'].each do |sql|
      assert(plan(database, sql).nil?, "#{sql} has choices")
    end
  end

  def requests(database)
    ['1 inl pk', '1 hash full', '1 nested full'].each do |step|
      request = ['v1', '2 scan full', step]
      assert(plan(database, PAIR, request) == request, step)
    end
    # Both ON clauses become ready only at the third step.
    [['v1', '1 * *', '3 nested full'], ['v1', '1 scan full', '3 nested full', '2 inl@1 pk'], ['v1', '1 scan full', '3 nested full', '2 inl@2 pk']].each do |request|
      choices = plan(database, THREE, request)
      assert(choices.length == 4 && choices[2] == request[2] && (request.length < 4 || choices == request), "#{request}: #{choices}")
    end
    request = ['v1', '1 scan btree:order amount']
    assert(plan(database, 'SELECT id FROM orders WHERE amount=$1', request, [200]) == request, 'bound parameter')
  end

  def malformed(database)
    [[], ['v1'], ['v2', '1 * *'], ['v1', '0 scan full'], ['v1', '01 scan full'], ['v1', '1 scan full', '1 hash full'], ['v1', '1 ignore pk'],
     ['v1', '1 inl@64 pk'], ['v1', '1 scan btree:'], ['v1', "1 scan gin:\0"], ['v1', "1 scan gin:#{'a' * 16_384}"], ['v1', '1  scan full'], ['v1', "1 scan btree:\xFF"]].each do |request|
      refused('22023', 'invalid plan request') { plan(database, PAIR, request) }
    end
  end

  def unavailable(database)
    { [PAIR, ['v1', '3 * *']] => 1, [PAIR, ['v1', '1 scan full', '2 inl full']] => 2,
      [THREE, ['v1', '2 scan full', '3 inl@2 pk', '1 inl@2 pk']] => 3, [THREE, ['v1', '1 scan full', '2 inl@2 pk']] => 2,
      ['SELECT count(*) FROM orders a CROSS JOIN orders b', ['v1', '1 * *', '2 hash full']] => 2,
      ['SELECT id FROM orders WHERE amount=200', ['v1', '1 scan btree:missing']] => 1 }.each do |(sql, request), step|
      refused('22023', "step #{step}") { plan(database, sql, request) }
    end
    ['SELECT count(*) FROM orders a LEFT JOIN orders b ON a.id=b.id', 'SELECT max(amount) FROM orders', 'SELECT 1'].each do |sql|
      refused('0A000') { plan(database, sql, ['v1', '1 * *']) }
    end
  end

  # Two uses of one body stay apart for an executor's counters.
  def sites(database)
    ["WITH w AS NOT MATERIALIZED (SELECT * FROM orders WHERE id > 2) SELECT * FROM w a JOIN w b ON a.id = b.amount ORDER BY a.amount LIMIT 3",
     'SELECT id FROM orders UNION SELECT amount FROM orders ORDER BY 1', "#{THREE} WHERE a.amount + 0 > 1"].each do |sql|
      statement = JedNative::Parser.new(sql).parse.first
      _, lines = JedNative::QueryPlanner.new(database.engine).explain(statement)
      assert(lines.map(&:site).uniq.length == lines.length, "#{sql}: #{lines.map(&:site)}")
    end
  end

  def drain(rows)
    before = rows.stats
    values = rows.map(&:to_a)
    after = rows.stats
    assert(!before.complete && after.complete && before.plan_choices == after.plan_choices, "stats: #{before} #{after}")
    [after, values]
  end

  # A request travels with its prepared statement, whatever the session captures.
  def prepared(database)
    capturing = database.session(capture_plan: true)
    quiet = database.session
    ['SELECT id FROM orders WHERE id=2', 'SELECT id FROM orders ORDER BY id DESC LIMIT 4', 'SELECT id FROM orders ORDER BY amount DESC LIMIT 4',
     PAIR, THREE, 'SELECT count(*) FROM orders a, orders b, orders c WHERE a.id=b.id AND b.id=c.id',
     'SELECT count(*) FROM orders WHERE id=(SELECT max(id) FROM orders)'].each do |sql|
      natural, values = drain(capturing.query(sql))
      assert(natural.actual_rows == values.length && natural.plan.first.estimated_rows.positive?, "#{sql}: #{natural}")
      choices = natural.plan_choices.map(&:dup)
      statement = capturing.prepare_with_plan(sql, choices)
      choices[1] << 'changed'
      stats, replayed = drain(quiet.query_prepared(statement))
      assert(stats.plan.empty? && stats.plan_choices.empty? && replayed == values, "#{sql}: #{stats}")
      assert(stats.actual_cost == natural.actual_cost, "#{sql}: #{stats.actual_cost} for #{natural.actual_cost}")
      stats, replayed = drain(capturing.query_prepared(statement))
      assert(stats.plan_choices == natural.plan_choices && replayed == values, "#{sql}: #{stats}")
    end
    rows = capturing.query('SELECT id FROM orders')
    rows.next
    rows.close
    assert(!rows.stats.complete && rows.stats.actual_rows == 1, "closed early: #{rows.stats}")

    statement = capturing.prepare_with_plan('SELECT id FROM orders WHERE amount=200 AND id<$1', ['v1', '1 scan btree:partial amount'])
    database.execute('CREATE INDEX "partial amount" ON orders(amount) WHERE id<4')
    [3, 8, 3].each do |limit|
      if limit == 8
        refused('22023', 'step 1') { quiet.query_prepared(statement, limit) }
        refused('22023', 'step 1') { quiet.execute_prepared(statement, limit) }
      else
        assert(drain(capturing.query_prepared(statement, limit)).last == [[2]], "limit #{limit}")
      end
    end
  ensure
    capturing&.close
    quiet&.close
  end

  # The work done is the requested plan's, whichever API runs it.
  def execution(database)
    session = database.session(capture_plan: true)
    costs = ['1 inl pk', '1 hash full', '1 nested full'].map do |step|
      request = ['v1', '2 scan full', step]
      statement = session.prepare_with_plan(PAIR, request)
      stats, rows = drain(session.query_prepared(statement))
      result = session.execute_prepared(statement)
      assert(stats.plan_choices == request && rows == [[10]] && result.rows == [[10]] && result.cost == stats.actual_cost, "#{step}: #{stats} #{result.cost}")
      stats.actual_cost
    end
    assert(costs == [52, 133, 333], "costs of the join methods: #{costs}")

    # A disconnected second input: both ON clauses are ready at the third step.
    [['v1', '1 * *', '3 nested full'], ['v1', '1 scan full', '3 nested full', '2 inl@1 pk'], ['v1', '1 scan full', '3 nested full', '2 inl@2 pk']].each do |request|
      stats, rows = drain(session.query_prepared(session.prepare_with_plan(THREE, request)))
      assert(stats.plan_choices[2] == request[2] && rows == [[10]], "#{request}: #{stats} #{rows}")
    end

    statement = session.prepare_with_plan(PAIR, ['v1', '1 scan full', '2 nested full'])
    { { max_cost: 50, lifetime_max_cost: 100_000 } => '54P01', { max_cost: 100_000, lifetime_max_cost: 50, capture_plan: true } => '54P02' }.each do |limits, code|
      limited = database.session(**limits)
      refused(code) { limited.execute_prepared(statement) }
      limited.close
    end
  ensure
    session&.close
  end

  def preparation(database)
    session = database.session
    ['DELETE FROM orders', "SELECT nextval('s')", "EXPLAIN #{PAIR}", 'VALUES (1)', 'SELECT 1 UNION SELECT 2', 'WITH w AS (SELECT 1) SELECT * FROM w'].each do |sql|
      refused('0A000', 'supported base-table SELECT') { session.prepare_with_plan(sql, ['v1', '1 * *']) }
    end
    [nil, 'v1', [], ['v1', 1]].each { |request| refused('22023', 'invalid plan request') { session.prepare_with_plan(PAIR, request) } }
    before = session.lifetime_cost
    refused('22023', 'step 1') { session.query_prepared(session.prepare_with_plan(PAIR, ['v1', '3 * *'])) }
    assert(session.lifetime_cost == before, 'a refused plan ran')
  ensure
    session&.close
  end

  def seeded(database)
    database.execute('CREATE TABLE orders (id integer PRIMARY KEY, amount integer)')
    database.execute('INSERT INTO orders SELECT g, g * 100 FROM generate_series(1, 10) g')
    database.execute('CREATE INDEX "order amount" ON orders(amount)')
    database
  end

  def run
    database = seeded(JedNative.memory)
    captures(database)
    requests(database)
    malformed(database)
    unavailable(database)
    sites(database)
    prepared(database)
    execution(database)
    preparation(database)
    # A file database may spill, which changes no plan and no cost.
    Dir.mktmpdir('jed-plan-replay-') do |directory|
      stored = seeded(JedNative.create(File.join(directory, 'replay.jed')))
      captures(stored)
      execution(stored)
      stored.close
    end
    puts 'plan replay: ok'
  end
end

RubyPlanReplayTest.run
