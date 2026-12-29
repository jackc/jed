package jed

import (
	"encoding/binary"
	"math"
	"testing"
)

// The parameter is rebound on each execution. Compare both sides of
// the multiplier's precomputed interval with scalar overflow checks,
// including the last slot of a full word and a sparse tail.
func TestLeafTypedFixedInteger(t *testing.T) {
	for _, ty := range []scalarType{scalarInt16, scalarInt32, scalarInt64} {
		types := []colType{{Scalar: ty}}
		arg := &rExpr{kind: reCast, result: ty, operand: &rExpr{kind: reParam}}
		column := &rExpr{kind: reColumn}
		expr := &rExpr{kind: reArith, op: opMul, result: ty, lhs: arg, rhs: column}
		for _, k := range []int64{ty.Min(), -79, -2, -1, 0, 1, 3, 89, ty.Max()} {
			var p typedExpressions
			x := p.bind(expr, types, &evalEnv{params: []Value{IntValue(k)}})
			if x == nil || x.multiplier == nil || x.multiplier.factor != k ||
				x.cost != costs.OperatorEval+operatorCost(opMul.catalogName()) {
				t.Fatalf("failed to bind checked product by %d at width %v", k, ty)
			}
			c := &p.batch.columns[x.left.slot]
			lo := x.multiplier.low
			hi := lo + int64(x.multiplier.span)
			for _, n := range []int64{ty.Min(), lo - 1, lo, 0, hi, hi + 1, ty.Max()} {
				if !ty.InRange(n) {
					continue
				}
				want, err := checkedInteger(opMul, n, k, ty)
				for _, i := range []int{63, 67} {
					c.put(i, IntValue(n))
					var mask [4]uint64
					selectionWords(&mask, nil, 68, false)
					got := x.eval(&p.batch, &mask)
					if (got == nil) != (err != nil) || got != nil && got.integer(i) != want {
						t.Fatalf("%d * %d at width %v, slot %d: expected %d, %v", n, k, ty, i, want, err)
					}
					mask[i/64] &^= uint64(1) << (63 - i%64)
					if x.eval(&p.batch, &mask) == nil {
						t.Fatal("rejected row raised overflow")
					}
					c.put(i, NullValue())
					selectionWords(&mask, nil, 68, false)
					if out := x.eval(&p.batch, &mask); out == nil || !out.missing(i) {
						t.Fatal("lost NULL or evaluated its stale payload")
					}
					c.nulls[i/8] = 0
					c.put(i, IntValue(0))
				}
			}
		}
	}
}

// The fixed operands sit below arithmetic nodes after resolution.
// Check that both casts are hoisted and charged on each selected row.
func TestLeafTypedFixedCast(t *testing.T) {
	s := laneSession(t, "", []string{"CREATE TABLE r (p i32)"})
	db := s.engine
	stmt, err := db.parse("SELECT count((p*37::i64)%11::i64) FROM r")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := db.planSelect(stmt.Select, nil, nil, &paramTypes{})
	if err != nil {
		t.Fatal(err)
	}
	fold, ok := compileRangeFold(plan, []colType{{Scalar: scalarInt32}}, nil, &evalEnv{exec: db})
	if !ok || fold.operands == nil || len(fold.operands.roots) != 1 {
		t.Fatal("expected a typed operand")
	}
	x := fold.operands.roots[0].expr
	if x.divisor != 11 || x.left.multiplier == nil || x.left.multiplier.factor != 37 {
		t.Fatal("did not bind both integer constants")
	}
	want := 2*costs.OperatorEval + operatorCost(opMul.catalogName()) + operatorCost(opMod.catalogName())
	if fold.operands.charge != want {
		t.Fatalf("charge per input %d, want %d", fold.operands.charge, want)
	}
}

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

// The second key member straddles the shared prefix. Its direct and
// computed users must see the same unaligned window and selection.
func TestLeafMultiOperandKey(t *testing.T) {
	s := laneSession(t, "", []string{"CREATE TABLE r (k i16, id i32, a text, PRIMARY KEY(k,id))"})
	db := s.engine
	stmt, err := db.parse("SELECT sum(id),sum(id+1),count(id) FROM r WHERE a||''=a")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := db.planSelect(stmt.Select, nil, nil, &paramTypes{})
	if err != nil {
		t.Fatal(err)
	}
	types := markKeyColumns([]colType{{Scalar: scalarInt16}, {Scalar: scalarInt32}, {Scalar: scalarText}}, []int{0, 1})
	f, ok := compileRangeFold(plan, types, []int{2}, &evalEnv{exec: db})
	if !ok || f.native == nil || f.operands == nil || f.operands.formulas == nil ||
		len(f.operands.formulas.inputs) != 1 || f.operands.column(1) == nil || plan.aggSpecs[0].operand.index != 1 {
		t.Fatal("expected a typed predicate and a shared key input")
	}
	l := &paxLeaf{n: 269, keyLen: 6, keyPrefix: []byte{0x80, 1, 0x80, 0}, dw: 4, regions: make([]paxRegion, 3)}
	l.regions[0] = paxRegion{width: 2, elided: true}
	l.regions[1] = paxRegion{width: 4, elided: true, keyAt: 2}
	r := &l.regions[2]
	r.body = append([]byte{tagInlineBare}, "東京"...)
	r.packed = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 0), uint32(len(r.body)))
	const first = 13
	var sum, kept int64
	for i := range l.n {
		l.keyBlob = binary.BigEndian.AppendUint16(l.keyBlob, uint16(i))
		r.codes = append(r.codes, byte(i%2))
		if i >= first && i%2 != 0 {
			sum += int64(i)
			kept++
		}
	}
	accs := newAccsForSpecs(plan.aggSpecs, zoneRef{})
	p := f.multi(accs)
	if !p.eligible(l) {
		t.Fatal("declined packed key")
	}
	n, got, err := p.fold(l, first, l.n, newMeter())
	if err != nil || n != l.n-first || int64(got) != kept || accs[0].sumInt != sum ||
		accs[1].sumInt != sum+kept || accs[2].count != kept {
		t.Fatalf("rows=%d kept=%d sums=%d,%d count=%d err=%v", n, got, accs[0].sumInt, accs[1].sumInt, accs[2].count, err)
	}
	l.regions[1].width = 2
	if p.eligible(l) {
		t.Fatal("accepted mismatched key width")
	}
}

func TestLeafMultiOperandKeyReplay(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "key-inputs.jed", []string{
		"CREATE TABLE r (a i16, b i64, k i32, s text, PRIMARY KEY(a,b))",
		"INSERT INTO r SELECT (g%7-3)::i16,(g-701)::i64*10000000000,g%41,CASE WHEN g%5=0 THEN NULL ELSE '東京' END FROM generate_series(1,1409) g",
	})
	for _, sql := range []string{
		"SELECT count(a),sum(a),min(a),max(a),sum(b),min(b),max(b),avg(b) FROM r WHERE s||''=s",
		"SELECT k,sum(a),count(b),sum(b),min(b),max(b) FROM r WHERE s||''=s GROUP BY k ORDER BY k",
		"SELECT count(a),sum(b),min(a),max(b) FROM r WHERE s||''='missing'",
	} {
		laneCheck(t, s, sql)
		laneCheckUnderBudgets(t, s, sql)
		laneSweepLifetime(t, s, sql, 18097)
	}
}

func TestLeafMultiOperandBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "operands.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, p i32, q i32, k i16, b i64, x f32, y f64, s text)",
		"INSERT INTO r SELECT g, CASE WHEN g%23=0 THEN NULL ELSE g%201-100 END, CASE WHEN g%11=0 THEN NULL ELSE g%15-7 END,(g%7)::i16,(g%41-20)::i64*10000000000,(g%9-4)::f32,(g%11-5)::f64,CASE WHEN g%3=0 THEN 'West' ELSE 'East' END FROM generate_series(1,1800) AS g",
	})
	for _, q := range []string{
		"SELECT count(*),sum(id),min(id),max(id) FROM r WHERE s||''=s",
		"SELECT k,sum(id),sum(id+q),avg(id) FROM r WHERE lower(s) LIKE 'w%' GROUP BY k ORDER BY k",
		"SELECT p,count(id),sum(id),min(id),max(id) FROM r WHERE s||''='East' GROUP BY p ORDER BY p",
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
		"SELECT sum(id),sum(id/q) FROM r WHERE s||''=s",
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
