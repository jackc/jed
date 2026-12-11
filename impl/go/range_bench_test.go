package jed_test

import (
	"context"
	"testing"

	jed "github.com/jackc/jed/impl/go"
)

// Range benchmarks (builtin-registration.md §7 step 6c item 5): the range lanes a range's element
// becoming an entry (and the date, timestamp and timestamptz members retiring) must not slow — a scan
// of every range type, the boolean operators and functions, a GiST and a B-tree probe, and a store of
// each through its literal and its constructor.

func rangeBenchDB(b *testing.B) *jed.Database {
	b.Helper()
	db, err := jed.CreateMemory(jed.MemoryOptions{})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	for _, sql := range []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, a i32range, b i64range, c numrange, d daterange, e tsrange, f tstzrange)",
		`INSERT INTO r SELECT g, int4range(g, g + g % 17), int8range(g * 1000, NULL), numrange(g / 7.0, g / 3.0),
			daterange(DATE '2020-01-01' + g, DATE '2020-01-01' + g + g % 23),
			tsrange(TIMESTAMP '2020-01-01' + g * INTERVAL '1 hour', TIMESTAMP '2020-01-01' + g * INTERVAL '2 hours'),
			tstzrange(TIMESTAMPTZ '2020-01-01 00:00:00+00' + g * INTERVAL '1 hour', NULL)
			FROM generate_series(1, 2000) AS g`,
		"CREATE INDEX r_ga ON r USING gist (a)",
		"CREATE INDEX r_gd ON r USING gist (d)",
		"CREATE INDEX r_d ON r (d)",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			b.Fatal(err)
		}
	}
	return db
}

func benchRangeQuery(b *testing.B, sql string) {
	db := rangeBenchDB(b)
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

func BenchmarkRangeScan(b *testing.B) { benchRangeQuery(b, "SELECT a, b, c, d, e, f FROM r") }

func BenchmarkRangeOperators(b *testing.B) {
	benchRangeQuery(b, `SELECT id FROM r WHERE (a @> 500 OR d @> DATE '2021-01-01' OR e && tsrange('2020-02-01', '2020-02-02')
		OR c <@ numrange(1, 50) OR f << tstzrange('2020-01-01 00:00:00+00', '2020-01-02 00:00:00+00')) AND NOT isempty(d)`)
}

func BenchmarkRangeFunctions(b *testing.B) {
	benchRangeQuery(b, `SELECT lower(a), upper(d), lower_inc(e), upper_inf(f), a * int4range(100, 900), d * daterange('2020-01-01', '2020-03-01'),
		int4range(id, id + 5), daterange(lower(d), upper(d) + 1, '[]') FROM r WHERE id % 3 = 0 AND id < 1500`)
}

// BenchmarkRangeIndex probes GiST indexes over an i32range and a daterange and a B-tree over the
// daterange, and orders by it.
func BenchmarkRangeIndex(b *testing.B) {
	benchRangeQuery(b, `SELECT (SELECT count(*) FROM r WHERE a @> 700), (SELECT count(*) FROM r WHERE d && daterange('2021-03-01', '2021-03-05')),
		(SELECT max(id) FROM r WHERE d = daterange('2020-01-11', '2020-01-21')),
		(SELECT count(*) FROM (SELECT d FROM r ORDER BY d DESC LIMIT 100) s)`)
}

func BenchmarkRangeStore(b *testing.B) {
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		db, err := jed.CreateMemory(jed.MemoryOptions{})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := db.Exec(ctx, "CREATE TABLE u (id i32 PRIMARY KEY, a i32range, d daterange, f tstzrange, k daterange UNIQUE)"); err != nil {
			b.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO u SELECT g, '[1,10)'::i32range, '[2024-01-01,2024-02-01]'::daterange, '[2024-01-01 00:00+00,)'::tstzrange,
			daterange(DATE '2000-01-01' + g, DATE '2000-01-01' + g * 2) FROM generate_series(1, 500) AS g`); err != nil {
			b.Fatal(err)
		}
		db.Close()
	}
}
