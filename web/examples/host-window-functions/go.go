package main

import (
	"context"
	"fmt"
	"log"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	builder := jed.NewEnvironmentBuilder()

	// prev(value, n DEFAULT 1): the value n rows before the current one in its partition, NULL
	// before the first row (PostgreSQL's lag). The kernel runs once per row and reads the partition
	// through its window accessor.
	prev := jed.NewHostWindowFunction("prev", []string{"anyelement", "i64"}, "anyelement",
		func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
			off, err := w.ArgCurrent(1)
			if err != nil || off.IsNull() {
				return jed.NullValue(), err
			}
			var n int64
			if err := off.Scan(&n); err != nil {
				return jed.Value{}, err
			}
			v, _, err := w.ArgInPartition(0, -n, jed.WindowSeekCurrent)
			return v, err
		}).
		WithVolatility(jed.VolatilityImmutable).
		WithParamNames("value", "n").
		WithDefaults(jed.IntValue(1))

	// spread(x): the largest minus the smallest value in the current row's frame. Declared
	// frame-sensitive, it may read its frame; ArgInFrame counts only the rows EXCLUDE keeps.
	spread := jed.NewHostWindowFunction("spread", []string{"i64"}, "i64",
		func(_ *jed.HostContext, w *jed.HostWindow) (jed.Value, error) {
			var lo, hi int64
			seen := false
			for i := int64(0); ; i++ {
				v, ok, err := w.ArgInFrame(0, i, jed.WindowSeekHead)
				if err != nil {
					return jed.Value{}, err
				}
				if !ok {
					break
				}
				var x int64
				if v.IsNull() || v.Scan(&x) != nil {
					continue
				}
				if !seen || x < lo {
					lo = x
				}
				if !seen || x > hi {
					hi = x
				}
				seen = true
			}
			if !seen {
				return jed.NullValue(), nil
			}
			return jed.IntValue(hi - lo), nil
		}).
		WithVolatility(jed.VolatilityImmutable).
		WithFrameSensitive(true)

	for _, f := range []*jed.HostFunction{prev, spread} {
		if err := builder.RegisterFunction(f); err != nil {
			log.Fatal(err)
		}
	}

	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: builder.Build()})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	for _, sql := range []string{
		"CREATE TABLE readings (id i64 PRIMARY KEY, sensor text, v i64)",
		"INSERT INTO readings VALUES (1, 'a', 10), (2, 'a', 14), (3, 'a', 11), (4, 'b', 7), (5, 'b', 9)",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			log.Fatal(err)
		}
	}

	// A window function is called with OVER, as row_number or lag is.
	rows, err := db.Query(ctx, `SELECT id, prev(v) OVER w, spread(v) OVER (w ROWS 1 PRECEDING)
		FROM readings WINDOW w AS (PARTITION BY sensor ORDER BY id) ORDER BY id`)
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		fmt.Println(r[0], r[1], r[2])
		// 1 NULL 0
		// 2 10 4
		// 3 14 3
		// 4 NULL 0
		// 5 7 2
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}
