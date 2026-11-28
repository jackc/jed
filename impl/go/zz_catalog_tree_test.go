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

	// A page-identical backup copies the catalog tree's nodes and the overflow chain of the long
	// view's body with everything else (spec/pageservice/README.md §6.6).
	dest := filepath.Join(t.TempDir(), "catalog-tree-backup.jed")
	if err := backupForTesting(db, dest, true); err != nil {
		t.Fatalf("page-identical backup: %v", err)
	}
	cp, err := Open(dest, OpenOptions{SkipFsync: true})
	if err != nil {
		t.Fatalf("open the backup: %v", err)
	}
	defer cp.Close()
	catTreeClean(t, cp, "the backup")
	cs := mustSession(cp, SessionOptions{})
	defer cs.Close()
	if o, err := queryOutcome(cs, "SELECT count(*) FROM longv", nil); err != nil {
		t.Fatalf("the backup's long view: %v", err)
	} else if len(o.Rows) != 1 {
		t.Fatalf("the backup's long view returned %d rows", len(o.Rows))
	}
}

// The storage limit's repair exemption (memory.md §8.3) must not admit a commit that grows the
// catalog, and a commit keeps that fact when forced compaction makes it plan a second time: the second
// plan finds the catalog tree already edited.
func TestCatalogTreeGrowthSurvivesReplan(t *testing.T) {
	if !catTreeOn() {
		t.Skip("JED_CATALOG_TREE is off")
	}
	db := memDB()
	s := mustSession(db, SessionOptions{})
	defer s.Close()
	storageExec(t, s, "CREATE TABLE t (id i32 PRIMARY KEY, v text)")
	storageExec(t, s, storageBatch(0, 200))
	// The update leaves its old path dead until a compaction lists it.
	storageExec(t, s, "UPDATE t SET v = v || 'y' WHERE id < 20")
	if err := db.setMaxStorageBytesRaw("main", mustStorageBytes(t, db, "main")); err != nil {
		t.Fatal(err)
	}
	// A view whose definition needs more pages than the compaction frees. It stages no row.
	var in []string
	x := uint64(88172645463325252)
	for i := 0; i < 400; i++ {
		var lit strings.Builder
		for j := 0; j < 32; j++ {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			fmt.Fprintf(&lit, "%016x", x)
		}
		in = append(in, "'"+lit.String()+"'")
	}
	before := mustStorageBytes(t, db, "main")
	if code := storageExecCode(s, "CREATE VIEW wide AS SELECT id FROM t WHERE v IN ("+strings.Join(in, ", ")+")"); code != "54P06" {
		t.Fatalf("a view that grows the catalog past the limit: want 54P06, got %q (storage %d -> %d)", code, before, mustStorageBytes(t, db, "main"))
	}
}

// A catalog page at the migration page is moved only when the commit's next page is lower: with reuse
// held back, or every free page outside the pending batch's allowance, the move would land it at the
// top of the file again.
func TestCatalogMigrateTargetNeedsALowerPage(t *testing.T) {
	const m = 9
	for _, c := range []struct {
		name  string
		alloc pageAlloc
		want  uint32
	}{
		{"a free page below", pageAlloc{free: []uint32{3, 5}, next: 10, reuse: true}, m},
		{"reuse held back", pageAlloc{free: []uint32{3, 5}, next: 10, reuse: false}, 0},
		{"no free page allowed", pageAlloc{free: []uint32{3, 5}, next: 10, reuse: true, allowed: map[uint32]bool{}}, 0},
		{"one allowed, after a skipped one", pageAlloc{free: []uint32{3, 5}, next: 10, reuse: true, allowed: map[uint32]bool{5: true}}, m},
		{"the free pages already taken", pageAlloc{free: []uint32{3, 5}, cursor: 2, next: 10, reuse: true}, 0},
		{"no migration page", pageAlloc{free: []uint32{3}, next: 10, reuse: true}, 0},
	} {
		in := uint32(m)
		if c.name == "no migration page" {
			in = 0
		}
		a := c.alloc
		if got := catMigrateTarget(in, &a); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
		if a.cursor != c.alloc.cursor || a.next != c.alloc.next || len(a.skipped) != 0 {
			t.Errorf("%s: the check consumed a page", c.name)
		}
	}
}

// planCatalog on a catalog root interior (persisted at page 10) under which one leaf moved. With
// room in the list the root keeps its page and takes an entry; with none the catalog retains nothing
// and the entries its old root keyed are dropped, while another tree's entry is left alone.
func TestPlanCatalogRetainsOrFallsBack(t *testing.T) {
	prevRoot := &pnode{keys: [][]byte{{5}}, children: []childRef{onDiskRef(plainRef(20)), onDiskRef(plainRef(21))}, page: 10}
	dirtyLeaf := &pnode{keys: [][]byte{{1}}, vals: []storedRow{{ByteaValue(nil)}}, weights: []uint32{1}, origin: plainRef(20)}
	newRoot := func() *pnode {
		return &pnode{keys: [][]byte{{5}}, children: []childRef{residentRef(dirtyLeaf), onDiskRef(plainRef(21))}, origin: plainRef(10), sameKeys: true}
	}
	ctx := func(capacity int) *deferCtx {
		e := newRemapState()
		e.set(10, 1, plainRef(21)) // the committed list: slot 1 of the old root moved earlier
		e.set(77, 0, plainRef(78)) // another tree's entry
		return &deferCtx{remap: e, retain: map[uint32]bool{}, capacity: capacity, catPrev: prevRoot, e0Parents: e.parents()}
	}

	d := ctx(3)
	d.planCatalog(newRoot())
	if !d.retain[10] || d.remap.len() != 2 || !d.remap.has(remapKey{10, 1}) {
		t.Fatalf("with room: retain %v, list %v", d.retain, d.remap.sorted())
	}

	d = ctx(2) // (10,1) and (77,0) fill it; the new (10,0) does not fit
	d.planCatalog(newRoot())
	if len(d.retain) != 0 {
		t.Fatalf("without room the catalog retains nothing: %v", d.retain)
	}
	if d.remap.len() != 1 || !d.remap.has(remapKey{77, 0}) {
		t.Fatalf("without room the old root's entries go and the other tree's stays: %v", d.remap.sorted())
	}

	// A root written fresh for another reason (its separators changed) retires the old root too.
	d = ctx(3)
	fresh := newRoot()
	fresh.sameKeys = false
	d.planCatalog(fresh)
	if len(d.retain) != 0 || d.remap.len() != 1 || !d.remap.has(remapKey{77, 0}) {
		t.Fatalf("a root written fresh: retain %v, list %v", d.retain, d.remap.sorted())
	}
}

// A from-scratch image builds its catalog tree from the catalog's entries (format.md *Catalog*), so
// two databases that hold the same catalog and rows have byte-identical images however their DDL was
// ordered and whatever else was created and dropped on the way.
func TestCatalogTreeImageIgnoresDDLHistory(t *testing.T) {
	if !catTreeOn() {
		t.Skip("JED_CATALOG_TREE is off")
	}
	const tables = 30
	fill := func(s *Session, i int) {
		storageExec(t, s, fmt.Sprintf("CREATE TABLE h%02d (id i64 PRIMARY KEY, a text, b i64, c text)", i))
		storageExec(t, s, fmt.Sprintf("INSERT INTO h%02d SELECT g, 'v' || g, g %% 13, lpad(g::text, 20, 'q') FROM generate_series(1, 300) g", i))
	}
	image := func(db *Database) []byte {
		img, err := db.core.roots.Load().committed.ToImage(uint32(storagePage), 1)
		if err != nil {
			t.Fatal(err)
		}
		return img
	}

	a := memDB()
	sa := mustSession(a, SessionOptions{})
	defer sa.Close()
	for i := 0; i < tables; i++ {
		fill(sa, i)
	}
	for i := 0; i < tables; i++ {
		storageExec(t, sa, fmt.Sprintf("ANALYZE h%02d", i))
	}

	b := memDB()
	sb := mustSession(b, SessionOptions{})
	defer sb.Close()
	for i := tables - 1; i >= 0; i-- {
		storageExec(t, sb, fmt.Sprintf("CREATE TABLE scratch%02d (id i64 PRIMARY KEY, pad text)", i))
		fill(sb, i)
		if i%3 == 0 {
			storageExec(t, sb, fmt.Sprintf("ANALYZE h%02d", i))
		}
	}
	for i := 0; i < tables; i++ {
		storageExec(t, sb, fmt.Sprintf("DROP TABLE scratch%02d", i))
		storageExec(t, sb, fmt.Sprintf("ANALYZE h%02d", i))
	}

	_, nodes := catTreeInteriors(a)
	if nodes < 8 {
		t.Fatalf("the catalog should span several leaves: %d nodes", nodes)
	}
	ia, ib := image(a), image(b)
	if len(ia) != len(ib) {
		t.Fatalf("image sizes differ: %d and %d bytes", len(ia), len(ib))
	}
	for off := range ia {
		if ia[off] != ib[off] {
			t.Fatalf("images differ at byte %d (page %d)", off, off/int(storagePage))
		}
	}
}
