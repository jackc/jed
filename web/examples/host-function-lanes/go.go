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

	// line_total(price_cents, qty) -> the line's total, as a LANE kernel: each argument arrives as a
	// typed column for the whole batch (args[0].Int64 holds every row's i64, args[1].Int32 every row's
	// i32), and the kernel writes row i's result into out.Int64[i] — a plain loop over slices, with no
	// Value per row. A NULL argument never reaches it (the row's result is NULL).
	err := builder.RegisterFunction(
		jed.NewHostLaneFunction("line_total", []string{"i64", "i32"}, "i64",
			func(_ *jed.HostContext, args []jed.Lane, out *jed.LaneOut) error {
				prices, qtys := args[0].Int64, args[1].Int32
				for i, price := range prices {
					total := price * int64(qtys[i])
					if price != 0 && total/price != int64(qtys[i]) {
						// Fail at this row: the rows before it stand, and the statement fails here, as a
						// one-row call would.
						return &jed.LaneError{Row: i, Err: &jed.EngineError{
							State: jed.NumericValueOutOfRange, Message: "line_total out of range",
						}}
					}
					out.Int64[i] = total
				}
				return nil
			}).
			WithVolatility(jed.VolatilityImmutable)) // jed can batch calls, so avoid relying on invocation counts
	if err != nil {
		log.Fatal(err)
	}

	// shout(text) -> the text with ASCII letters raised. A text lane is one byte slice holding every
	// row back to back, with Ends[i] where row i stops; a text result is one byte slice per row.
	err = builder.RegisterFunction(
		jed.NewHostLaneFunction("shout", []string{"text"}, "text",
			func(_ *jed.HostContext, args []jed.Lane, out *jed.LaneOut) error {
				blob, start := args[0].Bytes, uint32(0)
				for i, end := range args[0].Ends {
					s := make([]byte, end-start)
					for k, c := range blob[start:end] {
						if c >= 'a' && c <= 'z' {
							c -= 'a' - 'A'
						}
						s[k] = c
					}
					out.Var[i] = s
					start = end
				}
				return nil
			}).
			WithVolatility(jed.VolatilityImmutable))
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

	mustExec(db, "CREATE TABLE issue_expense (id i64 PRIMARY KEY REFERENCES issues(id), item text, price_cents i64, qty i32)")
	mustExec(db, "INSERT INTO issue_expense VALUES (1, 'review', 1250, 2), (2, 'audit', 400, 5), (3, 'scan', 150, NULL)")

	rows, err := db.Query(ctx, "SELECT shout(item), line_total(price_cents, qty) FROM issue_expense ORDER BY id")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		// REVIEW 2500, AUDIT 2000, SCAN NULL
		fmt.Printf("%s %s\n", r[0], r[1])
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
