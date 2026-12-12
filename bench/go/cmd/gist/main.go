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
	"github.com/jackc/jed/impl/go/hostext/layouts"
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
	insert, remove := os.Args[7], os.Args[8]
	orderedInsert, orderedCheck := os.Args[9], os.Args[10]
	second, third := path+".mutations", path+".ordered"
	ctx := context.Background()
	var env *jed.Environment
	if os.Args[11] == "layouts" {
		builder := jed.NewEnvironmentBuilder()
		check(layouts.Register(builder))
		env = builder.Build()
	}
	seed, err := jed.CreateMemory(jed.MemoryOptions{Environment: env})
	check(err)
	for _, sql := range os.Args[12:] {
		_, err = seed.Exec(ctx, sql)
		check(err)
	}
	image, err := seed.Serialize(ctx, "main")
	check(err)
	check(seed.Close())
	opts := jed.OpenOptions{Environment: env, SkipFsync: true, Locking: jed.LockingNone}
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
		check(os.WriteFile(second, image, 0o600))
		commit := func(target, sql string) time.Duration {
			d, err := jed.Open(target, opts)
			check(err)
			start := time.Now()
			_, err = d.Exec(ctx, sql)
			check(err)
			took := time.Since(start)
			check(d.Close())
			return took
		}
		added := commit(second, insert)
		deleted := commit(second, remove)
		db, err = jed.Open(second, opts)
		check(err)
		read(probe)
		check(db.Close())
		check(os.WriteFile(third, image, 0o600))
		ordered := commit(third, orderedInsert)
		db, err = jed.Open(third, opts)
		check(err)
		read(orderedCheck)
		check(db.Close())
		fmt.Println(opened.Nanoseconds(), elapsed.Nanoseconds(), write.Nanoseconds(), reopen.Nanoseconds(),
			update.Nanoseconds(), added.Nanoseconds(), deleted.Nanoseconds(), ordered.Nanoseconds(), strings.Join(result, ","))
	}
}
