package jed

import (
	"encoding/binary"
	"strings"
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
	fold, ok := compileGroupRangeFold(plan, types, nil, nil, cols, false)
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
				p.initBatchIndex(&k.keys, &k.batch, plan.groupKeys)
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
			p.commitGroups()
			if err := p.accumulate(l, 0, 4, nil, m); err != nil {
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
		"SELECT CASE WHEN k=0 THEN 0 ELSE 12/k END,count(*),sum(v) FROM r GROUP BY 1 ORDER BY 1",
		"SELECT k,CASE WHEN n<>0 THEN 120/n END,count(*),sum(n) FROM r WHERE v>0 GROUP BY 1,2 ORDER BY 1,2",
		"SELECT CASE WHEN v>0 THEN n/3 ELSE k END,count(*),sum(v) FROM r GROUP BY 1 ORDER BY 1",
		"SELECT upper('tag'||(n/5)::text),count(*),sum(v) FROM r WHERE id>10 GROUP BY 1 ORDER BY 1",
		"SELECT x::text,(v>0)::text,k,count(*),sum(v) FROM r GROUP BY 1,2,3 ORDER BY 1,2,3",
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
		"SELECT count(*) FROM r GROUP BY CASE WHEN k=0 THEN 0 ELSE 120/n END",
		"SELECT count(*) FROM r WHERE 10/(id-1700)>-1 GROUP BY lower(s),1/n",
		"SELECT count(*) FROM r WHERE 10/(id-1700)>-1 GROUP BY 'a'||(1/n)::text",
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
		r := paxRegion{packed: binary.BigEndian.AppendUint32(nil, 0), codes: []byte{1, 0, 1, 0}}
		r.body = append([]byte{tagInlineBare}, s...)
		r.packed = binary.BigEndian.AppendUint32(r.packed, uint32(len(r.body)))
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
		p.initBatchIndex(&k.keys, &k.batch, cols)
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

// An unaligned cast must seed existing NULL and text groups and own
// new representatives across scratch reuse.
func TestLeafGroupTextKeyPrefix(t *testing.T) {
	types := []colType{{Scalar: scalarInt32}}
	cast := &rExpr{kind: reCast, operand: &rExpr{kind: reColumn}, result: scalarText}
	key := &rExpr{kind: reScalarFunc, sfunc: sfTextConcat, sargs: []*rExpr{{kind: reConstText, cText: "x"}, cast}}
	plan := &selectPlan{groupExprs: []*rExpr{key}, groupKeys: []int{1}}
	k := bindPackedGroupKeys(plan, types, nil)
	if k == nil || k.batch.text == nil {
		t.Fatal("text key did not bind")
	}
	r := paxRegion{width: 4, bitmap: []byte{0x20}}
	for _, x := range []int32{99, -2, 0, 4, -2, 4, 9} {
		r.body = binary.BigEndian.AppendUint32(r.body, uint32(x)^1<<31)
	}
	l := &paxLeaf{n: 7, regions: []paxRegion{r}}
	p := groupFold{key: 1, types: types, nativeKeys: k, leafFilter: leafFilter{predicate: -1}}
	p.initBatchIndex(&k.keys, &k.batch, plan.groupKeys)
	groups := []laneGroup{{key: TextValue("x-2")}, {key: NullValue()}}
	if !p.eligible(l) || !p.prepare(l, 1, 6, groups, nil, -1, newMeter()) || p.added != 1 {
		t.Fatal("failed to import text prefix")
	}
	p.commitGroups()
	if got := [5]int(p.dense.ids[:5]); got != [5]int{0, 1, 2, 0, 2} || p.charge != 10*(costs.OperatorEval+costs.ScalarByte+costs.HashKey) || p.keyBytes != 2 {
		t.Fatalf("ordinals %v cost %d size %d", got, p.charge, p.keyBytes)
	}
	if !p.prepare(l, 6, 7, groups, nil, -1, newMeter()) || p.dense.n != 3 || string(p.text.at(2)) != "x4" || string(p.text.at(3)) != "x9" {
		t.Fatal("retained a temporary text span")
	}
}

// Both windows pay the growth and hash charges for every non-NULL
// occurrence even though only the first renders any text.
func TestLeafGroupTextIntegerIndex(t *testing.T) {
	cast := &rExpr{kind: reCast, operand: &rExpr{kind: reColumn}, result: scalarText}
	key := &rExpr{kind: reScalarFunc, sfunc: sfTextConcat, sargs: []*rExpr{cast, {kind: reConstText, cText: "円"}}}
	plan := &selectPlan{groupExprs: []*rExpr{key}, groupKeys: []int{1}}
	k := bindPackedGroupKeys(plan, []colType{{Scalar: scalarInt64}}, nil)
	if k == nil {
		t.Fatal("text key did not bind")
	}
	p := &groupFold{}
	p.initBatchIndex(&k.keys, &k.batch, plan.groupKeys)
	d := p.initDense()
	b := &k.batch
	src := &b.columns[k.inputs[0].expr.slot]
	for i, v := range []Value{IntValue(-1 << 63), IntValue(42), NullValue(), IntValue(0), IntValue(-1 << 63), NullValue()} {
		src.put(i, v)
	}
	b.rows = 6
	for window := range 2 {
		b.text.reset(nil, 0)
		b.extra = 0
		if !p.evaluateBatchKeys(&k.keys, b, [4]uint64{0xbc << 56}) {
			t.Fatal("declined integer text window")
		}
		if k.keys.integerText == nil || p.added != 3*(1-window) || p.keyBytes != int64(27*(1-window)) ||
			d.ids[0] != 0 || d.ids[2] != 1 || d.ids[3] != 2 || d.ids[4] != 0 || d.ids[5] != 1 {
			t.Fatalf("wrong group admission %d %d %v", p.added, p.keyBytes, d.ids[:6])
		}
		if k.keys.payload != 50 || b.extra != 50*costs.ScalarByte || p.hashCharge != (2*hashWork(23)+hashWork(4))*costs.HashKey {
			t.Fatalf("payload %d growth %d hash %d", k.keys.payload, b.extra, p.hashCharge)
		}
		p.commitGroups()
		if string(p.text.at(0)) != "-9223372036854775808円" || p.text.at(1) != nil || string(p.text.at(2)) != "0円" {
			t.Fatal("lost a text representative")
		}
	}
}

// The filtered CTE's decorated row includes the final text only. The
// intermediate cast and the second occurrence in ORDER BY are not part
// of the input spool. Duplicated keys still count on every selected row.
func TestLeafTypedGroupTextInputSpill(t *testing.T) {
	s := laneSession(t, "group_text_input.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32)",
		"INSERT INTO r SELECT g,100+g%257 FROM generate_series(1,4096) g",
	})
	const sql = "WITH c AS MATERIALIZED (SELECT id,k FROM r) SELECT '東京'||k::text AS label,count(*) FROM c WHERE id>256 GROUP BY 1 ORDER BY label LIMIT 9"
	const full = (4096 - 256) * (int(memoryRow+3*memoryValue) + len("東京") + 3)
	checkGroupSpill(t, s, sql, full)
}

func TestLeafTypedPipelineGroupTextKeys(t *testing.T) {
	s := laneSession(t, "group_text_chain.jed", []string{
		"CREATE TABLE r(id i32 PRIMARY KEY,k i32,s text)",
		"INSERT INTO r SELECT g,nullif(g%521,0),CASE WHEN g%3=0 THEN NULL WHEN g%5=0 THEN '' ELSE 'ABC' END FROM generate_series(1,2500) g",
	})
	check := checkPipelineBatches(t, s)
	check("WITH c AS (SELECT id,k+1 AS a,s FROM r WHERE id>3 ORDER BY id DESC LIMIT 2300) SELECT lower(s)||a::text,count(*) FROM c WHERE id%3<>1 GROUP BY 1 ORDER BY 1 LIMIT 7", "cost", false)
	check("SELECT (1/(k-400))::text,count(*) FROM (SELECT id,k+0 AS k FROM r) d WHERE k<>400 GROUP BY 1 ORDER BY 1", "cost", false)
	check("SELECT (1/(id-1700))::text,count(*) FROM (SELECT id,k+0 AS k FROM r) d GROUP BY 1", "22012", false)
	s.setWorkMemRaw(4096)
	check("SELECT (id/32)::text,count(*) FROM (SELECT id+0 AS id FROM r) d GROUP BY 1 ORDER BY 1", "cost", true)
}

// A custom property table can expand one code point into several. Keep
// an empty span distinct from NULL, even across a rejected window.
func TestLeafGroupTextWindow(t *testing.T) {
	table := &propertyTable{Special: []specialCasing{
		{Cp: 'ß', Upper: []uint32{'S', 'S'}},
		{Cp: 'ŉ', Upper: []uint32{0x02BC, 'N'}},
	}}
	env := &evalEnv{exec: newEngineIn(&Environment{property: table})}
	expr := &rExpr{kind: reCasing, operand: &rExpr{kind: reColumn}, casingUpper: true}
	k := bindPackedGroupKeys(&selectPlan{groupExprs: []*rExpr{expr}, groupKeys: []int{1}}, []colType{{Scalar: scalarText}}, env)
	if k == nil || k.batch.text == nil {
		t.Fatal("text key did not bind")
	}
	src := &k.batch.columns[k.inputs[0].expr.slot]
	src.resetText(0)
	src.put(0, TextValue("ß"))
	src.put(1, TextValue(""))
	src.put(2, NullValue())
	src.put(3, TextValue(strings.Repeat("x", textScratchLimit)))
	k.batch.rows = 4
	k.batch.text.reset(nil, 0)
	if k.keys.evaluate(&k.batch, &[4]uint64{0xf0 << 56}) {
		t.Fatal("oversized expression window accepted")
	}
	k.batch.text.reset(nil, 0)
	if !k.keys.evaluate(&k.batch, &[4]uint64{0xe0 << 56}) {
		t.Fatal("unselected payload affected admission")
	}
	dst := &k.batch.columns[k.keys.roots[0].slot]
	if string(dst.text[0]) != "SS" || dst.text[1] == nil || len(dst.text[1]) != 0 || dst.text[2] != nil || !dst.missing(2) || k.keys.payload != 2 {
		t.Fatalf("spans %q, payload %d", dst.text[:3], k.keys.payload)
	}
	// The input fits, but uppercasing expands each two-byte input to three.
	src.put(0, TextValue(strings.Repeat("ŉ", textScratchLimit/3+1)))
	k.batch.text.reset(nil, 0)
	if k.keys.evaluate(&k.batch, &[4]uint64{1 << 63}) || k.batch.text.left != textScratchLimit {
		t.Fatal("oversized case conversion consumed scratch")
	}
	src.put(0, TextValue(strings.Repeat("ŉ", 2048)))
	k.batch.text.reset(nil, 0)
	if !k.keys.evaluate(&k.batch, &[4]uint64{1 << 63}) || string(dst.text[0]) != strings.Repeat("ʼN", 2048) {
		t.Fatal("wide case conversion after rejected window")
	}
}

// Dictionary codes and the storage behind them are local to one leaf.
// The window can start mid-page, and its first occurrence can be masked.
func TestLeafGroupTextDictionary(t *testing.T) {
	expr := &rExpr{kind: reCasing, operand: &rExpr{kind: reColumn}}
	k := bindPackedGroupKeys(&selectPlan{groupExprs: []*rExpr{expr}, groupKeys: []int{1}}, []colType{{Scalar: scalarText}}, nil)
	if k == nil || k.batch.text == nil {
		t.Fatal("text key did not bind")
	}
	for _, v := range []string{"North", "SOUTH"} {
		r := paxRegion{codes: []byte{0, 0, 1, 1, 0, 1}, body: []byte{tagInlineBare}}
		r.packed = binary.BigEndian.AppendUint32(nil, 1)
		r.body = append(r.body, tagInlineBare)
		r.body = append(r.body, v...)
		r.packed = binary.BigEndian.AppendUint32(r.packed, uint32(len(r.body)))
		l := &paxLeaf{dw: 4, n: 6, regions: []paxRegion{r}}
		k.load(l, 1, 5)
		if !k.keys.evaluate(&k.batch, &[4]uint64{0xb8 << 56}) {
			t.Fatal("dictionary declined")
		}
		text := k.batch.columns[k.keys.roots[0].slot].text
		if text[0] == nil || len(text[0]) != 0 || text[1] != nil || string(text[2]) != strings.ToLower(v) || text[3] == nil || len(text[3]) != 0 || string(text[4]) != string(text[2]) || k.keys.payload != 2*int64(len(v)) {
			t.Fatalf("unexpected spans %q, size %d", text[:5], k.keys.payload)
		}
	}
}
