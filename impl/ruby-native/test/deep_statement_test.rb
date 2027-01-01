# frozen_string_literal: true

require_relative '../lib/jed_native'

# A statement may nest 256 levels deep. A cursor runs it on a Fiber, whose VM stack is an eighth of a
# thread's, so every walk over a statement or its plan has to give up its stack on the way down.
module DeepStatementTest
  LEVELS = 120
  module_function

  def nested(opening, body, closing, levels = LEVELS) = "#{opening * levels}#{body}#{closing * levels}"

  STATEMENTS = {
    'derived tables' => [nested('SELECT a FROM (', 'SELECT a FROM t', ') d', 60), [[1]]],
    'scalar subqueries' => ["SELECT #{nested('(SELECT ', 'a', ')')} FROM t", [[1]]],
    'membership subqueries' => ["SELECT a FROM t WHERE a IN (#{nested('SELECT a FROM t WHERE a IN (', '1', ')', 60)})", [[1]]],
    'existence subqueries' => ["SELECT a FROM t WHERE #{nested('EXISTS (SELECT a FROM t WHERE ', 'true', ')', 60)}", [[1]]],
    'common tables' => ["#{nested('WITH x AS (', 'SELECT a FROM t', ') SELECT a FROM x', 40)}", [[1]]],
    'set operations' => ["SELECT a FROM t UNION ALL #{nested('(SELECT a FROM t UNION ALL ', 'SELECT 2', ')', 60)}", [[1]] * 61 + [[2]]],
    'CASE' => ["SELECT #{nested('CASE WHEN true THEN ', 'a', ' END', 240)} FROM t", [[1]]],
    # A chain at one precedence ends where a chain at another begins, as in the other cores.
    'operator chains' => ["SELECT a#{' * 1' * 200}#{' + 1' * 100} FROM t", [[101]]],
    'calls' => ["SELECT #{nested('abs(', 'a', ')', 240)} FROM t", [[1]]],
    'conditions' => ["SELECT a FROM t WHERE #{nested('(a = 1 AND ', 'true', ')')}", [[1]]],
    'records' => ["SELECT count(*) FROM (SELECT #{nested('ROW(', 'a', ')')} FROM t) d", [[1]]]
  }.freeze

  def run
    database = JedNative.memory
    session = database.session
    database.execute('CREATE TABLE t (a i32 PRIMARY KEY)')
    database.execute('INSERT INTO t VALUES (1)')
    STATEMENTS.each do |name, (sql, expected)|
      { execute: database.execute(sql).rows, query: session.query(sql).to_a }.each do |api, rows|
        rows = rows.map(&:to_a)
        raise "nested #{name} through #{api}: #{rows.inspect}" unless rows == expected
      end
    end
    puts "deep statements: #{STATEMENTS.length} forms"
  end
end

DeepStatementTest.run
