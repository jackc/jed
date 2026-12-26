package jed

import (
	"encoding/binary"
	"path/filepath"
	"reflect"
	"testing"
)

// The SQL corpus cannot see the input positions, cancellation phase or
// reservations left on a failed offer. Compare a partial leaf against
// the record walk, including stable ties across several heap cutoffs.
func TestLeafSortFeed(t *testing.T) {
	const first, end = 7, 1078
	types := []colType{{Scalar: scalarInt32}, {Scalar: scalarInt32}, {Scalar: scalarInt32}}
	plain := func() paxRegion { return paxRegion{width: 4, bitmap: make([]byte, (end+7)/8)} }
	id, k, score := plain(), plain(), plain()
	score.isFOR, score.forBase, score.forBW = true, 1<<31-7, 1
	for i := range end {
		id.body = binary.BigEndian.AppendUint32(id.body, uint32(i)^1<<31)
		k.body = binary.BigEndian.AppendUint32(k.body, uint32(i%11)^1<<31)
		score.packed = append(score.packed, byte(i*17%15))
		if i%19 == 0 {
			score.bitmap[i/8] |= 0x80 >> (i % 8)
		}
		if i%13 == 0 {
			k.bitmap[i/8] |= 0x80 >> (i % 8)
		}
	}
	dirs := &paxLeaf{n: end, regions: []paxRegion{id, k, score}}
	n := &pnode{packed: &packedLeaf{dirs: dirs, colTypes: types}}
	store := &tableStore{colTypes: types, paging: &sharedPaging{}}
	filter := &rExpr{kind: reCompare, op: opGe, lhs: &rExpr{kind: reColumn, index: 1}, rhs: &rExpr{kind: reConstInt, cInt: 4}}
	plan := &selectPlan{relMasks: [][]bool{{true, true, true}}}
	for _, order := range [][]orderSlot{
		{{idx: 2}},
		{{idx: 2, descending: true}, {idx: 0, descending: true}},
		{{idx: 2, nullsFirst: true}, {idx: 0, descending: true}},
		{{idx: 2, descending: true, nullsFirst: true}},
	} {
		plan.order = order
		for _, predicate := range []*rExpr{nil, filter} {
			plan.filter = predicate
			for _, limit := range []int64{0, 5, 83, 2000} {
				// Positive budgets cap cost, negative ones cap query memory.
				for _, budget := range []int64{0, 1, 512, 1031, -1, -1000} {
					input := func() *sortInput {
						m := newMeterWithLimit(max(0, budget))
						m.cancel = make(chan struct{})
						m.query = queryAccount{used: new(int64), limit: max(0, -budget)}
						h := newTopKKeeper(limit, order, false, m)
						h.charge = m.stateCharge()
						return &sortInput{store: store, plan: plan, heap: h, meter: m}
					}
					a, b := input(), input()
					fold := a.bitmapFold()
					if fold == nil {
						t.Fatal("missing bitmap sort")
					}
					done, err := fold(n, first, end)
					var wantErr error
					i := first
					for i < end && wantErr == nil {
						wantErr = b.visit(n, i)
						i++
					}
					if done != i-first || a.total != b.total || errCodeOf(err) != errCodeOf(wantErr) || a.meter.Accrued != b.meter.Accrued ||
						a.filterWork != b.filterWork || a.meter.cancelSteps != b.meter.cancelSteps || *a.meter.query.used != *b.meter.query.used {
						t.Fatalf("order %v K=%d budget=%d: got %d rows cost %d/%d err %v, want %d cost %d/%d err %v", order, limit, budget, done, a.meter.Accrued, a.filterWork, err, i-first, b.meter.Accrued, b.filterWork, wantErr)
					}
					if err == nil && (a.heap.nextPos != b.heap.nextPos || !reflect.DeepEqual(a.heap.finish(), b.heap.finish())) {
						t.Fatalf("heap differs for order %v K=%d budget=%d", order, limit, budget)
					}
				}
			}
		}
	}
}

// The failing row owes its read. A decode failure precedes its WHERE
// charge, while a failed spill follows both WHERE and the sort key.
func TestLeafSortFailurePrefix(t *testing.T) {
	types := []colType{{Scalar: scalarInt32}, {Scalar: scalarText}}
	k := paxRegion{width: 4, bitmap: make([]byte, 1)}
	var txt paxRegion
	for i := range 8 {
		k.body = binary.BigEndian.AppendUint32(k.body, uint32(i)^1<<31)
		txt.body = append(txt.body, tagInlineBare, 'x')
		txt.packed = binary.BigEndian.AppendUint16(txt.packed, uint16(len(txt.body)))
	}
	dirs := &paxLeaf{n: 8, dw: 2, regions: []paxRegion{k, txt}}
	n := &pnode{packed: &packedLeaf{dirs: dirs, colTypes: types}}
	plan := &selectPlan{
		order: []orderSlot{{idx: 1}}, relMasks: [][]bool{{true, true}},
		filter: &rExpr{kind: reCompare, op: opGe, lhs: &rExpr{kind: reColumn}, rhs: &rExpr{kind: reConstInt, cInt: 4}},
	}
	for _, decode := range []bool{true, false} {
		m := newMeter()
		spill := osSpillHost{dir: filepath.Join(t.TempDir(), "missing")}
		s := sortInput{store: &tableStore{colTypes: types, paging: &sharedPaging{}}, plan: plan, meter: m, sorter: newSorter(plan.order, 1, spill, m.stateCharge())}
		txt.body[9] = 'x'
		code, want := "58030", int64(11)
		if decode {
			txt.body[9] = 0xff
			code, want = "XX001", 9
		}
		done, err := s.bitmapFold()(n, 0, 8)
		s.sorter.close()
		if done != 5 || errCodeOf(err) != code || m.Accrued != want {
			t.Fatalf("decode=%t: got %d rows cost %d err %v", decode, done, m.Accrued, err)
		}
	}
}
