package jed_test

import (
	"context"
	"testing"

	jed "github.com/jackc/jed/impl/go"
)

// Sliding-frame window benchmarks (builtin-registration.md §3.4 item 3, extensibility.md §4.2.3
// "Moving frames"): a 10-row trailing frame over 5000 rows with the built-in count (slides with
// its inverse) and sum (refolds), a host aggregate without a moving implementation (refolds), the
// same aggregate with one (slides), and a grouped host aggregate (the plain fold path).

func movingBenchDB(b *testing.B) *jed.Database {
	b.Helper()
	must := func(err error) {
		if err != nil {
			b.Fatal(err)
		}
	}
	intOf := func(v jed.Value) int64 {
		var n int64
		_ = v.Scan(&n)
		return n
	}
	add := func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
		return jed.IntValue(intOf(state) + intOf(args[0])), nil
	}
	sub := func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
		return jed.IntValue(intOf(state) - intOf(args[0])), nil
	}
	eb := jed.NewEnvironmentBuilder()
	must(eb.RegisterAggregate(jed.NewHostAggregate("mb_sum", []string{"i64"}, "i64", "i64", add)))
	must(eb.RegisterAggregate(jed.NewHostAggregate("mb_msum", []string{"i64"}, "i64", "i64", add).WithMoving("i64", add, sub)))
	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: eb.Build()})
	must(err)
	ctx := context.Background()
	_, err = db.Exec(ctx, "CREATE TABLE t (id i32 PRIMARY KEY, g i32, x i64)")
	must(err)
	_, err = db.Exec(ctx, "INSERT INTO t SELECT n, n % 10, n * 7 FROM generate_series(1, 5000) AS n")
	must(err)
	return db
}

func benchMovingQuery(b *testing.B, sql string) {
	db := movingBenchDB(b)
	defer db.Close()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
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

const movingFrame = " OVER (ORDER BY id ROWS BETWEEN 9 PRECEDING AND CURRENT ROW) FROM t"

func BenchmarkWindowSlidingBuiltinCount(b *testing.B) {
	benchMovingQuery(b, "SELECT count(x)"+movingFrame)
}

func BenchmarkWindowSlidingBuiltinSum(b *testing.B) {
	benchMovingQuery(b, "SELECT sum(x)"+movingFrame)
}

func BenchmarkWindowSlidingHostRefold(b *testing.B) {
	benchMovingQuery(b, "SELECT mb_sum(x)"+movingFrame)
}

func BenchmarkWindowSlidingHostMoving(b *testing.B) {
	benchMovingQuery(b, "SELECT mb_msum(x)"+movingFrame)
}

func BenchmarkGroupedHostAggregate(b *testing.B) {
	benchMovingQuery(b, "SELECT g, mb_sum(x) FROM t GROUP BY g")
}
