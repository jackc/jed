package jed

// GIN posting-run vectors (spec/encoding/gin_posting_runs.toml, spec/design/gin.md §4.5): the run
// codec, the build's greedy packing, and run maintenance over an in-memory index store must be
// byte-exact against the shared vectors — the run bytes are the GIN entry tree's records, a
// byte-level contract no corpus entry can observe (CLAUDE.md §8/§10).

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"testing"
)

// Exercise every suffix width, mixed widths, an oversized singleton and
// the exact 64-byte cut. Check the incremental size against the bytes
// the encoder would actually have produced for each candidate prefix.
func TestGinRunScratchAndSizing(t *testing.T) {
	var keys [][]byte
	for _, k := range []uint64{0, 1, 2, 255, 256, 1 << 16, 1 << 24, 1 << 32, 1 << 40, 1 << 48, 1 << 56, 1 << 63} {
		keys = append(keys, binary.BigEndian.AppendUint64(nil, k))
	}
	keys = append(keys, []byte{0x90}, bytes.Repeat([]byte{0x91}, 129), []byte{0x92, 1})
	var scratch ginRunScratch
	for width := 0; width <= ginRunMaxBytes; width++ {
		term := make([]byte, width)
		for start := range keys {
			var size ginRunSizer
			for end := start; end < len(keys); end++ {
				want := keys[start : end+1]
				run := ginEncodeRun(term, want)
				fits := size.tryAppend(width, keys[start:end], keys[end])
				if fits != (end == start || len(run) <= ginRunMaxBytes) {
					t.Fatalf("term %d, keys %x, run length %d, fits %v", width, want, len(run), fits)
				}
				if !fits {
					break
				}
				got, err := scratch.decode(width, run)
				if err != nil || !slices.EqualFunc(got, want, bytes.Equal) {
					t.Fatalf("run %x decoded as %x, %v", run, got, err)
				}
			}
		}
	}
	// The target is present, but a later posting is out of order.
	run := ginEncodeRun(nil, [][]byte{keys[0], keys[2], keys[1], keys[3]})
	if _, err := scratch.decode(0, run); err == nil {
		t.Fatal("accepted a malformed tail")
	}
}

func ginRunHexes(t *testing.T, hs []string) [][]byte {
	t.Helper()
	out := make([][]byte, len(hs))
	for i, h := range hs {
		b, err := hex.DecodeString(h)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = b
	}
	return out
}

func TestGinPostingRunVectors(t *testing.T) {
	path := specPath(t, "encoding/gin_posting_runs.toml")
	checked := 0
	for _, r := range readTomlTables(t, path, "run") {
		term := ginRunHexes(t, []string{r.str("term")})[0]
		keys := ginRunHexes(t, r.strs("keys"))
		run := ginEncodeRun(term, keys)
		if hex.EncodeToString(run) != r.str("run") {
			t.Fatalf("run %v: %x want %s", r.strs("keys"), run, r.str("run"))
		}
		got, err := ginDecodeRun(len(term), run)
		if err != nil || !slices.EqualFunc(got, keys, func(a, b []byte) bool { return string(a) == string(b) }) {
			t.Fatalf("decode %s: %x %v", r.str("run"), got, err)
		}
		checked++
	}
	for _, r := range readTomlTables(t, path, "invalid") {
		term := ginRunHexes(t, []string{r.str("term")})[0]
		run := ginRunHexes(t, []string{r.str("run")})[0]
		if _, err := ginDecodeRun(len(term), run); err == nil {
			t.Fatalf("accepted invalid run %x for term %x", run, term)
		}
		if !r.has("needs_term") || !r.boolVal("needs_term") {
			if _, err := ginRunPostings(run); err == nil {
				t.Fatalf("counted malformed run %x", run)
			}
		}
		checked++
	}
	for _, r := range readTomlTables(t, path, "pack") {
		term := ginRunHexes(t, []string{r.str("term")})[0]
		var got []string
		for _, run := range ginPackRuns(term, ginRunHexes(t, r.strs("keys"))) {
			got = append(got, hex.EncodeToString(run))
		}
		if !slices.Equal(got, r.strs("runs")) {
			t.Fatalf("pack: %v want %v", got, r.strs("runs"))
		}
		checked++
	}
	for _, r := range readTomlTables(t, path, "history") {
		term := ginRunHexes(t, []string{r.str("term")})[0]
		store := newIndexStore(pageCap{c: 4080}, indexGin)
		for _, op := range r.strs("ops") {
			key := ginRunHexes(t, []string{op[1:]})[0]
			var err error
			if op[0] == '+' {
				_, err = ginInsert(store, term, key)
			} else {
				_, err = ginRemove(store, term, key)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		es, err := store.EntriesInKeyOrder()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range es {
			got = append(got, hex.EncodeToString(e.Key))
		}
		if !slices.Equal(got, r.strs("runs")) {
			t.Fatalf("history %s: %v want %v", r.str("name"), got, r.strs("runs"))
		}
		checked++
	}
	if checked < 10 {
		t.Fatalf("only %d vectors", checked)
	}
}

// A missing term leaves its successor available. A later rebalance can
// shift those same positions, so the application pass must verify them.
func TestGinRemovalSlotHints(t *testing.T) {
	leaf := &pnode{keys: [][]byte{{1, 2}, {3, 4}, {3, 8}, {4, 1}}}
	var store tableStore
	store.rows.root = leaf
	var p ginLeafEdits
	for _, tc := range []struct {
		key  []byte
		slot int
	}{
		{[]byte{1, 1}, 0},
		{[]byte{2, 1}, -1},
		{[]byte{3, 2}, 1},
		{[]byte{3, 7}, 2},
	} {
		key, err := p.seek(&store, tc.key[:1], tc.key)
		if err != nil {
			t.Fatal(err)
		}
		if tc.slot < 0 {
			if key != nil {
				t.Fatal("absent term returned a run")
			}
		} else if p.at-1 != tc.slot || !slices.Equal(key, leaf.keys[tc.slot]) {
			t.Fatalf("request %x found %x at slot %d", tc.key, key, p.at-1)
		}
	}
	run := deleteRun{edits: []indexEdit{
		{old: leaf.keys[0], slot: 3},
		{old: leaf.keys[2], slot: 1},
		{old: leaf.keys[3], slot: 9},
	}}
	first, ok := leaf.locateIndexEdit(&run.edits[0])
	if !ok || !leaf.planIndexEdits(first, &run, store.cap, store.writeShape()) || run.used != 3 || run.count != 3 {
		t.Fatal("stale hints changed the group")
	}
	for i, slot := range []int{0, 2, 3} {
		if run.edits[i].slot != slot {
			t.Fatalf("edit %d used slot %d", i, run.edits[i].slot)
		}
	}
}

func TestGinIndividualRunGrowth(t *testing.T) {
	// Three 11-byte records with leaf overhead total 42 bytes. Adding
	// one neighboring posting to the middle run adds one gap byte.
	for _, tc := range []struct{ capacity, height int }{{42, 2}, {43, 1}} {
		capacity, height := tc.capacity, tc.height
		store := newIndexStore(pageCap{c: capacity}, indexGin)
		store.setNetStaging(true)
		for _, tag := range []byte{1, 2, 3} {
			if ok, err := ginInsert(store, []byte{tag}, make([]byte, 8)); !ok || err != nil {
				t.Fatalf("insert %d: %v", tag, err)
			}
		}
		if ok, err := ginInsert(store, []byte{2}, binary.BigEndian.AppendUint64(nil, 1)); !ok || err != nil {
			t.Fatalf("growth: %v", err)
		}
		if store.Height() != height || store.stagedBytes() != 34 {
			t.Fatalf("capacity %d: height %d, staged bytes %d", capacity, store.Height(), store.stagedBytes())
		}
	}
}

// Interior splits promote an already shortened separator. Walking back
// to each boundary leaf catches accidental double truncation.
func TestGinPromotedSeparators(t *testing.T) {
	term := []byte{1}
	keys := make([][]byte, 4096)
	for i := range keys {
		keys[i] = binary.BigEndian.AppendUint64(nil, uint64(i))
	}
	store := newIndexStore(pageCap{c: 240}, indexGin)
	for _, run := range ginPackRuns(term, keys) {
		if ok, err := store.Insert(run, nil); !ok || err != nil {
			t.Fatalf("insert run %x: %v", run, err)
		}
	}
	if store.Height() < 3 {
		t.Fatal("expected interior split")
	}
	var check func(*pnode) []byte
	check = func(n *pnode) []byte {
		if n.isLeaf() {
			return n.keyAt(0)[:len(term)+8]
		}
		first := check(n.children[0].node)
		for i, sep := range n.keys {
			if want := check(n.children[i+1].node); !bytes.Equal(sep, want) {
				t.Fatalf("separator %x, want %x", sep, want)
			}
		}
		return first
	}
	check(store.rows.root)
}

// Every subset, including deleting the maximum, all but one, and the
// entire run, must produce the same bytes as rebuilding the survivors.
func TestGinSubtractGaps(t *testing.T) {
	term := []byte{2}
	var keys [][]byte
	for _, word := range []uint64{0, 1, 127, 128, 16385, 1 << 55, ^uint64(0)} {
		keys = append(keys, binary.BigEndian.AppendUint64(nil, word))
	}
	run := ginEncodeRun(term, keys)
	for mask := 1; mask < 1<<len(keys); mask++ {
		var remove []indexEntry
		var keep [][]byte
		for i, key := range keys {
			if mask&(1<<i) == 0 {
				keep = append(keep, key)
			} else {
				remove = append(remove, indexEntry{key: key, skeyLen: 8})
			}
		}
		var want []byte
		if len(keep) > 0 {
			want = ginEncodeRun(term, keep)
		}
		got, used, err := ginSubtractGaps(term, run, remove)
		if err != nil || used != len(remove) || !bytes.Equal(got, want) {
			t.Fatalf("mask %d: got %x used %d, want %x used %d: %v", mask, got, used, want, len(remove), err)
		}
	}
}
