# frozen_string_literal: true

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
      # A host value binds as a parameter of its type.
      found = db.query('SELECT id FROM h WHERE o = $1', JedNative::HostValue.int('ord64', 5)).rows
      assert(found == [[1]], "a host value binds by type: #{found.inspect}")
      # A lane kernel and a host aggregate run through the API.
      assert(db.query('SELECT lane_scale(6, 7)').rows == [[42]], 'lane kernel')
      assert(db.query('SELECT ord_sum(o) FROM h').rows.first.first.to_s == '#5', 'host aggregate')
    end
  end

  def run
    registration_errors
    aggregate_registration_errors
    host_values_through_api
    puts 'ruby-native host types: registration errors, aggregates, host values through the API passed'
  end
end

NativeHostTypeTests.run
