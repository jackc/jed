package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	builder := jed.NewEnvironmentBuilder()

	// type_of(anyelement) -> text: the kernel reads the type the call bound, an enum's labels
	// included.
	typeOf := jed.NewHostFunction("type_of", []string{"anyelement"}, "text",
		func(ctx *jed.HostContext, _ []jed.Value) (jed.Value, error) {
			t := ctx.ArgType(0)
			if t.Kind() == jed.TypeKindEnum {
				labels := make([]string, t.NumLabels())
				for i := range labels {
					labels[i] = t.Label(i)
				}
				return jed.TextValue(t.Name() + "{" + strings.Join(labels, ",") + "}"), nil
			}
			return jed.TextValue(t.Name()), nil
		}).
		WithStrict(false).
		WithVolatility(jed.VolatilityImmutable)

	// tagged(VARIADIC "any") -> text: each argument reaches the kernel as it is, of its own type.
	tagged := jed.NewHostFunction("tagged", []string{"any"}, "text",
		func(ctx *jed.HostContext, args []jed.Value) (jed.Value, error) {
			parts := make([]string, len(args))
			for i, a := range args {
				parts[i] = a.String() + "::" + ctx.ArgType(i).Name()
			}
			return jed.TextValue(strings.Join(parts, " ")), nil
		}).
		WithVariadic().
		WithStrict(false).
		WithVolatility(jed.VolatilityImmutable)

	// has_word(subject, words) -> boolean: a prepare hook splits a constant word list once per
	// statement; a word list from a column is split on every call.
	split := func(ctx *jed.HostContext, words string) ([]string, error) {
		if err := ctx.Charge(5); err != nil {
			return nil, err
		}
		return strings.Split(words, ","), nil
	}
	hasWord := jed.NewHostFunction("has_word", []string{"text", "text"}, "boolean",
		func(ctx *jed.HostContext, args []jed.Value) (jed.Value, error) {
			words, _ := ctx.Prepared().([]string)
			if words == nil {
				var list string
				if err := args[1].Scan(&list); err != nil {
					return jed.Value{}, err
				}
				var err error
				if words, err = split(ctx, list); err != nil {
					return jed.Value{}, err
				}
			}
			var subject string
			if err := args[0].Scan(&subject); err != nil {
				return jed.Value{}, err
			}
			for _, w := range words {
				if strings.Contains(subject, w) {
					return jed.BoolValue(true), nil
				}
			}
			return jed.BoolValue(false), nil
		}).
		WithPrepare(func(ctx *jed.HostContext) (any, error) {
			v, ok := ctx.ConstArg(1)
			if !ok || v.IsNull() {
				return nil, nil // not a constant: the kernel splits per call
			}
			var list string
			if err := v.Scan(&list); err != nil {
				return nil, err
			}
			return split(ctx, list)
		}).
		WithVolatility(jed.VolatilityImmutable)

	for _, f := range []*jed.HostFunction{typeOf, tagged, hasWord} {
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
	seed, err := os.ReadFile("issue-tracker.sql")
	if err != nil {
		log.Fatal(err)
	}
	if _, err := db.ExecuteScript(ctx, string(seed)); err != nil {
		log.Fatal(err)
	}

	for _, sql := range []string{
		"CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')",
		"CREATE TABLE issue_notes (id i64 PRIMARY KEY REFERENCES issues(id), body text, m mood)",
		"INSERT INTO issue_notes VALUES (1, 'fix login', 'ok'), (2, 'test passed', 'happy')",
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			log.Fatal(err)
		}
	}
	rows, err := db.Query(ctx,
		"SELECT type_of(m), tagged(id::i32, body, m, 2.5), has_word(body, 'fix,bug') FROM issue_notes ORDER BY id")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		fmt.Println(r[0], "|", r[1], "|", r[2])
		// mood{sad,ok,happy} | 1::i32 fix login::text ok::mood 2.5::decimal | true
		// mood{sad,ok,happy} | 2::i32 test passed::text happy::mood 2.5::decimal | false
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}
