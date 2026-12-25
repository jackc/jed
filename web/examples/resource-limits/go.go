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

	// Each distinct event name incurs a state charge. Only unique names reach the sort.
	// Work limits are checked at bounded checkpoints. A final batch can cross
	// a limit, but the debit stops at the first exhausted budget.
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

	// The inner and outer SELECT each produce one row. Both meters count two units.
	if _, err := untrusted.Exec(ctx, "SELECT v FROM (SELECT 1 AS v) d"); err != nil {
		log.Fatal(err)
	}
	fmt.Println("spent:", untrusted.LifetimeCost()) // 2

	// The next statement reaches the budget and aborts with 54P02. Its
	// partial cost still counts, so the session is now spent.
	if _, err := untrusted.Exec(ctx, "SELECT DISTINCT event_name FROM activity ORDER BY event_name"); err != nil {
		fmt.Println("denied:", err.(*jed.EngineError).Code()) // 54P02
	}
	fmt.Println("spent:", untrusted.LifetimeCost()) // 3 — the budget

	// Once spent, every further statement is rejected at admission — the session is done.
	if _, err := untrusted.Exec(ctx, "SELECT 1"); err != nil {
		fmt.Println("admission:", err.(*jed.EngineError).Code()) // 54P02
	}
}
