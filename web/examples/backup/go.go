package main

import (
	"context"
	"fmt"
	"log"

	jed "github.com/jackc/jed/impl/go"
)

func main() {
	db, err := jed.Open("tracker.jed", jed.OpenOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()

	// The database stays in use while the backup runs. The copy holds what was committed when the
	// backup began. The destination must not exist yet.
	if err := db.Backup(ctx, "tracker-backup.jed", jed.BackupPageIdentical); err != nil {
		log.Fatal(err)
	}

	// The compacted form leaves out free pages, so it is the smallest file.
	if err := db.Backup(ctx, "tracker-small.jed", jed.BackupCompacted); err != nil {
		log.Fatal(err)
	}

	// A backup is an ordinary database file.
	backup, err := jed.Open("tracker-backup.jed", jed.OpenOptions{})
	if err != nil {
		log.Fatal(err)
	}
	defer backup.Close()
	var issues int64
	if err := backup.QueryRow(ctx, "SELECT count(*) FROM issues").Scan(&issues); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("backed up %d issues\n", issues)
}
