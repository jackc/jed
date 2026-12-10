package jed_test

import (
	"context"
	"testing"

	jed "github.com/jackc/jed/impl/go"
)

// Resolution and built-in call benchmarks (builtin-registration.md §7 step 6): the cost of building
// an environment and opening a database (registerBuiltins runs in every NewEnvironmentBuilder),
// the planning of a statement dense in built-in function and operator calls (resolution reads the
// registry once per call), and the execution of built-in calls per row (a registered built-in binds
// the node it bound before).

func BenchmarkEnvironmentBuild(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = jed.NewEnvironmentBuilder().Build()
	}
}

func BenchmarkCreateMemory(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		db, err := jed.CreateMemory(jed.MemoryOptions{})
		if err != nil {
			b.Fatal(err)
		}
		db.Close()
	}
}

func builtinBenchDB(b *testing.B, rows int) *jed.Database {
	b.Helper()
	db, err := jed.CreateMemory(jed.MemoryOptions{})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	if _, err := db.Exec(ctx, "CREATE TABLE t (id i32 PRIMARY KEY, x i64, d decimal, s text, f f64, ts timestamp)"); err != nil {
		b.Fatal(err)
	}
	if rows > 0 {
		if _, err := db.Exec(ctx, "INSERT INTO t SELECT g, g * 7, g / 3.0, 'row ' || g, (g * 0.5)::f64, "+
			"timestamp '2024-01-01' + g * interval '1 hour' FROM generate_series(1, $1) AS g", rows); err != nil {
			b.Fatal(err)
		}
	}
	return db
}

func benchBuiltinQuery(b *testing.B, rows int, sql string) {
	db := builtinBenchDB(b, rows)
	defer db.Close()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r, err := db.Query(ctx, sql)
		if err != nil {
			b.Fatal(err)
		}
		for r.Next() {
		}
		if err := r.Err(); err != nil {
			b.Fatal(err)
		}
		r.Close()
	}
}

// planFunctionsSQL calls a spread of catalog functions and operators, generic rows and
// dedicated resolvers alike, so planning it is dominated by call resolution.
const planFunctionsSQL = `SELECT abs(x), round(d, 2), lower(s), upper(s), length(s), substr(s, 2, 3),
	replace(s, 'r', 'R'), x + 1, x * 2 - id, d * 3, f / 2, sqrt(f), ln(f + 1), floor(d), ceil(f),
	coalesce(s, 'none'), greatest(x, id), least(d, 1), date_trunc('day', ts), extract(year FROM ts),
	ts + interval '1 day', to_char(ts, 'YYYY'), md5(s), concat(s, x, d), left(s, 2), right(s, 2),
	position('o' IN s), ltrim(s), s || '!', starts_with(s, 'row'), mod(x, 7), gcd(x, 6), sign(d),
	array_length(ARRAY[x, id], 1), cardinality(ARRAY[s]), localtimestamp > ts, x BETWEEN 1 AND 10,
	s LIKE 'row%', regexp_replace(s, 'o', '0'), split_part(s, ' ', 2), btrim(s), repeat(s, 2),
	to_hex(x), power(f, 2), exp(f / 1000), trunc(d, 1), nullif(x, 3), lpad(s, 10), rpad(s, 10)
FROM t WHERE id = 1`

func BenchmarkPlanBuiltinCalls(b *testing.B) { benchBuiltinQuery(b, 1, planFunctionsSQL) }

func BenchmarkExecBuiltinCalls(b *testing.B) {
	benchBuiltinQuery(b, 2000, "SELECT abs(x) + length(s), lower(s), round(d, 2), x * 2 + id, f / 3 FROM t")
}

func BenchmarkExecBuiltinFilter(b *testing.B) {
	benchBuiltinQuery(b, 2000, "SELECT count(*) FROM t WHERE abs(x - 5000) < 3000 AND lower(s) LIKE 'row 1%'")
}
