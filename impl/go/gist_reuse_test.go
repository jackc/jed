package jed

import (
	"path/filepath"
	"slices"
	"testing"
)

// The ordinary incremental path must leave every page of an untouched
// index alone, including during the retirement walk on the first commit.
func TestGistCommitIO(t *testing.T) {
	s := gistScalarTableDB(t)
	defer s.Close()
	run(t, s, "INSERT INTO t SELECT i::i32, i::i32 FROM generate_series(100,398) AS s(i)")
	img, err := s.toImage(goldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	db, io := openCountingGistImage(t, img, goldenPageSize, goldenEnv())
	defer db.Close()
	defer setVerifyLivePages(verifyLivePages.Swap(false)) // the verifier deliberately walks every page
	root := func() pageRef { return db.committed.gistTreeFor("t_room_gist").root.disk.ref }
	before := root()
	run(t, db, "CREATE TABLE unrelated (id i32 PRIMARY KEY)")
	if root() != before || io.reads != 0 || io.writes != 0 {
		t.Fatalf("unrelated commit: root %v -> %v, %d reads, %d writes", before, root(), io.reads, io.writes)
	}
	// The cold writer faults a path, then checks that path for retention
	// and retirement. A canonical rebuild would read every page here.
	run(t, db, "INSERT INTO t VALUES (400,400)")
	if root() == before || io.reads == 0 || io.reads >= io.pages/2 || io.writes == 0 || io.writes >= io.pages/2 {
		t.Fatalf("append: root %v -> %v, %d reads, %d writes for a %d page index", before, root(), io.reads, io.writes, io.pages)
	}
	setVerifyLivePages(true)
	// This last insertion filled its leaf without splitting it. Restoring
	// the original path across two statements must also restore its root.
	before, io.writes = root(), 0
	run(t, db, "BEGIN")
	run(t, db, "UPDATE t SET room = 1000 WHERE id = 400")
	run(t, db, "UPDATE t SET room = 400 WHERE id = 400")
	run(t, db, "COMMIT")
	if root() != before || io.writes != 0 {
		t.Fatalf("restored keys: root %v -> %v, %d writes", before, root(), io.writes)
	}
}

// Each cold edit must stay local through staging, serialization and
// retirement. Scanning the whole index would defeat this read bound even
// if the writer retained most of the pages on disk.
func TestGistColdEditIO(t *testing.T) {
	s := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	defer s.Close()
	run(t, s, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	run(t, s, "INSERT INTO t SELECT i,i FROM generate_series(1,512) s(i)")
	run(t, s, "CREATE INDEX g ON t USING gist(v)")
	image, err := s.toImage(goldenPageSize, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer setVerifyLivePages(verifyLivePages.Swap(false))
	for _, sql := range []string{
		"INSERT INTO t VALUES (0,250)",
		"UPDATE t SET v = 513 WHERE id = 512",
		"DELETE FROM t WHERE id = 512",
	} {
		t.Run(sql, func(t *testing.T) {
			db, io := openCountingGistImage(t, slices.Clone(image), goldenPageSize, goldenEnv())
			defer db.Close()
			base := db.committed.gistTreeFor("g")
			run(t, db, "BEGIN")
			run(t, db, sql)
			store := db.readSnap().indexStore("g")
			if store.treeRoot() != nil || store.gist == nil || store.gist == base || base.root.disk == nil {
				t.Fatal("expected an edited GiST tree and an unchanged committed root")
			}
			run(t, db, "COMMIT")
			if io.reads == 0 || io.reads >= io.pages/4 || io.writes == 0 || io.writes >= io.pages/4 {
				t.Fatalf("%d reads, %d writes for a %d page index", io.reads, io.writes, io.pages)
			}
		})
	}
}

func TestGistRetainedSubtrees(t *testing.T) {
	defer setVerifyLivePages(verifyLivePages.Swap(true))
	for _, backing := range []string{"memory", "encrypted"} {
		t.Run(backing, func(t *testing.T) {
			var db *Database
			if backing == "encrypted" {
				db = encSealedHandle(t, filepath.Join(t.TempDir(), "reuse.jed"), encKey(), encPage)
			} else {
				db = newInMemoryWithPageSize(goldenPageSize, goldenEnv())
			}
			defer db.Close()
			run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
			run(t, db, "INSERT INTO t SELECT i::i32, i::i32 FROM generate_series(1,128) AS s(i)")
			run(t, db, "CREATE INDEX g ON t USING gist (v)")
			store := func() *tableStore { return db.core.roots.Load().committed.indexStore("g") }
			// Include the authentication tag in the identity. Walking every
			// reference also verifies that the surviving subtrees still open.
			refs := func() map[pageRef]bool {
				t.Helper()
				out := map[pageRef]bool{}
				if err := store().gist.root.walk(map[uint32]bool{}, nil, func(ref pageRef, n *gistNode) error {
					out[ref] = n.leaf
					return nil
				}, nil); err != nil {
					t.Fatal(err)
				}
				return out
			}
			before := refs()
			run(t, db, "INSERT INTO t VALUES (129,129)")
			after := refs()
			var leaves, interiors int
			for ref, leaf := range after {
				if _, ok := before[ref]; ok {
					if leaf {
						leaves++
					} else {
						interiors++
					}
				}
			}
			if leaves == 0 || interiors == 0 || leaves+interiors == len(after) {
				t.Fatalf("append retained %d leaves and %d interiors of %d pages", leaves, interiors, len(after))
			}
			run(t, db, "REINDEX INDEX g")
			for ref := range refs() {
				if _, ok := after[ref]; ok {
					t.Fatalf("REINDEX retained page %d", ref.page)
				}
			}
			run(t, db, "DELETE FROM t")
			if store().gist != nil {
				t.Fatal("empty index retained retired page references")
			}
			run(t, db, "INSERT INTO t VALUES (1,1)")
			if len(refs()) != 1 {
				t.Fatal("expected a single fresh leaf")
			}
		})
	}
}
