# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# What a handle keeps alive: the current version of its tables and a bounded number of plans, but no older
# version, no dropped table and few long statements.
module NativeRetainedMemoryTests
  module_function

  def assert(condition, message) = condition || raise(message)

  def live(type)
    3.times { GC.start }
    ObjectSpace.each_object(type).count
  end

  def stores
    JedNative.memory { |database| yield database, 'memory' }
    Dir.mktmpdir('jed-retained-') { |directory| JedNative.create(File.join(directory, 'retained.jed')) { |database| yield database, 'file' } }
  end

  def fill(session)
    session.execute('CREATE TABLE t (id i32 PRIMARY KEY, a i32, c text)')
    session.execute('CREATE TABLE k (id i32 PRIMARY KEY)')
    session.execute('CREATE INDEX ON t (a)')
    session.execute("INSERT INTO t SELECT i, i % 7, 'c' || i::text FROM generate_series(1, 300) g(i)")
    session.execute('INSERT INTO k VALUES (1)')
  end

  # Collection is conservative about the stack, so a few versions may stay by accident.
  def versions_do_not_accumulate
    stores do |database, store|
      session, reader = database.session, database.session
      fill(session)
      kind = store == 'file' ? JedNative::PagedRows : JedNative::ResidentRows
      update = database.prepare('UPDATE t SET a = a + 1 WHERE id = $1')
      point = database.prepare('SELECT c FROM t WHERE id = $1')
      work = lambda do |id|
        session.query_prepared(update, id).to_a
        [session, reader].each { |each| each.query_prepared(point, id).to_a }
        session.query("SELECT a FROM t WHERE id = #{id}").to_a
        session.query('SELECT count(*) FROM t WHERE a = 3').to_a
      end
      (1..10).each(&work)
      before = live(kind)
      (11..90).each(&work)
      grown = live(kind) - before
      assert(grown < 20, "80 commits left #{grown} versions of the table in the #{store} store")
    end
  end

  def dropped_tables_go
    stores do |database, store|
      session = database.session
      fill(session)
      ['SELECT c FROM t WHERE id = 5', 'SELECT count(*) FROM t', 'SELECT count(*) FROM t JOIN k ON t.id = k.id'].each { |sql| 3.times { session.query(sql).to_a } }
      session.execute('DROP TABLE t')
      session.query('SELECT 1').to_a
      kept = session.engine.instance_variables.select do |name|
        value = session.engine.instance_variable_get(name)
        value.is_a?(Hash) && value.each_value.any? { |plan| plan.respond_to?(:table) && plan.table.is_a?(Hash) && plan.table[:name] == 't' || plan.respond_to?(:tables) && plan.tables.key?('t') }
      end
      assert(kept.empty?, "#{kept} keep a dropped table in the #{store} store")
    end
  end

  def long_statements_are_few
    JedNative.memory do |database|
      session = database.session
      session.execute('CREATE TABLE t (id i32 PRIMARY KEY, c text)')
      insert = ->(from) { "INSERT INTO t VALUES #{(from...from + 1000).map { |id| "(#{id}, 'some text #{id}')" }.join(', ')}" }
      select = ->(value) { "SELECT id FROM t WHERE id IN (#{(1..4000).map { |id| id + value }.join(', ')})" }
      12.times do |round|
        session.query(insert.call(round * 1000)).to_a
        session.query(select.call(round)).to_a
      end
      session.engine.instance_variables.each do |name|
        value = session.engine.instance_variable_get(name)
        next unless value.is_a?(Hash) && value.compare_by_identity?
        long = value.each_key.select { |tree| tree.is_a?(Hash) && tree[:sql_bytes] }
        bytes = long.sum { |tree| tree[:sql_bytes] }
        assert(long.length <= 1 || bytes <= JedNative::StatementMemory::LONG_BYTES, "#{name} keeps #{long.length} long statements of #{bytes} bytes")
      end
      assert(session.engine.instance_variable_get(:@native_binding_plans).each_key.any? { |tree| tree[:sql_bytes] }, 'no long statement was seen')
      # Short ones stay.
      20.times { |value| session.query("SELECT #{value} FROM t WHERE id = 1").to_a }
      assert(session.engine.instance_variable_get(:@native_cursor_metadata).length >= 20, 'short statements were dropped')
    end
  end

  def run
    versions_do_not_accumulate
    dropped_tables_go
    long_statements_are_few
    puts 'ruby-native retained memory: table versions, dropped tables and long statements passed'
  end
end

NativeRetainedMemoryTests.run
