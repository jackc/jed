package jed_test

import (
	"context"
	"testing"

	jed "github.com/jackc/jed/impl/go"
)

// The uuid and bytea lanes (builtin-registration.md §7 step 6c item 5): inserting, scanning and
// index-probing columns of the two types whose `bytes(16)` and `varbytes` storage carriers move from
// a scalar member to the class.

const carrierLaneRows = 20000

func carrierLaneDB(b *testing.B, rows int) *jed.Database {
	b.Helper()
	db, err := jed.CreateMemory(jed.MemoryOptions{})
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	for _, sql := range []string{
		"CREATE TABLE c (id i32 PRIMARY KEY, u uuid, b bytea)",
		"CREATE INDEX c_u ON c (u)",
		"CREATE INDEX c_b ON c (b)",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			b.Fatal(err)
		}
	}
	if rows > 0 {
		if _, err := db.Exec(ctx, carrierLaneInsert, rows); err != nil {
			b.Fatal(err)
		}
	}
	return db
}

const carrierLaneInsert = "INSERT INTO c SELECT g, md5(g::text)::uuid, decode(md5((g % 500)::text), 'hex') " +
	"FROM generate_series(1, $1) AS g"

func carrierLaneQuery(b *testing.B, sql string, args ...any) {
	db := carrierLaneDB(b, carrierLaneRows)
	defer db.Close()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r, err := db.Query(ctx, sql, args...)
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

// BenchmarkCarrierInsert inserts 2,000 rows into a uuid and bytea table with an index on each.
func BenchmarkCarrierInsert(b *testing.B) {
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		db := carrierLaneDB(b, 0)
		b.StartTimer()
		if _, err := db.Exec(ctx, carrierLaneInsert, 2000); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		db.Close()
		b.StartTimer()
	}
}

// BenchmarkCarrierScan reads every uuid and bytea value of the table.
func BenchmarkCarrierScan(b *testing.B) {
	carrierLaneQuery(b, "SELECT u, b FROM c")
}

// BenchmarkCarrierScanFilter filters a full scan on uuid and bytea comparisons.
func BenchmarkCarrierScanFilter(b *testing.B) {
	carrierLaneQuery(b, "SELECT count(*) FROM c WHERE u > '80000000-0000-0000-0000-000000000000' AND b <> '\\x00'::bytea")
}

// BenchmarkCarrierIndexLookup probes the uuid index and the bytea index with a parameter each.
func BenchmarkCarrierIndexLookup(b *testing.B) {
	carrierLaneQuery(b, "SELECT id FROM c WHERE u = $1::uuid UNION ALL SELECT id FROM c WHERE b = $2::bytea",
		"c4ca4238-a0b9-2382-0dcc-509a6f75849b", []byte{0xc4, 0xca, 0x42, 0x38, 0xa0, 0xb9, 0x23, 0x82, 0x0d, 0xcc, 0x50, 0x9a, 0x6f, 0x75, 0x84, 0x9b})
}
