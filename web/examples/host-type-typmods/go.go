package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"unicode/utf8"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	// tag is text with an optional length, as varchar(n) is: tag(12) holds at most 12 characters.
	// typmod_in reads the modifier, typmod_out renders it back, and typmod_apply coerces a value to
	// it — an explicit cast cuts the text, a store into a tag(n) column raises 22001.
	tag := jed.NewHostType("tag", "example.com/tag",
		func(text string) ([]byte, error) { return []byte(text), nil },
		func(body []byte) string { return string(body) },
	).WithTypmod(
		func(mods []int64) (int32, error) {
			if len(mods) != 1 || mods[0] < 1 || mods[0] > 255 {
				return 0, &jed.EngineError{State: jed.InvalidParameterValue, Message: "length for type tag must be between 1 and 255"}
			}
			return int32(mods[0]), nil
		},
		func(typmod int32) string { return "(" + strconv.Itoa(int(typmod)) + ")" },
		func(body []byte, n int32, explicit bool) ([]byte, error) {
			if utf8.RuneCount(body) <= int(n) {
				return body, nil
			}
			if !explicit {
				return nil, &jed.EngineError{State: jed.StringDataRightTruncation, Message: fmt.Sprintf("value too long for type tag(%d)", n)}
			}
			end := 0
			for i := int32(0); i < n; i++ {
				_, size := utf8.DecodeRune(body[end:])
				end += size
			}
			return body[:end], nil
		},
	)
	builder := jed.NewEnvironmentBuilder()
	if err := builder.RegisterType(tag); err != nil {
		log.Fatal(err)
	}

	// Add the field widths. octets(pair,1,quad) keeps the first seven bytes.
	octets := jed.NewHostCodecType("octets", "example.com/tag", "bytea_io").WithTextTypmod(
		func(mods []string) (int32, error) {
			var total int
			for _, m := range mods {
				switch m {
				case "pair":
					m = "2"
				case "quad":
					m = "4"
				}
				n, err := strconv.Atoi(m)
				if err != nil || n < 1 || n > 255-total {
					return 0, errors.New("expected positive byte widths totaling at most 255")
				}
				total += n
			}
			return int32(total), nil
		},
		func(n int32) string { return fmt.Sprintf("(%d)", n) },
		func(b []byte, n int32, _ bool) ([]byte, error) { return b[:min(len(b), int(n))], nil },
	)
	if err := builder.RegisterType(octets); err != nil {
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

	if _, err := db.Exec(ctx, "CREATE TABLE issue_tags (id i64 PRIMARY KEY REFERENCES issues(id), tags tag(12)[])"); err != nil {
		log.Fatal(err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO issue_tags VALUES (1, '{sql,embedded}')"); err != nil {
		log.Fatal(err)
	}
	// A store checks every element against tag(12).
	_, err = db.Exec(ctx, "INSERT INTO issue_tags VALUES (2, '{a-much-too-long-tag}')")
	var ee *jed.EngineError
	if !errors.As(err, &ee) || ee.State != jed.StringDataRightTruncation {
		log.Fatalf("expected 22001, got %v", err)
	}
	// An explicit cast cuts instead, and jed_columns names the type with its modifier.
	row, err := db.Query(ctx, `SELECT 'a-much-too-long-tag'::tag(6), octets(pair,1,quad) 'abcdefgh',
		(SELECT type FROM jed_columns WHERE table_name = 'issue_tags' AND name = 'tags')`)
	if err != nil {
		log.Fatal(err)
	}
	defer row.Close()
	for row.Next() {
		r := row.Row()
		fmt.Println(r[0], r[1], r[2]) // a-much \x61626364656667 tag(12)[]
	}
	if err := row.Err(); err != nil {
		log.Fatal(err)
	}
}
