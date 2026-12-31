# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# WHERE over jsonb columns. The corpus pins what the operators answer. This test pins that a scan which
# calls the evaluator for them answers as one that takes row after row, wherever a limit falls.
module NativeJsonFilterTests
  module_function

  FILTERS = ["j ->> 'a' = $1", "j -> 'a' ->> 'b' = $1", "j #>> '{b,0}' IS NOT NULL AND id > 3", "j ->> 'a' > $1 OR j ->> 0 = $1", "j @> $2::jsonb", "$2::jsonb <@ j AND id < 90",
             "'{\"a\": 1, \"b\": [1, 2]}' @> j", "j ? $1", "(j ->> 'a')::numeric > 1", "id < 60 AND jsonb_typeof(j -> 'b') = 'array'", "(j -> 'b')::text = '[1, 2]'", "k ->> 'a' = $1"].freeze
  PARAMETERS = [['x', '{"a": 1}'], ['1', '{"b": [2]}'], [nil, nil], ['a', '{}']].freeze
  DOCUMENTS = ['{"a": 1, "b": [1, 2]}', '{"a": 2.50}', '{"a": {"b": "x", "c": [12345678901234567890]}}', '["x", null, {"a": 1}]', '"a"', 'null', '{}', '{"b": [], "a": null}', '{"a": "3"}'].freeze

  # Counts the calls that programs make of the evaluator.
  module Calls
    class << self
      attr_accessor :count
    end

    def evaluate_apart(...)
      Calls.count += 1
      super
    end
  end
  JedNative::Engine.prepend(Calls)

  def fill(database)
    session = database.session
    session.execute('CREATE TABLE t (id i32 PRIMARY KEY, j jsonb, k json)')
    rows = (1..150).map { |id| "(#{id}, #{id % 11 == 0 ? 'NULL' : "'#{DOCUMENTS[id % DOCUMENTS.length]}'"}, '#{DOCUMENTS[id * 7 % DOCUMENTS.length]}')" }
    session.execute("INSERT INTO t VALUES #{rows.join(', ')}")
    session.close
  end

  def outcome(session, statement, params, limits = {})
    limits.each { |name, value| session.public_send("#{name}=", value) }
    before = session.lifetime_cost
    cursor = session.query_prepared(statement, *params)
    [cursor.rows.map { |row| row.to_a.map(&:to_s) }, cursor.cost]
  rescue JedNative::Error => error
    [error.sqlstate, error.message, (session.lifetime_cost - before if error.sqlstate == '54P01')]
  ensure
    limits.each_key { |name| session.public_send("#{name}=", 0) }
  end

  def check(database)
    programs, rows = database.session, database.session
    rows.engine.instance_variable_set(:@native_compilation_disabled, true)
    programs.engine.instance_variable_set(:@native_compilation_immediate, true)
    Calls.count = 0
    FILTERS.each do |filter|
      sql = "SELECT id, j FROM t WHERE #{filter}"
      # Parameters are numbered from one.
      sql = sql.gsub('$2', '$1') if (second = sql.include?('$2') && !sql.include?('$1'))
      statements = [programs, rows].map { |session| [session, session.prepare(sql)] }
      PARAMETERS.each do |pair|
        params = second ? pair.last(1) : pair.first(sql.scan(/\$\d/).uniq.length)
        expected = outcome(*statements[1], params)
        random = Random.new(filter.sum)
        cost = expected.last.to_i
        limits = [{}, *[cost - 1, cost, cost + 1, 1 + random.rand(cost + 1)].select(&:positive?).map { |ceiling| { max_cost: ceiling } }]
        limits += [1 << 30, *Array.new(6) { 200 + random.rand(60_000) }].flat_map { |bytes| [{ max_query_memory_bytes: bytes }, { max_query_memory_bytes: bytes, max_cost: cost + 1 }] }
        limits.each do |chosen|
          answers = statements.map { |session, statement| outcome(session, statement, params, chosen) }
          raise "#{sql} #{params} under #{chosen}: #{answers.map { |answer| answer.inspect[0, 300] }.join(' and ')}" unless answers.uniq.length == 1
        end
      end
    end
    raise 'no scan called the evaluator' unless Calls.count.positive?
  ensure
    programs&.close
    rows&.close
  end

  def run
    JedNative.memory do |database|
      fill(database)
      check(database)
    end
    Dir.mktmpdir('jed-json-filters-') do |directory|
      path = File.join(directory, 'filters.jed')
      JedNative.create(path) { |database| fill(database) }
      JedNative.open(path) { |database| check(database) }
    end
    puts 'ruby-native JSON filters: scans that call the evaluator, by row, and under limits passed'
  end
end

NativeJsonFilterTests.run
