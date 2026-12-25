package jed

import (
	"math"
	"testing"
)

// An unaligned window starts with a negative zero and two different
// NaN encodings. NULL payloads are deliberately different on every row.
func TestLeafFixedGroupRepresentatives(t *testing.T) {
	types := []colType{{Scalar: scalarFloat64}, {Scalar: scalarFloat32}}
	x := floatRegion(8, []float64{7, math.Copysign(0, -1), 0, math.NaN(), math.Float64frombits(0xfff8000000000001), 1, 2, 0, 0})
	y := floatRegion(4, []float64{0, 0, 0, 3, 3, 0, 0, 9, 8})
	x.bitmap[0] = 0x06
	y.bitmap[0], y.bitmap[1] = 1, 0x80
	l := &paxLeaf{regions: []paxRegion{x, y}, n: 9}
	p := groupFold{types: types, tuple: newTupleGroups([]int{0, 1}, types), leafFilter: leafFilter{predicate: -1}}
	if p.tuple.fixed == nil || !p.eligible(l) || !p.prepare(l, 1, 9, nil, nil, -1, newMeter()) {
		t.Fatal("fixed grouping declined")
	}
	if got := [8]int(p.dense.ids[:8]); got != [8]int{0, 0, 1, 1, 2, 2, 3, 3} || p.added != 4 {
		t.Fatalf("ordinals %v", got)
	}
	first := p.pendingGroup(0).tuple
	if !math.Signbit(first[0].asF64()) || cap(first) != len(first) {
		t.Fatal("lost original sign or shared append capacity with a later key")
	}
}

// Probe high coefficient words independently of the integer component.
// A missing decimal contributes no payload, even with stale coefficient bits.
func TestLeafFixedGroupDecimal(t *testing.T) {
	block, ok := newTypedBlock([]colType{{Scalar: scalarInt32}, {Scalar: scalarDecimal, DecSlot: 16, DecScale: 2}})
	if !ok {
		t.Fatal("decimal block")
	}
	block.rows = 6
	c := &block.columns[1]
	for i, hi := range []uint64{0, 1, 0, 3, 4, 1} {
		c.putWords(i, u128{lo: 5, hi: hi})
	}
	c.nulls[0] = 0x18
	b := typedBatch{typedBlock: block}
	k := typedGroupKeys{roots: []*typedExpr{{slot: 0}, {slot: 1}}}
	p := groupFold{dense: &denseGroups{selected: [4]uint64{0xfc << 56}}}
	p.initBatchIndex(&k, &b, []int{0, 1})
	if p.tuple.fixed == nil || !p.probeBatchKeys(&k, &b) {
		t.Fatal("fixed decimal pair declined")
	}
	size := c.decimalBytes(0) + c.decimalBytes(1)
	if got := [6]int(p.dense.ids[:6]); got != [6]int{0, 1, 0, 2, 2, 1} || p.added != 3 || p.keyBytes != size || p.hashCharge != 2*(hashWork(c.decimalBytes(0))+hashWork(c.decimalBytes(1)))*costs.HashKey {
		t.Fatalf("ordinals %v, bytes %d, charge %d", got, p.keyBytes, p.hashCharge)
	}
}

func TestLeafFixedGroupSpill(t *testing.T) {
	s := laneSession(t, "fixed_pair.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY, a i32, b i32)",
		"INSERT INTO r SELECT g,nullif(g%17,0),nullif(g%13,0) FROM generate_series(1,1800) g",
	})
	entry := int(laneGroupBaseBytes([]aggSpec{{plan: planCountStar}}, zoneRef{}) + memoryValue)
	for _, budget := range []int{221*entry - 1, 221 * entry} {
		s.setWorkMemRaw(budget)
		before := s.engine.session.lane.handovers
		laneCheck(t, s, "SELECT a,b,count(*) FROM r GROUP BY a,b ORDER BY a,b")
		if (s.engine.session.lane.handovers > before) != (budget < 221*entry) {
			t.Fatalf("unexpected spill at %d", budget)
		}
	}
}

// The wide component can appear anywhere. In particular, changing
// just its high bits must preserve two distinct ordinals.
func TestLeafFixedGroupTriple(t *testing.T) {
	for wide := range 3 {
		classes := []layoutClass{layoutInt32, layoutInt32, layoutInt32}
		classes[wide] = layoutInt64
		f := newFixedGroupIndex(classes)
		if f == nil || f.twoWords == nil {
			t.Fatal("expected two lookup words")
		}
		keys := []fixedGroupKey{{}, {1}, {0, 1}, {0, 0, 1}, {0, 0, 0, 1}, {0, 0, 0, 2}, {0, 0, 0, 4}, {0, 0, 0, 7}}
		high := fixedGroupKey{}
		high[wide] = 1 << 32
		keys = append(keys, high)
		for i, key := range keys {
			if f.intern(key, i) != i || f.intern(key, i+1) != i {
				t.Fatalf("wide position %d, key %v", wide, key)
			}
		}
	}
}
