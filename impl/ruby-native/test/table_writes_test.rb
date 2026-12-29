# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# Statement-time tree edits over a file database (table_writes.rb).
module RubyTableWritesTest
  # Every page the database's pool hands out while the thread records them.
  module RecordPages
    def page(index)
      Thread.current[:jed_table_write_pages]&.add(index)
      super
    end
  end
  JedNative::LeafPool.prepend(RecordPages)

  def self.rows(session, sql) = session.execute(sql).rows

  # A one-row UPDATE reads its paths in the table and its indexes, not the trees.
  def self.one_row_pages(directory)
    path = File.join(directory, 'pages')
    database = JedNative.create(path, page_size: 512, locking: :exclusive)
    database.execute('CREATE TABLE t (id i32 PRIMARY KEY, v i32, tags i32[])')
    database.execute('INSERT INTO t SELECT g::i32, (g%17)::i32, ARRAY[(g%7)::i32] FROM generate_series(1,2000) g')
    database.execute('CREATE INDEX t_v ON t(v)')
    database.execute('CREATE INDEX t_tags ON t USING gin(tags)')
    database.close
    database = JedNative.open(path, cache_bytes: 512, locking: :exclusive)
    session = database.session
    session.execute('BEGIN')
    rows(session, 'SELECT id FROM t WHERE id = 1')
    pages = Thread.current[:jed_table_write_pages] = Set.new
    session.execute('UPDATE t SET v = v + 1, tags = ARRAY[9] WHERE id = 1000')
    Thread.current[:jed_table_write_pages] = nil
    raise "a one-row UPDATE read #{pages.length} pages" if pages.length > 24
    raise 'pending B-tree key missing' unless rows(session, 'SELECT id FROM t WHERE v = 15 AND id = 1000') == [[1000]]
    raise 'pending GIN key missing' unless rows(session, "SELECT id FROM t WHERE tags @> '{9}'::i32[]") == [[1000]]
    session.execute('ROLLBACK')
    raise 'rollback changed indexed row' unless rows(session, 'SELECT v FROM t WHERE id = 1000') == [[14]]
    session.close
  ensure
    Thread.current[:jed_table_write_pages] = nil
    database&.close
  end

  # An index that loses its last entry has no tree, which differs from an index a statement left alone.
  def self.emptied_indexes(directory)
    path = File.join(directory, 'emptied')
    database = JedNative.create(path, page_size: 512, locking: :exclusive)
    database.execute('CREATE TABLE t (id i32 PRIMARY KEY, k i32, tags i32[], r i32range)')
    database.execute('CREATE INDEX t_k ON t(k) WHERE k IS NOT NULL')
    database.execute('CREATE INDEX t_tags ON t USING gin(tags)')
    database.execute('CREATE INDEX t_r ON t USING gist(r)')
    fill = 'INSERT INTO t SELECT g::i32, (g%5)::i32, ARRAY[g::i32, 5], i32range(g::i32, g::i32+2) FROM generate_series(1,200) g'
    counts = lambda do |expected|
      [database, nil].each do |reader|
        unless reader
          database.close
          database = reader = JedNative.open(path, locking: :exclusive)
          report = database.integrity_check(max_findings: 0)
          raise report.findings.inspect unless report.ok?
        end
        got = ['k >= 0', "tags @> '{5}'", "r && '[1,1000)'"].map { |where| rows(reader, "SELECT count(*) FROM t WHERE #{where}")[0][0] }
        raise "indexes hold #{got.inspect}, expected #{expected}" unless got == [expected] * 3
      end
    end
    database.execute(fill)
    counts.call(200)
    database.execute('UPDATE t SET k = NULL, tags = NULL, r = NULL')
    counts.call(0)
    database.execute('DELETE FROM t')
    counts.call(0)
    database.execute(fill)
    counts.call(200)
    database.execute('DELETE FROM t')
    counts.call(0)
  ensure
    database&.close
  end

  def self.run
    Dir.mktmpdir('jed-ruby-table-writes') do |directory|
      one_row_pages(directory)
      emptied_indexes(directory)
    end
    puts 'ruby-native table writes: one-row edits read only their paths, and emptied indexes stay empty after reopen'
  end
end

RubyTableWritesTest.run
