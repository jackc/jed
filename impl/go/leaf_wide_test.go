package jed

import (
	"encoding/binary"
	"math"
	"testing"
)

// Check every tail and offset width against signed comparisons. The two
// exceptions have zero placeholders, including one at a batch boundary.
func TestLeafWideWords(t *testing.T) {
	const size = 263
	for _, w := range []int{0, 1, 2, 4, 8} {
		r := paxRegion{exc: &paxExceptions{}, width: 8, bitmap: make([]byte, (size+7)/8)}
		if w == 8 {
			r.body = make([]byte, 8*size)
		} else {
			r.isFOR, r.forBW, r.forBase = true, uint8(w), 1<<63+1<<34-8
			r.packed = make([]byte, w*size)
			r.exc.rows = []byte{0, 64, 1, 0}
			r.exc.bodies = binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, 0), math.MaxUint64)
		}
		var signed [size]int64
		for i := range signed {
			x := uint64(i) * 0x9e3779b97f4a7c15
			if w < 8 {
				x &= uint64(1)<<(8*w) - 1
				if i == 64 || i == 256 {
					x = 0
				}
				for j := range w {
					r.packed[w*i+j] = byte(x >> (8 * (w - 1 - j)))
				}
				x += r.forBase
			}
			if i == 64 {
				x = 0
			}
			if i == 256 {
				x = math.MaxUint64
			}
			if w == 8 {
				binary.BigEndian.PutUint64(r.body[8*i:], x)
			}
			signed[i] = int64(x ^ 1<<63)
		}
		if !r.canFoldInteger() {
			t.Fatalf("rejected width %d", w)
		}
		for n := 1; n <= 256; n++ {
			first := size - n
			var words [256]uint64
			r.unpack64(first, size, &words)
			for i, v := range signed[first:] {
				if int64(words[i]^1<<63) != v {
					t.Fatalf("width %d length %d at %d: %x for %d", w, n, i, words[i], v)
				}
			}
			for _, k := range []int64{math.MinInt64, -1, 0, 1 << 34, signed[first], math.MaxInt64} {
				for _, op := range []binaryOp{opEq, opNe, opLt, opLe, opGt, opGe} {
					f, ok := integerPredicate(op, k, 8)
					if !ok {
						if op == opLt && k == math.MinInt64 || op == opGt && k == math.MaxInt64 {
							continue
						}
						t.Fatal("unexpected decline")
					}
					var got, want [32]byte
					r.matchInteger(first, n, f, &got)
					lo, hi := uint64(math.MaxUint64), uint64(0)
					count := 0
					for i, v := range signed[first:] {
						if op == opEq && v == k || op == opNe && v != k || op == opLt && v < k || op == opLe && v <= k || op == opGt && v > k || op == opGe && v >= k {
							count++
							want[i/8] |= 0x80 >> (i % 8)
							lo, hi = min(lo, words[i]), max(hi, words[i])
						}
					}
					a, b := wideExtrema(words[:n], &got, count)
					if got != want || a != lo || b != hi {
						t.Fatalf("width %d length %d op %v k=%d: %x [%x,%x] want %x [%x,%x]", w, n, op, k, got, a, b, want, lo, hi)
					}
				}
			}
		}
		if w > 0 && w < 8 {
			r.forBase = math.MaxUint64
			if r.canFoldInteger() {
				t.Fatalf("accepted wrapping offsets of width %d", w)
			}
		}
	}
}

func TestLeafWideBinding(t *testing.T) {
	types := []colType{{Scalar: scalarInt64}, {Scalar: scalarInt32}}
	v := &rExpr{kind: reColumn}
	filter := &rExpr{kind: reCompare, op: opNe, lhs: v, rhs: &rExpr{kind: reConstInt, cInt: 1 << 32}}
	plan := &selectPlan{filter: filter, relMasks: [][]bool{{true, true}}, aggSpecs: []aggSpec{
		{plan: planCountStar},
		{plan: planSumDecimal, operand: v},
		{plan: planMin, operand: v},
		{plan: planMax, operand: v},
		{plan: planSumInt, operand: &rExpr{kind: reColumn, index: 1}},
	}}
	fold, ok := compileRangeFold(plan, types, nil, nil)
	if !ok || fold.selection.mode != leafMulti || fold.decimalGrowth != 10*memoryDecimalGroup || fold.logic == nil {
		t.Fatal("missing wide fold")
	}
	values := []int64{math.MaxInt64, math.MaxInt64, 1 << 32, math.MinInt64, 0, -1}
	r := paxRegion{width: 8, bitmap: []byte{0x08}}
	for _, x := range values {
		r.body = binary.BigEndian.AppendUint64(r.body, uint64(x)^1<<63)
	}
	l := &paxLeaf{n: len(values), regions: []paxRegion{r, {width: 4, bitmap: []byte{0}, isFOR: true, forBase: 1<<31 + 1}}}
	a := newAccsForSpecs(plan.aggSpecs, zoneRef{})
	p := fold.multi(a)
	if p.producer == nil || !p.eligible(l) {
		t.Fatal("declined plain and constant regions")
	}
	m := newMeter()
	n, kept, err := p.fold(l, 0, l.n, m)
	if err != nil || n != len(values) || kept != 4 || a[0].count != 4 || a[2].cur.num != math.MinInt64 || a[3].cur.num != math.MaxInt64 || a[4].sumInt != 4 {
		t.Fatalf("mixed fold: rows=%d kept=%d err=%v", n, kept, err)
	}
	ref := &acc{plan: planSumDecimal}
	meter := newMeter()
	meter.Charge(int64(n) * operatorCost(opNe.catalogName()))
	for _, i := range []int{0, 1, 3, 5} {
		if err := ref.fold(IntValue(values[i]), meter); err != nil {
			t.Fatal(err)
		}
	}
	if a[1].sumDec.decimal().Cmp(ref.sumDec.decimal()) != 0 || m.Accrued != meter.Accrued {
		t.Fatalf("sum %v cost %d, want %v cost %d", a[1].sumDec, m.Accrued, ref.sumDec, meter.Accrued)
	}
}

func TestLeafWideBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "wide.jed", []string{
		"CREATE TABLE r (id i64 PRIMARY KEY, k i64, v i64, n i32, d i64)",
		"INSERT INTO r SELECT g, CASE WHEN g%11=0 THEN NULL WHEN g<=600 THEN 0 ELSE (g%64-32)::i64*4294967296 END, CASE WHEN g%3=0 THEN NULL ELSE g::i64*10000000000 END, g-1000, 4294967296+g%53 FROM generate_series(1,2001) AS g",
		"UPDATE r SET v = 9223372036854775807 WHERE id = 256",
		"UPDATE r SET v = -9223372036854775808 WHERE id = 257",
	})
	for _, q := range []string{
		"SELECT count(*),sum(v),min(v),max(v),sum(n),min(d) FROM r WHERE v <> 10000000000 OR n < 0",
		"SELECT k,count(*),min(v),max(d),sum(n) FROM r GROUP BY k ORDER BY k",
		"SELECT d,count(v),min(v),max(k) FROM r WHERE k IS NULL OR v > 20000000000 GROUP BY d ORDER BY d",
		"SELECT k,count(*),sum(v),min(v),max(v),sum(n) FROM r GROUP BY k ORDER BY k",
		"SELECT id,v FROM r WHERE k IS NULL OR d >= 4294967300 ORDER BY v DESC NULLS LAST, id LIMIT 11 OFFSET 17",
		"SELECT id,k FROM r WHERE k <> 4294967296 ORDER BY id DESC LIMIT 11 OFFSET 17",
	} {
		for _, budget := range []int{1, 16384, defaultWorkMem} {
			s.setWorkMemRaw(budget)
			laneCheck(t, s, q)
		}
		laneCheckUnderBudgets(t, s, q)
		laneSweepMaxCost(t, s, q, 1753)
	}
}
