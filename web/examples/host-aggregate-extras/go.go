package main

import (
	"context"
	"fmt"
	"log"
	"os"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	builder := jed.NewEnvironmentBuilder()
	intOf := func(v jed.Value) int64 {
		var n int64
		_ = v.Scan(&n)
		return n
	}

	// msum(i64) -> the sum, with a moving implementation for sliding window frames: when the frame's
	// start moves, jed removes each leaving row with the inverse instead of re-adding the frame.
	add := func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
		return jed.IntValue(intOf(state) + intOf(args[0])), nil
	}
	sub := func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
		return jed.IntValue(intOf(state) - intOf(args[0])), nil
	}
	err := builder.RegisterAggregate(
		jed.NewHostAggregate("msum", []string{"i64"}, "i64", "i64", add).
			WithMoving("i64", add, sub))
	if err != nil {
		log.Fatal(err)
	}

	// missing(i64) -> how many rows have a NULL argument. A non-strict step sees every row, NULLs
	// included.
	err = builder.RegisterAggregate(
		jed.NewHostAggregate("missing", []string{"i64"}, "i64", "i64",
			func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
				if args[0].IsNull() {
					return jed.IntValue(intOf(state) + 1), nil
				}
				return state, nil
			}).
			WithInitial(jed.IntValue(0)).
			WithStrict(false))
	if err != nil {
		log.Fatal(err)
	}

	// rows(*) -> the row count. An aggregate of no argument types is called with *, as count(*) is.
	err = builder.RegisterAggregate(
		jed.NewHostAggregate("rows", nil, "i64", "i64",
			func(_ *jed.HostContext, state jed.Value, _ []jed.Value) (jed.Value, error) {
				return jed.IntValue(intOf(state) + 1), nil
			}).
			WithInitial(jed.IntValue(0)))
	if err != nil {
		log.Fatal(err)
	}

	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: builder.Build()})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	seed, err := os.ReadFile("issue-tracker.sql")
	if err != nil {
		log.Fatal(err)
	}
	if _, err := db.ExecuteScript(ctx, string(seed)); err != nil {
		log.Fatal(err)
	}

	if _, err := db.Exec(ctx, "CREATE TABLE issue_estimate (id i64 PRIMARY KEY REFERENCES issues(id), v i64)"); err != nil {
		log.Fatal(err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO issue_estimate VALUES (1, 5), (2, NULL), (3, 7), (4, 1)"); err != nil {
		log.Fatal(err)
	}

	rows, err := db.Query(ctx, `
		SELECT id, msum(v) OVER (ORDER BY id ROWS BETWEEN 1 PRECEDING AND CURRENT ROW),
		       missing(v) OVER (), rows(*) OVER ()
		FROM issue_estimate ORDER BY id`)
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		// 1 5 1 4
		// 2 5 1 4
		// 3 7 1 4
		// 4 8 1 4
		fmt.Printf("%s %s %s %s\n", r[0], r[1], r[2], r[3])
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}
