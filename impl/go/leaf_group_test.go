package jed

import (
	"encoding/binary"
	"math"
	"testing"
)

// Check first-seen order and every bit of each partition. NULL slots
// carry real key bytes, and two exceptions have placeholder offset zero.
func TestLeafGroupMasks(t *testing.T) {
	const size = 263
	for _, width := range []int{0, 1, 2, 4} {
		r := paxRegion{width: 4, bitmap: make([]byte, (size+7)/8)}
		if width == 4 {
			r.body = make([]byte, 4*size)
		} else {
			r.isFOR, r.forBW, r.forBase = true, width, 1<<31-3
			r.forOff = make([]byte, width*size)
			r.pfRows = []byte{0, 64, 1, 0}
			r.pfBodies = []byte{0, 0, 0, 0, 255, 255, 255, 255}
			r.pfShift, r.pfMask = 3, math.MaxUint64
		}
		var keys [size]int64
		const missing = 1 << 40
		for i := range keys {
			k := int64(i%7) - 3
			switch width {
			case 0:
				k = -3
			case 1:
				r.forOff[i] = byte(k + 3)
			case 2:
				binary.BigEndian.PutUint16(r.forOff[2*i:], uint16(k+3))
			case 4:
				k *= 600000000
				binary.BigEndian.PutUint32(r.body[4*i:], uint32(k)^1<<31)
			}
			if width != 4 && (i == 64 || i == 256) {
				clear(r.forOff[i*width : (i+1)*width])
				k = math.MinInt32
				if i == 256 {
					k = math.MaxInt32
				}
			}
			if i%9 == 0 {
				r.bitmap[i/8] |= 0x80 >> (i % 8)
				k = missing
			}
			keys[i] = k
		}
		l := &paxLeaf{regions: []paxRegion{r}}
		p := groupFold32{types: []colType{{Scalar: scalarInt32}}}
		for n := 1; n <= 256; n++ {
			first := size - n
			if !p.prepare(l, first, size, nil, nil, -1, newMeter()) {
				t.Fatalf("width=%d length=%d declined", width, n)
			}
			want := make(map[int64][32]byte)
			for i, k := range keys[first:] {
				mask, seen := want[k]
				if !seen {
					g := p.masks[len(want)]
					if g.key.IsNull() != (k == missing) || k != missing && g.key.num != k {
						t.Fatalf("width=%d length=%d position=%d key=%v want %d", width, n, i, g.key, k)
					}
				}
				mask[i/8] |= 0x80 >> (i % 8)
				want[k] = mask
			}
			if p.n != len(want) || p.added != p.n || p.kept != n {
				t.Fatalf("width=%d length=%d wrong group counts", width, n)
			}
			for _, g := range p.masks[:p.n] {
				k := g.key.num
				if g.key.IsNull() {
					k = missing
				}
				if g.match != want[k] {
					t.Fatalf("width=%d length=%d key=%d mask=%x want %x", width, n, k, g.match, want[k])
				}
			}
		}
	}
}

// A late key or unsafe sum must decline before the earlier groups or
// even the WHERE charge advance. An exact fit at the mask limit works.
func TestLeafGroupPreflight(t *testing.T) {
	r := paxRegion{width: 4, isFOR: true, forBW: 1, forBase: 1 << 31, forOff: make([]byte, maxLeafGroups32+1), bitmap: make([]byte, 3)}
	for i := range r.forOff {
		r.forOff[i] = byte(i)
	}
	l := &paxLeaf{regions: []paxRegion{r}}
	f := rangeFold32{span: math.MaxUint32, filtered: true, charge: costs.OperatorEval, sum: true}
	p := groupFold32{types: []colType{{Scalar: scalarInt32}}, leafPlan32: leafPlan32{selection: f, predicate: 0}}
	m := newMeter()
	if !p.prepare(l, 0, maxLeafGroups32, nil, nil, -1, m) || p.prepare(l, 0, maxLeafGroups32+1, nil, nil, -1, m) {
		t.Fatal("incorrect group limit")
	}
	a := &acc{plan: planSumInt, sumInt: math.MaxInt64, seen: true}
	groups := []laneGroup{{key: IntValue(1), accs: []*acc{a}}}
	if p.prepare(l, 0, 2, groups, map[int64]int{1: 0}, -1, m) || m.Accrued != 0 || a.sumInt != math.MaxInt64 {
		t.Fatal("advanced through possible overflow")
	}
}

func TestLeafGroupBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "group.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k i32, v i32, w i32)",
		"INSERT INTO r SELECT g, CASE WHEN g <= 600 THEN 1 WHEN g%7 = 0 THEN NULL ELSE g%5 END, CASE WHEN g%3 = 0 THEN NULL ELSE g-1000 END, (g-1000)*1000000 FROM generate_series(1,2001) AS g",
		"UPDATE r SET v = -2000000000 WHERE id = 257",
	})
	sql := "SELECT k, count(*), count(v), sum(v), min(v), max(v) FROM r GROUP BY k ORDER BY k"
	specs := []aggSpec{{plan: planCountStar}, {plan: planCount}, {plan: planSumInt}, {plan: planMin}, {plan: planMax}}
	entry := int(laneGroupBaseBytes(specs, zoneRef{}))
	for _, budget := range []int{1, entry, 6*entry - 1, 6 * entry} {
		s.setWorkMemRaw(budget)
		before := s.engine.session.lane.handovers
		laneCheck(t, s, sql)
		if spilled := s.engine.session.lane.handovers > before; spilled != (budget < 6*entry) {
			t.Fatalf("work_mem=%d spill=%v", budget, spilled)
		}
	}
	s.setWorkMemRaw(defaultWorkMem)
	laneCheckUnderBudgets(t, s, sql)
	for _, q := range []string{
		sql,
		"SELECT k, count(*) FROM r WHERE k IS NULL GROUP BY k",
		"SELECT k, sum(k), min(v), max(w) FROM r WHERE k >= 1 GROUP BY k HAVING count(*) > 2 ORDER BY k",
		"SELECT k, sum(v), count(*), min(w), max(v) FROM r WHERE v < 30 OR k IS NULL GROUP BY k ORDER BY k",
		"SELECT v, sum(w) FROM r GROUP BY v ORDER BY v",
	} {
		laneSweepMaxCost(t, s, q, 1453)
	}
	laneSweepLifetime(t, s, "SELECT k, sum(v), count(*), max(w) FROM r WHERE v <> 0 AND w < 0 GROUP BY k ORDER BY k", 2063)
}
