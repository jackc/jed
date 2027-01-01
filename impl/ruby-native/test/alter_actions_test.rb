# frozen_string_literal: true

require_relative '../lib/jed_native'
require 'tmpdir'

# ALTER TABLE actions apply left to right to a table that is then written again (alter.md §1). The
# corpus covers each action; these are their combinations, and the writes after them.
module NativeAlterActionTests
  module_function

  def equal(expected, actual, label)
    raise "#{label}: #{actual.inspect}, not #{expected.inspect}" unless expected == actual
  end

  def error(code, label)
    yield
  rescue JedNative::Error => error
    equal(code, error.sqlstate, label)
  else
    raise "#{label}: no error"
  end

  # Rows that are equal are still separate rows of a table without a key.
  def test_equal_rows(session)
    session.execute('CREATE TABLE e (a i32, p i32)')
    session.execute('INSERT INTO e (a) VALUES (1), (1), (NULL)')
    session.execute('ALTER TABLE e ALTER COLUMN p TYPE i64')
    session.execute('UPDATE e SET a = 5 WHERE a = 1')
    equal([[5, nil], [5, nil], [nil, nil]], session.query('SELECT * FROM e').rows.sort_by(&:to_s), 'equal rows')
    session.execute('DELETE FROM e WHERE a = 5')
    equal([[nil, nil]], session.query('SELECT * FROM e').rows, 'rows left')
  end

  def test_column_changed_again(session)
    session.execute("CREATE TABLE c (a i32, c text, g i32 GENERATED ALWAYS AS (a + 1) STORED, v i32 GENERATED ALWAYS AS (a * 2))")
    session.execute("INSERT INTO c (a, c) VALUES (1, 'xyz')")
    session.execute('ALTER TABLE c ALTER COLUMN c TYPE i32 USING length(c), ALTER COLUMN c TYPE text')
    equal([[1, '3', 2, 2]], session.query('SELECT * FROM c').rows, 'type changed twice')
    error('22001', 'a length only the first type has') do
      session.execute("ALTER TABLE c ALTER COLUMN c TYPE text USING 'xy', ALTER COLUMN c TYPE varchar(1), ALTER COLUMN c TYPE char(3)")
    end
    session.execute('ALTER TABLE c ALTER COLUMN g SET EXPRESSION AS (a + 10), DROP COLUMN v')
    equal([[1, '3', 11]], session.query('SELECT * FROM c').rows, 'a computed column that moves')
    session.execute('CREATE INDEX ca ON c (a)')
    session.execute('ALTER TABLE c DROP COLUMN a CASCADE, ALTER COLUMN c TYPE i32 USING c::i32')
    equal([[3]], session.query('SELECT * FROM c').rows, 'an index dropped before the type changes')
  end

  def test_key_dropped_with_its_column(session)
    session.execute('CREATE TABLE k (a i32, b i32, d i32, UNIQUE (a, b))')
    session.execute('INSERT INTO k VALUES (1, 2, 3), (2, 2, 3)')
    session.execute('ALTER TABLE k DROP COLUMN b, ALTER COLUMN d TYPE i64')
    session.execute('INSERT INTO k VALUES (1, 9)')
    equal([[1, 3], [1, 9], [2, 3]], session.query('SELECT * FROM k ORDER BY a, d').rows, 'no key left')
  end

  # What an earlier action adds or drops decides whether a later one is allowed.
  def test_earlier_actions_count(session)
    session.execute('CREATE TABLE o (a i32, b i32, v i32 GENERATED ALWAYS AS (a * 2))')
    error('0A000', 'a CHECK added before') { session.execute('ALTER TABLE o ADD CHECK (b > 0), ALTER COLUMN v SET EXPRESSION AS (a * 3)') }
    session.execute('ALTER TABLE o ADD CONSTRAINT k CHECK (b > 0)')
    session.execute('ALTER TABLE o DROP CONSTRAINT k, ALTER COLUMN v SET EXPRESSION AS (a * 3)')
    error('42P07', 'one name for two keys') { session.execute('ALTER TABLE o ADD CONSTRAINT u UNIQUE (a), ADD CONSTRAINT u UNIQUE (b)') }
    session.execute('CREATE VIEW w AS SELECT b FROM o')
    error('42703', 'the first refused action') { session.execute('ALTER TABLE o ALTER COLUMN b TYPE i64, DROP COLUMN zz') }
    session.execute('ALTER TABLE o ALTER COLUMN b TYPE i64, DROP COLUMN b CASCADE')
    error('42P01', 'the view') { session.query('SELECT * FROM w') }
  end

  # The Go, Rust and TypeScript cores still get these wrong, so the corpus leaves them out: they look a
  # foreign key's columns up by their places before the statement, take a partial index for a key, and
  # do not let CASCADE go on from a generated column. PostgreSQL answers as here.
  def test_references(session)
    constraints = -> { session.query("SELECT name FROM jed_constraints WHERE type = 'foreign_key' ORDER BY name").rows.flatten }
    session.execute('CREATE TABLE p (a i32, c text PRIMARY KEY, g i32 GENERATED ALWAYS AS (a) STORED UNIQUE)')
    session.execute('CREATE TABLE r (c text REFERENCES p (c), g i32 REFERENCES p (g))')
    error('2BP01', 'a key in use, after a column before it') { session.execute('ALTER TABLE p DROP CONSTRAINT p_g_key CASCADE, DROP COLUMN g, DROP COLUMN a, DROP PRIMARY KEY') }
    session.execute('ALTER TABLE p DROP COLUMN a CASCADE')
    equal(['r_c_fkey'], constraints.call, 'the reference to a generated column')
    session.execute('ALTER TABLE p ADD COLUMN z i32, DROP PRIMARY KEY CASCADE')
    equal([], constraints.call, 'the reference to the primary key')
    session.execute('CREATE UNIQUE INDEX ON p (z) WHERE z > 0')
    error('42830', 'a partial index is no key') { session.execute('ALTER TABLE p ADD COLUMN y i32 REFERENCES p (z)') }
  end

  # A file lists its exclusions apart from its keys, so the order in which they were defined is lost.
  def test_key_before_exclusion(path)
    updated = lambda do |database|
      error('23505', 'a key and an exclusion') { database.session.execute('UPDATE x SET a = 36') }
    end
    JedNative.open(path) do |database|
      database.session.execute('CREATE TABLE x (a i32 UNIQUE)')
      database.session.execute('ALTER TABLE x ADD CONSTRAINT n EXCLUDE USING gist (a WITH =)')
      database.session.execute('INSERT INTO x VALUES (1), (2)')
      updated.call(database)
    end
    JedNative.open(path, &updated)
  end

  def run
    actions = %i[test_equal_rows test_column_changed_again test_key_dropped_with_its_column test_earlier_actions_count
                 test_references]
    JedNative.memory { |database| actions.each { |test| send(test, database.session) } }
    Dir.mktmpdir do |directory|
      path = File.join(directory, 'alter.jed')
      JedNative.create(path) { |database| actions.each { |test| send(test, database.session) } }
      JedNative.open(path) do |database|
        equal([[nil, nil]], database.session.query('SELECT * FROM e').rows, 'reopened')
        equal([[3]], database.session.query('SELECT * FROM c').rows, 'reopened')
      end
      test_key_before_exclusion(path)
    end
    puts 'ruby-native ALTER TABLE: combined actions and the writes after them'
  end
end

NativeAlterActionTests.run
