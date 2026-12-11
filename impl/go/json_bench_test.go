package jed_test

import (
	"context"
	"testing"

	jed "github.com/jackc/jed/impl/go"
)

// JSON benchmarks (builtin-registration.md §7 step 6c item 5): the json, jsonb and jsonpath lanes a
// retired scalar member must not slow — a scan of each type's column, the access operators, the
// jsonpath queries, the builders and a store of each.

func jsonBenchDB(b *testing.B) *jed.Database {
	b.Helper()
	db, err := jed.CreateMemory(jed.MemoryOptions{})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	for _, sql := range []string{
		"CREATE TABLE j (id i32 PRIMARY KEY, a json, b jsonb, p jsonpath)",
		`INSERT INTO j SELECT g, ('{"g": ' || g || ', "s": "x' || (g % 13) || '", "t": [1, 2, ' || g || ']}')::json,
			('{"g": ' || (g % 97) || ', "s": "y' || (g % 7) || '", "t": [1, 2, ' || g || ']}')::jsonb,
			('$.t[' || (g % 3) || ']')::jsonpath FROM generate_series(1, 2000) AS g`,
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			b.Fatal(err)
		}
	}
	return db
}

func benchJSONQuery(b *testing.B, sql string) {
	db := jsonBenchDB(b)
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

func BenchmarkJSONScan(b *testing.B) { benchJSONQuery(b, "SELECT a, b, p FROM j") }

func BenchmarkJSONOperators(b *testing.B) {
	benchJSONQuery(b, `SELECT a -> 's', a ->> 'g', a #> '{t,2}', b -> 's', b ->> 'g', b #>> '{t,0}', b @> '{"g": 5}',
		b ? 's', a::jsonb = b, a::text FROM j`)
}

func BenchmarkJSONPathQueries(b *testing.B) {
	benchJSONQuery(b, `SELECT jsonb_path_query_first(b, p), jsonb_path_exists(b, '$.t[*] ? (@ > 1000)'),
		JSON_VALUE(a, '$.g'), JSON_QUERY(b, '$.t') FROM j`)
}

// BenchmarkJSONPathCast compiles a path per row: a runtime text → jsonpath cast, metered.
func BenchmarkJSONPathCast(b *testing.B) {
	benchJSONQuery(b, `SELECT jsonb_path_exists(b, ('$.t[' || (id % 3) || '] ? (@ like_regex "^1" flag "i")')::jsonpath),
		p::jsonpath FROM j`)
}

func BenchmarkJSONBuilders(b *testing.B) {
	benchJSONQuery(b, `SELECT json_build_object('k', a, 'n', id), jsonb_build_array(b, id), to_json(a), to_jsonb(id),
		row_to_json(ROW(a, b)) FROM j`)
}

func BenchmarkJSONStore(b *testing.B) {
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		db, err := jed.CreateMemory(jed.MemoryOptions{})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := db.Exec(ctx, "CREATE TABLE u (id i32 PRIMARY KEY, a json, b jsonb, c json, p jsonpath)"); err != nil {
			b.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO u SELECT g, ('{"a": ' || g || '}')::json, ('[1, ' || g || ']')::jsonb,
			('[1, ' || g || ']')::jsonb, ('$.a[' || g || ']')::jsonpath FROM generate_series(1, 500) AS g`); err != nil {
			b.Fatal(err)
		}
		db.Close()
	}
}
