package jed

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// PROTOTYPE (catalog_tree.go; spec/design/catalog-tree.md §9). These tests run only with
// JED_CATALOG_TREE=1: they cover the paths the simulator's small catalogs may not reach.

// catTreeInteriors is the pages of the committed catalog tree's interior nodes, and its node count.
func catTreeInteriors(db *Database) (map[uint32]bool, int) {
	out := map[uint32]bool{}
	nodes := 0
	var walk func(n *pnode)
	walk = func(n *pnode) {
		nodes++
		if len(n.children) == 0 {
			return
		}
		out[n.page] = true
		for _, c := range n.children {
			if c.node == nil {
				nodes++
			} else {
				walk(c.node)
			}
		}
	}
	if st := db.core.roots.Load().committed.stores[catStoreKey]; st != nil && st.treeRoot() != nil {
		walk(st.treeRoot())
	}
	return out, nodes
}

func catTreeClean(t *testing.T, db *Database, when string) {
	t.Helper()
	report, err := db.IntegrityCheck(context.Background(), "main", IntegrityCheckOptions{Constraints: true})
	if err != nil {
		t.Fatalf("%s: integrity check: %v", when, err)
	}
	if len(report.Findings) != 0 {
		t.Fatalf("%s: integrity findings: %+v", when, report.Findings)
	}
}

// A catalog of several levels, with a body on an overflow chain: its interiors keep their page while
// state entries change under them, a catalog page at the top of the file moves so the file can
// shorten, and the file reopens to the same catalog.
func TestCatalogTreeDefersAndMigrates(t *testing.T) {
	if !catTreeOn() {
		t.Skip("JED_CATALOG_TREE is off")
	}
	path := filepath.Join(t.TempDir(), "catalog-tree.jed")
	db := createCompactFile(t, path)
	s := mustSession(db, SessionOptions{})
	exec := func(sql string) {
		t.Helper()
		if _, err := queryOutcome(s, sql, nil); err != nil {
			t.Fatalf("%.80q: %v", sql, err)
		}
	}
	for i := 0; i < 60; i++ {
		exec(fmt.Sprintf("CREATE TABLE w%02d (id i64 PRIMARY KEY, a text, b i64, c text)", i))
		exec(fmt.Sprintf("INSERT INTO w%02d SELECT g, 'v' || g, g %% 13, lpad(g::text, 20, 'q') FROM generate_series(1, 300) g", i))
		exec(fmt.Sprintf("ANALYZE w%02d", i))
	}
	// A view definition longer than a page: its body goes to an overflow chain.
	var in []string
	for i := 0; i < 900; i++ {
		in = append(in, fmt.Sprintf("'literal-%04d'", i))
	}
	exec("CREATE VIEW longv AS SELECT id FROM w00 WHERE a IN (" + strings.Join(in, ", ") + ")")
	exec("CREATE SEQUENCE sq")
	exec("CREATE TABLE t (id i64 PRIMARY KEY, pad text, n i64)")
	exec("INSERT INTO t SELECT g, lpad(g::text, 300, 'x'), g % 7 FROM generate_series(1, 2000) g")
	exec("CREATE TABLE small (id i64 PRIMARY KEY, n i64)")
	exec("INSERT INTO small SELECT g, g FROM generate_series(1, 5) g")
	exec("CREATE TABLE big (id i64 PRIMARY KEY, pad text)")
	exec("INSERT INTO big SELECT g, lpad(g::text, 300, 'z') FROM generate_series(1, 20000) g")
	s.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(path, OpenOptions{SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	interiors, nodes := catTreeInteriors(db)
	if len(interiors) == 0 || nodes < 8 {
		t.Fatalf("the catalog should be a tree of several levels: %d nodes, %d interiors", nodes, len(interiors))
	}
	catTreeClean(t, db, "after reopen")
	s = mustSession(db, SessionOptions{})
	exec("DROP TABLE big")
	peak := db.pageHighWater()
	deferredCatalog, retainedRoot := false, 0
	for k := 0; k < 900; k++ {
		before, _ := catTreeInteriors(db)
		rootBefore := db.core.roots.Load().committed.stores[catStoreKey].treeRoot().page
		switch k % 3 {
		case 0:
			exec(fmt.Sprintf("UPDATE t SET pad = 'r%d' || repeat('y', 200), n = n + 7 WHERE id = %d", k, 1+k%2000))
		case 1:
			exec(fmt.Sprintf("INSERT INTO small VALUES (%d, %d)", 1000+k, k))
		default:
			exec("SELECT nextval('sq')")
		}
		// A catalog interior that keys a remap entry kept its page while a child under it moved.
		for p := range db.core.storage.paging.remap.parents() {
			if before[p] {
				deferredCatalog = true
			}
		}
		if k%3 != 0 && db.core.roots.Load().committed.stores[catStoreKey].treeRoot().page == rootBefore {
			retainedRoot++
		}
	}
	if !deferredCatalog {
		t.Fatal("no commit deferred a catalog interior")
	}
	if retainedRoot == 0 {
		t.Fatal("every state change moved the catalog tree's root")
	}
	if got := db.pageHighWater(); got >= peak {
		t.Fatalf("the file never shortened after the drop: high-water %d, peak %d", got, peak)
	}
	catTreeClean(t, db, "after the commits")
	count := func() string {
		t.Helper()
		o, err := queryOutcome(s, "SELECT (SELECT count(*) FROM small), (SELECT sum(n) FROM t), (SELECT count(*) FROM longv), nextval('sq')", nil)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(o.Rows)
	}
	want := count()
	s.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, OpenOptions{SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	catTreeClean(t, db, "after the second reopen")
	s = mustSession(db, SessionOptions{})
	defer s.Close()
	// nextval advanced once more between the two reads; compare everything but it.
	got := count()
	if cut := func(v string) string { return v[:strings.LastIndex(v, " ")] }; cut(got) != cut(want) {
		t.Fatalf("after reopen: got %s, want %s", got, want)
	}
}
