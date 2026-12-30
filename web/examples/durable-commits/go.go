package main

import (
	"context"
	"fmt"
	"log"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	// With Synchronous off, a commit returns once its pages are written and a later flush makes a
	// run of commits durable together.
	db, err := jed.Open("tracker.jed", jed.OpenOptions{Synchronous: jed.SynchronousOff})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()

	// A session that asks for CommitLocal gets each commit back only once it is durable. Sessions
	// that commit at the same time share one flush.
	session, err := db.Session(jed.SessionOptions{CommitDurability: jed.CommitLocal})
	if err != nil {
		log.Fatal(err)
	}
	defer session.Close()
	if _, err := session.Exec(ctx, "UPDATE issues SET priority = 1 WHERE id = 3"); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("after a local commit, durable: %t\n", durable(db))

	// Every other session keeps the default: its commit returns before the flush.
	if _, err := db.Exec(ctx, "UPDATE issues SET priority = 2 WHERE id = 4"); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("after a default commit, durable: %t\n", durable(db))

	// Wait for a commit you know by its version, such as the one a read-only request just read.
	seen, err := db.DataVersion("main")
	if err != nil {
		log.Fatal(err)
	}
	if err := db.WaitDurable(ctx, "main", seen); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("after waiting, durable: %t\n", durable(db))
}

// durable reports whether every commit to main is durable.
func durable(db *jed.Database) bool {
	floor, err := db.DurableVersion("main")
	if err != nil {
		log.Fatal(err)
	}
	committed, err := db.DataVersion("main")
	if err != nil {
		log.Fatal(err)
	}
	return floor == committed
}
