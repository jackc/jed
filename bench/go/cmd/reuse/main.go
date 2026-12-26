// Compare direct calls and bounded reuse of ordinary prepared statements.
package main

import (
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

type call struct {
	op, sql string
	arg     int64
}

func trace(path string) []call {
	data, err := os.ReadFile(path)
	check(err)
	var calls []call
	for line := range strings.Lines(string(data)) {
		parts := strings.SplitN(strings.TrimSuffix(line, "\n"), "\t", 3)
		if len(parts) != 3 {
			panic("invalid trace row")
		}
		calls = append(calls, call{parts[0], parts[2], number(parts[1])})
	}
	return calls
}

type entry struct {
	sql  string
	stmt *jed.PreparedStatement
}

type cache struct {
	entries                 []entry // most recently used first
	limit, byteLimit, bytes int
	hits, peak, peakBytes   int
}

func (c *cache) prepare(s *jed.Session, sql string) *jed.PreparedStatement {
	for i, e := range c.entries {
		if e.sql == sql {
			copy(c.entries[1:], c.entries[:i])
			c.entries[0] = e
			c.hits++
			return e.stmt
		}
	}
	stmt, err := s.Prepare(sql)
	check(err)
	if len(sql) > c.byteLimit {
		return stmt
	}
	for len(c.entries) >= c.limit || len(sql) > c.byteLimit-c.bytes {
		last := len(c.entries) - 1
		c.bytes -= len(c.entries[last].sql)
		c.entries[last] = entry{}
		c.entries = c.entries[:last]
	}
	c.entries = append(c.entries, entry{})
	copy(c.entries[1:], c.entries)
	c.entries[0] = entry{sql, stmt}
	c.bytes += len(sql)
	c.peak = max(c.peak, len(c.entries))
	c.peakBytes = max(c.peakBytes, c.bytes)
	return stmt
}

type answer struct{ value, cost int64 }

func drain(rows *jed.Rows, err error) answer {
	check(err)
	defer rows.Close()
	if !rows.Next() || len(rows.Row()) != 1 {
		check(rows.Err())
		panic("expected one integer")
	}
	value, err := rows.Int(0)
	check(err)
	if rows.Next() {
		panic("expected exactly one row")
	}
	check(rows.Err())
	return answer{value, rows.Cost()}
}

func main() {
	mode := os.Args[3]
	c := cache{limit: int(number(os.Args[4])), byteLimit: int(number(os.Args[5]))}
	if c.limit <= 0 || c.byteLimit <= 0 || mode != "auto" && mode != "direct" {
		panic("expected direct or auto and positive entry and SQL byte limits")
	}
	calls := trace(os.Args[2])
	db, err := jed.Create(os.Args[1], jed.CreateOptions{})
	check(err)
	defer db.Close()
	s, err := db.Session(jed.SessionOptions{
		MaxCost:             number(os.Getenv("MAX_COST")),
		LifetimeMaxCost:     number(os.Getenv("LIFETIME_MAX_COST")),
		MaxQueryMemoryBytes: number(os.Getenv("MAX_QUERY_MEMORY_BYTES")),
	})
	check(err)
	defer s.Close()
	ctx := context.Background()
	for len(calls) > 0 && calls[0].op == "setup" {
		_, err := s.Exec(ctx, calls[0].sql)
		check(err)
		calls = calls[1:]
	}
	results := make([]answer, 0, len(calls))
	start := time.Now()
	for _, x := range calls {
		switch x.op {
		case "exec":
			_, err := s.Exec(ctx, x.sql)
			check(err)
		case "query":
			var a answer
			if mode == "auto" {
				a = drain(s.QueryPrepared(ctx, c.prepare(s, x.sql), x.arg))
			} else {
				a = drain(s.Query(ctx, x.sql, x.arg))
			}
			results = append(results, a)
		default:
			panic("invalid trace operation")
		}
	}
	elapsed := time.Since(start)
	fmt.Printf("run\t%d\t%d\t%d\t%d\n", elapsed.Nanoseconds(), c.hits, c.peak, c.peakBytes)
	for _, a := range results {
		fmt.Printf("%d\t%d\n", a.value, a.cost)
	}
}
