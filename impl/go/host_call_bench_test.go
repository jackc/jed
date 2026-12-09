package jed_test

import (
	"context"
	"testing"

	jed "github.com/jackc/jed/impl/go"
)

// Host-call path benchmarks (extensibility.md §4.2.1 "The call path's floor"; builtin-registration.md
// §3.2 item 1): `SELECT f(x) FROM t` over 1000 rows, with the same cheap arithmetic as a single-row,
// a batch and a lane kernel. Allocations per op cover the whole query; the per-call floor is the
// difference from the no-call baseline divided by the row count.

func hostBenchDB(b *testing.B) *jed.Database {
	b.Helper()
	mix := func(n int64) int64 { return n * 2654435761 % 1000003 }
	eb := jed.NewEnvironmentBuilder()
	must := func(err error) {
		if err != nil {
			b.Fatal(err)
		}
	}
	must(eb.RegisterFunction(jed.NewHostFunction("hb_row", []string{"i32"}, "i64",
		func(ctx *jed.HostContext, args []jed.Value) (jed.Value, error) {
			var n int64
			_ = args[0].Scan(&n)
			return jed.IntValue(mix(n)), nil
		}).WithVolatility(jed.VolatilityImmutable)))
	must(eb.RegisterFunction(jed.NewHostBatchFunction("hb_batch", []string{"i32"}, "i64",
		func(ctx *jed.HostContext, args [][]jed.Value, out []jed.Value) ([]jed.Value, error) {
			for _, v := range args[0] {
				var n int64
				_ = v.Scan(&n)
				out = append(out, jed.IntValue(mix(n)))
			}
			return out, nil
		}).WithVolatility(jed.VolatilityImmutable)))
	must(eb.RegisterFunction(jed.NewHostLaneFunction("hb_lane", []string{"i32"}, "i64",
		func(ctx *jed.HostContext, args []jed.Lane, out *jed.LaneOut) error {
			for i, x := range args[0].Int32 {
				out.Int64[i] = mix(int64(x))
			}
			return nil
		}).WithVolatility(jed.VolatilityImmutable)))
	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: eb.Build()})
	must(err)
	ctx := context.Background()
	_, err = db.Exec(ctx, "CREATE TABLE t (id i32 PRIMARY KEY, x i32)")
	must(err)
	_, err = db.Exec(ctx, "INSERT INTO t SELECT g, g * 7 FROM generate_series(1, 1000) AS g")
	must(err)
	return db
}

func benchHostQuery(b *testing.B, sql string) {
	db := hostBenchDB(b)
	defer db.Close()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rows, err := db.Query(ctx, sql)
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			b.Fatal(err)
		}
		rows.Close()
	}
}

func BenchmarkHostCallNone(b *testing.B)  { benchHostQuery(b, "SELECT x FROM t") }
func BenchmarkHostCallRow(b *testing.B)   { benchHostQuery(b, "SELECT hb_row(x) FROM t") }
func BenchmarkHostCallBatch(b *testing.B) { benchHostQuery(b, "SELECT hb_batch(x) FROM t") }
func BenchmarkHostCallLane(b *testing.B)  { benchHostQuery(b, "SELECT hb_lane(x) FROM t") }

// The nested form keeps every call batch-of-one (a call in another call's argument is never
// prefetched), so it measures the one-row path the context is bound on.
func BenchmarkHostCallRowNested(b *testing.B) {
	benchHostQuery(b, "SELECT hb_row(hb_row(x)::i32 % 1000) FROM t")
}

// Engine-kernel benchmarks (builtin-registration.md §3.2 item 5, D3; extensibility.md §4.2.5): `x + y`
// over 1000 i64 rows, as the built-in operator, as a host function naming the int64_add kernel, and
// as a single-row callback doing the same addition. The kernel call should cost what the built-in
// does; the callback pays the host-call path.

func kernelBenchDB(b *testing.B) *jed.Database {
	b.Helper()
	must := func(err error) {
		if err != nil {
			b.Fatal(err)
		}
	}
	eb := jed.NewEnvironmentBuilder()
	must(eb.RegisterFunction(jed.NewEngineKernelFunction("kb_kernel", []string{"i64", "i64"}, "i64", "int64_add")))
	must(eb.RegisterFunction(jed.NewHostFunction("kb_row", []string{"i64", "i64"}, "i64",
		func(ctx *jed.HostContext, args []jed.Value) (jed.Value, error) {
			var x, y int64
			_ = args[0].Scan(&x)
			_ = args[1].Scan(&y)
			return jed.IntValue(x + y), nil
		}).WithVolatility(jed.VolatilityImmutable)))
	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: eb.Build()})
	must(err)
	ctx := context.Background()
	_, err = db.Exec(ctx, "CREATE TABLE t (id i32 PRIMARY KEY, x i64, y i64)")
	must(err)
	_, err = db.Exec(ctx, "INSERT INTO t SELECT g, g * 7, g * 3 FROM generate_series(1, 1000) AS g")
	must(err)
	return db
}

func benchKernelQuery(b *testing.B, sql string) {
	db := kernelBenchDB(b)
	defer db.Close()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rows, err := db.Query(ctx, sql)
		if err != nil {
			b.Fatal(err)
		}
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			b.Fatal(err)
		}
		rows.Close()
	}
}

func BenchmarkEngineKernelNone(b *testing.B) {
	benchKernelQuery(b, "SELECT x FROM t")
}

func BenchmarkEngineKernelBuiltin(b *testing.B) {
	benchKernelQuery(b, "SELECT x + y FROM t")
}

func BenchmarkEngineKernelNamed(b *testing.B) {
	benchKernelQuery(b, "SELECT kb_kernel(x, y) FROM t")
}

func BenchmarkEngineKernelRow(b *testing.B) {
	benchKernelQuery(b, "SELECT kb_row(x, y) FROM t")
}
