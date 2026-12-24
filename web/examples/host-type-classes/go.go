package main

import (
	"context"
	"fmt"
	"log"
	"os"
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
	// yesno is a "yes" or "no" answer. It claims the bool layout class, so jed stores, keys and sorts it
	// exactly like a boolean (false before true), and the input and output see a bool. It is still not a
	// boolean: WHERE wants a comparison (taxed = 'yes'), not the bare column.
	yesno := jed.NewHostBoolType("yesno", "example.com/money",
		func(text string) (bool, error) {
			switch text {
			case "yes":
				return true, nil
			case "no":
				return false, nil
			}
			return false, &jed.EngineError{State: jed.InvalidTextRepresentation, Message: "invalid yesno: " + text}
		},
		func(v bool) string {
			if v {
				return "yes"
			}
			return "no"
		},
	)
	builder := jed.NewEnvironmentBuilder()
	for _, t := range []*jed.HostType{cents, yesno} {
		if err := builder.RegisterType(t); err != nil {
			log.Fatal(err)
		}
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

	mustExec(db, "CREATE TABLE issue_price (issue_id i64 REFERENCES issues(id), sku text PRIMARY KEY, amount cents NOT NULL, taxed yesno NOT NULL)")
	mustExec(db, "CREATE INDEX price_amount ON issue_price (amount)")
	// Values built from the types are bound as parameters like any other.
	if _, err := db.Exec(ctx, "INSERT INTO issue_price VALUES (1, 'triage', '$4.50', 'yes'), (2, 'review', '$12.00', 'yes'), (3, 'test', $1, $2)",
		cents.IntValue(375), yesno.BoolValue(false)); err != nil {
		log.Fatal(err)
	}

	// The comparison seeks the index as it would an i64 key; the order is numeric.
	rows, err := db.Query(ctx, "SELECT sku, amount, taxed FROM issue_price WHERE amount < '$10.00' ORDER BY amount")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		n, _ := r[1].HostInt()
		b, _ := r[2].HostBool()
		// test $3.75 (375) no (false), triage $4.50 (450) yes (true)
		fmt.Printf("%s %s (%d) %s (%t)\n", r[0], r[1], n, r[2], b)
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}

	// WHERE taxed alone is 42804 (a yesno is not a boolean); compare it instead.
	var taxed int64
	if err := db.QueryRow(ctx, "SELECT count(*) FROM issue_price WHERE taxed = 'yes'").Scan(&taxed); err != nil {
		log.Fatal(err)
	}
	fmt.Println("taxed:", taxed) // taxed: 2
}

func mustExec(db *jed.Database, sql string) {
	if _, err := db.Exec(context.Background(), sql); err != nil {
		log.Fatal(err)
	}
}
