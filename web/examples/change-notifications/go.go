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

	// One hook per handle. It runs after each commit, in commit order, with no lock held, so it may
	// use the database. A commit made by another process arrives with TablesKnown false.
	db.SetCommitHook(func(e jed.CommitEvent) {
		if e.TablesKnown {
			fmt.Printf("%s txid %d: %v\n", e.Database, e.Txid, e.Tables)
		} else {
			fmt.Printf("%s txid %d: changed by another process\n", e.Database, e.Txid)
		}
	})

	ctx := context.Background()
	if _, err := db.Exec(ctx, "UPDATE issues SET priority = 2 WHERE id = 1"); err != nil { // main txid N: [issues]
		log.Fatal(err)
	}

	// A cheap "anything committed since?" probe: the newest visible txid of a database.
	seen, err := db.DataVersion("main")
	if err != nil {
		log.Fatal(err)
	}
	// ... later ...
	if now, _ := db.DataVersion("main"); now != seen {
		// refresh caches
	}

	db.SetCommitHook(nil) // remove the hook
}
