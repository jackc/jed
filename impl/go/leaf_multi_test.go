package jed

import (
	"math"
	"math/rand"
	"testing"
)

// A stored exception can split the value column at any bit of the
// selection, independently of the page-relative NULL bitmap.
func TestLeafMultiSelection(t *testing.T) {
	rng := rand.New(rand.NewSource(347))
	var nulls [33]byte
	var selection [32]byte
	for first := range 8 {
		rng.Read(nulls[:])
		rng.Read(selection[:])
		original := selection
		for offset := range 256 {
			run := leafRun32{n: 256 - offset}
			var want, got [32]byte
			count := 0
			for j := range run.n {
				i := offset + j
				k := first + i
				if original[i/8]&(0x80>>(i%8)) != 0 && nulls[k/8]&(0x80>>(k%8)) == 0 {
					want[j/8] |= 0x80 >> (j % 8)
					count++
				}
			}
			n := selectedBitmap(run.n, nulls[:], first+offset, &selection, offset, &got)
			if n != count || got != want || selection != original {
				t.Fatalf("start=%d split=%d: got %d/%x, want %d/%x", first, offset, n, got, count, want)
			}
		}
	}
}

// The last sum might overflow on the first row, even if the second
// cancels it. No earlier accumulator or charge may survive a replay.
func TestLeafMultiPreflight(t *testing.T) {
	specs := []aggSpec{
		{plan: planCountStar},
		{plan: planSumInt, operand: &rExpr{kind: reColumn, index: 0}},
		{plan: planSumInt, operand: &rExpr{kind: reColumn, index: 1}},
	}
	accs := []*acc{{plan: planCountStar, count: 9}, {plan: planSumInt}, {plan: planSumInt, seen: true}}
	f := rangeFold32{mode: leafMulti, filtered: true, span: math.MaxUint32, sum: true, charge: costs.OperatorEval}
	plan := leafPlan{specs: specs, types: make([]colType, 2), leafFilter: leafFilter{predicate: 0, selection: f}}
	p := plan.multi(accs)
	r := paxRegion{width: 4, bitmap: []byte{0}, body: []byte{0x80, 0, 0, 1, 0x7f, 0xff, 0xff, 0xff}}
	for _, initial := range []int64{math.MaxInt64, math.MinInt64, 0} {
		accs[2].sumInt = initial
		m := newMeter()
		if initial == 0 {
			m.Limit = 2 * f.charge
		}
		n, kept, err := p.fold(&paxLeaf{regions: []paxRegion{r, r}}, 0, 2, m)
		if n != 0 || kept != 0 || err != nil || m.Accrued != 0 || accs[0].count != 9 || accs[1].seen || accs[2].sumInt != initial {
			t.Fatalf("multi-column fold advanced before replay at sum=%d limit=%d", initial, m.Limit)
		}
	}
}

func TestLeafMultiCeilings(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "multi.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k i32, v i32, w i32)",
		"INSERT INTO r SELECT g, CASE WHEN g%7 = 0 THEN NULL ELSE g%97 END, CASE WHEN g%3 = 0 THEN NULL ELSE g-2000 END, CASE WHEN g%5 = 0 THEN NULL ELSE 7 END FROM generate_series(1, 4001) AS g",
		"UPDATE r SET k = 2000000000 WHERE id = 256",
		"UPDATE r SET v = -2000000000 WHERE id = 257",
		"UPDATE r SET w = 1000000000 WHERE id = 63",
	})
	for _, sql := range []string{
		"SELECT count(k), count(w), count(v), count(*) FROM r",
		"SELECT min(k), sum(v), sum(w), max(v), max(k), count(w) FROM r",
		"SELECT count(k), count(*), min(v), sum(w) FROM r WHERE k <> 40",
		"SELECT sum(w), min(v), count(v), max(w), sum(v) FROM r WHERE k >= 40",
		"SELECT min(v), count(k), max(v), sum(w) FROM r WHERE v < 0",
		"SELECT count(*), sum(k), sum(v), min(w), min(k), max(v) FROM r WHERE k >= 40",
		"SELECT min(k), sum(v), sum(w+1) FROM r WHERE k >= 40",
	} {
		laneSweepMaxCost(t, s, sql, 1601)
	}
	laneSweepLifetime(t, s, "SELECT count(*), sum(k), count(w), sum(v), min(k), max(v) FROM r WHERE k <> 40", 2903)
}
