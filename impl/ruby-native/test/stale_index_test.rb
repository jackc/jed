# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# An index whose recorded function was replaced keeps its entries (extensibility.md §7), which are
# current again when the function returns. Only integrity_check and an image can show them.
module NativeStaleIndexTest
  FUNCTION = "FUNCTION key_of(i64) RETURNS i64 LANGUAGE internal AS "
  # Each access method whose index can read a function: the index, a condition that reads it, and
  # another index that a later transaction adds.
  METHODS = {
    btree: ['UNIQUE INDEX ix ON t (key_of(v))', 'key_of(v) = 140', 'INDEX two ON t (key_of(v), id)'],
    gist: ["INDEX ix ON t USING gist ((i64range(key_of(v), key_of(v), '[]')))",
           "i64range(key_of(v), key_of(v), '[]') && i64range(140, 141)",
           "INDEX two ON t USING gist ((i64range(key_of(v), NULL)))"]
  }.freeze

  module_function

  def assert(value, message)
    raise message unless value
  end

  def replace(database, kernel) = database.execute("CREATE OR REPLACE #{FUNCTION}'#{kernel}'")

  def create(database, index)
    database.execute("CREATE #{FUNCTION}'int64_abs'")
    database.execute('CREATE TABLE t (id i32 PRIMARY KEY, v i64)')
    database.execute('INSERT INTO t SELECT g, g FROM generate_series(100, 1999) g')
    database.execute("CREATE #{index}")
  end

  def intact(database, label)
    report = database.integrity_check
    assert(report.findings.empty? && report.skipped.empty?, "#{label}: #{report.findings.first(2)} #{report.skipped}")
  end

  def indexed(database, condition, label)
    query = "SELECT id FROM t WHERE #{condition}"
    plan = database.execute("EXPLAIN #{query}").rows.map { |row| row[2] }.join("\n")
    assert(plan.include?('using ix'), "#{label}: #{plan}")
    assert(database.query(query).rows == [[140]], "#{label}: wrong rows")
  end

  # Each session binds the functions again, yet uses the index another one built.
  def check_sessions(index, condition)
    JedNative.memory do |database|
      create(database, index)
      indexed(database, condition, 'the session that built the index')
      indexed(database.session, condition, 'another session')
    end
  end

  # `reopened` gives the database as its file or image has it.
  def check(database, reopened, index, condition, second)
    create(database, index)
    database.execute('BEGIN')
    database.execute('INSERT INTO t VALUES (7, -7)')
    replace(database, 'int64_neg')
    database.execute('COMMIT')
    database = reopened.call(database)
    replace(database, 'int64_abs')
    intact(database, 'the function returned')
    indexed(database, condition, 'the function returned')

    database.execute('BEGIN')
    database.execute("CREATE #{second}")
    replace(database, 'int64_neg')
    database.execute('COMMIT')
    database.execute('TRUNCATE t')
    database = reopened.call(database)
    replace(database, 'int64_abs')
    intact(database, 'the table was emptied')
    database.close
  end

  def check_method(index, condition, second)
    check_sessions(index, condition)
    check(JedNative.memory, ->(database) { database }, index, condition, second)
    imaged = ->(database) { JedNative.from_image(database.to_image).tap { database.close } }
    check(JedNative.memory, imaged, index, condition, second)
    Dir.mktmpdir('jed-ruby-stale-index-') do |directory|
      path = File.join(directory, 'db.jed')
      reopened = lambda do |database|
        database.close
        JedNative.open(path)
      end
      check(JedNative.create(path), reopened, index, condition, second)
    end
  end

  def run
    METHODS.each_value { |index, condition, second| check_method(index, condition, second) }
    puts 'ruby-native stale indexes: entries kept through replacement, commit, image and truncation passed'
  end
end

NativeStaleIndexTest.run
