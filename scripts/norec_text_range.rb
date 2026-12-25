# frozen_string_literal: true

# A text expression forces evaluation outside the packed selection. Check both
# forms against independent UTF-8 order and arbitrary-precision sums. Include
# a page with an external value between otherwise inline windows.
def gen_text_range(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates query.where_eq query.comparison_order query.logical_connectives
           query.is_null expr.text_concat expr.like expr.parens types.i32 types.i64 types.text
           types.decimal null.three_valued resource.cost_limit resource.cost_metering]
  out = header(seed, req, "packed text ranges and exact integer reductions")
  stmt(out, "CREATE TABLE r (id i32 PRIMARY KEY, s text, v i64)")
  words = [nil, "", "a", "abc", "b", "é", "é", "東", "東京", "東京駅", "𐀀", "🦊"]
  rows = Array.new(1100) do |id|
    word = words.sample(random: rng)
    word += id.to_s if word && seed.even? && id.odd?
    [id, word, (rng.rand(-999..999) unless rng.rand(7).zero?)]
  end
  rows[0] = [0, "東京", (1 << 63) - 1]
  rows[1] = [1, "東京", (1 << 63) - 1]
  rows[812] = [812, "東京駅", -(1 << 63)]
  rows[511][1] = "東" + (seed.odd? ? "a" * 12000 : rng.bytes(6000).unpack1("H*"))
  rows.each_slice(200) do |chunk|
    tuples = chunk.map { |id, s, v| "(#{id}, #{s ? "'#{s}'" : 'NULL'}, #{v || 'NULL'})" }
    stmt(out, "INSERT INTO r VALUES #{tuples.join(', ')}")
  end

  {
    "S >= '東京' AND S < '🦊'" => ->(s) { s && s >= "東京" && s < "🦊" },
    "'東' < S AND '東京駅' >= S" => ->(s) { s && s > "東" && s <= "東京駅" },
    "NOT (S < 'é' OR S LIKE '東%') OR S IS NULL" => ->(s) { !s || (s >= "é" && !s.start_with?("東")) },
    "S > 'abc' AND S <= 'abc'" => ->(s) { s && s > "abc" && s <= "abc" }
  }.each do |predicate, keep|
    selected = rows.select { |_, s, _| keep.call(s) }
    values = selected.map(&:last).compact
    expected = [selected.size, values.empty? ? "NULL" : values.sum].map(&:to_s)
    ["s", "(s || '')"].each do |expr|
      out << "# max_cost: 1000000"
      q(out, "ID", "SELECT count(*), sum(v) FROM r WHERE #{predicate.gsub(/\bS\b/, expr)}", expected)
    end
  end
  out.join("\n") + "\n"
end
