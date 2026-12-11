package jed_test

import (
	"context"
	"testing"

	jed "github.com/jackc/jed/impl/go"
)

// Datetime benchmarks (builtin-registration.md §7 step 6c item 5): the date, time, timestamp,
// timestamptz and interval lanes a retired scalar member must not slow — a scan of each type's
// column, comparisons and a filter, arithmetic, extraction and truncation, casts to and from text, a
// store of each, and a range over timestamptz.

func datetimeBenchDB(b *testing.B) *jed.Database {
	b.Helper()
	db, err := jed.CreateMemory(jed.MemoryOptions{})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	for _, sql := range []string{
		"CREATE TABLE d (id i32 PRIMARY KEY, a date, t time, ts timestamp, tz timestamptz, iv interval, r tstzrange)",
		`INSERT INTO d SELECT g, DATE '2020-01-01' + g, TIME '00:00:00' + g * INTERVAL '37 seconds',
			TIMESTAMP '2020-01-01 00:00:00' + g * INTERVAL '1 hour 7 minutes',
			TIMESTAMPTZ '2020-01-01 00:00:00+00' + g * INTERVAL '53 minutes',
			g * INTERVAL '1 day 3 hours', tstzrange(TIMESTAMPTZ '2020-01-01 00:00:00+00' + g * INTERVAL '1 hour',
			TIMESTAMPTZ '2020-01-01 00:00:00+00' + g * INTERVAL '2 hours')
			FROM generate_series(1, 2000) AS g`,
		"CREATE INDEX d_ts ON d (ts)",
		"CREATE INDEX d_a ON d (a)",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			b.Fatal(err)
		}
	}
	return db
}

func benchDatetimeQuery(b *testing.B, sql string) {
	db := datetimeBenchDB(b)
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

func BenchmarkDatetimeScan(b *testing.B) { benchDatetimeQuery(b, "SELECT a, t, ts, tz, iv FROM d") }

func BenchmarkDatetimeFilter(b *testing.B) {
	benchDatetimeQuery(b, `SELECT id FROM d WHERE a > DATE '2021-06-01' AND t < '12:00' AND ts <> TIMESTAMP '2020-03-01 00:00'
		AND tz >= '2020-01-02 00:00:00+00' AND iv > INTERVAL '2 days' AND a::timestamp < ts`)
}

// BenchmarkDatetimeIndex probes and orders by B-tree indexes over a timestamp and a date column, and
// groups by a date.
func BenchmarkDatetimeIndex(b *testing.B) {
	benchDatetimeQuery(b, `SELECT (SELECT count(*) FROM d WHERE ts BETWEEN '2020-02-01' AND '2020-02-10'),
		(SELECT max(id) FROM d WHERE a = DATE '2020-06-01'),
		(SELECT count(*) FROM (SELECT a FROM d ORDER BY a DESC LIMIT 100) s),
		(SELECT count(*) FROM (SELECT a, count(*) FROM d GROUP BY a) s)`)
}

func BenchmarkDatetimeArithmetic(b *testing.B) {
	benchDatetimeQuery(b, `SELECT a + 7, a - DATE '2020-01-01', a + iv, ts + iv, tz - iv, ts - TIMESTAMP '2020-01-01',
		t + INTERVAL '1 hour', iv * 2, iv / 3, tz - TIMESTAMPTZ '2020-01-01 00:00:00+00' FROM d`)
}

func BenchmarkDatetimeExtract(b *testing.B) {
	benchDatetimeQuery(b, `SELECT EXTRACT(YEAR FROM a), extract(hour FROM t), date_part('minute', ts), EXTRACT(EPOCH FROM tz),
		date_trunc('month', ts), date_trunc('day', tz), EXTRACT(DAY FROM iv), age(ts, TIMESTAMP '2019-01-01') FROM d`)
}

func BenchmarkDatetimeCasts(b *testing.B) {
	benchDatetimeQuery(b, `SELECT a::text, t::text, ts::text, tz::text, iv::text, (a::text)::date, (ts::text)::timestamp,
		(tz::text)::timestamptz, (iv::text)::interval, ts::date, a::timestamp, tz::timestamp, ts::time FROM d`)
}

func BenchmarkDatetimeRange(b *testing.B) {
	benchDatetimeQuery(b, `SELECT id FROM d WHERE r @> TIMESTAMPTZ '2020-02-01 00:00:00+00' OR r && tstzrange(tz, tz + iv)
		OR lower(r) > tz`)
}

func BenchmarkDatetimeStore(b *testing.B) {
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		db, err := jed.CreateMemory(jed.MemoryOptions{})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := db.Exec(ctx, "CREATE TABLE u (id i32 PRIMARY KEY, a date, t time(3), ts timestamp(2), tz timestamptz, iv interval DAY TO SECOND)"); err != nil {
			b.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO u SELECT g, DATE '2020-01-01' + g, '10:00:00.123456', TIMESTAMP '2020-01-01' + g * INTERVAL '1 minute',
			'2020-01-01 00:00:00+00', g * INTERVAL '1 minute' FROM generate_series(1, 500) AS g`); err != nil {
			b.Fatal(err)
		}
		db.Close()
	}
}
