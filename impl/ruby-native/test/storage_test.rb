# frozen_string_literal: true

# Explicit-only byte-format and host tests. No gems, foreign core, or native
# extension is loaded by these tests.
require 'tmpdir'
require 'fileutils'
require_relative '../lib/jed_native'
require_relative '../lib/jed_native/storage'

module RubyStorageTest
  FIXTURES = File.expand_path('../../../spec/fileformat/fixtures', __dir__)
  REJECTED = %w[cow_invalid_free_list.jed malformed_bool_bits.jed malformed_decimal_group.jed malformed_fk_type.jed
                malformed_generated_flags.jed malformed_interior_cycle.jed malformed_leaf_directory.jed malformed_missing_type.jed
                malformed_overflow_cycle.jed malformed_row_count.jed malformed_wrong_tree_leaf.jed malformed_decimal_scale.jed malformed_time_value.jed
                malformed_virtual_flags.jed malformed_wide_slot_region.jed malformed_binding_duplicate.jed
                malformed_binding_empty.jed malformed_binding_order.jed malformed_binding_origin.jed malformed_binding_signature.jed
                malformed_binding_symbol.jed malformed_gist_empty.jed malformed_gist_expression_type.jed malformed_gist_overfull.jed
                malformed_gist_shared_root.jed malformed_gist_expression_gin.jed malformed_gist_expression_kind.jed
                malformed_gist_expression_missing_class.jed malformed_gist_expression_unique.jed
                malformed_gist_expression_wrong_class.jed malformed_value_length.jed].freeze

  def self.assert(value, message = 'assertion failed')
    raise message unless value
  end

  def self.error(code)
    yield
  rescue JedNative::Error => exception
    assert(exception.sqlstate == code, "expected #{code}, got #{exception.sqlstate}: #{exception.message}")
  else
    raise "expected #{code}"
  end

  def self.snapshot(rows)
    codec = JedNative::FileFormat.new
    { tables: [{ name: 't', columns: [codec.col('id', 'i32', pk: true), codec.col('v', 'text')], rows: rows }] }
  end

  # An encrypted golden's codec: unlocked from its key block with the goldens' host key.
  def self.golden_codec(name, image)
    return JedNative::FileFormat.new unless name.start_with?('encrypted_')

    key = JedNative::Credential.key("\x4A".b * 32)
    JedNative::FileFormat.new(crypto: JedNative::PageCodec.unlock(image.byteslice(2048, 1024), image.byteslice(3072, 1024), key, nil))
  end

  def self.golden_decode
    accepted = 0
    failures = []
    Dir[File.join(FIXTURES, '*.jed')].sort.each do |path|
      name = File.basename(path)
      begin
        image = File.binread(path)
        golden_codec(name, image).decode_image(image)
      rescue RuntimeError, JedNative::Error => exception
        failures << "#{name}: #{exception.message}" unless REJECTED.include?(name)
        next
      end
      failures << "accepted corrupt #{name}" if REJECTED.include?(name)
      accepted += 1
    end
    raise failures.join("\n") unless failures.empty?
    assert(accepted == 144, "expected 144 readable fixtures, got #{accepted}")
  end

  def self.stored_jsonpath
    codec = JedNative::FileFormat.new
    inline = ->(s) { codec.decode_value('jsonpath', "\0".b + codec.write_uvarint(s.bytesize) + s.b, 0).first }
    payload = ->(s) { codec.value_from_payload('jsonpath', s.b) }
    [inline, payload].each do |decode|
      valid = 'lax $.key'
      assert(decode.call(valid) == valid)
      ["\xff".b, '$[', '(' * 257 + '$' + ')' * 257].each do |bad|
        error('XX001') { decode.call(bad) }
      end
    end
  end

  # From-scratch images, plus dedicated SQL edit and rekey tests for
  # multiway_split and encrypted_rekey_index_table with their own history.
  REBUILD = (Dir[File.join(FIXTURES, '*_table.jed')].map { |file| File.basename(file) } -
             %w[encrypted_rekey_index_table.jed] +
             %w[empty_db.jed one_table_empty.jed tall_tree.jed collation_skew_twin.jed encrypted_empty_db.jed encrypted_catalog.jed]).sort.freeze

  def self.golden_encode
    failures = []
    root = File.expand_path('../..', FIXTURES)
    environment = JedNative::Environment.new.load_unicode_data(File.binread(File.join(root, 'collation', 'fixtures', 'unicode.jucd')))
    environment = JedNative::HostExt.load('layouts', JedNative::HostExt.load('inet', environment))
    REBUILD.each do |name|
      path = File.join(FIXTURES, name)
      JedNative::HostRegistry.with_current(environment.host) { golden_encode_one(name, path, environment) }
    rescue StandardError, NotImplementedError => e
      failures << "#{name}: #{e.message}"
    end
    raise failures.join("\n") unless failures.empty?
  end

  def self.golden_encode_one(name, path, environment)
    expected = File.binread(path)
    state = golden_codec(name, expected).decode_image(expected)
    # An encrypted golden re-encodes under a fresh key block from the goldens' seeded stream.
    codec = if name.start_with?('encrypted_')
              key = JedNative::Credential.key("\x4A".b * 32)
              JedNative::FileFormat.new(crypto: JedNative::PageCodec.create(key, nil, JedNative::SeededRandom.new(0x4A454442)))
            else
              JedNative::FileFormat.new(collation_key: ->(name, value) { environment.collations.fetch(name).sort_key(value) })
            end
    database = nil
    # Use the normal catalog binder to supply evaluators. Preserve the
    # decoded descriptors and rebuild the entries from the table rows.
    state[:tables].each do |table|
      next if table[:rows].empty?
      table[:indexes].each do |index|
        next unless index[:predicate] || index[:cols].any?(Hash)
        database ||= JedNative.from_image(expected, environment: environment)
        source = database.engine.export_storage[:tables].find { |entry| entry[:name] == table[:name] }
        resolved = source[:indexes].find { |entry| entry[:name] == index[:name] }
        index[:where] = resolved[:where]
        index[:cols].each_with_index do |column, ordinal|
          next unless column.is_a?(Hash)
          # A GiST descriptor stores its result type. B-tree expressions
          # obtain that type only when resolved against the environment.
          column[:type] ||= resolved[:cols][ordinal][:type]
          column[:evaluate] = resolved[:cols][ordinal][:evaluate]
        end
      end
    end
    # The compact fixture's index existed before its rows and was inserted in table-key order.
    # Preserve that authored index shape while independently re-encoding every page.
    if name == 'compact_leaf_table.jed'
      state[:tables].each do |table|
        table[:indexes].each do |index|
          index[:physical_tree] = codec.tree_from_profile(index[:tree_profile], codec.index_entries(table, index))
        end
      end
    end
    page_size = expected.byteslice(8, 4).unpack1('N')
    # The GiST exclusion fixture's first statement filled its index and its second edited it row by row.
    if name == 'gist_exclude_table.jed'
      table = state[:tables].first
      index = table[:indexes].first
      operations = codec.gist_opclasses_for(table, index)
      entries = codec.table_entries(table).filter_map do |key, row|
        bound = codec.gist_leaf_bound(operations, row, index[:cols])
        [bound, key] if bound
      end
      capacity = codec.payload_capacity(page_size)
      tree = codec.gist_build(operations, entries.take(7), capacity)
      entries.drop(7).each { |bound, key| tree = codec.gist_insert(operations, tree, bound, key, capacity) { |_, &work| work.call } }
      index[:physical_gist] = tree
    end
    actual = codec.build_image(state[:types], state[:sequences], state[:tables], page_size,
                               state[:collations], definitions: state.fetch(:definitions, []), views: state[:views])
    assert(expected == actual, "encoded bytes differ from #{File.basename(path)}")
  ensure
    database&.close
  end

  def self.durable_recovery
    Dir.mktmpdir('jed-ruby-storage') do |dir|
      path = File.join(dir, 'state.jed')
      store = JedNative::Storage.new(path: path, create: true, page_size: 256)
      store.commit(snapshot([[1, 'old']]))
      old_meta = store.meta.dup
      rows = 250.times.map { |index| [index, "payload-#{index}"] }
      store.commit(snapshot(rows))
      newest_meta = store.meta.dup
      store.close
      bytes = File.binread(path)
      offset = newest_meta[:slot] * 256
      assert(bytes.byteslice(offset + 44, 4).unpack1('N').positive?, 'overflow manifest was not exercised')
      store = JedNative::Storage.new(path: path)
      assert(store.load[:tables].first[:rows] == rows)
      store.close
      # The new root is checksummed in the manifest; damaging it must fall back
      # to the preceding complete generation without replaying any body pages.
      File.open(path, 'r+b') do |file|
        where = newest_meta[:root_page] * 256 + 16
        byte = file.pread(1, where).getbyte(0)
        file.pwrite([byte ^ 1].pack('C'), where)
        file.fsync
      end
      store = JedNative::Storage.new(path: path)
      assert(store.meta[:txid] == old_meta[:txid], 'did not recover the previous generation')
      assert(store.load[:tables].first[:rows] == [[1, 'old']])
      store.commit(snapshot([[2, 'after recovery']]))
      store.close
      store = JedNative::Storage.new(path: path)
      assert(store.load[:tables].first[:rows] == [[2, 'after recovery']])
      store.close
    end
  end

  def self.locking
    Dir.mktmpdir('jed-ruby-lock') do |dir|
      path = File.join(dir, 'locked.jed')
      store = JedNative::Storage.new(path: path, create: true)
      error('55006') { JedNative::Storage.new(path: path, file_lock_timeout_ms: 0) }
      # A separate OS descriptor must see the same protocol-v2 ownership lock.
      File.open("#{path}.lock/presence", 'r+b') do |presence|
        assert(!presence.flock(File::LOCK_EX | File::LOCK_NB), 'presence lock was not held')
      end
      store.close
      File.link(path, File.join(dir, 'alias.jed'))
      error('55006') { JedNative::Storage.new(path: path) }
    end
  end

  def self.storage_limit_and_serialization
    Dir.mktmpdir('jed-ruby-limit') do |dir|
      path = File.join(dir, 'bounded.jed')
      store = JedNative::Storage.new(path: path, create: true, page_size: 256, max_storage_bytes: 256)
      error('54P06') { store.commit(snapshot([[1, 'more than just a catalog page']])) }
      assert(store.meta[:txid] == 1)
      # No statement reaches this: a defect in what the engine hands over surfaces as itself.
      raised = begin
        store.commit(tables: [{ name: 'bad', columns: [{ name: 'x', type: 'unavailable' }], rows: [[1]] }])
      rescue KeyError => error
        error
      end
      assert(raised.is_a?(KeyError), 'an unknown type was encoded')
      assert(store.load[:tables].empty?, 'serialization error poisoned or altered the committed snapshot')
      store.close
    end
  end

  def self.io_failure
    Dir.mktmpdir('jed-ruby-failure') do |dir|
      path = File.join(dir, 'failed.jed')
      store = JedNative::Storage.new(path: path, create: true, page_size: 256)
      file = store.instance_variable_get(:@file)
      def file.pwrite(*) = raise(IOError, 'injected write failure')
      error('58030') { store.commit(snapshot([[1, 'new']])) }
      error('58030') { store.load }
      error('58030') { store.close }
      reopened = JedNative::Storage.new(path: path)
      assert(reopened.load[:tables].empty?)
      reopened.close
    end
  end

  def self.sql_reopen
    Dir.mktmpdir('jed-ruby-sql') do |dir|
      path = File.join(dir, 'sql.jed')
      database = JedNative.create(path, page_size: 256)
      db = database.session
      db.execute("create table t (id i32 primary key, v text default 'hello', n decimal(9,2))")
      db.execute('insert into t (id,n) values (1,12.50)')
      db.execute('create index t_v on t (v desc)')
      db.execute('create view visible as select id,v from t')
      txid = db.engine.instance_variable_get(:@storage).meta[:txid]
      db.execute('begin')
      db.execute('commit')
      assert(db.engine.instance_variable_get(:@storage).meta[:txid] == txid, 'empty transaction wrote main')
      db.close
      database.close
      database = JedNative.open(path)
      db = database.session
      assert(db.query('select id,v,n from t').rows.map { |row| row.map(&:to_s) } == [['1', 'hello', '12.50']])
      assert(db.query('select * from visible').rows == [[1, 'hello']])
      db.execute('insert into t (id) values (2)')
      db.close
      database.close
      database = JedNative.open(path)
      db = database.session
      assert(db.query('select id,v from t order by id').rows == [[1, 'hello'], [2, 'hello']])
      db.close
      database.close
    end
  end

  # Format v50: a reopened file keeps a UNIQUE constraint's index apart from a bare unique index.
  def self.unique_ownership_reopen
    Dir.mktmpdir('jed-ruby-unique') do |dir|
      path = File.join(dir, 'unique.jed')
      database = JedNative.create(path, page_size: 256)
      db = database.session
      db.execute('create table own (id i32 primary key, a i32 unique, b i32)')
      db.execute('create unique index own_b_uix on own (b)')
      db.close
      database.close
      database = JedNative.open(path)
      db = database.session
      assert(db.query("select name from jed_constraints where table_name = 'own' order by name").rows == [['own_a_key']])
      error('2BP01') { db.execute('drop index own_a_key') }
      error('42704') { db.execute('alter table own drop constraint own_b_uix') }
      db.execute('insert into own values (1, 1, 1)')
      error('23505') { db.execute('insert into own values (2, 2, 1)') }
      db.execute('alter table own drop constraint own_a_key')
      db.execute('drop index own_b_uix')
      db.execute('insert into own values (2, 1, 1)')
      db.close
      database.close
    end
  end

  def self.view_catalog_reopen
    Dir.mktmpdir('jed-ruby-view') do |dir|
      path = File.join(dir, 'views.jed')
      database = JedNative.create(path, page_size: 256)
      db = database.session
      db.execute('create table source (id i32 primary key, value i32)')
      db.execute('create view visible with (security_barrier=true) as select id,value from source where value > 0 with local check option')
      db.execute('alter view visible alter column value set default 7')
      db.close
      database.close
      database = JedNative.open(path)
      db = database.session
      row = db.query('select check_option,security_barrier from jed_views').rows.first
      assert(row == ['LOCAL', true], "view options were not restored: #{row.inspect}")
      db.execute('insert into visible (id) values (1)')
      error('44000') { db.execute('insert into visible values (2,-1)') }
      db.execute('alter view visible rename to public_rows')
      db.execute('alter view public_rows alter column value set default 9')
      db.execute('alter table source rename to backing')
      definition = db.query('select definition from jed_views').rows.first.first
      assert(definition.include?('backing'), 'renamed view dependency retained old definition')
      db.close
      database.close
      database = JedNative.open(path)
      db = database.session
      db.execute('insert into public_rows (id) values (2)')
      assert(db.query('select id,value from backing order by id').rows == [[1, 7], [2, 9]])
      error('2BP01') { db.execute('drop table backing') }
      db.close
      database.close
    end
  end

  def self.view_query_reopen
    Dir.mktmpdir('jed-ruby-view-query') do |dir|
      path = File.join(dir, 'query.jed')
      database = JedNative.create(path, page_size: 256)
      db = database.session
      db.execute('create table t (id i32 primary key, bucket i32)')
      db.execute('insert into t values (1,1),(2,1),(3,2)')
      definitions = {
        'rank_rows' => 'select id,row_number() over w as rank from t window w as (order by id desc)',
        'union_rows' => '(select id from t order by id limit 1) union all (select id from t order by id desc limit 1)',
        'any_rows' => 'select id from t where id = any(array[1,3])'
      }
      definitions.each { |name, query| db.execute("create view #{name} as #{query}") }
      expected = definitions.to_h { |name, _| [name, db.query("select * from #{name} order by 1").rows] }
      db.close
      database.close
      database = JedNative.open(path)
      db = database.session
      definitions.each do |name, _|
        actual = db.query("select * from #{name} order by 1").rows
        assert(actual == expected[name], "stored view #{name} changed query semantics: #{actual.inspect}")
      end
      db.close
      database.close
    end
  end

  def self.exclusion_reopen
    Dir.mktmpdir('jed-ruby-exclusion') do |dir|
      path = File.join(dir, 'exclude.jed')
      database = JedNative.create(path, page_size: 256)
      db = database.session
      db.execute('create table booking (id i32 primary key, room i32, span i32range, live boolean, exclude using gist (room with =, span with &&) where (live))')
      db.execute("insert into booking values (1,2,'[1,4)'::i32range,true)")
      db.close
      database.close
      database = JedNative.open(path)
      db = database.session
      error('23P01') { db.execute("insert into booking values (2,2,'[3,5)'::i32range,true)") }
      db.execute("insert into booking values (2,2,'[3,5)'::i32range,false)")
      db.close
      database.close
      database = JedNative.open(path)
      db = database.session
      assert(db.query('select id from booking order by id').rows == [[1], [2]])
      db.close
      database.close
    end
  end

  def self.statistics_reopen
    Dir.mktmpdir('jed-ruby-statistics') do |dir|
      path = File.join(dir, 'stats.jed')
      database = JedNative.create(path, page_size: 256)
      db = database.session
      db.execute('create table t (id i32 primary key, v text, tags i32[])')
      db.execute("insert into t values (1,'a',array[1,1,2]),(2,'a',array[2]),(3,null,null)")
      db.execute('create index t_v on t (v desc nulls last)')
      db.execute('analyze t')
      expected = [['id', 0, 3, 3, 4, 3, 0, nil], ['tags', 1, nil, 3, 0, 0, 0, 2], ['v', 1, 1, 3, 3, 1, 0, nil]]
      facts = db.query('select column_name,null_count,distinct_count,sample_rows,average_width,mcv_count,histogram_count,term_count from jed_statistics order by column_name').rows
      assert(facts[0] == expected[0] && facts[2] == expected[2], "scalar statistics changed: #{facts.inspect}")
      assert(facts[1].values_at(0,1,2,3,5,6,7) == expected[1].values_at(0,1,2,3,5,6,7), 'array term statistics changed')
      db.execute('alter table t add column more i32')
      assert(db.query('select is_stale from jed_statistics').rows.all? { |row| row == [false] }, 'ADD COLUMN made statistics stale')
      db.execute('update t set v=v where id=1')
      db.execute('analyze t (v)')
      assert(db.query('select column_name,is_stale from jed_statistics order by column_name').rows == [['id', true], ['tags', true], ['v', false]])
      txid = db.engine.instance_variable_get(:@storage).meta[:txid]
      db.execute('reindex index t_v')
      assert(db.engine.instance_variable_get(:@storage).meta[:txid] > txid, 'REINDEX did not commit the rebuilt index')
      db.close
      database.close
      database = JedNative.open(path)
      db = database.session
      assert(db.query('select column_name,is_stale from jed_statistics order by column_name').rows == [['id', true], ['tags', true], ['v', false]])
      db.close
      database.close
    end
  end

  def self.run
    tests = %i[golden_decode golden_encode stored_jsonpath durable_recovery locking storage_limit_and_serialization io_failure sql_reopen unique_ownership_reopen view_query_reopen view_catalog_reopen exclusion_reopen statistics_reopen temporal_containers_reopen collation_upgrade default_collation index_collations incremental_reclamation preallocation]
    tests.each do |name|
      public_send(name)
      puts "ruby-native storage: #{name} passed"
    end
    puts "ruby-native storage: #{tests.length} tests passed (144 shared images, #{REBUILD.length} byte-exact encodes)"
  end

  def self.temporal_containers_reopen
    Dir.mktmpdir('ruby-native-temporal') do |directory|
      path = File.join(directory, 'temporal.jed')
      database = JedNative.create(path)
      db = database.session
      db.execute('create type stamp as (at timestamptz, code i32)')
      db.execute('create table t (id i32 primary key, dates date[], stamps stamp[], span tstzrange)')
      db.execute(<<~SQL)
        insert into t values
        (1, array[date '-infinity', date '2000-01-01', date 'infinity'],
         array[row(timestamptz '-infinity', 1)::stamp, row(timestamptz '2024-01-15 12:00:00+00', 2)::stamp, row(timestamptz 'infinity', 3)::stamp],
         '[-infinity,infinity]'::tstzrange)
      SQL
      expected = db.query('select dates::text, stamps::text, lower(span), upper(span) from t').rows
      db.close
      database.close
      database = JedNative.open(path)
      db = database.session
      assert(db.query('select dates::text, stamps::text, lower(span), upper(span) from t').rows == expected, 'temporal container storage round trip changed values')
      db.execute('insert into t select 2, dates, stamps, span from t')
      db.close
      database.close
      database = JedNative.open(path)
      db = database.session
      assert(db.query('select dates::text, stamps::text, lower(span), upper(span) from t order by id').rows == expected * 2)
      db.close
      database.close
    end
  end

  # Values that decode but that no writer stores: a range with its bounds in the wrong order, and a
  # row count that the file has no room for.
  def self.impossible_values
    codec = JedNative::FileFormat.new
    damage = lambda do |bytes, stored, replaced|
      copy = bytes.dup
      at = copy.index(stored) or raise('the stored bytes were not found')
      copy[at, replaced.bytesize] = replaced
      page = at / 512 * 512
      copy[page + 12, 4] = [codec.page_crc(copy.byteslice(page, 512))].pack('N')
      copy
    end
    database = JedNative.memory(page_size: 512)
    database.execute('create table r (id i32 primary key, v i32range)')
    database.execute("insert into r values (1, '[10,20)'), (2, '[30,40)'), (3, null)")
    image = database.to_image(page_size: 512)
    range = ->(low, high) { [0x08, low ^ 0x80000000, high ^ 0x80000000].pack('CNN') }
    reversed = JedNative.from_image(damage.call(image, range.call(10, 20), range.call(20, 10)))
    error('XX001') { reversed.query('select v from r').rows.to_a }
    assert(reversed.integrity_check(constraints: true).findings.map(&:kind) == ['value_undecodable'])
    assert(reversed.query('select id from r').rows.length == 3)
    error('XX001') { JedNative.from_image(damage.call(image, [3].pack('q>'), [image.bytesize].pack('q>'))) }
    database.close
  end

  def self.collation_upgrade
    bundle = File.expand_path('../../../spec/collation/fixtures/unicode.jucd', __dir__)
    environment = JedNative::Environment.new.load_unicode_data(File.binread(bundle))
    bytes = File.binread(File.join(FIXTURES, 'collation_skew_corrupt.jed'))
    database = JedNative.from_image(bytes, environment: environment)
    db = database.session
    db.execute('begin read only')
    error('25006') { db.upgrade_collations }
    db.execute('rollback')
    db.execute('begin')
    assert(db.upgrade_collations == 1)
    db.execute('rollback')
    error('XX002') { db.execute("insert into t values (5, 'c')") }
    db.execute('begin')
    error('42P01') { db.query('select * from missing') }
    error('25P02') { db.upgrade_collations }
    db.execute('rollback')
    assert(db.upgrade_collations == 1)
    assert(db.upgrade_collations == 0)
    # As collation/collation_upgrade.test: filler rows let the rebuilt index's
    # point fetch (index_fetch, cost.md §3) beat a full scan.
    db.execute('insert into t select 1000 + n, null from generate_series(1, 60) as n')
    assert(db.execute("select id from t where name = 'Z'").cost == 38)
    db.close
    database.close

    Dir.mktmpdir('ruby-native-collation') do |directory|
      path = File.join(directory, 'collation.jed')
      File.binwrite(path, bytes)
      database = JedNative.open(path, environment: environment, read_only: true)
      db = database.session
      error('25006') { db.upgrade_collations }
      db.close
      database.close
      database = JedNative.open(path, environment: environment)
      db = database.session
      assert(db.upgrade_collations == 1)
      db.close
      database.close
      database = JedNative.open(path, environment: environment)
      db = database.session
      assert(db.upgrade_collations == 0)
      db.execute("insert into t values (5, 'c')")
      assert(db.query('select id from t order by name').rows == [[1], [3], [4], [5], [2]])
      db.close
      database.close
    end
  end

  # An index key of text has the order that a column, COLLATE or || gives it, and that of its bytes under any other
  # expression, as its predicate has (collation.md §1). So the entries are those of a column that holds the same
  # text under that collation, which an index of every core keeps.
  def self.index_collations
    bundle = File.expand_path('../../../spec/collation/fixtures/unicode.jucd', __dir__)
    environment = JedNative::Environment.new.load_unicode_data(File.binread(bundle))
    JedNative.memory(environment: environment) do |database|
      database.execute('create table t (id i32 primary key, s text collate "unicode", c text, b char(4) collate "unicode", u text collate "unicode", v text)')
      indexes = { "(s || 'x')" => "(u || 'x')", '(c collate "unicode")' => 'u', '(b || c collate "unicode")' => '(u || u)', '(lower(c) collate "unicode")' => '(lower(u) collate "unicode")',
                  '(s::text)' => 'v', "coalesce(s, 'z')" => 'v', "greatest(s, 'A')" => "greatest(u, 'A')", 'lower(s)' => 'lower(v)',
                  "(id) where lower(s) < 'f'" => "(id) where lower(v) < 'f'", "(id) where coalesce(s, '') < 'b'" => "(id) where v < 'b'",
                  "(id) where s || 'x' < 'b'" => "(id) where u || 'x' < 'b'" }
      indexes.each_with_index do |(written, same), index|
        [written, same].zip(%w[a b]) { |keys, name| database.execute("create index #{name}#{index} on t #{keys.start_with?('(id)') ? keys : "(#{keys})"}") }
      end
      %w[a B b C É e f Ef].each_with_index { |text, id| database.execute("insert into t values (#{id}, '#{text}', '#{text}', '#{text}', '#{text}', '#{text}')") }
      database.query('select 1').rows
      trees = database.engine.tables.fetch('t')[:native_secondary_metadata].transform_values { |metadata| metadata[:physical_tree][:keys] }
      indexes.each_with_index { |(written, same), index| assert(trees.fetch("a#{index}") == trees.fetch("b#{index}"), "#{written} is not stored as #{same}") }
      assert(trees.fetch('a0') != trees.fetch('a4') && trees.fetch('a8').length == 6 && trees.fetch('a9').length == 4, 'index collation')
      error('42P22') { database.execute('create index on t ((s || c))') }
      database.execute('create index on t (lower(s || c))')
    end
  end

  # A default collation is written by the call that sets it, and the file names a collation only while the schema does.
  def self.default_collation
    bundle = File.expand_path('../../../spec/collation/fixtures/unicode.jucd', __dir__)
    environment = JedNative::Environment.new.load_unicode_data(File.binread(bundle))
    assert(environment.loaded_collations.map(&:name) == %w[es unicode])
    Dir.mktmpdir('ruby-native-default-collation') do |directory|
      path = File.join(directory, 'default.jed')
      JedNative.create(path, environment: environment) do |database|
        assert(database.environment.equal?(environment) && database.default_collation == 'C' && database.collations == [])
        error('42704') { database.set_default_collation('missing') }
        version = database.version
        database.set_default_collation('unicode')
        assert(database.version == version + 1)
        database.set_default_collation('unicode')
        assert(database.version == version + 1)
        # The default is for the columns to come: text that has no collation keeps the order of its bytes.
        assert(database.query("select 'a' < 'B', greatest('a', 'B'), 1::text || 'a' < '1B'").rows == [[false, 'a', false]])
        assert(database.query("select x from (values ('a'), ('B'), ('b')) v (x) order by x").rows == [['B'], ['a'], ['b']])
        database.execute("create table t (id i32 primary key, s text)")
        database.execute("insert into t values (1, 'B'), (2, 'a')")
        db = database.session
        db.execute('begin')
        db.set_default_collation('es')
        assert(db.default_collation == 'es' && database.default_collation == 'unicode')
        db.execute('rollback')
        db.execute('begin read only')
        error('25006') { db.set_default_collation('es') }
        db.execute('rollback')
        db.close
      end
      JedNative.open(path, environment: environment) do |database|
        assert(database.default_collation == 'unicode')
        assert(database.query('select id from t order by s').rows == [[2], [1]])
        assert(database.collations.map { |entry| [entry.name, entry.default, entry.verdict] } == [['unicode', true, :full]])
        database.set_default_collation('C')
        assert(database.collations.map(&:name) == ['unicode'] && !database.collations.first.default)
        database.execute('drop table t')
        assert(database.collations == [])
      end
      # A file that names no collation opens without the loaded data.
      JedNative.open(path) { |database| assert(database.default_collation == 'C') }
    end
    JedNative.from_image(File.binread(File.join(FIXTURES, 'collation_skew_corrupt.jed')), environment: environment) do |database|
      assert(database.collations.first.verdict == :skewed)
    end
  end

  # pager.md §7: a file grows by its own length, between 16 KiB and 1 MiB a step, and the slack is zeros.
  def self.preallocation
    [:on, :off].each do |synchronous|
      Dir.mktmpdir('ruby-native-growth') do |directory|
        path = File.join(directory, 'grow.jed')
        database = JedNative.create(path, synchronous: synchronous)
        db = database.session
        db.execute('create table t (id i32 primary key, v text)')
        sizes = 200.times.map do |id|
          db.execute('insert into t values ($1, $2)', id, 'v' * 400)
          File.size(path)
        end
        assert(sizes.uniq.each_cons(2).all? { |before, after| after == before + before.clamp(16_384, 1_048_576) }, "growth steps #{sizes.uniq}")
        used = db.engine.instance_variable_get(:@storage).meta[:page_count] * File.binread(path, 4, 8).unpack1('N')
        assert(File.binread(path, nil, used).to_s.count("\0") == sizes.last - used, 'the slack is not zeros')
        db.close
        database.close
        JedNative.open(path) { |reopened| assert(reopened.session.query('select count(*) from t').rows == [[200]]) }
        copy = JedNative.from_image(File.binread(path))
        assert(copy.storage_bytes == used, 'an image counts the slack')
        copy.close
      end
    end
  end

  def self.incremental_reclamation
    Dir.mktmpdir('ruby-native-incremental') do |directory|
      path = File.join(directory, 'tree.jed')
      database = JedNative.create(path, page_size: 256)
      db = database.session
      db.execute('create table t (id i32 primary key, v text)')
      db.transaction do
        120.times { |id| db.execute('insert into t values ($1, $2)', id, "value-#{id}" * 2) }
      end
      store = db.engine.instance_variable_get(:@storage)
      db.execute("update t set v = 'edited' where id = 60")
      assert(store.meta[:protected].length < store.meta[:live] / 2, 'point update rewrote the whole tree')
      160.times { |id| db.execute('update t set v = $1 where id = 60', "edit-#{id}") }
      assert(store.meta[:page_count] < 3 * store.meta[:live] + 16, 'churn did not reclaim obsolete pages')
      state = JedNative::FileFormat.new.decode_image(File.binread(path))
      assert((state[:free_pages] & state[:meta][:protected]).empty?, 'manifest dependencies became reusable')
      db.execute('delete from t where id >= 20 and id < 100')
      db.close
      database.close
      database = JedNative.open(path)
      db = database.session
      assert(db.query('select count(*) from t').rows == [[40]])
      db.execute("insert into t values (60, 'restored')")
      assert(db.query('select v from t where id = 60').rows == [['restored']])
      db.close
      database.close
    end
  end
end

RubyStorageTest.run
