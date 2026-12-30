# frozen_string_literal: true

# Join producers supply the same integer slots to each consumer. The
# expected multiset comes from the fixture arithmetic, independent of SQL
# planning, join strategy, output order and the three implementations.
module BenchJoinInputs
  module_function

  Case = Struct.new(:query, :method, :strategy, :probes, :matches, :fold, :groups, :checksum, :pair,
                    :owned, :access, :hits, :steps, keyword_init: true)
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
  def multi_expected(edges, probes)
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
      v = (id % 7).zero? ? nil : id - 42
      ids.map { |row| [id % 8, v, *row.map { |i| i - 7 if i && i % 11 != 0 }] }
    end
  end

  def fixture(source, probes)
    key = source == "host" ? "ord16" : "i32"
    outer = "nullif(g%64,0)"
    inner = "CASE WHEN g<=96 THEN (g-1)%48+1 ELSE g END"
    if source == "host"
      outer = "('#'||(#{outer})::text)::ord16"
      inner = "('#'||(#{inner})::text)::ord16"
    end
    rows = %w[pk cover fetch].include?(source) ? 4096 : 96
    setup = [
      "CREATE TABLE s(id i32 PRIMARY KEY, k #{key}, v i64, b i32)",
      "INSERT INTO s SELECT g,#{outer},CASE WHEN g%7<>0 THEN (g-42)::i64 END,g%8 FROM generate_series(1,#{probes}) g",
      "CREATE TABLE d(id i32 PRIMARY KEY, k #{key}, w i64)",
      "INSERT INTO d SELECT g,#{inner},CASE WHEN g%11<>0 THEN (g-7)::i64 END FROM generate_series(1,#{rows}) g"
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
  def expected(source, kind, probes)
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
        next [[id % 8, v, 1]]
      end
      hits = matches.filter_map do |i|
        w = (i % 11).zero? ? nil : i - 7
        if kind == "residual"
          next unless source == "nested" ? w && v && w > v : id != i
        end
        [id % 8, v, w]
      end
      hits << [id % 8, v, nil] if kind != "inner" && hits.empty?
      hits
    end
  end

  def answer(rows, exists, grouped, filtered)
    groups = rows.group_by { |b, _, _| grouped ? b % 4 : nil }
    groups.map do |key, group|
      values = group.filter_map do |_, *args|
        args.sum * 3 if args.all? && (!filtered || args.first.positive?)
      end
      fields = grouped ? [key] : []
      fields << (values.empty? ? "NULL" : values.sum)
      fields << group.count { |row| row.first < 4 && (exists ? row[1] : row.last) } if filtered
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

  def statement(from, exists, form, grouped, filtered, lane, operands)
    prefix = ""
    b, v = %w[s.b s.v]
    unless form == "direct"
      aliases = %w[z z1 z2 z3].take(operands.size)
      slots = operands.zip(aliases).map { |expr, name| "#{expr} AS #{name}" }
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
    product = lane ? "lane_scale(#{arg},3)" : "(#{arg})*3"
    condition = filtered ? " FILTER (WHERE #{v}>0)" : ""
    result = grouped ? ["#{b}%4"] : []
    result << "(sum(#{product})#{condition})::i64"
    result << "count(#{exists ? v : operands.last}) FILTER (WHERE #{b}<4)" if filtered
    result << "count(*)"
    "#{prefix}SELECT #{result.join(',')} FROM #{from}#{" GROUP BY #{b}%4" if grouped}"
  end

  def cases
    result = {}
    SOURCES.each do |source, kinds|
      probes = source == "large" ? 4096 : 128
      setup = fixture(source, probes)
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
        rows = expected(source, kind, probes)
        access = exists ? nil : {"cover" => "scan/covering", "fetch" => "scan/index"}[source]
        hits = access && expected(source, "inner", probes).size
        from = relation(source, kind)
        add_consumers(result, source, kind, setup, from, exists ? [] : ["d.w"], rows, probes,
                      method: method, strategy: strategy, access: access, hits: hits)
      end
    end
    MULTI.each do |name, (source, edges, strategies, sizes, hits)|
      probes = source == "large" ? 4096 : 128
      steps = strategies.zip(sizes, sizes.drop(1))
      rows = multi_expected(edges, probes)
      raise "bad #{name} cardinality: #{rows.size}" unless rows.size == sizes.last
      from, operands = multi_relation(edges)
      access = {"cover" => "scan/covering", "fetch" => "scan/index"}[source]
      add_consumers(result, "multi", name, fixture(source, probes), from, operands, rows, steps.sum { |step| step[1] },
                    steps: steps, access: access, hits: hits)
    end
    raise "incomplete join matrix" unless result.size == 760
    result
  end

  def add_consumers(result, source, kind, setup, from, operands, rows, probes,
                    method: nil, strategy: nil, access: nil, hits: nil, steps: nil)
    exists = operands.empty?
    [false, true].repeated_permutation(2) do |grouped, filtered|
      output = answer(rows, exists, grouped, filtered)
      groups = output.size
      digest = checksum(output)
      (filtered ? FORMS : ["direct"]).each do |form|
        stem = ["join", source, kind, grouped ? "group" : "whole", filtered ? "filtered" : "plain", form].join("_")
        %w[sql lane].each do |side|
          name = "#{stem}_#{side}"
          query = {"name" => name, "kind" => "query", "dataset" => "scratch", "seed" => 30,
                   "warmup" => 4, "iterations" => 100_000, "unordered_rows" => true,
                   "expect_rows_per_iter" => groups, "setup_sql" => setup,
                   "sql" => statement(from, exists, form, grouped, filtered, side == "lane", operands)}
          result[name] = Case.new(query: query, method: method, strategy: strategy, probes: probes,
            matches: rows.size, fold: grouped ? "group" : "aggregate", groups: groups,
            checksum: digest, pair: "#{stem}_sql", owned: form == "materialized",
            access: access, hits: hits, steps: steps)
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
    scanned = events.sum { |e| e.first.start_with?("scan/") ? e[2] : 0 }
    "lost input rows" unless scanned == scans.sum { |n| n[6][1] }
  end

  def failure(test, profiles, nodes, events)
    return "unequal SQL and callback profiles" unless nodes == profiles.fetch(test.pair)
    if test.steps
      why = multi_failure(test, nodes, events)
      return why if why
    else
      join = nodes.select { |n| n[4] == test.method || n[5].include?(test.method) }
      return "expected #{test.method} producing #{test.matches}" unless join.size == 1 && join.first[6][0] == test.matches
    end
    owned = nodes.filter_map { |n| n[6][0] if n[4].start_with?("CTE ") && n[5] == "materialized" }
    return "materialized cardinality" unless owned == (test.owned ? [test.matches] : [])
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
    return "missing input scans" unless test.steps || scans.values.sum(&:first) >= test.probes
    return "rebuilt or unmeasured scan input" unless scans.values.all? { |_, rebuilt| rebuilt.zero? }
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
