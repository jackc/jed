// Durable mutation worker. The controller replaces the closed file between requests.
package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	jed "github.com/jackc/jed/impl/go"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func number(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	check(err)
	return n
}

func exec(s *jed.Session, sql string) {
	_, err := s.Exec(context.Background(), sql)
	check(err)
}

func trial(path string, limits jed.SessionOptions, sql string, args []any) {
	db, err := jed.Open(path, jed.OpenOptions{Synchronous: jed.SynchronousOn})
	check(err)
	s, err := db.Session(limits)
	check(err)
	exec(s, "UPDATE maintenance_marker SET v = 1 WHERE id = 1")
	p, err := s.Prepare(sql)
	check(err)
	ctx := context.Background()
	exec(s, "BEGIN")
	_, err = s.ExecPrepared(ctx, p, args...)
	check(err)
	exec(s, "ROLLBACK")

	start := time.Now()
	exec(s, "BEGIN")
	begun := time.Now()
	res, err := s.ExecPrepared(ctx, p, args...)
	check(err)
	executed := time.Now()
	exec(s, "COMMIT")
	committed := time.Now()

	s.Close()
	check(db.Close())
	rows, ok := res.RowsAffected()
	if !ok {
		panic("missing affected row count")
	}
	fmt.Println(begun.Sub(start).Nanoseconds(), executed.Sub(begun).Nanoseconds(),
		committed.Sub(executed).Nanoseconds(), rows, res.Cost())
}

func main() {
	if len(os.Args) < 3 {
		panic("expected mode, database path and optional setup or verification SQL")
	}
	mode, path := os.Args[1], os.Args[2]
	limits := jed.SessionOptions{
		MaxCost:             number(os.Getenv("MAX_COST")),
		LifetimeMaxCost:     number(os.Getenv("LIFETIME_MAX_COST")),
		MaxQueryMemoryBytes: number(os.Getenv("MAX_QUERY_MEMORY_BYTES")),
	}
	if limits.MaxCost <= 0 || limits.LifetimeMaxCost <= 0 || limits.MaxQueryMemoryBytes <= 0 {
		panic("missing mutation benchmark limits")
	}
	if mode == "run" {
		in := bufio.NewScanner(os.Stdin)
		for in.Scan() {
			arg, sql, ok := strings.Cut(in.Text(), "\t")
			if !ok {
				panic("missing SQL")
			}
			var args []any
			if arg != "" {
				args = []any{number(arg)}
			}
			trial(path, limits, sql, args)
		}
		check(in.Err())
		return
	}

	// One shared seed and one independent reader for all three cores.
	var db *jed.Database
	var err error
	if mode == "create" {
		db, err = jed.Create(path, jed.CreateOptions{})
	} else {
		db, err = jed.Open(path, jed.OpenOptions{})
	}
	check(err)
	s, err := db.Session(limits)
	check(err)
	for _, sql := range os.Args[3:] {
		switch mode {
		case "create", "setup":
			exec(s, sql)
		case "verify":
			var count int64
			check(s.QueryRow(context.Background(), sql).Scan(&count))
			fmt.Println(count)
		default:
			panic("unknown mode")
		}
	}
	s.Close()
	check(db.Close())
}
