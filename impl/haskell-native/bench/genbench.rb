#!/usr/bin/env ruby
# Generate the quick cross-core benchmark as corpus files: one setup-only file and one file per
# workload (each repeating the setup), with analytically known answers.
out = ARGV[0] or abort "usage: genbench.rb <dir>"
Dir.mkdir(out) unless Dir.exist?(out)
N = 50_000

setup = <<~SQL
  statement ok
  CREATE TABLE t (id i64 PRIMARY KEY, k i32, v i64, s text)

  statement ok
  INSERT INTO t SELECT g, (g % 1000)::i32, g * 3, 'row-' || g FROM generate_series(1, #{N}) AS g

  statement ok
  CREATE INDEX t_k ON t (k)

  statement ok
  CREATE TABLE u (id i32 PRIMARY KEY, w i64)

  statement ok
  INSERT INTO u SELECT g::i32, g FROM generate_series(1, 1000) AS g

SQL

def q(tags, sql, rows)
  "query #{tags} nosort\n#{sql}\n----\n#{rows.flatten.join("\n")}\n\n"
end

rng = Random.new(42)
work = {}
work["setup"] = ""
work["point"] = (1..2000).map { x = rng.rand(1..N); q("I", "SELECT v FROM t WHERE id = #{x}", [x * 3]) }.join
work["range"] = (1..200).map do
  a = rng.rand(1..(N - 500))
  q("II", "SELECT count(*), sum(v) FROM t WHERE id BETWEEN #{a} AND #{a + 499}", [500, 3 * (500 * a + 124_750)])
end.join
work["secondary"] = (1..200).map { x = rng.rand(0..999); q("I", "SELECT count(*) FROM t WHERE k = #{x}", [50]) }.join
work["scan_agg"] = (1..10).map { q("II", "SELECT count(*), sum(v) FROM t WHERE v > -1", [N, 3 * N * (N + 1) / 2]) }.join
work["group_by"] = (1..10).map { q("II", "SELECT k, count(*) FROM t GROUP BY k ORDER BY k LIMIT 3", [[0, 50], [1, 50], [2, 50]]) }.join
work["join"] = (1..10).map { q("I", "SELECT count(*) FROM t JOIN u ON t.k = u.id", [N - 50]) }.join
work["sort"] = (1..10).map { q("I", "SELECT id FROM t ORDER BY v DESC LIMIT 1 OFFSET 10", [N - 10]) }.join

work.each do |name, body|
  File.write(File.join(out, "#{name}.test"), "# quick cross-core benchmark workload: #{name}\n\n" + setup + body)
end
puts work.keys.join(" ")
