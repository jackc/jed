# frozen_string_literal: true

# Vary one input or handoff at a time, keeping the aggregate consumer
# constant. Expected results come from fixture IDs, including missing
# positions and the first qualifying hit of a duplicate key.
module BenchJoinInputs
  module_function

  # PostgreSQL checksums over the medium workload's verification prefix.
  # Each sample lists group count, driver rows and all indexed prefix
  # cardinalities in physical order. Keep the original seed and bindings.
  TRACKER = {
    "issues_thread_text" => ["4b75fd83a0c35e13", [[34, 72, 165]]],
    "issues_statistics" => ["75cc9ed1290e2e64", [
      [4, 5, 17], [4, 5, 17], [4, 5, 17], [4, 5, 17],
      [3, 5, 17], [4, 5, 46], [4, 5, 17], [11, 83, 934]
    ]],
    "issues_team_cte" => ["88bd5ac5f99c1e31", [[4, 1, 10, 10, 160, 64, 64, 64, 64]]],
    "issues_team_flat" => ["88bd5ac5f99c1e31", [[4, 1, 10, 10, 160, 64, 64, 64, 64]]],
    "issues_triage" => ["23662563a7df1a34", [[1, 10, 45, 17, 17, 17, 17, 34, 20]]],
    "issues_release" => ["9b6a9217feed8239", [[3, 1, 104, 104, 33, 16, 16, 16, 16, 16, 16]]],
    "issues_handoffs" => ["ffe508131fd4e8d1", [[8, 2, 160, 120, 120, 58, 58]]],
    "issues_ownership" => ["d6687e33c7f7cd70", [[11, 10, 10, 28, 28, 28, 28]]]
  }.freeze

  def tracker_controls(entries)
    queries = entries.to_h { |entry| [entry.fetch("name"), entry] }
    TRACKER.to_h do |name, (checksum, samples)|
      query = queries.fetch(name).merge("iterations" => 100_000)
      tests = samples.map do |groups, *prefix|
        steps = prefix.each_cons(2).map { |from, to| ["index", from, to] }
        thread = name == "issues_thread_text"
        Case.new(query: query, steps: steps, probes: prefix.first, matches: prefix.last,
                 fold: name == "issues_triage" ? "aggregate" : "group", groups: groups,
                 checksum: checksum, pair: name, projected: query.fetch("sql").start_with?("WITH "),
                 access: thread ? "scan/index" : nil, hits: thread ? 836 : nil)
      end
      [name, tests]
    end
  end

  def add_boundaries(result)
    large = fixture("large", 4096, true, type: "text", extra_columns: true)
    indexed = fixture("fetch", 128, true, type: "text")
    join = "s JOIN d ON d.k=s.k"
    rows = expected("large", "inner", 4096)
    projected = "SELECT s.v+d.w AS x FROM #{join}"
    boundary(result, "computed", large, "(#{projected}) z", rows, arg: "x", projected: true)
    boundary(result, "input_derived", large, "(SELECT k,v FROM s) #{join}", rows)
    %w[inline materialized].each do |form|
      prefix = "WITH src AS #{'NOT ' if form == 'inline'}MATERIALIZED (SELECT k,v FROM s) "
      boundary(result, "input_#{form}", large, "src #{join}", rows, prefix: prefix,
               materialized: form == "materialized" ? 4096 : nil)
    end
    boundary(result, "right_materialized", large, "s JOIN src d ON d.k=s.k", rows,
             prefix: "WITH src AS MATERIALIZED (SELECT k,w FROM d) ", materialized: 96)
    selected = rows.select { |row| row.bucket < 4 }
    boundary(result, "pre_where", large, "(SELECT k,v FROM s WHERE b<4) #{join}", selected, probes: 2048)
    %w[x f a].each { |c| boundary(result, "carry_#{c}", large, join, rows, count: c) }
    boundary(result, "where_pk", large, "#{join} WHERE s.id<=512", expected("large", "inner", 512), probes: 512)
    # The optimizer reverses the inputs. The bounded side builds 32 keys.
    seq = large.dup.insert(4, "CREATE INDEX by_seq ON s(seq)")
    hits = (1..4096).step(128).flat_map { |id| [1, 49].map { |i| match(id, [i], false) } }
    boundary(result, "index_secondary", seq, "#{join} WHERE s.seq=1", hits,
             probes: 96, access: "scan/index", hits: 32)

    inner = expected("fetch", "inner", 128)
    positive = inner.select { |row| row.terms.last&.positive? }
    left = "s LEFT JOIN d ON d.k=s.k"
    surviving = (1..128).flat_map do |id|
      k = id % 64
      ids = k.between?(1, 48) ? [k, k + 48].select { |i| i > 7 && i % 11 != 0 } : []
      (ids.empty? ? [nil] : ids).map { |i| match(id, [i], false) }
    end
    empty = (1..128).map { |id| match(id, [nil], false) }
    {"hit" => ["#{join} WHERE d.w>0", positive], "hit_noop" => ["#{join} WHERE d.id>=1", inner],
     "left_on" => ["#{left} AND d.w>0", surviving], "left_reject" => ["#{left} AND d.w>5000", empty]}
      .each do |name, (from, matches)|
      boundary(result, "index_#{name}", indexed, from, matches, probes: 128, method: "Nested Loop",
               strategy: "index", access: "scan/index", hits: inner.size)
    end

    # A fetched parent has two siblings. Its first hit can fail the
    # child's point test while the second still needs the parent's data.
    edges = %i[key same]
    chain, = multi_relation(edges)
    kept = multi_expected(edges, 128, :both).select { |row| row.terms.last&.positive? }
    boundary(result, "index_prefix", indexed, "#{chain} WHERE e.w>0", kept, method: "Nested Loop", strategy: "index",
             steps: [["index", 128, inner.size], ["index", inner.size, kept.size]],
             access: "scan/index", hits: inner.size, arg: "s.v+d.w+e.w", bodies: %w[s.t s.r d.l d.m e.l e.m])

    # Only the last value reaches the consumer. The chain can retire
    # each key after probing, but hybrid still needs s.id for a later ON
    # and preserved needs s.k even for a NULL-extended first match.
    %w[deep hybrid fetch preserved].each do |name|
      source, edges, strategies, sizes, hits = MULTI.fetch(name)
      setup = fixture(source, 128, true, type: MULTI_KEYS.fetch(name), point: edges.include?(:left_pk))
      from, operands = multi_relation(edges)
      matches = multi_expected(edges, 128, false)
      matches.each { |row| row.terms = [row.terms.last] }
      boundary(result, "narrow_#{name}", setup, from, matches, arg: operands.last,
               steps: strategies.zip(sizes, sizes.drop(1)), access: access_path(source, true), hits: hits)
    end

    # Same hit and miss counts over two driver blocks. Shift the pairs
    # by one so the key at rows 256 and 257 straddles a block boundary.
    probe_boundary(result, "adjacent", "(g%512)/2+1") { |id| (id % 512) / 2 + 1 }
    probe_boundary(result, "spaced", "(g-1)%256+1") { |id| (id - 1) % 256 + 1 }
    probe_boundary(result, "unique", "g") { |id| id }
    primary_probe_boundary(result)

    # With a duplicate the second candidate can rescue a rejected
    # first. With a singleton the comparison changes 48 decisions.
    single = fixture("large", 4096, true, type: "text", extra_columns: true, target_rows: 48)
    {"hash" => large, "single" => single, "index" => indexed}.each do |shape, setup|
      strategy = shape == "index" ? "index" : "hash"
      probes = strategy == "index" ? 128 : 4096
      EXISTENCE.each do |kind|
        anti = kind == "anti"
        matches = (1..probes).filter_map do |id|
          k = id % 64
          found = k.between?(1, 48) && (shape != "single" || id != k)
          match(id, [], false) if found != anti
        end
        from = "s WHERE #{'NOT ' if anti}EXISTS (SELECT 1 FROM d WHERE d.k=s.k AND d.id<>s.id)"
        boundary(result, "#{shape}_#{kind}", setup, from, matches, probes: probes, strategy: strategy,
                 method: "#{strategy.capitalize} #{kind.capitalize} Join", arg: "s.v+1")
      end
    end
  end

  # All stored keys end in the same two bytes. Truncating either wide
  # probe to i32 would seek zero. A repeated hit must retest the outer v.
  def primary_probe_boundary(result)
    setup = [
      "CREATE TABLE s(id i32 PRIMARY KEY,k i64,v i64)",
      "INSERT INTO s SELECT g,CASE (g-1)%16 WHEN 0 THEN NULL WHEN 1 THEN 4294967296 " \
        "WHEN 2 THEN -4294967296 WHEN 3 THEN 1::i64 ELSE (((g-1)/2-128)*65536)::i64 END,g::i64 " \
        "FROM generate_series(1,512) g",
      "CREATE TABLE d(id i32 PRIMARY KEY,w i64)",
      "INSERT INTO d SELECT (g-8192)*65536,((g-8192)*2+257)::i64 FROM generate_series(1,16384) g",
      "ANALYZE s", "ANALYZE d"
    ]
    rows = (1..512).map do |id|
      w = id - 1 if (id - 1) % 16 >= 4 && id.even?
      Match.new(nil, [id, w], [w])
    end
    boundary(result, "probe_primary", setup, "s LEFT JOIN d ON d.id=s.k AND d.w<>s.v", rows,
             method: "Nested Loop", strategy: "index", probes: 512, hits: 384, bodies: ["d.w"])
  end

  # One in four keys misses both indexes. Every other secondary probe
  # yields two siblings with the same subsequent point lookup. The ON
  # predicate rejects the first and accepts the second, so only the raw
  # probe result can be shared. Keep evaluating the current driver's v.
  def probe_boundary(result, name, key)
    setup = [
      "CREATE TABLE s(id i32 PRIMARY KEY,k i32,v i64)",
      "INSERT INTO s SELECT g,#{key},CASE WHEN g%7<>0 THEN (g-42)::i64 END FROM generate_series(1,512) g",
      "CREATE TABLE d(id i32 PRIMARY KEY,k i32,w i64)",
      "INSERT INTO d SELECT g,CASE WHEN g<=1024 THEN (g-1)%512+1 ELSE g END," \
        "CASE WHEN g%11<>0 THEN (g-7)::i64 END FROM generate_series(1,16384) g WHERE g>1024 OR g%4<>0",
      "CREATE INDEX dest ON d(k)", "ANALYZE s", "ANALYZE d"
    ]
    rows = (1..512).flat_map do |id|
      k = yield id
      ids = k % 4 == 0 ? [nil] : [k, k + 512]
      ids.map { |d| match(id, [d, d && d != k ? k : nil], false) }
    end
    from = "s LEFT JOIN d ON d.k=s.k LEFT JOIN d e ON e.id=s.k AND e.id<>d.id"
    boundary(result, "probe_#{name}", setup, from, rows, arg: "s.v+d.w+e.w", access: "scan/index", hits: 768,
             steps: [["index", 512, 896], ["index", 896, 896]])
  end

  def boundary(result, name, setup, from, rows, probes: 4096, method: "Hash Join", strategy: "hash",
               arg: "s.v+d.w", prefix: "", count: nil, projected: false, materialized: nil, access: nil, hits: nil,
               steps: nil, bodies: [])
    values = answer(rows, false, false, false).first
    values.insert(1, rows.size) if count
    extra = count ? "count(s.#{count})," : bodies.map { |slot| "count(#{slot})," }.join
    probes = steps.sum { |step| step[1] } if steps
    stem = "join_boundary_#{name}"
    {"sql" => "(#{arg})*3", "lane" => "lane_scale(#{arg},3)"}.each do |side, expr|
      id = "#{stem}_#{side}"
      sql = "#{prefix}SELECT (sum(#{expr}))::i64,#{extra}count(*) FROM #{from}"
      query = {"name" => id, "kind" => "query", "dataset" => "scratch", "seed" => 30,
               "warmup" => 2, "iterations" => 100_000, "unordered_rows" => true,
               "expect_rows_per_iter" => 1, "setup_sql" => setup, "sql" => sql}
      result[id] = Case.new(query: query, method: method, strategy: strategy, probes: probes,
                            matches: rows.size, fold: "aggregate", groups: 1, checksum: checksum([values]),
                            pair: "#{stem}_sql", projected: projected, materialized_input: materialized,
                            access: access, hits: hits, steps: steps)
    end
  end
end
