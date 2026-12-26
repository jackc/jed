package jed

import (
	"encoding/binary"
	"math/rand"
	"testing"
)

// Check both the physical selection and the exact number of operator
// charges against evalFilter, including unaligned page starts and tails.
func TestLeafLogic(t *testing.T) {
	const size = 263
	rng := rand.New(rand.NewSource(782))
	types := []colType{{Scalar: scalarInt32}, {Scalar: scalarInt32}, {Scalar: scalarText}, {Scalar: scalarText}}
	regions := []paxRegion{
		{width: 4, bitmap: make([]byte, 33), body: make([]byte, 4*size)},
		{width: 4, bitmap: make([]byte, 33), isFOR: true, forBW: 1, forBase: 1<<31 - 5, packed: make([]byte, size)},
	}
	// Both a dictionary and plain spans, including an empty payload,
	// a NULL (no span), embedded zeros and multibyte code points.
	values := []Value{NullValue(), TextValue(""), TextValue("áß"), TextValue("a\x00b"), TextValue("東京!")}
	var dict, plain paxRegion
	appendValue := func(r *paxRegion, v Value) {
		if !v.IsNull() {
			r.body = append(r.body, tagInlineBare)
			r.body = append(r.body, v.str()...)
		}
		r.packed = binary.BigEndian.AppendUint16(r.packed, uint16(len(r.body)))
	}
	for _, v := range values {
		appendValue(&dict, v)
	}
	var rows [size]storedRow
	for i := range rows {
		rows[i] = make(storedRow, len(types))
		for c := range regions {
			v := rng.Intn(11) - 5
			if c == 0 {
				binary.BigEndian.PutUint32(regions[c].body[4*i:], uint32(v)^1<<31)
			} else {
				regions[c].packed[i] = byte(v + 5)
			}
			rows[i][c] = IntValue(int64(v))
			if rng.Intn(3) == 0 {
				regions[c].bitmap[i/8] |= 0x80 >> (i % 8)
				rows[i][c] = NullValue()
			}
		}
		code := rng.Intn(len(values))
		dict.codes = append(dict.codes, byte(code))
		rows[i][2], rows[i][3] = values[code], values[rng.Intn(len(values))]
		appendValue(&plain, rows[i][3])
	}
	regions = append(regions, dict, plain)
	ops := []binaryOp{opEq, opNe, opGe, opGt, opLe, opLt}
	var expr func(int) *rExpr
	expr = func(depth int) *rExpr {
		if depth > 0 {
			switch rng.Intn(6) {
			case 0, 1:
				return &rExpr{kind: reAnd, lhs: expr(depth - 1), rhs: expr(depth - 1)}
			case 2, 3:
				return &rExpr{kind: reOr, lhs: expr(depth - 1), rhs: expr(depth - 1)}
			case 4:
				return &rExpr{kind: reNot, operand: expr(depth - 1)}
			}
		}
		col := &rExpr{kind: reColumn, index: rng.Intn(len(types))}
		if rng.Intn(4) == 0 {
			return &rExpr{kind: reIsNull, operand: col, negated: rng.Intn(2) == 0}
		}
		if col.index >= 2 {
			if rng.Intn(3) == 0 {
				patterns := []string{"%", "東%", "東京!%%", "a\x00%", "á%", "missing%"}
				return &rExpr{kind: reLike, lhs: col, negated: rng.Intn(2) == 0, rhs: &rExpr{kind: reConstText, cText: patterns[rng.Intn(len(patterns))]}}
			}
			k := values[1+rng.Intn(len(values)-1)]
			e := &rExpr{kind: reCompare, lhs: col, op: ops[rng.Intn(len(ops))], rhs: &rExpr{kind: reConstText, cText: k.str()}}
			if rng.Intn(2) == 0 {
				e.lhs, e.rhs = e.rhs, e.lhs
			}
			return e
		}
		return &rExpr{kind: reCompare, lhs: col, op: ops[rng.Intn(len(ops))], rhs: &rExpr{kind: reConstInt, cInt: int64(rng.Intn(13) - 6)}}
	}
	check := func(n int, e *rExpr, pair bool) {
		t.Helper()
		var bound int64
		p := new(typedExpressions).predicate(e, types, []bool{true, true, true, true}, nil, true, &bound)
		if p == nil || !p.bind(&paxLeaf{regions: regions, dw: 2}) {
			t.Fatalf("rejected filter at length %d", n)
		}
		if pair && (p.bytes == nil || p.bytes.second == nil) {
			t.Fatal("ordered comparisons did not share a span")
		}
		first := size - n
		var got, want [32]byte
		plan := leafFilter{logic: p}
		count, charge, ok := plan.selectRows(&paxLeaf{regions: regions}, first, n, &got)
		if !ok {
			t.Fatal("declined total predicate")
		}
		m := newMeter()
		kept := 0
		for i, row := range rows[first:] {
			pass, err := e.evalFilter(row, nil, m)
			if err != nil {
				t.Fatal(err)
			}
			if pass {
				kept++
				want[i/8] |= 0x80 >> (i % 8)
			}
		}
		if got != want || count != kept || charge != m.Accrued || charge > int64(n)*bound {
			t.Fatalf("length %d got %d/%x cost %d, want %d/%x cost %d (bound %d)", n, count, got, charge, kept, want, m.Accrued, bound)
		}
	}
	for n := 1; n <= 256; n++ {
		check(n, expr(4), false)
	}
	// Both directory and dictionary readers must charge just the reached
	// comparisons, including different character limits and reversed keys.
	for _, c := range []int{2, 3} {
		col := &rExpr{kind: reColumn, index: c}
		lo := &rExpr{kind: reCompare, lhs: &rExpr{kind: reConstText, cText: "a\x00"}, op: opLe, rhs: col}
		hi := &rExpr{kind: reCompare, lhs: col, op: opLt, rhs: &rExpr{kind: reConstText, cText: "東京!"}}
		for _, n := range []int{1, 31, 64, 127, 129, 255, 256} {
			check(n, &rExpr{kind: reAnd, lhs: lo, rhs: hi}, true)
			check(n, &rExpr{kind: reAnd, lhs: hi, rhs: lo}, true)
		}
	}
}

func TestLeafLogicCeilings(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "logic.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k i32, v i32, w i32)",
		"INSERT INTO r SELECT g, CASE WHEN g%7 = 0 THEN NULL ELSE g%97 END, CASE WHEN g%3 = 0 THEN NULL ELSE g-2000 END, CASE WHEN g%5 = 0 THEN NULL ELSE (g-2000)*1000000 END FROM generate_series(1,4001) AS g",
		"UPDATE r SET k = 2000000000 WHERE id = 256",
		"UPDATE r SET v = -2000000000 WHERE id = 257",
	})
	for _, sql := range []string{
		"SELECT count(*) FROM r WHERE k > 20 AND k < 80",
		"SELECT sum(v), max(v) FROM r WHERE (k IS NULL OR k >= 40) AND (v < 100 OR w IS NOT NULL)",
		"SELECT sum(w), count(*), max(v), min(k) FROM r WHERE NOT (k = 0 AND w >= 0) OR v = 2",
		"SELECT count(k), sum(w) FROM r WHERE k = 0 OR 100 / k > 1",
		"SELECT count(*) FROM r WHERE w IS NULL",
	} {
		laneSweepMaxCost(t, s, sql, 1523)
	}
	laneSweepLifetime(t, s, "SELECT count(*), sum(k), min(v), max(w) FROM r WHERE k <> 20 AND (v > 0 OR w IS NULL)", 2789)
}
