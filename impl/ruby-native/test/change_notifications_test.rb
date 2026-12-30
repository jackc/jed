# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# Change notifications — Database#data_version and the commit hook
# (spec/design/change-notifications.md). A host-API surface the corpus cannot reach; other processes'
# commits are the process corpus's change_notifications.process.toml. Mirrors
# impl/rust/tests/change_notifications.rs.
module NativeChangeNotificationTests
  module_function

  def assert_equal(expected, actual, message)
    raise "#{message}: expected #{expected.inspect}, got #{actual.inspect}" unless expected == actual
  end

  def error(code)
    yield
    raise "expected #{code}"
  rescue JedNative::Error => caught
    raise "expected #{code}, got #{caught.sqlstate}: #{caught.message}" unless caught.sqlstate == code
  end

  # An event as one line: `database txid tables [schema]`, `?` for unknown tables.
  def render(event)
    tables = event.tables.nil? ? '?' : (event.tables.empty? ? '-' : event.tables.join(','))
    "#{event.database} #{event.txid} #{tables}#{event.schema_changed ? ' schema' : ''}"
  end

  def record(database)
    log = []
    database.set_commit_hook { |event| log << render(event) }
    log
  end

  def take(log) = log.dup.tap { log.clear }

  def commits_report_their_tables
    JedNative.memory do |db|
      db.execute('CREATE TABLE t (id i64 PRIMARY KEY, v i64)')
      db.execute('CREATE TABLE u (id i64 PRIMARY KEY, t_id i64 REFERENCES t ON DELETE CASCADE)')
      db.execute('CREATE SEQUENCE s')
      base = db.data_version('main')
      log = record(db)
      db.execute('INSERT INTO t VALUES (1, 1), (2, 2)')
      db.execute('INSERT INTO u VALUES (10, 1)')
      # A zero-row delete is an unchanged commit: no event, no new version.
      db.execute('DELETE FROM t WHERE id = 99')
      # A foreign-key cascade changes the referencing table too.
      db.execute('DELETE FROM t WHERE id = 1')
      # A catalog-only change lists no table.
      db.execute('CREATE INDEX t_v ON t (v)')
      # A sequence-only commit lists nothing.
      db.query("SELECT nextval('s')")
      db.execute('ALTER TABLE u RENAME TO w')
      db.execute('DROP TABLE w')
      db.execute('DELETE FROM t')
      assert_equal(["main #{base + 1} t", "main #{base + 2} u", "main #{base + 3} t,u", "main #{base + 4} - schema",
                    "main #{base + 5} -", "main #{base + 6} u,w schema", "main #{base + 7} w schema", "main #{base + 8} t"],
                   take(log), 'table sets')
      assert_equal(base + 8, db.data_version('main'), 'data_version')
    end
  end

  # An ALTER lists the table only when it stores the rows again, whatever values they then hold.
  def an_alter_lists_a_table_it_rewrites
    JedNative.memory do |db|
      db.execute('CREATE TABLE t (id i64 PRIMARY KEY, v i64)')
      db.execute('INSERT INTO t VALUES (1, 1), (2, 2)')
      base = db.data_version('main')
      log = record(db)
      db.execute('ALTER TABLE t ADD CHECK (v < 1000)')
      db.execute('ALTER TABLE t ALTER COLUMN v SET DEFAULT 4')
      db.execute('ALTER TABLE t ALTER COLUMN v TYPE i64')
      db.execute('ALTER TABLE t ADD COLUMN w i64')
      assert_equal(["main #{base + 1} - schema", "main #{base + 2} - schema", "main #{base + 3} t schema", "main #{base + 4} t schema"],
                   take(log), 'ALTER events')
    end
  end

  def sequence_ddl_changes_the_schema_and_its_counter_does_not
    JedNative.memory do |db|
      base = db.data_version('main')
      log = record(db)
      db.execute('CREATE SEQUENCE s')
      db.query("SELECT nextval('s')")
      db.query("SELECT setval('s', 10)")
      db.execute('ALTER SEQUENCE s RESTART')
      db.execute('ALTER SEQUENCE s INCREMENT BY 2')
      db.execute('ALTER SEQUENCE s RENAME TO s2')
      db.execute('DROP SEQUENCE s2')
      assert_equal(["main #{base + 1} - schema", "main #{base + 2} -", "main #{base + 3} -", "main #{base + 4} -",
                    "main #{base + 5} - schema", "main #{base + 6} - schema", "main #{base + 7} - schema"],
                   take(log), 'sequence events')
    end
  end

  def a_block_reports_once_and_a_rollback_not_at_all
    JedNative.memory do |db|
      db.execute('CREATE TABLE b (id i64 PRIMARY KEY)')
      db.execute('CREATE TABLE a (id i64 PRIMARY KEY)')
      base = db.data_version('main')
      log = record(db)
      s = db.session
      s.begin(true)
      s.execute('INSERT INTO b VALUES (1)')
      s.execute('INSERT INTO a VALUES (1)')
      s.execute('CREATE TABLE c (id i64 PRIMARY KEY)')
      assert_equal([], take(log), 'nothing delivered while the block is open')
      s.commit
      assert_equal(["main #{base + 1} a,b,c schema"], take(log), 'block event')
      s.begin(true)
      s.execute('INSERT INTO a VALUES (2)')
      s.rollback
      # A writable CTE and an empty block.
      s.execute('WITH x AS (INSERT INTO a VALUES (3) RETURNING id) INSERT INTO b SELECT id FROM x')
      s.begin(true)
      s.commit
      assert_equal(["main #{base + 2} a,b"], take(log), 'rollback and writable CTE')
      assert_equal(base + 2, db.data_version('main'), 'data_version after block')
      s.close
    end
  end

  def main_and_an_attachment_commit_together
    JedNative.memory do |db|
      db.attach('aux', :memory)
      db.execute('CREATE TABLE t (id i64 PRIMARY KEY)')
      db.execute('CREATE TABLE aux.x (id i64 PRIMARY KEY)')
      main = db.data_version('main')
      aux = db.data_version('aux')
      log = record(db)
      db.update do |tx|
        tx.execute('INSERT INTO aux.x VALUES (1)')
        tx.execute('INSERT INTO t VALUES (1)')
      end
      db.execute('INSERT INTO aux.x VALUES (2)')
      assert_equal(["main #{main + 1} t", "aux #{aux + 1} x", "aux #{aux + 2} x"], take(log), 'attachment events')
      assert_equal(aux + 2, db.data_version('aux'), 'attachment data_version')
      error('42704') { db.data_version('temp') }
      error('42704') { db.data_version('nope') }
      db.detach('aux')
      error('42704') { db.data_version('aux') }
    end
  end

  def a_hook_may_commit_and_its_events_follow
    JedNative.memory do |db|
      db.execute('CREATE TABLE t (id i64 PRIMARY KEY)')
      db.execute('CREATE TABLE audit (n i64)')
      base = db.data_version('main')
      log = []
      db.set_commit_hook do |event|
        log << render(event)
        if event.tables == ['t']
          db.execute('INSERT INTO audit VALUES (1)')
          # Delivered after this hook returns, not inside it.
          assert_equal(1, log.length, 'reentrant delivery')
        end
      end
      db.execute('INSERT INTO t VALUES (1)')
      assert_equal(["main #{base + 1} t", "main #{base + 2} audit"], take(log), 'hook commit')
    end
  end

  def replacing_and_removing_the_hook
    JedNative.memory do |db|
      db.execute('CREATE TABLE t (id i64 PRIMARY KEY)')
      first = record(db)
      db.execute('INSERT INTO t VALUES (1)')
      second = record(db)
      db.execute('INSERT INTO t VALUES (2)')
      db.set_commit_hook(nil)
      db.execute('INSERT INTO t VALUES (3)')
      assert_equal(1, take(first).length, 'first hook')
      assert_equal(1, take(second).length, 'second hook')
    end
  end

  def compaction_is_not_reported
    Dir.mktmpdir('jed-notify') do |directory|
      db = JedNative.create(File.join(directory, 'compact.jed'), fsync: false)
      db.execute('CREATE TABLE t (id i64 PRIMARY KEY)')
      base = db.data_version('main')
      log = record(db)
      db.execute('INSERT INTO t VALUES (1)')
      db.compact('main')
      # The compaction advances the version but is no commit the hook hears of.
      assert_equal(base + 2, db.data_version('main'), 'compaction version')
      db.execute('INSERT INTO t VALUES (2)')
      assert_equal(["main #{base + 1} t", "main #{base + 3} t"], take(log), 'file events')
      db.close
    end
  end

  # A truncated table is reported only when it held rows, one CASCADE added included.
  def truncate_reports_the_tables_that_held_rows
    JedNative.memory do |db|
      db.execute('CREATE TABLE t (id i64 PRIMARY KEY, v i64 UNIQUE)')
      db.execute('CREATE TABLE u (id serial PRIMARY KEY, t_id i64 REFERENCES t)')
      db.execute('CREATE TABLE empty (id i64 PRIMARY KEY, t_id i64 REFERENCES t)')
      db.execute('INSERT INTO t VALUES (1, 1), (2, 2)')
      db.execute('INSERT INTO u (t_id) VALUES (1)')
      base = db.data_version('main')
      log = record(db)
      db.execute('TRUNCATE t CASCADE')
      db.execute('TRUNCATE t, u, empty')
      db.execute('INSERT INTO u (t_id) VALUES (NULL)')
      db.execute('TRUNCATE u RESTART IDENTITY')
      assert_equal(["main #{base + 1} t,u", "main #{base + 2} u", "main #{base + 3} u"], take(log), 'truncate events')
    end
  end

  # DDL always commits a version (transactions.md §2.1), even when it changes nothing.
  def ddl_that_changes_nothing_still_commits
    JedNative.memory do |db|
      db.attach('a')
      %w[main a].each do |name|
        db.execute("CREATE TABLE #{name}.t (id i64)")
        base = db.data_version(name)
        log = record(db)
        db.execute("ALTER TABLE #{name}.t ADD COLUMN IF NOT EXISTS id i64")
        assert_equal(["#{name} #{base + 1} - schema"], take(log), 'an unchanged ALTER TABLE')
      end
    end
  end

  # A database that no statement changed reports nothing, and a detached one leaves nothing behind.
  def an_attachment_reports_from_its_own_first_version
    JedNative.memory do |db|
      db.attach('a')
      log = record(db)
      2.times do
        db.execute('CREATE TABLE a.t (id i64)')
        db.execute('INSERT INTO a.t VALUES (1)')
        db.compact('a')
        db.execute('INSERT INTO a.t VALUES (2)')
        assert_equal(['a 1 t schema', 'a 2 t', 'a 4 t'], take(log), 'the attachment events')
        db.detach('a')
        db.attach('a')
      end
    end
  end

  # Main's image after a compaction, or from an image, is its committed state.
  def an_attachments_commit_is_not_mains
    image = JedNative.memory do |db|
      db.execute('CREATE TABLE t (id i64 PRIMARY KEY, a i64[])')
      db.execute('CREATE TABLE u (d decimal, s text)')
      db.execute('CREATE INDEX ON t USING gin (a)')
      db.execute('CREATE SEQUENCE s')
      db.execute('CREATE VIEW v AS SELECT id FROM t')
      db.execute('INSERT INTO t VALUES (1, ARRAY[1])')
      db.execute('INSERT INTO u VALUES (1, NULL)')
      db.execute('ANALYZE t')
      db.serialize
    end
    [false, true].each do |compacted|
      JedNative.from_image(image) do |db|
        db.compact if compacted
        db.attach('a')
        log = record(db)
        db.execute('CREATE TABLE a.t (id i64)')
        assert_equal(['a 1 t schema'], take(log), "the events, compacted #{compacted}")
      end
    end
  end

  def run
    %i[commits_report_their_tables an_alter_lists_a_table_it_rewrites sequence_ddl_changes_the_schema_and_its_counter_does_not
       a_block_reports_once_and_a_rollback_not_at_all main_and_an_attachment_commit_together
       a_hook_may_commit_and_its_events_follow replacing_and_removing_the_hook compaction_is_not_reported
       truncate_reports_the_tables_that_held_rows ddl_that_changes_nothing_still_commits
       an_attachment_reports_from_its_own_first_version an_attachments_commit_is_not_mains].each { |name| send(name) }
    puts 'ruby-native change notifications: 12 tests passed'
  end
end

NativeChangeNotificationTests.run
