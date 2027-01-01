# frozen_string_literal: true

require 'tmpdir'
require_relative '../lib/jed_native'

# Shared SQL transcripts cover index decisions. These host checks additionally
# preserve resolved-node identity, mutable arguments, and the internal equality
# distinctions which index-expression matching relies on.
module NativeExpressionWalkTests
  APIS = %i[query_prepared execute_prepared query execute].freeze

  class ObservedArray < Array
    attr_reader :flat_maps

    def flat_map(&block)
      @flat_maps = (@flat_maps || 0) + 1
      super
    end
  end

  class OtherExpression < JedNative::Expression; end

  class ArgumentList
    attr_reader :values, :flat_maps

    def initialize(values) = (@values = values)
    def length = @values.length

    def flat_map(&block)
      @flat_maps = (@flat_maps || 0) + 1
      @values.flat_map(&block)
    end
  end

  module_function

  def assert(value, message) = (raise message unless value)

  def expression(kind = :literal, type: 'i32', value: 1, args: nil, extra: nil)
    JedNative::Expression.new(kind: kind, type: type, value: value, args: args, extra: extra)
  end

  def engines
    enabled = JedNative::Engine.new
    disabled = JedNative::Engine.new
    disabled.instance_variable_set(:@native_expression_walks_disabled, true)
    [enabled, disabled]
  end

  def ordinary_calls(owner, method)
    count = 0
    trace = TracePoint.new(:call) do |event|
      count += 1 if event.defined_class == owner && event.method_id == method
    end
    result = trace.enable { yield }
    [result, count]
  end

  def helper_outcome(engine, method, *args)
    [:value, engine.send(method, *args)]
  rescue StandardError => error
    [:error, error.class, error.respond_to?(:name) ? error.name : nil]
  end

  def traversal
    enabled, disabled = engines
    first = expression(value: 11)
    second = expression(value: 22)
    hidden = expression(value: 99)
    branch = expression(:call, value: 'coalesce', args: [first, [nil, second, [first]]])
    root = expression(:case, value: hidden, args: [branch, false, { hidden: hidden }, [second, 'x']],
      extra: { filter_expr: hidden, query: hidden })
    expected = [root, branch, first, second, first, second]
    assert(enabled.send(:expression_nodes, root).map(&:object_id) == expected.map(&:object_id),
      'resolved preorder lost node identity, duplicates or nested arrays')
    cases = [nil, false, 12, 'literal', {}, [], [first], [[first, nil], second], root,
      expression(args: false), expression(args: []), expression(args: [nil, false, {}, 'x']),
      [root, root, [first, [branch]]]]
    cases.each do |node|
      actual = enabled.send(:expression_nodes, node)
      expected = disabled.send(:expression_nodes, node)
      assert(actual.map(&:object_id) == expected.map(&:object_id), 'expression traversal differs from original')
      actual.clear
      fresh = enabled.send(:expression_nodes, node)
      assert(!fresh.equal?(actual) && fresh.map(&:object_id) == expected.map(&:object_id),
        'expression traversal retained or reused its result array')
    end
    args = [first]
    mutable = expression(:call, value: 'abs', args: args)
    enabled.send(:expression_nodes, mutable)
    args << [second, first]
    assert(enabled.send(:expression_nodes, mutable).map(&:object_id) == [mutable, first, second, first].map(&:object_id),
      'expression traversal cached mutable argument contents')
    mutable.args = [second]
    assert(enabled.send(:expression_nodes, mutable).map(&:object_id) == [mutable, second].map(&:object_id),
      'expression traversal cached an old argument array')
    actual, new_calls = ordinary_calls(JedNative::QueryPlans, :expression_nodes) { enabled.send(:expression_nodes, root) }
    control, old_calls = ordinary_calls(JedNative::QueryPlans, :expression_nodes) { disabled.send(:expression_nodes, root) }
    assert(actual == control && new_calls.zero? && old_calls.positive?, 'collector control did not select independent original code')
    assert(!enabled.respond_to?(:expression_nodes), 'expression collector changed its private visibility')
  end

  def fallback_shapes
    enabled, disabled = engines
    a, b = expression(value: 1), expression(value: 2)
    subclass = OtherExpression.new(kind: :binary, type: 'boolean', value: 'and', args: [a, b])
    [subclass, [a, subclass]].each do |node|
      actual, calls = ordinary_calls(JedNative::QueryPlans, :expression_nodes) { enabled.send(:expression_nodes, node) }
      expected = disabled.send(:expression_nodes, node)
      assert(actual.map(&:object_id) == expected.map(&:object_id) && calls.positive?,
        'Expression subclass did not retain original traversal fallback')
    end
    subclass_array = ObservedArray.new([a, [b, a]])
    [subclass_array, [a, subclass_array], expression(args: subclass_array)].each do |node|
      before = subclass_array.flat_maps.to_i
      actual = enabled.send(:expression_nodes, node)
      assert(subclass_array.flat_maps.to_i > before, 'Array subclass flat_map fallback was skipped')
      expected = disabled.send(:expression_nodes, node)
      assert(actual.map(&:object_id) == expected.map(&:object_id), 'Array subclass changed expression preorder')
    end
    unusual = ArgumentList.new([a, [b]])
    root = expression(args: unusual)
    actual = enabled.send(:expression_nodes, root)
    assert(unusual.flat_maps.to_i.positive? &&
      actual.map(&:object_id) == disabled.send(:expression_nodes, root).map(&:object_id),
      'non-Array arguments lost original flat_map behavior')

    [ObservedArray.new([a, b]), ArgumentList.new([a, b])].each do |args|
      conjunction = expression(:binary, type: 'boolean', value: 'and', args: args)
      before = args.flat_maps.to_i
      actual = enabled.send(:conjunctions, conjunction)
      assert(args.flat_maps.to_i > before &&
        actual.map(&:object_id) == disabled.send(:conjunctions, conjunction).map(&:object_id),
        'unusual conjunction arguments did not retain original flat_map behavior')
    end
    actual, calls = ordinary_calls(JedNative::IndexScans, :conjunctions) { enabled.send(:conjunctions, subclass) }
    assert(calls.positive? && actual.map(&:object_id) == [a, b].map(&:object_id),
      'Expression subclass conjunction fallback changed')
  end

  # Structural equality, its hash key, and the rule for a query's own keys agree in both directions.
  def check_key(left, right, expected, written: expected)
    engine = JedNative::Engine.new
    [[left, right], [right, left]].each do |pair|
      assert(engine.send(:same_resolved_expression?, *pair) == expected, "expression equality is not #{expected}: #{pair.inspect}")
      assert(engine.send(:same_written_expression?, *pair) == written, "written equality is not #{written}: #{pair.inspect}")
    end
    return unless [left, right].all?(JedNative::Expression) && left.kind != :column

    keys = [left, right].map { |side| engine.send(:aggregate_expression_key, side) }
    assert((keys[0].eql?(keys[1]) && keys[0].hash == keys[1].hash) == written, "expression hash key is not #{written}: #{left.inspect}")
  end

  def key_equality
    a = expression(:column, value: 0)
    b = expression(:column, value: 0)
    check_key(a, b, true)
    [nil, false, 1, [], {}].each { |other| check_key(a, other, false) }
    { kind: :param, type: 'i64', value: 1 }.each do |field, value|
      right = b.dup
      right[field] = value
      check_key(a, right, false)
    end
    call = ->(*args) { expression(:call, value: 'f', args: args) }
    check_key(expression(args: nil), expression(args: []), true)
    check_key(call.(a), call.(b), true)
    check_key(call.(a), call.(), false)
    check_key(call.(a), call.(nil), false)
    check_key(call.([a, nil]), call.([b, nil]), true)
    check_key(call.([a]), call.([a, a]), false)

    # A constant is itself only with the same content.
    decimal = ->(text) { JedNative::Decimal.parse(text) }
    constant = ->(type, value) { expression(type: type, value: value) }
    check_key(constant.('f64', Float::NAN), constant.('f64', -Float::NAN), true)
    check_key(constant.('f64', 0.0), constant.('f64', -0.0), false)
    check_key(constant.('decimal', decimal.('1.0')), constant.('decimal', decimal.('1.0')), true)
    check_key(constant.('decimal', decimal.('1.0')), constant.('decimal', decimal.('1.00')), false)

    # What does not change the expression is ignored, and what does is compared, at any depth.
    noted, other = a.dup, b.dup
    noted.extra, other.extra = { ignored: 1 }, { ignored: 2 }
    check_key(call.([noted]), call.([other]), true)
    check_key(expression(:collate, type: 'text', value: 'C', args: [a]),
      expression(:collate, type: 'text', value: 'unicode', args: [b]), true, written: false)
    cast = ->(extra) { expression(:cast, type: 'decimal', value: nil, args: [a], extra: extra) }
    check_key(cast.({ type_mod: [8, 2] }), cast.({ type_mod: [8, 2], ignored: true }), true)
    check_key(cast.({ type_mod: [8, 2] }), cast.({ type_mod: [8, 3] }), false)
    check_key(cast.(nil), cast.({}), true)
    check_key(cast.({ type: 'numeric' }), cast.({ type: 'decimal' }), true, written: false)
    quantified = ->(quantifier) { expression(:quantified, type: 'boolean', value: nil, args: [a, b], extra: { op: '=', quantifier: quantifier }) }
    check_key(quantified.(:any), quantified.(:any), true)
    check_key(quantified.(:any), quantified.(:all), false)
    subscript = ->(low, high) { expression(:subscript, value: nil, args: [a, b], extra: { specs: [{ slice: true, low: low, high: high }] }) }
    check_key(subscript.(b, nil), subscript.(b.dup, nil), true)
    check_key(subscript.(b, nil), subscript.(nil, b), false)

    # A column pushed into a body keeps its slot at the width of the body's own column.
    wide = expression(:column, type: 'i64', value: 0)
    narrow = expression(:column, type: 'i16', value: 0)
    check_key(wide, narrow, false)
    narrow.extra = { native_body_type: 'i64' }
    check_key(wide, narrow, true)
    check_key(expression(:column, type: 'decimal', value: 0), narrow, false)
    narrow.value = 1
    check_key(wide, narrow, false)

    # An access path matches only the shapes an index key may have.
    engine = JedNative::Engine.new
    sum = ->(right) { expression(:binary, value: '+', args: [expression(:column, value: 0), right]) }
    assert(engine.send(:same_key_expression?, sum.(expression(value: 1)), sum.(expression(value: 1))), 'an access path missed its key')
    query = expression(:query_value, value: nil, args: [], extra: { query_kind: :scalar })
    assert(!engine.send(:same_key_expression?, query, query), 'an access path matched a subquery')
    mutable, copy = sum.(expression(value: 2)), sum.(expression(value: 2))
    check_key(mutable, copy, true)
    mutable.args.last.value = 3
    check_key(mutable, copy, false)
    assert(!engine.respond_to?(:same_key_expression?), 'key matcher changed its private visibility')
  end

  def conjunctions
    enabled, disabled = engines
    a, b, c = [1, 2, 3].map { |value| expression(type: 'boolean', value: value) }
    pair = expression(:binary, type: 'boolean', value: 'and', args: [a, b])
    root = expression(:binary, type: 'boolean', value: 'and', args: [pair, c, pair])
    expected = [a, b, c, a, b]
    assert(enabled.send(:conjunctions, root).map(&:object_id) == expected.map(&:object_id),
      'conjunction flattening changed order or duplicates')
    cases = [a, pair, root, expression(:binary, value: 'and', args: []),
      expression(:binary, value: 'or', args: [pair, c]), expression(:call, value: 'and', args: [pair]),
      expression(:binary, value: 'AND', args: [a, b]), expression(:binary, value: :and, args: [a, b])]
    cases.each do |node|
      actual = enabled.send(:conjunctions, node)
      expected = disabled.send(:conjunctions, node)
      assert(actual.map(&:object_id) == expected.map(&:object_id), 'conjunction traversal differs')
      actual.clear
      assert(enabled.send(:conjunctions, node).map(&:object_id) == expected.map(&:object_id), 'conjunction result was reused')
    end
    root.args = [c, pair]
    assert(enabled.send(:conjunctions, root).map(&:object_id) == [c, a, b].map(&:object_id),
      'conjunction flattening retained old arguments')
    [nil, [], expression(:binary, value: 'and'), expression(:binary, value: 'and', args: [a, nil])].each do |node|
      assert(helper_outcome(enabled, :conjunctions, node) == helper_outcome(disabled, :conjunctions, node),
        'conjunction invalid-input error changed')
    end
    _, new_calls = ordinary_calls(JedNative::IndexScans, :conjunctions) { enabled.send(:conjunctions, root) }
    _, old_calls = ordinary_calls(JedNative::IndexScans, :conjunctions) { disabled.send(:conjunctions, root) }
    assert(new_calls.zero? && old_calls.positive?, 'conjunction control did not select the original body')
    assert(!enabled.respond_to?(:conjunctions), 'conjunction helper changed its private visibility')
  end

  def configure(session, disabled)
    session.engine.instance_variable_set(:@native_expression_walks_disabled, disabled)
    session
  end

  def outcome(session, statement, sql, params, api)
    lifetime, phase, rows = session.lifetime_cost, :admission, []
    result = api.to_s.end_with?('_prepared') ? session.public_send(api, statement, *params) : session.public_send(api, sql, *params)
    phase = :pull
    result.is_a?(JedNative::Rows) ? result.each { |row| rows << row.to_a } : rows = result.rows
    [:rows, rows, result.columns, result.column_types, result.cost, session.lifetime_cost - lifetime]
  rescue JedNative::Error => error
    [:error, phase, error.sqlstate, error.message, rows, result&.cost || session.engine.cost, session.lifetime_cost - lifetime]
  ensure
    result&.close
  end

  def compare(database, sql, params = [], api: :query_prepared, setting: nil, limit: 0)
    enabled = configure(database.session, false)
    disabled = configure(database.session, true)
    statements = [enabled, disabled].map { |session| session.prepare(sql) }
    2.times do
      actual = outcome(enabled, statements[0], sql, params, api)
      expected = outcome(disabled, statements[1], sql, params, api)
      assert(actual == expected, "warm expression walks changed #{sql}: #{actual.inspect} != #{expected.inspect}")
    end
    [enabled, disabled].each do |session|
      session.public_send("#{setting}=", setting == :lifetime_max_cost ? session.lifetime_cost + limit : limit) if setting
    end
    actual = outcome(enabled, statements[0], sql, params, api)
    expected = outcome(disabled, statements[1], sql, params, api)
    assert(actual == expected, "expression walks changed #{api}/#{setting}=#{limit}: #{actual.inspect} != #{expected.inspect}")
    actual
  ensure
    enabled&.close
    disabled&.close
  end

  def setup(database)
    database.execute_script(<<~SQL)
      CREATE TABLE ew_t(id i32 PRIMARY KEY, a i32, b i32);
      INSERT INTO ew_t VALUES(1,1,9),(2,2,2),(3,3,7),(4,4,4),(5,5,5),(6,6,1),(7,7,7),(8,8,8),(9,9,9),(10,0,0);
      INSERT INTO ew_t SELECT g,100,g FROM generate_series(11,200) AS g;
      CREATE INDEX ew_sum ON ew_t((a+b));
      CREATE TABLE ew_p(id i32 PRIMARY KEY, k i32, gone i32);
      INSERT INTO ew_p SELECT g,g%50,CASE WHEN g%20=0 THEN NULL ELSE 1 END FROM generate_series(1,200) AS g;
      CREATE INDEX ew_live ON ew_p(k) WHERE gone IS NULL;
      CREATE INDEX ew_pos ON ew_p(k) WHERE k>10;
    SQL
  end

  def public_queries(database)
    indexed = 'SELECT id FROM ew_t WHERE a+b=10 ORDER BY id'
    queries = [
      [indexed, []],
      ['SELECT id FROM ew_t WHERE b+a=10 ORDER BY id', []],
      ['SELECT id FROM ew_t WHERE a+b=$1 ORDER BY id', [10]],
      ['SELECT id FROM ew_t WHERE a+b=$1 AND a>=$2 AND b>0 ORDER BY id', [10, 3]],
      ['SELECT id FROM ew_t WHERE a+b IN(4,10,14) ORDER BY id', []],
      ['EXPLAIN SELECT id FROM ew_t WHERE a+b=10 ORDER BY id', []],
      ['EXPLAIN SELECT id FROM ew_t WHERE b+a=10 ORDER BY id', []],
      ['SELECT id FROM ew_p WHERE gone IS NULL AND k=$1 ORDER BY id', [20]],
      ['SELECT id FROM ew_p WHERE k>$1 ORDER BY id', [40]],
      ['EXPLAIN SELECT id FROM ew_p WHERE gone IS NULL', []],
      ['EXPLAIN SELECT id FROM ew_p WHERE k>40', []],
      ['EXPLAIN SELECT id FROM ew_p WHERE k>=0', []],
      ['SELECT a,sum(b),count(*) FROM ew_t GROUP BY a HAVING sum(b)>0 ORDER BY a', []],
      ['SELECT id,row_number() OVER(ORDER BY a) FROM ew_t ORDER BY id', []],
      ['SELECT id,CASE WHEN a>0 THEN b ELSE NULL END FROM ew_t ORDER BY id', []],
      ['SELECT id,10/(a-$1) FROM ew_t WHERE id<=3 ORDER BY id', [3]]
    ]
    APIS.each do |api|
      queries.each { |sql, params| compare(database, sql, params, api: api) }
      result = compare(database, indexed, api: api)
      # Filler rows (a+b > 110) keep the expression index cheaper than a
      # full scan under index_fetch (cost.md §3); three fetches cost 112.
      assert(result[0, 5] == [:rows, [[1], [3], [5]], ['id'], ['i32'], 112],
        'expression-index reference values, metadata or cost changed')
      explain = compare(database, 'EXPLAIN SELECT id FROM ew_p WHERE gone IS NULL', api: api)
      assert(explain[1] == [[0, 'Filter', 'conjuncts=1', 1, 37],
        [1, 'Scan ew_p', 'Index scan: using ew_live; touched=2', 1, 35]],
        'partial-index EXPLAIN differs from shared index_partial_explain fixture')
      range = compare(database, 'EXPLAIN SELECT id FROM ew_p WHERE k>40', api: api)
      # At the range's one-third selectivity, index_fetch makes the full scan
      # cheaper than the implied partial index (cost.md §3 "index_fetch").
      assert(range[1] == [[0, 'Filter', 'conjuncts=1', 67, 468],
        [1, 'Scan ew_p', 'Full scan; touched=2', 200, 201]],
        'partial-index implication EXPLAIN changed')
      failure = compare(database, 'SELECT id,10/(a-$1) FROM ew_t WHERE id<=3 ORDER BY id', [3], api: api)
      assert(failure[0] == :error && failure[2] == '22012', 'division error fixture did not fail')
      (1..113).each do |limit|
        %i[max_cost lifetime_max_cost].each do |setting|
          compare(database, indexed, api: api, setting: setting, limit: limit)
        end
      end
      (1..8).each do |limit|
        compare(database, 'SELECT id,10/(a-$1) FROM ew_t WHERE id<=3 ORDER BY id', [3],
          api: api, setting: :max_cost, limit: limit)
      end
    end
  end

  def run
    traversal
    key_equality
    conjunctions
    fallback_shapes
    JedNative.memory { |database| setup(database); public_queries(database) }
    Dir.mktmpdir('jed-ruby-expression-walk') do |directory|
      JedNative.create(File.join(directory, 'fixture.jed'), locking: :exclusive) do |database|
        setup(database)
        public_queries(database)
      end
    end
    puts 'ruby-native expression walks: preorder identity, key equality, mutable arguments, index decisions and exact cost prefixes passed'
  end
end

NativeExpressionWalkTests.run
