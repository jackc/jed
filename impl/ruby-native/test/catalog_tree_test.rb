# frozen_string_literal: true

# Explicit-only format v56 checks (spec/fileformat/format.md *Catalog*, spec/design/catalog-tree.md):
# the catalog tree's commit rules on a live file, beyond the shared goldens.
require 'tmpdir'
require_relative '../lib/jed_native'
require_relative '../lib/jed_native/storage'

module RubyCatalogTreeTest
  module_function

  def assert(value, message) = (raise message unless value)

  def error(code)
    yield
  rescue JedNative::Error => exception
    assert(exception.sqlstate == code, "expected #{code}, got #{exception.sqlstate}: #{exception.message}")
  else
    raise "expected #{code}"
  end

  def storage(db) = db.engine.instance_variable_get(:@storage)

  # Pages of the catalog tree of the file at path (its nodes, read from the newest generation).
  def catalog_nodes(path, page_size)
    image = File.binread(path)
    codec = JedNative::FileFormat.new
    meta = codec.select_meta(image, page_size)
    pages = []
    walk = lambda do |page|
      pages << page
      raw = codec.read_page(image, page_size, page)
      next unless raw[:type] == JedNative::FileFormat::PAGE_INTERIOR

      (raw[:item_count] + 1).times { |slot| walk.call(raw[:payload].byteslice(slot * 4, 4).unpack1('N')) }
    end
    walk.call(meta[:root_page])
    [meta, pages]
  end

  # A commit that changes no catalog entry writes no catalog page: an UPDATE whose leaf sits under a
  # retained root interior keeps the table's state entry, so the meta keeps its root_page.
  def unchanged_catalog_is_not_written
    Dir.mktmpdir('ruby-catalog-keep') do |dir|
      path = File.join(dir, 'keep.jed')
      database = JedNative.create(path, page_size: 256)
      db = database.session
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY, v text)')
      db.transaction { 200.times { |id| db.execute('INSERT INTO t VALUES ($1, $2)', id, "row-#{id}") } }
      root = storage(db).meta[:root_page]
      db.execute("UPDATE t SET v = 'x' WHERE id = 100")
      assert(storage(db).meta[:root_page] == root, 'an UPDATE under a retained root rewrote the catalog')
      assert(storage(db).meta[:remap].any?, 'the UPDATE did not defer the table root')
      db.close
      database.close
      reopened = JedNative.open(path)
      assert(reopened.session.query('SELECT v FROM t WHERE id = 100').rows == [['x']], 'reopen lost the update')
      assert(reopened.integrity_check.findings.empty?, 'unchanged-catalog history failed integrity')
      reopened.close
    end
  end

  # A catalog of several leaves under an interior root: a row count change puts one state entry,
  # which writes one catalog leaf and retains the catalog's root interior through the remap list.
  def catalog_interiors_defer
    Dir.mktmpdir('ruby-catalog-defer') do |dir|
      path = File.join(dir, 'defer.jed')
      database = JedNative.create(path, page_size: 256)
      db = database.session
      db.transaction do
        40.times { |i| db.execute(format('CREATE TABLE t%02d (id i32 PRIMARY KEY, c%02d i64)', i, i)) }
      end
      _, nodes = catalog_nodes(path, 256)
      assert(nodes.length > 2, 'the catalog did not grow an interior')
      # While a catalog node is the file's top page and a lower page is free, a commit moves it down
      # (format.md *Deferral* step 5), so not every commit can retain the root; some must.
      retained = 40.times.count do |i|
        root = storage(db).meta[:root_page]
        db.execute(format('INSERT INTO t%02d VALUES (1, 2)', i))
        after = storage(db).meta
        after[:root_page] == root && after[:remap].keys.any? { |parent, _| parent == root }
      end
      assert(retained.positive?, 'no state entry put retained the catalog root interior')
      db.close
      database.close
      reopened = JedNative.open(path)
      assert(reopened.session.query('SELECT c39 FROM t39').rows == [[2]], 'reopen lost the row')
      assert(reopened.integrity_check.findings.empty?, 'deferred catalog failed integrity')
      reopened.close
    end
  end

  # A commit that folds the remap list writes interiors of trees the statement did not edit, and the
  # commits after it start from those new pages (format.md *Deferral*).
  def fold_moves_untouched_trees
    Dir.mktmpdir('ruby-catalog-fold') do |dir|
      path = File.join(dir, 'fold.jed')
      database = JedNative.create(path, page_size: 256)
      db = database.session
      %w[t u].each do |name|
        db.execute("CREATE TABLE #{name} (id i64 PRIMARY KEY, a i64, c i64)")
        db.execute("INSERT INTO #{name} SELECT g, g, g FROM generate_series(1, 2000) g")
        db.execute("CREATE INDEX #{name}_c ON #{name} (c)")
      end
      db.execute('UPDATE u SET c = -1, a = -1 WHERE id = 7')
      assert(storage(db).meta[:remap].any?, 'the index root was not deferred')
      folds = 0
      6.times do |i|
        deferred = storage(db).meta[:remap].any?
        db.execute("UPDATE t SET a = a + 1 WHERE id % #{i.even? ? 11 : 700} = 0")
        folds += 1 if deferred && storage(db).meta[:remap].empty?
        db.execute("UPDATE u SET a = a + 1 WHERE id = #{i * 300 + 5}")
        assert(database.integrity_check.findings.empty?, "commit #{i} left a damaged file")
      end
      assert(folds.positive?, 'the remap list never folded')
      db.close
      database.close
      reopened = JedNative.open(path)
      assert(reopened.session.query('SELECT id FROM u WHERE c = -1').rows == [[7]], 'reopen lost an index entry')
      reopened.close
    end
  end

  # Under synchronous = off a commit with no tree page to write puts the database entry, so the
  # relaxed batch writes a page (format.md *Catalog*, *Commit* step 2).
  def relaxed_commit_writes_a_page
    Dir.mktmpdir('ruby-catalog-relaxed') do |dir|
      path = File.join(dir, 'relaxed.jed')
      store = JedNative::Storage.new(path: path, create: true, page_size: 256, synchronous: :off)
      codec = JedNative::FileFormat.new
      snapshot = { tables: [{ name: 't', columns: [codec.col('id', 'i32', pk: true)], rows: [[1]] }] }
      store.commit(snapshot)
      before = store.meta.dup
      store.commit(snapshot)
      assert(store.meta[:txid] == before[:txid] + 1, 'the no-change commit did not commit')
      assert(store.meta[:root_page] != before[:root_page], 'the relaxed no-change commit wrote no catalog page')
      pending = store.instance_variable_get(:@durability_pending)
      assert(pending.key?(store.meta[:root_page]), 'the database entry put is not in the relaxed batch')
      store.close
      reopened = JedNative::Storage.new(path: path)
      assert(reopened.load[:tables].first[:rows].to_a == [[1]], 'reopen lost the row')
      reopened.close
    end
  end

  # page_flags is reserved on every page type from v56: a set bit on a leaf is corruption.
  def reserved_page_flags
    codec = JedNative::FileFormat.new
    image = codec.build_image([], [], [{ name: 't', columns: [codec.col('id', 'i32', pk: true)], rows: [[1]] }], 256)
    root = codec.select_meta(image, 256)[:root_page]
    raw = codec.read_page(image, 256, root)
    assert(raw[:type] == JedNative::FileFormat::PAGE_LEAF, 'one-table catalog should be one leaf')
    image = image.dup
    image.setbyte(root * 256 + 1, 1)
    image[root * 256 + 12, 4] = [codec.page_crc(image.byteslice(root * 256, 256))].pack('N')
    rejected = begin
      JedNative::FileFormat.new.decode_image(image)
      false
    rescue StandardError
      true
    end
    assert(rejected, 'a set page_flags bit on a catalog leaf was accepted')
  end

  def run
    %i[unchanged_catalog_is_not_written catalog_interiors_defer fold_moves_untouched_trees relaxed_commit_writes_a_page reserved_page_flags].each do |name|
      public_send(name)
      puts "ruby-native catalog tree: #{name} passed"
    end
  end
end

RubyCatalogTreeTest.run
