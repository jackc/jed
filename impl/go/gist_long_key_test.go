package jed

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

// A row whose storage key leaves no room for its leaf entry is refused on every path that adds an entry:
// a bulk build, an edit of an established tree, and CREATE INDEX (gist.md §4.1). The corpus has no
// setting for the page size.
func TestGistEntryLongerThanNode(t *testing.T) {
	ctx := context.Background()
	db, err := Create(filepath.Join(t.TempDir(), "long.jed"), CreateOptions{PageSize: 256, Open: OpenOptions{SkipFsync: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	run := func(sql, want string) {
		t.Helper()
		_, err := db.Exec(ctx, sql)
		if got := encCode(err); got != want {
			t.Fatalf("%s: got %q (%v), want %q", sql, got, err, want)
		}
	}
	insert := func(first, last, length int) string {
		return fmt.Sprintf("INSERT INTO t SELECT repeat('k', %d) || g, int4range(g, g + 2) FROM generate_series(%d, %d) g", length-1, first, last)
	}
	run("CREATE TABLE t (id text PRIMARY KEY, r int4range)", "")
	run("CREATE INDEX t_r ON t USING gist (r)", "")
	const longest = 185
	run(insert(1, 9, longest+1), "54000")
	run(insert(1, 9, longest), "")
	run(insert(1, 9, longest+1), "54000")
	run(insert(1, 9, longest-1), "")
	run("DROP INDEX t_r", "")
	run(insert(1, 1, longest+1), "")
	run("CREATE INDEX t_r ON t USING gist (r)", "54000")
	run("DELETE FROM t WHERE length(id) > "+fmt.Sprint(longest), "")
	run("CREATE INDEX t_r ON t USING gist (r)", "")
	report, err := db.IntegrityCheck(ctx, "main", IntegrityCheckOptions{Level: IntegrityFull})
	if err != nil || !report.OK() {
		t.Fatalf("integrity: %+v, %v", report, err)
	}
}
