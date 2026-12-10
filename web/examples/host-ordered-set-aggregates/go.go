package main

import (
	"context"
	"fmt"
	"log"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	builder := jed.NewEnvironmentBuilder()

	// collect appends each row's value to an array state. jed feeds the step the group's rows
	// sorted by the WITHIN GROUP keys, so the array ends up in key order.
	collect := func(_ *jed.HostContext, state jed.Value, args []jed.Value) (jed.Value, error) {
		var a jed.ArrayVal
		if err := state.Scan(&a); err != nil {
			return jed.Value{}, err
		}
		return jed.ArrayValue(append(append([]jed.Value(nil), a.Elements...), args[0])), nil
	}
	values := func(state jed.Value) ([]int64, error) {
		var a jed.ArrayVal
		if err := state.Scan(&a); err != nil {
			return nil, err
		}
		out := make([]int64, len(a.Elements))
		for i, e := range a.Elements {
			if err := e.Scan(&out[i]); err != nil {
				return nil, err
			}
		}
		return out, nil
	}

	// nth_smallest(n) WITHIN GROUP (ORDER BY x): the n-th value in key order, NULL past the end.
	// n is a direct argument: evaluated once per group and passed to the final function.
	nth := jed.NewHostOrderedSetAggregate("nth_smallest", []string{"i64"}, []string{"i64"}, "i64[]", "i64", collect).
		WithInitial(jed.ArrayValue(nil)).
		KeepsInputs().
		WithOrderedSetFinal(func(_ *jed.HostContext, state jed.Value, direct []jed.Value) (jed.Value, error) {
			vals, err := values(state)
			if err != nil {
				return jed.Value{}, err
			}
			var n int64
			if err := direct[0].Scan(&n); err != nil {
				return jed.Value{}, err
			}
			if n < 1 || n > int64(len(vals)) {
				return jed.NullValue(), nil
			}
			return jed.IntValue(vals[n-1]), nil
		})

	// below(h) WITHIN GROUP (ORDER BY x): a hypothetical-set aggregate, as rank(h) is — how many
	// values sort before the hypothetical value h. Hypothetical() checks that the last direct
	// argument has the aggregated argument's type.
	below := jed.NewHostOrderedSetAggregate("below", []string{"i64"}, []string{"i64"}, "i64[]", "i64", collect).
		WithInitial(jed.ArrayValue(nil)).
		KeepsInputs().
		Hypothetical().
		WithOrderedSetFinal(func(_ *jed.HostContext, state jed.Value, direct []jed.Value) (jed.Value, error) {
			vals, err := values(state)
			if err != nil {
				return jed.Value{}, err
			}
			var h, count int64
			if err := direct[0].Scan(&h); err != nil {
				return jed.Value{}, err
			}
			for _, v := range vals {
				if v < h {
					count++
				}
			}
			return jed.IntValue(count), nil
		})

	for _, a := range []*jed.HostAggregate{nth, below} {
		if err := builder.RegisterAggregate(a); err != nil {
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
		"CREATE TABLE scores (id i64 PRIMARY KEY, team text, points i64)",
		"INSERT INTO scores VALUES (1, 'a', 30), (2, 'a', 10), (3, 'a', 20), (4, 'b', 7), (5, 'b', 9)",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			log.Fatal(err)
		}
	}

	rows, err := db.Query(ctx, `SELECT team,
		nth_smallest(2) WITHIN GROUP (ORDER BY points),
		nth_smallest(1) WITHIN GROUP (ORDER BY points DESC),
		below(15) WITHIN GROUP (ORDER BY points)
		FROM scores GROUP BY team ORDER BY team`)
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		fmt.Println(r[0], r[1], r[2], r[3])
		// a 20 30 1
		// b 9 9 2
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}
