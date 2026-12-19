package main

import (
	"context"
	"fmt"
	"log"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	db, err := jed.Create("app.jed", jed.CreateOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()

	// SELECT DISTINCT tag FROM events ORDER BY tag checks every tag for duplicates.
	// Only unique tags incur a sort charge when a sort is needed.
	// Serve untrusted queries through a session with independent work and memory limits:
	//   MaxCost         — a per-STATEMENT ceiling: one runaway query aborts 54P01.
	//   LifetimeMaxCost — a per-SESSION budget: the session's cumulative cost is capped, so a flood
	//                     of cheap queries can't burn unbounded CPU. It aborts 54P02.
	// Every limit follows one rule: a positive value is the limit, 0 the default, and jed.Unlimited
	// no limit. The Session setters of the same names change them later.
	untrusted, err := db.Session(jed.SessionOptions{
		MaxCost:             10000,
		LifetimeMaxCost:     3,
		MaxScalarBytes:      8 * 1024 * 1024,  // covered scalar allocations; not total heap
		MaxQueryMemoryBytes: 64 * 1024 * 1024, // rows and scratch, including GiST edit paths (54P05)
	})
	if err != nil {
		log.Fatal(err)
	}
	defer untrusted.Close()

	// Each statement accrues into the session's running total; read it with LifetimeCost().
	untrusted.Exec(ctx, "SELECT 1") // cost 1 — cumulative 1
	untrusted.Exec(ctx, "SELECT 1") // cost 1 — cumulative 2

	// The third drives the cumulative to the budget — the in-flight statement aborts 54P02, and the
	// partial cost still counts, so the session is now spent.
	if _, err := untrusted.Exec(ctx, "SELECT 1"); err != nil {
		fmt.Println("denied:", err.(*jed.EngineError).Code()) // 54P02
	}
	fmt.Println("spent:", untrusted.LifetimeCost()) // 3 — the budget

	// Once spent, every further statement is rejected at admission — the session is done.
	if _, err := untrusted.Exec(ctx, "SELECT 1"); err != nil {
		fmt.Println("admission:", err.(*jed.EngineError).Code()) // 54P02
	}
}
