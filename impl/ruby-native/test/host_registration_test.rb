# frozen_string_literal: true

require_relative '../lib/jed_native'

# What the corpus cannot say about registering operators, aggregates, set and window functions, and
# prepare hooks (extensibility.md §4.2.3, §4.2.8 to §4.2.11, builtin-registration.md §3).
module NativeHostRegistrationTests
  module_function

  STEP = ->(state, _args) { state }
  FINAL = ->(state, *) { state }

  def equal(got, want, message)
    raise "#{message}: got #{got.inspect}, want #{want.inspect}" unless got == want
  end

  # The SQLSTATE that the block raises, or nil.
  def state
    yield
    nil
  rescue JedNative::Error => error
    error.sqlstate
  end

  def empty = JedNative::Environment.new
  def function(env, name, args, returns, **options, &kernel) = env.register_function(name: name, args: args, returns: returns, **options, &(kernel || ->(*) { true }))
  def rows(db, sql) = db.query(sql).rows

  def cost(db, sql)
    result = db.query(sql)
    result.rows
    result.cost
  end

  def run
    operators
    aggregates
    ordered_sets
    sets_and_windows
    prepare_hooks
    kernel_functions
    set_results
    puts 'ruby-native host registration: operators, aggregates, sets, hooks and kernels passed'
  end

  # A link needs its partner first, and the partner is then linked back.
  def operators
    env = { 'ti' => [%w[text i64], 'boolean'], 'it' => [%w[i64 text], 'boolean'], 'tt' => [%w[text text], 'boolean'],
            'int' => [%w[text i64], 'i64'] }.inject(empty) { |built, (name, (args, returns))| function(built, name, args, returns) }
    [['##', 'ti', 'text', 'i64', { commutator: '##' }, '42883'], ['##', 'ti', 'text', 'i64', {}, nil],
     ['##', 'it', 'i64', 'text', { commutator: '##' }, nil], ['##', 'tt', 'text', 'text', { commutator: '##' }, nil],
     ['#@#', 'it', 'i64', 'text', { commutator: '##' }, '42P13'], ['#@#', 'ti', 'text', 'i64', { restrict: :matching }, nil],
     ['#!#', 'ti', 'text', 'i64', { negator: '#!#' }, '42P13'], ['#!#', 'ti', 'text', 'i64', { negator: '#?#' }, '42883'],
     ['#!#', 'ti', 'text', 'i64', { negator: '#@#' }, nil], ['#?#', 'ti', 'text', 'i64', { negator: '#@#' }, '42P13'],
     ['#%#', 'int', 'text', 'i64', { negator: '##' }, '42P13'], ['#%#', 'int', 'text', 'i64', { restrict: :matching }, '42P13'],
     ['#%#', 'ti', 'text', 'i64', { restrict: :nope }, '22023']].each do |symbol, name, left, right, options, wanted|
      got = state { env = env.register_operator(symbol, name, left, right, **options) }
      equal(got, wanted, "#{left} #{symbol} #{right} #{options}")
    end
    links = { ['##', 'text', 'i64'] => ['##', nil], ['##', 'text', 'text'] => ['##', nil], ['#@#', 'text', 'i64'] => [nil, '#!#'], ['#!#', 'text', 'i64'] => [nil, '#@#'] }
    links.each do |(symbol, left, right), wanted|
      operator = env.host.operators_for(symbol).find { |entry| [entry.left, entry.right] == [left, right] }
      equal([operator.commutator, operator.negator], wanted, "links of #{left} #{symbol} #{right}")
    end
  end

  def aggregate(name, args, state, result, **options)
    JedNative::HostAggregate.new(name: name, args: args, state: state, result: result, **{ step: STEP }.merge(options))
  end

  def register(*args, **options) = state { empty.register_aggregate(aggregate(*args, **options)) }

  def aggregates
    moving = { state: 'i64', step: STEP, inverse: STEP }
    { '42704' => [[%w[nope], 'i64', 'i64', {}], [%w[i64], 'nope', 'i64', {}], [%w[i64], 'i64', 'nope', { final: FINAL }],
                  [%w[i64], 'i64', 'i64', { moving: moving.merge(state: 'nope') }]],
      '42P13' => [[%w[i64], 'i64', 'anyelement', { final: FINAL }], [%w[i64], 'anyarray', 'i64', { final: FINAL }]],
      '22023' => [[%w[i64], 'i64', 'i64', { cost: -1 }], [[], 'i64', 'i64', {}], [%w[i64], 'i64', 'text', {}], [%w[i32], 'i64', 'i64', {}],
                  [%w[i64], 'i64', 'i64', { initial: 'x' }], [%w[i64], 'i64', 'i64', { moving: { state: 'i64', step: STEP } }],
                  [%w[i64], 'i64', 'i64', { moving: moving.merge(initial: 'x') }], [%w[interval], 'interval', 'interval', { step: nil, lane_step: STEP }]],
      nil => [[[], 'i64', 'i64', { initial: 0 }], [%w[i32], 'i64', 'i64', { strict: false }],
              [%w[anycompatible], 'anycompatiblearray', 'anycompatiblearray', { strict: false }],
              [%w[i64], 'i64', 'i64', { moving: moving, keeps_inputs: true }]] }.each do |code, cases|
      cases.each { |args, held, result, options| equal(register('a', args, held, result, **options), code, "a(#{args.join(', ')}) #{options.keys}") }
    end
    %w[abs row_number percentile_cont generate_series].each { |name| equal(register(name, %w[i64], 'i64', 'i64'), '42723', name) }
    equal(register('sum', %w[text], 'text', 'text'), nil, 'an overload of a built-in aggregate')
  end

  def ordered_sets
    ordered = ->(name, direct, keys, **options) { register(name, direct + keys, 'i64', 'i64', direct: direct.length, **options) }
    equal(ordered['a', %w[i64], [], initial: 0], '22023', 'no key')
    equal(ordered['a', %w[text], %w[i64], hypothetical: true], '42P13', 'hypothetical types')
    equal(ordered['a', %w[text i64], %w[i64], initial: 0, hypothetical: true, final: FINAL], nil, 'hypothetical with a leading argument')
    equal(ordered['sum', [], %w[i64]], '42723', 'an ordered-set sum')
    trace = aggregate('trace', %w[text i64 i64 text], 'text', 'text', direct: 2, initial: '',
                      step: ->(held, (x, s)) { "#{held}#{',' unless held.empty?}#{x}#{s}" }, final: ->(held, label, group) { "#{label}#{group}:#{held}" })
    JedNative.memory(environment: empty.register_aggregate(trace)) do |db|
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY, g i32, x i64, s text)')
      db.execute("INSERT INTO t VALUES (1, 1, 2, 'a'), (2, 1, 1, 'b'), (3, 1, 2, 'c'), (4, 2, 7, 'd')")
      equal(rows(db, "SELECT trace('p', g) WITHIN GROUP (ORDER BY x DESC, s DESC) FROM t GROUP BY g ORDER BY g").flatten.map(&:to_s), ['p1:2c,2a,1b', 'p2:7d'], 'keys reach the step in order')
      equal(rows(db, 'SELECT trace(NULL, 1) WITHIN GROUP (ORDER BY x, s) FROM t'), [[nil]], 'a strict final function')
    end
  end

  def sets_and_windows
    set = ->(env, name, args, **options) { env.register_set(name, args: args, **options) { |*| } }
    { '22023' => [%w[i64], { returns: 'i64', rows: 0 }], '42704' => [%w[i64], { returns: 'record', columns: [%w[a nosuch]] }],
      '0A000' => [%w[anyelement], { returns: 'record', columns: [%w[a anyelement]] }],
      '42P13' => [%w[i64], { returns: 'record', columns: [%w[a i64], %w[a text]] }] }.each do |code, (args, options)|
      equal(state { set[empty, 's', args, **options] }, code, "set #{options}")
    end
    env = set[empty, 's', %w[i64], returns: 'i64']
    equal(state { function(env, 's', %w[text], 'text') }, '42723', 'a scalar function of a set name')
    set[env, 's', %w[text], returns: 'text']
    window = ->(name, **options) { empty.register_window(name, args: [], returns: 'i64', **options, &:position) }
    equal(state { window['abs'] }, '42723', 'a window function of a scalar name')
    equal(state { window['w', prepare: ->(_) {}] }, '0A000', 'a window function with a hook')
  end

  def prepare_hooks
    runs, seen = 0, nil
    note = lambda do |ctx|
      runs += 1
      seen = (0...ctx.argument_count).map { |index| ctx.constant(index).then { |constant, known| known ? constant.to_s : '?' } }
    end
    charge = lambda do |ctx|
      pattern, known = ctx.constant(0)
      next unless known
      ctx.charge(50)
      raise JedNative::Error.new('22023', 'bad constant') if pattern.to_s == 'bad'
    end
    env = function(empty, 'noted', %w[text i32 i64], 'boolean', defaults: [9], context: true, prepare: note)
    env = function(env, 'hooked', %w[text i32], 'boolean', context: true, prepare: charge)
    env = function(env, 'plain', %w[text i32], 'boolean', context: true)
    env = function(env, 'clocked', %w[i64], 'boolean', context: true, volatility: :volatile, prepare: ->(ctx) { ctx.transaction_time })
    JedNative.memory(environment: env) do |db|
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      db.execute('INSERT INTO t VALUES (1), (2), (3)')
      rows(db, "SELECT noted('a'::text, id) FROM t")
      equal([runs, seen], [1, %w[a ? 9]], 'one run for a call')
      plain = cost(db, "SELECT plain('k', id) FROM t")
      equal(cost(db, "SELECT hooked('k', id) FROM t"), plain + 50, 'the hook charges once')
      equal(rows(db, "SELECT hooked('bad', id) FROM t WHERE id > 5"), [], 'a call that no row reaches')
      equal(state { rows(db, "SELECT hooked('bad', id) FROM t") }, '22023', 'the failure of a hook')
      equal(state { rows(db, 'SELECT clocked(1)') }, '0A000', 'the clock in a hook')
    end
    money = empty.register_type(JedNative::HostType.new('money', 'test/money', input: ->(text) { text }, output: ->(body) { body }))
    money = function(money, 'money_text', %w[money], 'text', prepare: note)
    equal(state { money.register_cast('money', 'text', 'money_text') }, '0A000', 'a cast function with a hook')
  end

  # A registration over an engine kernel has the kernel's facts and computes as the built-in does.
  def kernel_functions
    kernel = ->(args, returns, name, **options) { empty.register_kernel_function('f', args, returns, name, **options) }
    { '42883' => [%w[i64], 'i64', 'nope', {}], '22023' => [%w[i64], 'i64', 'int64_add', {}] }.each do |code, (args, returns, name, options)|
      equal(state { kernel[args, returns, name, **options] }, code, "kernel #{name}")
    end
    equal(state { kernel[%w[text i64], 'i64', 'int64_add'] }, '22023', 'a type the kernel does not take')
    equal(state { kernel[%w[i64 i64], 'i64', 'int64_add', cost: 7] }, '22023', 'a fact that the kernel decides')
    env = kernel[%w[i64 i64], 'i64', 'int64_add', component_id: 'test/f']
    JedNative.memory(environment: env) do |db|
      equal(rows(db, 'SELECT f(2, 3)'), [[5]], 'an engine kernel')
      equal(state { rows(db, 'SELECT f(9223372036854775807, 1)') }, '22003', 'the kernel checks its range')
    end
  end

  # A row's values are checked against the call's types, and a hook sees only constants.
  def set_results
    hook_runs = 0
    split = ->(ctx) { ctx.constant(1).then { |separator, known| known && (hook_runs += 1) && separator.to_s } }
    env = empty.register_set('twice', args: %w[anyelement], returns: 'anyelement') { |args, &emit| 2.times { emit.call(args) } }
    env = env.register_set('wrong', args: %w[i64], returns: 'text') { |args, &emit| emit.call(args) }
    env = env.register_set('pieces', args: %w[text text], returns: 'text', prepare: split) do |(text, separator), _, prepared, &emit|
      text.split(prepared || separator).each { |piece| emit.call([piece]) }
    end
    JedNative.memory(environment: env) do |db|
      equal(rows(db, 'SELECT * FROM twice(2.5::f32)'), [[2.5], [2.5]], 'an f32 row')
      equal(state { rows(db, 'SELECT * FROM wrong(1)') }, '22000', 'a value of another type')
      equal(rows(db, "SELECT v.x, p FROM (VALUES ('a-b'), ('c')) v(x), pieces(v.x, '-') p").length, 3, 'a correlated call')
      equal(hook_runs, 1, 'a correlated call runs its hook once')
      rows(db, "SELECT * FROM pieces('a-b', '-' || '')")
      equal(hook_runs, 1, 'an expression is not a constant')
    end
  end
end
NativeHostRegistrationTests.run
