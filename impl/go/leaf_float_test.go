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
	p := newMultiFold(plan.aggSpecs, a, types, fold.leafFilter)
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
		n, _, err := p.fold(l.regions, span[0], span[1], m)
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
