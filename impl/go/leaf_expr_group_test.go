package jed

import (
	"encoding/binary"
	"testing"
)

// The zero divisor is outside the selection. A probe must charge only the
// three divisions it reaches and publish nothing on an over-budget batch.
func TestLeafGroupExprPreflight(t *testing.T) {
	types := []colType{{Scalar: scalarInt32}}
	col := &rExpr{kind: reColumn}
	key := &rExpr{kind: reArith, op: opDiv, lhs: &rExpr{kind: reConstInt, cInt: 10}, rhs: col, result: scalarInt32}
	plan := &selectPlan{
		groupExprs: []*rExpr{key}, groupKeys: []int{1}, relMasks: [][]bool{{true}},
		filter:   &rExpr{kind: reCompare, op: opGt, lhs: col, rhs: &rExpr{kind: reConstInt}},
		aggSpecs: []aggSpec{{plan: planCountStar}, {plan: planSumInt, operand: col}},
	}
	r := paxRegion{width: 4, bitmap: []byte{0}}
	for _, n := range []uint32{2, 0, 4, 2} {
		r.body = binary.BigEndian.AppendUint32(r.body, n^1<<31)
	}
	l := &paxLeaf{n: 4, regions: []paxRegion{r}}
	cols := []int{0}
	x := bindLeafExpressions(plan.groupExprs, cols, types, nil)
	native := bindPackedGroupKeys(plan, types, nil)
	fold, ok := compileGroupRangeFold(plan, types, nil, nil, cols)
	if x == nil || native == nil || !ok {
		t.Fatal("expression did not bind")
	}
	want := 4*operatorCost(opGt.catalogName()) + 3*operatorCost(opDiv.catalogName())
	for _, k := range []*packedGroupKeys{native, nil} {
		for _, budget := range []int64{want, want + 1} {
			p := groupFold{key: 1, types: types, specs: plan.aggSpecs, nativeKeys: k, leafFilter: fold.leafFilter}
			if k == nil {
				p.tuple = newTupleGroups(plan.groupKeys, types)
				p.tuple.expr = x
			} else {
				p.initBatchIndex(&k.keys, &k.batch, plan.groupKeys, types)
			}
			m := newMeterWithLimit(budget)
			if !p.eligible(l) {
				t.Fatal("packed inputs declined")
			}
			accepted := p.prepare(l, 0, 4, nil, nil, -1, m)
			if accepted != (budget > want) || m.Accrued != 0 {
				t.Fatalf("budget %d accepted %v cost %d", budget, accepted, m.Accrued)
			}
			if !accepted {
				continue
			}
			if p.kept != 3 || p.added != 2 || p.pendingGroup(0).key.num != 5 || p.pendingGroup(1).key.num != 2 || p.dense.ids[3] != 0 {
				t.Fatal("wrong selected key ordinals")
			}
			groups := []laneGroup{{key: IntValue(5)}, {key: IntValue(2)}}
			if err := p.accumulate(l, 0, 4, groups, m); err != nil {
				t.Fatal(err)
			}
			if m.Accrued != want {
				t.Fatalf("cost %d want %d", m.Accrued, want)
			}
		}
	}
	if packedExpression(&rExpr{kind: reInitPlan}) || packedExpression(&rExpr{kind: reHostFunc}) {
		t.Fatal("stateful input allowed in speculative batch")
	}
}

func TestLeafGroupExprBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "expressions.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k i16, n i32, s text, v i32, x f64, b i64)",
		"INSERT INTO r SELECT g,(g%11-5)::i16,CASE WHEN g%13=0 THEN NULL ELSE g%71-35 END,CASE WHEN g%11=0 THEN NULL WHEN g<800 THEN 'West' ELSE 'WEST' END,g%97-48,(g%7-3)::f64,(g%17)::i64*10000000000 FROM generate_series(1,1800) AS g",
		"UPDATE r SET s=repeat('Z',20000) WHERE id=1650 OR id=1651",
	})
	for _, q := range []string{
		"SELECT n/5,count(*),sum(v),min(v),max(v) FROM r GROUP BY n/5 ORDER BY 1",
		"SELECT lower(s),count(*),sum(b),min(k) FROM r GROUP BY lower(s) ORDER BY 1",
		"SELECT s,k%3,n/5,count(s),sum(x),sum(v) FROM r WHERE n>0 OR v<0 GROUP BY k%3,s,n/5 ORDER BY 1,2,3 LIMIT 23",
		"SELECT x*2::f64,lower(s),n%7,count(*),sum(v) FROM r WHERE v>0 GROUP BY lower(s),n%7,x*2::f64 HAVING count(*)>1 ORDER BY 1,2,3",
		"SELECT b/10000000000,count(*),sum(v) FROM r WHERE id>255 GROUP BY b/10000000000 ORDER BY 1",
	} {
		for _, budget := range []int{1, 16384, defaultWorkMem} {
			s.setWorkMemRaw(budget)
			before := s.engine.session.lane.handovers
			laneCheck(t, s, q)
			if budget == 1 && s.engine.session.lane.handovers == before {
				t.Fatalf("no handover for %s", q)
			}
		}
		laneCheckUnderBudgets(t, s, q)
		laneSweepMaxCost(t, s, q, 13783)
	}
	// The ordinary path finishes WHERE before evaluating any group key.
	for _, q := range []string{
		"SELECT count(*) FROM r WHERE 10/(id-1700)>-1 GROUP BY lower(s),1/n",
		"SELECT count(*) FROM r GROUP BY 2147483647+n,k",
		"SELECT count(*) FROM r WHERE n<>0 GROUP BY 1/n,lower(s)",
	} {
		laneMatchesRowPath(t, s, q, "expression order")
		laneSweepLifetime(t, s, q, 24017)
	}
}

func TestLeafGroupExprDictionary(t *testing.T) {
	types := []colType{{Scalar: scalarText}}
	key := &rExpr{kind: reCoalesce, sargs: []*rExpr{{kind: reColumn}, {kind: reConstText, cText: "absent"}}}
	x := bindLeafExpressions([]*rExpr{key}, []int{0}, types, nil)
	for _, s := range []string{"first", "second"} {
		r := paxRegion{ends: binary.BigEndian.AppendUint32(nil, 0), codes: []byte{1, 0, 1, 0}}
		r.body = append([]byte{tagInlineBare}, s...)
		r.ends = binary.BigEndian.AppendUint32(r.ends, uint32(len(r.body)))
		l := &paxLeaf{dw: 4, n: 4, regions: []paxRegion{r}}
		if !x.bind(l) {
			t.Fatal("dictionary declined")
		}
		for _, first := range []int{0, 2} {
			if !x.begin(l, first, first+2, newMeter()) {
				t.Fatal("batch declined")
			}
			for i, want := range []string{s, "absent"} {
				if !x.evaluate(l, first, i, types) || x.row[1].str() != want {
					t.Fatalf("row %d, want %q", first+i, want)
				}
			}
			if x.probe.Accrued != 2*costs.OperatorEval {
				t.Fatalf("batch at %d charged %d", first, x.probe.Accrued)
			}
		}
	}
}

// A record prefix must use exactly the lookup words produced by the
// typed program, even for a narrow stored column in a mixed tuple.
func TestLeafGroupTypedKeyPrefix(t *testing.T) {
	types := []colType{{Scalar: scalarInt32}}
	col := &rExpr{kind: reColumn}
	expr := &rExpr{kind: reArith, op: opAdd, lhs: col, rhs: &rExpr{kind: reConstInt, cInt: 1}, result: scalarInt32}
	r := paxRegion{width: 4, bitmap: []byte{0x20}}
	for _, x := range []int32{99, 4095, 0, -4097, -1, -4097} {
		r.body = binary.BigEndian.AppendUint32(r.body, uint32(x)^1<<31)
	}
	l := &paxLeaf{n: 6, regions: []paxRegion{r}}
	for _, cols := range [][]int{{1}, {1, 0}} {
		plan := &selectPlan{groupExprs: []*rExpr{expr}, groupKeys: cols}
		k := bindPackedGroupKeys(plan, types, nil)
		if k == nil || len(k.inputs) != 1 {
			t.Fatal("expected one shared input")
		}
		p := groupFold{key: 1, types: types, nativeKeys: k, leafFilter: leafFilter{predicate: -1}}
		p.initBatchIndex(&k.keys, &k.batch, cols, types)
		group := func(v Value) laneGroup {
			if len(cols) == 1 {
				return laneGroup{key: v}
			}
			src := NullValue()
			if !v.IsNull() {
				src = IntValue(v.num - 1)
			}
			return laneGroup{tuple: []Value{v, src}}
		}
		groups := []laneGroup{group(IntValue(0)), group(IntValue(4096)), group(NullValue())}
		if !p.eligible(l) || !p.prepare(l, 1, 6, groups, nil, 2, newMeter()) || p.added != 1 ||
			len(cols) == 1 && p.dense.hash == nil {
			t.Fatalf("failed to import prefix for %v", cols)
		}
		if got := [5]int(p.dense.ids[:5]); got != [5]int{1, 2, 3, 0, 3} {
			t.Fatalf("unexpected ordinals %v", got)
		}
		g := p.pendingGroup(0)
		if g.keys()[0].num != -4096 || p.charge != 5*operatorCost(opAdd.catalogName()) {
			t.Fatalf("key %v, cost %d", g.keys(), p.charge)
		}
	}
}
