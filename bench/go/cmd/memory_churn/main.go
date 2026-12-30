// The shared driver supplies the SQL and compares timings and storage across cores.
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

func main() {
	rounds, err := strconv.Atoi(os.Args[1])
	check(err)
	commits, err := strconv.Atoi(os.Args[2])
	check(err)
	verify := os.Args[3]
	kinds, err := strconv.Atoi(os.Args[4])
	check(err)
	churn, setup := os.Args[5:5+kinds], os.Args[5+kinds:]
	ctx := context.Background()
	for range rounds {
		db, err := jed.CreateMemory(jed.MemoryOptions{})
		check(err)
		for _, sql := range setup {
			_, err = db.Exec(ctx, sql)
			check(err)
		}
		loaded, err := db.StorageBytes("main")
		check(err)
		statements := make([]string, commits)
		for i := range statements {
			statements[i] = strings.ReplaceAll(churn[i%kinds], "{i}", strconv.Itoa(i))
		}
		start := time.Now()
		for _, sql := range statements {
			_, err = db.Exec(ctx, sql)
			check(err)
		}
		elapsed := time.Since(start)
		churned, err := db.StorageBytes("main")
		check(err)
		rows, err := db.Query(ctx, verify)
		check(err)
		var result string
		for rows.Next() {
			result = rows.Row()[0].String()
		}
		check(rows.Err())
		rows.Close()
		check(db.Close())
		fmt.Println(elapsed.Nanoseconds(), loaded, churned, result)
	}
}
