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
