# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

module NativeStorageLimitsTest
  module_function

  def error(code)
    yield
    raise "expected #{code}"
  rescue JedNative::Error => failure
    raise unless failure.sqlstate == code
  end

  def check(database)
    first, second = database.session, database.session
    first.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
    database.max_storage_bytes = 1
    error('54P06') { second.execute('INSERT INTO t VALUES (1)') }
    raise 'failed commit leaked a row' unless first.query('SELECT * FROM t').rows.empty?
    first.max_storage_bytes = 0
    second.execute('INSERT INTO t VALUES (1)')
    raise 'session setter did not update the database' unless database.max_storage_bytes.zero?
    error('22023') { database.max_storage_bytes = '1' }
    second.close
    error('55000') { second.max_storage_bytes = 1 }
    first.close
    database.close
    error('55000') { database.max_storage_bytes = 1 }
  end

  # A commit of an in-memory database takes no page for the overflow chain of a value it does not
  # replace (memory.md §8.2.1, large-values.md §15.2).
  def check_kept_chains
    database = JedNative.memory(page_size: 1024)
    pages = -> { database.storage_bytes / 1024 }
    database.execute('CREATE TABLE t (id i32 PRIMARY KEY, v i32, s text)')
    database.execute("INSERT INTO t SELECT g, 0, (SELECT string_agg(md5((g * 100 + x)::text), '') FROM generate_series(1, 100) x) FROM generate_series(1, 3) g")
    counts = [pages.call]
    ["INSERT INTO t VALUES (4, 0, 'small')", 'UPDATE t SET v = 1 WHERE id = 2',
     "INSERT INTO t VALUES (3, 0, '') ON CONFLICT (id) DO UPDATE SET v = 2", 'ALTER TABLE t ADD COLUMN c i32 DEFAULT 5',
     'UPDATE t SET s = s WHERE id = 1', 'UPDATE t SET v = 7; UPDATE t SET c = 8'].each do |sql|
      database.execute_script(sql)
      counts << pages.call
    end
    database.compact
    counts << pages.call
    2.times do |value|
      database.execute("UPDATE t SET v = #{value}")
      counts << pages.call
    end
    raise "page counts #{counts}" unless counts == [18, 18, 20, 22, 24, 30, 30, 16, 18, 20]
    database.close
  end

  # A posting run that a DELETE shortens is a record version it stages (memory.md §7.1), so that DELETE
  # is no repair of a full database (§8.3).
  def check_repairs
    database = JedNative.memory(page_size: 1024)
    database.execute('CREATE TABLE g (id i32 PRIMARY KEY, a i32[])')
    database.execute('CREATE INDEX i ON g USING gin (a)')
    database.execute('INSERT INTO g SELECT x, ARRAY[1, 2] FROM generate_series(1, 300) x')
    database.compact
    database.max_storage_bytes = 1
    error('54P06') { database.execute('DELETE FROM g WHERE id % 10 = 0') }
    database.execute('DROP INDEX i')
    database.execute('DELETE FROM g WHERE id % 10 = 0')
    database.close
  end

  def run
    check_kept_chains
    check_repairs
    check(JedNative.memory)
    Dir.mktmpdir('jed-ruby-limit-api-') do |directory|
      check(JedNative.create(File.join(directory, 'db.jed')))
    end
    puts 'ruby-native storage limit API: database/session setters, rollback, and closed handles passed'
  end
end

NativeStorageLimitsTest.run
