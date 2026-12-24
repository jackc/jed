package main

import (
	"context"
	"fmt"
	"log"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	builder := jed.NewEnvironmentBuilder()

	// last_item(anyarray) -> anyelement: the last element of an array of any type, returned as that
	// element type (i64 for an i64[], text for a text[]). An empty array gives NULL.
	lastItem := jed.NewHostFunction("last_item", []string{"anyarray"}, "anyelement",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			var a jed.ArrayVal
			if err := args[0].Scan(&a); err != nil || len(a.Elements) == 0 {
				return jed.NullValue(), err
			}
			return a.Elements[len(a.Elements)-1], nil
		}).WithVolatility(jed.VolatilityImmutable)

	// Start each dimension at zero. Scan gives us a private copy of the bounds.
	zeroBased := jed.NewHostFunction("zero_based", []string{"anyarray"}, "anyarray",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			var a jed.ArrayVal
			if err := args[0].Scan(&a); err != nil {
				return jed.Value{}, err
			}
			clear(a.Lbounds)
			return a.Value()
		}).WithVolatility(jed.VolatilityImmutable)

	// halve(family:integer) -> same_as_input: any integer width at no conversion cost, the result of
	// the argument's own width (an i16 column gives an i16).
	halve := jed.NewHostFunction("halve", []string{"family:integer"}, "same_as_input",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			var n int64
			if err := args[0].Scan(&n); err != nil {
				return jed.Value{}, err
			}
			return jed.IntValue(n / 2), nil
		}).WithVolatility(jed.VolatilityImmutable)

	// either(anycompatible, anycompatible) -> anycompatible: the arguments' common type, as COALESCE
	// unifies them. The kernel receives both converted to it (an i32 and a numeric arrive as numeric).
	either := jed.NewHostFunction("either", []string{"anycompatible", "anycompatible"}, "anycompatible",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			if !args[0].IsNull() {
				return args[0], nil
			}
			return args[1], nil
		}).WithVolatility(jed.VolatilityImmutable).WithStrict(false)

	for _, f := range []*jed.HostFunction{lastItem, zeroBased, halve, either} {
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
	rows, err := db.Query(ctx, `SELECT last_item(ARRAY(
		  SELECT person_id FROM assignments WHERE issue_id = 8 ORDER BY person_id
		)),
		halve(CAST(9 AS i16)),
		either(NULL, 2.5), either(CAST(1 AS i32), 2.5),
		(zero_based(ARRAY[ARRAY[1,2], ARRAY[3,4]]))[1][0]`)
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		fmt.Println(r[0], r[1], r[2], r[3], r[4]) // 18 4 2.5 1 3
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}
