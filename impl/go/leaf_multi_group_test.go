package jed

import (
	"encoding/binary"
	"math"
	"testing"
)

// Seed from a record, then use the same dictionary codes with different
// meanings on the next leaf. Equality must ignore signed zero and NaN bits.
func TestLeafMultiGroupOrdinals(t *testing.T) {
	types := []colType{{Scalar: scalarFloat64}, {Scalar: scalarText}}
	cols := []int{1, 0}
	specs := []aggSpec{{plan: planCountStar}, {plan: planCount, operand: &rExpr{kind: reColumn, index: 1}}}
	plan := &selectPlan{groupKeys: cols, aggSpecs: specs}
	fold, ok := compileRangeFold(plan, types, []int{1}, nil)
	if !ok {
		t.Fatal("tuple did not bind")
	}
	p := groupFold{key: 1, tuple: newTupleGroups(cols, types), types: types, specs: specs, leafFilter: fold.leafFilter}
	m := newMeter()
	groups := []laneGroup{{tuple: []Value{TextValue("a"), Float64Value(0)}, accs: newAccsForSpecs(specs, zoneRef{})}}
	for page := range 2 {
		names := []string{"a", "東京"}
		if page == 1 {
			names[0], names[1] = names[1], names[0]
		}
		r := paxRegion{ends: binary.BigEndian.AppendUint32(nil, 0), codes: []byte{2, 3, 2, 3, 1, 0, 0}}
		for _, s := range []string{"", names[0], names[1]} {
			r.body = append(r.body, tagInlineBare)
			r.body = append(r.body, s...)
			r.ends = binary.BigEndian.AppendUint32(r.ends, uint32(len(r.body)))
		}
		x := floatRegion(8, []float64{math.Copysign(0, -1), math.NaN(), 0, math.Float64frombits(0xfff8000000000001), 0, 0, 0})
		x.bitmap[0] = 2
		l := paxLeaf{dw: 4, n: 7, regions: []paxRegion{x, r}}
		if !p.eligible(&l) || !p.prepare(&l, 0, 7, groups, nil, -1, m) {
			t.Fatal("tuple batch declined")
		}
		want := []int{0, 1, 0, 1, 2, 3, 4}
		if page == 1 {
			want = []int{5, 6, 5, 6, 2, 3, 4}
		}
		for i, id := range want {
			if p.dense.ids[i] != id {
				t.Fatalf("page %d row %d group %d, want %d", page, i, p.dense.ids[i], id)
			}
		}
		for _, tuple := range p.tuple.pending[:p.added] {
			groups = append(groups, laneGroup{tuple: tuple})
		}
		if err := p.accumulate(&l, 0, 7, groups, m); err != nil {
			t.Fatal(err)
		}
	}
	if len(groups) != 7 || m.Accrued != 28*costs.HashKey {
		t.Fatalf("groups %d, hash cost %d", len(groups), m.Accrued)
	}
	if err := p.materializeDense(groups, func(i int) { groups[i].accs = newAccsForSpecs(specs, zoneRef{}) }, m); err != nil {
		t.Fatal(err)
	}
	for i, g := range groups {
		want := int64(2)
		if g.tuple[0].IsNull() {
			want = 0
		}
		if g.accs[0].count != 2 || g.accs[1].count != want {
			t.Fatalf("group %d counts %d,%d", i, g.accs[0].count, g.accs[1].count)
		}
	}
}

func TestLeafMultiGroupBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "tuples.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k i16, a text, b text, x f32, v i32, n i64)",
		"INSERT INTO r SELECT g,(g%3)::i16, CASE WHEN g%5=0 THEN NULL ELSE '東京' END, CASE WHEN g%11=0 THEN '' WHEN g<=900 THEN 'a' ELSE 'x'||(g%53)::text END, (g%7-3)::f32, CASE WHEN g%13=0 THEN NULL ELSE g%97-50 END, (g%31)::i64*10000000000 FROM generate_series(1,1700) AS g",
		"UPDATE r SET b=repeat('z',20000) WHERE id=1600 OR id=1601",
	})
	sql := "SELECT a,k,count(*) FROM r GROUP BY k,a ORDER BY a,k"
	entry := int(laneGroupBaseBytes([]aggSpec{{plan: planCountStar}}, zoneRef{}) + memoryValue)
	limit := 6*entry + 3*len("東京")
	for _, budget := range []int{limit - 1, limit} {
		s.setWorkMemRaw(budget)
		before := s.engine.session.lane.handovers
		laneCheck(t, s, sql)
		if spilled := s.engine.session.lane.handovers > before; spilled != (budget < limit) {
			t.Fatalf("work_mem=%d spill=%v", budget, spilled)
		}
	}
	for _, q := range []string{
		"SELECT a,b,count(*),count(a),count(b),sum(v),min(v),max(v) FROM r GROUP BY a,b ORDER BY b,a",
		"SELECT x,k,a,sum(n),avg(x),count(v) FROM r WHERE a IS NULL OR v>0 GROUP BY x,k,a HAVING count(*)>2 ORDER BY k,x,a LIMIT 14",
		"SELECT n,k,v,count(*),sum(x),min(n) FROM r WHERE id>23 AND id<=1357 GROUP BY k,v,n ORDER BY n,k,v LIMIT 41",
	} {
		for _, budget := range []int{1, 16384, defaultWorkMem} {
			s.setWorkMemRaw(budget)
			laneCheck(t, s, q)
		}
		laneCheckUnderBudgets(t, s, q)
		laneSweepMaxCost(t, s, q, 19353)
	}
	laneSweepLifetime(t, s, sql, 13507)
}
