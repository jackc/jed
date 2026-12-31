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

  # Keys enter a leaf that its writer owns in place: the tree must be the one that separate writers
  # give, and a root that was read must keep its records.
  def self.leaves_in_place
    ascending = [5, 1, *6..400, 3, 900, 450, *901..1300]
    [ascending, (1..1300).to_a.shuffle(random: Random.new(1)), (1..600).flat_map { |n| [n * 2, n * 2 - 1] }].each do |numbers|
      codec = JedNative::FileFormat.new
      keys = numbers.map { |n| [n].pack('N') }
      edits = keys.each_with_index.flat_map { |key, index| index % 11 == 10 ? [[:add, key], [:remove, keys[index / 2]]] : [[:add, key]] }.uniq
      apart = nil
      edits.each { |action, key| apart = JedNative::IndexWriter.new(codec, apart, 256).tap { |writer| writer.public_send(action, key) }.root }
      writer, held = JedNative::IndexWriter.new(codec, nil, 256), {}
      read = edits.each_with_index.filter_map do |(action, key), index|
        writer.public_send(action, key)
        action == :add ? held[key] = true : held.delete(key)
        [held.keys.sort, writer.root] if (index % 97).zero?
      end
      raise 'keys that entered in place gave another tree' unless tree_keys(writer.root) == tree_keys(apart)
      raise 'a root changed after it was read' unless read.all? { |present, root| leaf_keys(root) == present }
    end
  end

  # Counts how often an engine resolves the SET list of an UPDATE.
  module CountAssignments
    attr_accessor :resolved
    def resolve_assignments(...) = (self.resolved = resolved.to_i + 1) && super
  end

  # A prepared write keeps its expressions while its table only gets other rows, and still chooses its
  # access path from the table as it is.
  def self.kept_expressions
    JedNative.memory do |database|
      session = database.session
      session.engine.singleton_class.prepend(CountAssignments)
      session.execute('CREATE TABLE t (id i32 PRIMARY KEY, v i32, w i32)')
      session.execute('INSERT INTO t SELECT g::i32, g::i32, 0 FROM generate_series(1,2000) g')
      update = database.prepare('UPDATE t SET w = w + 1 WHERE v = $1 RETURNING w')
      cost = ->(v) { session.query_prepared(update, v).tap(&:to_a).cost }
      scan = cost.call(5)
      raise 'the write found another cost' unless cost.call(6) == scan
      raise "resolved the SET list #{session.engine.resolved} times" unless session.engine.resolved == 1
      session.execute('CREATE INDEX t_v ON t(v)')
      raise 'the write did not take the new index' unless cost.call(7) < scan / 10
      session.execute('ALTER TABLE t ALTER COLUMN w TYPE i64')
      session.query_prepared(update, 8).to_a
      raise 'the write kept expressions of another definition' unless session.engine.resolved > 1
      session.close
    end
  end

  def self.tree_keys(node) = [node[:keys], node[:children].map { |child| tree_keys(child) }]
  def self.leaf_keys(node) = node[:children].empty? ? node[:keys] : node[:children].flat_map { |child| leaf_keys(child) }

  # Counts the storage and index keys an engine computes for rows.
  module CountKeys
    attr_accessor :computed_keys
    def resident_storage_key(...) = (self.computed_keys = computed_keys.to_i + 1) && super
    def secondary_index_entry(...) = (self.computed_keys = computed_keys.to_i + 1) && super
    def gin_index_entries(...) = (self.computed_keys = computed_keys.to_i + 1) && super
  end

  # A statement on a memory table computes the keys of the rows it writes, not of every row.
  def self.one_row_keys
    JedNative.memory do |database|
      database.execute('CREATE TABLE p (id i32 PRIMARY KEY)')
      database.execute('INSERT INTO p SELECT g::i32 FROM generate_series(1,3000) g')
      database.execute('CREATE TABLE t (id i32 PRIMARY KEY, v i32 UNIQUE, tags i32[], p i32 REFERENCES p, r i32range, EXCLUDE USING gist (r WITH &&))')
      database.execute('INSERT INTO t SELECT g::i32, g::i32, ARRAY[(g%7)::i32], g::i32, i32range(g::i32*4, g::i32*4+2) FROM generate_series(1,2000) g')
      database.execute('CREATE INDEX t_tags ON t USING gin(tags)')
      session = database.session
      session.engine.singleton_class.prepend(CountKeys)
      ['UPDATE t SET v = v + 5000 WHERE id = 7', "INSERT INTO t VALUES (3000, 3000, '{1}', 9, '[1,3)')",
       'INSERT INTO t VALUES (3000, 1, NULL, NULL, NULL) ON CONFLICT (id) DO UPDATE SET tags = NULL',
       'UPDATE t SET id = 4000 WHERE id = 3000', 'DELETE FROM t WHERE id = 4000'].each do |sql|
        session.engine.computed_keys = 0
        raise "#{sql} wrote no row" unless session.execute(sql).rows_affected == 1
        raise "#{sql} computed #{session.engine.computed_keys} keys" if session.engine.computed_keys > 40
      end
      { "INSERT INTO t VALUES (7, 1, NULL, NULL, NULL)" => '23505', "INSERT INTO t VALUES (3000, 5007, NULL, NULL, NULL)" => '23505',
        "INSERT INTO t VALUES (3000, NULL, NULL, 3001, NULL)" => '23503', "INSERT INTO t VALUES (3000, NULL, NULL, NULL, '[5,6)')" => '23P01',
        'DELETE FROM p WHERE id = 7' => '23503' }.each do |sql, code|
        session.execute(sql)
        raise "#{sql} succeeded"
      rescue JedNative::Error => error
        raise unless error.sqlstate == code
      end
      session.close
    end
  end

  # Counts the tables an engine describes for a commit.
  module CountExports
    attr_accessor :exported
    def export_table_state(table, definition) = (self.exported = exported.to_a << table[:name]) && super
  end

  # A commit describes the tables it changed, and one whose definition refers to a changed table.
  def self.changed_table_exports(directory)
    [JedNative::Database.new, JedNative.create(File.join(directory, 'exports'), locking: :none)].each do |database|
      5.times { |i| database.execute("CREATE TABLE t#{i} (id i32 PRIMARY KEY, v text)") }
      database.execute('CREATE TABLE c (id i32 PRIMARY KEY, p i32 REFERENCES t1)')
      database.execute('CREATE INDEX t2_v ON t2 (v)')
      session = database.session
      session.engine.singleton_class.prepend(CountExports)
      { "INSERT INTO t2 VALUES (1, 'x')" => %w[t2], "UPDATE t2 SET v = 'y'" => %w[t2], 'INSERT INTO t1 (id) VALUES (1)' => %w[t1],
        'INSERT INTO c VALUES (1, 1)' => %w[c], 'ALTER TABLE t1 RENAME TO parent' => %w[c parent] }.each do |sql, names|
        session.engine.exported = []
        session.execute(sql)
        raise "#{sql} described #{session.engine.exported.uniq.sort}" unless session.engine.exported.uniq.sort == names
      end
      session.close
      raise 'a kept export lost a change' unless database.execute('SELECT p FROM c').rows == [[1]] && database.integrity_check.findings.empty?
    ensure
      database.close
    end
  end

  # Notes the tables whose trees a commit reads.
  module NoteReadTables
    def self.names = @names ||= []
    def initialize(...)
      super
      NoteReadTables.names.replace(@unsettled.map { |table| table[:name] })
    end
  end

  # A commit reads only the trees of the tables that were written since the last one, or that a failed statement wrote.
  def self.trees_a_commit_reads(directory)
    JedNative::CommitPlan.prepend(NoteReadTables)
    [JedNative::Database.new, JedNative.create(File.join(directory, 'settled'), locking: :none)].each do |database|
      6.times { |i| database.execute("CREATE TABLE t#{i} (id i32 PRIMARY KEY, v text)") }
      first, second = database.session, database.session
      write = lambda do |session, name, id|
        session.execute("INSERT INTO #{name} VALUES (#{id}, $1)", Random.new(id).bytes(9000).unpack1('H*'))
        NoteReadTables.names.sort
      end
      6.times { |i| write.call(first, "t#{i}", 1) }
      write.call(first, 't1', 2)
      # A file's table gets its committed trees after the commit that wrote it.
      read = write.call(second, 't2', 2)
      raise "a commit of t2 read #{read}" unless read.include?('t2') && (read - %w[t1 t2]).empty?
      database.set_max_storage_bytes(database.storage_bytes)
      begin
        write.call(first, 't3', 3)
        raise 'the storage limit did not hold'
      rescue JedNative::Error => error
        raise unless error.sqlstate == '54P06'
      end
      database.set_max_storage_bytes(0)
      read = write.call(second, 't4', 2)
      raise "a commit of t4 read #{read}" unless read.include?('t4') && (read - %w[t2 t3 t4]).empty?
      report = database.integrity_check(max_findings: 0)
      raise report.findings.inspect unless report.ok?
      [first, second].each(&:close)
    ensure
      database.close
    end
  end

  # What a commit leaves in the page cache for the next write is what the page says.
  def self.written_leaves(directory)
    path = File.join(directory, 'written')
    JedNative.create(path, locking: :exclusive) do |database|
      database.execute('CREATE TABLE t (id i64 PRIMARY KEY, a i64, b text, c boolean, d numeric(9,2), e i32[], f bytea, g i16)')
    end
    JedNative.open(path, locking: :exclusive) do |database|
      session = database.session
      row = lambda do |id|
        ["(#{id})", id % 5 == 0 ? 'NULL' : (id.even? ? '9223372036854775807' : '(-9223372036854775808)'), "'é#{id % 3}'", (id % 3).zero?.to_s, "#{id}.25", "'{#{id},2}'", 'NULL', '-3'].join(', ')
      end
      session.execute("INSERT INTO t VALUES #{(100..600).map { |id| "(#{row.call(id)})" }.join(', ')}")
      40.times { |id| session.execute("INSERT INTO t VALUES (#{row.call(id - 9)})") }
      session.execute('UPDATE t SET a = a, g = 4 WHERE id = 7')
      session.execute('DELETE FROM t WHERE id = 8')
      leaf = session.engine.instance_variable_get(:@tables)['t'][:rows].tree
      leaf = leaf[:children].first until leaf[:children].empty?
      written, data = leaf[:recs], leaf.data
      raise 'the commit left no records' unless data[:records]
      read = JedNative::ColumnarRecords.read(leaf, leaf.pool.codec, leaf.record_table, leaf.pool.codec.then { |codec|
        page = leaf.pool.page(leaf.page)
        keys, regions = codec.parse_pax_leaf(page[:payload], page[:item_count], leaf.columns)
        { keys: keys, regions: regions }
      })
      raise 'the kept records differ from the page' unless written.columns == read.columns && written.weight == read.weight && written.map(&:key) == read.map(&:key)
    end
  end

  # A temporary table's pages are of the database's page size (temp-tables.md §6).
  def self.temporary_pages(directory)
    database = JedNative.create(File.join(directory, 'temporary.jed'), page_size: 256)
    session = database.session
    costs = ['TABLE stored', 'TEMP TABLE passing'].map do |kind|
      session.execute("CREATE #{kind} (id i32 PRIMARY KEY, body text)")
      name = kind.split.last
      session.execute("INSERT INTO #{name} SELECT g, 'body ' || g::text FROM generate_series(1, 100) g")
      session.execute("SELECT count(*) FROM #{name}").cost
    end
    raise "equal scans of a stored and a temporary table cost #{costs.join(' and ')}" unless costs.uniq.length == 1
  ensure
    database&.close
  end

  # A constraint that ALTER TABLE adds is named after those the table has (constraints.md §4.3).
  def self.added_constraint_names
    JedNative.memory do |database|
      database.execute('CREATE TABLE t (id i32 PRIMARY KEY, CHECK (id > 0))')
      2.times { |i| database.execute("ALTER TABLE t ADD CHECK (id < #{i + 9})") }
      begin
        database.execute('INSERT INTO t VALUES (9)')
        raise 'an added check does not hold'
      rescue JedNative::Error => error
        raise "the second added check is #{error.constraint_name}" unless error.constraint_name == 't_id_check1'
      end
      %w[t_id_check t_id_check1 t_id_check2].each { |name| database.execute("ALTER TABLE t DROP CONSTRAINT #{name}") }
    end
  end

  # An ALTER TABLE that stores no row again reads no row and keeps every tree (alter.md §2).
  def self.catalog_only_alters(directory)
    alters = ['ALTER TABLE t RENAME COLUMN v TO w', 'ALTER TABLE t ALTER COLUMN w SET DEFAULT 3', 'ALTER TABLE t RENAME CONSTRAINT t_v_key TO unique_w',
              'ALTER TABLE t DROP CONSTRAINT IF EXISTS missing', 'ALTER TABLE t ADD COLUMN IF NOT EXISTS w i32', 'ALTER TABLE t RENAME TO u']
    fill = lambda do |database|
      database.execute('CREATE TABLE t (id i32 PRIMARY KEY, v i32 UNIQUE, tags i32[], r i32range, CHECK (v > 0))')
      database.execute('INSERT INTO t SELECT g::i32, g::i32, ARRAY[(g%7)::i32], i32range(g::i32, g::i32+2) FROM generate_series(1,2000) g')
      database.execute('CREATE INDEX t_tags ON t USING gin(tags)')
      database.execute('CREATE INDEX t_r ON t USING gist(r)')
    end
    path = File.join(directory, 'alters')
    database = JedNative.create(path, page_size: 512, locking: :exclusive)
    fill.call(database)
    database.close
    database = JedNative.open(path, cache_bytes: 512, locking: :exclusive)
    session = database.session
    pages = Thread.current[:jed_table_write_pages] = Set.new
    alters.each { |sql| session.execute(sql) }
    Thread.current[:jed_table_write_pages] = nil
    raise "catalog-only ALTERs read #{pages.length} pages" if pages.length > 40
    raise 'the renamed table lost its indexes' unless rows(session, "SELECT id FROM u WHERE w = 9") == [[9]] && rows(session, "SELECT count(*) FROM u WHERE tags @> '{3}'") == [[286]]
    report = database.integrity_check(max_findings: 0)
    raise report.findings.inspect unless report.ok?
    session.close
    JedNative.memory do |memory|
      fill.call(memory)
      session = memory.session
      session.engine.singleton_class.prepend(CountKeys)
      session.engine.computed_keys = 0
      alters.each { |sql| session.execute(sql) }
      raise "catalog-only ALTERs computed #{session.engine.computed_keys} keys" unless session.engine.computed_keys.zero?
      session.execute('UPDATE u SET w = 5000 WHERE w = 9')
      raise 'the renamed index missed an edit' unless rows(session, 'SELECT id FROM u WHERE w = 5000') == [[9]]
      session.close
    end
  ensure
    Thread.current[:jed_table_write_pages] = nil
    database&.close
  end

  # A mutation commits even when it leaves every value as it was; a statement that writes nothing
  # does not (transactions.md §2.1).
  def self.unchanged_values(directory)
    database = JedNative.create(File.join(directory, 'unchanged'), locking: :exclusive)
    database.execute('CREATE TABLE t (id i32 PRIMARY KEY, v i32)')
    database.execute('INSERT INTO t VALUES (1, 1)')
    database.execute('CREATE SEQUENCE s')
    session = database.session
    session.execute("SELECT setval('s', 5)")
    { "SELECT setval('s', 5)" => 1, 'ANALYZE t' => 1, 'ALTER TABLE t ADD COLUMN IF NOT EXISTS v i32' => 1, 'ALTER TABLE t ALTER v DROP NOT NULL' => 1,
      'BEGIN; CREATE TABLE x (id i32); DROP TABLE x; COMMIT' => 1, 'BEGIN; CREATE TABLE x (id i32); ROLLBACK' => 0,
      'BEGIN; SAVEPOINT a; CREATE TABLE x (id i32); ROLLBACK TO a; COMMIT' => 0, 'DELETE FROM t WHERE id = 9' => 0, 'DROP TABLE IF EXISTS x' => 0,
      'DROP VIEW IF EXISTS x' => 0, 'DROP CAST IF EXISTS (jsonb AS i64)' => 0, 'CREATE TABLE IF NOT EXISTS t (id i32)' => 0, 'CREATE TEMP TABLE x (id i32)' => 0, 'DROP TABLE x' => 0 }.each do |sql, commits|
      before = database.data_version('main')
      sql.split('; ').each { |part| session.execute(part) }
      made = database.data_version('main') - before
      raise "#{sql} made #{made} commits, expected #{commits}" unless made == commits
    end
    session.close
  ensure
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

  # REINDEX builds index trees over the table tree there is (indexes.md §10.1), and its scan pays for
  # the stored values that the keys read (§10.4).
  def self.reindex(directory)
    path = File.join(directory, 'reindex')
    database = JedNative.create(path, page_size: 256, locking: :exclusive)
    database.execute('CREATE TABLE t (id i32 PRIMARY KEY, a i64, b text)')
    database.execute("INSERT INTO t SELECT g, g, (SELECT string_agg(md5((g*100+x)::text), '') FROM generate_series(1,8) x) FROM generate_series(1,60) g")
    leaves = -> { File.binread(path).b.scan(/[0-9a-f]{100,}/n).length }
    chains = leaves.call
    database.execute('REINDEX TABLE t')
    database.execute('UPDATE t SET a = 0 WHERE id = 3')
    database.execute('REINDEX TABLE t')
    costs = { 't_a' => '(a)', 't_b' => '(length(b))' }.map do |name, keys|
      cost = database.execute("CREATE INDEX #{name} ON t #{keys}").cost
      again = database.execute("REINDEX INDEX #{name}").cost
      raise "REINDEX #{name} costs #{again}, its build #{cost}" unless cost == again
      cost
    end
    raise "building an index over chains costs #{costs.inspect}" unless costs[1] >= costs[0] + 60
    database.execute('ANALYZE t')
    database.execute('ALTER TABLE t DROP COLUMN IF EXISTS missing')
    raise 'an ALTER that drops nothing cleared the statistics' if rows(database, "SELECT count(*) FROM jed_statistics WHERE table_name = 't'") == [[0]]
    raise 'REINDEX wrote the chains of the table again' unless leaves.call == chains
    report = database.integrity_check
    raise report.findings.inspect unless report.ok?
  ensure
    database&.close
  end

  def self.run
    one_row_keys
    leaves_in_place
    kept_expressions
    added_constraint_names
    Dir.mktmpdir('jed-ruby-table-writes') do |directory|
      one_row_pages(directory)
      emptied_indexes(directory)
      catalog_only_alters(directory)
      unchanged_values(directory)
      reindex(directory)
      changed_table_exports(directory)
      trees_a_commit_reads(directory)
      written_leaves(directory)
      temporary_pages(directory)
    end
    puts 'ruby-native table writes: one-row edits read only their paths and compute only their keys, emptied indexes stay empty after reopen, ' \
         'catalog-only ALTERs and REINDEX keep every table tree, mutations commit whatever values they leave, a commit describes the tables it changed and reads no other, ' \
         'keys enter owned leaves in place, prepared writes keep their expressions, ' \
         'and added constraints get free names'
  end
end

RubyTableWritesTest.run
