// One diagnostic variant for mise run bench:plans. All fixtures return integers.
package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	jed "github.com/jackc/jed/impl/go"

	"jed-bench/internal/bench"
)

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func number(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	check(err)
	return n
}

func run(s *jed.Session, stmt *jed.PreparedStatement, capture bool) (int64, int64) {
	rows, err := s.QueryPrepared(context.Background(), stmt)
	check(err)
	defer rows.Close()
	sum := bench.NewChecksum()
	var n int64
	for rows.Next() {
		n++
		if capture {
			for i := range rows.Row() {
				v, err := rows.Int(i)
				check(err)
				sum.Int(v)
			}
			sum.EndRow()
		}
	}
	check(rows.Err())
	if capture {
		st := rows.Stats()
		if !st.Complete || st.ActualRows != n || st.ActualCost != rows.Cost() {
			panic("incomplete profile")
		}
		fmt.Printf("answer\t%d\t%s\t%d\t%s\n", n, sum.Hex(), st.ActualCost, strings.Join(st.PlanChoices, "\t"))
		for _, p := range st.Plan {
			fmt.Printf("node\t%d\t%d\t%d\t%d\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\n", p.Depth, p.EstimatedRows,
				p.EstimatedCost, p.ActualCost, p.Node, p.Detail, p.ActualRows, p.InputRows, p.RowsRemoved,
				p.Loops, p.HashBuildRows, p.HashProbeRows)
		}
	}
	return n, rows.Cost()
}

func main() {
	path, target, sql := os.Args[1], time.Duration(number(os.Args[2]))*time.Millisecond, os.Args[3]
	end := 5 + number(os.Args[4])
	setup, request := os.Args[5:end], os.Args[end:]
	var db *jed.Database
	var err error
	if len(setup) == 0 {
		db, err = jed.Open(path, jed.OpenOptions{})
	} else {
		db, err = jed.Create(path, jed.CreateOptions{})
	}
	check(err)
	defer db.Close()
	limit := number(os.Getenv("LIFETIME_MAX_COST"))
	session := func(capture bool) *jed.Session {
		s, err := db.Session(jed.SessionOptions{
			CapturePlan: capture, MaxCost: number(os.Getenv("MAX_COST")), LifetimeMaxCost: limit,
			MaxQueryMemoryBytes: number(os.Getenv("MAX_QUERY_MEMORY_BYTES")),
		})
		check(err)
		return s
	}
	prepare := func(s *jed.Session) *jed.PreparedStatement {
		var stmt *jed.PreparedStatement
		var err error
		if len(request) == 0 {
			stmt, err = s.Prepare(sql)
		} else {
			stmt, err = s.PrepareWithPlan(sql, request)
		}
		check(err)
		return stmt
	}
	s := session(true)
	for _, q := range setup {
		_, err := s.Exec(context.Background(), q)
		check(err)
	}
	rows, cost := run(s, prepare(s), true)
	s.Close()
	if target == 0 {
		return
	}

	// Separate sessions bound the budget per phase. Alternate which phase runs first.
	for phase := 0; phase < 8; phase++ {
		fresh := phase%4 == 0 || phase%4 == 3
		s := session(false)
		reuse := prepare(s)
		if n, c := run(s, reuse, false); n != rows || c != cost {
			panic("unprofiled run differs")
		}
		var parse time.Duration
		var count int64
		start := time.Now()
		for count == 0 || time.Since(start) < target && (count+2)*cost < limit {
			stmt := reuse
			if fresh {
				t := time.Now()
				stmt = prepare(s)
				parse += time.Since(t)
			}
			if n, c := run(s, stmt, false); n != rows || c != cost {
				panic("timing result differs")
			}
			count++
		}
		elapsed := time.Since(start)
		s.Close()
		if phase >= 2 {
			fmt.Printf("time\t%t\t%d\t%d\t%d\n", fresh, count, elapsed.Nanoseconds(), parse.Nanoseconds())
		}
	}
}
