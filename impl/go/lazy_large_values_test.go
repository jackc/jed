package jed

// Physical lazy (read-on-touch) materialization of large values
// (spec/design/large-values.md §14, phase 2). A lazily-loaded record holds unfetched
// references for its external/compressed values; the scan layer resolves exactly the
// query's touched columns through the pager, the open-time reachability walk follows
// chains by headers only, and a dirty leaf's re-encode resolves what it must at commit.
// These tests pin all three physically: corrupting every overflow-chain *payload* on disk
// is invisible to open and to untouching queries, and surfaces as XX001 only when the
// spilled column is touched. Mirrors impl/rust/tests/lazy_large_values.rs and
// impl/ts/tests/lazy_large_values.test.ts. Uses fillerText from fileformat_golden_test.go.

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const lazyPageSize = 256

// SQL results belong in foreign_key_*child.test. This physical check proves a reverse FK
// scan never fetches an unrelated overflow payload, even when that payload is corrupt.
func TestLazyForeignKeyLeavesUnrelatedPayloadsDeferred(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "lazy_fk.jed")
	db, err := create(path, databaseOptions{PageSize: lazyPageSize, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "CREATE TABLE p (id text PRIMARY KEY)")
	mustExec(t, db, "INSERT INTO p VALUES ('keep'),('delete'),('update')")
	lazySeed(t, db)
	mustExec(t, db, "ALTER TABLE t ADD COLUMN pid text DEFAULT 'keep' REFERENCES p(id)")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	corruptOverflowPayloads(t, path)
	db, err = openWithOptions(path, OpenOptions{SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExec(t, db, "DELETE FROM p WHERE id='delete'")
	mustExec(t, db, "UPDATE p SET id='updated' WHERE id='update'")
	if got := fkErr(t, db, "DELETE FROM p WHERE id='keep'"); got != "23503" {
		t.Fatalf("referenced parent: got %s, want 23503", got)
	}
	if got := fkErr(t, db, "SELECT body FROM t WHERE id=1"); got != "XX001" {
		t.Fatalf("touching corrupt payload: got %s, want XX001", got)
	}
}

// lazySeed creates one row per stored form at ps=256 (RECORD_MAX 114, cap 240): id 1
// external-plain (incompressible 600-char filler → a 3-page chain), id 2 external-compressed
// (half filler / half run → the ~212-byte block spills to a 1-page chain), id 3
// inline-compressed (a 600-char run), id 4 plain inline.
func lazySeed(t *testing.T, db dbHandle) {
	t.Helper()
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, body text)")
	plain := fillerText(600)
	extc := fillerText(200) + strings.Repeat("y", 200)
	inlc := strings.Repeat("x", 600)
	mustExec(t, db, fmt.Sprintf("INSERT INTO t VALUES (1, '%s'), (2, '%s'), (3, '%s'), (4, 'tiny')", plain, extc, inlc))
}

// corruptOverflowPayloads overwrites every overflow page's payload (offset 16+, v7) with 0xFF,
// keeping the 16-byte header (page_type / item_count / next_page) intact — so the header-only chain
// walk still works — then recomputes the v7 per-page CRC so the page stays checksum-valid. This
// isolates the decode-time failure (non-UTF-8 / malformed LZ4 block) from the per-page checksum: a
// checksum-inconsistent corruption is instead caught at open (crash_recovery_test.go's checksum case).
func corruptOverflowPayloads(t *testing.T, path string) {
	t.Helper()
	checkpointTestFile(t, path)
	bytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	corrupted := 0
	for i := 2; (i+1)*lazyPageSize <= len(bytes); i++ {
		if bytes[i*lazyPageSize] == pageOverflow {
			for j := i*lazyPageSize + pageHeader; j < (i+1)*lazyPageSize; j++ {
				bytes[j] = 0xFF
			}
			page := bytes[i*lazyPageSize : (i+1)*lazyPageSize]
			binary.BigEndian.PutUint32(page[12:16], pageCRC(page))
			corrupted++
		}
	}
	if corrupted < 4 {
		t.Fatalf("expected several overflow pages to corrupt, got %d", corrupted)
	}
	if err := os.WriteFile(path, bytes, 0o644); err != nil {
		t.Fatal(err)
	}
}

// The core phase-2 pin: with every chain payload corrupted, open succeeds (the reachability
// walk reads headers only), untouching queries succeed (no chain read, no decompression), and
// touching the spilled column fails XX001 — read-on-touch, physically.
func TestLazyChainsAreReadOnlyWhenTouched(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "lazy_touch.jed")
	db, err := create(path, databaseOptions{PageSize: lazyPageSize, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	lazySeed(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	corruptOverflowPayloads(t, path)

	// Open walks live chains by headers only — corrupt payloads are invisible.
	db, err = openWithOptions(path, OpenOptions{SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Untouching queries never read a chain or decompress a block.
	if rows := queryRows(t, db, "SELECT id FROM t"); len(rows) != 4 {
		t.Fatalf("SELECT id: got %d rows, want 4", len(rows))
	}
	if rows := queryRows(t, db, "SELECT count(*) FROM t"); rows[0][0].String() != "4" {
		t.Fatalf("count(*): got %s", rows[0][0].String())
	}

	// Presence and byte lengths are recorded in the leaf. A direct read
	// may use them with both ceilings on, including over a PK point.
	db.SetMaxCost(1_000_000)
	db.SetLifetimeMaxCost(10_000_000)
	for _, c := range []struct {
		sql  string
		want []string
	}{
		{"SELECT sum(octet_length(body)),sum(bit_length(body)),count(body) FROM t", []string{"1604|12832|4"}},
		{"SELECT id, octet_length(body), bit_length(body), body IS NOT NULL FROM t ORDER BY id", []string{"1|600|4800|true", "2|400|3200|true", "3|600|4800|true", "4|4|32|true"}},
		{"SELECT count(*) FROM t WHERE octet_length(body) >= 600", []string{"2"}},
		{"SELECT count(*),count(body) FROM t WHERE 100 < octet_length(body) AND bit_length(body) < 4800", []string{"1|1"}},
		{"SELECT sum(length(body)) FROM t WHERE octet_length(body)<100", []string{"4"}},
		{"SELECT octet_length(body) FROM t WHERE id=1", []string{"600"}},
		{"SELECT octet_length(body),sum(bit_length(body)) FROM t GROUP BY octet_length(body)", []string{"400|3200", "4|32", "600|9600"}},
	} {
		if got := renderSorted(queryRows(t, db, c.sql)); !slices.Equal(got, c.want) {
			t.Fatalf("%s: got %v, want %v", c.sql, got, c.want)
		}
	}
	if got := fkErr(t, db, "SELECT sum(octet_length(body)),sum(length(body)) FROM t"); got != "XX001" {
		t.Fatalf("reading the body after its metadata: got %s, want XX001", got)
	}

	// Touching the spilled column reads the chain: the corruption surfaces as XX001 —
	// non-UTF-8 for the external-plain text, a malformed LZ4 block for external-compressed.
	for _, id := range []int{1, 2} {
		if got := fkErr(t, db, fmt.Sprintf("SELECT sum(length(body)) FROM t WHERE id = %d", id)); got != "XX001" {
			t.Fatalf("id %d character count: got %s, want XX001", id, got)
		}
		_, err := queryOutcome(db, fmt.Sprintf("SELECT body FROM t WHERE id = %d", id), nil)
		if err == nil {
			t.Fatalf("id %d: a corrupted chain must fail when touched", id)
		}
		if ee, ok := err.(*EngineError); !ok || ee.Code() != "XX001" {
			t.Fatalf("id %d: want XX001, got %v", id, err)
		}
	}

	// The inline-compressed and plain rows live in the (uncorrupted) leaf: still exact.
	if rows := queryRows(t, db, "SELECT body FROM t WHERE id = 3"); rows[0][0].String() != strings.Repeat("x", 600) {
		t.Fatal("inline-compressed value should decode from the leaf")
	}
	if rows := queryRows(t, db, "SELECT body FROM t WHERE id = 4"); rows[0][0].String() != "tiny" {
		t.Fatal("plain inline value should decode from the leaf")
	}
}

func TestCharacterLengthReaders(t *testing.T) {
	t.Parallel()
	types := []colType{{Scalar: scalarText}}
	col := &rExpr{kind: reColumn}
	call := &rExpr{kind: reScalarFunc, sfunc: sfLength, sargs: []*rExpr{col}}
	specs := []aggSpec{{plan: planSumInt, operand: call}, {plan: planMax, operand: call}}
	readers := characterLengthReaders(specs, types, []bool{true})
	if len(readers) != 2 || readers[0] == nil || readers[0] != readers[1] {
		t.Fatal("two character counts should use one reader")
	}
	// An ordinary body consumer must still share one resolved string.
	specs[1].operand = col
	if r := characterLengthReaders(specs, types, []bool{true}); r != nil && r[0] != nil {
		t.Fatal("specialized count would read the body twice")
	}

	compressed := func(text string) Value {
		return deferredValue(nil, unfetchedValue{Form: tagInlineComp, types: types, RawLen: uint32(len(text)), Comp: lz4Compress(text)})
	}
	n := &pnode{vals: []storedRow{
		{compressed(strings.Repeat("a", 900))},
		{compressed(strings.Repeat("é😀", 120))},
		{compressed("valid prefix\xff")},
	}}
	scratch := newScratchRow(1)
	m := newMeter()
	for i, want := range []int64{900, 240} {
		scratch.nextRecord()
		for _, r := range readers {
			got, err := r.read(n, i, scratch, m)
			if err != nil || got != IntValue(want) || scratch.stamp[0] == scratch.generation {
				t.Fatalf("row %d: expected length %d without a resolved body, got %v (%v)", i, want, got, err)
			}
		}
	}
	if want := 4*costs.OperatorEval + 2*costs.ValueBlock*(900/32+720/32+(720-240)/8); m.Accrued != want {
		t.Fatalf("two calls per record cost %d, want %d", m.Accrued, want)
	}
	scratch.nextRecord()
	_, err := readers[0].read(n, 2, scratch, newMeterWithLimit(costs.OperatorEval))
	if e, ok := err.(*EngineError); !ok || e.State != CostLimitExceeded {
		t.Fatalf("expected the column guard before reading invalid text, got %v", err)
	}
	if _, err := readers[0].read(n, 2, scratch, m); err == nil || !strings.Contains(err.Error(), "XX001") {
		t.Fatalf("expected corrupt compressed UTF-8, got %v", err)
	}
}

// All three lazy forms materialize exactly through the paged path (resolution correctness).
func TestLazyValuesRoundTripExactly(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "lazy_roundtrip.jed")
	db, err := create(path, databaseOptions{PageSize: lazyPageSize, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	lazySeed(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = openWithOptions(path, OpenOptions{SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows := queryRows(t, db, "SELECT body FROM t")
	want := []string{
		fillerText(600),
		fillerText(200) + strings.Repeat("y", 200),
		strings.Repeat("x", 600),
		"tiny",
	}
	for i, w := range want {
		if rows[i][0].String() != w {
			t.Fatalf("row %d: lazy value did not round-trip", i+1)
		}
	}
}

// An UPDATE that never touches the spilled column re-stores it without losing it: the rewritten
// row and the dirty leaf's other rows keep the value's stored form and chain, and a reopen reads
// everything back exactly (large-values.md §15; chain_sharing_test.go pins the sharing).
func TestLazyUpdateOfOtherColumnsPreservesSpilledValues(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "lazy_update.jed")
	big := fillerText(600)
	db, err := create(path, databaseOptions{PageSize: lazyPageSize, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, body text, n i32)")
	mustExec(t, db, fmt.Sprintf("INSERT INTO t VALUES (1, '%s', 10), (2, 'small', 20)", big))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = openWithOptions(path, OpenOptions{SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	// Dirties the leaf carrying row 1's unfetched body without touching it: row 1 keeps its stored
	// form and chain at commit.
	mustExec(t, db, "UPDATE t SET n = 99 WHERE id = 2")
	// Rewrites row 1 itself: the unassigned body is carried over with its chain.
	mustExec(t, db, "UPDATE t SET n = 11 WHERE id = 1")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = openWithOptions(path, OpenOptions{SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows := queryRows(t, db, "SELECT body, n FROM t")
	if rows[0][0].String() != big || rows[0][1].String() != "11" {
		t.Fatal("row 1's spilled body or updated n did not survive the rewrite")
	}
	if rows[1][0].String() != "small" || rows[1][1].String() != "99" {
		t.Fatal("row 2 did not survive the rewrite")
	}
}

// Logical cost is mode-independent (cost.md §3): a demand-paged file and a fully-resident
// in-memory database charge identical costs for the same queries — the unfetched-reference
// units equal the resident disposition plan's by construction.
func TestLazyPagedAndResidentCostsMatch(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "lazy_cost.jed")
	mem := mustSession(newInMemoryWithPageSize(lazyPageSize, NewEnvironment()), SessionOptions{})
	lazySeed(t, mem)
	db, err := create(path, databaseOptions{PageSize: lazyPageSize, noSync: true})
	if err != nil {
		t.Fatal(err)
	}
	lazySeed(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	paged, err := openWithOptions(path, OpenOptions{SkipFsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer paged.Close()
	for _, sql := range []string{
		"SELECT * FROM t",
		"SELECT id FROM t",
		"SELECT count(*) FROM t",
		"SELECT min(body) FROM t",
		"SELECT body FROM t WHERE id = 1",
		"SELECT body FROM t WHERE id = 4",
		"SELECT id FROM t WHERE body = 'tiny'",
	} {
		if m, p := mustCost(t, mem, sql), mustCost(t, paged, sql); m != p {
			t.Fatalf("%q: in-memory cost %d != paged cost %d", sql, m, p)
		}
	}
}
