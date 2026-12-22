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

func number(s string) int {
	n, err := strconv.Atoi(s)
	check(err)
	return n
}

func main() {
	db, err := jed.Open(os.Args[1], jed.OpenOptions{CacheBytes: 64 << 20, Locking: jed.LockingNone})
	check(err)
	defer db.Close()
	session, err := db.Session(jed.SessionOptions{})
	check(err)
	defer session.Close()
	check(session.SetMaxCost(int64(number(os.Args[3]))))
	check(session.SetMaxQueryMemoryBytes(int64(number(os.Args[4]))))
	if session.MaxCost() <= 0 || session.MaxQueryMemoryBytes() <= 0 {
		panic("limits disabled")
	}
	plan, err := os.ReadFile(os.Args[2])
	check(err)
	for line := range strings.Lines(string(plan)) {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		name, warm := fields[0], number(fields[2])
		end := warm + number(fields[3])
		check(session.SetWorkMem(number(fields[1])))
		stmt, err := session.Prepare(fields[4])
		check(err)
		var samples []string
		var answer strings.Builder
		var stats [3]int64
		for i := 0; i <= end; i++ {
			jed.ResetQueryMemoryPeak()
			var count int64
			start := time.Now()
			rows, err := session.QueryPrepared(context.Background(), stmt)
			check(err)
			for rows.Next() {
				count++
				if i == end {
					for _, v := range rows.Row() {
						s := v.String()
						fmt.Fprintf(&answer, "%d:%s", len(s), s)
					}
					answer.WriteByte('|')
				}
			}
			elapsed := time.Since(start)
			check(rows.Err())
			if i >= warm && i < end {
				samples = append(samples, strconv.FormatInt(elapsed.Nanoseconds(), 10))
			}
			current := [3]int64{count, rows.Cost(), jed.QueryMemoryPeak()}
			rows.Close()
			if i > 0 && current != stats || jed.QueryMemoryUnderflows() != 0 {
				panic(name)
			}
			stats = current
		}
		fmt.Printf("%s\t%d\t%d\t%d\t%s\t%s\n", name, stats[0], stats[1], stats[2], strings.Join(samples, ","), answer.String())
	}
}
