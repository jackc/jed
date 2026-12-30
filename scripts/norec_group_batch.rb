# frozen_string_literal: true

# Independently compute nullable pair groups and checked arithmetic.
# The row constructor forces the ordinary fold. Shifting an integer
# component by 4096 stresses collisions in the bounded ordinal hints.
def gen_group_batch(seed)
  rng = Random.new(seed)
  req = %w[ddl.create_table ddl.primary_key dml.insert dml.insert_multi_row query.select
           query.aggregates query.aggregate_filter query.group_by query.order_by query.order_by_keys
           query.where_eq query.comparison_order expr.arithmetic types.i32 types.i64 types.decimal
           resource.cost_limit resource.cost_metering null.three_valued]
  out = header(seed, req | ROW_FOLD_REQ, "batched integer pair grouping and exact expressions")
  stmt(out, "CREATE TABLE sample (id i32 PRIMARY KEY, a i64,b i64,v i64,w i64,z i64)")
  str = ->(v) { v.nil? ? "NULL" : v.to_s }
  rows = Array.new(1100) do |i|
    [i, [nil, 0, 1, 4097, -1].sample(random: rng), [nil, 0, 1, -3].sample(random: rng),
     rng.rand(-1000..1000), (rng.rand(-20..20) unless rng.rand(4).zero?), rng.rand(-3..3)]
  end
  # Individual values fit exactly in a JS number, the subtotal needs widening.
  rows[254, 4] = (254..257).map { |i| [i, nil, 1, 4_000_000_000_000_000, 1, 1] }
  rows[258] = [258, 1, nil, 7, 0, -1]
  rows.each_slice(250) do |chunk|
    tuples = chunk.map { |row| "(#{row.map(&str).join(', ')})" }
    stmt(out, "INSERT INTO sample VALUES #{tuples.join(', ')}")
  end
  [["", rows], [" WHERE z>=0", rows.select { |r| r.last >= 0 }]].each do |where, subset|
    groups = subset.group_by { |row| row.values_at(1, 2) }
    ordered = groups.sort_by { |key, _| key.map { |v| [v.nil? ? 1 : 0, v] } }
    [["v", ->(v, _, _) { v }],
     ["v+w+z", ->(v, w, z) { v + w + z if w }],
     ["(v+w)*z-2", ->(v, w, z) { (v + w) * z - 2 if w }]].each do |operand, eval|
      expected = ordered.flat_map do |key, members|
        values = members.filter_map { |row| eval.call(*row.last(3)) }
        [*key, members.size, values.empty? ? nil : values.sum].map(&str) + [tlp_avg(values.sum, values.size)]
      end
      ["", ROW_FOLD_FILTER].each do |filter|
        out << "# max_cost: 1000000"
        sql = "SELECT a,b,count(*)#{filter},sum(#{operand}),avg(#{operand}) FROM sample#{where} GROUP BY a,b ORDER BY a,b"
        q(out, "IIIDD", sql, expected)
      end
    end
  end
  out.join("\n") + "\n"
end
