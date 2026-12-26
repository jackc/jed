package jed

import (
	"encoding/binary"
	"testing"
)

// A nonzero slice origin, a NULL and patched offsets across a bitmap
// boundary. Check the prefix charges as well as the final coefficient.
func TestLeafMultiIntegerAvg(t *testing.T) {
	for _, typ := range []scalarType{scalarInt16, scalarInt32, scalarInt64} {
		types := []colType{{Scalar: typ}}
		x := &rExpr{kind: reColumn}
		plan := &selectPlan{relMasks: [][]bool{{true}}, aggSpecs: []aggSpec{{plan: planAvg, operand: x}}}
		f, ok := compileRangeFold(plan, types, nil, nil)
		if !ok || f.selection.mode != leafMulti || f.decimalGrowth != decimalPrefixBytes(&types[0]) {
			t.Fatalf("%v missing exact fold", typ)
		}
		const first, end = 7, 263
		width := typ.classBodyWidth()
		bias := uint64(1) << (8*width - 1)
		for _, packed := range []bool{false, true} {
			r := paxRegion{exc: &paxExceptions{shift: 3}, width: width, bitmap: make([]byte, (end+7)/8), isFOR: packed, forBase: bias - 90, forBW: 1}
			r.bitmap[10] = 0x40
			want, ref := &acc{plan: planAvg}, newMeter()
			for i := range end {
				x := int64(i%181 - 90)
				exception := i == 70 || i == 71 || i == 256
				if exception {
					x = int64(bias - 1)
					if i == 256 {
						x = -int64(bias)
					}
				}
				word := binary.BigEndian.AppendUint64(nil, uint64(x)^bias)[8-width:]
				if !packed {
					r.body = append(r.body, word...)
				} else if exception {
					r.exc.mask |= 1 << (i >> r.exc.shift)
					r.exc.rows = binary.BigEndian.AppendUint16(r.exc.rows, uint16(i))
					r.exc.bodies = append(r.exc.bodies, word...)
					r.packed = append(r.packed, 0)
				} else {
					r.packed = append(r.packed, byte(x+90))
				}
				if i >= first && i != 81 {
					if err := want.fold(IntValue(x), ref); err != nil {
						t.Fatal(err)
					}
				}
			}
			l := &paxLeaf{n: end, regions: []paxRegion{r}}
			a := newAccsForSpecs(plan.aggSpecs, zoneRef{})
			p := f.multi(a)
			if !p.eligible(l) {
				t.Fatalf("declined width %d packed %t", width, packed)
			}
			m := newMeter()
			n, kept, err := p.fold(l, first, end, m)
			got := a[0]
			if err != nil || n != end-first || kept != n || got.count != want.count || got.sumDec.decimal().Cmp(want.sumDec.decimal()) != 0 || m.Accrued != ref.Accrued {
				t.Fatalf("width %d packed %t: rows %d kept %d err %v, count %d sum %v cost %d, want %d %v %d", width, packed, n, kept, err, got.count, got.sumDec, m.Accrued, want.count, want.sumDec, ref.Accrued)
			}
		}
	}
}

func TestLeafMultiIntegerAvgBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "avg.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k i32, a i16, b i32, c i64)",
		"INSERT INTO r SELECT g, g%193, CASE WHEN g%7=0 THEN NULL ELSE (g%51-25)::i16 END, CASE WHEN g%193=0 THEN NULL ELSE g-800 END, (g-500)::i64*10000000001 FROM generate_series(1,1543) AS g",
		"UPDATE r SET c = 9223372036854775807 WHERE id = 256",
		"UPDATE r SET c = -9223372036854775808 WHERE id = 257",
	})
	for _, q := range []string{
		"SELECT avg(a), sum(a), count(a), avg(b), avg(c) FROM r WHERE a >= -15",
		"SELECT avg(b), min(b), sum(b), avg(a), avg(b*2) FROM r WHERE b < 91",
		"SELECT avg(c), sum(c), max(c), count(c) FROM r WHERE c > 0",
		"SELECT k, avg(a), min(a), avg(b), sum(b), avg(c), sum(c) FROM r GROUP BY k ORDER BY k",
		"SELECT k%3, avg(a), avg(b*2), max(b*2), avg(c) FROM r WHERE b < 600 GROUP BY k%3 ORDER BY 1",
	} {
		for _, budget := range []int{1, 16384, defaultWorkMem} {
			s.setWorkMemRaw(budget)
			laneCheck(t, s, q)
		}
		laneCheckUnderBudgets(t, s, q)
		laneSweepMaxCost(t, s, q, 1753)
	}
}
