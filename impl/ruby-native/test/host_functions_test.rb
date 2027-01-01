# frozen_string_literal: true

require_relative '../lib/jed_native'
require 'tmpdir'
module NativeHostFunctionTests
  module_function
  def assert(value, message) = (raise(message) unless value)
  def error(code)
    yield
    raise "expected #{code}"
  rescue JedNative::Error => caught
    assert(caught.sqlstate == code, "expected #{code}, got #{caught.sqlstate}: #{caught.message}")
  end
  def environment(version = 1)
    JedNative::Environment.new.register_function(name: 'twice', args: ['i64'], returns: 'i64',
      volatility: :immutable, cost: 3, component_id: 'test/twice', semantic_version: version) { |value| value * 2 }
  end
  def run
    calls = []
    base = environment
    env = base.register_function(name: 'greet', args: ['text'], returns: 'text') { |text| calls << text; text.upcase }
    env = env.register_function(name: 'twice', args: ['text'], returns: 'text') { |text| text + text }
    env = env.register_function(name: 'abs', args: ['i64'], returns: 'i64') { |_value| 99 }
    error('42723') { env.register_function(name: 'twice', args: ['i64'], returns: 'text') { 'x' } }
    error('42704') { env.register_function(name: 'bad', args: ['missing[]'], returns: 'i64') { 1 } }
    error('22023') { env.register_function(name: 'bad', args: [], returns: 'i64', cost: -1) { 1 } }
    JedNative.memory(environment: env) do |core|
      s = core.session
      assert(s.execute("select twice(3),twice('a'),abs(-4)").rows == [[6,'aa',4]], 'signature overload and built-in priority')
      # An immutable call of constants folds at plan time and charges nothing (planner.md §3.7);
      # over a column it charges its declared cost per call.
      assert(s.execute('select twice(3)').cost == 1, 'folded immutable call charges only the row produced')
      column = 'from (values (3::i64)) v(x)'
      assert(s.execute("select twice(x) #{column}").cost - s.execute("select x #{column}").cost == 3, 'declared call cost per call')
      assert(s.execute("select greet(NULL::text)").rows == [[nil]] && calls.empty?, 'strict NULL skips host kernel')
      assert(s.execute('select greet($1)', 'hello').rows == [['HELLO']], 'host signature infers parameter type')
      assert(s.execute('select twice(3::i32)').rows == [[6]], 'host i64 slot admits a coerced i32 argument')
      s.max_cost = 3
      error('54P01') { s.execute("select twice(x) #{column}") }
      s.max_cost = 0
      s.execute('create table t(x i64 default twice(4), check(twice(x)>0))')
      s.execute('insert into t default values')
      assert(s.execute('select x from t').rows == [[8]], 'host default and check')
      error('42P17') { s.execute("create table bad(x text check(greet(x) <> ''))") }
      error('42P17') { s.execute('create index bad_ix on t(greet(x::text))') }
    end
    # The argument-coercion pass ranks host overloads by exact-type costs (arg-coercion.md §4.1).
    seen = []
    coerced = JedNative::Environment.new
      .register_function(name: 'near', args: ['i32'], returns: 'text') { |_v| 'i32' }
      .register_function(name: 'near', args: ['i64'], returns: 'text') { |_v| 'i64' }
      .register_function(name: 'narrow', args: ['i16'], returns: 'text') { |_v| 'i16' }
      .register_function(name: 'narrow', args: ['i32'], returns: 'text') { |_v| 'i32' }
      .register_function(name: 'band', args: ['i64'], returns: 'text') { |_v| 'i64' }
      .register_function(name: 'band', args: ['decimal'], returns: 'text') { |_v| 'decimal' }
      .register_function(name: 'flt', args: ['f64'], returns: 'f64') { |v| seen << v; v }
      .register_function(name: 'dec', args: ['decimal'], returns: 'text') { |v| v.class.name.split('::').last }
      .register_function(name: 'sqrt', args: ['i32'], returns: 'text') { |_v| 'host' }
      .register_function(name: 'sin', args: ['f64'], returns: 'text') { |_v| 'host' }
      .register_function(name: 'tie', args: ['i32', 'i64'], returns: 'text') { |*_v| 'a' }
      .register_function(name: 'tie', args: ['i64', 'i32'], returns: 'text') { |*_v| 'b' }
      .register_function(name: 'bdec', args: ['decimal'], returns: 'text', batch_kernel: ->(columns, out) { columns[0].each { |v| out << v.class.name.split('::').last } })
    JedNative.memory(environment: coerced) do |core|
      core.execute('create table c(id i64 primary key, s i16, i i32)')
      core.execute('insert into c values(1, 2, 3)')
      assert(core.execute('select near(s) from c').rows == [['i32']], 'nearer host widening wins')
      assert(core.execute('select narrow(5)').rows == [['i32']], 'integer constant prefers i32 over i16')
      error('42883') { core.execute('select narrow(3000000000)') }
      assert(core.execute('select band(s) from c').rows == [['i64']], 'tower widening beats decimal')
      assert(core.execute('select flt(2)').rows == [[2.0]] && seen == [2.0], 'numeric constant enters a host f64 slot')
      assert(core.execute('select flt(i) from c').rows == [[3.0]] && seen.last.is_a?(Float), 'typed integer converts into a host f64 slot')
      assert(core.execute('select dec(i) from c').rows == [['Decimal']], 'host decimal slot receives a converted integer')
      assert(core.execute('select sqrt(s) from c').rows == [['host']], 'cheaper host coercion beats built-in decimal')
      assert(core.execute('select sqrt(i) from c').rows == [['host']], 'exact host signature')
      assert(core.execute('select sin(0)').rows == [[0.0]], 'built-in wins a coercion tie')
      error('42725') { core.execute('select tie(s, s) from c') }
      assert(core.execute('select bdec(i) from c').rows == [['Decimal']], 'batch kernel receives a converted integer')
    end
    bad = base.register_function(name: 'badkind', args: [], returns: 'i64') { 'wrong' }
              .register_function(name: 'badwidth', args: [], returns: 'i16') { 1 << 20 }
              .register_function(name: 'batch', args: ['i64'], returns: 'i64', batch_kernel: ->(columns, out) { columns[0].each { |v| out << v + 1 } })
              .register_function(name: 'badbatch', args: ['i64'], returns: 'i64', batch_kernel: ->(_columns, _out) {})
    JedNative.memory(environment: bad) do |core|
      error('22000') { core.execute('select badkind()') }
      error('22003') { core.execute('select badwidth()') }
      error('22000') { core.execute('select badbatch(1)') }
      assert(core.execute('select batch(9)').rows == [[10]], 'column-in batch ABI')
    end
    Dir.mktmpdir('ruby-host-functions') do |directory|
      path = File.join(directory, 'database.jed')
      core = JedNative.create(path, environment: base)
      core.execute_script('create table t(id i64 primary key,v i64 default twice(1), check(twice(v)>0)); insert into t values(1,3); create index t_twice on t(twice(v))')
      core.close
      core = JedNative.open(path, environment: base)
      assert(core.execute('select id from t where twice(v)=6').rows == [[1]], 'matching registry reopens expression index')
      core.close
      core = JedNative.open(path, environment: environment(2))
      assert(core.execute('select id from t').rows == [[1]], 'stale dependency does not prevent reads')
      error('XX002') { core.execute('insert into t values(2,4)') }
      core.execute('reindex index t_twice')
      error('XX002') { core.execute('update t set v=4') }
      core.execute('alter table t drop constraint t_v_check, add constraint fresh check(twice(v)>0)')
      core.execute('insert into t values(2,4)')
      core.close
      core = JedNative.open(path)
      assert(core.execute('select id from t order by id').rows == [[1],[2]], 'missing extension leaves heap readable')
      error('42883') { core.execute('delete from t where id=2') }
      core.execute('drop index t_twice')
      core.execute('delete from t where id=2')
      error('42883') { core.execute('insert into t values(3,5)') }
      core.close
    end
    # The SQL column and the callback's own version stay fixed. Only the
    # concrete type of the callback's result or argument changes on reopen.
    Dir.mktmpdir('ruby-host-signatures') do |directory|
      calls = []
      env_for = lambda do |version|
        type = JedNative::HostType.new('token', 'test/token', version: version, layout: 'int64',
          input: ->(text) { calls << text; Integer(text) }, output: ->(lane) { lane.to_s })
        JedNative::Environment.new.register_type(type)
          .register_function(name: 'wrap_id', args: ['i64'], returns: 'token', volatility: :immutable,
                             component_id: 'test/wrap') { |id| type.value(id + version) }
          .register_function(name: 'token_ok', args: ['token'], returns: 'boolean', volatility: :immutable,
                             component_id: 'test/check') { |v| v.int > 0 }
      end
      path = File.join(directory, 'database.jed')
      core = JedNative.create(path, environment: env_for.call(1))
      core.execute_script("create table r(id i64 primary key); insert into r values(1); create index idx on r(wrap_id(id));
                           create table a(id i64 primary key, check(token_ok('7')))")
      core.close
      changed = env_for.call(2)
      core = JedNative.open(path, environment: changed)
      calls.clear
      error('XX002') { core.execute('insert into a values(1)') }
      assert(calls.empty?, 'stale argument must be rejected before input')
      error('XX002') { core.execute('insert into r values(2)') }
      assert(core.execute("select id from r where wrap_id(id) = '3'::token").rows == [[1]], 'stale result skips index')
      core.execute('reindex index idx')
      core.execute('insert into r values(2)')
      core.close
      core = JedNative.open(path, environment: changed)
      core.execute('insert into r values(3)')
      assert(core.execute('select count(*) from r').rows == [[3]], 'rebuilt signature survives reopen')
      core.close
    end
    Dir.mktmpdir('ruby-host-schema') do |directory|
      path = File.join(directory, 'database.jed')
      env = base.register_function(name: 'lim', args: ['i32'], returns: 'i32', component_id: 'test/lim32') { |v| v }
                .register_function(name: 'lim', args: ['i64'], returns: 'i64', component_id: 'test/lim64') { |v| v }
      core = JedNative.create(path, environment: env)
      core.execute_script('create table p(id i64 primary key); insert into p values(1); create table child(id i64 primary key,pid i64 references p on delete cascade,v i64,check(twice(v)>0)); insert into child values(1,1,2); create table t(id i64 primary key,v i32,check(lim(v)<100)); insert into t values(1,3); create table d(id i64 primary key,v i64 default twice(2));')
      core.close
      changed = environment(2).register_function(name: 'lim', args: ['i64'], returns: 'i64', component_id: 'test/lim64') { |v| v }
      core = JedNative.open(path, environment: changed)
      core.execute('alter table child rename column v to value')
      core.execute('alter table child add constraint positive check(value>0)')
      core.execute('delete from p')
      core.execute('alter table t alter column v type i64')
      core.execute('insert into t values(2,4)')
      error('23514') { core.execute('insert into t values(3,100)') }
      core.close
      core = JedNative.open(path)
      core.execute('insert into d values(1,5)')
      error('42883') { core.execute('insert into d(id) select 2 where false') }
      error('42883') { core.execute('update d set v=default where false') }
      core.execute('delete from d')
      core.close
    end
    folded_calls
    puts 'ruby-native host functions: strict registry, overloads, metering, batch ABI and persisted identity gates passed'
  end

  # A fold calls a host function inside its compiled loop. It answers, charges and fails as the row lanes do,
  # whatever the function raises, and calls a volatile one once for each row.
  def folded_calls
    calls = 0
    env = JedNative::Environment.new
    { 'plain' => :immutable, 'own' => :stable, 'wide' => :immutable, 'drawn' => :volatile }.each do |name, volatility|
      env = env.register_function(name: name, args: ['i32'], returns: 'i32', cost: 3, volatility: volatility) do |value|
        calls += 1
        next value unless value == 700
        raise 'plain failure' if name == 'plain'
        raise JedNative::Error.new('22023', 'own failure') if name == 'own'
        name == 'wide' ? 1 << 40 : value
      end
    end
    core = JedNative.memory(environment: env)
    core.execute('CREATE TABLE numbers (id i32 PRIMARY KEY)')
    core.execute('INSERT INTO numbers SELECT g FROM generate_series(1, 1000) g')
    outcome = lambda do |disabled, sql, ceiling|
      session = core.session(max_cost: ceiling)
      session.engine.instance_variable_set(:@native_compilation_disabled, disabled)
      session.engine.instance_variable_set(:@native_compilation_immediate, !disabled)
      result = begin
        session.query(sql).rows
      rescue JedNative::Error => error
        error.sqlstate
      rescue RuntimeError => error
        error.message
      end
      [result, session.lifetime_cost]
    end
    %w[plain own wide drawn].product(['', ' WHERE id < 700', ' WHERE id > 600'], [0, 1500, 4000]) do |name, where, ceiling|
      sql = "SELECT sum(#{name}(id)), count(*) FILTER (WHERE #{name}(id) > 5) FROM numbers#{where}"
      calls = 0
      by_row = outcome[true, sql, ceiling]
      made, calls = calls, 0
      assert(outcome[false, sql, ceiling] == by_row, "#{sql} under #{ceiling}")
      assert(calls == made, 'calls of a volatile function') if name == 'drawn'
    end
    core.close
  end
end
NativeHostFunctionTests.run
