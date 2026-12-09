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

	// label(name text, prefix text DEFAULT 'item', sep text DEFAULT ': ') -> text. A call may omit
	// the trailing arguments, or pass any of them by name: label('x'), label('x', sep => '/').
	label := jed.NewHostFunction("label", []string{"text", "text", "text"}, "text",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			var name, prefix, sep string
			for i, p := range []*string{&name, &prefix, &sep} {
				if err := args[i].Scan(p); err != nil {
					return jed.Value{}, err
				}
			}
			return jed.TextValue(prefix + sep + name), nil
		}).
		WithParamNames("name", "prefix", "sep").
		WithDefaults(jed.TextValue("item"), jed.TextValue(": ")).
		WithVolatility(jed.VolatilityImmutable)

	// csv(VARIADIC anyarray) -> text: one or more arguments of one type, which the kernel receives
	// as one array: csv(1, 2, 3), or csv(VARIADIC ARRAY[1, 2, 3]) to pass an array as it is.
	csv := jed.NewHostFunction("csv", []string{"anyarray"}, "text",
		func(_ *jed.HostContext, args []jed.Value) (jed.Value, error) {
			var a jed.ArrayVal
			if err := args[0].Scan(&a); err != nil {
				return jed.Value{}, err
			}
			parts := make([]string, len(a.Elements))
			for i, e := range a.Elements {
				parts[i] = e.String()
			}
			return jed.TextValue(strings.Join(parts, ",")), nil
		}).
		WithVariadic().
		WithVolatility(jed.VolatilityImmutable)

	for _, f := range []*jed.HostFunction{label, csv} {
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
	rows, err := db.Query(ctx,
		"SELECT label('x'), label('x', sep => '/'), label(prefix => 'tag', name => 'y'), csv(1, 2, 3), csv(VARIADIC ARRAY['a', 'b'])")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		fmt.Println(r[0], r[1], r[2], r[3], r[4]) // item: x item/x tag: y 1,2,3 a,b
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}
