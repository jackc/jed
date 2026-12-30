# frozen_string_literal: true

require_relative '../lib/jed_native'

# Text that a type's input reads in the session (host-types.md §5.1, timezones.md §9): where it is
# metered, and that no stored expression may hold it.
module NativeSessionLiteralTests
  module_function

  # Two zone reads each; the corpus pins no cost for an INSERT or an array.
  COSTS = {
    "SELECT '5 local'::zstamp" => 1,
    "SELECT ARRAY['5 local', '6 local']::zstamp[]" => 6,
    "SELECT '{5 local,6 local}'::zstamp[]" => 1,
    "SELECT '5'::zstamp UNION SELECT '6 local'" => 2,
    "INSERT INTO z (id, s) VALUES (1, '5 local'), (2, '5')" => 34,
    "INSERT INTO z (id, s) SELECT 3, '5 local'" => 19,
    "INSERT INTO z (id, a) VALUES (4, '{5 local}')" => 16,
    "INSERT INTO z (id, a) VALUES (5, ARRAY['5 local', '6 local'])" => 20
  }.freeze

  REFUSED = [
    "CREATE INDEX i ON z (id) WHERE tz = '2020-01-01 00:00'",
    "CREATE INDEX i ON z (id) WHERE tz IN ('2020-01-01 00:00Z', '2020-01-01 00:00')",
    "CREATE INDEX i ON z ((coalesce(tz, '2020-01-01 00:00')))",
    "CREATE INDEX i ON z (id) WHERE s = '5 local'",
    "CREATE INDEX i ON z (id) WHERE a = '{5 local}'",
    "CREATE INDEX i ON z ((nullif(s, '5 local')))",
    "CREATE TABLE g (tz timestamptz, b boolean GENERATED ALWAYS AS (tz > '2020-01-01 00:00') STORED)",
    "CREATE TABLE g (tz timestamptz GENERATED ALWAYS AS ('2020-01-01 00:00') STORED)"
  ].freeze

  ADMITTED = [
    "CREATE INDEX i1 ON z (id) WHERE tz = '2020-01-01 00:00Z'",
    "CREATE INDEX i2 ON z (id) WHERE tz = 'infinity'",
    "CREATE INDEX i3 ON z ((coalesce(s, '5')))",
    "CREATE INDEX i4 ON z (id) WHERE a = '{5}'"
  ].freeze

  def refused(session, statement, code)
    session.execute(statement)
    raise "accepted: #{statement}"
  rescue JedNative::Error => error
    raise "#{statement}: #{error.sqlstate}, not #{code}" unless error.sqlstate == code
  end

  def run
    environment = JedNative::HostExt.load('layouts', JedNative::Environment.new)
    JedNative.memory(environment: environment) do |database|
      session = database.session
      session.execute('CREATE TABLE z (id i32 PRIMARY KEY, s zstamp, a zstamp[], tz timestamptz, d date[])')
      COSTS.each do |statement, cost|
        result = session.query(statement)
        result.rows
        raise "#{statement}: cost #{result.cost}, not #{cost}" unless result.cost == cost
      end
      REFUSED.each { |statement| refused(session, statement, '42P17') }
      ADMITTED.each { |statement| session.execute(statement) }
      # ARRAY[...] of bare strings is text[] in an assignment, as in PostgreSQL.
      ["ARRAY['2020-01-01']", 'ARRAY[NULL]'].each { |value| refused(session, "UPDATE z SET d = #{value}", '42804') }
      session.execute("UPDATE z SET d = '{2020-01-01}'")
    end
    puts 'ruby-native session literals: metered by row, refused in stored expressions'
  end
end

NativeSessionLiteralTests.run
