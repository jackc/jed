package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"strings"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	// email keeps an address as written but compares it case-insensitively: its key is the address
	// lowercased, so jed compares, groups, sorts and indexes by the key while each value still prints
	// as it was entered. Bump the type version if the key changes.
	email := jed.NewHostType("email", "example.com/email",
		func(text string) ([]byte, error) {
			if !strings.Contains(text, "@") {
				return nil, &jed.EngineError{State: jed.InvalidTextRepresentation, Message: "invalid email: " + text}
			}
			return []byte(text), nil
		},
		func(body []byte) string { return string(body) },
	).WithVersion(1).WithKey(func(body []byte) []byte { return bytes.ToLower(body) })
	builder := jed.NewEnvironmentBuilder()
	if err := builder.RegisterType(email); err != nil {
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

	mustExec(db, "CREATE TABLE person_email (id i64 PRIMARY KEY REFERENCES people(id), address email UNIQUE)")
	mustExec(db, "INSERT INTO person_email VALUES (1, 'Ada@Example.com'), (2, 'grace@example.com')")
	// The unique index compares keys, so a second spelling of the same address is a duplicate.
	if _, err := db.Exec(ctx, "INSERT INTO person_email VALUES (3, 'ada@example.COM')"); err != nil {
		fmt.Println(err) // duplicate key value violates unique constraint …
	}

	rows, err := db.Query(ctx, "SELECT id, address FROM person_email WHERE address = 'ADA@EXAMPLE.COM'")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := rows.Row()
		fmt.Printf("%s %s\n", r[0], r[1]) // 1 Ada@Example.com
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
