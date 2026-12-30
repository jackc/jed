package main

import (
	"context"
	"fmt"
	"log"

	jed "github.com/jackc/jed/impl/go"
)

// Issue maps a result row by column name (the `db:"…"` tags), for RowToStructByName below.
type Issue struct {
	ID    int64  `db:"id"`
	Title string `db:"title"`
}

func main() {
	db, err := jed.Open("tracker.jed", jed.OpenOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()

	// Bind the same arguments to $1, $2, $3 for both calls. EXPLAIN leaves the table unchanged.
	const insert = `INSERT INTO issues
		  (id, title, priority, project_id, author_id, milestone_id, status, created, updated)
		VALUES ($1, $2, $3, 1, 3, 1, 1, 20454, 20454)`
	args := []any{101, "Fix export", int64(2)}
	var depth int32
	var node, detail string
	var estRows, estCost int64
	plan := db.QueryRow(ctx, "EXPLAIN "+insert, args...)
	if err := plan.Scan(&depth, &node, &detail, &estRows, &estCost); err != nil {
		log.Fatal(err)
	}
	fmt.Println(node) // Insert issues

	// Exec executes the INSERT and returns a command tag.
	if _, err := db.Exec(ctx, insert, args...); err != nil {
		log.Fatal(err)
	}

	// QueryRow + Scan reads one row into typed destinations (database/sql's shape). It returns
	// jed.ErrNoRows when empty; a *jed.Null[T] (or *any) destination accepts a NULL column.
	var priority int64
	if err := db.QueryRow(ctx, "SELECT priority FROM issues WHERE id = $1", 101).Scan(&priority); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("priority = %d\n", priority)

	// LIMIT can stop a single-reader scan while the filter stays outside.
	const sample = `WITH backlog AS MATERIALIZED (SELECT title, status FROM issues)
		SELECT title FROM backlog WHERE status = 1 LIMIT 1`
	var name string
	if err := db.QueryRow(ctx, sample).Scan(&name); err != nil {
		log.Fatal(err)
	}
	fmt.Println("an open issue:", name)

	// Count open issues among the first ten by id.
	const firstTen = "SELECT count(*) FROM (SELECT status FROM issues ORDER BY id LIMIT 10) a WHERE status = 1"
	var openCount int64
	if err := db.QueryRow(ctx, firstTen).Scan(&openCount); err != nil {
		log.Fatal(err)
	}
	fmt.Println("open issues in the first ten", openCount)

	// Group the open issues in that sample by project.
	const grouped = `WITH sample AS (SELECT project_id, status FROM issues ORDER BY id LIMIT 10),
		     backlog AS (SELECT project_id FROM sample WHERE status = 1)
		SELECT p.project_name, count(*) AS n
		FROM backlog JOIN projects p ON p.id = backlog.project_id
		GROUP BY p.project_name ORDER BY p.project_name`
	session, err := db.Session(jed.SessionOptions{MaxCost: 100000, CapturePlan: true, CapturePaths: true})
	if err != nil {
		log.Fatal(err)
	}
	defer session.Close()
	byName, err := session.Query(ctx, grouped)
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

	stats := byName.Stats()
	if stats.Complete {
		// Both strategy probes and join/typed matches include intermediate join steps.
		for _, p := range stats.Paths {
			fmt.Println(p.Path, p.Calls, p.Rows, p.MaterializedRows, p.DecodedBytes)
		}
		for _, op := range stats.Plan {
			// Detail identifies the index probe, if any, under a nested loop.
			fmt.Println(op.Node, op.Detail, op.EstimatedRows, op.ActualRows, op.EstimatedCost, op.ActualCost)
		}
	}

	// A LEFT JOIN keeps requests for unknown IDs. Count those with no match.
	const unmatched = `SELECT count(*) AS missing
FROM (VALUES ($1::i64), ($2::i64)) AS requested(id)
LEFT JOIN issues AS i ON i.id = requested.id
WHERE i.id IS NULL`
	var missing int64
	if err := db.QueryRow(ctx, unmatched, 101, 102).Scan(&missing); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("missing issues = %d\n", missing)

	// Count issues once, even if they have several comments.
	const unassigned = `SELECT count(*) FROM issues i
WHERE EXISTS (SELECT 1 FROM comments c WHERE c.issue_id = i.id)
  AND NOT EXISTS (SELECT 1 FROM assignments a WHERE a.issue_id = i.id)`
	var nUnassigned int64
	if err := db.QueryRow(ctx, unassigned).Scan(&nUnassigned); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("unassigned issues with comments = %d\n", nUnassigned)

	// Any active blocker qualifies, regardless of how many others there are.
	const blocked = `SELECT i.id FROM issues i
WHERE EXISTS (SELECT 1 FROM dependencies d JOIN issues b ON b.id = d.blocker_id
              WHERE d.issue_id = i.id AND b.status <> 0)
  AND NOT EXISTS (SELECT 1 FROM assignments a WHERE a.issue_id = i.id)
ORDER BY i.id LIMIT 1`
	var blockedID int64
	if err := db.QueryRow(ctx, blocked).Scan(&blockedID); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("first unassigned blocked issue = %d\n", blockedID)

	// Collect one ordered column as an array and read its SQL text form.
	const backlog = "SELECT ARRAY(SELECT id FROM issues WHERE status = 1 ORDER BY id)::text AS ids"
	var ids string
	if err := db.QueryRow(ctx, backlog).Scan(&ids); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("open issues: %s\n", ids)

	// Query + the MapRows iterator (Go 1.23+) maps each row to a struct by column name and ranges
	// them; the cursor closes on loop exit, and a stream error surfaces as the loop's err.
	const list = "SELECT id, title FROM issues ORDER BY id"
	rows, err := session.Query(ctx, list)
	if err != nil {
		log.Fatal(err)
	}
	for issue, err := range jed.MapRows(rows, jed.RowToStructByName[Issue]) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("%d: %s\n", issue.ID, issue.Title)
	}

	// Replay the same access path. Unavailable choices fail before execution.
	replay, err := session.PrepareWithPlan(list, rows.Stats().PlanChoices)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := session.ExecPrepared(ctx, replay); err != nil {
		log.Fatal(err)
	}
}
