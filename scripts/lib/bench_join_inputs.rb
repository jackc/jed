# frozen_string_literal: true

# Join producers supply the same integer slots to each consumer. The
# expected multiset comes from the fixture arithmetic, independent of SQL
# planning, join strategy, output order and the three implementations.
module BenchJoinInputs
  module_function

  Case = Struct.new(:query, :method, :strategy, :probes, :matches, :fold, :groups, :checksum, :pair,
                    :owned, :access, :hits, keyword_init: true)
  FORMS = %w[direct derived inline materialized].freeze
  ORDINARY = %w[inner left residual].freeze
  EXISTENCE = %w[semi anti].freeze
  SOURCES = {
    "large" => ORDINARY + EXISTENCE, "hash" => ORDINARY + EXISTENCE,
    "host" => %w[inner left], "pk" => %w[inner left], "cover" => ORDINARY,
    "fetch" => ORDINARY + EXISTENCE, "nested" => %w[residual]
  }.freeze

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
      values = group.filter_map { |_, v, w| (v + w) * 3 if v && w && (!filtered || v.positive?) }
      fields = grouped ? [key] : []
      fields << (values.empty? ? "NULL" : values.sum)
      fields << group.count { |b, v, w| b < 4 && (exists ? v : w) } if filtered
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

  def statement(from, exists, form, grouped, filtered, lane)
    prefix = ""
    b, v, w = %w[s.b s.v d.w]
    unless form == "direct"
      slots = exists ? "s.v AS x,s.b AS y" : "d.w AS z,s.v AS x,s.b AS y"
      body = "SELECT #{slots} FROM #{from}"
      if form == "derived"
        from = "(#{body}) p"
      else
        prefix = "WITH p AS #{'NOT ' if form == 'inline'}MATERIALIZED (#{body}) "
        from = "p"
      end
      b, v, w = %w[y x z]
    end
    arg = "#{v}+#{exists ? 1 : w}"
    product = lane ? "lane_scale(#{arg},3)" : "(#{arg})*3"
    condition = filtered ? " FILTER (WHERE #{v}>0)" : ""
    result = grouped ? ["#{b}%4"] : []
    result << "(sum(#{product})#{condition})::i64"
    result << "count(#{exists ? v : w}) FILTER (WHERE #{b}<4)" if filtered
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
                       "sql" => statement(from, exists, form, grouped, filtered, side == "lane")}
              result[name] = Case.new(query: query, method: method, strategy: strategy, probes: probes,
                matches: rows.size, fold: grouped ? "group" : "aggregate", groups: groups,
                checksum: digest, pair: "#{stem}_sql", owned: form == "materialized",
                access: access, hits: hits)
            end
          end
        end
      end
    end
    raise "incomplete join matrix" unless result.size == 460
    result
  end

  def failure(test, profiles, nodes, events)
    return "unequal SQL and callback profiles" unless nodes == profiles.fetch(test.pair)
    join = nodes.select { |n| n[4] == test.method || n[5].include?(test.method) }
    return "expected #{test.method} producing #{test.matches}" unless join.size == 1 && join.first[6][0] == test.matches
    owned = nodes.filter_map { |n| n[6][0] if n[4].start_with?("CTE ") && n[5] == "materialized" }
    return "materialized cardinality" unless owned == (test.owned ? [test.matches] : [])
    folds = nodes.filter_map { |n| n[6].take(2) if n[4] == "Aggregate" }
    return "logical fold counts" unless folds == [[test.groups, test.matches]]

    # A complete fold alone cannot rule out tuple construction while
    # reading the sources, probing, or passing matches to a projection.
    counts = events.to_h { |label, _, rows, rebuilt, _| [label, [rows, rebuilt]] }
    return "wrong probe count" unless counts.dig("join/#{test.strategy}", 0) == test.probes
    return "wrong inner access" if test.access && counts.dig(test.access, 0) != test.hits
    scans = counts.select { |path, _| path.start_with?("scan/") }
    return "missing input scans" unless scans.values.sum(&:first) >= test.probes
    return "rebuilt or unmeasured scan input" unless scans.values.all? { |_, rebuilt| rebuilt.zero? }
    return "lost typed matches" unless counts["join/typed"] == [test.matches, 0]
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
