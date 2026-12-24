// Build the development version of jed with Go 1.28 or later.
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	seed, err := os.ReadFile("issue-tracker.sql")
	if err != nil {
		log.Fatal(err)
	}

	// Create makes a new file. Use Open for an existing file, or
	// CreateMemory for a transient database.
	db, err := jed.Create("tracker.jed", jed.CreateOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	ctx := context.Background()
	if _, err := db.ExecuteScript(ctx, string(seed)); err != nil {
		log.Fatal(err)
	}

	// Count matching issues, keeping projects that have no open issues.
	rows, err := db.Query(ctx, `SELECT p.project_name, count(i.id) AS open_count
		FROM projects AS p
		LEFT JOIN issues AS i ON i.project_id = p.id AND i.status = 1
		GROUP BY p.id, p.project_name
		ORDER BY open_count DESC, p.id`)
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var project string
		var count int64
		if err := rows.Scan(&project, &count); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("%s: %d\n", project, count)
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
}
