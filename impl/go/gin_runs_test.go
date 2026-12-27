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
		store := newTableStore(pageCap{c: 4080}, nil)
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
	// one posting to the middle run needs exactly three more bytes.
	for _, tc := range []struct{ capacity, height int }{{44, 2}, {45, 1}} {
		capacity, height := tc.capacity, tc.height
		store := newTableStore(pageCap{c: capacity}, nil)
		store.setNetStaging(true)
		for _, tag := range []byte{1, 2, 3} {
			if ok, err := ginInsert(store, []byte{tag}, make([]byte, 8)); !ok || err != nil {
				t.Fatalf("insert %d: %v", tag, err)
			}
		}
		if ok, err := ginInsert(store, []byte{2}, binary.BigEndian.AppendUint64(nil, 1)); !ok || err != nil {
			t.Fatalf("growth: %v", err)
		}
		if store.Height() != height || store.stagedBytes() != 36 {
			t.Fatalf("capacity %d: height %d, staged bytes %d", capacity, store.Height(), store.stagedBytes())
		}
	}
}
