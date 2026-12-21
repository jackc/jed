package jed

import (
	"math"
	"testing"
)

func TestPendingGroupPositions(t *testing.T) {
	const stride = 2 * typedBatchRows
	all := [4]uint64{^uint64(0), ^uint64(0), ^uint64(0), ^uint64(0)}
	// Every ordinal starts in the same bucket. Exercise all 256
	// positions, including the last one, without allocating group state.
	d := &denseGroups{n: math.MaxInt}
	for row := range typedBatchRows {
		d.ids[row] = math.MaxInt - (row+1)*stride
	}
	var probe pendingReductions
	if allocs := testing.AllocsPerRun(10, func() {
		probe.prepare(all, nil, d)
	}); allocs != 0 {
		t.Fatalf("temporary ordinal index allocated %v times", allocs)
	}
	if probe.n != typedBatchRows || probe.ids != d.ids {
		t.Fatal("colliding ordinals lost their first-seen positions")
	}

	// Revisit both old and provisional groups through collisions.
	// Only the first appearance of each new group charges its entry.
	d.n = 8 * stride
	var input batchColumn
	input.init(layoutVarbytes)
	probe.add(0, 0, planCount)
	op := &probe.ops[0]
	op.computed = &input
	op.committed = op.committed.grow(d.n)
	probe.entries[0], probe.entries[1] = 11, 19
	ids := [...]int{0, d.n, stride, d.n + 1, 1, 2 * stride}
	want := make(map[int]int64)
	for batch := range 2 {
		active := all
		for row := range typedBatchRows {
			id := ids[(row+batch)%len(ids)]
			d.ids[row] = id
			if row%7 == 0 {
				active[row/64] &^= 1 << (63 - row%64)
			} else {
				want[id]++
			}
		}
		probe.prepare(active, nil, d)
		charge := int64(0)
		if batch == 0 {
			charge = 30
			d.n += 2
		}
		if probe.n != len(ids) || probe.delta != charge || probe.peak != charge || probe.rowPeak != charge {
			t.Fatalf("batch %d: got %d groups, delta/peaks %d/%d/%d, want %d groups and %d", batch, probe.n, probe.delta, probe.peak, probe.rowPeak, len(ids), charge)
		}
		probe.commit(nil, d, newMeter())
		for _, id := range ids {
			if got := op.committed.at(id).num; got != want[id] {
				t.Fatalf("batch %d group %d: got count %d, want %d", batch, id, got, want[id])
			}
		}
	}
}

// A winner has to survive both reused input scratch and rejected probes.
// Publishing the finished block may borrow the winner, but must not let
// appending to a span overwrite adjacent data.
func TestPendingTextWinnerOwnership(t *testing.T) {
	var input batchColumn
	input.init(layoutVarbytes)
	r := &pendingReductions{ops: []pendingReduction{{plan: planMax, computed: &input}}}
	f := groupFold{extrema: r, dense: &denseGroups{n: 1}}
	f.bindLive([]laneGroup{{accs: []*acc{{plan: planMax, hasCur: true, cur: TextValue("first")}}}})
	op := &r.ops[0]
	if op.committed != nil || op.groupValue(0).str() != "first" {
		t.Fatal("missing native prefix")
	}

	d := f.dense
	m := newMeter()
	for i, s := range []string{"long enough to require an owned buffer", "middle-sized text value", "東京東京東a", "東京東京東b", "鳥"} {
		scratch := []byte(s)
		input.text[0] = scratch
		previous := op.groupValue(0)
		old := op.text.at(0).large
		r.prepare([4]uint64{1 << 63}, nil, d)
		if op.groupValue(0).str() != previous.str() || r.delta != int64(len(s)-len(previous.str())) {
			t.Fatalf("probe %d changed the committed bytes or miscounted the replacement", i)
		}
		r.commit(nil, d, m)
		clear(scratch)
		w := op.text.at(0)
		if got := w.span(); string(got) != s || cap(got) != len(got) || cap(w.large) > 2*len(s) {
			t.Fatalf("winner %d: got %q with capacity %d, retained %d", i, got, cap(got), cap(w.large))
		}
		if i == 1 && &old[0] != &w.large[0] {
			t.Fatal("replacement discarded a suitable buffer")
		}
	}
	if op.text.at(0).large != nil {
		t.Fatal("short winner retained the old buffer")
	}

	// A rejected replacement cannot leak into row replay or typed output.
	input.text[0] = []byte("龍")
	r.prepare([4]uint64{1 << 63}, nil, d)
	cols := make([]batchColumn, 1)
	cols[0].init(layoutVarbytes)
	if err := f.writeDense(0, &laneGroup{}, cols, 0, nil); err != nil {
		t.Fatal(err)
	}
	if got := cols[0].text[0]; string(got) != "鳥" || &got[0] != &op.text.at(0).span()[0] || op.groupValue(0).str() != "鳥" {
		t.Fatal("typed output and row replay must use the committed winner")
	}
}
