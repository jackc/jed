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
	// celsius is a float64-class type with its own text form: '21.5C' or '21.5'. It is stored,
	// keyed, ordered and estimated as an f64, but it is not f64: no float operator applies to it.
	celsius := jed.NewHostFloatType("celsius", "example.com/units", jed.HostFloat64,
		func(text string) (float64, error) {
			f, err := strconv.ParseFloat(strings.TrimSuffix(text, "C"), 64)
			if err != nil {
				return 0, &jed.EngineError{State: jed.InvalidTextRepresentation, Message: "invalid input syntax for type celsius: \"" + text + "\""}
			}
			return f, nil
		},
		func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) + "C" },
	)
	// money2 takes numeric's input, output and (p,s) typmod from the decimal_io codec, and lapse
	// interval's from interval_io (its typmod is a precision: lapse(1)).
	money2 := jed.NewHostCodecType("money2", "example.com/units", "decimal_io")
	lapse := jed.NewHostCodecType("lapse", "example.com/units", "interval_io")

	builder := jed.NewEnvironmentBuilder()
	for _, t := range []*jed.HostType{celsius, money2, lapse} {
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

	for _, sql := range []string{
		"CREATE TABLE issue_conditions (issue_id i64 REFERENCES issues(id), temp celsius PRIMARY KEY, price money2(8,2), took lapse(1))",
		"CREATE INDEX reading_price ON issue_conditions (price)",
		"INSERT INTO issue_conditions VALUES (1, '21.5C', '19.994', '1 hour 2.37 seconds'), (2, '-40', '3', '90 seconds')",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			log.Fatal(err)
		}
	}
	// A parameter bound as a host value: the float is the class's form.
	rows, err := db.Query(ctx, "SELECT temp, price, took FROM issue_conditions WHERE temp > $1 ORDER BY temp",
		celsius.FloatValue(-50))
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var temp jed.Value
		var price, took string
		if err := rows.Scan(&temp, &price, &took); err != nil {
			log.Fatal(err)
		}
		f, _ := temp.HostFloat()
		fmt.Println(f, price, took) // -40 3.00 00:01:30, then 21.5 19.99 01:00:02.4
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}
