# frozen_string_literal: true

# The durable floor and waiting for it (validated-cow.md §4.2, api.md §2.11). Mirrors the Go core's
# batched_durability_test.go.
require 'timeout'
require 'tmpdir'
require_relative '../lib/jed_native'

module DurableCommitsTest
  module_function

  def assert(condition, message)
    raise message unless condition
  end

  def error(code)
    yield
  rescue JedNative::Error => caught
    assert(caught.sqlstate == code, "expected #{code}, got #{caught.message}")
    caught
  else
    raise "expected #{code}"
  end

  def storage_of(db, name = nil)
    return db.engine.instance_variable_get(:@storage) unless name
    db.engine.instance_variable_get(:@attachments).fetch(name)[:storage]
  end

  # Counts the barriers of a file, and makes each take `seconds`, as a real one does.
  def count_barriers(storage, seconds = 0)
    barriers = [0]
    %i[durable_sync sync_data].each do |name|
      storage.define_singleton_method(name) do |file|
        barriers[0] += 1
        sleep seconds if seconds.positive?
        super(file)
      end
    end
    barriers
  end

  def relaxed(path, **options, &block) = JedNative.create(path, synchronous: :off, flush_interval_ms: 0, **options, &block)
  def reopened(path, **options, &block) = JedNative.open(path, synchronous: :off, flush_interval_ms: 0, **options, &block)
  def versions(db, name = 'main') = [db.durable_version(name), db.data_version(name)]

  def durable(db, name = 'main')
    floor, committed = versions(db, name)
    assert(floor == committed, "durable version #{floor}, but #{committed} is committed")
  end

  def floor_trails_until_a_flush(directory)
    relaxed(File.join(directory, 'floor')) do |db|
      durable(db)
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      db.execute('INSERT INTO t VALUES (1)')
      floor, committed = versions(db)
      assert(floor == committed - 2, "durable version #{floor} after two relaxed commits to #{committed}")
      barriers = count_barriers(storage_of(db))
      db.flush('main')
      durable(db)
      assert(barriers == [1], "the flush ran #{barriers} barriers")
      db.flush
      assert(db.wait_durable('main', committed), 'a durable commit was not reached')
      assert(barriers == [1], 'a flush or a wait with nothing pending ran a barrier')
      error('22023') { db.wait_durable('main', committed + 1) }
      error('22023') { db.wait_durable('main', committed, timeout_ms: -1) }
      %w[temp missing].each do |name|
        error('42704') { db.durable_version(name) }
        error('42704') { db.wait_durable(name, 0) }
        error('42704') { db.flush(name) }
      end

      # One barrier covers both commits, so the later one needs none.
      db.execute('INSERT INTO t VALUES (2)')
      first = db.data_version
      db.execute('INSERT INTO t VALUES (3)')
      assert(barriers == [1], 'a relaxed commit ran a barrier')
      assert(db.wait_durable('main', first, timeout_ms: 30_000), 'the wait timed out')
      assert(db.wait_durable('main', first + 1), 'the later commit was not reached')
      assert(barriers == [2], "two waits ran #{barriers[0] - 1} barriers")
      assert(db.durable_version == first + 1, 'the floor is not the newest commit')
    end
  end

  def local_commit_returns_durable(directory)
    relaxed(File.join(directory, 'local')) do |db|
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      barriers = count_barriers(storage_of(db))
      plain = db.session
      assert(plain.commit_durability == :visible, 'the default is not visible')
      session = db.session(commit_durability: :local)
      ran = lambda do |count, what|
        assert(barriers == [count], "#{what}: #{barriers[0]} barriers, expected #{count}")
      end
      session.execute('INSERT INTO t VALUES (1)')
      durable(db)
      ran.call(1, 'an autocommit statement')
      session.execute('BEGIN')
      session.execute('INSERT INTO t VALUES (2)')
      ran.call(1, 'a statement inside a block')
      session.execute('COMMIT')
      durable(db)
      ran.call(2, 'COMMIT')
      session.update { |tx| tx.execute('INSERT INTO t VALUES (3)') }
      durable(db)
      ran.call(3, 'a closure')
      session.query('INSERT INTO t VALUES (33) RETURNING id').rows
      ran.call(4, 'a statement that returns rows')
      session.execute_script('INSERT INTO t VALUES (34); INSERT INTO t VALUES (35)')
      ran.call(5, 'a script')
      # A commit that changes nothing has nothing to wait for, and neither has a rollback or a read.
      session.execute('BEGIN')
      session.execute('ROLLBACK')
      session.execute('DELETE FROM t WHERE id = 99')
      session.query('SELECT * FROM t').rows
      session.execute('CREATE TEMP TABLE local_only (id i32 PRIMARY KEY)')
      ran.call(5, 'an empty commit, a rollback, a read and a temp table')
      # The setting is one session's. Another session's commit stays pending.
      db.execute('INSERT INTO t VALUES (4)')
      floor, committed = versions(db)
      assert(floor < committed, 'a visible commit became durable')
      session.commit_durability = 'visible'
      session.execute('INSERT INTO t VALUES (5)')
      ran.call(5, 'a commit after the setting changed')
      error('22023') { session.commit_durability = :remote }
      error('22023') { db.session(commit_durability: nil) }
    end
  end

  # The wait of a commit is not lost to its hook, which may raise or commit from the same session.
  def local_commit_with_a_hook(directory)
    relaxed(File.join(directory, 'hook')) do |db|
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      session = db.session(commit_durability: :local)
      floors = []
      db.set_commit_hook do |event|
        floors << (db.durable_version < event.txid)
        session.execute('INSERT INTO t VALUES (2)') if floors.length == 1
        raise 'the hook failed' if floors.length == 3
      end
      session.execute('INSERT INTO t VALUES (1)')
      durable(db)
      begin
        session.execute('INSERT INTO t VALUES (3)')
        raise 'the error of the hook was lost'
      rescue RuntimeError => error
        assert(error.message == 'the hook failed', error.message)
      end
      assert(floors.first, 'the event did not come before the barrier')
      db.set_commit_hook(nil)
      durable(db)
    end
  end

  def local_changes_nothing_elsewhere(directory)
    JedNative.memory do |db|
      session = db.session(commit_durability: :local)
      session.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      session.execute('INSERT INTO t VALUES (1)')
      durable(db)
      assert(db.wait_durable('main', db.data_version), 'an in-memory commit was not reached')
      db.flush
    end
    JedNative.create(File.join(directory, 'synchronous')) do |db|
      session = db.session(commit_durability: :local)
      session.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      barriers = count_barriers(storage_of(db))
      session.execute('INSERT INTO t VALUES (1)')
      durable(db)
      assert(barriers == [1], "a commit under synchronous = on ran #{barriers} barriers")
      db.flush
      assert(barriers == [1], 'a flush under synchronous = on ran a barrier')
    end
  end

  # An opened image and a compacted one are not known durable until a barrier of this handle.
  def adopted_images(directory)
    path = File.join(directory, 'adopted')
    relaxed(path).close
    [->(db) { db.flush }, ->(db) { db.wait_durable('main', db.data_version) }].each do |reach|
      reopened(path) do |db|
        barriers = count_barriers(storage_of(db))
        assert(db.durable_version.zero?, 'an opened image has a floor')
        reach.call(db)
        durable(db)
        assert(barriers == [1], "an opened image took #{barriers} barriers")
      end
    end
    reopened(path) do |db|
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      db.flush
      floor = db.durable_version
      db.compact
      assert(db.durable_version == floor && db.data_version > floor, 'the compacted image is durable without a barrier')
      db.flush
      durable(db)
      db.execute('INSERT INTO t VALUES (2)')
      db.flush
      durable(db)
    end
    # The first commit's stabilizing barrier makes the opened generation durable, and not the commit.
    reopened(path) do |db|
      opened = db.data_version
      db.execute('INSERT INTO t VALUES (3)')
      assert(versions(db) == [opened, opened + 1], "versions #{versions(db)} after the first commit to an opened file")
    end
    reopened(path, read_only: true) do |db|
      db.flush
      assert(db.durable_version.zero?, 'a read-only handle has a floor')
      error('25006') { db.wait_durable('main', db.data_version) }
    end
  end

  def failed_flush(directory)
    db = relaxed(File.join(directory, 'fail'))
    db.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
    db.flush
    storage_of(db).define_singleton_method(:durable_sync) { |_file| raise IOError, 'injected barrier failure' }
    session = db.session(commit_durability: :local)
    caught = error('58030') { session.execute('INSERT INTO t VALUES (1)') }
    assert(caught.message == '58030: the commit was published, but it may not be durable: injected barrier failure', caught.message)
    # The storage is revoked until the database is reopened.
    error('58030') { db.durable_version }
    error('58030') { db.flush }
    error('58030') { session.execute('INSERT INTO t VALUES (2)') }
    error('58030') { db.close }
  end

  # Writers that queued behind a held gate all commit before one of them runs the barrier.
  def queued_commits_share_a_barrier(directory)
    writers = 4
    relaxed(File.join(directory, 'queue')) do |db|
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      db.flush
      db.instance_variable_set(:@waiter_delay, 120)
      barriers = count_barriers(storage_of(db), 0.003)
      holder = db.session
      holder.execute('BEGIN')
      holder.execute('INSERT INTO t VALUES (0)')
      threads = (1..writers).map do |id|
        Thread.new do
          session = db.session(commit_durability: :local)
          session.execute("INSERT INTO t VALUES (#{id})")
          session.close
        end
      end
      sleep 0.001 until db.instance_variable_get(:@writers_waiting) == writers
      holder.execute('COMMIT')
      threads.each(&:value)
      assert(barriers == [1], "#{barriers[0]} barriers for #{writers} queued commits")
      durable(db)
    end
  end

  def concurrent_commits_are_durable(directory)
    relaxed(File.join(directory, 'group')) do |db|
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      db.flush
      barriers = count_barriers(storage_of(db), 0.003)
      threads = 8.times.map do |thread|
        Thread.new do
          session = db.session(commit_durability: :local)
          10.times do |i|
            session.execute("INSERT INTO t VALUES (#{thread * 1000 + i})")
            assert(db.durable_version >= session.data_version - 8, 'a local commit returned before its barrier')
          end
          session.close
        end
      end
      threads.each(&:value)
      durable(db)
      assert(barriers[0] <= 80, "#{barriers[0]} barriers for 80 commits")
      assert(db.query('SELECT count(*) FROM t').rows == [[80]], 'a commit was lost')
    end
  end

  # A thread that commits again at once must not keep the waiters whose commits its barrier covered from
  # going on: they would never queue again, and every commit would take a barrier of its own.
  def busy_threads_keep_sharing(directory)
    threads, commits = 8, 30
    relaxed(File.join(directory, 'busy')) do |db|
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      db.flush
      db.instance_variable_set(:@waiter_delay, 0.05)
      barriers = count_barriers(storage_of(db), 0.003)
      threads.times.map do |thread|
        Thread.new do
          session = db.session(commit_durability: :local)
          commits.times { |i| session.execute("INSERT INTO t VALUES (#{thread * 1000 + i})") }
          session.close
        end
      end.each(&:value)
      durable(db)
      assert(barriers[0] < threads * commits / 2, "#{barriers[0]} barriers for #{threads * commits} commits")
    end
  end

  # A wait ends at its timeout while a commit or another barrier has the file.
  def wait_timeout(directory)
    relaxed(File.join(directory, 'held')) do |db|
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      committed = db.data_version
      storage = storage_of(db)
      held, release = Queue.new, Queue.new
      holder = Thread.new { storage.instance_variable_get(:@mutex).synchronize { held << true; release.pop } }
      held.pop
      assert(!db.wait_durable('main', committed, timeout_ms: 20), 'the wait did not end at its timeout')
      assert(db.durable_version < committed, 'a wait that timed out moved the floor')
      waiter = Thread.new { db.wait_durable('main', committed) }
      release << true
      holder.join
      assert(waiter.value, 'the wait without a timeout failed')
      durable(db)
    end
  end

  # A held gate delays a wait for no longer than the waiter delay.
  def wait_beside_an_open_writer(directory)
    relaxed(File.join(directory, 'open-writer')) do |db|
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      holder = db.write_session
      holder.execute('INSERT INTO t VALUES (1)')
      assert(db.wait_durable('main', db.data_version), 'an open transaction held the flush back')
      durable(db)
      holder.commit
    end
  end

  # Each file has a floor of its own, and a commit waits for the one it changed.
  def attachments(directory)
    %i[auto none].each do |locking|
      side = File.join(directory, "side-#{locking}")
      JedNative.create(side, locking: locking) { |db| db.execute('CREATE TABLE u (id i32 PRIMARY KEY)') }
      relaxed(File.join(directory, "main-#{locking}"), locking: locking) do |db|
        db.attach('a1', side, locking: locking)
        assert(db.durable_version('a1').zero?, 'an attached file has a floor')
        db.execute('INSERT INTO a1.u VALUES (1)')
        floor, committed = versions(db, 'a1')
        assert(floor < committed, 'a relaxed commit to an attachment became durable')
        session = db.session(commit_durability: :local)
        session.execute('INSERT INTO a1.u VALUES (2)')
        durable(db, 'a1')
        durable(db)
        db.execute('INSERT INTO a1.u VALUES (3)')
        assert(db.wait_durable('a1', db.data_version('a1')), 'the attachment was not reached')
        durable(db, 'a1')
      end
    end
  end

  # A page client cannot see the floor. Under synchronous = off its owner may batch its commit, so a
  # local session's write is refused where it takes the writer gate.
  def page_client(directory)
    path = File.join(directory, 'client')
    relaxed(path) do |owner|
      owner.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      code = <<~RUBY
        require #{File.expand_path('../lib/jed_native', __dir__).inspect}
        state = lambda do |&run|
          run.call
          'ok'
        rescue JedNative::Error => error
          error.sqlstate
        end
        %i[off on].each do |synchronous|
          JedNative.open(#{path.inspect}, synchronous: synchronous) do |db|
            local = db.session(commit_durability: :local)
            id = synchronous == :off ? 1 : 2
            puts [state.call { db.durable_version }, state.call { db.flush },
                  state.call { db.wait_durable('main', db.data_version) },
                  state.call { local.execute("INSERT INTO t VALUES (\#{id})") },
                  state.call { local.execute('BEGIN') }, state.call { local.execute('ROLLBACK') },
                  state.call { local.upgrade_collations },
                  state.call { local.execute('BEGIN READ ONLY'); local.execute('COMMIT') },
                  state.call { local.query('SELECT count(*) FROM t').rows },
                  state.call { db.execute("INSERT INTO t VALUES (\#{id + 10})") }].join(' ')
          end
        end
      RUBY
      output = IO.popen([RbConfig.ruby, '-e', code], err: %i[child out], &:read)
      expected = ["0A000 0A000 0A000 0A000 0A000 ok 0A000 ok ok ok\n", "0A000 0A000 0A000 ok ok ok ok ok ok ok\n"]
      assert(output == expected.join, "the page client answered:\n#{output}")
      assert(owner.query('SELECT id FROM t ORDER BY id').rows.flatten == [2, 11, 12], 'the owner misses a commit')
      owner.flush
      durable(owner)
    end
  end

  def run
    Dir.mktmpdir('jed-ruby-durable-commits') do |directory|
      Timeout.timeout(150) do
        %i[floor_trails_until_a_flush local_commit_returns_durable local_commit_with_a_hook local_changes_nothing_elsewhere
           adopted_images failed_flush queued_commits_share_a_barrier concurrent_commits_are_durable
           busy_threads_keep_sharing wait_timeout
           wait_beside_an_open_writer attachments page_client].each { |name| send(name, directory) }
      end
    end
    puts 'ruby-native durable commits: floor, waits, shared barriers, attachments and page clients passed'
  end
end

DurableCommitsTest.run
