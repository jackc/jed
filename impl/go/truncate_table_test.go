package jed

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// What the corpus cannot express about TRUNCATE (spec/design/grammar.md §65): page reclamation and the
// stored index trees of a file, seen by the integrity check, and an attached database.

func truncateFixture(t *testing.T, db dbHandle, prefix string) {
	t.Helper()
	mustExec(t, db, "CREATE TABLE "+prefix+"t (id i32 PRIMARY KEY, a i32[], r i32range, u i32 UNIQUE, pad text)")
	mustExec(t, db, "CREATE INDEX t_pad ON "+prefix+"t (pad)")
	if prefix != "" {
		return // GIN and GiST indexes are refused on an attached table.
	}
	mustExec(t, db, "CREATE INDEX t_gin ON t USING gin (a)")
	mustExec(t, db, "CREATE INDEX t_gist ON t USING gist (r)")
	mustExec(t, db, "CREATE INDEX t_part ON t (u) WHERE u > 10")
	mustExec(t, db, "CREATE INDEX t_expr ON t (lower(pad))")
}

func truncateFill(t *testing.T, db dbHandle, prefix string) {
	t.Helper()
	for i := 1; i <= 40; i++ {
		mustExec(t, db, fmt.Sprintf("INSERT INTO %st (id, a, r, u, pad) VALUES (%d, ARRAY[%d, 7], i32range(%d, %d), %d, '%s')",
			prefix, i, i, i, i+3, i, strings.Repeat("P", 60)))
	}
}

func truncateCount(t *testing.T, db dbHandle, prefix string) int {
	t.Helper()
	n := len(queryRows(t, db, "SELECT id FROM "+prefix+"t"))
	for _, where := range []string{"a @> ARRAY[7]", "r && i32range(0, 100)", "u > 10 OR u <= 10", "lower(pad) >= 'p'", "pad >= 'P'"} {
		if got := len(queryRows(t, db, "SELECT id FROM "+prefix+"t WHERE "+where)); got != n {
			t.Fatalf("WHERE %s: %d rows, the table holds %d", where, got, n)
		}
	}
	return n
}

func truncateIntegrity(t *testing.T, db *Database, name string) {
	t.Helper()
	report, err := db.IntegrityCheck(context.Background(), name, IntegrityCheckOptions{Constraints: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Findings) != 0 {
		t.Fatalf("integrity findings: %+v", report.Findings)
	}
}

func TestTruncateOfAFileFreesPagesAndEmptiesEveryIndex(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "truncate.jed")
	db, err := create(path, databaseOptions{PageSize: 512, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	truncateFixture(t, db, "")
	truncateFill(t, db, "")
	mustExec(t, db, "TRUNCATE t")
	truncateFill(t, db, "")
	pages := db.pageHighWater()
	for range 6 {
		mustExec(t, db, "TRUNCATE t")
		if n := truncateCount(t, db, ""); n != 0 {
			t.Fatalf("%d rows after TRUNCATE", n)
		}
		truncateFill(t, db, "")
	}
	// The pages one round frees serve the next.
	if got := db.pageHighWater(); got > 2*pages {
		t.Fatalf("the file grew from %d to %d pages", pages, got)
	}

	mustExec(t, db, "BEGIN")
	mustExec(t, db, "SAVEPOINT s")
	mustExec(t, db, "TRUNCATE t")
	if n := truncateCount(t, db, ""); n != 0 {
		t.Fatalf("%d rows after TRUNCATE", n)
	}
	mustExec(t, db, "INSERT INTO t (id, a, r, u, pad) VALUES (1, ARRAY[7], i32range(1, 2), 1, 'Q')")
	mustExec(t, db, "ROLLBACK TO s")
	if n := truncateCount(t, db, ""); n != 40 {
		t.Fatalf("%d rows after ROLLBACK TO, want 40", n)
	}
	mustExec(t, db, "TRUNCATE t")
	mustExec(t, db, "INSERT INTO t (id, a, r, u, pad) VALUES (1, ARRAY[7], i32range(1, 2), 1, 'Q')")
	mustExec(t, db, "COMMIT")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if n := truncateCount(t, reopened, ""); n != 1 {
		t.Fatalf("%d rows after reopen, want 1", n)
	}
	truncateIntegrity(t, reopened, "main")
}

func TestTruncateAndJoinedWritesOfAnAttachment(t *testing.T) {
	t.Parallel()
	db := memDB()
	if err := db.Attach(context.Background(), "aux", AttachMemory(), AttachOptions{}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, w i32)")
	mustExec(t, db, "INSERT INTO t VALUES (1, 100), (2, 200)")
	truncateFixture(t, db, "aux.")
	truncateFill(t, db, "aux.")

	mustExec(t, db, "UPDATE aux.t AS x SET u = s.w FROM t s WHERE s.id = x.id")
	if n := len(queryRows(t, db, "SELECT id FROM aux.t WHERE u >= 100")); n != 2 {
		t.Fatalf("UPDATE … FROM changed %d rows, want 2", n)
	}
	deleted := queryRows(t, db, "DELETE FROM aux.t AS x USING t s WHERE s.id = x.id AND s.w = $1 RETURNING x.id", IntValue(200))
	if len(deleted) != 1 || deleted[0][0].num != 2 {
		t.Fatalf("DELETE … USING returned %v, want 2", deleted)
	}
	if n := truncateCount(t, db, "aux."); n != 39 {
		t.Fatalf("%d rows after DELETE … USING, want 39", n)
	}

	// One statement over two databases.
	mustExec(t, db, "TRUNCATE aux.t, t")
	if n := truncateCount(t, db, "aux."); n != 0 {
		t.Fatalf("aux.t holds %d rows", n)
	}
	if n := len(queryRows(t, db, "SELECT id FROM t")); n != 0 {
		t.Fatalf("t holds %d rows", n)
	}
	truncateIntegrity(t, db, "main")
	truncateIntegrity(t, db, "aux")
}
