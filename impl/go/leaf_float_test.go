package jed

import (
	"encoding/binary"
	"math"
	"testing"
)

func floatRegion(width int, values []float64) paxRegion {
	r := paxRegion{width: width, bitmap: make([]byte, (len(values)+7)/8)}
	for _, x := range values {
		if width == 4 {
			r.body = binary.BigEndian.AppendUint32(r.body, math.Float32bits(float32(x)))
		} else {
			r.body = binary.BigEndian.AppendUint64(r.body, math.Float64bits(x))
		}
	}
	return r
}

func TestLeafFloatOrder(t *testing.T) {
	samples := []float64{math.Inf(-1), -1, math.Copysign(0, -1), 0, math.SmallestNonzeroFloat64, math.SmallestNonzeroFloat32, 0.1, 1, math.MaxFloat32, math.MaxFloat64, math.Inf(1), math.NaN(), math.Float64frombits(0xfff0000000000001)}
	for _, width := range []int{4, 8} {
		var values [259]float64
		for i := range values {
			v := samples[i%len(samples)]
			if width == 4 {
				v = float64(float32(v))
			}
			values[i] = v
		}
		for _, n := range []int{1, 3, 7, 16, 33, 63, 65, 127, 255, 256} {
			r := floatRegion(width, values[:3+n])
			for _, k := range samples {
				for _, op := range []binaryOp{opEq, opNe, opLt, opLe, opGt, opGe} {
					f, ok := floatPredicate(op, k)
					if !ok {
						t.Fatal("rejected float comparison")
					}
					var got, want [32]byte
					r.matchFloat(3, n, f, &got)
					for i, v := range values[3 : 3+n] {
						cmp := floatTotalCmp(v, k)
						if op == opEq && cmp == 0 || op == opNe && cmp != 0 || op == opLt && cmp < 0 || op == opLe && cmp <= 0 || op == opGt && cmp > 0 || op == opGe && cmp >= 0 {
							want[i/8] |= 0x80 >> (i % 8)
						}
					}
					if got != want {
						t.Fatalf("width %d n=%d op=%v k=%g got %x want %x", width, n, op, k, got, want)
					}
				}
			}
		}
	}
}

func TestLeafFloatBinding(t *testing.T) {
	types := []colType{{Scalar: scalarFloat32}, {Scalar: scalarFloat64}}
	x, y := &rExpr{kind: reColumn}, &rExpr{kind: reColumn, index: 1}
	filter := &rExpr{kind: reCompare, op: opGe, lhs: x, rhs: &rExpr{kind: reConstFloat64, cFloat: 0}}
	plan := &selectPlan{filter: filter, relMasks: [][]bool{{true, true}}, aggSpecs: []aggSpec{
		{plan: planCountStar},
		{plan: planMin, operand: x},
		{plan: planMax, operand: x},
		{plan: planSumFloat32, operand: x},
		{plan: planAvgFloat64, operand: y},
		{plan: planMax, operand: y},
	}}
	fold, ok := compileRangeFold(plan, types, nil, nil)
	if !ok || fold.selection.mode != leafMulti || fold.logic == nil || !fold.logic.floating {
		t.Fatal("missing float fold")
	}
	a := newAccsForSpecs(plan.aggSpecs, zoneRef{})
	p := fold.multi(a)
	neg := math.Copysign(0, -1)
	l := &paxLeaf{n: 8, regions: []paxRegion{
		floatRegion(4, []float64{0, neg, 0, -1, 1 << 24, 1, 1, 0}),
		floatRegion(8, []float64{3, 1 << 53, 1, math.NaN(), -1 << 53, neg, 0, 0}),
	}}
	l.regions[0].bitmap[0] = 0x80
	if p.producer == nil || !p.eligible(l) {
		t.Fatal("missing fused producer")
	}
	m := newMeter()
	for _, span := range [][2]int{{0, 3}, {3, 8}} {
		n, _, err := p.fold(l, span[0], span[1], m)
		if err != nil || n != span[1]-span[0] {
			t.Fatalf("declined fold %v: %v", span, err)
		}
	}
	if a[0].count != 6 || !math.Signbit(a[1].cur.asF64()) || a[2].cur.asF64() != 1<<24 || a[5].cur.asF64() != 1<<53 {
		t.Fatal("incorrect count or extrema")
	}
	if s := a[3].floatSum; s.total != 1<<24 || s.count != 6 {
		t.Fatalf("f32 prefix: %+v", s)
	}
	if s := a[4].floatSum; s.total != 0 || s.sawNaN || s.count != 6 {
		t.Fatalf("f64 prefix: %+v", s)
	}
}

// A finite overflow is reported at finalize. A later special value
// takes precedence, even when it belongs to a different batch.
func TestLeafFloatOverflow(t *testing.T) {
	for _, width := range []int{4, 8} {
		maxValue := math.MaxFloat64
		plan := planSumFloat64
		if width == 4 {
			maxValue = math.MaxFloat32
			plan = planSumFloat32
		}
		r := floatRegion(width, []float64{maxValue, maxValue, math.Inf(-1), math.Inf(1)})
		a := &acc{plan: plan, floatSum: newFloatSumAcc(width == 4)}
		c := multiColumn{accs: []*acc{a}, sum: true, floating: true}
		var present [32]byte
		c.foldFloat(&r, 0, 2, nil, nil, &present)
		if _, err := a.finalize(newMeter()); err == nil {
			t.Fatal("missing finite overflow")
		}
		c.foldFloat(&r, 2, 3, nil, nil, &present)
		if v, err := a.finalize(newMeter()); err != nil || !math.IsInf(v.asF64(), -1) {
			t.Fatalf("negative infinity: %v, %v", v, err)
		}
		c.foldFloat(&r, 3, 4, nil, nil, &present)
		if v, err := a.finalize(newMeter()); err != nil || !math.IsNaN(v.asF64()) {
			t.Fatalf("opposite infinities: %v, %v", v, err)
		}
	}
}

func TestLeafFloatBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "float.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k i32, x f32, y f64, tag text)",
		"INSERT INTO r SELECT g, CASE WHEN g%11=0 THEN NULL WHEN g<=600 THEN 0 WHEN g<=1200 THEN g%61 ELSE (g%67)*4096 END, (CASE WHEN g%7=0 THEN NULL ELSE g%101-50 END)::f32, (g%89-44)::f64, CASE WHEN g%4=0 THEN 'abc' ELSE 'z' END FROM generate_series(1,2001) AS g",
		"UPDATE r SET x = 'NaN', y = 'Infinity' WHERE id = 256",
		"UPDATE r SET x = 'Infinity', y = '-Infinity' WHERE id = 257",
		"UPDATE r SET x = '-Infinity', y = 'NaN' WHERE id = 1203",
	})
	for _, q := range []string{
		"SELECT count(*),count(x),sum(x),min(x),max(x),avg(x) FROM r WHERE x <> 0.0",
		"SELECT count(*),sum(y),avg(y),min(y),max(y),sum(k) FROM r WHERE y >= 0.1::f32",
		"SELECT min(x),avg(y),sum(k) FROM r WHERE tag LIKE 'a%' AND (y > 0.5 OR x IS NULL)",
		"SELECT k,count(*),count(x),sum(x),avg(y),min(x),max(y),sum(k) FROM r GROUP BY k ORDER BY k",
		"SELECT k,avg(x),sum(y),max(x),min(y) FROM r WHERE x > 0.1::f64 GROUP BY k ORDER BY k",
		"SELECT k,count(x),avg(x),avg(y),count(y),count(*) FROM r GROUP BY k ORDER BY count(x),k",
		"SELECT count(y),avg(y),avg(x),count(x) FROM (SELECT x,y FROM r) t",
		"SELECT id,x FROM r WHERE x IS NULL OR y >= 0.0 ORDER BY x DESC NULLS FIRST,id LIMIT 11 OFFSET 17",
		"SELECT id,y FROM r ORDER BY y,id LIMIT 7",
		"SELECT id,k FROM r WHERE 1.0 < x AND y >= 0.0 ORDER BY id DESC LIMIT 11 OFFSET 17",
	} {
		for _, budget := range []int{1, 16384, defaultWorkMem} {
			s.setWorkMemRaw(budget)
			laneCheck(t, s, q)
		}
		laneCheckUnderBudgets(t, s, q)
		laneSweepMaxCost(t, s, q, 1673)
	}
}

// Start with masks, then promote while the batch contains provisional
// groups. Rebuild the hash index and look up earlier keys again.
func TestLeafFloatGroupOrdinals(t *testing.T) {
	for _, ty := range []scalarType{scalarFloat32, scalarFloat64} {
		width := ty.classBodyWidth()
		neg := math.Copysign(0, -1)
		altNaN := math.Float64frombits(0xfff8000020000000)
		p := groupFold{types: []colType{{Scalar: ty}}, specs: []aggSpec{{plan: planCountStar}}, leafFilter: leafFilter{predicate: -1}}
		if !leafGroupKey(&p.types[0]) {
			t.Fatal("float key declined")
		}
		m := newMeter()
		var groups []laneGroup
		index := map[int64]int{}
		r := floatRegion(width, []float64{0, neg, 0, 0, math.NaN(), altNaN, math.Inf(1), math.Inf(-1)})
		r.bitmap[0] = 0x10
		l := &paxLeaf{n: 8, regions: []paxRegion{r}}
		if !p.eligible(l) || !p.prepare(l, 1, 8, nil, index, -1, m) || p.n != 5 || p.dense != nil {
			t.Fatal("missing group masks")
		}
		for i := range p.n {
			g := &p.masks[i]
			if g.count != []int{2, 1, 2, 1, 1}[i] {
				t.Fatalf("mask %d count %d", i, g.count)
			}
			g.index = i
			groups = append(groups, laneGroup{key: g.key, accs: newAccsForSpecs(p.specs, zoneRef{})})
			if !g.key.IsNull() {
				index[laneGroupKey(g.key)] = i
			}
		}
		if !math.Signbit(groups[0].key.asF64()) || !groups[1].key.IsNull() || !math.IsNaN(groups[2].key.asF64()) {
			t.Fatal("wrong first group representatives")
		}
		if err := p.accumulate(l, 1, 8, groups, m); err != nil {
			t.Fatal(err)
		}
		for batch := 0; batch < 4; batch++ {
			values := []float64{99, 0, 0, altNaN, math.Inf(1), math.Inf(-1)}
			for i := range 240 {
				values = append(values, float64(240*batch+i+1)/4)
			}
			values = append(values, neg, math.NaN(), values[6])
			r = floatRegion(width, values)
			r.bitmap[0] = 0x20
			l = &paxLeaf{n: len(values), regions: []paxRegion{r}}
			if !p.prepare(l, 1, l.n, groups, index, 1, m) || p.dense == nil || p.dense.hash == nil || p.added != 240 {
				t.Fatalf("batch %d: expected 240 new groups", batch)
			}
			for i, want := range []int{0, 1, 2, 3, 4} {
				if p.dense.ids[i] != want {
					t.Fatalf("wrong ordinal %d after promotion", i)
				}
			}
			if p.dense.ids[245] != 0 || p.dense.ids[246] != 2 || p.dense.ids[247] != p.dense.n {
				t.Fatal("repeated key acquired a second ordinal")
			}
			p.commitGroups()
			if err := p.accumulate(l, 1, l.n, groups, m); err != nil {
				t.Fatal(err)
			}
		}
		if !math.Signbit(p.dense.keyAt(0).asF64()) || !p.dense.keyAt(1).IsNull() || !math.IsNaN(p.dense.keyAt(2).asF64()) {
			t.Fatal("dense promotion changed the first representatives")
		}
		if err := p.materializeDense(&groups, func(i int) { groups[i].accs = newAccsForSpecs(p.specs, zoneRef{}) }, m); err != nil {
			t.Fatal(err)
		}
		for i, want := range []int64{10, 5, 10, 5, 5, 2, 1} {
			if got := groups[i].accs[0].count; got != want {
				t.Fatalf("group %d count %d, want %d", i, got, want)
			}
		}
	}
}

// A mask prefix must participate in each subsequent addition. A NULL-only
// group must also retain the input width when the row fold takes over.
func TestLeafFloatGroupLiveReplay(t *testing.T) {
	x := &rExpr{kind: reColumn, index: 1}
	p := groupFold{
		types: []colType{{Scalar: scalarInt32}, {Scalar: scalarFloat32}},
		specs: []aggSpec{
			{plan: planSumFloat32, operand: x},
			{plan: planAvgFloat32, operand: x},
			{plan: planCount, operand: x},
			{plan: planMin, operand: x},
			{plan: planMax, operand: x},
		},
	}
	accs := newAccsForSpecs(p.specs, zoneRef{})
	for _, a := range accs[:2] {
		a.floatSum.addNumber(1 << 24)
	}
	accs[2].count = 1
	for _, a := range accs[3:] {
		a.mergeFloatExtremum(4, 1<<24)
	}
	groups := []laneGroup{{key: IntValue(1), accs: accs}}
	r := floatRegion(4, []float64{1, -1 << 24, 0, math.Inf(1), math.Inf(-1)})
	r.bitmap[0] = 0x20
	regions := []paxRegion{{width: 4}, r}
	p.startDense(groups, regions)
	d := p.dense
	d.pending[0], d.pending[1] = IntValue(2), IntValue(3)
	p.added = 2
	p.commitGroups()
	d.selected[0] = 0xf8 << 56
	copy(d.ids[:], []int{0, 0, 1, 2, 2})
	m := newMeter()
	if err := d.accumulate(regions, 0, 5, m); err != nil {
		t.Fatal(err)
	}
	if len(d.columns) != 1 || d.columns[0].floats.stats.at(0).total.count != 3 || accs[0].floatSum.count != 1 {
		t.Fatal("expected one shared running total and an untouched row prefix")
	}
	if err := p.materializeDense(&groups, func(i int) { groups[i].accs = newAccsForSpecs(p.specs, zoneRef{}) }, m); err != nil {
		t.Fatal(err)
	}
	if accs[2].count != 3 || accs[3].cur.asF64() != -1<<24 || accs[4].cur.asF64() != 1<<24 {
		t.Fatal("lost count or extrema at replay")
	}
	for j := range 2 {
		if v, err := accs[j].finalize(nil); err != nil || v.asF64() != 0 {
			t.Fatalf("prefix rounding: %v %v", v, err)
		}
		a := groups[1].accs[j]
		if v, err := a.finalize(nil); err != nil || !v.IsNull() {
			t.Fatalf("empty group: %v %v", v, err)
		}
		for _, n := range []float64{1 << 24, 1, -1 << 24} {
			a.floatSum.addNumber(n)
		}
		if v, err := a.finalize(nil); err != nil || v.asF64() != 0 {
			t.Fatalf("replay rounding: %v %v", v, err)
		}
		if v, err := groups[2].accs[j].finalize(nil); err != nil || !math.IsNaN(v.asF64()) {
			t.Fatalf("opposing infinities: %v %v", v, err)
		}
	}
}

// COUNT binds x first, but the aggregate list requires the y overflow
// to surface first, even though the failing group is outside the LIMIT.
func TestLeafFloatGroupOverflowOrder(t *testing.T) {
	s := laneSession(t, "live-order.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY,k i32,x f32,y f64)",
		"INSERT INTO r SELECT g,g%521,CASE WHEN g%521=520 THEN '3e38'::f32 ELSE 1::f32 END,CASE WHEN g%521=520 THEN '1e308'::f64 ELSE 1::f64 END FROM generate_series(1,2084) g",
	})
	for _, tc := range []struct{ selectList, typ string }{
		{"count(x),avg(y),sum(x)", "f64"},
		{"count(y),sum(x),avg(y)", "f32"},
	} {
		_, err := queryOutcome(s, "SELECT k,"+tc.selectList+" FROM r GROUP BY k ORDER BY k LIMIT 1", nil)
		e, ok := err.(*EngineError)
		if !ok || e.Code() != "22003" || e.DataTypeName != tc.typ {
			t.Fatalf("%s: expected overflow of %s, got %#v", tc.selectList, tc.typ, err)
		}
	}
}

func TestLeafFloatGroupBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "float-groups.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, x f32, y f64, n i32, b i64)",
		"INSERT INTO r SELECT g, (CASE WHEN g%17=0 THEN NULL WHEN g<=500 THEN g%3 ELSE g%137 END)::f32, (CASE WHEN g%13=0 THEN NULL WHEN g<=500 THEN g%4 ELSE g%193 END)::f64, g%101-50, g::i64*10000000000 FROM generate_series(1,1607) AS g",
		"UPDATE r SET x = '-0', y = '-0' WHERE id = 2",
		"UPDATE r SET x = 'NaN', y = 'Infinity' WHERE id = 256 OR id = 1400",
		"UPDATE r SET x = '-Infinity', y = 'NaN' WHERE id = 257 OR id = 1401",
	})
	for _, q := range []string{
		"SELECT x,count(*),count(y),sum(n),min(n),max(n) FROM r GROUP BY x ORDER BY x",
		"SELECT y,count(*),sum(x),avg(x),min(x),max(x) FROM r WHERE n >= -25 GROUP BY y ORDER BY y",
		"SELECT x,count(*),sum(b),min(x),max(y) FROM r WHERE x IS NULL OR x > 0.1 GROUP BY x ORDER BY x",
		"SELECT y,count(*),sum(n) FROM r WHERE x >= 0.0 GROUP BY y HAVING count(*) > 1 ORDER BY y DESC LIMIT 7",
	} {
		for _, budget := range []int{1, 16384, defaultWorkMem} {
			s.setWorkMemRaw(budget)
			laneCheck(t, s, q)
		}
		laneCheckUnderBudgets(t, s, q)
		laneSweepMaxCost(t, s, q, 1735)
	}
	for _, budget := range []int{1, 16384, defaultWorkMem} {
		s.setWorkMemRaw(budget)
		out, err := queryOutcome(s, "SELECT x,count(*) FROM r WHERE x = 0.0 GROUP BY x", nil)
		if err != nil || len(out.Rows) != 1 || !math.Signbit(out.Rows[0][0].asF64()) {
			t.Fatalf("lost first zero sign at work_mem=%d: %v", budget, err)
		}
	}
}
