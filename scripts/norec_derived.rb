# frozen_string_literal: true

# Planner §3.8. Compare signed integer join transformations to the
# nested-loop spelling and the independently enumerated bag, with NULLs,
# duplicate keys, and the source type's entire range in play.
def gen_derived(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.join_inner query.qualified_column query.order_by query.where_eq query.comparison_order
           query.logical_connectives expr.arithmetic expr.between types.i16 types.i32 types.i64
           cast.operator cast.explicit harness.params resource.cost_limit]
  out = header(seed, req, "integer join keys and computed PK endpoints")
  stmt(out, "CREATE TABLE ar (id i32 PRIMARY KEY, k i16)")
  ks = [nil, -32768, 32767] + Array.new(36) { rng.rand(-8..8) }
  stmt(out, "INSERT INTO ar VALUES " + ks.each_with_index.map { |k, i| "(#{i}, #{k || 'NULL'})" }.join(", "))
  pairs = ks.each_index.flat_map do |i|
    ks.each_index.filter_map { |j| [i.to_s, j.to_s] if ks[i] && ks[i] == ks[j] }
  end.flatten
  c = rng.rand(1..1000)
  ["a.k + 0 = b.k", "a.k::i64 = b.k::i64", "a.k + #{c} = #{c} + b.k",
   "#{c} - a.k = #{c} - b.k", "#{c} * a.k = b.k * #{c}",
   "(a.k + 0) + 0 = b.k"].each do |predicate|
    out << "# max_cost: 100000"
    q(out, "II", "SELECT a.id,b.id FROM ar a JOIN ar b ON #{predicate} ORDER BY a.id,b.id", pairs)
  end

  # Zero slope and different offsets must retain their ordinary predicates.
  products = ks.each_index.to_a.product(ks.each_index.to_a).select { |i, j| ks[i] && ks[j] }
  {"a.k * 0 = b.k * 0" => products,
   "a.k + 1 = b.k - 1" => products.select { |i, j| ks[i] + 1 == ks[j] - 1 }}.each do |pred, rows|
    out << "# max_cost: 100000"
    q(out, "II", "SELECT a.id,b.id FROM ar a JOIN ar b ON #{pred} ORDER BY a.id,b.id", rows.flatten.map(&:to_s))
  end

  # Check two orientations and a residual-only spelling for the same window.
  start = rng.rand(-5..40)
  width = rng.rand(0..14)
  expected = ks.each_index.select { |i| i.between?(start, start + width) }.map(&:to_s)
  [["id BETWEEN $1 AND $1 + #{width}", start],
   ["$1 - #{width} <= id AND $1 >= id", start + width],
   ["id + 0 BETWEEN $1 AND $1 + #{width}", start]].each do |predicate, n|
    out << "# params: #{n}" << "# max_cost: 10000"
    q(out, "I", "SELECT id FROM ar WHERE #{predicate} ORDER BY id", expected)
  end
  out.join("\n") + "\n"
end
