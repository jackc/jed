# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# An index whose recorded function was replaced keeps its entries (extensibility.md §7), which are
# current again when the function returns. Only integrity_check and an image can show them.
module NativeStaleIndexTest
  FUNCTION = "FUNCTION key_of(i64) RETURNS i64 LANGUAGE internal AS "
  QUERY = 'SELECT id FROM t WHERE key_of(v) = 140'

  module_function

  def assert(value, message)
    raise message unless value
  end

  def replace(database, kernel) = database.execute("CREATE OR REPLACE #{FUNCTION}'#{kernel}'")

  def create(database)
    database.execute("CREATE #{FUNCTION}'int64_abs'")
    database.execute('CREATE TABLE t (id i32 PRIMARY KEY, v i64)')
    database.execute('INSERT INTO t SELECT g, g FROM generate_series(100, 199) g')
    database.execute('CREATE UNIQUE INDEX uq ON t (key_of(v))')
  end

  def intact(database, label)
    report = database.integrity_check
    assert(report.findings.empty? && report.skipped.empty?, "#{label}: #{report.findings.first(2)} #{report.skipped}")
  end

  def indexed(database, label)
    plan = database.execute("EXPLAIN #{QUERY}").rows[1][2]
    assert(plan.start_with?('Index bound: using uq'), "#{label}: #{plan}")
    assert(database.query(QUERY).rows == [[140]], "#{label}: wrong rows")
  end

  # Each session binds the functions again, yet uses the index another one built.
  def check_sessions
    JedNative.memory do |database|
      create(database)
      indexed(database, 'the session that built the index')
      indexed(database.session, 'another session')
    end
  end

  # `reopened` gives the database as its file or image has it.
  def check(database, reopened)
    create(database)
    database.execute('BEGIN')
    database.execute('INSERT INTO t VALUES (7, -7)')
    replace(database, 'int64_neg')
    database.execute('COMMIT')
    database = reopened.call(database)
    replace(database, 'int64_abs')
    intact(database, 'the function returned')
    indexed(database, 'the function returned')

    database.execute('BEGIN')
    database.execute('CREATE INDEX two ON t (key_of(v), id)')
    replace(database, 'int64_neg')
    database.execute('COMMIT')
    database.execute('TRUNCATE t')
    database = reopened.call(database)
    replace(database, 'int64_abs')
    intact(database, 'the table was emptied')
    database.close
  end

  def run
    check_sessions
    check(JedNative.memory, ->(database) { database })
    check(JedNative.memory, ->(database) { JedNative.from_image(database.to_image).tap { database.close } })
    Dir.mktmpdir('jed-ruby-stale-index-') do |directory|
      path = File.join(directory, 'db.jed')
      check(JedNative.create(path), lambda do |database|
        database.close
        JedNative.open(path)
      end)
    end
    puts 'ruby-native stale indexes: entries kept through replacement, commit, image and truncation passed'
  end
end

NativeStaleIndexTest.run
