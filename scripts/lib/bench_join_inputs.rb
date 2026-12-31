# frozen_string_literal: true

require_relative "bench_join_boundaries"

# Join producers supply the same logical slots to each consumer. The
# expected multiset comes from the fixture arithmetic, independent of SQL
# planning, join strategy, output order and the three implementations.
module BenchJoinInputs
  module_function

  Case = Struct.new(:query, :method, :strategy, :probes, :matches, :fold, :groups, :checksum, :pair,
                    :projected, :owned, :access, :hits, :steps, :components, :materialized_input, keyword_init: true)
  Match = Struct.new(:bucket, :terms, :bodies, :key)
  FORMS = %w[direct derived inline materialized].freeze
  ORDINARY = %w[inner left residual].freeze
  EXISTENCE = %w[semi anti].freeze
  SOURCES = {
    "large" => ORDINARY + EXISTENCE, "hash" => ORDINARY + EXISTENCE,
    "host" => %w[inner left], "pk" => %w[inner left], "cover" => ORDINARY,
    "fetch" => ORDINARY + EXISTENCE, "nested" => %w[residual]
  }.freeze

  # Fixture, logical joins, physical strategies, cardinalities starting
  # with the driver, and secondary index hits before ON rejection.
  # The large and reordered plans drive from d even though SQL starts at s.
  MULTI = {
    "star" => ["hash", %i[key key], %w[hash hash], [128, 192, 384]],
    "chain" => ["hash", %i[key next], %w[hash hash], [128, 192, 384]],
    "large" => ["large", %i[key next], %w[hash hash], [96, 192, 12288]],
    "deep" => ["hash", %i[key next next next], %w[hash hash hash hash], [128, 192, 384, 768, 1536]],
    "host" => ["host", %i[key next], %w[hash hash], [128, 192, 384]],
    "reordered" => ["hash", %i[key same], %w[index hash], [96, 96, 192]],
    "mixed" => ["hash", %i[key left_same], %w[hash index], [128, 192, 192]],
    "outer" => ["hash", %i[left_key left_next], %w[nested nested], [128, 224, 416]],
    "residual" => ["hash", %i[key left_residual], %w[hash nested], [128, 192, 288]],
    "preserved" => ["hash", %i[left_key left_pk], %w[nested index], [128, 224, 224]],
    "primary" => ["pk", %i[pk same same same], %w[index index index index], [128, 126, 126, 126, 126]],
    "cover" => ["cover", %i[key next], %w[index index], [128, 192, 384], 576],
    "fetch" => ["fetch", %i[key next], %w[index index], [128, 192, 384], 576],
    "nullable" => ["fetch", %i[left_residual left_next], %w[index index], [128, 176, 320], 480],
    "hybrid" => ["hash", %i[key left_residual left_same], %w[hash nested index], [128, 192, 288, 288]]
  }.freeze

  # Repeat the consumer cross product with keys from each bytewise
  # layout. The combined key needs both components to distinguish rows.
  KEY_INPUTS = {
    "large" => ["large", "text"], "hash" => ["hash", "bytea"],
    "host" => ["host", "label"], "raw" => ["hash", "rawbytes"],
    "pk" => ["pk", "text"], "cover" => ["cover", "rawbytes"],
    "fetch" => ["fetch", "bytea"], "nested" => ["nested", "text"],
    "compound" => ["hash", "text"]
  }.freeze
  MULTI_KEYS = {
    "star" => "text", "chain" => "bytea", "large" => "text", "deep" => "rawbytes",
    "host" => "label", "reordered" => "text", "mixed" => "bytea", "outer" => "label",
    "residual" => "rawbytes", "preserved" => "text", "primary" => "rawbytes",
    "cover" => "rawbytes", "fetch" => "bytea", "nullable" => "label", "hybrid" => "text"
  }.freeze

  def multi_relation(edges)
    sql = +"s"
    names = %w[s d e f g]
    edges.each_with_index do |edge, i|
      prev, name = names[i, 2]
      sql << " LEFT" if edge.to_s.start_with?("left_")
      sql << " JOIN d#{i.zero? ? '' : " #{name}"} ON "
      sql << case edge
             when :key, :left_key then "#{name}.k=s.k"
             when :next, :left_next then "#{name}.k=#{prev}.k"
             when :pk, :left_pk then "#{name}.id=s.k"
             when :same, :left_same then "#{name}.id=#{prev}.id"
             when :left_residual then "#{name}.k=#{prev}.k AND #{name}.id<>s.id"
             else raise "unknown edge #{edge}"
             end
    end
    [sql, names.drop(1).take(edges.size).map { |name| "#{name}.w" }]
  end

  # Enumerate matching fixture IDs in logical order. NULL from an
  # earlier LEFT JOIN can miss again or be bypassed by a star edge.
  def multi_expected(edges, probes, payload)
    (1..probes).flat_map do |id|
      k = id % 64
      key_hits = k.between?(1, 48) ? [k, k + 48] : []
      ids = [[]]
      edges.each do |edge|
        ids = ids.flat_map do |prefix|
          prev = prefix.last
          chained = prev ? [(prev - 1) % 48 + 1, (prev - 1) % 48 + 49] : []
          hits = case edge
                 when :key, :left_key then key_hits
                 when :next, :left_next then chained
                 when :pk, :left_pk then k.zero? ? [] : [k]
                 when :same, :left_same then [prev].compact
                 when :left_residual then (prefix.empty? ? key_hits : chained) - [id]
                 end
          hits = [nil] if hits.empty? && edge.to_s.start_with?("left_")
          hits.map { |hit| prefix + [hit] }
        end
      end
      ids.map { |row| match(id, row, payload) }
    end
  end

  # An injective spelling of the logical key, including a present
  # empty key and byte prefixes with embedded zero and high octets.
  def encoded_key(type, expr, compact = false)
    binary = %w[bytea rawbytes].include?(type)
    values = binary ? ["\\x", "\\xff", "\\xff00"] : ["", "漢", "漢字"]
    body = binary ? "'\\x00ff'||lpad((#{expr})::text,4,'0')" : "'漢字-'||(#{expr})::text"
    body = "(#{expr})::text" if compact
    "CASE (#{expr}) WHEN 1 THEN '#{values[0]}' WHEN 2 THEN '#{values[1]}' " \
      "WHEN 3 THEN '#{values[2]}' ELSE #{body} END::#{type}"
  end

  def fixture(source, probes, payload, type: nil, point: false, compound: false, compact: false,
              extra_columns: false, target_rows: nil)
    key = source == "host" ? "ord16" : "i32"
    outer = "nullif(g%64,0)"
    inner = "CASE WHEN g<=96 THEN (g-1)%48+1 ELSE g END"
    if type
      key = type
      # Adjacent IDs share a byte key. Only the second component
      # distinguishes them, so dropping it changes the fanout.
      if compound
        outer_seg = ",(#{outer})%2"
        inner_seg = ",(#{inner})%2"
        outer = "(#{outer})+(#{outer})%2"
        inner = "(#{inner})+(#{inner})%2"
      end
      outer = encoded_key(type, outer, compact)
      inner = encoded_key(type, inner, compact)
    elsif source == "host"
      outer = "('#'||(#{outer})::text)::ord16"
      inner = "('#'||(#{inner})::text)::ord16"
    end
    rows = target_rows || (%w[pk cover fetch].include?(source) ? 4096 : 96)
    if extra_columns
      extra = ", seq i32, x f64, f bool, a numeric(12,2)"
      fields = ", g%128, g::f64, g%2=0, g::numeric(12,2)"
    end
    if payload
      driver = ",CASE WHEN g%11=0 THEN NULL WHEN g%7=0 THEN '' ELSE '漢'||(g%3)::text END," \
               "CASE WHEN g%5=0 THEN NULL WHEN g%13=0 THEN '\\x'::rawbytes WHEN g%2=0 THEN '\\x00ff'::rawbytes ELSE '\\x00'::rawbytes END"
      target = ",CASE WHEN g%13=0 THEN NULL WHEN g%5=0 THEN ''::label ELSE ('é'||(g%4)::text)::label END," \
               "CASE WHEN g%7=0 THEN NULL WHEN g%11=0 THEN '\\x'::bytea WHEN g%3=0 THEN '\\xff00'::bytea ELSE '\\xff'::bytea END"
    end
    seg = ", seg i32" if compound
    id_type = point ? type : "i32"
    id = point ? encoded_key(type, "g") : "g"
    setup = [
      "CREATE TABLE s(id i32 PRIMARY KEY, k #{key}#{seg}, v i64, b i32#{', t text, r rawbytes' if payload}#{extra})",
      "INSERT INTO s SELECT g,#{outer}#{outer_seg},CASE WHEN g%7<>0 THEN (g-42)::i64 END,g%8#{driver}#{fields} FROM generate_series(1,#{probes}) g",
      "CREATE TABLE d(id #{id_type} PRIMARY KEY, k #{key}#{seg}, w i64#{', l label, m bytea' if payload})",
      "INSERT INTO d SELECT #{id},#{inner}#{inner_seg},CASE WHEN g%11<>0 THEN (g-7)::i64 END#{target} FROM generate_series(1,#{rows}) g"
    ]
    setup << "CREATE INDEX dest ON d(k,w)" if source == "cover"
    setup << "CREATE INDEX dest ON d(k)" if source == "fetch"
    setup + ["ANALYZE s", "ANALYZE d"]
  end

  def relation(source, kind)
    eq = source == "pk" ? "d.id=s.k" : "d.k=s.k"
    if EXISTENCE.include?(kind)
      return "s WHERE #{'NOT ' if kind == 'anti'}EXISTS (SELECT 1 FROM d WHERE #{eq})"
    end
    sql = "s #{'LEFT ' unless kind == 'inner'}JOIN d ON #{eq}"
    sql += source == "nested" ? " AND d.w>s.v" : " AND d.id<>s.id" if kind == "residual"
    sql
  end

  # Each key 1..48 occurs twice, except for unique primary key probes.
  # Key zero denotes NULL on the outer side. Unrelated rows above 96
  # make indexed access competitive without changing any match.
  def expected(source, kind, probes, payload = nil)
    (1..probes).flat_map do |id|
      k = id % 64
      v = (id % 7).zero? ? nil : id - 42
      matches = if k.zero?
                  []
                elsif source == "pk"
                  [k]
                elsif k <= 48
                  [k, k + 48]
                else
                  []
                end
      if EXISTENCE.include?(kind)
        next [] unless matches.empty? == (kind == "anti")
        next [match(id, [], payload)]
      end
      hits = matches.filter_map do |i|
        w = (i % 11).zero? ? nil : i - 7
        if kind == "residual"
          next unless source == "nested" ? w && v && w > v : id != i
        end
        match(id, [i], payload)
      end
      hits << match(id, [nil], payload) if kind != "inner" && hits.empty?
      hits
    end
  end

  def match(id, ids, payload)
    terms = [(id % 7).zero? ? nil : id - 42]
    terms.concat(ids.empty? ? [1] : ids.map { |i| i - 7 if i && i % 11 != 0 })
    bodies = []
    if payload
      bodies << (id % 7 == 0 ? "" : "漢#{id % 3}" unless id % 11 == 0)
      bodies << (id % 13 == 0 ? "".b : id.even? ? "\x00\xff".b : "\x00".b unless id % 5 == 0)
      unless payload == :driver
        ids.each do |i|
          bodies << (i % 5 == 0 ? "" : "é#{i % 4}" if i && i % 13 != 0)
          bodies << (i % 11 == 0 ? "".b : i % 3 == 0 ? "\xff\x00".b : "\xff".b if i && i % 7 != 0)
        end
      end
    end
    Match.new(id % 8, terms, bodies, (id % 64).nonzero?)
  end

  def body_keys(slots)
    slots.size <= 4 ? slots : slots.first(2) + slots.last(2)
  end

  def answer(rows, exists, grouped, filtered)
    groups = rows.group_by do |row|
      next unless grouped
      row.bodies.empty? ? row.bucket % 4 : body_keys(row.bodies)
    end
    groups.map do |key, group|
      values = group.filter_map do |row|
        args = row.terms
        args.sum * 3 if args.all? && (!filtered || args.first.positive?)
      end
      fields = grouped && group.first.bodies.empty? ? [key] : []
      fields << (values.empty? ? "NULL" : values.sum)
      fields << group.count { |row| row.bucket < 4 && (exists ? row.terms.first : row.terms.last) } if filtered
      group.first.bodies.each_index { |i| fields << group.count { |row| row.bodies[i] } }
      fields << group.size
    end
  end

  # Unordered numeric rows use the sum of the drivers' FNV-1a hashes.
  def checksum(rows)
    mask = (1 << 64) - 1
    total = rows.sum do |fields|
      (fields.join("\x1f") + "\x1f\x1e").each_byte.reduce(0xcbf29ce484222325) do |h, byte|
        ((h ^ byte) * 0x100000001b3) & mask
      end
    end
    "%016x" % (total & mask)
  end

  def statement(from, exists, form, grouped, filtered, side, operands, bodies)
    prefix = ""
    b, v = %w[s.b s.v]
    unless form == "direct"
      aliases = %w[z z1 z2 z3].take(operands.size)
      slots = operands.zip(aliases).map { |expr, name| "#{expr} AS #{name}" }
      slots.concat(bodies.each_with_index.map { |expr, i| "#{expr} AS body#{i}" }.reverse)
      bodies = bodies.each_index.map { |i| "body#{i}" }
      slots = (slots + ["s.v AS x", "s.b AS y"]).join(",")
      operands = aliases
      body = "SELECT #{slots} FROM #{from}"
      if form == "derived"
        from = "(#{body}) p"
      else
        prefix = "WITH p AS #{'NOT ' if form == 'inline'}MATERIALIZED (#{body}) "
        from = "p"
      end
      b, v = %w[y x]
    end
    arg = ([v] + (exists ? ["1"] : operands)).join("+")
    product = side == "lane" ? "lane_scale(#{arg},3)" : "(#{arg})*3"
    condition = filtered ? " FILTER (WHERE #{v}>0)" : ""
    keys = bodies.empty? ? ["#{b}%4"] : body_keys(bodies)
    result = grouped && bodies.empty? ? keys.dup : []
    result << "(sum(#{product})#{condition})::i64" unless side == "counts"
    result << "count(#{exists ? v : operands.last}) FILTER (WHERE #{b}<4)" if filtered
    bodies.each { |expr| result << "count(#{expr})" }
    result << "count(*)"
    "#{prefix}SELECT #{result.join(',')} FROM #{from}#{" GROUP BY #{keys.join(',')}" if grouped}"
  end

  def cases
    result = {}
    add_sources(result, :integer)
    add_sources(result, :payload)
    add_sources(result, :key)
    add_boundaries(result)
    raise "incomplete join matrix" unless result.size == 2584
    result
  end

  # The existing covering gather decodes integer keys. A secondary
  # entry containing a byte key still requires a table fetch.
  def access_path(source, keyed)
    return "scan/covering" if source == "cover" && !keyed
    "scan/index" if %w[cover fetch].include?(source)
  end

  def add_sources(result, mode)
    keyed = mode == :key
    payload = mode != :integer
    (keyed ? KEY_INPUTS.keys : SOURCES.keys).each do |name|
      source, type = keyed ? KEY_INPUTS.fetch(name) : [name, nil]
      compound = name == "compound"
      kinds = compound ? ORDINARY : SOURCES.fetch(source)
      probes = source == "large" ? 4096 : 128
      setup = fixture(source, probes, payload, type: type, point: keyed && source == "pk", compound: compound)
      strategy = case source
                 when "pk", "cover", "fetch" then "index"
                 when "nested" then "nested"
                 else "hash"
                 end
      kinds.each do |kind|
        exists = EXISTENCE.include?(kind)
        method = if exists
                   "#{strategy == 'index' ? 'Index Only' : 'Hash'} #{kind.capitalize} Join"
                 elsif strategy == "hash"
                   "Hash Join"
                 else
                   "Nested Loop"
                 end
        bodies = payload && (source == "cover" || exists ? :driver : :both)
        rows = expected(source, kind, probes, bodies)
        access = exists ? nil : access_path(source, keyed)
        hits = access && expected(source, "inner", probes).size
        from = relation(source, kind)
        from += " AND d.seg=s.seg" if compound
        add_consumers(result, name, kind, setup, from, exists ? [] : ["d.w"], rows, probes,
                      method: method, strategy: strategy, access: access, hits: hits, payload: bodies, keyed: keyed,
                      components: compound ? 2 : nil)
      end
    end
    MULTI.each do |name, (source, edges, strategies, sizes, hits)|
      probes = source == "large" ? 4096 : 128
      steps = strategies.zip(sizes, sizes.drop(1))
      bodies = payload && (source == "cover" ? :driver : :both)
      rows = multi_expected(edges, probes, bodies)
      raise "bad #{name} cardinality: #{rows.size}" unless rows.size == sizes.last
      from, operands = multi_relation(edges)
      type = keyed ? MULTI_KEYS.fetch(name) : nil
      # Shorter text keys retain the reordered plans in the two
      # fixtures that exercise a build before the driver scan.
      setup = fixture(source, probes, payload, type: type, point: keyed && edges.intersect?(%i[pk left_pk]),
                      compact: %w[large reordered].include?(name))
      add_consumers(result, "multi", name, setup, from, operands, rows, steps.sum { |step| step[1] },
                    steps: steps, access: access_path(source, keyed), hits: hits, payload: bodies, keyed: keyed)
    end
  end

  def add_consumers(result, source, kind, setup, from, operands, rows, probes,
                    method: nil, strategy: nil, access: nil, hits: nil, steps: nil, payload:, keyed:, components: nil)
    exists = operands.empty?
    bodies = payload ? %w[s.t s.r] : []
    if payload == :both
      operands.each { |w| bodies.push(w.sub(/w$/, "l"), w.sub(/w$/, "m")) }
    end
    prefix = payload ? "join_payload" : "join"
    if keyed
      prefix = "join_key"
      # Group the key by its logical equivalence class. The fixture
      # spellings are injective apart from the compound key's low bit.
      bodies.unshift("s.k")
      rows.each do |row|
        key = row.key
        key += key % 2 if key && source == "compound"
        row.bodies.unshift(key)
      end
    end
    [false, true].repeated_permutation(2) do |grouped, filtered|
      output = answer(rows, exists, grouped, filtered)
      groups = output.size
      digest = checksum(output)
      (filtered ? FORMS : ["direct"]).each do |form|
        stem = [prefix, source, kind, grouped ? "group" : "whole", filtered ? "filtered" : "plain", form].join("_")
        sides = %w[sql lane]
        sides << "counts" if payload && !grouped && !filtered
        sides.each do |side|
          name = "#{stem}_#{side}"
          # Drop just the sum to isolate a bare validity reduction.
          expected = side == "counts" ? checksum(output.map { |row| row.drop(1) }) : digest
          query = {"name" => name, "kind" => "query", "dataset" => "scratch", "seed" => 30,
                   "warmup" => 4, "iterations" => 100_000, "unordered_rows" => true,
                   "expect_rows_per_iter" => groups, "setup_sql" => setup,
                   "sql" => statement(from, exists, form, grouped, filtered, side, operands, bodies)}
          result[name] = Case.new(query: query, method: method, strategy: strategy, probes: probes,
            matches: rows.size, fold: grouped ? "group" : "aggregate", groups: groups,
            checksum: expected, pair: side == "lane" ? "#{stem}_sql" : name,
            projected: form != "direct", owned: form == "materialized",
            access: access, hits: hits, steps: steps, components: components)
        end
      end
    end
  end

  def multi_failure(test, nodes, events)
    joins = nodes.select { |n| ["Nested Loop", "Hash Join"].include?(n[4]) }.reverse
    scans = nodes.select { |n| n[4].start_with?("Scan ") }
    return "incomplete join tree" unless joins.size == test.steps.size && scans.size == joins.size + 1
    return "driver cardinality" unless scans.first[6][0] == test.steps.first[1]
    test.steps.each_with_index do |(strategy, probes, outputs), i|
      join = joins[i]
      right = scans[i + 1]
      dynamic = right[5].start_with?("Index-nested-loop")
      actual = dynamic ? "index" : (join[4] == "Hash Join" ? "hash" : "nested")
      return "step #{i} strategy" unless actual == strategy
      return "step #{i} output" unless join[6][0] == outputs
      return "step #{i} probes" if dynamic && right[6][3] != probes
      return "step #{i} probes" if actual == "hash" && join[6][5] != probes
    end
    expected = test.steps.group_by(&:first).to_h do |strategy, steps|
      ["join/#{strategy}", [steps.size, steps.sum { |s| s[1] }]]
    end
    strategies = events.select { |e| e[0].start_with?("join/") && e[0] != "join/typed" }
    return "wrong prefix probes" unless strategies.to_h { |e| [e[0], e[1, 2]] } == expected
    typed = events.find { |e| e.first == "join/typed" }
    return "lost prefix matches" unless typed && typed[1, 3] == [joins.size, test.steps.sum(&:last), 0]
    nil
  end

  def sample_failure(tests, profiles, samples)
    test = tests.first
    nodes = profiles.fetch(test.query.fetch("name"))
    return "unequal SQL and callback profiles" unless nodes == profiles.fetch(test.pair)
    plans = nodes.slice_before { |n| n.first.zero? }.to_a
    return "wrong sample count" unless tests.size == plans.size && tests.size == samples.size
    tests.each_with_index do |expected, i|
      why = failure(expected, plans[i], samples[i][2])
      return "sample #{i + 1} #{why}" if why
    end
    nil
  end

  def failure(test, nodes, events)
    if test.steps
      why = multi_failure(test, nodes, events)
      return why if why
    else
      join = nodes.select { |n| n[4] == test.method || n[5].include?(test.method) }
      return "expected #{test.method} producing #{test.matches}" unless join.size == 1 && join.first[6][0] == test.matches
      if test.components && !join.first[5].split("; ").include?("keys=#{test.components}")
        return "wrong hash key component count"
      end
    end
    owned = nodes.filter_map { |n| n[6][0] if n[4].start_with?("CTE ") && n[5] == "materialized" }
    return "materialized cardinality" unless owned == (test.owned ? [test.matches] : Array(test.materialized_input))
    folds = nodes.filter_map { |n| n[6].take(2) if n[4] == "Aggregate" }
    return "logical fold counts" unless folds == [[test.groups, test.matches]]

    # A complete fold alone cannot rule out tuple construction while
    # reading the sources, probing, or passing matches to a projection.
    counts = events.to_h { |label, _, rows, rebuilt, _| [label, [rows, rebuilt]] }
    unless test.steps
      return "wrong probe count" unless counts.dig("join/#{test.strategy}", 0) == test.probes
      return "lost typed matches" unless counts["join/typed"] == [test.matches, 0]
    end
    return "wrong inner access" if test.access && counts.dig(test.access, 0) != test.hits
    scans = counts.select { |path, _| path.start_with?("scan/") }
    visits = scans.values.sum(&:first)
    # A point hit can share the driver's scan/column path.
    return "wrong point hits" if test.hits && !test.access && visits != test.probes + test.hits
    if test.steps || ["Hash Join", "Nested Loop"].include?(test.method)
      expected = nodes.sum { |node| node[4].start_with?("Scan ") ? node[6][1] : 0 }
      return "incomplete input scans" unless expected.positive? && visits == expected
    else
      # A semi or anti join's inner plan is hidden in the Filter.
      return "missing input scans" if visits < test.probes
    end
    return "rebuilt or unmeasured scan input" unless scans.values.all? { |_, rebuilt| rebuilt.zero? }
    return "incomplete projection" if test.projected && counts["project/typed"] != [test.matches, 0]
    filtered = nodes.sum { |node| node[4] == "Filter" ? node[6][1] : 0 }
    if test.steps && filtered.positive? && counts.fetch("filter/typed", [0]).first < filtered
      return "incomplete join filter"
    end
    return "fallback" if counts.keys.any? { |path| path.start_with?("fallback/") }
    counts.each do |path, (rows, rebuilt)|
      next if rows.zero? || !path.start_with?("filter/", "project/")
      return "row handover at #{path}" unless path.end_with?("/typed") && rebuilt.zero?
    end
    actual = counts.select { |path, _| path.start_with?("aggregate/", "group/") }
    allowed = ["#{test.fold}/typed", "#{test.fold}/packed"]
    return "lost batch" unless actual.all? { |path, (_, rebuilt)| allowed.include?(path) && rebuilt.zero? }
    "incomplete batch" unless actual.values.sum(&:first) == test.matches
  end
end
