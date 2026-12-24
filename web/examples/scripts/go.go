package main

import (
	"context"
	"fmt"
	"log"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	db, err := jed.Open("tracker.jed", jed.OpenOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()

	// ExecuteScript runs a whole migration as ONE implicit transaction: split it into statements,
	// run each in order, and commit all-or-nothing (any error rolls the lot back). It DISCARDS
	// result rows — you get back only an O(1) summary (statements run, rows affected, cost), so a
	// huge import never buffers results.
	summary, err := db.ExecuteScript(ctx,
		`CREATE TABLE watchers (
		   issue_id i64 REFERENCES issues(id),
		   person_id i64 REFERENCES people(id),
		   PRIMARY KEY (issue_id, person_id)
		 );
		 INSERT INTO watchers VALUES (1, 15), (8, 17);
		 CREATE INDEX watchers_by_person ON watchers (person_id);`)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("ran %d statements\n", summary.StatementsRun)

	// SplitStatements is the library-level primitive (no Database needed). When you DO want each
	// statement's rows, loop it yourself and run the spans through the normal path — the host owns
	// the policy (one transaction or autocommit, drain rows or drop them).
	for stmt := range jed.SplitStatements("SELECT count(*) FROM watchers; SELECT issue_id FROM watchers ORDER BY issue_id") {
		rows, err := db.Query(ctx, stmt.Text)
		if err != nil {
			log.Fatal(err)
		}
		for rows.Next() {
			fmt.Println(rows.Row())
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			log.Fatal(err)
		}
	}
}
