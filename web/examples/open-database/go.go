// Build the development version of jed with Go 1.28 or later.
package main

import (
	"context"
	"fmt"
	"log"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	// Create, CreateMemory and Open return a *Database — the handle you run SQL through. Create
	// makes a single-file database on disk; jed.CreateMemory(jed.MemoryOptions{}) makes a transient
	// in-memory one. Each bare Exec autocommits durably (it runs on a fresh session); for a
	// multi-statement transaction use db.BeginFunc(ctx, jed.TxOptions{}, ...) or mint a Session.
	db, err := jed.Create("people.jed", jed.CreateOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	mustExec(db, "CREATE DOMAIN person_name AS text CHECK (VALUE <> '')")
	mustExec(db, "CREATE TABLE person (id i32 PRIMARY KEY, name person_name NOT NULL)")
	// Check the imported names against the domain as the JSON rows are read.
	mustExec(db, `INSERT INTO person SELECT * FROM jsonb_to_recordset(
		'[{"id":1,"name":"Ada"},{"id":2,"name":"Grace"}]') AS p(id i32, name person_name)`)

	// Query returns a row cursor; Exec is for statements that produce no rows.
	rows, err := db.Query(ctx, "SELECT name FROM person ORDER BY id")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		fmt.Println(rows.Row()[0].String())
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
