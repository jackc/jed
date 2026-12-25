package jed

import "testing"

func TestHashJoinRejectsForcedHashCollisions(t *testing.T) {
	plan := &hashJoinPlan{keys: []hashJoinKey{{
		left:  0,
		right: 1,
		ty:    dataType{Scalar: scalarInt32},
	}}}
	right := []storedRow{
		{IntValue(1), IntValue(10)},
		{IntValue(2), IntValue(20)},
		{IntValue(2), IntValue(21)},
	}
	m := newMeter()
	table, err := newHashJoinTableWithHash(plan, 1, 0, right, m, func([]byte) uint64 { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	got, err := table.probe(plan, storedRow{IntValue(2)}, m)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0][1].num != 20 || got[1][1].num != 21 {
		t.Fatalf("collision probe returned %#v", got)
	}
	// Three builds, one probe and three framed comparisons including the miss.
	if m.Accrued != 3*6+1+3*2 {
		t.Fatalf("collision probe cost %d, want 25", m.Accrued)
	}
}
