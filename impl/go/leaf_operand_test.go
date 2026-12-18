package jed

import (
	"encoding/binary"
	"math"
	"testing"
)

// Use separately resolved aggregate calls to verify that a real query binds
// one product, keeps the original plan intact and charges all four uses.
func TestLeafMultiOperandPreflight(t *testing.T) {
	s := laneSession(t, "", []string{"CREATE TABLE r (p i32, q i32)"})
	db := s.engine
	stmt, err := db.parse("SELECT count(p*q), sum(p*q), min(p*q), max(p*q), sum(q) FROM r WHERE q>0")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := db.planSelect(stmt.Select, nil, nil, &paramTypes{})
	if err != nil {
		t.Fatal(err)
	}
	types := []colType{{Scalar: scalarInt32}, {Scalar: scalarInt32}}
	fold, ok := compileRangeFold(plan, types, nil, &evalEnv{exec: db})
	if !ok || fold.operands == nil || len(fold.operands.pairs) != 1 || len(fold.operands.batch.columns) != 1 || plan.aggSpecs[0].operand.kind != reArith {
		t.Fatal("expected a single shared SIMD product and an unchanged SQL plan")
	}
	l := &paxLeaf{n: 263, regions: make([]paxRegion, 2)}
	for c := range l.regions {
		r := &l.regions[c]
		r.width = 4
		r.bitmap = make([]byte, (l.n+7)/8)
		for i := 0; i < l.n; i++ {
			n := int32(c + 2)
			if i == 10 && c == 1 {
				n = -2
			}
			if (i == 10 || i == 11) && c == 0 {
				n = math.MaxInt32
			}
			r.body = binary.BigEndian.AppendUint32(r.body, uint32(n)^1<<31)
		}
	}
	l.regions[0].bitmap[1] = 0x10 // row 11 NULL, row 10 rejected
	a := newAccsForSpecs(plan.aggSpecs, zoneRef{})
	p := fold.multi(a)
	if !p.eligible(l) {
		t.Fatal("declined")
	}
	want := 256*operatorCost(opGt.catalogName()) + 255*4*operatorCost(opMul.catalogName())
	m := newMeterWithLimit(want)
	if n, _, err := p.fold(l, 7, 263, m); n != 0 || err != nil || m.Accrued != 0 || a[0].count != 0 || a[4].seen {
		t.Fatal("partial publication at cost ceiling")
	}
	m = newMeter()
	l.regions[0].bitmap[1] = 0
	if n, _, err := p.fold(l, 7, 263, m); n != 0 || err != nil || m.Accrued != 0 || a[0].count != 0 || a[4].seen {
		t.Fatal("partial publication on overflow")
	}
	l.regions[0].bitmap[1] = 0x10
	if n, kept, err := p.fold(l, 7, 263, m); n != 256 || kept != 255 || err != nil || m.Accrued != want || a[0].count != 254 || a[1].sumInt != 254*6 || a[4].sumInt != 255*3 {
		t.Fatalf("rows=%d kept=%d err=%v charge=%d want=%d count=%d sums=%d,%d", n, kept, err, m.Accrued, want, a[0].count, a[1].sumInt, a[4].sumInt)
	}
}

func TestLeafMultiOperandBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "operands.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, p i32, q i32, k i16, b i64, x f32, y f64, s text)",
		"INSERT INTO r SELECT g, CASE WHEN g%23=0 THEN NULL ELSE g%201-100 END, CASE WHEN g%11=0 THEN NULL ELSE g%15-7 END,(g%7)::i16,(g%41-20)::i64*10000000000,(g%9-4)::f32,(g%11-5)::f64,CASE WHEN g%3=0 THEN 'West' ELSE 'East' END FROM generate_series(1,1800) AS g",
	})
	for _, q := range []string{
		"SELECT count(*), count(p*q), sum(p*q), min(p*q), max(p*q), sum(p+q), min(p-q), sum(p) FROM r WHERE p>0 OR q<0",
		"SELECT sum(p*q),sum(q),min(k+k),max(k+k),sum(k+k) FROM r WHERE q>0",
		"SELECT count(p/q),sum(p/q),min(p/q),max(p/q),sum(coalesce(p,0)+q) FROM r WHERE q<>0",
		"SELECT sum(CASE WHEN q=0 THEN 0 ELSE p/q END),count(p*q),avg(x*x),sum(y*y),min(x*x),max(x*x) FROM r",
		"SELECT k, count(*),sum(p*q),sum(q),min(p-q),max(p+q) FROM r WHERE id>257 GROUP BY k ORDER BY k",
		"SELECT p, count(*),sum(p*q),sum(b+b),min(b+b),max(b+b) FROM r GROUP BY p ORDER BY p",
		"SELECT p,count(x*x),count(y*y),sum(k+k),min(k+k),max(k+k),count(b+b) FROM r GROUP BY p ORDER BY p",
		"SELECT s,count(s),sum(p*q),sum(y*y),max(x*x),min(q) FROM r GROUP BY s ORDER BY s",
		"SELECT lower(s),p%5,count(*),sum(p*q),sum(q),max(p*q) FROM r WHERE p>0 GROUP BY lower(s),p%5 HAVING count(*)>2 ORDER BY 1,2",
	} {
		for _, budget := range []int{1, 16384, defaultWorkMem} {
			s.setWorkMemRaw(budget)
			laneCheck(t, s, q)
		}
		laneCheckUnderBudgets(t, s, q)
		laneSweepMaxCost(t, s, q, 15739)
	}
	for _, q := range []string{
		"SELECT sum(1/q),sum(p*q) FROM r WHERE 10/(id-1700)>-1",
		"SELECT sum(2147483647+p),min(q) FROM r GROUP BY k",
		"SELECT sum(p*q),sum(p/q) FROM r GROUP BY 10/(p-90)",
	} {
		laneMatchesRowPath(t, s, q, "operand error order")
		laneSweepLifetime(t, s, q, 19127)
	}
}

// Place the exceptional lane after complete vectors and before a short tail.
// Compare with the exact evaluator at both signed endpoints and around the
// multiplication bound, including overflow hidden by WHERE.
func TestLeafMultiOperandEdges(t *testing.T) {
	left, right := &operandInput32{col: 0}, &operandInput32{col: 1}
	regions := []paxRegion{{bitmap: make([]byte, 32)}, {bitmap: make([]byte, 32)}}
	var out batchColumn
	out.init(layoutInt32)
	const rows = 253
	for i := range rows {
		left.words[i] = uint32(i) ^ 1<<31
		right.words[i] = uint32(2*i) ^ 1<<31
	}
	for _, op := range []binaryOp{opAdd, opSub, opMul} {
		pair := operandPair32{op: op, left: left, right: right, out: &out}
		for _, x := range []int64{math.MinInt32, -46341, -46340, 0, 46340, 46341, math.MaxInt32} {
			for _, y := range []int64{-46341, -1, 0, 1, 46341} {
				want, err := evalArith(op, x, y, scalarInt32)
				for _, i := range []int{63, 64, 126, rows - 1} {
					oldA, oldB := left.words[i], right.words[i]
					left.words[i], right.words[i] = uint32(x)^1<<31, uint32(y)^1<<31
					var selected [4]uint64
					selectionWords(&selected, nil, rows, false)
					ok := pair.compute(regions, 0, rows, selected)
					if ok != (err == nil) || ok && out.i32[i] != int32(want.num) {
						t.Fatalf("op %v slot %d inputs %d,%d accepted=%v want %v,%v", op, i, x, y, ok, want, err)
					}
					selected[i/64] &^= uint64(1) << (63 - i%64)
					if !pair.compute(regions, 0, rows, selected) {
						t.Fatal("filtered overflow rejected")
					}
					left.words[i], right.words[i] = oldA, oldB
				}
			}
		}
	}
}
