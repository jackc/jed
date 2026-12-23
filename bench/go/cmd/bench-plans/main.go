// bench-plans collects untimed plans from all three engines using the Go drivers.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jackc/jed/impl/go"
	"github.com/jackc/pgx/v5"
	_ "modernc.org/sqlite"

	"jed-bench/internal/bench"
)

func main() {
	if len(os.Args) != 4 {
		panic("bench-plans <corpus> <data> <case>")
	}
	corpus, err := bench.LoadCorpus(os.Args[1])
	if err != nil {
		panic(err)
	}
	for _, b := range corpus.Bench {
		if b.Name != os.Args[3] {
			continue
		}
		results := map[string]any{}
		for _, engine := range []string{"jed", "postgres", "sqlite"} {
			rows, err := explain(engine, os.Args[2], b)
			if err != nil {
				results[engine] = map[string]string{"error": err.Error()}
			} else {
				results[engine] = rows
			}
		}
		if err := json.NewEncoder(os.Stdout).Encode(results); err != nil {
			panic(err)
		}
		return
	}
	panic("missing case")
}

func explain(engine, dir string, b bench.Bench) ([][]any, error) {
	ctx := context.Background()
	path := filepath.Join(dir, b.Dataset)
	query := "EXPLAIN " + b.SQLFor(engine)
	var plan [][]any
	switch engine {
	case "jed":
		db, err := jed.Open(path+".jed", jed.OpenOptions{})
		if err != nil {
			return nil, err
		}
		defer db.Close()
		rows, err := db.Query(ctx, query)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			row, err := rows.Values()
			if err != nil {
				return nil, err
			}
			plan = append(plan, row)
		}
		return plan, rows.Err()
	case "postgres":
		db, err := pgx.Connect(ctx, "dbname=jed_bench_"+b.Dataset)
		if err != nil {
			return nil, err
		}
		defer db.Close(ctx)
		for _, stmt := range b.SetupSQLFor(engine) {
			if _, err := db.Exec(ctx, stmt); err != nil {
				return nil, err
			}
		}
		rows, err := db.Query(ctx, query)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		return pgx.CollectRows(rows, func(r pgx.CollectableRow) ([]any, error) { return r.Values() })
	case "sqlite":
		db, err := sql.Open("sqlite", path+".sqlite")
		if err != nil {
			return nil, err
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		for _, stmt := range b.SetupSQLFor(engine) {
			if _, err := db.Exec(stmt); err != nil {
				return nil, err
			}
		}
		rows, err := db.Query("EXPLAIN QUERY PLAN " + b.SQLFor(engine))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id, parent, aux int
			var detail string
			if err := rows.Scan(&id, &parent, &aux, &detail); err != nil {
				return nil, err
			}
			plan = append(plan, []any{id, parent, aux, detail})
		}
		return plan, rows.Err()
	}
	return nil, fmt.Errorf("unknown engine %s", engine)
}
