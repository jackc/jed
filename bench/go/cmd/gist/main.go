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
	probe, unrelated, edit, verify := os.Args[3], os.Args[4], os.Args[5], os.Args[6]
	ctx := context.Background()
	seed, err := jed.CreateMemory(jed.MemoryOptions{})
	check(err)
	for _, sql := range os.Args[7:] {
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
		var result []string
		read := func(sql string) {
			rows, err := db.Query(ctx, sql)
			check(err)
			defer rows.Close()
			for rows.Next() {
				result = append(result, rows.Row()[0].String())
			}
			check(rows.Err())
		}
		read(probe)
		elapsed := time.Since(start)
		start = time.Now()
		_, err = db.Exec(ctx, unrelated)
		check(err)
		write := time.Since(start)
		check(db.Close())
		start = time.Now()
		db, err = jed.Open(path, opts)
		check(err)
		reopen := time.Since(start)
		start = time.Now()
		_, err = db.Exec(ctx, edit)
		check(err)
		update := time.Since(start)
		check(db.Close())
		db, err = jed.Open(path, opts)
		check(err)
		read(verify)
		check(db.Close())
		fmt.Println(opened.Nanoseconds(), elapsed.Nanoseconds(), write.Nanoseconds(), reopen.Nanoseconds(),
			update.Nanoseconds(), strings.Join(result, ","))
	}
}
