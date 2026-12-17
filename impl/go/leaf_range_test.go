package jed

import (
	"encoding/binary"
	"math"
	"math/rand"
	"testing"
)

func rangePredicate32(op binaryOp, k uint32) (rangeFold32, bool) {
	t, ok := integerPredicate(op, int64(k)-1<<31, false)
	return t.narrow(), ok
}

// Use the ordinary signed comparisons as the reference. Exercise all tail
// lengths, the sign flip, inclusive endpoints and the wrapping <> interval.
func TestLeafRange32(t *testing.T) {
	rng := rand.New(rand.NewSource(77))
	var input [256]int32
	body := make([]byte, 1+4*len(input))[1:]
	for i := range input {
		input[i] = int32(rng.Uint32())
	}
	copy(input[:], []int32{math.MinInt32, -1, 0, 1, math.MaxInt32})
	for i, v := range input {
		binary.BigEndian.PutUint32(body[i*4:], uint32(v)^1<<31)
	}
	for _, k := range input[:6] {
		for _, op := range []binaryOp{opEq, opNe, opLt, opLe, opGt, opGe} {
			f, ok := rangePredicate32(op, uint32(k)^1<<31)
			if !ok {
				if op == opLt && k == math.MinInt32 || op == opGt && k == math.MaxInt32 {
					continue // empty intervals use ordinary evaluation
				}
				t.Fatalf("rejected op %v, k=%d", op, k)
			}
			var count int
			var sum int64
			for i, v := range input {
				if op == opEq && v == k || op == opNe && v != k ||
					op == opLt && v < k || op == opLe && v <= k ||
					op == opGt && v > k || op == opGe && v >= k {
					count++
					sum += int64(v)
				}
				end := 4 * (i + 1)
				for _, wantSum := range []bool{false, true} {
					f.sum = wantSum
					n, total := leafRange32(body[:end:end], f)
					if n != count || f.sum && total != sum || !f.sum && total != 0 {
						t.Fatalf("op %v, k=%d, sum=%v, length %d: got (%d,%d), count=%d sum=%d", op, k, f.sum, i+1, n, total, count, sum)
					}
				}
			}
		}
	}
}

// A prefix can overflow even when the net change is zero. No accumulator
// or charge may advance before the ordinary callback replays the batch.
func TestLeafRange32OverflowFallback(t *testing.T) {
	f := rangeFold32{sum: true, filtered: true, span: math.MaxUint32, charge: costs.OperatorEval}
	for _, initial := range []int64{math.MaxInt64, math.MinInt64} {
		var body [8]byte
		x := int32(1)
		if initial < 0 {
			x = -1
		}
		binary.BigEndian.PutUint32(body[:], uint32(x)^1<<31)
		binary.BigEndian.PutUint32(body[4:], uint32(-x)^1<<31)
		count := &acc{plan: planCountStar, count: 13}
		sum := &acc{plan: planSumInt, sumInt: initial, seen: true}
		m := newMeter()
		run := leafRun32{body: body[:], width: 4, n: 2}
		if n, ok := f.fold(&run, nil, 0, []*acc{count, sum}, m); ok || n != 0 || count.count != 13 || sum.sumInt != initial || m.Accrued != 0 {
			t.Fatal("unsafe batch advanced before fallback")
		}
		if err := sum.fold(IntValue(int64(x)), m); err == nil {
			t.Fatal("expected overflow on the first scalar addition")
		}
	}
}

func TestLeafRange32Ceilings(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "ranges.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, v i32)",
		"INSERT INTO r SELECT g, (g - 1000) * 1000000 FROM generate_series(1, 2001) AS g",
		"INSERT INTO r VALUES (2002, NULL), (2003, 2147483647)",
	})
	for _, sql := range []string{
		"SELECT count(*), count(*) FROM r",
		"SELECT count(v) FROM r",
		"SELECT sum(v) FROM r",
		"SELECT count(*), count(v), sum(v), sum(v) FROM r",
		"SELECT count(id), sum(v) FROM r",
		"SELECT count(*) FROM r WHERE v >= 0",
		"SELECT sum(v) FROM r WHERE 0 > v",
		"SELECT count(v), sum(v) FROM r WHERE v <> 0",
		"SELECT count(*), sum(v) FROM r WHERE v > 2147483648",
		"SELECT count(*), sum(id) FROM r WHERE v > 0",
	} {
		laneSweepMaxCost(t, s, sql, 503)
	}
	laneSweepLifetime(t, s, "SELECT count(*), sum(v) FROM r", 1021)
	laneSweepLifetime(t, s, "SELECT count(*), sum(v) FROM r WHERE v > 0", 1021)
}
