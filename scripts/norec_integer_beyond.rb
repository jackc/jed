# frozen_string_literal: true

# A comparison with an integer around and beyond the key type's range (indexes.md §5.1). The bare
# column can bound a scan; the same column plus an i64 zero cannot. Both must match an independent
# count, for a literal endpoint and for one read from a join's other side.
def gen_integer_beyond(seed)
  rng = Random.new(seed)
  req = INDEX_RANGE_REQ + %w[ddl.composite_primary_key ddl.index_key_order query.join_inner query.group_by
                             query.qualified_column cast.explicit types.i16 types.i64]
  out = header(seed, req.uniq, "integer range endpoints beyond the key type")
  stmt(out, "CREATE TABLE b (a i16, id i32, s i16, k i32, PRIMARY KEY (a, id))")
  rows = Array.new(240) do |id|
    { "a" => rng.rand(3), "id" => id, "s" => rng.rand(9).zero? ? nil : rng.rand(-40..40),
      "k" => rng.rand(9).zero? ? nil : rng.rand(-40..40) }
  end
  # The types' own extremes: an endpoint one past them must still keep or drop them exactly.
  rows[0].merge!("s" => 32_767, "k" => 2_147_483_647)
  rows[1].merge!("s" => -32_768, "k" => -2_147_483_648)
  tuples = rows.map { |r| "(#{r.values.map { |v| v || 'NULL' }.join(', ')})" }
  stmt(out, "INSERT INTO b VALUES #{tuples.join(', ')}")
  stmt(out, "CREATE INDEX b_s ON b (s #{seed.even? ? 'ASC' : 'DESC'})")
  stmt(out, "CREATE INDEX b_ak ON b (a, k #{seed.even? ? 'DESC' : 'ASC'})")
  stmt(out, "ANALYZE b") unless (seed % 3).zero?

  limits = { "s" => 32_768, "k" => 1 << 31, "id" => 1 << 31 }
  points = limits.to_h do |col, n|
    [col, [n - 1, n, n + rng.rand(1..60), (2 * n) + rng.rand(40), -n, -n - 1, -(2 * n) + rng.rand(40), rng.rand(-40..40)]]
  end
  ops = { "<" => :<, "<=" => :<=, ">" => :>, ">=" => :>= }
  points.each do |col, values|
    values.each do |v|
      op, fn = ops.to_a.sample(random: rng)
      hit = ->(r) { r[col] && r[col].public_send(fn, v) }
      ["", " AND a = 1"].each do |prefix|
        expected = rows.count { |r| hit.call(r) && (prefix.empty? || r["a"] == 1) }.to_s
        [col, "(#{col} + CAST(0 AS i64))"].each do |key|
          q(out, "I", "SELECT count(*) FROM b WHERE #{key} #{op} #{v}#{prefix}", [expected])
        end
      end
    end
  end

  stmt(out, "CREATE TABLE w (v i64 PRIMARY KEY)")
  ends = points.values.flatten.uniq.sort
  stmt(out, "INSERT INTO w VALUES #{ends.map { |v| "(#{v})" }.join(', ')}")
  %w[s k].each do |col|
    op, fn = ops.to_a.sample(random: rng)
    expected = ends.flat_map do |v|
      n = rows.count { |r| r[col] && r[col].public_send(fn, v) }
      n.zero? ? [] : [v.to_s, n.to_s]
    end
    ["b.#{col}", "(b.#{col} + CAST(0 AS i64))"].each do |key|
      q(out, "II", "SELECT w.v, count(*) FROM w JOIN b ON #{key} #{op} w.v GROUP BY w.v ORDER BY w.v", expected)
    end
  end
  out.join("\n") + "\n"
end
