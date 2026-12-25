# frozen_string_literal: true

# An exact text range, an equivalent non-sargable scan, and a residual.
# A few large values exercise the exact coefficient beyond signed 64 bits.
def gen_range_gather(seed)
  rng = Random.new(seed)
  out = header(seed, INDEX_RANGE_REQ + %w[types.text types.i64 types.decimal expr.text_concat
    ddl.index_key_order resource.cost_metering resource.cost_limit resource.query_memory], "secondary index gather")
  stmt(out, "CREATE TABLE gather (id i32 PRIMARY KEY, k text, v i64, payload text)")
  rows = (1..100).map do |id|
    [id, id % 3 == 0 ? "A1" : "A2", rng.rand(7).zero? ? nil : rng.rand(-999..999)]
  end
  rows[0][2] = rows[1][2] = (1 << 63) - 1
  rows[2][2] = nil
  # Inline, compressible and spilled payloads. A SUM must skip them
  # under the small memory limit. The ordinary gather must read them.
  payloads = { 1 => "z" * 15000, 2 => rng.bytes(6000).unpack1("H*") }
  tuples = rows.map { |id, k, v| "(#{id},'#{k}',#{v || 'NULL'},'#{payloads.fetch(id, "p#{id}")}')" }
  stmt(out, "INSERT INTO gather VALUES #{tuples.join(',')}")
  stmt(out, "INSERT INTO gather SELECT i, 'Z', i, NULL FROM generate_series(101, 10000) AS i")
  stmt(out, "CREATE INDEX by_name ON gather (k #{seed.even? ? 'ASC' : 'DESC'})")
  stmt(out, "ANALYZE gather")
  ["k", "(k || '')"].each do |key|
    test = "#{key} >= 'A' AND #{key} < 'B'"
    out << "# max_cost: 1000000"
    out << "# max_query_memory_bytes: 512" if key == "k"
    q(out, "ID", "SELECT count(*), sum(v) FROM gather WHERE #{test}", ["100", rows.sum { |r| r.last || 0 }.to_s])
    out << "# max_query_memory_bytes: 512" if key == "k"
    q(out, "II", "SELECT sum(id), count(*) FROM gather WHERE #{key}='A1'", ["1683", "33"])
    q(out, "DI", "SELECT sum(v), count(*) FROM gather WHERE #{test} AND id=3", ["NULL", "1"])
    q(out, "DI", "SELECT sum(v), count(*) FROM gather WHERE #{key}='B'", ["NULL", "0"])
    lengths = rows.flat_map { |id,| [id.to_s, payloads.fetch(id, "p#{id}").length.to_s] }
    q(out, "II", "SELECT id, length(payload) FROM gather WHERE #{test} ORDER BY id", lengths)
  end
  out.join("\n") + "\n"
end
