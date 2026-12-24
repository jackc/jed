package main

import (
	"context"
	"fmt"
	"log"
	"strings"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	builder := jed.NewEnvironmentBuilder()

	// countdown(n) RETURNS SETOF i64: n, n-1, …, 1. The kernel returns a row stream; jed asks it for
	// one row at a time, so a LIMIT stops the counting.
	countdown := jed.NewHostSetFunction("countdown", []string{"i64"}, "i64",
		func(_ *jed.HostContext, args []jed.Value) (jed.HostRows, error) {
			var n int64
			if err := args[0].Scan(&n); err != nil {
				return nil, err
			}
			return jed.HostRowsFunc(func(*jed.HostContext) ([]jed.Value, bool, error) {
				if n <= 0 {
					return nil, false, nil
				}
				n--
				return []jed.Value{jed.IntValue(n + 1)}, true, nil
			}), nil
		}).
		WithVolatility(jed.VolatilityImmutable).
		WithRows(10) // the planner's row estimate (PostgreSQL's ROWS)

	// words(s) RETURNS TABLE(pos i64, word text): one row per space-separated word.
	words := jed.NewHostTableFunction("words", []string{"text"},
		[]jed.HostColumn{{Name: "pos", Type: "i64"}, {Name: "word", Type: "text"}},
		func(_ *jed.HostContext, args []jed.Value) (jed.HostRows, error) {
			var s string
			if err := args[0].Scan(&s); err != nil {
				return nil, err
			}
			fields := strings.Fields(s)
			i := 0
			return jed.HostRowsFunc(func(*jed.HostContext) ([]jed.Value, bool, error) {
				if i == len(fields) {
					return nil, false, nil
				}
				i++
				return []jed.Value{jed.IntValue(int64(i)), jed.TextValue(fields[i-1])}, true, nil
			}), nil
		}).
		WithVolatility(jed.VolatilityImmutable)

	for _, f := range []*jed.HostFunction{countdown, words} {
		if err := builder.RegisterFunction(f); err != nil {
			log.Fatal(err)
		}
	}

	db, err := jed.Open("tracker.jed", jed.OpenOptions{Environment: builder.Build()})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()

	// A set function is a FROM item; its arguments may read earlier FROM items (implicitly LATERAL).
	rows, err := db.Query(ctx, "SELECT i.id, w.pos, w.word FROM issues AS i, words(i.title) AS w WHERE i.id <= 2 ORDER BY i.id, w.pos")
	if err != nil {
		log.Fatal(err)
	}
	for rows.Next() {
		r := rows.Row()
		fmt.Println(r[0], r[1], r[2])
		// 1 1 Document
		// 1 2 dashboard
		// 1 3 refresh
		// 2 1 Investigate
		// 2 2 Unicode, followed by 2 3 search
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
	rows.Close()

	// LIMIT stops the stream: the kernel is asked for three rows of a billion.
	rows, err = db.Query(ctx, "SELECT * FROM countdown(1000000000) LIMIT 3")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		fmt.Println(rows.Row()[0])
		// 1000000000
		// 999999999
		// 999999998
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}
