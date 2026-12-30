# frozen_string_literal: true

# Reclamation in a store that is never reopened (an in-memory database or attachment, a session's temp
# domain): each commit lists the pages it orphans, and later commits reuse them
# (incremental-reclaim.md §10). Mirrors the Go core's reclaim_compaction_test.go.
require 'tmpdir'
require_relative '../lib/jed_native'

module MemoryReclaimTest
  module_function

  def assert(condition, message)
    raise message unless condition
  end

  def domain(engine, name = 'main') = engine.instance_variable_get(:@memory_domains).fetch(name)

  # Every body page below the high-water is live or listed, and none is both. An image read from the
  # bytes of a file keeps the leaks it began with.
  def check(store, leaked = 0)
    live, free = store.live_pages.to_set, store.free_pages
    assert(store.live == live.length, "live count #{store.live}, but #{live.length} pages are reachable")
    assert(live.none? { |page| free.include?(page) }, 'a listed page is live')
    assert(store.leaked == leaked, "#{store.leaked} dead pages unlisted, expected #{leaked}")
    assert(store.page_count == 2 + live.length + free.length + leaked, 'the pages do not add up')
  end

  def fill(session, table)
    session.execute("CREATE #{table} (id i32 PRIMARY KEY, pad text)")
    (1..30).each { |i| session.execute("INSERT INTO t VALUES (#{i}, 'r#{i}-#{'x' * 40}')") }
  end

  def churn(session, round) = session.execute("UPDATE t SET pad = 'a#{round}-#{'y' * 40}' WHERE id = 15")

  # The high-water of a steady churn is the live pages and one commit's.
  def steady_churn(session, store_of)
    store = written = settled = nil
    300.times do |round|
      churn(session, round)
      store = store_of.call
      check(store)
      assert(store.generations.length == 1, "#{store.generations.length} generations with no reader")
      written ||= store.generations.first.last.length
      settled ||= store.page_count
      assert(store.page_count == settled, "round #{round} moved the high-water from #{settled} to #{store.page_count}")
    end
    assert(store.page_count <= 2 + store.live + written, "high-water #{store.page_count} with #{store.live} live pages")
    assert(session.query('SELECT count(*) FROM t').rows == [[30]], 'churn lost rows')
    assert(session.query('SELECT pad FROM t WHERE id = 15').rows == [["a299-#{'y' * 40}"]], 'churn lost its update')
  end

  def check_churn
    JedNative.memory(page_size: 256) do |db|
      session = db.session
      fill(session, 'TABLE t')
      steady_churn(session, -> { domain(db.engine) })
    end
    JedNative.memory(page_size: 256) do |db|
      session = db.session
      fill(session, 'TEMP TABLE t')
      steady_churn(session, -> { domain(session.engine, 'temp') })
    end
  end

  # A reader holds back the generations after its version, and no others.
  def check_pinned_reader
    JedNative.memory(page_size: 256) do |db|
      session = db.session
      fill(session, 'TABLE t')
      session.execute('DELETE FROM t WHERE id > 20')
      store = domain(db.engine)
      assert(store.generations.first.last.length >= 4, 'the delete listed too few pages')
      reader = db.read_session
      settled = store.page_count
      churn(session, 0)
      assert(store.page_count == settled, 'the pages of the delete were not reused under a reader of its version')
      assert(store.generations.length == 1, 'the generation the reader does not need was not merged')
      (1...100).each do |round|
        churn(session, round)
        check(store)
      end
      assert(store.generations.length == 100, "#{store.generations.length} generations after 100 commits under the reader")
      held = store.page_count
      assert(held >= settled + 100, 'commits reused pages that the reader may read')
      assert(reader.query('SELECT count(*) FROM t').rows == [[20]], 'the reader lost its snapshot')
      reader.close
      (100...200).each do |round|
        churn(session, round)
        assert(store.generations.length == 1, 'the generations were not merged once the reader closed')
      end
      assert(store.page_count == held, 'the high-water moved after the reader closed')
      check(store)
    end
  end

  # A temp domain reuses its orphans only while its session has no open cursor.
  def check_temp_cursor
    JedNative.memory(page_size: 256) do |db|
      session = db.session
      fill(session, 'TEMP TABLE t')
      churn(session, 0)
      store = domain(session.engine, 'temp')
      cursor = session.query('SELECT id FROM t')
      3.times { |round| churn(session, round + 1) }
      assert(store.generations.length == 4, "#{store.generations.length} generations under a cursor")
      cursor.close
      churn(session, 4)
      assert(store.generations.length == 1, 'the generations were not merged once the cursor closed')
      check(store)
    end
  end

  # An image read from the bytes of a file: its first commit also lists the free-list chain and the
  # manifest pages, which an in-memory store never writes.
  def check_file_bytes
    Dir.mktmpdir('jed-ruby-memory-reclaim-') do |directory|
      path = File.join(directory, 'source.jed')
      JedNative.create(path, page_size: 256) do |file|
        file.execute('CREATE TABLE t (id i32 PRIMARY KEY, pad text)')
        file.execute("INSERT INTO t SELECT g, 'pad-pad-pad-pad-pad-pad-pad-pad' || g::text FROM generate_series(1, 400) g")
        file.execute('DELETE FROM t WHERE id > 100')
      end
      JedNative.deserialize(File.binread(path)) do |db|
        store = domain(db.engine)
        loaded, chain, leaked = store.page_count, store.instance_variable_get(:@image_pages).length, store.leaked
        assert(!store.free_pages.empty? && chain.positive?, 'the image has no free list')
        50.times do |round|
          db.execute("UPDATE t SET pad = 'r#{round}' WHERE id = 50")
          check(store, leaked)
          assert(store.instance_variable_get(:@image_pages).empty?, 'the chain pages were not listed')
        end
        assert(store.page_count == loaded, 'the churn did not stay in the free pages of the image')
        assert(db.query('SELECT count(*) FROM t').rows == [[100]], 'the loaded store lost rows')

        # Dead pages that no list names come back once there are enough of them.
        dropped = store.instance_variable_get(:@base).shift(40)
        store.instance_variable_get(:@listed).subtract(dropped)
        reader = db.read_session
        db.execute("UPDATE t SET pad = 'held' WHERE id = 50")
        assert(store.leaked == leaked + 40, 'a rebuild ran under a reader')
        reader.close
        db.execute("UPDATE t SET pad = 'rebuilt' WHERE id = 50")
        check(store)
        db.execute("UPDATE t SET pad = 'after' WHERE id = 50")
        check(store)
      end
    end
  end

  # Only a corrupt image orphans a page that its free list names. The commit fails before it changes the
  # store, and the next one succeeds.
  def check_corrupt_list
    JedNative.memory(page_size: 256) do |db|
      session = db.session
      fill(session, 'TABLE t')
      20.times { |round| churn(session, round) }
      store = domain(db.engine)
      before = [store.page_count, store.live, store.free_pages]
      # Every commit rewrites, and so orphans, the root of the catalog.
      store.instance_variable_get(:@listed) << store.root
      begin
        churn(session, 100)
        raise 'a commit put a live page on the free list twice'
      rescue JedNative::Error => error
        assert(error.sqlstate == 'XX001' && error.message.include?('a referenced page is on the free list'), error.message)
      end
      store.instance_variable_get(:@listed).delete(store.root)
      assert([store.page_count, store.live, store.free_pages] == before, 'the failed commit changed the page counts')
      churn(session, 101)
      check(store)
    end
  end

  def run
    check_churn
    check_pinned_reader
    check_temp_cursor
    check_file_bytes
    check_corrupt_list
    puts 'ruby-native memory reclamation: churn, readers, cursors, loaded images and corrupt lists passed'
  end
end

MemoryReclaimTest.run
