package jed

import (
	"encoding/binary"
	"testing"
)

func TestLeafTextGroupBinding(t *testing.T) {
	types := []colType{{Scalar: scalarText}}
	plan := &selectPlan{groupKeys: []int{0}, aggSpecs: []aggSpec{
		{plan: planCountStar}, {plan: planCount, operand: &rExpr{kind: reColumn}},
	}}
	fold, ok := compileRangeFold(plan, types, []int{0}, nil)
	if !ok || fold.selection.mode != leafMulti || !leafGroupKey(&types[0]) {
		t.Fatal("text key did not bind")
	}
	p := groupFold{types: types, specs: plan.aggSpecs, leafFilter: fold.leafFilter, text: &textGroups{}}
	m := newMeter()
	var groups []laneGroup
	// The first slot is NULL, the second holds empty text, and the codes
	// exchange meanings on the next page. Then switch to plain spans.
	for page, names := range [][]string{{"é", "東京"}, {"東京", "é"}, {"x", "é"}} {
		r := paxRegion{ends: binary.BigEndian.AppendUint32(nil, 0)}
		for _, name := range []string{"", names[0], names[1]} {
			r.body = append(r.body, tagInlineBare)
			r.body = append(r.body, name...)
			r.ends = binary.BigEndian.AppendUint32(r.ends, uint32(len(r.body)))
		}
		if page < 2 {
			r.codes = []byte{3, 2, 1, 0, 3, 2, 3, 0}
		}
		l := paxLeaf{dw: 4, n: 4, regions: []paxRegion{r}}
		if page < 2 {
			l.n = 8
		}
		if !p.eligible(&l) {
			t.Fatal("inline key declined")
		}
		spans := [][2]int{{1, 5}, {5, 8}}
		if page == 2 {
			spans = [][2]int{{0, 4}}
		}
		for j, span := range spans {
			if !p.prepare(&l, span[0], span[1], groups, nil, -1, m) {
				t.Fatal("batch declined")
			}
			wantBytes := int64(0)
			if page == 0 && j == 0 {
				wantBytes = 8
			} else if page == 2 {
				wantBytes = 1
			}
			if p.keyBytes != wantBytes {
				t.Fatalf("page %d: reserved %d bytes, want %d", page, p.keyBytes, wantBytes)
			}
			for _, key := range p.dense.pending[:p.added] {
				groups = append(groups, laneGroup{key: key})
			}
			if err := p.accumulate(&l, span[0], span[1], groups, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	if m.Accrued != 35*costs.HashKey || len(groups) != 5 {
		t.Fatalf("hash charge %d, groups %d", m.Accrued, len(groups))
	}
	if err := p.materializeDense(groups, func(i int) { groups[i].accs = newAccsForSpecs(p.specs, zoneRef{}) }, m); err != nil {
		t.Fatal(err)
	}
	for i, want := range []struct {
		key           Value
		rows, nonNull int64
	}{
		{TextValue("é"), 5, 5}, {TextValue(""), 3, 3}, {NullValue(), 5, 0}, {TextValue("東京"), 4, 4}, {TextValue("x"), 1, 1},
	} {
		g := groups[i]
		if g.key.kind != want.key.kind || g.key.String() != want.key.String() || g.accs[0].count != want.rows || g.accs[1].count != want.nonNull {
			t.Fatalf("group %d: %v counts %d %d", i, g.key, g.accs[0].count, g.accs[1].count)
		}
	}
}

func TestLeafTextGroupBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "text-group.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k text, n i32, v f64, b i64)",
		"INSERT INTO r SELECT g, CASE WHEN g%13=0 THEN NULL WHEN g%11=0 THEN '' WHEN g<=700 THEN '東京' WHEN g<=1200 THEN 'café' ELSE 'x' || (g%211)::text END, g%101-50, (g%17)::f64, g::i64*10000000000 FROM generate_series(1,2100) AS g",
		"UPDATE r SET k=repeat('z',20000) WHERE id=1801 OR id=1901",
	})
	for _, q := range []string{
		"SELECT k,count(*),count(k),sum(n),min(n),max(n) FROM r GROUP BY k ORDER BY k",
		"SELECT k,avg(v),sum(v),min(n),max(n) FROM r WHERE n >= 0 GROUP BY k HAVING count(*) > 1 ORDER BY k LIMIT 19",
		"SELECT k,count(k),sum(b) FROM r WHERE k IS NULL OR k LIKE 'x%' GROUP BY k ORDER BY k",
		"SELECT k,count(*),sum(n) FROM r WHERE k = '東京' OR n < 0 GROUP BY k ORDER BY k",
	} {
		for _, budget := range []int{1, 16384, defaultWorkMem} {
			s.setWorkMemRaw(budget)
			before := s.engine.session.lane.handovers
			laneCheck(t, s, q)
			if budget == 1 && s.engine.session.lane.handovers == before {
				t.Fatal("missing text handover")
			}
		}
		laneCheckUnderBudgets(t, s, q)
		laneSweepMaxCost(t, s, q, 11623)
	}
	laneSweepLifetime(t, s, "SELECT k,count(k),sum(n) FROM r WHERE n > 0 GROUP BY k", 13907)
}
