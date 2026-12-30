# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# Attachment creation/detach, filesystem durability, and host statement reuse
# are outside the SQL transcript's vocabulary.
module NativeDomainTests
  module_function

  def assert(condition, message)
    raise message unless condition
  end

  def error(code)
    yield
    raise "expected #{code}, got success"
  rescue JedNative::Error => exception
    assert(exception.sqlstate == code, "expected #{code}, got #{exception.sqlstate}")
  end

  # An attachment's free pages wait until no reader is live (attached-databases.md §5).
  def a_pinned_reader_keeps_its_attached_pages
    %i[exclusive auto].each do |locking|
      Dir.mktmpdir('jed-ruby-domains') do |directory|
        path = File.join(directory, 'a.jed')
        JedNative.create(path, page_size: 256, fsync: false, locking: locking).close
        JedNative.memory do |db|
          db.attach('a', path, fsync: false, locking: locking, cache_bytes: 1)
          writer, reader = db.session, db.session
          writer.execute('CREATE TABLE a.t (id i64 PRIMARY KEY, s text)')
          writer.execute("INSERT INTO a.t SELECT g, repeat('x', 60) FROM generate_series(1, 200) g")
          reader.execute('BEGIN READ ONLY')
          probe = 'SELECT count(*), min(s), max(s) FROM a.t'
          before = reader.query(probe).rows
          8.times { |round| writer.execute("UPDATE a.t SET s = repeat('#{round}', 60)") }
          assert(reader.query(probe).rows == before, "a pinned reader lost its attached snapshot (#{locking})")
          reader.execute('COMMIT')
        end
      end
    end
  end

  # Only an open write transaction refuses an attach; any live reader refuses a detach (api.md §2.3).
  def attaching_needs_only_the_writer_slot
    JedNative.memory do |db|
      reader, writer = db.session, db.session
      reader.execute('BEGIN READ ONLY')
      db.attach('a')
      error('42P01') { reader.query('SELECT * FROM a.t') }
      error('55006') { db.detach('a') }
      reader.execute('ROLLBACK')
      writer.execute('BEGIN')
      error('55006') { db.attach('b') }
      writer.execute('COMMIT')
      db.detach('a')
    end
  end

  # A limit and a version belong to the attached database, not to its name.
  def memory_attachments_have_the_handles_page_size
    JedNative.memory(page_size: 256) do |db|
      db.attach('a')
      assert(db.storage_bytes('a') == 3 * 256, 'an empty attachment has the page size of its handle')
      db.set_max_storage_bytes(1024, 'a')
      error('54P06') { db.execute('CREATE TABLE a.t AS SELECT g FROM generate_series(1, 500) g') }
      db.detach('a')
      db.attach('a')
      db.execute('CREATE TABLE a.t AS SELECT g FROM generate_series(1, 500) g')
      assert(db.data_version('a') == 1, 'a new attachment starts at its own version')
      db.compact('a')
      assert(db.data_version('a') == 2, 'compaction commits a version')
    end
  end

  def a_view_created_in_main_survives_a_reopen
    Dir.mktmpdir('jed-ruby-domains') do |directory|
      path = File.join(directory, 'main.jed')
      JedNative.create(path) { |db| db.execute('CREATE VIEW main.v AS SELECT 1 AS one') }
      JedNative.open(path) { |db| assert(db.query('SELECT * FROM v').rows == [[1]], 'main.v was not stored') }
    end
  end

  def run
    JedNative.memory do |db|
      db = db.session
      db.attach('Refs')
      error('42710') { db.attach('Refs') }
      error('42710') { db.attach('main') }
      error('42710') { db.attach('temp') }
      error('42710') { db.attach('') }
      error('42P01') { db.query('SELECT * FROM refs.t') }
      db.execute('CREATE TABLE "Refs".t (id i32 PRIMARY KEY)')
      prepared = db.prepare('SELECT id FROM "Refs".t ORDER BY id')
      db.execute('BEGIN')
      db.execute('INSERT INTO "Refs".t VALUES (1)')
      db.execute('SAVEPOINT s')
      db.execute('INSERT INTO "Refs".t VALUES (2)')
      error('55006') { db.detach('Refs') }
      db.execute('ROLLBACK TO s')
      assert(db.query_prepared(prepared).rows == [[1]], 'attachment savepoint restores its rows')
      db.execute('ROLLBACK')
      assert(db.query_prepared(prepared).rows.empty?, 'attachment transaction rollback restores its rows')
      db.detach('Refs')
      error('42P01') { db.query_prepared(prepared) }
      error('42704') { db.detach('Refs') }
      db.attach('Refs')
      db.execute('CREATE TABLE "Refs".t (id text)')
      db.execute("INSERT INTO \"Refs\".t VALUES ('new')")
      assert(db.query_prepared(prepared).rows == [['new']], 'reattach binds a prepared statement to the new catalog')
      db.attach('ro', :memory, :read_only)
      error('25006') { db.execute('CREATE TABLE ro.t (id i32)') }
    end

    Dir.mktmpdir('jed-ruby-domains') do |directory|
      main_path = File.join(directory, 'main.jed')
      ref_path = File.join(directory, 'ref.jed')
      JedNative.create(ref_path) do |db|
        db = db.session
        db.execute('CREATE TABLE t (id i32 PRIMARY KEY, value text)')
        db.execute("INSERT INTO t VALUES (1, 'original')")
      end
      JedNative.create(main_path) do |db|
        db = db.session
        db.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
        db.attach('ref', ref_path)
        original_main = File.binread(main_path)
        db.execute("UPDATE ref.t SET value = 'updated' WHERE id = 1")
        assert(File.binread(main_path) == original_main, 'attachment-only commit must not rewrite main')
        db.execute('BEGIN')
        db.execute('INSERT INTO t VALUES (1)')
        db.execute("UPDATE ref.t SET value = 'forbidden' WHERE id = 1")
        error('0A000') { db.execute('COMMIT') }
        db.execute('ROLLBACK')
        assert(db.query('SELECT * FROM t').rows.empty?, 'second durable writer rejection rolls back main')
        db.execute('BEGIN')
        db.execute('SAVEPOINT s')
        db.execute('INSERT INTO t VALUES (2)')
        db.execute('ROLLBACK TO s')
        db.execute("UPDATE ref.t SET value = 'savepoint' WHERE id = 1")
        db.execute('COMMIT')
        db.detach('ref')
        db.attach('ref', ref_path, :read_only)
        assert(db.query('SELECT value FROM ref.t').rows == [['savepoint']], 'attachment persisted its own catalog')
        error('25006') { db.execute("UPDATE ref.t SET value = 'forbidden'") }
        error('25006') { db.execute('ALTER TABLE ref.t ADD COLUMN extra i32') }
        db.execute('INSERT INTO t VALUES (3)')
      end
      JedNative.open(ref_path) do |db|
        db = db.session
        assert(db.query('SELECT id, value FROM t').rows == [[1, 'savepoint']], 'standalone reopen sees attachment commits')
      end
      JedNative.open(main_path) do |db|
        db = db.session
        assert(db.query('SELECT * FROM t').rows == [[3]], 'main commits remain independent')
        error('42P01') { db.query('SELECT * FROM ref.t') }
      end
    end
    a_pinned_reader_keeps_its_attached_pages
    attaching_needs_only_the_writer_slot
    memory_attachments_have_the_handles_page_size
    a_view_created_in_main_survives_a_reopen
    puts 'ruby-native domains: host attachment lifecycle, read-only checks, savepoints, isolated durability passed'
  end
end

NativeDomainTests.run
