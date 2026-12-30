# frozen_string_literal: true

require_relative '../lib/jed_native'
require 'tmpdir'

# What the corpus cannot say about host calls (extensibility.md §4.2, builtin-registration.md §3.1):
# registration refusals, what a kernel receives, and how often it runs.
module NativeHostCallTests
  module_function

  JOIN = ->(*args) { args.map { |value| value.nil? ? '-' : text(value) }.join('|') }

  def text(value) = value.is_a?(Array) ? "{#{value.map { |item| text(item) }.join(',')}}" : value.to_s

  def equal(got, want, message)
    raise "#{message}: got #{got.inspect}, want #{want.inspect}" unless got == want
  end

  def error(code, message = code)
    yield
    raise "#{message}: expected #{code}"
  rescue JedNative::Error => caught
    raise "#{message}: expected #{code}, got #{caught.sqlstate}: #{caught.message}" unless caught.sqlstate == code
  end

  def add(env, name, args, returns, **options, &kernel)
    env.register_function(name: name, args: args, returns: returns, **options, &(kernel || JOIN))
  end

  def empty = JedNative::Environment.new
  def value(db, sql, *params) = db.query(sql, *params).rows.first.first
  def refused(db, code, *queries) = queries.each { |sql| error(code, sql) { db.query(sql).rows } }
  def answers(db, wanted) = wanted.each { |sql, want| equal(value(db, sql), want, sql) }

  def run
    registration
    components
    notation
    variadic
    containers
    folding
    context
    bindings
    speculation
    cast_modifiers
    comparisons
    dependencies
    puts 'ruby-native host calls: registration, notation, context, folding and conversions passed'
  end

  def registration
    [[%w[i64 i64], '42P13', { names: %w[a] }], [%w[i64 i64], '42P13', { names: %w[a a] }],
     [%w[i64], '42P13', { defaults: [1, 2] }], [%w[i64], '42804', { defaults: ['x'] }], [%w[i32], '22003', { defaults: [1 << 40] }],
     [%w[i64[]], '42804', { defaults: [1] }], [%w[anyelement], '0A000', { defaults: [1] }], [%w[family:integer], '0A000', { defaults: [1] }],
     [%w[i64], '42P13', { variadic: true }], [%w[i64[] i64], '42P13', { variadic: true }], [%w[anyelement], '42P13', { variadic: true }],
     [[], '42P13', { variadic: true }], [%w[family:nope], '42704', {}], [%w[nope[]], '42704', {}]].each do |args, code, options|
      error(code, "f(#{args.join(', ')}) #{options}") { add(empty, 'f', args, 'text', **options) }
    end
    [[%w[i32], 'anyelement'], [%w[anycompatible], 'anyarray'], [%w[i32], 'promoted'], [%w[family:integer family:float], 'promoted'],
     [%w[i32], 'same_as_input:2'], [%w[family:integer], 'family:integer']].each do |args, returns|
      error('42P13', "f(#{args.join(', ')}) returning #{returns}") { add(empty, 'f', args, returns) }
    end
    env = add(empty, 'ok', %w[i64 text], 'text', names: ['', 'b'], defaults: [nil])
    env = add(env, 'ok', %w[i64[]], 'text', variadic: true, defaults: [[1]])
    env = add(env, 'ok', %w[text anyarray], 'text', variadic: true)
    env = add(env, 'ok', %w[int4range[]], 'text', variadic: true)
    error('42723', 'VARIADIC is no part of a signature') { add(env, 'ok', %w[i64[]], 'text') }
    aggregate = JedNative::HostAggregate.new(name: 'f', args: %w[i64], state: 'i64', result: 'i64', step: ->(s, _a) { s }, initial: 0)
    error('42723', 'one kind for each count') { add(empty, 'f', %w[text], 'text').register_aggregate(aggregate) }
    add(empty, 'f', %w[i64 i64], 'text').register_aggregate(aggregate)
    error('42723', 'a built-in aggregate name') { add(empty, 'sum', %w[i64], 'i64') }
  end

  def host(name, input: ->(text) { text })
    JedNative::HostType.new(name, "test/#{name}", input: input, output: ->(body) { body })
  end

  def components
    same = ->(label) { ->(*) { label } }
    env = empty.component('first') { |e| add(e.register_type(host('mine')), 'pick', %w[i64 i32], 'text', &same['first']) }
    env = env.component('second') do |e|
      error('42501', "another component's type") do
        add(e, 'mine_text', %w[mine], 'text').register_cast('mine', 'text', 'mine_text')
      end
      add(e, 'pick', %w[i32 i64], 'text', &same['second'])
    end
    JedNative.memory(environment: env) { |db| equal(value(db, 'SELECT pick(1::i16, 1::i16)'), 'first', 'the earlier component takes a tie') }
  end

  def notation
    env = add(empty, 'nf', %w[i64 text i64], 'text', names: %w[a b c], defaults: ['x', 0])
    env = add(env, 'pos', %w[i64], 'text', names: %w[x])
    env = add(env, 'pos', %w[text], 'text', names: %w[y])
    env = add(env, 'make_interval', %w[text], 'text', names: %w[label])
    env = add(env, 'amb', %w[i64], 'text')
    env = add(env, 'amb', %w[i64 i64], 'text', defaults: [7])
    env = add(env, 'dz', %w[i64 i64], 'text', names: %w[a b], defaults: [9], volatility: :immutable, component_id: 'test/dz')
    JedNative.memory(environment: env) do |db|
      answers(db, 'SELECT nf(1)' => '1|x|0', "SELECT nf(1, 'y')" => '1|y|0', 'SELECT nf(c => 5, a => 2)' => '2|x|5', 'SELECT nf(1, c => 3)' => '1|x|3',
                  "SELECT nf(b => 'q', a => CAST(4 AS i32))" => '4|q|0', 'SELECT pos(x => 1)' => '1', "SELECT pos(y => 'a')" => 'a',
                  "SELECT make_interval(label => 'x')" => 'x', 'SELECT make_interval(days => 2)::text' => '2 days', 'SELECT amb(1, 2)' => '1|2')
      refused(db, '42883', "SELECT nf(b => 'q')", 'SELECT nf(1, a => 2)', 'SELECT nf(1, d => 2)', 'SELECT nf()', "SELECT nf(1, 'y', 2, 3)", 'SELECT amb(a => 1)')
      refused(db, '42601', 'SELECT nf(a => 1, a => 2)', 'SELECT nf(a => 1, 2)')
      refused(db, '42725', 'SELECT amb(1)', 'SELECT amb(CAST(1 AS i32))')
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY, x i64)')
      db.execute('INSERT INTO t VALUES (1, 4), (2, 5)')
      explain = db.query('EXPLAIN (VERBOSE, COSTS FALSE) SELECT dz(b => 1, a => x), dz(x) FROM t').rows.flatten.join("\n")
      raise "a call prints in declared order: #{explain}" unless explain.include?('dz(#1, 1)') && explain.include?('dz(#1, 9)')
      db.execute('CREATE INDEX t_dz ON t (dz(x))')
      answers(db, "SELECT id FROM t WHERE dz(x) = '5|9'" => 2, "SELECT id FROM t WHERE dz(a => x) = '4|9'" => 1)
    end
  end

  def variadic
    seen = nil
    record = ->(*args) { seen = args.last.map { |item| item.class.name.split('::').last }; JOIN.call(*args) }
    env = add(empty, 'vdec', %w[decimal[]], 'text', variadic: true, volatility: :immutable, &record)
    env = add(env, 'vf', %w[f64[]], 'text', variadic: true, &record)
    env = add(env, 'vcat', %w[text anyarray], 'text', variadic: true, &record)
    env = add(env, 'vm', %w[i64], 'text') { 'plain' }
    env = add(env, 'vm', %w[i64[]], 'text', variadic: true) { 'variadic' }
    env = add(env, 'vd', %w[text i64[]], 'text', variadic: true, defaults: [[]])
    JedNative.memory(environment: env) do |db|
      { 'SELECT vdec(1, CAST(2 AS i16), 2.5)' => ['{1,2,2.5}', %w[Decimal Decimal Decimal]], 'SELECT vf(CAST(1 AS f32), 2.5)' => ['{1.0,2.5}', %w[Float Float]],
        "SELECT vcat('-', 1, 2)" => ['-|{1,2}', %w[Integer Integer]], "SELECT vdec(VARIADIC '{3,4}')" => ['{3,4}', %w[Decimal Decimal]] }.each do |sql, (want, kinds)|
        equal([value(db, sql), seen], [want, kinds], sql)
      end
      answers(db, 'SELECT vm(CAST(1 AS i32))' => 'plain', 'SELECT vm(1, 2)' => 'variadic', 'SELECT vm(VARIADIC ARRAY[1])' => 'variadic',
                  "SELECT vd('a')" => 'a|{}', "SELECT vd('a', 1)" => 'a|{1}')
      refused(db, '42883', 'SELECT vdec()', 'SELECT vdec(VARIADIC 5)', "SELECT vcat('-', 1, 'x'::text)", "SELECT vcat(VARIADIC ARRAY['a'])",
              "SELECT vd(a => 'x')", 'SELECT vm(VARIADIC 1)')
    end
  end

  def containers
    env = add(empty, 'alen', %w[text[]], 'i64') { |items| items.length }
    env = add(env, 'rshow', %w[int8range], 'text') { |range| range.class.name.split('::').last }
    JedNative.memory(environment: env) do |db|
      equal(value(db, "SELECT alen('{a,b,c}')"), 3, 'a literal is read by the array type')
      equal(value(db, 'SELECT alen($1)', ['x']), 1, 'a parameter takes the array type')
      value(db, "SELECT rshow('[1,5)')")
      refused(db, '22P02', "SELECT alen('{a,b')")
    end
  end

  def folding
    calls = Hash.new(0)
    env = %i[immutable stable volatile].inject(empty) do |e, volatility|
      add(e, "h_#{volatility}", %w[i64], 'i64', volatility: volatility) { |n| calls[volatility] += 1; n + 1 }
    end
    JedNative.memory(environment: env) do |db|
      db.execute('CREATE TABLE t (id i32 PRIMARY KEY)')
      db.execute('INSERT INTO t VALUES (1), (2), (3)')
      cost_of = ->(sql) { db.query(sql).tap(&:rows).cost }
      base = cost_of['SELECT 6 FROM t']
      { immutable: [1, 0, 'output=[6]'], stable: [3, 3, 'output=[h_stable(5)]'], volatile: [3, 3, 'output=[h_volatile(5)]'] }.each do |name, (count, extra, printed)|
        cost = cost_of["SELECT h_#{name}(5) FROM t"]
        equal([calls[name], cost - base], [count, extra], "a #{name} call of constants")
        explain = db.query("EXPLAIN (VERBOSE, COSTS FALSE) SELECT h_#{name}(5) FROM t").rows.flatten.join("\n")
        raise "EXPLAIN lacks #{printed}: #{explain}" unless explain.include?(printed)
      end
    end
  end

  def context
    zone = ->(ctx, n) { ctx.timezone_offset(0); n }
    random = ->(ctx, n) { ctx.random(2).bytesize + n }
    env = %i[immutable stable volatile].inject(empty) do |e, volatility|
      e = add(e, "zone_#{volatility}", %w[i64], 'i64', volatility: volatility, context: true, &zone)
      add(e, "random_#{volatility}", %w[i64], 'i64', volatility: volatility, context: true, &random)
    end
    env = add(env, 'ignore', %w[i64], 'i64', volatility: :immutable, context: true) do |ctx, n|
      begin
        ctx.charge(n)
      rescue JedNative::Error
        nil
      end
      n
    end
    env = add(env, 'nz', %w[i64], 'i64', volatility: :immutable, strict: false) { |n| n || -1 }
    JedNative.memory(environment: env) do |core|
      db = core.session
      db.execute('CREATE TABLE t (id i64 PRIMARY KEY, n i64)')
      db.execute('INSERT INTO t VALUES (1000, NULL)')
      refused(db, '38004', 'SELECT zone_immutable(id) FROM t', 'SELECT zone_immutable(1)', 'SELECT random_immutable(id) FROM t', 'SELECT random_stable(id) FROM t')
      answers(db, 'SELECT zone_stable(id) FROM t' => 1000, 'SELECT zone_volatile(id) FROM t' => 1000, 'SELECT random_volatile(id) FROM t' => 1002,
                  'SELECT nz(n) FROM t' => -1)
      refused(db, '22023', 'SELECT ignore(-1)')
      db.max_cost = 100
      refused(db, '54P01', 'SELECT ignore(id) FROM t')
    end
  end

  def bindings
    count = 0
    key = JedNative::SessionKey.new { count += 1 }
    ignore = lambda do |ctx, *|
      begin
        key.get(ctx)
      rescue JedNative::Error
        nil
      end
      0
    end
    env = add(empty, 'forbidden', [], 'i64', volatility: :immutable, context: true, &ignore)
    env = add(env, 'prep', [], 'i64', volatility: :stable, context: true, prepare: ignore, &ignore)
    JedNative.memory(environment: env) do |db|
      refused(db, '38004', 'SELECT forbidden()')
      refused(db, '0A000', 'SELECT prep()')
    end
    equal(count, 0, 'a refused read runs no initializer')
  end

  def speculation
    sizes = []
    batch = lambda do |ctx, columns, out|
      sizes << columns.first.length
      columns.first.each { |n| ctx.charge(3); out << n * 2 }
    end
    plain = add(empty, 'twice', %w[i64], 'i64', volatility: :immutable, context: true) { |ctx, n| ctx.charge(3); n * 2 }
    batched = empty.register_function(name: 'twice', args: %w[i64], returns: 'i64', volatility: :immutable, context: true, batch_kernel: batch)
    [0, 100].each do |budget|
      outcomes = [plain, batched].map do |env|
        JedNative.memory(environment: env) do |core|
          db = core.session
          db.execute('CREATE TABLE t (id i64 PRIMARY KEY)')
          db.execute('INSERT INTO t SELECT i FROM generate_series(1, 200) s(i)')
          db.max_cost = budget
          begin
            result = db.query('SELECT twice(id) FROM t ORDER BY id')
            [result.rows, result.cost]
          rescue JedNative::Error => caught
            caught.sqlstate
          end
        end
      end
      equal(outcomes[1], outcomes[0], "a batch that charges replays by rows (limit #{budget})")
    end
    raise "a prefetch is abandoned once: #{sizes.max(3)}" if sizes.count { |size| size > 1 } > 2
  end

  def converting
    env = empty.register_type(host('money2')).register_type(host('up')).register_type(host('lo', input: ->(text) { text.downcase }))
    env = add(env, 'm2_num', %w[money2], 'numeric', volatility: :immutable) { |v| JedNative::Decimal.parse(v.body) }
    env = add(env, 'to_lo', %w[up], 'lo', volatility: :immutable) { |v| JedNative::HostValue.new('lo', v.body.downcase) }
    env.register_cast('money2', 'numeric', 'm2_num', :assignment).register_cast('up', 'lo', 'to_lo', :implicit)
  end

  def cast_modifiers
    JedNative.memory(environment: converting) do |db|
      db.execute('CREATE TABLE m (id i32 PRIMARY KEY, v money2)')
      db.execute("INSERT INTO m VALUES (1, '123.456')")
      answers(db, "SELECT CAST('123.456'::money2 AS numeric(6,2))::text" => '123.46', 'SELECT CAST(v AS numeric(6,2))::text FROM m' => '123.46',
                  'SELECT CAST(v AS numeric)::text FROM m' => '123.456', 'SELECT v::numeric(5,0)::text FROM m' => '123')
      refused(db, '22003', "SELECT CAST('123.456'::money2 AS numeric(4,2))", 'SELECT CAST(v AS numeric(4,2)) FROM m')
    end
  end

  def comparisons
    JedNative.memory(environment: converting) do |db|
      db.execute('CREATE TABLE ups (id i32 PRIMARY KEY, v up)')
      db.execute('CREATE TABLE los (id i32 PRIMARY KEY, v lo)')
      db.execute("INSERT INTO ups VALUES (1, 'ABC'), (2, 'Xy'), (3, NULL)")
      db.execute("INSERT INTO los VALUES (1, 'abc'), (2, 'zz'), (3, 'xy')")
      answers(db, "SELECT 'ABC'::up = 'abc'::lo" => true, "SELECT 'ABC'::up IS NOT DISTINCT FROM 'abc'::lo" => true,
                  "SELECT 'abc'::lo IS DISTINCT FROM 'ABC'::up" => false, "SELECT NULLIF('ABC'::up, 'abc'::lo)" => nil,
                  "SELECT NULLIF('ABC'::up, 'x'::lo)::text" => 'abc', "SELECT 'abc'::lo = ANY (ARRAY['ABC'::up, 'Q'::up])" => true,
                  "SELECT 'ABC'::up = ANY (ARRAY['abc'::lo])" => true, "SELECT 'xy'::lo <> ALL (ARRAY['XY'::up])" => false,
                  'SELECT count(*) FROM los WHERE v IN (SELECT v FROM ups)' => 2, 'SELECT count(*) FROM los WHERE v = ANY (SELECT v FROM ups)' => 2,
                  'SELECT count(*) FROM los WHERE v NOT IN (SELECT v FROM ups WHERE v IS NOT NULL)' => 1,
                  'SELECT count(*) FROM ups WHERE v IN (SELECT v FROM los)' => 2,
                  'SELECT count(*) FROM los l WHERE l.v IN (SELECT u.v FROM ups u WHERE u.id = l.id)' => 1,
                  'SELECT count(*) FROM los l WHERE l.v = ANY (SELECT u.v FROM ups u WHERE u.id <= l.id)' => 2)
    end
  end

  # A folded call stays a dependency of what stores it (extensibility.md §8.1).
  def dependencies
    scaled = ->(version) { add(empty, 'scaled', %w[i64], 'i64', volatility: :immutable, cross_core: true, component_id: 'test/scaled', semantic_version: version) { |n| n * 10 } }
    { 'check' => ['CREATE TABLE t (id i64 PRIMARY KEY, a i64, CHECK (a < scaled(10)))'],
      'predicate' => ['CREATE TABLE t (id i64 PRIMARY KEY, a i64)', 'CREATE INDEX t_a ON t (a) WHERE a < scaled(10)'],
      'key' => ['CREATE TABLE t (id i64 PRIMARY KEY, a i64)', 'CREATE INDEX t_a ON t ((a + scaled(1)))'] }.each do |name, statements|
      Dir.mktmpdir do |dir|
        path = File.join(dir, 'folded.jed')
        JedNative.create(path, environment: scaled[1]) { |db| (statements + ['INSERT INTO t VALUES (1, 9)']).each { |sql| db.execute(sql) } }
        JedNative.open(path, environment: scaled[1]) { |db| db.execute('INSERT INTO t VALUES (2, 5)') }
        JedNative.open(path, environment: scaled[2]) do |db|
          error('XX002', "a folded call in a #{name}") { db.execute('INSERT INTO t VALUES (3, 1)') }
        end
      end
    end
  end
end
NativeHostCallTests.run
