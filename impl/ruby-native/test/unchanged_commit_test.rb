# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# Commits without persistent mutations (spec/design/transactions.md §2.1): the shared scenarios of
# spec/conformance/storage/unchanged_commits.tsv, then changes that later statements undo.
def assert_equal(expected, actual, message)
  raise "#{message}: expected #{expected.inspect}, got #{actual.inspect}" unless expected == actual
end

def run_scenario(session, mode, sql)
  return session.execute_script(sql) if mode == 'script'
  session.execute('BEGIN') unless mode == 'auto'
  failed = false
  sql.split(';').reject { |statement| statement.strip.empty? }.each do |statement|
    session.execute(statement)
  rescue JedNative::Error
    raise unless mode == 'failed'
    failed = true
  end
  raise "#{sql}: expected a failure" if mode == 'failed' && !failed
  session.execute(mode == 'rollback' ? 'ROLLBACK' : 'COMMIT') unless mode == 'auto'
end

undone = [['tx', 1, "INSERT INTO e VALUES (1); DELETE FROM e"], ['tx', 1, 'INSERT INTO e VALUES (1); TRUNCATE e'],
          ['tx', 1, 'INSERT INTO k VALUES (1); DELETE FROM k'], ['tx', 0, 'SAVEPOINT a; INSERT INTO k VALUES (1); ROLLBACK TO a'],
          ['tx', 1, "SELECT nextval('r'); SELECT setval('r', 1, false)"]]
shared = File.readlines(File.expand_path('../../../spec/conformance/storage/unchanged_commits.tsv', __dir__), chomp: true)
             .reject { |line| line.empty? || line.start_with?('#') }.map { |line| line.split("\t", 3) }
Dir.mktmpdir('ruby-native-unchanged') do |directory|
  path = File.join(directory, 'noop.jed')
  db = JedNative.create(path)
  session = db.session
  ['CREATE TABLE t (id i32 PRIMARY KEY, v i32)', 'INSERT INTO t VALUES (1, 1)', 'CREATE SEQUENCE s',
   'CREATE TABLE e (d i32)', 'CREATE TABLE k (d i32 PRIMARY KEY)', 'CREATE SEQUENCE r'].each { |sql| session.execute(sql) }
  (shared + undone).each do |mode, delta, sql|
    before, version = File.binread(path), db.data_version('main')
    run_scenario(session, mode, sql)
    assert_equal(version + Integer(delta), db.data_version('main'), "#{mode} #{sql}")
    assert_equal(true, File.binread(path) == before, "#{mode} #{sql}: the file's bytes are unchanged") if Integer(delta).zero?
  end
  # A table without a primary key keeps its moved row id counter, so its row store is another one.
  tables = []
  db.set_commit_hook { |event| tables << event.tables }
  undone.first(3).each { |mode, _, sql| run_scenario(session, mode, sql) }
  assert_equal([['e'], ['e'], []], tables, 'the tables of the undone changes')
  session.close
  db.close
end
puts "ruby-native unchanged commits: #{shared.length + undone.length} scenarios passed"
