// First-answer API timings for mise run bench:first_use.
package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	jed "github.com/jackc/jed/impl/go"

	"jed-bench/internal/bench"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func number(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	check(err)
	if n <= 0 {
		panic("expected positive number")
	}
	return n
}

func run(s *jed.Session, stmt *jed.PreparedStatement, sql string) *jed.PreparedStatement {
	start := time.Now()
	if stmt == nil {
		var err error
		stmt, err = s.Prepare(sql)
		check(err)
	}
	prepared := time.Now()
	rows, err := s.QueryPrepared(context.Background(), stmt)
	check(err)
	cursor := time.Now()
	defer rows.Close()
	sum := bench.NewChecksum()
	n := 0
	for rows.Next() {
		n++
		for i, v := range rows.Row() {
			switch v.Kind() {
			case jed.ValNull:
				sum.Null()
			case jed.ValInt:
				x, err := rows.Int(i)
				check(err)
				sum.Int(x)
			case jed.ValText:
				sum.Text(v.String())
			default:
				panic("unexpected result type")
			}
		}
		sum.EndRow()
	}
	check(rows.Err())
	drain := time.Since(cursor)
	fmt.Printf("\t%d\t%d\t%d\t%d\t%s\t%d", prepared.Sub(start), cursor.Sub(prepared), drain, n, sum.Hex(), rows.Cost())
	return stmt
}

func main() {
	path, sql, count := os.Args[1], os.Args[2], number(os.Args[3])
	limits := jed.SessionOptions{MaxCost: number(os.Getenv("MAX_COST")), LifetimeMaxCost: number(os.Getenv("LIFETIME_MAX_COST")), MaxQueryMemoryBytes: number(os.Getenv("MAX_QUERY_MEMORY_BYTES"))}
	for range count {
		start := time.Now()
		db, err := jed.Open(path, jed.OpenOptions{})
		check(err)
		opened := time.Now()
		s, err := db.Session(limits)
		check(err)
		fmt.Printf("%d\t%d", opened.Sub(start), time.Since(opened))
		stmt := run(s, nil, sql)
		run(s, stmt, sql)
		run(s, nil, sql)
		fmt.Println()
		s.Close()
		db.Close()
	}
}
