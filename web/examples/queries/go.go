package main

import (
	"context"
	"fmt"
	"log"

	jed "github.com/jackc/jed/impl/go"
)

// Account maps a result row by column name (the `db:"…"` tags), for RowToStructByName below.
type Account struct {
	ID   int64  `db:"id"`
	Name string `db:"name"`
}

func main() {
	db, err := jed.Open("app.jed", jed.OpenOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()

	// Bind the same arguments to $1, $2, $3 for both calls. EXPLAIN leaves the table unchanged.
	const insert = "INSERT INTO account (id, name, balance) VALUES ($1, $2, $3)"
	args := []any{1, "Ada", int64(100)}
	var depth int32
	var node, detail string
	var estRows, estCost int64
	plan := db.QueryRow(ctx, "EXPLAIN "+insert, args...)
	if err := plan.Scan(&depth, &node, &detail, &estRows, &estCost); err != nil {
		log.Fatal(err)
	}
	fmt.Println(node) // Insert account

	// Exec executes the INSERT and returns a command tag.
	if _, err := db.Exec(ctx, insert, args...); err != nil {
		log.Fatal(err)
	}

	// QueryRow + Scan reads one row into typed destinations (database/sql's shape). It returns
	// jed.ErrNoRows when empty; a *jed.Null[T] (or *any) destination accepts a NULL column.
	var balance int64
	if err := db.QueryRow(ctx, "SELECT balance FROM account WHERE id = $1", 1).Scan(&balance); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("balance = %d\n", balance)

	// A finite outer window can stop a single-use inline scan early.
	const sample = "WITH a AS (SELECT name, balance FROM account) SELECT name FROM a WHERE balance > 0 LIMIT 1"
	var name string
	if err := db.QueryRow(ctx, sample).Scan(&name); err != nil {
		log.Fatal(err)
	}
	fmt.Println("an account with a positive balance:", name)

	// Count positive balances among the first ten accounts by id.
	const firstTen = "SELECT count(*) FROM (SELECT balance FROM account ORDER BY id LIMIT 10) a WHERE balance > 0"
	var positiveCount int64
	if err := db.QueryRow(ctx, firstTen).Scan(&positiveCount); err != nil {
		log.Fatal(err)
	}
	fmt.Println("positive balances in the first ten accounts", positiveCount)

	// Filter the first ten accounts, then group the survivors by name.
	const grouped = "WITH sample AS (SELECT name, balance FROM account ORDER BY id LIMIT 10), positive AS (SELECT name FROM sample WHERE balance > 0) SELECT name, count(*) AS n FROM positive GROUP BY name ORDER BY name"
	byName, err := db.Query(ctx, grouped)
	if err != nil {
		log.Fatal(err)
	}
	for byName.Next() {
		var n int64
		if err := byName.Scan(&name, &n); err != nil {
			log.Fatal(err)
		}
		fmt.Println(name, n)
	}
	if err := byName.Err(); err != nil {
		log.Fatal(err)
	}

	// A LEFT JOIN keeps requests for unknown IDs. Count those with no match.
	const unmatched = `SELECT count(*) AS missing
FROM (VALUES ($1::i32), ($2::i32)) AS requested(id)
LEFT JOIN account AS a ON a.id = requested.id
WHERE a.id IS NULL`
	var missing int64
	if err := db.QueryRow(ctx, unmatched, 1, 2).Scan(&missing); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("missing accounts = %d\n", missing)

	// Collect one ordered column as an array and read its SQL text form.
	const positive = "SELECT ARRAY(SELECT id FROM account WHERE balance > 0 ORDER BY id)::text AS ids"
	var ids string
	if err := db.QueryRow(ctx, positive).Scan(&ids); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("positive balances: %s\n", ids)

	// Query + the MapRows iterator (Go 1.23+) maps each row to a struct by column name and ranges
	// them; the cursor closes on loop exit, and a stream error surfaces as the loop's err.
	rows, err := db.Query(ctx, "SELECT id, name FROM account ORDER BY id")
	if err != nil {
		log.Fatal(err)
	}
	for acct, err := range jed.MapRows(rows, jed.RowToStructByName[Account]) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("%d: %s\n", acct.ID, acct.Name)
	}
}
