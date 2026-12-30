# frozen_string_literal: true

require_relative '../lib/jed_native'

# Which conjuncts may run before the join or the DISTINCT they were written
# above (planner.md §3.2 and §3.5).
module RubySafeConjunctTest
  module_function

  MOVES = {
    "a.c LIKE 'x%'" => true,
    'sign(a.k) = 1' => true,
    "a.s COLLATE \"C\" = 'x'" => true,
    "a.s < 'y' COLLATE \"C\"" => true,
    'a.k::numeric = 1' => true,
    'octet_length(a.c) = 4' => true,
    'a.k::numeric(6,2) = 1' => false,
    'lower(a.r) < 3' => false,
    '(a.k < 2) = a.f' => false,
    "a.f = (a.s LIKE 'x%')" => false,
    '(a.k < 2) IS NOT NULL' => false,
    '(a.k IS NULL) IS DISTINCT FROM a.f' => false
  }.freeze

  ROWS = {
    # DISTINCT keeps the first of two equal values.
    'SELECT count(*) FROM (SELECT DISTINCT d FROM a) x JOIN b ON true WHERE scale(x.d) = 1' => 1,
    'SELECT count(*) FROM (SELECT DISTINCT d FROM a) x JOIN b ON true WHERE scale(x.d) = 2' => 0,
    # Row 3 joins nothing, and its value does not fit.
    'SELECT count(*) FROM a JOIN b ON b.a_id = a.id WHERE a.k::numeric(3,2) = 1' => 1
  }.freeze

  def run
    JedNative.memory do |database|
      database.execute('CREATE TABLE a (id i32 PRIMARY KEY, k i32, d decimal, s text, c char(4), f boolean, r i32range)')
      database.execute('CREATE TABLE b (id i32 PRIMARY KEY, a_id i32)')
      database.execute("INSERT INTO a VALUES (1, 1, 1.5, 'x', 'x', true, i32range(1, 5)), (2, 2, 1.50, 'y', 'y', false, i32range(3, 5)), (3, 100, 1.5, 'z', 'z', NULL, NULL)")
      database.execute('INSERT INTO b VALUES (1, 1)')
      MOVES.each do |predicate, moves|
        plan = database.execute("EXPLAIN SELECT 1 FROM a LEFT JOIN b ON b.a_id = a.id WHERE #{predicate}").rows
        above = plan.any? { |row| row[1] == 'Filter' }
        raise "#{predicate}: #{plan.inspect}" if above == moves
      end
      ROWS.each do |sql, count|
        got = database.execute(sql).rows
        raise "#{sql}: expected #{count}, got #{got.inspect}" unless got == [[count]]
      end
    end
    puts 'ruby-native safe conjuncts: moved predicates raise nothing and keep the rows'
  end
end

RubySafeConjunctTest.run if $PROGRAM_NAME == __FILE__
