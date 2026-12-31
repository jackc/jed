# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# The host-type registration surface (spec/design/host-types.md §2, §5, §6; extensibility.md
# §4.2.1–§4.2.3): registration errors, host values crossing the host API, and the example
# extensions' registration, which the SQL transcript cannot express.
module NativeHostTypeTests
  module_function

  def assert(condition, message)
    raise message unless condition
  end

  def error(code)
    yield
    raise "expected #{code}, got success"
  rescue JedNative::Error => exception
    assert(exception.sqlstate == code, "expected #{code}, got #{exception.sqlstate}: #{exception.message}")
  end

  def plain_type(name, **options)
    JedNative::HostType.new(name, 'test/host', input: ->(text) { text.b }, output: ->(body) { body.dup.force_encoding('UTF-8') }, **options)
  end

  def registration_errors
    env = JedNative::Environment.new.register_type(plain_type('tagged'))
    error('42710') { env.register_type(plain_type('tagged')) }
    error('42710') { env.register_type(plain_type('text')) }
    error('42602') { env.register_type(plain_type('Bad Name')) }
    error('22023') { env.register_type(plain_type('opaque2', comparable: false, layout: 'int64')) }
    error('42704') { env.register_cast('nope', 'tagged', 'f', :explicit) }
    error('42883') { env.register_cast('text', 'tagged', 'missing_fn', :explicit) }
    error('0A000') { env.register_operator('=', 'missing_fn', 'tagged', 'tagged') }
  end

  def aggregate_registration_errors
    env = JedNative::HostExt.load('layouts', JedNative::Environment.new)
    step = ->(state, _args) { state }
    error('42723') do
      env.register_aggregate(JedNative::HostAggregate.new(name: 'ord_sum', args: ['ord64'], state: 'ord64', result: 'ord64', step: step))
    end
    error('22023') do
      env.register_aggregate(JedNative::HostAggregate.new(name: 'agg_a', args: ['i64'], state: 'ord64', result: 'ord64', step: step))
    end
    error('22023') do
      env.register_aggregate(JedNative::HostAggregate.new(name: 'agg_b', args: ['i64'], state: 'i64', result: 'text', step: step, initial: 0))
    end
    error('42704') do
      env.register_aggregate(JedNative::HostAggregate.new(name: 'agg_c', args: ['nope'], state: 'i64', result: 'i64', step: step, initial: 0))
    end
    error('42723') do
      env.register_aggregate(JedNative::HostAggregate.new(name: 'lower', args: ['i64'], state: 'i64', result: 'i64', step: step, initial: 0))
    end
  end

  def host_values_through_api
    env = JedNative::HostExt.load('inet', JedNative::Environment.new)
    env = JedNative::HostExt.load('layouts', env)
    JedNative.memory(environment: env) do |database|
      db = database.session
      db.execute('CREATE TABLE h (id i32 PRIMARY KEY, a inet, o ord64, f flag)')
      db.execute("INSERT INTO h VALUES (1, '10.0.0.1', '#5', 'yes')")
      row = db.query('SELECT a, o, f FROM h').rows.first
      assert(row.all? { |value| value.is_a?(JedNative::HostValue) }, "host columns read as host values: #{row.inspect}")
      assert(row.map(&:to_s) == ['10.0.0.1', '#5', 'yes'], "host values render by their output: #{row.map(&:to_s).inspect}")
      assert(row[1].int == 5 && row[2].bool == true, 'lanes of the integer and bool classes')
      # A length cuts or pads the output, whether or not a cast to text is registered.
      cast = db.execute('SELECT a::varchar(4), a::char(12), a::char, o::varchar(1), o::char(3), a::varchar FROM h').rows.first.map(&:to_s)
      assert(cast == ['10.0', '10.0.0.1    ', '1', '#', '#5 ', '10.0.0.1/32'], "host values cast to limited strings: #{cast.inspect}")
      # A host value binds as a parameter of its type.
      found = db.query('SELECT id FROM h WHERE o = $1', JedNative::HostValue.int('ord64', 5)).rows
      assert(found == [[1]], "a host value binds by type: #{found.inspect}")
      # A lane kernel and a host aggregate run through the API.
      assert(db.query('SELECT lane_scale(6, 7)').rows == [[42]], 'lane kernel')
      assert(db.query('SELECT ord_sum(o) FROM h').rows.first.first.to_s == '#5', 'host aggregate')
    end
  end

  # The integer class of band64 is the class of i64, so the retyped column's bytes do not change.
  def retyped_exclusion_in_a_file
    env = JedNative::HostExt.load('layouts', JedNative::Environment.new)
    Dir.mktmpdir('ruby-native-host') do |directory|
      path = File.join(directory, 'retype.jed')
      JedNative.create(path, environment: env) do |database|
        db = database.session
        db.execute('CREATE TABLE x (id i32 PRIMARY KEY, v i64)')
        db.execute('ALTER TABLE x ALTER COLUMN v TYPE band64 USING band64(v), ADD EXCLUDE USING gist (v band_eq_ops WITH =)')
        db.execute('INSERT INTO x SELECT i, band64(i) FROM generate_series(1, 300) s(i)')
      end
      JedNative.open(path, environment: env) do |database|
        db = database.session
        error('23P01') { db.execute("INSERT INTO x VALUES (301, '#12')") }
        assert(db.query('SELECT count(*) FROM x').rows == [[300]], 'rows of a retyped column')
      end
    end
  end

  # Host elements have term statistics (statistics.md §4.5), which the file holds and a reopen checks;
  # a value of a jsonb class has no distribution.
  def element_statistics_in_a_file
    env = JedNative::HostExt.load('layouts', JedNative::Environment.new)
    Dir.mktmpdir('ruby-native-host') do |directory|
      path = File.join(directory, 'elements.jed')
      JedNative.create(path, environment: env) do |database|
        db = database.session
        db.execute('CREATE TABLE e (id i32 PRIMARY KEY, os ord64[], ls label[], ds doc[], d doc)')
        db.execute('CREATE INDEX e_ds ON e USING gin (ds)')
        db.execute("INSERT INTO e VALUES (1, '{#1,#2}', ARRAY[repeat('a', 200)::label], ARRAY['{\"a\":1}'::doc], '{\"a\":1}')")
        assert(db.execute('ANALYZE e').cost == 450, 'the terms ANALYZE counted')
      end
      JedNative.open(path, environment: env) do |database|
        db = database.session
        assert(db.query("SELECT id FROM e WHERE ds @> ARRAY['{\"a\":1}'::doc]").rows == [[1]], 'a GIN index over a jsonb class')
        assert(db.query("SELECT id FROM e WHERE os @> ARRAY['#2'::ord64]").rows == [[1]], 'rows of an analyzed table')
      end
    end
  end

  # A function's default is a cast to its parameter's type, and reads as an assignment.
  def parameter_defaults
    JedNative.memory(environment: JedNative::HostExt.load('layouts', JedNative::Environment.new)) do |database|
      db = database.session
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY, n i64)')
      db.execute('INSERT INTO t VALUES (1, 1), (2, 2), (3, 3)')
      db.execute("CREATE FUNCTION before(v anyelement, k i64 DEFAULT 1) RETURNS anyelement WINDOW LANGUAGE internal AS 'jed.example/layouts.lag'")
      costs = ['before(n)', 'before(n, 1)'].map { |call| db.query("SELECT #{call} OVER (ORDER BY id) FROM t").tap(&:rows).cost }
      assert(costs == [21, 18], "the cast of a window argument's default: #{costs}")
      error('42804') { db.execute("CREATE FUNCTION d1(x i64 DEFAULT '1') RETURNS i64 LANGUAGE internal AS 'int64_abs'") }
      error('42723') { db.execute("CREATE AGGREGATE sign(i64) (KERNEL = 'int64_sum')") }
    end
  end

  def run
    registration_errors
    retyped_exclusion_in_a_file
    element_statistics_in_a_file
    parameter_defaults
    aggregate_registration_errors
    host_values_through_api
    puts 'ruby-native host types: registration errors, aggregates, host values through the API passed'
  end
end

NativeHostTypeTests.run
