package jed

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOwnedLeafBacking(t *testing.T) {
	// Fixed one-byte keys and the single directory offset of a key-only leaf.
	for _, n := range []int{10, 228} {
		payload := []byte{leafFlagFixedKey, 0, 1}
		for i := 0; i < n; i++ {
			payload = append(payload, byte(i))
		}
		payload = append(payload, 0, byte(n+5))
		block := makePage(256, pageLeaf, uint32(n), 0, payload)
		node, err := decodeLeafNode(block, plainRef(2), nil, nil, ownedLeafBlock)
		if err != nil {
			t.Fatal(err)
		}
		p := node.packed
		if (&p.dirs.payload[0] == &block[pageHeader]) != (n == 228) {
			t.Fatalf("unexpected backing for %d keys", n)
		}
		want := len(payload)
		if n == 228 {
			want = len(block)
		}
		if p.held != p.structBytes()+heapAllocSize(want) {
			t.Fatalf("wrong buffer charge for %d keys", n)
		}
		// A read-ahead leaf must own only its payload, dense or sparse.
		window, err := decodeLeafNode(block, plainRef(2), nil, nil, windowLeafBlock)
		if err != nil {
			t.Fatal(err)
		}
		clear(block)
		q := window.packed
		if !bytes.Equal(q.dirs.payload, payload) || q.held != q.structBytes()+heapAllocSize(len(payload)) || q.key(n - 1)[0] != byte(n-1) {
			t.Fatalf("borrowed window retained for %d keys", n)
		}
	}
}

func TestIntegerFoldUsesPrivateScratchAfterAdmission(t *testing.T) {
	const ps = 256
	f, err := os.CreateTemp(t.TempDir(), "leaf")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := range 4 {
		block := makePage(ps, pageLeaf, 1, 0, []byte{leafFlagFixedKey, 0, 1, byte(i), 0, 6})
		if _, err := f.Write(block); err != nil {
			t.Fatal(err)
		}
	}
	s := newSharedPaging(&pager{store: &fileBlockStore{f: f}, pageSize: ps}, ps)
	w := &scanWindow{borrow: true, pages: []pageRef{plainRef(2), plainRef(3)}}
	read := func(page uint32) *pnode {
		t.Helper()
		n, err := s.faultLeafAfter(plainRef(page), nil, ps, w)
		if err != nil || n.packed.key(0)[0] != byte(page) {
			t.Fatalf("private read of %d: %v", page, err)
		}
		return n
	}
	n := read(2)
	if s.pool.contains(2) || len(w.buf) == 0 || &n.packed.dirs.payload[0] != &w.buf[pageHeader] {
		t.Fatal("private fold did not borrow its read window")
	}
	resident, err := s.faultLeaf(plainRef(2), nil)
	if err != nil || resident == n || read(2) != resident {
		t.Fatalf("ordinary read must publish an independent node: %v", err)
	}
	if read(3) != n || s.pool.contains(3) {
		t.Fatal("private fold must reuse its descriptors outside the pool")
	}
	clear(w.buf)
	if resident.packed.key(0)[0] != 2 {
		t.Fatal("resident depends on private window")
	}
	table := tableStore{paging: s, colTypes: []colType{{Scalar: scalarInt32}, {Scalar: scalarText}}}
	if table.integerFoldSrc([]bool{true, true}).(*scanLeafSource).window.borrow ||
		!table.integerFoldSrc([]bool{true, false}).(*scanLeafSource).window.borrow {
		t.Fatal("borrowing must be restricted to immediate integer inputs")
	}
}

func TestScanWindowValidatesEveryKey(t *testing.T) {
	// An elided i16 spans the shared prefix and the suffix. The cursor
	// reuses the same schema facts after its read window is overwritten.
	cols := []colType{{Scalar: scalarInt16, keyAt: 1}}
	var layout scanLeafLayout
	payload := []byte{leafFlagPrefix, 0, 1, 0x80, 0, 1, 7, 0, 11, 0, 11}
	leaf, err := parsePaxLeafBlock(payload, 1, cols, windowLeafBlock, &layout)
	if err != nil {
		t.Fatal(err)
	}
	clear(payload)
	if !bytes.Equal(leaf.key(0), []byte{0x80, 7}) {
		t.Fatal("window reuse changed the retained key")
	}
	short := []byte{leafFlagPrefix, 0, 1, 0x80, 0, 0, 0, 10, 0, 10}
	if _, err := parsePaxLeafBlock(short, 1, cols, windowLeafBlock, &layout); err == nil {
		t.Fatal("cached schema facts hid a truncated key")
	}
}

// TestDemandPagingScansCorrectlyWithBoundedResidency exercises P6.4b end to end (spec/design/pager.md
// §1/§4): a file-backed database with many leaf pages, reopened with a tiny buffer-pool budget, still
// scans and mutates correctly while keeping only a bounded number of leaves resident — the residency
// win.
func TestDemandPagingScansCorrectlyWithBoundedResidency(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "paging.jed")
	const n = 6000
	const cap = 3

	// Build a multi-level tree at a small page size, so a few hundred rows span many pages.
	db, err := create(path, databaseOptions{PageSize: 256, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execute(db, "CREATE TABLE t (k i32 PRIMARY KEY, v i32)"); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(db, "BEGIN"); err != nil { // one commit, not 600
		t.Fatal(err)
	}
	for k := 0; k < n; k++ {
		if _, err := execute(db, fmt.Sprintf("INSERT INTO t VALUES (%d, %d)", k, k*2)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := execute(db, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen demand-paged with a 3-leaf budget.
	db, err = openWithOptions(path, OpenOptions{CacheBytes: cap * 256, SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	// A PK table's skeleton load faults no leaves (it reads them only to count rows, uncached), so the
	// pool starts empty — and the file holds many pages.
	if db.ResidentLeaves() != 0 {
		t.Fatalf("skeleton load should cache no leaf; resident = %d", db.ResidentLeaves())
	}
	if int(db.pageCount) <= cap*5 {
		t.Fatalf("file should have many more pages (%d) than the pool budget", db.pageCount)
	}

	// A full scan faults every leaf through the bounded pool: results are exact, residency bounded.
	rows := db.rowsInKeyOrder("t")
	if len(rows) != n {
		t.Fatalf("row count %d != %d", len(rows), n)
	}
	for i, row := range rows {
		if row[0].num != int64(i) || row[1].num != int64(i)*2 {
			t.Fatalf("row %d = (%d, %d)", i, row[0].num, row[1].num)
		}
	}
	assertPoolBounded(t, db, cap*256)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Mutate through the pool (each statement faults the leaf it touches), reopen, verify.
	db, err = openWithOptions(path, OpenOptions{CacheBytes: cap * 256, SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"DELETE FROM t WHERE k = 100",
		"UPDATE t SET v = 999 WHERE k = 200",
		"INSERT INTO t VALUES (6000, 12000)",
	} {
		if _, err := execute(db, sql); err != nil {
			t.Fatal(err)
		}
	}
	assertPoolBounded(t, db, cap*256)
	if err := db.Close(); err != nil { // autocommit already persisted each statement
		t.Fatal(err)
	}

	db, err = openWithOptions(path, OpenOptions{CacheBytes: cap * 256, SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	rows = db.rowsInKeyOrder("t")
	if len(rows) != n {
		t.Fatalf("after one delete + one insert, count %d != %d", len(rows), n)
	}
	for _, row := range rows {
		switch row[0].num {
		case 100:
			t.Fatal("k=100 should have been deleted")
		case 200:
			if row[1].num != 999 {
				t.Fatalf("k=200 v = %d, want 999", row[1].num)
			}
		case 6000:
			if row[1].num != 12000 {
				t.Fatalf("k=6000 v = %d, want 12000", row[1].num)
			}
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestMemoryBudgetBoundsResidencyUnderLookups exercises P6.4c (memory-budget API + large-file
// hardening, spec/design/pager.md §6): a database whose leaf pages far exceed a tiny CacheBytes budget
// opens via the public API, and a repeated point-query workload keeps ResidentLeaves() within the
// budget throughout (each scan faults leaves through the pool, which evicts under CLOCK).
func TestMemoryBudgetBoundsResidencyUnderLookups(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "budget.jed")
	const n = 20000
	const cap = 4

	db, err := create(path, databaseOptions{PageSize: 256, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execute(db, "CREATE TABLE t (k i32 PRIMARY KEY, v i32)"); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(db, "BEGIN"); err != nil {
		t.Fatal(err)
	}
	for k := 0; k < n; k++ {
		if _, err := execute(db, fmt.Sprintf("INSERT INTO t VALUES (%d, %d)", k, k+1)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := execute(db, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = openWithOptions(path, OpenOptions{CacheBytes: cap * 256, SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	// The data dwarfs the budget: far more pages than cap, yet nothing resident until a read.
	if int(db.pageCount) <= cap*20 {
		t.Fatalf("file (%d pages) should dwarf the %d-page budget", db.pageCount, cap)
	}
	if db.ResidentLeaves() != 0 {
		t.Fatalf("skeleton load should cache no leaf; resident = %d", db.ResidentLeaves())
	}

	// A spread of point queries (each a full scan, no index) repeatedly faults leaves through the
	// bounded pool; residency never exceeds the budget, and every answer is correct.
	for k := 0; k < n; k += 97 {
		out, err := execute(db, fmt.Sprintf("SELECT v FROM t WHERE k = %d", k))
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Rows) != 1 || out.Rows[0][0].num != int64(k+1) {
			t.Fatalf("query at k=%d: %v", k, out.Rows)
		}
		assertPoolBounded(t, db, cap*256)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestTinyBudgetKeepsOneLeafResident exercises P6.4c (spec/design/pager.md §3, api.md §2.1): a byte
// budget smaller than a single page still keeps one leaf resident — the max(1, CacheBytes/pageSize)
// floor — and still scans correctly. This is the pageSize > CacheBytes case.
func TestTinyBudgetKeepsOneLeafResident(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "tiny.jed")
	const n = 400

	db, err := create(path, databaseOptions{PageSize: 256, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := execute(db, "CREATE TABLE t (k i32 PRIMARY KEY, v i32)"); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(db, "BEGIN"); err != nil {
		t.Fatal(err)
	}
	for k := 0; k < n; k++ {
		if _, err := execute(db, fmt.Sprintf("INSERT INTO t VALUES (%d, %d)", k, k+1)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := execute(db, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// A 1-byte budget is far below the 256-byte page size: it must clamp to one resident leaf, not zero.
	db, err = openWithOptions(path, OpenOptions{CacheBytes: 1, SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	rows := db.rowsInKeyOrder("t")
	if len(rows) != n {
		t.Fatalf("row count %d != %d", len(rows), n)
	}
	for i, row := range rows {
		if row[0].num != int64(i) || row[1].num != int64(i)+1 {
			t.Fatalf("row %d = (%d, %d)", i, row[0].num, row[1].num)
		}
	}
	if got := db.ResidentLeaves(); got != 1 {
		t.Fatalf("a sub-page budget should keep exactly one leaf resident; got %d", got)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestCreateRejectsOversizedPageSize exercises P6.4c page-size hardening (format.md *Page model*):
// Create rejects a page size above maxPageSize (64 KiB) — without the cap a huge page size forces a
// multi-gigabyte allocation.
func TestCreateRejectsOversizedPageSize(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "huge.jed")
	_, err := create(path, databaseOptions{PageSize: 1 << 20, noSync: true})
	ee, ok := err.(*EngineError)
	if !ok || ee.Code() != "0A000" {
		t.Fatalf("want 0A000 feature_not_supported, got %v", err)
	}
	if got := ee.Message; !strings.Contains(got, "too large") {
		t.Fatalf("message should name the cause, got %q", got)
	}
}

// TestReadRejectsOversizedPageSize exercises P6.4c page-size hardening (format.md *Page model*): the
// read path rejects a file whose meta records an out-of-range page_size as corrupt — the range check
// runs before any allocation against that size, so a hostile file cannot force a giant allocation
// (CLAUDE.md §13).
func TestReadRejectsOversizedPageSize(t *testing.T) {
	t.Parallel()
	// A crafted meta header recording page_size = 70000 (> maxPageSize) in big-endian at offset 8.
	image := make([]byte, 200)
	copy(image[0:4], "JEDB")
	binary.BigEndian.PutUint32(image[8:12], 70000)
	_, err := loadEngine(image, NewEnvironment())
	ee, ok := err.(*EngineError)
	if !ok || ee.Code() != "XX001" {
		t.Fatalf("want XX001 data_corrupted, got %v", err)
	}
}

// TestRejectsNonPowerOfTwoPageSize exercises page-size hardening (format.md *Page model*): a page
// size in range but not a power of two is rejected — 0A000 on Create, XX001 on the read path.
// Power-of-two keeps page boundaries sector-aligned (CLAUDE.md §9) and collapses the legal set.
func TestRejectsNonPowerOfTwoPageSize(t *testing.T) {
	t.Parallel()
	// Create: 1000 is within [256, 65536] but not a power of two.
	path := filepath.Join(t.TempDir(), "pow2.jed")
	_, err := create(path, databaseOptions{PageSize: 1000, noSync: true})
	ee, ok := err.(*EngineError)
	if !ok || ee.Code() != "0A000" {
		t.Fatalf("want 0A000 feature_not_supported, got %v", err)
	}
	if got := ee.Message; !strings.Contains(got, "power of two") {
		t.Fatalf("message should name the cause, got %q", got)
	}

	// Read: a crafted meta recording page_size = 1000 reads as corrupt.
	image := make([]byte, 4096)
	copy(image[0:4], "JEDB")
	binary.BigEndian.PutUint32(image[8:12], 1000)
	_, err = loadEngine(image, NewEnvironment())
	ee, ok = err.(*EngineError)
	if !ok || ee.Code() != "XX001" {
		t.Fatalf("want XX001 data_corrupted, got %v", err)
	}
}

// TestInMemoryCreateRejectsInvalidPageSize: an invalid page size is 0A000 for CreateMemory
// too, not a panic (api.md §2.1) — the in-memory image is built at the page size, so CreateMemory
// checks it before building anything.
func TestInMemoryCreateRejectsInvalidPageSize(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pageSize uint32
		cause    string
	}{{1000, "power of two"}, {128, "too small"}, {131072, "too large"}} {
		db, err := CreateMemory(MemoryOptions{PageSize: tc.pageSize})
		if db != nil {
			db.Close()
			t.Fatalf("page size %d was accepted", tc.pageSize)
		}
		ee, ok := err.(*EngineError)
		if !ok || ee.Code() != "0A000" || !strings.Contains(ee.Message, tc.cause) {
			t.Fatalf("page size %d: want 0A000 naming %q, got %v", tc.pageSize, tc.cause, err)
		}
	}
}

// TestRejectsPageSizeBelowFloor exercises the new 256 floor (format.md *Page model*): 128 — a power
// of two but below minPageSize — is rejected on Create.
func TestRejectsPageSizeBelowFloor(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "tiny.jed")
	_, err := create(path, databaseOptions{PageSize: 128, noSync: true})
	ee, ok := err.(*EngineError)
	if !ok || ee.Code() != "0A000" {
		t.Fatalf("want 0A000 feature_not_supported, got %v", err)
	}
	if got := ee.Message; !strings.Contains(got, "too small") {
		t.Fatalf("message should name the cause, got %q", got)
	}
}

// countLeafForms walks a committed table's B+tree and tallies leaf residency forms: Decoded
// (vals resident), Packed (block-backed), and OnDisk (demoted references).
func countLeafForms(st *tableStore) (decoded, packed, ondisk int) {
	var walk func(n *pnode)
	walk = func(n *pnode) {
		if n.isLeaf() {
			if n.packed != nil {
				packed++
			} else {
				decoded++
			}
			return
		}
		for _, c := range n.children {
			if c.node == nil {
				ondisk++
			} else {
				walk(c.node)
			}
		}
	}
	if root := st.treeRoot(); root != nil {
		walk(root)
	}
	return
}

// TestInSessionTableJoinsResidencyFlip pins the storePaging-at-creation contract: a table CREATEd
// in this session (never loaded from a file) binds the domain pager at creation, so the post-commit
// residency flip demotes its committed leaves — an in-memory database (which never reopens) must not
// keep every table fully-resident decoded for the handle's lifetime, and a file-backed database must
// take the same shape in its creating session as after a reopen.
func TestInSessionTableJoinsResidencyFlip(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, db *Database) {
		if _, err := db.ExecuteScript(context.Background(), "CREATE TABLE t (k i32 PRIMARY KEY, v i32)"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecuteScript(context.Background(), "CREATE INDEX t_v ON t (v)"); err != nil {
			t.Fatal(err)
		}
		// 200 rows at page size 256 → a multi-leaf tree; autocommit runs the flip on every commit.
		for k := 0; k < 200; k++ {
			if _, err := db.ExecuteScript(context.Background(), fmt.Sprintf("INSERT INTO t VALUES (%d, %d)", k, k*2)); err != nil {
				t.Fatal(err)
			}
		}
		snap := db.core.roots.Load().committed
		st := snap.stores["t"]
		if st.paging == nil {
			t.Fatal("an in-session-created table store should bind the domain pager at creation")
		}
		if ix := snap.indexStores["t_v"]; ix == nil || ix.paging == nil {
			t.Fatal("an in-session-created index store should bind the domain pager at creation")
		}
		decoded, packed, ondisk := countLeafForms(st)
		// The root leaf stays resident by the pMap convention; every other committed leaf must have
		// demoted. A multi-leaf tree therefore has OnDisk children and no Decoded leaf at all (the
		// root is interior); nothing should be resident-Packed right after a commit (packed forms
		// arise on fault, and the flip demoted the just-written Decoded forms).
		if ondisk == 0 {
			t.Fatalf("expected a multi-leaf demoted tree, got decoded=%d packed=%d ondisk=%d", decoded, packed, ondisk)
		}
		if decoded != 0 {
			t.Fatalf("committed leaves should demote after the flip, got decoded=%d packed=%d ondisk=%d", decoded, packed, ondisk)
		}
		// Reads fault the demoted leaves back through the pool and still see every row.
		rows, err := db.Query(context.Background(), "SELECT count(*), sum(v) FROM t")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var n, sum int64
		if !rows.Next() {
			t.Fatal("no row")
		}
		if err := rows.Scan(&n, &sum); err != nil {
			t.Fatal(err)
		}
		if n != 200 || sum != 39800 {
			t.Fatalf("count=%d sum=%d", n, sum)
		}
	}
	t.Run("in-memory", func(t *testing.T) {
		db, err := CreateMemory(MemoryOptions{PageSize: 256})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		run(t, db)
	})
	t.Run("file-create-session", func(t *testing.T) {
		db, err := Create(filepath.Join(t.TempDir(), "flip.jed"), CreateOptions{PageSize: 256, Open: OpenOptions{SkipFsync: true}})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		run(t, db)
	})
}

// assertPoolBounded fails unless the leaves resident in db's pool are charged at most budget bytes
// together, or are a single leaf (pager.md §3: one leaf stays resident whatever the budget), and the
// pool's running charge equals the sum of what each resident leaf holds.
func assertPoolBounded(t *testing.T, db *engine, budget int) {
	t.Helper()
	pool := db.paging.pool
	pool.mu.Lock()
	used, leaves, sum := pool.used, len(pool.slots), 0
	for _, s := range pool.slots {
		sum += s.node.residentBytes()
	}
	pool.mu.Unlock()
	if used != sum {
		t.Fatalf("the pool's charge %d is not the sum %d of its leaves' held bytes", used, sum)
	}
	if used > budget && leaves > 1 {
		t.Fatalf("%d resident leaves are charged %d bytes, over the %d-byte budget", leaves, used, budget)
	}
	if leaves == 0 {
		t.Fatalf("no leaf resident after reading the table")
	}
}

// A short last run must not surface the next leaf's failure early.
// The first leaf must remain usable after its read window is reused.
func TestScanWindow(t *testing.T) {
	const ps = 16384
	f, err := os.CreateTemp(t.TempDir(), "scan")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := 0; i < 11; i++ {
		if _, err := f.Write(bytes.Repeat([]byte{byte(i)}, ps)); err != nil {
			t.Fatal(err)
		}
	}
	s := newSharedPaging(&pager{store: &fileBlockStore{f: f}, pageSize: ps}, ps)
	w := &scanWindow{}
	for _, i := range []uint32{2, 3, 4, 5, 6, 8, 9, 10, 11} {
		w.pages = append(w.pages, plainRef(i))
	}
	read := func(i uint32) []byte {
		t.Helper()
		b, _, err := s.readLeaf(plainRef(i), w)
		if err != nil || len(b) != ps || b[0] != byte(i) {
			t.Fatalf("read page %d: %v", i, err)
		}
		return b
	}
	read(2)
	if len(w.buf) != scanWindowBytes {
		t.Fatal("unexpected run size")
	}
	read(3)
	read(6)
	if w.first != 2 {
		t.Fatal("read ahead across a gap")
	}
	read(8) // short read including page 11, retry 8 alone
	if len(w.buf) != 0 {
		t.Fatal("partial read escaped the window")
	}
	if _, _, err := s.readLeaf(plainRef(11), w); err == nil {
		t.Fatal("missing page must fail on demand")
	}
}
