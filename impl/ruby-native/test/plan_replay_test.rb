# frozen_string_literal: true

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
    engine = database.engine
    binding = JedNative::ParameterBindings.new(engine, statement).tap(&:resolve)
    engine.instance_variable_set(:@native_binding_types, binding.types)
    engine.instance_variable_set(:@params, binding.bind(params))
    planner = JedNative::QueryPlanner.new(engine, params, request: request)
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

  def run
    database = JedNative.memory
    database.execute('CREATE TABLE orders (id integer PRIMARY KEY, amount integer)')
    database.execute('INSERT INTO orders SELECT g, g * 100 FROM generate_series(1, 10) g')
    database.execute('CREATE INDEX "order amount" ON orders(amount)')
    captures(database)
    requests(database)
    malformed(database)
    unavailable(database)
    sites(database)
    puts 'plan replay: ok'
  end
end

RubyPlanReplayTest.run
