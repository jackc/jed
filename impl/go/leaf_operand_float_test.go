package jed

import (
	"math"
	"testing"
)

func testFloatBatch(width int) *batchColumn {
	var c batchColumn
	if width == 4 {
		c.init(layoutFloat32)
	} else {
		c.init(layoutFloat64)
	}
	return &c
}

func testFloatSlot(c *batchColumn, i int) Value {
	if c.class == layoutFloat32 {
		return Float32Value(c.f32[i])
	}
	return Float64Value(c.f64[i])
}

// Check exact slots, including zero signs, independently of the corpus's
// tolerant float rendering. Position the exceptional pair inside a vector
// and in the tail of an unaligned batch.
func TestLeafFloatOperandEdges(t *testing.T) {
	const first, rows = 5, 253
	edge := []float64{math.Copysign(0, -1), 0, 1, -1, 0.5, 2, math.SmallestNonzeroFloat32, math.SmallestNonzeroFloat64, math.MaxFloat32, math.MaxFloat64, math.Inf(-1), math.Inf(1), math.NaN()}
	for _, widths := range [][2]int{{4, 4}, {4, 8}, {8, 4}, {8, 8}} {
		w := max(widths[0], widths[1])
		p := floatOperandPair{left: newFloatOperandInput(0, w), right: newFloatOperandInput(1, w), out: testFloatBatch(w)}
		var a, b [first + rows]float64
		for i := range a {
			a[i] = float64(i-125) / 17
			b[i] = float64(i+1) / 37
		}
		for _, op := range []binaryOp{opAdd, opSub, opMul, opDiv} {
			p.op = op
			x, y := floatRegion(widths[0], a[:]), floatRegion(widths[1], b[:])
			// The same arithmetic can consume projected inputs of
			// different widths, widening only after the real load.
			left, right, dst := testFloatBatch(widths[0]), testFloatBatch(widths[1]), testFloatBatch(w)
			left.loadFixed(nil, &x, first, 0, rows)
			right.loadFixed(nil, &y, first, 0, rows)
			expr := typedExpr{op: op}
			p.left.load(&x, first, first+rows)
			p.right.load(&y, first, first+rows)
			var all [4]uint64
			selectionWords(&all, nil, rows, false)
			if !p.compute(rows, all) || expr.evalFloatPair(dst, left, right, rows, all) == nil {
				t.Fatal("finite vector declined")
			}
			for i := range rows {
				want, err := evalFloatArith(op, x.floatKey(first+i), y.floatKey(first+i), w == 4)
				if err != nil || testFloatSlot(p.out, i).num != want.num || testFloatSlot(dst, i).num != want.num {
					t.Fatalf("op %v widths %v row %d", op, widths, i)
				}
			}
			for _, i := range []int{64, rows - 1} {
				for _, u := range edge {
					for _, v := range edge {
						copy(x.body[(first+i)*x.width:], floatRegion(x.width, []float64{u}).body)
						copy(y.body[(first+i)*y.width:], floatRegion(y.width, []float64{v}).body)
						p.left.load(&x, first, first+rows)
						p.right.load(&y, first, first+rows)
						left.loadFixed(nil, &x, first+i, i, 1)
						right.loadFixed(nil, &y, first+i, i, 1)
						want, err := evalFloatArith(op, x.floatKey(first+i), y.floatKey(first+i), w == 4)
						ok := p.compute(rows, all)
						typed := expr.evalFloatPair(dst, left, right, rows, all) != nil
						if ok != (err == nil) || typed != ok || ok && (testFloatSlot(p.out, i).num != want.num || testFloatSlot(dst, i).num != want.num) {
							t.Fatalf("widths=%v op=%v row=%d x=%g y=%g accepted=%v want=%v err=%v", widths, op, i, u, v, ok, want, err)
						}
						if err != nil {
							sel := all
							bit := uint64(1) << (63 - i%64)
							sel[i/64] &^= bit
							if !p.compute(rows, sel) || expr.evalFloatPair(dst, left, right, rows, sel) == nil {
								t.Fatal("filtered trap")
							}
							p.left.nulls[i/64] |= bit
							if !p.compute(rows, all) || p.out.nulls[i/8]&(0x80>>(i%8)) == 0 {
								t.Fatal("NULL trap")
							}
						}
					}
				}
				copy(x.body[(first+i)*x.width:], floatRegion(x.width, a[first+i:first+i+1]).body)
				copy(y.body[(first+i)*y.width:], floatRegion(y.width, b[first+i:first+i+1]).body)
				left.loadFixed(nil, &x, first+i, i, 1)
				right.loadFixed(nil, &y, first+i, i, 1)
			}
		}
	}
}

func TestLeafFloatOperandPreflight(t *testing.T) {
	s := laneSession(t, "", []string{"CREATE TABLE r(a f32,b f32,x f64,y f64)"})
	db := s.engine
	stmt, err := db.parse("SELECT sum(a*b), avg(a*b), min(a*b), max(a*b), sum(x*y), sum(a*y), sum(x+b), sum(x/2.0::f64), sum(y), sum(a::f64*y), sum(x+b::f64) FROM r WHERE y>0")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := db.planSelect(stmt.Select, nil, nil, &paramTypes{})
	if err != nil {
		t.Fatal(err)
	}
	types := []colType{{Scalar: scalarFloat32}, {Scalar: scalarFloat32}, {Scalar: scalarFloat64}, {Scalar: scalarFloat64}}
	fold, ok := compileRangeFold(plan, types, nil, &evalEnv{exec: db})
	if !ok || fold.operands == nil {
		t.Fatal("did not bind")
	}
	// The explicit casts add two operators and reuse the wide inputs.
	if b := fold.operands; len(b.floatPairs) != 7 || len(b.floatSources) != 6 || len(b.slots) != 0 {
		t.Fatalf("pairs %d sources %d general %d", len(b.floatPairs), len(b.floatSources), len(b.slots))
	}
	l := &paxLeaf{n: 512}
	for j, width := range []int{4, 4, 8, 8} {
		var values [512]float64
		for i := range values {
			if j%2 == 1 {
				values[i] = 1
			}
		}
		if j%2 == 0 {
			big := float64(1 << 53)
			if width == 4 {
				big = 1 << 24
			}
			values[255], values[256], values[257], values[258] = big, 1, -big, 3
		}
		l.regions = append(l.regions, floatRegion(width, values[:]))
	}
	a := newAccsForSpecs(plan.aggSpecs, zoneRef{})
	p := fold.multi(a)
	if !p.eligible(l) {
		t.Fatal("declined")
	}
	m := newMeter()
	for _, i := range []int{0, 256} {
		if n, kept, err := p.fold(l, i, i+256, m); n != 256 || kept != 256 || err != nil {
			t.Fatalf("batch at %d declined: %v", i, err)
		}
	}
	for _, j := range []int{0, 1, 4} {
		if got := a[j].floatSum; got.total != 3 || got.count != 512 {
			t.Fatalf("reordered sum %d: %+v", j, got)
		}
	}
	if a[5].floatSum.total != 4 || *a[9].floatSum != *a[5].floatSum || *a[10].floatSum != *a[6].floatSum {
		t.Fatal("mixed product accumulated at wrong width")
	}
	before := m.Accrued
	l.regions[2] = floatRegion(8, []float64{math.MaxFloat64})
	l.regions[3] = floatRegion(8, []float64{2})
	if n, _, err := p.fold(l, 0, 1, m); n != 0 || err != nil || m.Accrued != before || a[0].floatSum.count != 512 || a[8].floatSum.count != 512 {
		t.Fatal("partial commit on overflow")
	}
}

// Neither the product nor a partial sum may cross a rounding boundary.
// The second product rounds to one. A fused addition would retain a residue.
func TestLeafFloatOperandRounding(t *testing.T) {
	for _, w := range []int{4, 8} {
		eps := math.Ldexp(1, -27)
		if w == 4 {
			eps = math.Ldexp(1, -13)
		}
		const n = 256
		var a, b [n]float64
		a[0], b[0] = -1, 1
		a[1], b[1] = 1+eps, 1-eps
		x, y := floatRegion(w, a[:]), floatRegion(w, b[:])
		p := floatOperandPair{op: opMul, left: newFloatOperandInput(0, w), right: newFloatOperandInput(1, w), out: testFloatBatch(w)}
		p.left.load(&x, 0, n)
		p.right.load(&y, 0, n)
		var selected [4]uint64
		selectionWords(&selected, nil, n, false)
		if !p.compute(n, selected) {
			t.Fatal("finite product declined")
		}
		accum := newFloatSumAcc(w == 4)
		for i := range n {
			accum.add(testFloatSlot(p.out, i))
		}
		if accum.total != 0 {
			t.Fatalf("width %d residual %g", w, accum.total)
		}
	}
}

func TestLeafFloatOperandBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "float_operands.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k i32, p i32, a f32, b f32, x f64, y f64, s text)",
		"INSERT INTO r SELECT g,g%113,g%23,CASE WHEN g%11=0 THEN NULL ELSE (g%31-15)::f32 END,(g%7-3)::f32,CASE WHEN g%17=0 THEN NULL ELSE (g%53-26)::f64 END,(g%13-6)::f64,CASE WHEN g%3=0 THEN 'West' ELSE 'East' END FROM generate_series(1,2053) AS g",
	})
	for _, sql := range []string{
		"SELECT sum(a*b),avg(a*b),min(x/y),max(x/y),count(b/y),sum(p*k),sum(x),max(y) FROM r WHERE y<>0",
		"SELECT sum(a+b),avg(a-b),min(x*2.0::f64),max(2.0::f32*b),count(a/x) FROM r WHERE x<>0",
		"SELECT sum(a*b),sum(x*y),sum(CASE WHEN b=0 THEN 0::f32 ELSE a/b END) FROM r WHERE b<0 OR p>5",
		"SELECT s, sum(a*b),avg(a*y),min(x-b),max(x+y) FROM r GROUP BY s ORDER BY s",
		"SELECT k, count(*),sum(a/b),avg(x*y),min(x/y),max(y/a) FROM r WHERE b<>0 AND y<>0 AND a<>0 GROUP BY k ORDER BY k",
		"SELECT k%4,avg(a*b),sum(a*b),sum(x+y) FROM r WHERE x>0 GROUP BY k%4 ORDER BY 1",
		"SELECT k%4,s,sum(x*y),max(a-x),count(x/b) FROM r WHERE b<>0 GROUP BY k%4,s ORDER BY 1,2",
	} {
		for _, budget := range []int{1, 16384, defaultWorkMem} {
			s.setWorkMemRaw(budget)
			laneCheck(t, s, sql)
		}
		laneCheckUnderBudgets(t, s, sql)
		laneSweepMaxCost(t, s, sql, 9001)
	}
	for _, sql := range []string{
		"SELECT sum(x/y),max(a*b) FROM r WHERE 1/(id-1901)>-1",
		"SELECT k%4,sum(x*1e308::f64),min(a/b) FROM r GROUP BY k%4",
		"SELECT sum(a*b),max(x/y) FROM r WHERE id>1500",
	} {
		laneMatchesRowPath(t, s, sql, "float operand error order")
		laneSweepLifetime(t, s, sql, 7103)
	}
}
