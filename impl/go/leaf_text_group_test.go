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
	p := groupFold{types: types, specs: plan.aggSpecs, leafFilter: fold.leafFilter, text: newTextGroups()}
	m := newMeter()
	var groups []laneGroup
	// The first slot is NULL, the second holds empty text, and the codes
	// exchange meanings on the next page. Then switch to plain spans.
	for page, names := range [][]string{{"é", "東京"}, {"東京", "é"}, {"x", "é"}} {
		r := paxRegion{packed: binary.BigEndian.AppendUint32(nil, 0)}
		for _, name := range []string{"", names[0], names[1]} {
			r.body = append(r.body, tagInlineBare)
			r.body = append(r.body, name...)
			r.packed = binary.BigEndian.AppendUint32(r.packed, uint32(len(r.body)))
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
			p.commitGroups()
			if err := p.accumulate(&l, span[0], span[1], groups, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	if m.Accrued != 35*costs.HashKey || p.dense.n != 5 {
		t.Fatalf("hash charge %d, groups %d", m.Accrued, p.dense.n)
	}
	if err := p.materializeDense(&groups, func(i int) { groups[i].accs = newAccsForSpecs(p.specs, zoneRef{}) }, m); err != nil {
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

// Simulate equal hashes, including a cluster that wraps at every growth.
// Scratch mutation must not alter either the index or the final key vector.
func TestLeafTextGroupCollisions(t *testing.T) {
	keys := newTextGroups()
	const hash = ^uint64(0)
	const n = 2*typedBatchRows + 11
	var scratch [6]byte
	for i := range n {
		binary.BigEndian.PutUint32(scratch[:], uint32(i))
		if id := keys.intern(scratch[:], hash, i); id != i {
			t.Fatalf("insert %d got ordinal %d", i, id)
		}
	}
	for i := n - 1; i >= 0; i-- {
		binary.BigEndian.PutUint32(scratch[:], uint32(i))
		if id := keys.intern(scratch[:], hash, n); id != i {
			t.Fatalf("lookup %d got ordinal %d", i, id)
		}
	}
	clear(scratch[:])
	f := groupFold{text: keys}
	f.initDense()
	if f.dense.slots != nil {
		t.Fatal("text grouping allocated a direct word table")
	}
	dst := &typedRelation{types: []colType{{Scalar: scalarText}, {Scalar: scalarInt64}}}
	for range n {
		f.appendDense(laneGroup{})
	}
	if !dst.initGroupBlocks(f.dense, f.dense.n, 1, nil) {
		t.Fatal("text key block was not reused")
	}
	for j, b := range dst.blocks {
		if b.columns[0].text != keys.blocks[j] || b.rows != min(n-j*typedBatchRows, typedBatchRows) || len(b.columns[1].i64) == 0 {
			t.Fatalf("unexpected key or accumulator storage in block %d", j)
		}
	}
}

// An attempted batch can append a NULL and a new block beyond the committed
// prefix. On replay only committed ordinals may enter the row index.
func TestLeafTextGroupRejectedSuffix(t *testing.T) {
	f := groupFold{text: newTextGroups(), types: []colType{{Scalar: scalarText}}}
	groups := []laneGroup{{key: TextValue("prefix")}}
	f.startDense(groups, []paxRegion{{}})
	f.internText([]byte(""), 1)
	f.internText([]byte("東京"), 1)
	f.commitGroups()
	f.dense.committed = true
	f.added = 0
	f.internText(nil, f.dense.n)
	for i := range typedBatchRows - 1 {
		f.internText([]byte{byte(i)}, f.dense.n)
	}
	var seen []string
	if err := f.materializeDense(&groups, func(i int) { seen = append(seen, groups[i].key.str()) }, newMeter()); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] != "" || groups[1].key.IsNull() || seen[1] != "東京" || groups[0].key.str() != "prefix" {
		t.Fatalf("unexpected registration %q", seen)
	}
}
