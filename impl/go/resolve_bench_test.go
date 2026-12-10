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

// planHookCallsSQL calls the names a resolver hook owns (builtin-registration.md §7 step 6b): the
// regex, array, range, JSON, jsonpath, make_* and datetime functions and the integer helpers, so
// planning it is dominated by the hooks' resolution.
const planHookCallsSQL = `SELECT date_trunc('day', ts), timezone('UTC', ts), regexp_replace(s, 'o', '0'),
	regexp_like(s, 'r.w'), regexp_count(s, 'o'), regexp_match(s, '(\d+)'), array_append(ARRAY[x], id),
	array_position(ARRAY[x, id], id), array_to_string(ARRAY[s, s], ','), string_to_array(s, ' '),
	lower(int8range(x, x + 5)), upper(s), isempty(int8range(x, x)), numrange(d, d + 1),
	jsonb_set('{"a":1}', '{a}', to_jsonb(x)), jsonb_insert('{"a":[1]}', '{a,0}', '2'),
	to_json(s), row_to_json(ROW(x, s)), json_object('{a,b}'), jsonb_path_exists('{"a":1}', '$.a'),
	jsonb_path_query_first('{"a":[1,2]}', '$.a[*] ? (@ > 1)'), make_interval(days => 2),
	make_date(2024, 1, 2), make_timestamp(2024, 1, 2, 3, 4, 5), gcd(x, 6), lcm(x, 4), div(d, 2),
	mod(x, 7), width_bucket(f, 0, 100, 10), concat(s, x), format('%s-%s', s, x), num_nulls(s, x),
	jsonb_build_object('k', x), json_build_array(s, x)
FROM t WHERE id = 1`

func BenchmarkPlanResolverHookCalls(b *testing.B) { benchBuiltinQuery(b, 1, planHookCallsSQL) }

func BenchmarkExecResolverHookCalls(b *testing.B) {
	benchBuiltinQuery(b, 2000, "SELECT date_trunc('day', ts), regexp_replace(s, 'o', '0'), gcd(x, 6), "+
		"array_position(ARRAY[x, id], id), jsonb_set('{\"a\":1}', '{a}', to_jsonb(x)), concat(s, x) FROM t")
}

// BenchmarkPlanResolverHookSRF plans the set-returning functions a resolver hook owns.
func BenchmarkPlanResolverHookSRF(b *testing.B) {
	benchBuiltinQuery(b, 1, `SELECT * FROM generate_series(1, 2) AS g, unnest(ARRAY[1, 2]) AS u,
		jsonb_each('{"a":1}') AS e, jsonb_array_elements('[1]') AS a, regexp_matches('abc', 'b') AS m,
		jsonb_path_query('{"a":1}', '$.a') AS q, jsonb_to_record('{"a":1}') AS r(a int)`)
}
