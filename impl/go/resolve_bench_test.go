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

// planOperatorsSQL is dense in operator calls — arithmetic per family, comparisons, the connectives,
// null tests, LIKE and the regular-expression match, `||` and IS DISTINCT FROM — so planning it is
// dominated by operator resolution (builtin-registration.md §7 step 6c item 1 (b): each binds its
// catalog row's kernel).
const planOperatorsSQL = `SELECT x + 1, x - id, x * 2, x / 3, x % 4, -x, d + 1, d - d, d * 2, d / 3, -d,
	f + 1, f * f, -f, f / 2, ts + interval '1 day', ts - ts, ts - interval '1 hour', interval '1 day' * 2,
	x = 1, x <> id, x < 5, x >= id, s = 'a', s < 'b', s <> s, d >= 1, d < x, f > 0, f <= f, ts < ts,
	x IS NULL, s IS NOT NULL, x IS DISTINCT FROM id, s LIKE 'a%', s ILIKE 'R%', s ~ 'r', NOT (x > 1),
	(x > 1 AND id < 5) OR s = 'x', s || 'a', s || s, x IN (1, 2, 3), x BETWEEN 1 AND 10
FROM t WHERE id = 1 AND x > 0 AND s <> 'q'`

func BenchmarkPlanOperators(b *testing.B) { benchBuiltinQuery(b, 1, planOperatorsSQL) }

func BenchmarkExecOperatorFilter(b *testing.B) {
	benchBuiltinQuery(b, 2000, "SELECT count(*) FROM t WHERE x + id * 2 > 100 AND d - 1 < 500 AND f * 2 <> 3 "+
		"AND s <> 'q' AND ts > timestamp '2024-01-02' AND NOT (x IS NULL)")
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

// planWindowCallsSQL calls every catalog window function in each of its call forms, plus window
// aggregates, so planning it is dominated by window-call resolution (builtin-registration.md §7 step
// 6c item 1 (c): each binds its row's kernel).
const planWindowCallsSQL = `SELECT row_number() OVER w, rank() OVER w, dense_rank() OVER w,
	percent_rank() OVER w, cume_dist() OVER w, ntile(4) OVER w, lag(x) OVER w, lag(s, 2) OVER w,
	lag(d, 1, 0.5) OVER w, lead(x) OVER w, lead(f, 1) OVER w, lead(id, 2, -1) OVER w,
	first_value(s) OVER w, last_value(x) OVER w, nth_value(d, 2) OVER w, sum(x) OVER w,
	count(*) OVER w, avg(d) OVER w, min(s) OVER w, max(ts) OVER w
FROM t WHERE id = 1 WINDOW w AS (ORDER BY x)`

func BenchmarkPlanWindowCalls(b *testing.B) { benchBuiltinQuery(b, 1, planWindowCallsSQL) }

func BenchmarkExecWindowCalls(b *testing.B) {
	benchBuiltinQuery(b, 2000, "SELECT row_number() OVER w, rank() OVER w, lag(x) OVER w, ntile(10) OVER w, "+
		"first_value(s) OVER (ORDER BY id ROWS BETWEEN 2 PRECEDING AND CURRENT ROW), sum(x) OVER w FROM t "+
		"WINDOW w AS (ORDER BY id)")
}

// planAggregateCallsSQL calls a spread of catalog aggregates, so planning it is dominated by
// aggregate-call resolution.
const planAggregateCallsSQL = `SELECT count(*), count(x), sum(x), sum(d), sum(f), avg(x), avg(d), avg(f),
	min(s), max(ts), bool_and(x > 0), every(x > 0), bit_or(x), string_agg(s, ','), array_agg(x),
	var_pop(x), stddev(f), corr(f, x), regr_count(f, x), jsonb_agg(s)
FROM t WHERE id = 1`

func BenchmarkPlanAggregateCalls(b *testing.B) { benchBuiltinQuery(b, 1, planAggregateCallsSQL) }

func BenchmarkExecAggregateCalls(b *testing.B) {
	benchBuiltinQuery(b, 2000, "SELECT id % 10, count(*), sum(x), avg(d), min(s), max(f), string_agg(s, ',') "+
		"FROM t GROUP BY id % 10")
}

// planAggregateWindowSQL calls a spread of catalog aggregates as window functions, so planning it is
// dominated by window-aggregate resolution (each binds its row's aggregate kernel,
// builtin-registration.md §7 step 6c item 1 (c)).
const planAggregateWindowSQL = `SELECT count(*) OVER w, count(x) OVER w, sum(x) OVER w, sum(id) OVER w,
	sum(f) OVER w, avg(d) OVER w, min(s) OVER w, max(ts) OVER w, bool_or(x > 0) OVER w, bit_and(x) OVER w,
	string_agg(s, ',') OVER w, var_samp(d) OVER w, covar_pop(f, x) OVER w, array_agg(id) OVER w
FROM t WHERE id = 1 WINDOW w AS (ORDER BY x)`

func BenchmarkPlanAggregateWindowCalls(b *testing.B) {
	benchBuiltinQuery(b, 1, planAggregateWindowSQL)
}

func BenchmarkExecStatAggregateCalls(b *testing.B) {
	benchBuiltinQuery(b, 2000, "SELECT id % 10, var_pop(x), stddev(f), corr(f, x), bit_xor(x), "+
		"bool_and(x > 0), array_agg(id), jsonb_agg(s) FROM t GROUP BY id % 10")
}

// planHandAggregateSQL calls the hand-resolved aggregates (ordered-set, hypothetical-set, object),
// so planning it is dominated by their resolution (each binds its name's aggregate kernel).
const planHandAggregateSQL = `SELECT mode() WITHIN GROUP (ORDER BY s), percentile_disc(0.5) WITHIN GROUP (ORDER BY x),
	percentile_cont(ARRAY[0.25, 0.5]) WITHIN GROUP (ORDER BY f), percentile_cont(0.5) WITHIN GROUP (ORDER BY d),
	rank(3) WITHIN GROUP (ORDER BY x), cume_dist(1, 'a') WITHIN GROUP (ORDER BY id, s),
	jsonb_object_agg(s, x), json_object_agg_unique(id, s)
FROM t WHERE id = 1`

func BenchmarkPlanHandAggregateCalls(b *testing.B) { benchBuiltinQuery(b, 1, planHandAggregateSQL) }

func BenchmarkExecHandAggregateCalls(b *testing.B) {
	benchBuiltinQuery(b, 2000, "SELECT id % 10, percentile_cont(0.5) WITHIN GROUP (ORDER BY x), "+
		"rank(100) WITHIN GROUP (ORDER BY x), jsonb_object_agg(id, x) FROM t GROUP BY id % 10")
}

// BenchmarkExecSRFCalls executes set-returning functions in FROM over 2000 generated rows, folded by
// aggregates.
func BenchmarkExecSRFCalls(b *testing.B) {
	benchBuiltinQuery(b, 1, "SELECT count(*), sum(g), max(u) FROM t, generate_series(1, 2000) AS g, "+
		"unnest(ARRAY[1, 2]) AS u")
}
