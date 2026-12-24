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
	// money is an amount written "$12.34", held as its cents. It claims the int64 layout class, so
	// jed's own int64 kernels can compute over it.
	money := jed.NewHostIntType("money", "example.com/money", jed.HostInt64,
		func(text string) (int64, error) {
			s, ok := strings.CutPrefix(text, "$")
			whole, frac, dot := strings.Cut(s, ".")
			w, err1 := strconv.ParseInt(whole, 10, 64)
			f, err2 := strconv.ParseInt(frac, 10, 64)
			if !ok || !dot || len(frac) != 2 || err1 != nil || err2 != nil {
				return 0, &jed.EngineError{State: jed.InvalidTextRepresentation, Message: "invalid money: " + text}
			}
			return w*100 + f, nil
		},
		func(v int64) string { return fmt.Sprintf("$%d.%02d", v/100, v%100) },
	)
	builder := jed.NewEnvironmentBuilder()
	if err := builder.RegisterType(money); err != nil {
		log.Fatal(err)
	}

	// money_add names the engine kernel int64_add instead of supplying a callback: a call is
	// evaluated exactly as `i64 + i64` is, at the same cost, and returns a money — overflow is
	// "value out of range for type money". It takes the kernel's facts (immutable, strict, may trap).
	// The operator `money + money` is bound to it as any host operator is.
	for _, err := range []error{
		builder.RegisterFunction(jed.NewEngineKernelFunction("money_add", []string{"money", "money"}, "money", "int64_add").
			WithComponentID("example.com/money/money_add")),
		builder.RegisterOperator(jed.NewHostOperator("+", "money_add", "money", "money").WithCommutator("+")),
		// A text kernel, reused under a name of your own.
		builder.RegisterFunction(jed.NewEngineKernelFunction("shout", []string{"text"}, "text", "text_upper")),
	} {
		if err != nil {
			log.Fatal(err)
		}
	}

	// The kernels a function may name, with their contracts.
	for _, k := range jed.EngineKernels() {
		if k.Name == "int64_add" {
			// int64_add [int16 int32 int64] [i16 i32 i64] cost 1
			fmt.Println(k.Name, k.Args[0].Classes, k.Args[0].Types, "cost", k.Cost)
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

	mustExec(db, "CREATE TABLE issue_expense (id i64 PRIMARY KEY REFERENCES issues(id), item text, price money, tax money)")
	mustExec(db, "INSERT INTO issue_expense VALUES (1, 'review', '$12.50', '$1.00'), (2, 'scan', '$1.50', NULL)")

	rows, err := db.Query(ctx, "SELECT shout(item), price + tax FROM issue_expense ORDER BY id")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		// REVIEW $13.50, SCAN NULL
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
