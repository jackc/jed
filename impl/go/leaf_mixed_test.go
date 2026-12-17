package jed

import (
	"encoding/binary"
	"math"
	"math/rand"
	"testing"
)

// Compare every run length against signed row arithmetic. Exercise separate
// and shared predicates with unrelated NULL masks and unaligned starts.
func TestLeafMixed32(t *testing.T) {
	const size = 263
	rng := rand.New(rand.NewSource(249))
	var missing, rejected [(size + 7) / 8]byte
	rng.Read(missing[:])
	rng.Read(rejected[:])
	keys := make([]byte, 1+size*4)[1:]
	rng.Read(keys)
	for _, w := range []int{0, 1, 2, 4} {
		body := make([]byte, 1+size*w)[1:]
		rng.Read(body)
		base := uint32(1<<31) - 1
		if w == 4 {
			base = 0
		}
		var values [size]int32
		for i := range size {
			slot := body[w*i : w*(i+1)]
			if i%13 == 0 {
				clear(slot)
			} else if i%11 == 0 {
				putBEUint(slot, math.MaxUint32)
			}
			values[i] = int32((base + uint32(beUint(slot))) ^ 1<<31)
		}
		for n := 1; n <= 256; n++ {
			first := size - n
			run := leafRun32{width: w, base: base, body: body[first*w:], n: n}
			for _, nullable := range []bool{false, true} {
				var nulls []byte
				predicate := paxRegion{body: keys, width: 4, bitmap: make([]byte, len(rejected))}
				if nullable {
					nulls = missing[:]
					predicate.bitmap = rejected[:]
				}
				checkMixedRun(t, &run, values[:], nulls, first, crossLeaf32{})
				checkMixedRun(t, &run, values[:], nulls, first, crossLeaf32{filter: &predicate, plain: !nullable})
			}
		}
	}
}

func checkMixedRun(t *testing.T, run *leafRun32, values []int32, nulls []byte, first int, c crossLeaf32) {
	t.Helper()
	// Cover unfiltered runs, wraparound, and a full-width comparison
	// that still rejects NULL predicate values.
	for _, tc := range []struct {
		op   binaryOp
		k    int32
		keep func(int32) bool
	}{
		{},
		{opGe, 0, func(x int32) bool { return x >= 0 }},
		{opEq, -1, func(x int32) bool { return x == -1 }},
		{opNe, -1, func(x int32) bool { return x != -1 }},
		{opLe, math.MaxInt32, func(x int32) bool { return true }},
	} {
		f := rangeFold32{span: math.MaxUint32}
		if tc.keep != nil {
			f, _ = rangePredicate32(tc.op, uint32(tc.k)^1<<31)
			f.filtered = true
		} else if c.filter != nil {
			continue
		}
		f.mode, f.sum = leafMixed, true
		var lo, hi int32
		var sum int64
		var rows, count int
		var want [32]byte
		for i := first; i < len(values); i++ {
			bit := byte(0x80 >> (i % 8))
			v := values[i]
			null := nulls != nil && nulls[i/8]&bit != 0
			key, absent := v, null
			if c.filter != nil {
				key = int32(binary.BigEndian.Uint32(c.filter.body[4*i:]) ^ 1<<31)
				absent = c.filter.bitmap[i/8]&bit != 0
			}
			if tc.keep != nil && (absent || !tc.keep(key)) {
				continue
			}
			rows++
			if null {
				continue
			}
			if count == 0 || v < lo {
				lo = v
			}
			if count == 0 || v > hi {
				hi = v
			}
			count++
			sum += int64(v)
			j := i - first
			want[j/8] |= 0x80 >> (j % 8)
		}
		kept, s := c.mixedStats(run, nulls, first, f)
		if kept != rows || s.count != count || s.sum != sum || count != 0 && (int32(s.lo^1<<31) != lo || int32(s.hi^1<<31) != hi) {
			t.Fatalf("width=%d n=%d nullable=%t cross=%t filter=%+v: kept=%d stats=%+v, want rows=%d count=%d sum=%d min=%d max=%d", run.width, run.n, nulls != nil, c.filter != nil, f, kept, s, rows, count, sum, lo, hi)
		}
		if c.filter == nil && f.filtered {
			// The producer of a shared selection must return the identical
			// reduction and the exact physical positions for the next column.
			var got [32]byte
			bitmap := nulls
			if nulls == nil {
				bitmap = make([]byte, (len(values)+7)/8)
			}
			if stats := run.sharedStats(bitmap, first, f, &got); got != want || stats != s {
				t.Fatalf("width=%d n=%d filter=%+v: got %+v/%x, want %+v/%x", run.width, run.n, f, stats, got, s, want)
			}
		}
	}
}

// A cancelling pair can overflow on its first row. Even the aggregates
// preceding the SUM must remain untouched when the row path takes over.
func TestLeafMixedOverflow(t *testing.T) {
	for _, initial := range []int64{math.MaxInt64, math.MinInt64} {
		x := int32(1)
		if initial < 0 {
			x = -1
		}
		var body [8]byte
		binary.BigEndian.PutUint32(body[:], uint32(x)^1<<31)
		binary.BigEndian.PutUint32(body[4:], uint32(-x)^1<<31)
		r := leafRun32{width: 4, n: 2, body: body[:]}
		f := rangeFold32{mode: leafMixed, sum: true, filtered: true, span: math.MaxUint32, charge: costs.OperatorEval}
		accs := []*acc{{plan: planMin}, {plan: planCountStar, count: 4}, {plan: planMax}, {plan: planSumInt, seen: true, sumInt: initial}}
		m := newMeter()
		kept, folded, err := (crossLeaf32{}).foldMinMax(f, &r, nil, 0, nil, accs, m)
		if err != nil || folded || kept != 0 || m.Accrued != 0 || accs[0].hasCur || accs[1].count != 4 || accs[2].hasCur || accs[3].sumInt != initial {
			t.Fatalf("mixed fold advanced before replay at %d", initial)
		}
	}
}

func TestLeafMixedCeilings(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "mixed.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, k i32, v i32)",
		"INSERT INTO r SELECT g, CASE WHEN g%7 = 0 THEN NULL ELSE g%97 END, CASE WHEN g%3 = 0 THEN NULL ELSE g-2000 END FROM generate_series(1, 4001) AS g",
		"UPDATE r SET k = 2000000000 WHERE id = 256",
		"UPDATE r SET v = -2000000000 WHERE id = 257",
	})
	for _, sql := range []string{
		"SELECT count(*), count(v), sum(v), min(v), max(v) FROM r",
		"SELECT sum(v), max(v) FROM r WHERE v <> 0",
		"SELECT count(*), min(v) FROM r WHERE k >= 40",
		"SELECT max(v), count(v), min(v) FROM r WHERE v <= 0",
		"SELECT min(k), sum(v) FROM r WHERE v >= 0",
	} {
		laneSweepMaxCost(t, s, sql, 1231)
	}
	laneSweepLifetime(t, s, "SELECT max(v), count(*), min(v), sum(v), count(v) FROM r WHERE k >= 40", 2053)
}
