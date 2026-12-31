# frozen_string_literal: true

require 'tmpdir'
require 'weakref'
require_relative '../lib/jed_native'

# Shared join transcripts own SQL behavior. These probes observe the new
# evaluation seam, including independent ON trees, compilation admission,
# mutable resolved inputs, exact guard prefixes and captured execution state.
module NativeCompiledJoinPredicateTests
  APIS = %i[query_prepared execute_prepared query execute].freeze
  COLUMNS = [
    { table: 'l', name: 'id', type: 'i32' },
    { table: 'l', name: 'flag', type: 'boolean' },
    { table: 'r', name: 'id', type: 'i32' },
    { table: 'r', name: 'flag', type: 'boolean' }
  ].freeze
  module_function

  def assert(value, message) = (raise message unless value)

  def engine(disabled: false, params: [], types: [])
    JedNative::Engine.new.tap do |current|
      current.instance_variable_set(:@native_join_compilation_disabled, disabled)
      current.instance_variable_set(:@params, params)
      current.instance_variable_set(:@native_binding_types, types)
    end
  end

  def expression(sql, columns: COLUMNS, types: [], filter: true)
    current = engine(types: types, params: Array.new(types.length))
    ast = JedNative::Statement.new(filter ? "SELECT 1 WHERE #{sql}" : "SELECT #{sql}").ast
    resolved = filter ? current.compile_filter(ast[:where], columns) : current.compile(ast[:columns].first[:expr], columns)
    [resolved, current.instance_variable_get(:@types)]
  end

  def metadata(value)
    case value
    when Array then value.map { |item| metadata(item) }
    when JedNative::CollatedText then [value.class.name, value.to_s, value.collation_label.to_h]
    when String then [value.class.name, value.to_s]
    else value
    end
  end

  class ProbeRow
    def initialize(values, events, failure)
      @values, @events, @failure = values, events, failure
    end
    def [](ordinal)
      @events << [:read, ordinal]
      raise JedNative::Error.new('XX001', 'join deferred column failed') if ordinal == @failure
      @values[ordinal]
    end
  end

  module Charges
    attr_accessor :join_events
    def debit(amount = 1)
      join_events << [:charge, amount, cost]
      super
    end
  end

  def scalar_outcome(node, kernel, values, params, types, failure, statement, lifetime, prior)
    current = engine(params: params, types: types)
    current.singleton_class.prepend(Charges)
    events = current.join_events = []
    current.max_cost, current.lifetime_max_cost = statement, lifetime
    current.instance_variable_get(:@session_cost).total = prior
    row = ProbeRow.new(values, events, failure)
    begin
      value = kernel ? kernel.call(current, row, params) : current.evaluate(node, row)
      result = [:value, metadata(value)]
    rescue JedNative::Error => error
      result = [:error, error.sqlstate, error.message]
    end
    [*result, current.cost, current.lifetime_cost, events]
  end

  def scalar_compare(sql, values: [], params: [], types: [], columns: COLUMNS, filter: true, failure: nil, expected: nil)
    node, registry = expression(sql, columns: columns, types: types, filter: filter)
    program = JedNative::CompiledExpression.prepare(node, types: registry)
    assert(program, "supported join expression rejected: #{sql}")
    kernel = program.materialize
    arguments = [values, params, types, failure]
    original = scalar_outcome(node, nil, *arguments, 0, 0, 0)
    actual = scalar_outcome(node, kernel, *arguments, 0, 0, 0)
    assert(actual == original, "join expression changed #{sql}: #{actual.inspect} != #{original.inspect}")
    assert(actual[0, expected.length] == expected, "unexpected join reference: #{actual.inspect}") if expected
    (1..original[-3] + 1).each do |limit|
      [[limit, 0, 0], [0, limit + 7, 7], [limit, limit + 7, 7]].each do |guards|
        original_prefix = scalar_outcome(node, nil, *arguments, *guards)
        compiled_prefix = scalar_outcome(node, kernel, *arguments, *guards)
        assert(compiled_prefix == original_prefix, "join expression guard/read order changed #{sql}: #{guards.inspect}")
      end
    end
    kernel
  end

  def scalar_semantics
    [true, false, nil].repeated_permutation(2) do |left, right|
      scalar_compare('l.flag AND r.flag', values: [1, left, 1, right])
      scalar_compare('l.flag OR r.flag', values: [1, left, 1, right])
    end
    scalar_compare('l.flag AND 10 / r.id > 0', values: [1, nil, 0, true], expected: [:value, nil])
    scalar_compare('l.flag AND 10 / r.id > 0', values: [1, nil, 0, true], filter: false, expected: [:error, '22012'])
    scalar_compare('(l.flag AND 10 / r.id > 0) OR l.id < 0', values: [1, nil, 0, true], expected: [:error, '22012'])
    scalar_compare('l.id + r.id > 0', values: [nil, true, 1, false], failure: 2, expected: [:error, 'XX001'])
    scalar_compare('l.flag AND r.flag', values: [1, false, 1, true], failure: 3, expected: [:value, false])
    scalar_compare('CASE WHEN l.flag THEN l.id = r.id ELSE 10 / r.id > 0 END', values: [2, true, 2, nil], expected: [:value, true])
    scalar_compare('l.id + r.id > $1', values: [2_147_483_647, true, 1, false], params: [0], types: ['i32'], expected: [:error, '22003'])
    text_columns = [{ table: 'l', name: 'label', type: 'text' }, { table: 'r', name: 'label', type: 'text' }]
    scalar_compare('l.label < r.label', columns: text_columns, values: ["a\0é", 'ä'])
    scalar_compare("l.label LIKE 'r_w%'", columns: text_columns, values: ['row5', nil], expected: [:value, true])
    # Dynamic labels must still be observed when no static label overrides them.
    label = JedNative::CollationLabel.new(conflict: true).freeze
    scalar_compare('$1 < $2', columns: [], types: %w[text text],
      params: [JedNative::CollatedText.new('a', label), JedNative::CollatedText.new('b', label)], expected: [:error, '42P22'])
  end

  def cache_admission
    current = engine
    node, = expression('l.id + 1 = r.id')
    assert(current.native_compiled_join_predicate(node).nil?, 'join kernel skipped second-use admission')
    first = current.native_compiled_join_predicate(node)
    assert(first && current.native_compiled_join_predicate(node).equal?(first), 'join cache did not reuse exact source and pool')
    equivalent, = expression('l.id + 1 = r.id')
    assert(current.native_compiled_join_predicate(equivalent).equal?(first), 'join cache used expression identity')
    node.args[0].args[1].value = 2
    assert(current.native_compiled_join_predicate(node).nil?, 'changed literal reused an old pool')
    second = current.native_compiled_join_predicate(node)
    assert(second && !second.equal?(first) && first.call(current, [1, nil, 2, nil], []),
      'mutated literal changed retained kernel data')
    assert(second.call(current, [1, nil, 3, nil], []), 'changed resolved expression did not compile')

    current.instance_variable_set(:@native_compilation_immediate, true)
    conjunction, = expression('l.flag AND 10 / r.id > 0')
    filtered = current.native_compiled_join_predicate(conjunction)
    conjunction.remove_instance_variable(:@native_filter_conjunction)
    ordinary = current.native_compiled_join_predicate(conjunction)
    assert(filtered && ordinary && !filtered.equal?(ordinary), 'filter marking was omitted from join cache identity')
    assert(filtered.call(current, [1, nil, 0, nil], []).nil?, 'filter kernel lost its NULL short circuit')
    begin
      ordinary.call(current, [1, nil, 0, nil], [])
      raise 'value AND kernel suppressed its right error'
    rescue JedNative::Error => error
      assert(error.sqlstate == '22012', 'value AND changed error')
    end
    %i[@native_join_compilation_disabled @native_compilation_disabled].each do |flag|
      current.instance_variable_set(flag, true)
      assert(current.native_compiled_join_predicate(node).nil?, "#{flag} did not override a warm join kernel")
      current.instance_variable_set(flag, false)
      assert(current.native_compiled_join_predicate(node).equal?(second), 'disable/re-enable lost valid cache entry')
    end
    text, = expression("l.label = 'same'", columns: [{ table: 'l', name: 'label', type: 'text' }])
    assert(current.native_compiled_join_predicate(text), 'text predicate did not compile')
    current.instance_variable_set(:@native_text_compilation_disabled, true)
    assert(current.native_compiled_join_predicate(text).nil? && current.native_compiled_join_predicate(node),
      'text control failed to isolate text compilation')
    current.instance_variable_set(:@native_text_compilation_disabled, false)

    # Unsupported descendants reject the complete root; no resolved expression
    # is retained as an interpreter fallback in a generated join method.
    unsupported, = expression('upper(l.label) = r.label',
      columns: [{ table: 'l', name: 'label', type: 'text' }, { table: 'r', name: 'label', type: 'text' }])
    assert(current.native_compiled_join_predicate(unsupported).nil?, 'unsupported join subtree partially compiled')
    unsupported.args[0] = unsupported.args[0].args.first
    assert(current.native_compiled_join_predicate(unsupported), 'unsupported result stuck after expression mutation')
    unsupported.args[0].instance_variable_set(:@native_collation, JedNative::CollationLabel.new(name: 'unicode'))
    assert(current.native_compiled_join_predicate(unsupported).nil?, 'unsafe static collation reused a C kernel')

    80.times do |index|
      item, = expression("l.id + #{index + 10} = r.id")
      assert(current.native_compiled_join_predicate(item), 'join cache churn failed admission')
    end
    cache = current.instance_variable_get(:@native_compiled_join_predicates)
    assert(cache.length == JedNative::CompiledPlans::MAX_JOIN_PREDICATE_CACHE_ENTRIES &&
      !cache.values.include?(first), 'join cache exceeded its bound or failed eviction')
    cache.each do |key, kernel|
      assert(key == [kernel.source, kernel.pool] && key.frozen? && kernel.pool.frozen?, 'join cache key is not exact immutable source/pool')
      assert(kernel.source_bytes <= JedNative::CompiledExpression::MAX_SOURCE_BYTES &&
        kernel.node_count <= JedNative::CompiledExpression::MAX_NODES, 'join kernel escaped compiler bounds')
      assert(kernel.pool.none? { |value| value.is_a?(JedNative::Expression) || value.is_a?(Hash) || value.is_a?(Array) },
        'join kernel captured a mutable resolution tree')
    end
    deep = JedNative::Expression.new(kind: :literal, type: 'boolean', value: true)
    40.times { deep = JedNative::Expression.new(kind: :unary, type: 'boolean', value: 'not', args: [deep]) }
    assert(current.native_compiled_join_predicate(deep).nil?, 'join compiler ignored depth limit')
    large, = expression("l.label = 'x'", columns: [{ table: 'l', name: 'label', type: 'text' }])
    large.args[1].value = 'x' * (JedNative::CompiledExpression::MAX_POOL_BYTES + 1)
    assert(current.native_compiled_join_predicate(large).nil?, 'join compiler ignored literal byte limit')
  end

  def acquisition(current, node, input_size)
    preparations = 0
    trace = TracePoint.new(:call) do |event|
      preparations += 1 if event.self.equal?(JedNative::CompiledExpression) && event.method_id == :prepare
    end
    kernel = trace.enable { current.native_compiled_join_predicate(node, input_size: input_size) }
    [kernel, preparations]
  ensure
    trace&.disable
  end

  def simple_admission
    threshold = JedNative::CompiledPlans::MIN_SIMPLE_JOIN_PREDICATE_INPUTS
    assert(threshold == 128 && JedNative::CompiledPlans::MIN_JOIN_PREDICATE_CANDIDATES == 16,
      'join input admission boundaries changed')
    %w[i16 i32 i64].each do |type|
      columns = COLUMNS.map { |column| column[:type] == 'i32' ? column.merge(type: type) : column }
      %w[= <> != < <= > >=].each do |operator|
        current = engine
        node, = expression("l.id #{operator} r.id", columns: columns)
        [0, 15, 16, threshold - 1].each do |size|
          2.times do
            assert(acquisition(current, node, size) == [nil, 0], 'cheap integer predicate reached the emitter')
          end
        end
        assert(!current.instance_variable_defined?(:@native_compiled_join_predicates),
          'rejected cheap predicate occupied a cache entry')
        assert(acquisition(current, node, threshold) == [nil, 1], 'large predicate lost second-use admission')
        kernel, preparations = acquisition(current, node, threshold)
        assert(kernel && preparations == 1, 'large integer predicate did not compile')
        assert(acquisition(current, node, threshold - 1) == [nil, 0],
          'a warmed kernel bypassed the cheap-input guard')
        assert(acquisition(current, node, nil) == [kernel, 1], 'unknown input lost existing admission')
        current.instance_variable_set(:@native_compilation_immediate, true)
        assert(acquisition(current, node, 0) == [kernel, 1], 'immediate compilation did not bypass the input guard')
        %i[@native_compilation_disabled @native_join_compilation_disabled].each do |flag|
          current.instance_variable_set(flag, true)
          assert(acquisition(current, node, threshold) == [nil, 0], "#{flag} lost precedence over immediate compilation")
          current.instance_variable_set(flag, false)
        end
      end
    end

    # Literal and parameter leaves are cheap too. More substantial integer
    # expressions, boolean control flow and C text comparisons remain eligible.
    [
      ['l.id=1', COLUMNS, [], false],
      ['l.id=$1', COLUMNS, ['i32'], false],
      ['$1=$2', [], %w[i32 i32], false],
      ['l.id+1=r.id', COLUMNS, [], true],
      ['l.id::i64=r.id', COLUMNS, [], true],
      ['-l.id=r.id', COLUMNS, [], true],
      ['l.flag AND r.flag', COLUMNS, [], true],
      ['l.id=r.id AND abs(l.id-r.id)<50', COLUMNS, [], true],
      ['l.label=r.label', [{ table: 'l', name: 'label', type: 'text' },
                          { table: 'r', name: 'label', type: 'text' }], [], true]
    ].each do |sql, columns, types, admitted|
      current = engine(types: types)
      node, = expression(sql, columns: columns, types: types)
      cold, first_count = acquisition(current, node, 16)
      warm, second_count = acquisition(current, node, 16)
      assert(cold.nil? && !!warm == admitted && [first_count, second_count] == (admitted ? [1, 1] : [0, 0]),
        "cheap predicate classification changed #{sql}")
    end

    current = engine
    node, = expression('l.id=r.id')
    assert(acquisition(current, node, 16) == [nil, 0], 'initial simple expression was not skipped')
    arithmetic, = expression('l.id+1=r.id')
    original = node.args.first
    node.args[0] = arithmetic.args.first
    assert(acquisition(current, node, 16) == [nil, 1], 'cheap rejection stuck after shape mutation')
    kernel, = acquisition(current, node, 16)
    assert(kernel && kernel.call(current, [1, nil, 2, nil], []), 'mutated arithmetic predicate did not execute')
    node.args[0] = original
    assert(acquisition(current, node, 16) == [nil, 0], 'shape mutation reused the arithmetic kernel')
    text, = expression('l.label=r.label',
      columns: [{ table: 'l', name: 'label', type: 'text' }, { table: 'r', name: 'label', type: 'text' }])
    node.args = text.args
    node.extra = text.extra
    assert(acquisition(current, node, 16) == [nil, 1], 'integer-to-text mutation kept the cheap classification')
    text_kernel, = acquisition(current, node, 16)
    assert(text_kernel && text_kernel.call(current, ['é', 'é'], []), 'mutated text predicate did not execute')
    current.instance_variable_set(:@native_text_compilation_disabled, true)
    assert(acquisition(current, node, 16).first.nil?, 'text disable ignored a mutated warm predicate')

    # The classifier is conservative about custom containers and the current
    # registry. Such shapes still reach the ordinary emitter and its guards.
    node, = expression('l.id=r.id')
    expression_class = Class.new(JedNative::Expression)
    array_class = Class.new(Array)
    [expression_class.new(**node.to_h),
     node.dup.tap { |copy| copy.args = [expression_class.new(**node.args.first.to_h), node.args.last] },
     node.dup.tap { |copy| copy.args = array_class.new(node.args) }].each do |variant|
      owner = engine
      assert(acquisition(owner, variant, 16) == [nil, 1], 'custom expression/container was classified as an exact simple tree')
      assert(acquisition(owner, variant, 16).first, 'custom expression/container lost existing emitter admission')
    end
    %w[boolean i32].each do |type|
      owner = engine
      acquisition(owner, node, threshold)
      old, = acquisition(owner, node, threshold)
      registry = owner.instance_variable_get(:@types)
      registry[type] = { kind: :enum }
      assert(acquisition(owner, node, 16) == [nil, 1] && acquisition(owner, node, threshold) == [nil, 1],
        'registry mutation bypassed the emitter type guard or reused a cached predicate')
      registry.delete(type)
      assert(acquisition(owner, node, 16) == [nil, 0] && acquisition(owner, node, threshold) == [old, 1],
        'restoring the registry lost current-shape classification or a valid kernel')
    end

    # Admission does not evaluate parameters or touch rows. Compare every
    # small cost/lifetime prefix on both sides of the new boundary, including
    # a contextual cast failure and a deferred right-column failure.
    ordinary, = expression('l.id=r.id')
    contextual, = expression('l.id=$1', types: ['i32'])
    contextual.args.last.type = 'i16'
    contextual.args.last.extra = { context_type: 'i16' }
    [[ordinary, [1, nil, 1, nil], [], [], nil],
     [ordinary, [nil, nil, 1, nil], [], [], 2],
     [contextual, [1, nil, nil, nil], [40_000], ['i64'], nil]].each do |predicate, row, params, types, failure|
      [16, threshold - 1, threshold, nil].each do |size|
        owner = engine(params: params, types: types)
        acquisition(owner, predicate, size)
        compiled, = acquisition(owner, predicate, size)
        assert(owner.cost.zero? && owner.lifetime_cost.zero?, 'admission evaluated or charged a predicate')
        expected = scalar_outcome(predicate, nil, row, params, types, failure, 0, 0, 0)
        assert(expected[0, 2] == [:error, '22003'], 'contextual parameter fixture lost its narrowing error') if predicate.equal?(contextual)
        [[0, 0, 0], [1, 0, 0], [0, 8, 7], [1, 8, 7]].each do |guards|
          original = scalar_outcome(predicate, nil, row, params, types, failure, *guards)
          actual = scalar_outcome(predicate, compiled, row, params, types, failure, *guards)
          assert(actual == original, "cheap predicate changed value/error/cost prefix #{[size, guards, expected].inspect}")
        end
      end
    end
  end

  def traced
    kernels, counts, scratch = {}, Hash.new(0), []
    trace = TracePoint.new(:call, :return) do |event|
      if event.event == :return && %i[native_compiled_join_predicate plan_test].include?(event.method_id)
        kernel = event.return_value
        kernels[kernel.object_id] = kernel if kernel && !kernel.is_a?(JedNative::PlanKernels::RowValue)
      elsif event.event == :call
        counts[:kernel] += 1 if event.method_id == :call && kernels[event.self.object_id].equal?(event.self)
        counts[:probe] += 1 if event.method_id == :each_match && event.binding.local_variable_get(:input).nil?
        counts[:spilled_table] += 1 if event.method_id == :initialize && event.self.is_a?(JedNative::PlanRelations::SpilledJoinTable)
        if event.defined_class == JedNative::ScratchFile && event.method_id == :append
          counts[:scratch] += 1
          scratch << event.self unless scratch.include?(event.self)
        end
      end
    end
    value = trace.enable { yield }
    [value, counts, kernels.values, scratch]
  ensure
    trace&.disable
  end

  # A step that can test only a few pairs of rows does not compile its test.
  def candidate_gate(database)
    session = database.session
    session.execute_script('CREATE TABLE jp_few(id i32 PRIMARY KEY); CREATE TABLE jp_many(id i32 PRIMARY KEY)')
    session.execute('INSERT INTO jp_few VALUES (1),(2)')
    session.execute("INSERT INTO jp_many SELECT g FROM generate_series(1,#{JedNative::CompiledPlans::MIN_JOIN_PREDICATE_CANDIDATES}) g")
    [['jp_few', false], ['jp_many', true]].each do |table, compiled|
      statement = session.prepare("SELECT count(*) FROM #{table} l JOIN #{table} r ON l.id + r.id > 0")
      2.times { session.execute_prepared(statement) }
      _, counts = traced { session.execute_prepared(statement) }
      assert(counts[:kernel].positive? == compiled, "candidate gate changed admission of #{table}")
    end
  ensure
    session&.close
  end

  def setup(database)
    database.execute_script(<<~SQL)
      CREATE TABLE jp_l(id i32 PRIMARY KEY,k i32,label text,flag boolean);
      CREATE TABLE jp_r(id i32 PRIMARY KEY,k i32,label text,flag boolean);
      CREATE TABLE jp_h(id i32 PRIMARY KEY,k i32,label text,flag boolean);
      CREATE TABLE jp_empty(id i32 PRIMARY KEY,k i32);
      INSERT INTO jp_l VALUES(1,2,'a',TRUE),(2,5,'b',NULL),(3,9,'c',FALSE),(4,NULL,'d',TRUE),(5,4,'same',TRUE);
      INSERT INTO jp_r VALUES(2,2,'x',TRUE),(4,4,'same',NULL),(5,5,'b',FALSE),(6,2,'é',TRUE),(7,NULL,'null',TRUE);
      INSERT INTO jp_h VALUES(2,2,'x',TRUE),(4,4,'same',NULL),(5,5,'b',FALSE),(6,2,'é',TRUE),(7,NULL,'null',TRUE);
      CREATE INDEX jp_r_k ON jp_r(k);
    SQL
  end

  def session(database, disabled: false)
    database.session.tap do |current|
      current.engine.instance_variable_set(:@native_join_compilation_disabled, disabled)
      # Exercise the new dispatch on tiny fixtures; normal threshold and
      # second-use behavior are independently checked above.
      current.engine.instance_variable_set(:@native_compilation_immediate, true)
    end
  end

  def outcome(current, statement, sql, params, api, collect: false, take: nil)
    prior, phase, values, checkpoints = current.lifetime_cost, :admission, [], []
    result = api.to_s.end_with?('_prepared') ? current.public_send(api, statement, *params) : current.public_send(api, sql, *params)
    phase = :pull
    if result.is_a?(JedNative::Rows) && !collect
      result.each do |row|
        values << metadata(row.to_a)
        checkpoints << [result.cost, current.lifetime_cost - prior]
        break if take && values.length >= take
      end
    else
      values = metadata(result.rows)
    end
    [:rows, values, result.columns, result.column_types, checkpoints, result.cost, current.lifetime_cost - prior]
  rescue JedNative::Error => error
    [:error, phase, error.sqlstate, error.message, values, checkpoints, result&.cost || current.engine.cost, current.lifetime_cost - prior]
  ensure
    result&.close
  end

  def compare(database, sql, params = [], api: :query_prepared, setting: nil, limit: 0, collect: false, take: nil, positive: false, path: nil, callbacks: nil)
    observations = [true, false].map do |disabled|
      current = session(database, disabled: disabled)
      statement = current.prepare(sql)
      3.times { outcome(current, statement, sql, params, api) }
      current.public_send("#{setting}=", setting == :lifetime_max_cost ? current.lifetime_cost + limit : limit) if setting
      callbacks&.clear
      value, counts, kernels, scratch = traced { outcome(current, statement, sql, params, api, collect: collect, take: take) }
      value << callbacks.dup if callbacks
      assert(counts[:kernel].zero?, 'disabled join tier executed a cached kernel') if disabled
      assert(counts[:kernel].positive?, "join fixture did not execute a kernel: #{api} #{sql}") if positive && !disabled
      assert(counts[path].positive?, "join fixture missed #{path}: #{api} #{sql}") if path
      assert(scratch.all? { |file| file.instance_variable_get(:@file).nil? }, 'join drain/close/error retained a scratch file')
      [value, counts, kernels]
    ensure
      current&.close
    end
    assert(observations[0][0] == observations[1][0],
      "join predicate changed #{api} #{sql} #{setting}=#{limit}: #{observations.map(&:first).inspect}")
    observations.last
  end

  def public_paths(database, disk:)
    cases = [
      ['SELECT l.id,r.id FROM jp_l l JOIN jp_r r ON r.id=l.k ORDER BY l.id LIMIT 2', [], :probe],
      ['SELECT l.id,r.id FROM jp_l l LEFT JOIN jp_r r ON r.id=l.k AND l.label<>r.label ORDER BY l.id,r.id', [], nil],
      ['SELECT l.id,r.id FROM jp_l l LEFT JOIN jp_r r ON r.id=l.k WHERE r.id IS NULL ORDER BY l.id', [], nil],
      ['SELECT l.id,r.id FROM jp_l l JOIN jp_r r ON l.id+r.id>$1 ORDER BY l.id,r.id', [8], nil],
      ['SELECT l.id,r.id FROM jp_l l LEFT JOIN jp_h r ON l.k=r.k AND l.label<>r.label ORDER BY l.id,r.id', [], nil],
      ['SELECT l.id,r.id,c.id FROM jp_l l JOIN jp_r r ON l.k=r.k JOIN jp_r c ON c.id=r.id AND l.id+c.id>$1 ORDER BY l.id,r.id,c.id', [4], nil],
      ['SELECT l.id,r.id,c.id FROM jp_l l LEFT JOIN jp_r r ON l.k=r.k LEFT JOIN jp_r c ON c.id=r.id AND l.flag ORDER BY l.id,r.id,c.id', [], nil],
      ['SELECT l.id,r.id FROM jp_l l FULL JOIN jp_r r ON l.id+r.id=7 ORDER BY l.id,r.id', [], nil],
      ["SELECT l.id,r.label FROM jp_l l JOIN jp_r r ON l.label<r.label AND r.label LIKE 's%' ORDER BY l.id,r.id", [], nil],
      ['SELECT l.id,count(r.id) FROM jp_l l LEFT JOIN jp_r r ON r.id=l.k GROUP BY l.id ORDER BY l.id', [], :probe],
      ['SELECT l.id,count(r.id) FROM jp_l l LEFT JOIN jp_h r ON l.k=r.k AND l.label<>r.label GROUP BY l.id ORDER BY l.id', [], disk ? :spilled_table : nil]
    ]
    APIS.each do |api|
      cases.each { |sql, params, path| compare(database, sql, params, api: api, positive: true, path: path) }
      exact, = compare(database, *cases.first.take(2), api: api)
      assert(exact[1] == [[1, 2], [2, 5]] && exact[-2] == 11, 'index top-N fixture lost its shared cost')
      compare(database, 'SELECT l.id,e.id FROM jp_l l LEFT JOIN jp_empty e ON l.id=e.id ORDER BY l.id', api: api)
    end
    if disk
      _, counts = compare(database, *cases.last.take(2), positive: true, path: :spilled_table)
      assert(counts[:scratch].positive?, 'small-work_mem fixture did not spill')
    end
  end

  def public_guards(database)
    cases = [
      ['SELECT l.id,r.id FROM jp_l l JOIN jp_r r ON r.id=l.k ORDER BY l.id LIMIT 2', []],
      ['SELECT l.id,r.id FROM jp_l l LEFT JOIN jp_r r ON l.id=r.id AND 10/(r.id-4)>0 ORDER BY l.id', []]
    ]
    cases.each do |sql, params|
      complete, = compare(database, sql, params)
      APIS.each do |api|
        %i[max_cost lifetime_max_cost].each do |setting|
          (1..complete[-2] + 1).each { |limit| compare(database, sql, params, api: api, setting: setting, limit: limit) }
        end
      end
    end
    sql = 'SELECT l.id,count(r.id) FROM jp_l l LEFT JOIN jp_r r ON l.k=r.k AND l.label<>r.label GROUP BY l.id ORDER BY l.id'
    [1, 127, 512, 4096, 65_536].each do |limit|
      %i[query_prepared execute_prepared].each do |api|
        compare(database, sql, api: api, setting: :max_query_memory_bytes, limit: limit, collect: true)
      end
    end
    compare(database, sql, take: 1)
  end

  def fallback
    callbacks = []
    environment = JedNative::Environment.new.register_function(name: 'jp_probe', args: ['i32'], returns: 'i32', cost: 3) do |value|
      callbacks << value
      raise JedNative::Error.new('22023', 'join callback failed') if value == 7
      value
    end
    JedNative.memory(environment: environment) do |database|
      setup(database)
      APIS.each do |api|
        _, calls = compare(database, 'SELECT l.id,r.id FROM jp_l l JOIN jp_r r ON jp_probe(l.id+r.id)>0 ORDER BY l.id,r.id',
          api: api, callbacks: callbacks)
        assert(calls[:kernel].zero?, 'host ON expression partially compiled')
        compare(database, 'SELECT l.id,r.id FROM jp_l l JOIN jp_r r ON l.id+r.id>(SELECT max(id) FROM jp_l) ORDER BY l.id,r.id', api: api)
      end
    end
  end

  def snapshots(database)
    reader, writer = session(database), database.session
    sql = 'SELECT l.id,r.id FROM jp_l l LEFT JOIN jp_r r ON l.k=r.k AND l.id+r.id>$1 ORDER BY l.id,r.id'
    statement = reader.prepare(sql)
    3.times { reader.query_prepared(statement, 0).rows }
    before = reader.query_prepared(statement, 0).rows
    second = reader.query_prepared(statement, 8).rows
    cursor, pending = reader.query_prepared(statement, 0), reader.query_prepared(statement, 8)
    first = cursor.next.to_a
    writer.execute("UPDATE jp_r SET k=99 WHERE id=2")
    fresh = reader.query_prepared(statement, 0).rows
    assert(fresh != before && [first, *cursor.map(&:to_a)] == before && pending.rows == second,
      'join kernel captured stale rows/bindings or lost a cursor snapshot')
    admitted = reader.query_prepared(statement, 0)
    reader.revoke(:select, 'jp_r')
    denied = outcome(reader, statement, sql, [0], :query_prepared)
    assert(denied[0] == :error && denied[2] == '42501' && admitted.rows == fresh,
      'join kernel bypassed fresh privileges or changed captured capabilities')
    reader.reset_privileges
    captured = reader.query_prepared(statement, 0)
    writer.execute('DROP TABLE jp_r')
    writer.execute('CREATE TABLE jp_r(id i16 PRIMARY KEY,k i16,label text,flag boolean)')
    writer.execute("INSERT INTO jp_r VALUES(1,2,'new',TRUE)")
    assert(reader.query_prepared(statement, 0).rows != fresh && captured.rows == fresh, 'join kernel reused stale schema')
  ensure
    [cursor, pending, admitted, captured, reader, writer].each { |item| item&.close }
  end

  def detached_kernel
    current = engine(params: [+'value'], types: ['text'])
    current.instance_variable_set(:@native_compilation_immediate, true)
    node, = expression("l.label=$1", columns: [{ table: 'l', name: 'label', type: 'text' }], types: ['text'])
    row, params = [+'value'], current.instance_variable_get(:@params)
    kernel = current.native_compiled_join_predicate(node)
    kernel.call(current, row, params)
    [kernel, [current, node, row, params, params.first].map { |object| WeakRef.new(object) }]
  end

  def run
    scalar_semantics
    cache_admission
    simple_admission
    [false, true].each do |disk|
      Dir.mktmpdir('jed-compiled-join-') do |directory|
        database = disk ? JedNative.create(File.join(directory, 'fixture.jed'), locking: :exclusive, work_mem: 128) : JedNative.memory
        setup(database)
        public_paths(database, disk: disk)
        public_guards(database)
        snapshots(database)
        candidate_gate(database)
      ensure
        database&.close
      end
    end
    fallback
    kernel, references = Thread.new { detached_kernel }.value
    3.times { GC.start }
    assert(references.none?(&:weakref_alive?), 'join kernel retained engine, expression, row or bindings')
    assert(kernel.call(engine, ['value'], ['value']), 'detached join kernel lost usability')
    puts 'ruby-native compiled join predicates: ON control flow, costs, outer joins, spill paths, bounded cache and lifetime passed'
  end
end

NativeCompiledJoinPredicateTests.run
