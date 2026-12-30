package jed

// Reclamation in a never-reopened store (an in-memory database or attachment, a session temp domain):
// each commit lists the pages it orphans on the store's in-memory free list, and the next commit
// reuses them (spec/design/incremental-reclaim.md §10). These per-core tests cover what the corpus
// cannot: the accounting invariant after every commit (every body page below the high-water is live or
// listed), that no reachability walk runs, and the watermark gate (a pinned reader holds back the
// generations listed after its version, and only those).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// memoryUnlisted is the dead pages of an in-memory store that its free list does not name: zero after
// every commit of a store created empty.
func memoryUnlisted(st *storage) int {
	return int(st.pageCount) - int(st.paging.cap().firstBody()) - int(st.live.live) - len(st.freePages)
}

// churnSetup builds a small multi-level tree in an in-memory database at page 256.
func churnSetup(t *testing.T) (*Database, *Session) {
	t.Helper()
	db := newInMemoryWithPageSize(256, NewEnvironment())
	sess := mustSession(db, SessionOptions{})
	sessExec(t, sess, "CREATE TABLE t (id i32 PRIMARY KEY, pad text)")
	base := strings.Repeat("x", 40)
	for i := 1; i <= 30; i++ {
		sessExec(t, sess, fmt.Sprintf("INSERT INTO t VALUES (%d, 'r%02d-%s')", i, i, base))
	}
	return db, sess
}

// churnSQL is the single-row UPDATE of round k: an autocommit copy-on-write commit that orphans its
// root→leaf path and the catalog pages it changed.
func churnSQL(k int) string {
	return fmt.Sprintf("UPDATE t SET pad = 'a%d-%s' WHERE id = 15", k, strings.Repeat("y", 40))
}

// Not parallel: reclaimWalks is process-wide, and top-level parallel tests start only after the
// sequential ones finish.
func TestInMemoryChurnStaysAtLivePages(t *testing.T) {
	if !incrOn() {
		t.Skip("a Go-only prototype that disables incremental reclamation is on")
	}
	const rounds = 300
	db, sess := churnSetup(t)
	defer db.Close()
	st := db.core.storage
	walks := reclaimWalks.Load()
	var written uint32
	for k := 0; k < rounds; k++ {
		before := st.pageCount
		sessExec(t, sess, churnSQL(k))
		if n := memoryUnlisted(st); n != 0 {
			t.Fatalf("round %d: %d pages, %d live, %d free: %d dead pages unlisted", k, st.pageCount, st.live.live, len(st.freePages), n)
		}
		if len(st.incr.gens) != 1 {
			t.Fatalf("round %d: %d generations with no reader pinned, want the commit's own", k, len(st.incr.gens))
		}
		if k == 0 {
			written = uint32(len(st.incr.gens[0].pages)) // an update in place orphans what it writes
		} else if st.pageCount != before {
			t.Fatalf("round %d: the high-water moved from %d to %d under steady churn", k, before, st.pageCount)
		}
	}
	if n := reclaimWalks.Load() - walks; n != 0 {
		t.Fatalf("%d of %d commits walked the database (want 0)", n, rounds)
	}
	// The store holds its live pages plus one commit's path, not twice its live pages.
	first := st.paging.cap().firstBody()
	if want := first + st.live.live + written; st.pageCount > want {
		t.Fatalf("high-water %d after churn, want at most %d (%d live + %d written by one commit)", st.pageCount, want, st.live.live, written)
	}
	reached, err := db.core.roots.Load().committed.reachablePages(st.paging, nil)
	if err != nil {
		t.Fatal(err)
	}
	if uint32(len(reached)) != st.live.live {
		t.Fatalf("live count %d, but %d pages are reachable", st.live.live, len(reached))
	}

	// The churned value and every row survive the reuse (a reused page was dead, never a live one).
	want := fmt.Sprintf("a%d-%s", rounds-1, strings.Repeat("y", 40))
	got := queryRows(t, sess, "SELECT pad FROM t WHERE id = 15")
	if len(got) != 1 || got[0][0].str() != want {
		t.Fatalf("row 15 pad = %v, want %q", got, want)
	}
	if n := len(queryRows(t, sess, "SELECT id FROM t")); n != 30 {
		t.Fatalf("want 30 rows after churn, got %d", n)
	}
}

func TestPinnedReaderHoldsBackOnlyLaterGenerations(t *testing.T) {
	if !incrOn() {
		t.Skip("a Go-only prototype that disables incremental reclamation is on")
	}
	t.Parallel()
	db, sess := churnSetup(t)
	defer db.Close()
	st := db.core.storage

	// A delete lists a large generation; the reader then pins the delete's version.
	sessExec(t, sess, "DELETE FROM t WHERE id > 20")
	listed := len(st.incr.gens[0].pages)
	if listed < 4 {
		t.Fatalf("the delete listed only %d pages", listed)
	}
	reader := db.readSession()
	settled := st.pageCount

	// That generation is not after the reader's version: commits reuse it with the reader open, so
	// the high-water holds until it is used up, while each commit's own orphans wait.
	sessExec(t, sess, churnSQL(0))
	if st.pageCount != settled {
		t.Fatalf("a commit under the reader raised the high-water from %d to %d; the delete's pages were reusable", settled, st.pageCount)
	}
	if len(st.incr.gens) != 1 {
		t.Fatalf("%d generations after one commit under the reader, want 1", len(st.incr.gens))
	}
	for k := 1; k < 100; k++ {
		sessExec(t, sess, churnSQL(k))
		if n := memoryUnlisted(st); n != 0 {
			t.Fatalf("round %d under the reader: %d dead pages unlisted", k, n)
		}
	}
	if len(st.incr.gens) != 100 {
		t.Fatalf("%d generations after 100 commits under the reader, want 100", len(st.incr.gens))
	}
	withReader := st.pageCount
	if withReader < settled+100 {
		t.Fatalf("100 commits under the reader raised the high-water only from %d to %d; their orphans must wait", settled, withReader)
	}
	if got := queryRows(t, reader, "SELECT id FROM t"); len(got) != 20 {
		t.Fatalf("the reader sees %d rows, want 20", len(got))
	}

	// Closing the reader merges every generation: further churn reuses them and never extends.
	reader.Close()
	for k := 100; k < 200; k++ {
		sessExec(t, sess, churnSQL(k))
		if len(st.incr.gens) != 1 {
			t.Fatalf("round %d after the reader closed: %d generations, want 1", k, len(st.incr.gens))
		}
	}
	if st.pageCount != withReader {
		t.Fatalf("after the reader closed the high-water moved from %d to %d", withReader, st.pageCount)
	}
	if n := memoryUnlisted(st); n != 0 {
		t.Fatalf("%d dead pages unlisted after the reader closed", n)
	}
}

// A session temp domain follows the same rule, gated on the session's own streaming cursors.
func TestTempDomainChurnStaysAtLivePages(t *testing.T) {
	if !incrOn() {
		t.Skip("a Go-only prototype that disables incremental reclamation is on")
	}
	t.Parallel()
	db := newInMemoryWithPageSize(256, NewEnvironment())
	defer db.Close()
	sess := mustSession(db, SessionOptions{})
	sessExec(t, sess, "CREATE TEMP TABLE t (id i32 PRIMARY KEY, pad text)")
	base := strings.Repeat("x", 40)
	for i := 1; i <= 30; i++ {
		sessExec(t, sess, fmt.Sprintf("INSERT INTO t VALUES (%d, 'r%02d-%s')", i, i, base))
	}
	st := sess.engine.tempStorage
	sessExec(t, sess, churnSQL(0))
	settled := st.pageCount
	for k := 1; k < 300; k++ {
		sessExec(t, sess, churnSQL(k))
		if n := memoryUnlisted(st); n != 0 {
			t.Fatalf("round %d: %d pages, %d live, %d free: %d dead pages unlisted", k, st.pageCount, st.live.live, len(st.freePages), n)
		}
	}
	if st.pageCount != settled {
		t.Fatalf("the temp high-water moved from %d to %d under steady churn", settled, st.pageCount)
	}
	if n := len(queryRows(t, sess, "SELECT id FROM t")); n != 30 {
		t.Fatalf("want 30 temp rows after churn, got %d", n)
	}
}

// An in-memory database loaded from a file's raw bytes starts as that file: its free list is the
// image's, and its first commit also lists the image's free-list chain and manifest pages, which an
// in-memory store never writes (incremental-reclaim.md §10.4). The corpus cannot express this: it has
// no way to hand a database its own file's bytes.
func TestInMemoryStoreLoadedFromFileBytes(t *testing.T) {
	if !incrOn() {
		t.Skip("a Go-only prototype that disables incremental reclamation is on")
	}
	t.Parallel()
	path := filepath.Join(t.TempDir(), "source.jed")
	file, err := create(path, databaseOptions{PageSize: 256, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, file, "CREATE TABLE t (id i32 PRIMARY KEY, pad text)")
	mustExec(t, file, "INSERT INTO t SELECT g, 'pad-pad-pad-pad-pad-pad-pad-pad' || g::text FROM generate_series(1, 400) g")
	mustExec(t, file, "DELETE FROM t WHERE id > 100")
	if file.freeChain == nil || len(file.freeChain.refs) == 0 {
		t.Fatal("the source file persisted no free-list chain")
	}
	chain := len(file.freeChain.refs)
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	db, err := Deserialize(raw, DeserializeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	st := db.core.storage
	loadedFree, loadedPages := len(st.freePages), st.pageCount
	if loadedFree == 0 {
		t.Fatal("the loaded store did not take the image's free list")
	}
	// Before its first commit the image's chain pages are neither live nor listed.
	if n := memoryUnlisted(st); n != chain+st.incr.tolerated {
		t.Fatalf("loaded: %d pages off both counts, want the %d chain pages and %d leaked", n, chain, st.incr.tolerated)
	}
	sess := mustSession(db, SessionOptions{})
	for k := 0; k < 50; k++ {
		sessExec(t, sess, fmt.Sprintf("UPDATE t SET pad = 'r%d' WHERE id = 50", k))
		if st.freeChain != nil {
			t.Fatalf("round %d: an in-memory store kept a free-list chain", k)
		}
		if n := memoryUnlisted(st); n != st.incr.tolerated {
			t.Fatalf("round %d: %d dead pages unlisted, want %d", k, n, st.incr.tolerated)
		}
		if err := st.incrCheckMemory(db.core.roots.Load().committed); err != nil {
			t.Fatalf("round %d: %v", k, err)
		}
	}
	// The churn ran inside the image's free pages.
	if st.pageCount != loadedPages {
		t.Fatalf("the high-water moved from %d to %d with %d free pages loaded", loadedPages, st.pageCount, loadedFree)
	}
	if n := len(queryRows(t, sess, "SELECT id FROM t")); n != 100 {
		t.Fatalf("want 100 rows, got %d", n)
	}
}

// A store loaded from a corrupt image can orphan a page twice, or orphan a page its free list
// holds. The commit fails closed (XX001) before it writes anything, the store's accounting is
// unchanged, and the next commit succeeds. A healthy store cannot reach this, so the test plants the
// page through the empty-image list, which joins every commit's orphan set.
func TestInMemoryCommitFailsClosedOnATwiceOrphanedPage(t *testing.T) {
	if !incrOn() {
		t.Skip("a Go-only prototype that disables incremental reclamation is on")
	}
	t.Parallel()
	db, sess := churnSetup(t)
	defer db.Close()
	st := db.core.storage
	for k := 0; k < 20; k++ {
		sessExec(t, sess, churnSQL(k))
	}
	pages, live, free := st.pageCount, st.live.live, len(st.freePages)
	expect := func(what, message string) {
		t.Helper()
		_, err := sess.Exec(context.Background(), churnSQL(100))
		var ee *EngineError
		if !errors.As(err, &ee) || ee.State != DataCorrupted || ee.Message != message {
			t.Fatalf("%s: got %v, want XX001 %q", what, err, message)
		}
		if st.pageCount != pages || st.live.live != live || len(st.freePages) != free {
			t.Fatalf("%s: the failed commit changed the page accounting", what)
		}
	}

	// The catalog root is rewritten, and so orphaned, by every commit.
	st.initial = []uint32{st.budget.lastCatRoot.page}
	expect("a page orphaned twice", "a page is referenced twice")
	st.initial = []uint32{st.freePages[len(st.freePages)-1]}
	expect("an orphan on the free list", "a referenced page is on the free list")

	st.initial = nil
	sessExec(t, sess, churnSQL(102))
	if n := memoryUnlisted(st); n != 0 {
		t.Fatalf("%d dead pages unlisted after the failed commits", n)
	}
	if err := st.incrCheckMemory(db.core.roots.Load().committed); err != nil {
		t.Fatal(err)
	}
}
