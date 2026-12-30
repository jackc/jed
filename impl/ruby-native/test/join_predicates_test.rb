# frozen_string_literal: true

require_relative '../lib/jed_native'

# Every ON clause of a join over three or more tables filters its rows, and
# every join keeps its kind, wherever the join search starts.
module NativeJoinPredicateTests
  module_function

  ROWS = {
    'SELECT count(*) FROM a JOIN b ON b.v * 2 > 2 JOIN c ON true' => 4,
    'SELECT count(*) FROM a JOIN b ON (SELECT false) JOIN c ON true' => 0,
    'SELECT count(*) FROM a JOIN b ON true JOIN c ON (SELECT a.v = c.v)' => 4,
    'SELECT count(*) FROM a JOIN b ON b.v * 2 > 2 AND a.id = 1 JOIN c ON true' => 2,
    'SELECT count(*) FROM a LEFT JOIN b ON b.v = 77 JOIN c ON true' => 4,
    'SELECT count(b.id) FROM a LEFT JOIN b ON b.v = 77 JOIN c ON true' => 0,
    'SELECT count(*) FROM a JOIN b ON b.r[a.v] = 6 JOIN c ON true' => 4,
    'SELECT count(*) FROM a WHERE EXISTS (SELECT 1 FROM b WHERE b.r[a.v] = 6)' => 2
  }.freeze

  def run
    JedNative.memory do |database|
      database.execute('CREATE TABLE a (id i32 PRIMARY KEY, v i32)')
      database.execute('CREATE TABLE b (id i32 PRIMARY KEY, v i32, r i32[])')
      database.execute('CREATE TABLE c (id i32 PRIMARY KEY, v i32)')
      database.execute('INSERT INTO a VALUES (1, 1), (2, 2)')
      database.execute("INSERT INTO b VALUES (1, 1, '{6,5}'), (2, 2, '{5,6}')")
      database.execute('INSERT INTO c VALUES (1, 1), (2, 2)')
      ROWS.each do |sql, count|
        got = database.execute(sql).rows
        raise "#{sql}: expected #{count}, got #{got.inspect}" unless got == [[count]]
      end
    end
    puts 'ruby-native join predicates: ON placement, subquery dependencies, join kinds and subscripts passed'
  end
end

NativeJoinPredicateTests.run if $PROGRAM_NAME == __FILE__
