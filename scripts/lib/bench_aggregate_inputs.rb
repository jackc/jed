# frozen_string_literal: true

# The source controls only how a bounded set of positions and columns
# arrives. Describe the aggregate list once, then cross it with sources.
module BenchAggregateInputs
  module_function

  PROJECTED = %w[direct derived inline materialized].freeze
  INDEXED = (PROJECTED + %w[covering fetch]).freeze
  ACCESS = {"covering" => "scan/covering", "fetch" => "scan/index"}.freeze
  Case = Struct.new(:query, :equivalent, :pair, :fold, :hits, :kept, :access, :owned, :shortcut, keyword_init: true)

  def fixture(keys = 256)
    [
      "CREATE TABLE s(id i32 PRIMARY KEY,k i32 NOT NULL,v i64 NOT NULL)",
      "INSERT INTO s SELECT g,g%#{keys},(g-2048)::i64 FROM generate_series(1,4096) g"
    ]
  end

  def source(form, setup, slots, predicate)
    where = predicate.empty? ? "" : " WHERE #{predicate}"
    body = "SELECT #{slots} FROM s#{where}"
    case form
    when "direct", "covering", "fetch"
      ddl = case form
      when "covering" then ["CREATE INDEX by_k ON s(k,v)"]
      when "fetch" then ["CREATE INDEX by_k ON s(k)"]
      else []
      end
      ["", "s#{where}", setup + ddl]
    when "reader"
      ["WITH p AS MATERIALIZED (SELECT #{slots} FROM s) ", "p#{where}", setup]
    when "derived" then ["", "(#{body}) p", setup]
    when "inline", "materialized"
      mod = form == "inline" ? "NOT MATERIALIZED" : "MATERIALIZED"
      ["WITH p AS #{mod} (#{body}) ", "p", setup]
    else raise "unknown source #{form}"
    end
  end

  def add(result, name, variants, setup:, forms:, slots:, key:, groups:, where: "", hits: nil, kept: hits || 4096, shortcut: false)
    forms.each do |form|
      before, from, schema = source(form, setup, slots, where)
      # Analyze the unindexed controls on the same distribution too.
      schema = schema + ["ANALYZE s"] if hits
      owned = case form
      when "reader" then 4096
      when "materialized" then kept
      end
      access = ACCESS[form]
      variants.each do |side, expr|
        id = "input_#{name}_#{side}_#{form}"
        columns = key ? "#{key},#{expr}" : expr
        sql = "#{before}SELECT #{columns} FROM #{from}"
        sql += " GROUP BY #{key}" if key
        query = {"name" => id, "kind" => "query", "dataset" => "scratch",
                 "seed" => 30, "warmup" => 4, "iterations" => 100_000, "unordered_rows" => true,
                 "expect_rows_per_iter" => groups, "setup_sql" => schema, "sql" => sql}
        pair = "input_#{name}_sql_#{form}" if side == "lane"
        raise "duplicate #{id}" if result.key?(id)
        result[id] = Case.new(query: query, equivalent: name, pair: pair, fold: key ? "group" : "aggregate",
                              hits: access ? hits : 4096, kept: kept, access: access, owned: owned,
                              shortcut: shortcut && !access.nil?)
      end
    end
  end

  def product(arg, rest = "count(*)", filter: "")
    {"sql" => "(sum((#{arg})*3)#{filter})::i64,#{rest}",
     "lane" => "(sum(lane_scale(#{arg},3))#{filter})::i64,#{rest}"}
  end

  def cases(mixed)
    result = {}
    # The mixed fixture has NULL decimals every 13th position.
    positives = (1..4096).count { |i| i % 13 != 0 && i % 9 > 4 }
    table = {setup: mixed, forms: PROJECTED, slots: "k,v,l,t,d"}
    # The range preserves four groups and returns 64 rows, half above zero.
    indexed = {setup: fixture, forms: INDEXED, slots: "k,v", where: "k>=252", hits: 64}
    {"whole" => nil, "group" => "k"}.each do |kind, key|
      scan = table.merge(key: key, groups: key ? 64 : 1)
      add(result, "#{kind}_presence", product("v", "count(*),count(l),count(t),count(d)"), **scan)
      add(result, "#{kind}_sum", product("v", "count(l),sum(d)::i64"), **scan)
      add(result, "#{kind}_extrema", product("v", "count(l),min(t),max(d)::i64"), **scan)
      add(result, "#{kind}_selected", product("v", filter: " FILTER (WHERE d>0)"), **scan)
      add(result, "#{kind}_where", product("v"), **scan, where: "d>0", kept: positives)
      # Move the same arithmetic from a callback argument to an input
      # column. The latter can change attribution between plan nodes.
      {"increment" => "v+1", "compound" => "v*2+k"}.each do |name, arg|
        family = "#{kind}_#{name}"
        add(result, family, product(arg), **scan)
        add(result, family, {"alias" => product("u").fetch("lane")}, **scan,
            forms: PROJECTED.drop(1), slots: "k,#{arg} AS u,l,t,d")
      end
      # Exercise a selection on the consumer side of an owned boundary too.
      add(result, "#{kind}_where", product("v"), **scan, forms: ["reader"], where: "d>0", kept: positives)

      range = indexed.merge(key: key, groups: key ? 4 : 1)
      add(result, "#{kind}_index_plain", {"sql" => "sum(v)::i64,count(*)"}, **range, shortcut: !key)
      add(result, "#{kind}_index_product", product("v"), **range)
      add(result, "#{kind}_index_computed", product("v*2+k"), **range)
      filters = product("v+1", "count(*),count(v) FILTER (WHERE v<0)", filter: " FILTER (WHERE v>0)")
      add(result, "#{kind}_index_filters", filters, **range)
      add(result, "#{kind}_index_residual", product("v"), **range, where: "k>=252 AND v>0", kept: 32)
    end
    add(result, "key", product("v"), **table, key: "k%4", groups: 4)
    add(result, "index_key", product("v+1"), **indexed, key: "k%2", groups: 2)
    # Keep the original 256-hit comparison, where decoding every hit as
    # a row made a covered range slower than scanning the complete table.
    add(result, "wide", product("v"), **indexed, setup: fixture(64), forms: %w[direct covering],
        key: "k", groups: 4, where: "k>=60", hits: 256)
    result
  end

  # Inspect every physical event. A final typed aggregate after the
  # scan reconstructed all its inputs would be a false positive.
  def failure(test, events)
    if test.access
      reads = events.select { |e| e.first == test.access }
      return "wrong index access" unless reads.sum { |e| e[2] } == test.hits && reads.all? { |e| e[3].zero? }
    end
    events.each do |label, _, rows, materialized|
      return "fallback" if label.start_with?("fallback/")
      next if rows.zero?
      return "unbatched input" if %w[scan/row project/row project/column filter/row].include?(label)
      next unless label.start_with?("scan/", "project/", "filter/")
      return "unknown reconstruction count" if materialized.negative?
      return "rebuilt input" if materialized.positive?
    end
    folds = events.select { |e| e.first.start_with?("#{test.fold}/") }
    return if test.shortcut && folds.empty?
    allowed = ["#{test.fold}/typed", "#{test.fold}/packed"]
    return "lost batch" unless folds.all? { |e| allowed.include?(e.first) && e[3].zero? }
    return "incomplete input" unless [test.owned || test.hits, test.kept].include?(folds.sum { |e| e[2] })
  end

  def verify(test, name, core, profiles, events)
    nodes = profiles.fetch(name)
    scans = nodes.filter_map { |n| n[6].take(2) if n[4] == "Scan s" }
    abort "#{name} scan counts #{scans.inspect}" unless scans == [[test.hits, test.hits]]
    expected = test.query.fetch("expect_rows_per_iter")
    aggregate = nodes.filter_map { |n| n[6].take(2) if n[4] == "Aggregate" }
    abort "#{name} aggregate counts #{aggregate.inspect}" unless aggregate == [[expected, test.kept]]
    ctes = nodes.filter_map { |n| n[6][0] if n[4].start_with?("CTE ") && n[5] == "materialized" }
    abort "#{name} materialization #{ctes.inspect}" unless ctes == [test.owned].compact
    abort "#{name} SQL and callback profiles differ" if test.pair && nodes != profiles.fetch(test.pair)
    why = failure(test, events)
    abort "#{name} #{why} on #{core}: #{events.inspect}" if why
  end
end
