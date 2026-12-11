// The shared driver supplies the SQL, checks the images and compares timings.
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
	path := os.Args[1]
	rounds, err := strconv.Atoi(os.Args[2])
	check(err)
	probe := os.Args[3]
	ctx := context.Background()
	seed, err := jed.CreateMemory(jed.MemoryOptions{})
	check(err)
	for _, sql := range os.Args[4:] {
		_, err = seed.Exec(ctx, sql)
		check(err)
	}
	image, err := seed.Serialize(ctx, "main")
	check(err)
	check(seed.Close())
	opts := jed.OpenOptions{SkipFsync: true, Locking: jed.LockingNone}
	for range rounds {
		check(os.WriteFile(path, image, 0o600))
		start := time.Now()
		db, err := jed.Open(path, opts)
		check(err)
		opened := time.Since(start)
		rows, err := db.Query(ctx, probe)
		check(err)
		var result []string
		for rows.Next() {
			result = append(result, rows.Row()[0].String())
		}
		check(rows.Err())
		elapsed := time.Since(start)
		rows.Close()
		check(db.Close())
		fmt.Println(opened.Nanoseconds(), elapsed.Nanoseconds(), strings.Join(result, ","))
	}
}
