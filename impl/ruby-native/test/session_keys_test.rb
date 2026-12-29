# frozen_string_literal: true

require_relative '../lib/jed_native'

module NativeSessionKeyTests
  module_function
  def assert(value, message) = (raise(message) unless value)
  def error(code)
    yield
    raise "expected #{code}"
  rescue JedNative::Error => caught
    assert(caught.sqlstate == code, "expected #{code}, got #{caught.sqlstate}")
  end

  def run
    tenant = JedNative::SessionKey.new
    calls = 0
    lazy = JedNative::SessionKey.new { (calls += 1) * 10 }
    environment = JedNative::Environment.new
      .register_function(name: 'tenant', args: [], returns: 'text', volatility: :stable, context: true) do |ctx|
        value, present = tenant.get(ctx)
        present ? value || 'bound nil' : 'absent'
      end
      .register_function(name: 'lazy', args: [], returns: 'i64', volatility: :volatile, context: true) { |ctx| lazy.get(ctx).first }
    read = ->(session, name = 'tenant') { session.query("SELECT #{name}()").rows }
    JedNative.memory(environment: environment) do |core|
      one, two = core.session(bindings: [tenant.bind('one')]), core.session(bindings: [tenant.bind(nil)])
      assert(read.call(one) == [['one']] && read.call(two) == [['bound nil']], 'bindings are private to a session')
      assert(read.call(core.session) == [['absent']], 'an unbound key is absent, not nil')
      statement = one.prepare('SELECT tenant()')
      assert([one, two].map { |s| s.query_prepared(statement).rows } == [[['one']], [['bound nil']]], 'a statement holds no store')

      assert(calls.zero?, 'an initializer waits for the first read')
      one.begin
      assert(read.call(one, 'lazy') == [[10]] && read.call(two, 'lazy') == [[20]], 'one initialization per session')
      one.rollback
      assert(read.call(one, 'lazy') == [[10]] && calls == 2, 'an initialized value survives rollback')
      bound = core.session(bindings: [lazy.bind(7)])
      assert(read.call(bound, 'lazy') == [[7]] && calls == 2, 'a binding wins over the initializer')

      error('22023') { core.session(bindings: ['tenant']) }
      error('22023') { core.session(bindings: [tenant.bind(1), tenant.bind(2)]) }
      error('0A000') { tenant.get(one.engine) }
    end
    puts 'ruby-native session keys: bindings, initializers, statements and errors passed'
  end
end
NativeSessionKeyTests.run
