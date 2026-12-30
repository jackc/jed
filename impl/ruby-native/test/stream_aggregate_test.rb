# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# SQL values/costs are covered by the aggregate corpus. These checks cover the
# file execution lane's retention invariant and its contextual budget gate.
module NativeStreamAggregateTests
  module_function

  def assert(value, message)
    raise message unless value
  end

  # The most rows any spool took: the table and the output of a whole-table
  # aggregate hold its one group.
  def spooled
    counts = Hash.new(0).compare_by_identity
    trace = TracePoint.new(:call) do |event|
      counts[event.self] += 1 if event.defined_class == JedNative::RowSpool && event.method_id == :push
    end
    result = nil
    trace.enable { result = yield }
    [result, counts.values.max || 0]
  end

  # A direct argument is read once per group from the grouped row, uncharged; the
  # subquery inside it charges its own work, up to the ceiling.
  def direct_arguments
    JedNative.memory do |database|
      db = database.session
      db.execute('CREATE TABLE d (id i32 PRIMARY KEY, k i32, v i32)')
      db.execute('INSERT INTO d VALUES (1, 1, 10), (2, 2, 20), (3, 3, 30), (4, 1, 40), (5, 2, NULL), (6, 3, 60)')
      from = 'WITHIN GROUP (ORDER BY v) FROM d GROUP BY k'
      read = lambda do |sql|
        result = db.query(sql)
        [result.rows, result.cost]
      end
      constant = read.call("SELECT k, percentile_disc(1.0) #{from}").last
      rows, cost = read.call("SELECT k, percentile_disc((SELECT 1.0 / k) * 1.0) #{from}")
      assert(rows == [[1, 40], [2, 20], [3, 30]], "the grouping key a direct argument's subquery reads: #{rows}")
      assert(cost == 73 && constant < 73, "a direct argument's cost: #{cost}, #{constant}")
      db.max_cost = 60
      begin
        db.query("SELECT k, percentile_disc((SELECT 1.0 / k) * 1.0) #{from}").rows
        raise 'expected the ceiling'
      rescue JedNative::Error => error
        assert(error.sqlstate == '54P01', "a direct argument passed the ceiling: #{error.sqlstate}")
      end
      db.max_cost = 0
      assert(read.call("SELECT k, percentile_disc(1.0) #{from}").last == constant, 'the meter after a ceiling')
    end
  end

  def run
    direct_arguments
    Dir.mktmpdir('jed-ruby-stream-aggregate') do |directory|
      JedNative.create(File.join(directory, 'db'), locking: :exclusive) do |database|
        session = database.session
        session.execute('CREATE TABLE t(id i32 PRIMARY KEY, v i32, f f64)')
        session.execute('INSERT INTO t VALUES (1, 10, 1.5), (2, 20, 2.5), (3, NULL, NULL), (4, -4, -1.0)')
        [
          'SELECT count(*), count(v), sum(v), min(v), max(v), sum(f), avg(f) FROM t',
          'SELECT count(*)+1, sum(v) FROM t WHERE v > 0',
          'SELECT count(*), min(v) FROM t WHERE false',
          'SELECT count(*) FROM t LIMIT 0',
          'SELECT sum(v) FROM t OFFSET 1'
        ].each do |sql|
          fast, retained = spooled { session.execute(sql) }
          assert(retained <= 1, "plain aggregate spooled its input: #{sql}")
          session.max_cost = 1_000_000
          ordinary, retained = spooled { session.execute(sql) }
          assert(retained <= 1, "limited aggregate spooled its input: #{sql}")
          assert(fast.rows == ordinary.rows && fast.cost == ordinary.cost, 'streaming aggregate changed values or successful cost')
          session.max_cost = 0
        end
        prepared = session.prepare('SELECT count(*) FROM t')
        session.max_query_memory_bytes = 4096
        result, retained = spooled { session.query_prepared(prepared).rows }
        assert(result == [[4]] && retained <= 1, 'memory-limited aggregate spooled its input')
        session.max_query_memory_bytes = 0
        result, retained = spooled { session.query_prepared(prepared).rows }
        assert(result == [[4]] && retained <= 1, 'restored unlimited budget did not stream retained statement')
        begin
          session.execute('SELECT count(*) FROM t WHERE 10 / (id - 2) > 0')
          raise 'expected division by zero'
        rescue JedNative::Error => error
          assert(error.sqlstate == '22012', 'streamed predicate error changed')
          # A page, every row of the scan, and three operators for each row tested (cost.md §6.2).
          assert(session.engine.cost == 11, 'failed walk lost a charge or paid for folds')
        end
        session.close
      end
    end
    puts 'ruby-native stream aggregates: no retained input spools, stable results/costs, contextual budgets and predicate errors passed'
  end
end

NativeStreamAggregateTests.run
