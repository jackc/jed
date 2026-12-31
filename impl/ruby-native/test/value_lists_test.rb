# frozen_string_literal: true

require_relative '../lib/jed_native'

# The corpus pins what IN and = ANY answer and cost. This test pins that a long list is looked up as a whole,
# and that it charges as its comparisons do one by one wherever a ceiling falls.
module NativeValueListsTests
  module_function

  # Lists read node by node while `apart` is set.
  module Apart
    class << self
      attr_accessor :apart
    end
    def of(expression) = Apart.apart ? false : super
    def any?(expression) = !Apart.apart && super
  end
  JedNative::ValueList.singleton_class.prepend(Apart)

  module Lookups
    TALLY = Hash.new(0)
    def column_lookup(expression) = super.tap { |lookup| TALLY[lookup.class] += 1 }
    def value_members(expression) = super.tap { TALLY[:members] += 1 }
  end
  JedNative::Engine.prepend(Lookups)

  def assert(value, message) = (raise(message) unless value)

  def outcome(database, sql, params, options, limit)
    session = database.session
    options.each { |name, value| session.engine.instance_variable_set(name, value) }
    session.max_cost = limit if limit
    rows = []
    result = begin
      cursor = session.query(sql, *params)
      cursor.each { |row| rows << row.to_a }
      [cursor.cost, rows.sort_by(&:to_s)]
    rescue JedNative::Error => error
      [error.sqlstate]
    end
    [*result, session.lifetime_cost]
  ensure
    session&.close
  end

  LISTS = {
    'k IN (%s)' => (1..40).map { |value| value * 3 % 50 },
    'k NOT IN (%s)' => (5..30).to_a,
    'm IN (%s)' => [7, 7, 9, 10**12, 3, 1, 2, 5, 6, 0],
    'k IN (%s, NULL)' => (1..20).to_a,
    'k NOT IN (%s, NULL)' => (1..20).to_a,
    'u IN (%s)' => (1..20).map { |value| format('00000000-0000-4000-8000-%012x', value) },
    's IN (%s)' => (1..20).map { |value| "s#{value}" },
    'id > 20 AND (k IN (%s) OR m = 3)' => (1..30).to_a
  }.freeze

  def run
    JedNative.memory do |database|
      session = database.session
      session.execute('CREATE TABLE t (id i32 PRIMARY KEY, k i32, m i64, s text, u uuid)')
      values = (1..400).map do |id|
        k = id % 11 == 0 ? 'NULL' : id * 7 % 60
        "(#{id}, #{k}, #{id % 13}, 's#{id % 40}', #{id % 9 == 0 ? 'NULL' : "'#{format('00000000-0000-4000-8000-%012x', id % 50)}'"})"
      end
      session.execute("INSERT INTO t VALUES #{values.join(', ')}")
      session.close
      LISTS.each do |condition, list|
        written = list.map { |value| value.is_a?(String) ? "'#{value}'" : value }.join(', ')
        numbered = list.each_index.map { |index| "$#{index + 1}" }.join(', ')
        [[format(condition, written), []], [format(condition, numbered), list]].each { |where, params| same(database, where, params) }
        next if condition.include?('NULL') || !condition.match?(/\A[kms] IN/)
        column = condition[0]
        array = "ARRAY[#{written}]::#{{ 'k' => 'i32', 'm' => 'i64', 's' => 'text' }[column]}[]"
        same(database, "#{column} = ANY(#{array})", [])
      end
      Lookups::TALLY.clear
      outcome(database, 'SELECT count(*) FROM t WHERE k IN (1, 2, 3, 4, 5, 6, 7, 8, 9)', [], { :@native_compilation_immediate => true }, nil)
      assert(Lookups::TALLY[JedNative::ColumnLookups::ListedValues] == 1, "a column program tested IN with #{Lookups::TALLY}")
      # An array of strings is cast whatever parameters stand beside it.
      cast = outcome(database, "SELECT count(*) FROM t WHERE m = $1 AND k = ANY(ARRAY['7', '14', '21']::i64[])", [3], {}, nil)
      assert(cast[1] == [[2]], "an array of strings beside a parameter gave #{cast}")
      # More values than one stack has room for.
      long = outcome(database, "SELECT count(*) FROM t WHERE id IN (#{(100..5000).to_a.join(', ')}) AND s <> 'x'", [], {}, nil)
      assert(long[1] == [[301]], "a list of 4901 values found #{long[1]}")
    end
  end

  def same(database, where, params)
    ["SELECT id FROM t WHERE #{where}", "SELECT count(*), sum(id) FROM t WHERE #{where}", "SELECT id, #{where} FROM t"].each do |sql|
      [{ :@native_compilation_disabled => true }, { :@native_compilation_immediate => true }].each do |options|
        Apart.apart = true
        # Another text, since a statement keeps how its nodes are evaluated.
        apart = "#{sql} "
        expected = outcome(database, apart, params, options, nil)
        limits = [expected[0], expected[0] + 1, expected[0] / 3, 700]
        limited = limits.map { |limit| outcome(database, apart, params, options, limit) }
        Apart.apart = false
        Lookups::TALLY.clear
        actual = outcome(database, sql, params, options, nil)
        assert(actual == expected, "#{sql}: #{actual.inspect[0, 300]} is not #{expected.inspect[0, 300]}")
        # Text costs by its length, and a comparison with NULL is folded away.
        assert(where.match?(/\As|NULL/) || Lookups::TALLY[:members].positive?, "#{sql} was not looked up")
        limits.zip(limited) { |limit, outcome| assert(outcome(database, sql, params, options, limit) == outcome, "#{sql} differs with a ceiling of #{limit}") }
      end
    end
  end
end

NativeValueListsTests.run
puts 'ruby-native value lists: rows, charges and ceilings passed'
