# frozen_string_literal: true

require_relative '../lib/jed_native'
require 'timeout'

module NativeSessionTests
  module_function
  def assert(value, message) = (raise(message) unless value)
  def error(code)
    yield
    raise "expected #{code}"
  rescue JedNative::Error => caught
    assert(caught.sqlstate == code, "expected #{code}, got #{caught.sqlstate}")
  end
  # A read-write block holds the writer slot from its BEGIN, and a query that advances a sequence
  # through a view is a write (transactions.md §4.3, views.md §4.1).
  def writes_take_the_writer_slot
    JedNative.memory do |core|
      one, two = core.session(lock_timeout_ms: 5), core.session(lock_timeout_ms: 5)
      one.execute('CREATE SEQUENCE s')
      one.execute("CREATE VIEW v AS SELECT nextval('s') AS n")
      one.execute('CREATE VIEW w AS SELECT * FROM v')
      values = [one, two, one].map { |session| session.query('SELECT * FROM w').to_a.flatten }
      assert(values == [[1], [2], [3]], "a sequence read through a view was not committed: #{values}")
      two.execute('BEGIN')
      error('55P03') { one.query('SELECT * FROM w').to_a }
      error('55P03') { one.execute('EXPLAIN ANALYZE SELECT * FROM w') }
      error('55P03') { one.execute('BEGIN') }
      assert(one.query('SELECT 1').to_a == [[1]], 'a read waited for the writer')
      two.execute('ROLLBACK')
      assert(one.execute('SELECT * FROM w').rows == [[4]], 'the slot was not released')
      assert(!core.writer_held?, 'an autocommit write kept the slot')
    end
  end

  def run
    writes_take_the_writer_slot
    JedNative.memory do |core|
      s = core.session
      core.execute('create table t(id i32 primary key)')
      core.execute('begin')
      core.execute('insert into t values(1)')
      core.execute('rollback')
      assert(core.query('select * from t').rows == [[1]], 'bare database calls have independent sessions')
      summary = s.execute_script("insert into t values(2); select 1; insert into t values(3);")
      assert(summary.statements_run == 3 && summary.rows_affected_total == 2, 'script summary')
      s.begin
      s.execute_script('insert into t values(4)')
      assert(s.status == :open, 'script joins open transaction')
      error('25001') { s.transaction { raise 'must not enter nested block' } }
      assert(s.status == :open, 'nested scoped begin preserves outer transaction')
      s.rollback
      error('0A000') { s.execute_script('insert into t values(5); COMMIT;') }
      assert(s.query('select id from t order by id').rows == [[1], [2], [3]], 'script rejection rolls back')
      s.max_sql_length = 10
      summary = s.execute_script('SELECT 1; SELECT 2; SELECT 3')
      assert(summary.statements_run == 3, 'SQL length applies to each statement')
      s.max_sql_length = 1_048_576

      held = core.write_session
      waiting, acquired, release = Queue.new, Queue.new, Queue.new
      thread = Thread.new do
        waiting << true
        child = core.write_session
        acquired << child.query('select count(*) from t').rows
        release.pop
        child.rollback
        child.close
      end
      waiting.pop
      Thread.pass until thread.status == 'sleep'
      assert(acquired.empty?, 'real second writer blocks')
      read = core.read_session
      assert(read.query('select count(*) from t').rows == [[3]], 'reader proceeds while writer blocked')
      held.execute('insert into t values(4)')
      held.commit
      assert(Timeout.timeout(2) { acquired.pop } == [[4]], 'writer handoff captures newly committed rows')
      release << true
      thread.join
      assert(read.query('select count(*) from t').rows == [[3]], 'held reader snapshot stays fixed')
      read.close
      held.close
      held = core.write_session
      impatient = core.session(lock_timeout_ms: 1)
      error('55P03') { impatient.execute('insert into t values(5)') }
      # The wait lasts as long as the setting says, and leaves no transaction and no row behind.
      impatient.lock_timeout_ms = 50
      [-> { impatient.execute('insert into t values(5)') }, -> { impatient.begin(true) }, -> { impatient.update { nil } }].each do |write|
        started = Process.clock_gettime(Process::CLOCK_MONOTONIC)
        error('55P03', &write)
        assert(Process.clock_gettime(Process::CLOCK_MONOTONIC) - started >= 0.05, 'a writer gave up before its timeout')
        assert(impatient.status == :idle, 'a timed-out writer has a transaction')
      end
      held.rollback
      held.close
      impatient.execute('insert into t values(6)')
      assert(core.query('select id from t where id > 4').rows == [[6]], 'a timed-out write ran')
      impatient.execute('delete from t where id = 6')
      impatient.close
    end
    JedNative.memory do |core|
      sessions = Array.new(2) { core.session }
      sessions.each do |session|
        session.execute('create temp table scratch (id serial, v text)')
        session.execute("insert into scratch (v) values ('x'), ('y')")
        assert(session.query('select name, last_value from temp.jed_sequences').rows == [['scratch_id_seq', 2]], 'a temp serial counts in its own session')
      end
      assert(core.query('select name from jed_sequences').rows.empty?, 'the sequence of a temp serial is never published')
    end
    spans = JedNative.split_statements("-- ;\nSELECT ';'; /* ; /* ; */ */ SELECT $$a;b$$; SELECT E'a\\\';b'; -- final").to_a
    assert(spans.length == 3 && spans[1].text.include?('$$a;b$$'), 'splitter respects quoted and commented semicolons')
    assert(spans.all? { |span| span.offset.is_a?(Integer) }, 'split spans expose byte offsets')
    puts 'ruby-native sessions: fresh helpers, settings, scripts, thread gate and pinned snapshots passed'
  end
end
NativeSessionTests.run
