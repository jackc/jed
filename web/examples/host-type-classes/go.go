package main

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	// cents is a non-negative amount of money written "$12.34". It claims the int64 layout class, so jed stores,
	// keys, sorts and costs it exactly like an i64, and the input and output see an int64, not bytes.
	cents := jed.NewHostIntType("cents", "example.com/money",
		jed.HostInt64,
		func(text string) (int64, error) {
			s, ok := strings.CutPrefix(text, "$")
			whole, frac, dot := strings.Cut(s, ".")
			if !ok || !dot || len(frac) != 2 {
				return 0, &jed.EngineError{State: jed.InvalidTextRepresentation, Message: "invalid cents: " + text}
			}
			w, err1 := strconv.ParseUint(whole, 10, 62)
			f, err2 := strconv.ParseUint(frac, 10, 8)
			if err1 != nil || err2 != nil {
				return 0, &jed.EngineError{State: jed.InvalidTextRepresentation, Message: "invalid cents: " + text}
			}
			return int64(w*100 + f), nil
		},
		func(v int64) string { return fmt.Sprintf("$%d.%02d", v/100, v%100) },
	)
	builder := jed.NewEnvironmentBuilder()
	if err := builder.RegisterType(cents); err != nil {
		log.Fatal(err)
	}

	db, err := jed.CreateMemory(jed.MemoryOptions{Environment: builder.Build()})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	mustExec(db, "CREATE TABLE price (sku text PRIMARY KEY, amount cents NOT NULL)")
	mustExec(db, "CREATE INDEX price_amount ON price (amount)")
	// A value built from the type is bound as a parameter like any other.
	if _, err := db.Exec(ctx, "INSERT INTO price VALUES ('tea', '$4.50'), ('cake', '$12.00'), ('jam', $1)",
		cents.IntValue(375)); err != nil {
		log.Fatal(err)
	}

	// The comparison seeks the index as it would an i64 key; the order is numeric.
	rows, err := db.Query(ctx, "SELECT sku, amount FROM price WHERE amount < '$10.00' ORDER BY amount")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		n, _ := r[1].HostInt()
		// jam $3.75 (375), tea $4.50 (450)
		fmt.Printf("%s %s (%d)\n", r[0], r[1], n)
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
