package main

import (
	"context"
	"fmt"
	"log"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	builder := jed.NewEnvironmentBuilder()

	// sum_sq(i64) -> the sum of squares. The state is an ordinary SQL value (here an i64) that starts
	// at the initial state 0; the step folds one row into it. A NULL argument is skipped, so the step
	// never sees one, and a group with no rows ends in the initial state.
	err := builder.RegisterAggregate(
		jed.NewHostAggregate("sum_sq", []string{"i64"}, "i64", "i64",
			func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
				var acc, x int64
				if err := state.Scan(&acc); err != nil {
					return jed.Value{}, err
				}
				if err := args[0].Scan(&x); err != nil {
					return jed.Value{}, err
				}
				return jed.IntValue(acc + x*x), nil
			}).
			WithInitial(jed.IntValue(0)))
	if err != nil {
		log.Fatal(err)
	}

	// tags(text) -> "[a, b, …]". The state is the text joined so far; the final function turns it
	// into the result. The result depends on the order rows arrive, so the aggregate says so; give
	// it an order with ORDER BY inside the call.
	err = builder.RegisterAggregate(
		jed.NewHostAggregate("tags", []string{"text"}, "text", "text",
			func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
				var acc, x string
				if err := state.Scan(&acc); err != nil {
					return jed.Value{}, err
				}
				if err := args[0].Scan(&x); err != nil {
					return jed.Value{}, err
				}
				if acc != "" {
					acc += ", "
				}
				return jed.TextValue(acc + x), nil
			}).
			WithInitial(jed.TextValue("")).
			WithFinal(func(_ *jed.HostContext, state jed.Value) (jed.Value, error) {
				var s string
				if err := state.Scan(&s); err != nil {
					return jed.Value{}, err
				}
				return jed.TextValue("[" + s + "]"), nil
			}).
			OrderDependent())
	if err != nil {
		log.Fatal(err)
	}

	// tags(prefix, tag) runs once per row. The unary tags above collects the results.
	err = builder.RegisterFunction(jed.NewEngineKernelFunction(
		"tags", []string{"text", "text"}, "text", "text_concat"))
	if err != nil {
		log.Fatal(err)
	}

	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: builder.Build()})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	mustExec(db, "CREATE TABLE sale (id i32 PRIMARY KEY, region text, qty i64, tag text)")
	mustExec(db, `INSERT INTO sale VALUES
		(1, 'north', 3, 'gift'), (2, 'north', 4, NULL), (3, 'south', 2, 'bulk'), (4, 'south', NULL, 'gift')`)

	rows, err := db.Query(ctx, `
		SELECT region, sum_sq(qty), tags(tags('sale-', tag) ORDER BY tag) FILTER (WHERE qty IS NOT NULL)
		FROM sale GROUP BY region ORDER BY region`)
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		// north 25 [sale-gift]
		// south 4 [sale-bulk]
		fmt.Printf("%s %s %s\n", r[0], r[1], r[2])
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}

func mustExec(db *jed.Database, sql string) {
	if _, err := db.Exec(context.Background(), sql); err != nil {
		log.Fatal(err)
	}
}
