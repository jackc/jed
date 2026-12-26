package jed

import (
	"encoding/binary"
	"math"
	"testing"
)

// Compare raw group words, predicate bitmaps, and fused reductions with
// signed comparisons on every tail length. Exceptions sit on two word
// boundaries and their placeholder offsets must never reach a reduction.
func TestLeafSmallWords(t *testing.T) {
	const size = 263
	for _, w := range []int{0, 1, 2} {
		r := paxRegion{exc: &paxExceptions{}, width: 2, bitmap: make([]byte, (size+7)/8)}
		if w == 2 {
			r.body = make([]byte, size*2)
		} else {
			r.isFOR, r.forBW, r.forBase = true, uint8(w), 1<<15-85
			r.packed = make([]byte, size*w)
			r.exc.rows = []byte{0, 64, 1, 0}
			r.exc.bodies = []byte{0, 0, 255, 255}
		}
		var signed [size]int64
		for i := range signed {
			x := uint16(i * 12457)
			if w < 2 {
				off := byte(i * 173)
				if i == 64 || i == 256 || w == 0 {
					off = 0
				}
				if w == 1 {
					r.packed[i] = off
				}
				x = uint16(r.forBase) + uint16(off)
			}
			if i == 64 {
				x = 0
			}
			if i == 256 {
				x = math.MaxUint16
			}
			if w == 2 {
				binary.BigEndian.PutUint16(r.body[2*i:], x)
			}
			if i%11 == 0 {
				r.bitmap[i/8] |= 0x80 >> (i % 8)
			}
			signed[i] = int64(x) - 1<<15
		}
		if !r.canFold32() {
			t.Fatalf("declined width %d", w)
		}
		for n := 1; n <= 256; n++ {
			first := size - n
			var words [256]uint16
			r.unpack16(first, size, &words)
			for i, v := range signed[first:] {
				if int64(words[i])-1<<15 != v {
					t.Fatalf("width %d length %d at %d: %x for %d", w, n, i, words[i], v)
				}
			}
			for _, k := range []int64{-32769, -32768, -1, 0, signed[first], 32767, 32768} {
				for _, op := range []binaryOp{opEq, opNe, opLt, opLe, opGt, opGe} {
					test, ok := integerPredicate(op, k, 2)
					if !ok {
						t.Fatal("declined comparison")
					}
					f := test.narrow()
					f.sum, f.mode = true, leafMixed
					var got, want [32]byte
					kept, _ := (crossLeaf32{filter: &r}).selectRows(first, n, f, nil, &got)
					var count int
					var sum int64
					lo, hi := int64(math.MaxInt64), int64(math.MinInt64)
					for i, v := range signed[first:] {
						at := first + i
						if r.bitmap[at/8]&(0x80>>(at%8)) != 0 {
							continue
						}
						if op == opEq && v == k || op == opNe && v != k || op == opLt && v < k || op == opLe && v <= k || op == opGt && v > k || op == opGe && v >= k {
							want[i/8] |= 0x80 >> (i % 8)
							count++
							sum += v
							lo, hi = min(lo, v), max(hi, v)
						}
					}
					var total int64
					var seen int
					a, b := int64(math.MaxInt64), int64(math.MinInt64)
					for i := first; i < size; {
						run := r.run32(i, size)
						_, stats := (crossLeaf32{}).mixedStats(&run, r.bitmap, i, f)
						if stats.count > 0 {
							seen += stats.count
							total += stats.sum
							a, b = min(a, int64(stats.lo)-1<<31), max(b, int64(stats.hi)-1<<31)
						}
						i += run.n
					}
					if got != want || kept != count || seen != count || sum != total || a != lo || b != hi {
						t.Fatalf("width %d length %d op %v k=%d: %x count %d/%d sum %d [%d,%d] want %x count %d sum %d [%d,%d]", w, n, op, k, got, kept, seen, total, a, b, want, count, sum, lo, hi)
					}
				}
			}
		}
	}
	r := paxRegion{width: 2, isFOR: true, forBase: math.MaxUint16 - 254, forBW: 1}
	if r.canFoldInteger() {
		t.Fatal("accepted a potentially wrapping two-byte base")
	}
}

// Rebuild a hash index from every possible int16 key with a NULL
// ordinal between committed and provisional groups.
func TestLeafSmallHash(t *testing.T) {
	groups := make([]laneGroup, 1<<16)
	for i := range groups {
		groups[i].key = IntValue(int64(i) - 1<<15)
	}
	pending := []Value{groups[len(groups)-1].key}
	groups[len(groups)-1].key = NullValue()
	p := groupFold{wordKey: true, wordClass: layoutInt16}
	p.initDense()
	for _, g := range groups {
		p.appendDense(g)
	}
	h := newGroupHash(p.dense, pending, 2)
	if len(h.words16) != maxGroupHashSlots {
		t.Fatal("expected native-width buckets")
	}
	for i := math.MaxUint16; i >= 0; i-- {
		want := i
		if i == math.MaxUint16 {
			want++
		}
		if got := h.intern(uint64(i), -1); got != want {
			t.Fatalf("word %d: got %d want %d", i, got, want)
		}
	}
}

func TestLeafSmallBudgets(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "small.jed", []string{
		"CREATE TABLE r (id i16 PRIMARY KEY, k i16, v i16, n i32, b i64)",
		"INSERT INTO r SELECT g::i16, (CASE WHEN g%11=0 THEN NULL WHEN g<=600 THEN 0 ELSE (g%64-32)*1024 END)::i16, (CASE WHEN g%7=0 THEN NULL ELSE g%101-50 END)::i16, g-1000, g::i64*10000000000 FROM generate_series(1,2001) AS g",
		"UPDATE r SET v = 32767 WHERE id = 256",
		"UPDATE r SET v = -32768 WHERE id = 257",
	})
	for _, q := range []string{
		"SELECT count(*),count(v),sum(v),min(v),max(v) FROM r WHERE v <> 0",
		"SELECT count(*),sum(v),max(v),min(v) FROM r WHERE k < 32768",
		"SELECT sum(n),min(n),max(n) FROM r WHERE k >= 0",
		"SELECT count(v),min(v),max(v),sum(n),sum(b) FROM r WHERE k IS NULL OR k <> -32768",
		"SELECT k,count(*),sum(v),min(v),max(v),sum(n),max(b) FROM r GROUP BY k ORDER BY k",
		"SELECT id,v FROM r WHERE k IS NULL OR n >= 100 ORDER BY v DESC NULLS FIRST,id LIMIT 11 OFFSET 17",
		"SELECT id,k FROM r WHERE id <> 1024 AND v >= -5 ORDER BY id DESC LIMIT 11 OFFSET 17",
	} {
		for _, budget := range []int{1, 16384, defaultWorkMem} {
			s.setWorkMemRaw(budget)
			laneCheck(t, s, q)
		}
		laneCheckUnderBudgets(t, s, q)
		laneSweepMaxCost(t, s, q, 1673)
	}
	laneSweepLifetime(t, s, "SELECT count(*),sum(v),min(v),max(v) FROM r WHERE k >= 0", 2063)
}
