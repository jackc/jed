# frozen_string_literal: true

# A user type under a built-in type's name (domain.md §1): the built-in keeps answering to it, in
# memory and in a reopened image. The other cores let such a composite type hide the built-in, so
# the corpus cannot state it.
require_relative '../lib/jed_native'

def check(value, wanted)
  raise "expected #{wanted.inspect}, got #{value.inspect}" unless value == wanted
end

db = JedNative.memory
db.execute("CREATE TYPE mood AS ENUM ('sad', 'ok')")
db.execute('CREATE TYPE text AS (a text, b i32)')
db.execute("CREATE TYPE jsonb AS ENUM ('x')")
db.execute('CREATE DOMAIN i32 AS i32 NOT NULL CHECK (VALUE > 0)')
db.execute('CREATE DOMAIN positive AS i32')
db.execute('CREATE TABLE t (id i32 PRIMARY KEY, a text, j jsonb)')
db.execute(%q(INSERT INTO t VALUES (-1, 'x', '{"a": 1}')))
names = [%w[i32 domain], %w[jsonb enum], %w[mood enum], %w[positive domain], %w[text composite]]

[db, JedNative.deserialize(db.serialize)].each do |opened|
  check(opened.query("SELECT 'x'::text, (-1)::i32, '{}'::jsonb::text").rows, [['x', -1, '{}']])
  check(opened.query('SELECT id, a, j::text FROM t').rows, [[-1, 'x', '{"a": 1}']])
  check(opened.query('SELECT name, kind FROM jed_types ORDER BY name').rows, names)
  check(opened.query('SELECT type_name, type FROM jed_type_fields ORDER BY ordinal').rows, [%w[text text], %w[text i32]])
  begin
    opened.execute('CREATE TYPE text AS (z i32)')
    raise 'expected 42710'
  rescue JedNative::Error => error
    check([error.sqlstate, error.message.include?("\0")], ['42710', false])
  end
  opened.execute('ALTER DOMAIN i32 DROP CONSTRAINT i32_check')
  opened.execute('ALTER DOMAIN positive RENAME TO boolean')
  check(opened.query('SELECT true::boolean').rows, [[true]])
  opened.execute('DROP TYPE text')
  opened.execute('DROP TYPE jsonb')
  opened.execute('DROP DOMAIN i32, boolean')
  check(opened.query('SELECT name FROM jed_types').rows, [['mood']])
end
db.close
puts 'shadowed types ok'
