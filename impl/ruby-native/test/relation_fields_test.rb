# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# `(t).a` in a stored definition, after the file is opened again.
module NativeRelationFieldTests
  module_function
  def assert(value, message) = (raise(message) unless value)
  def error(code)
    yield
    raise "expected #{code}"
  rescue JedNative::Error => caught
    assert(caught.sqlstate == code, "expected #{code}, got #{caught.sqlstate}")
    caught.message
  end

  def reopened(*statements)
    Dir.mktmpdir do |directory|
      path = File.join(directory, 'fields.jed')
      JedNative.create(path) { |db| statements.each { |sql| db.execute(sql) } }
      JedNative.open(path) { |db| yield db }
    end
  end

  def run
    setup = ['CREATE TABLE t (a i32 PRIMARY KEY, b text, c i32, CHECK ((t).c > 0))',
             "INSERT INTO t VALUES (1, 'x', 5), (2, 'y', 6), (3, 'x', 7)",
             'CREATE VIEW pair AS SELECT (t).a, (t).b FROM t',
             'CREATE VIEW groups AS SELECT (t).b, count(*) AS n FROM t GROUP BY (t).b']
    reopened(*setup) do |db|
      db.execute("UPDATE pair SET b = 'z' WHERE a = 2")
      assert(db.query('SELECT * FROM groups ORDER BY 1').rows == [['x', 2], ['z', 1]], 'a stored group key is the column')
      db.execute('ALTER TABLE t RENAME COLUMN a TO id')
      db.execute('ALTER TABLE t RENAME TO renamed')
      assert(db.query('SELECT * FROM pair ORDER BY 1').rows == [[1, 'x'], [2, 'z'], [3, 'x']], 'a view follows both renames')
      error('23514') { db.execute("INSERT INTO renamed VALUES (4, 'q', -1)") }
      db.execute("INSERT INTO renamed VALUES (4, 'q', 1)")
    end
    reopened(*setup) do |db|
      session = db.session
      session.execute('BEGIN READ ONLY')
      message = error('25006') { session.execute('WITH moved AS (DELETE FROM t RETURNING a) SELECT * FROM moved') }
      assert(message == '25006: cannot execute SELECT in a read-only transaction', message)
      session.execute('ROLLBACK')
      session.execute('BEGIN READ ONLY')
      message = error('25006') { session.execute('TRUNCATE t') }
      assert(message == '25006: cannot execute TRUNCATE TABLE in a read-only transaction', message)
      session.execute('ROLLBACK')
    end
    puts 'ruby-native relation fields: reopened views, checks, renames and read-only errors passed'
  end
end
NativeRelationFieldTests.run
