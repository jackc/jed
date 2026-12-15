package jed

import (
	"encoding/binary"
	"math"
	"math/rand"
	"testing"
)

// Check every bitmap start bit and tail independently of the reduction.
// The count has no body at all so a read past the bitmap would panic.
func TestLeafNullable32Selection(t *testing.T) {
	rng := rand.New(rand.NewSource(304))
	var bitmap [33]byte
	for first := range 8 {
		for n := 1; n <= 256; n++ {
			rng.Read(bitmap[:])
			bitmap[0] = byte(n - 1)
			bitmap[1] = 0
			bitmap[2] = 0xff
			bitmap[3] = 0x04
			var want, got [32]byte
			count := 0
			for j := range n {
				i := first + j
				if bitmap[i/8]&(0x80>>(i%8)) == 0 {
					want[j/8] |= 0x80 >> (j % 8)
					count++
				}
			}
			run := leafRun32{n: n}
			if c := run.presentBitmap(bitmap[:], first, &got); c != count || got != want {
				t.Fatalf("first %d, length %d: got %d/%x, want %d/%x", first, n, c, got, count, want)
			}
			c, _ := run.nullableCountSum(rangeFold32{span: math.MaxUint32}, bitmap[:], first)
			if c != count {
				t.Fatalf("bitmap count %d, want %d", c, count)
			}
		}
	}
}

func TestLeafNullable32Ceilings(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "nullable.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, v i32, w i32, z i32)",
		"INSERT INTO r SELECT g, CASE WHEN g % 5 = 0 THEN NULL ELSE (g-1700)*1000000 END, CASE WHEN g % 2 = 0 THEN NULL ELSE g%157 END, NULL FROM generate_series(1, 3400) AS g",
		"UPDATE r SET w = -2000000000 WHERE id = 257",
	})
	for _, sql := range []string{
		"SELECT count(*), count(z), sum(z) FROM r",
		"SELECT min(z), max(z) FROM r",
		"SELECT count(*), count(v) FROM r",
		"SELECT min(w), max(w) FROM r",
		"SELECT count(*), count(w), sum(w) FROM r",
		"SELECT count(*), sum(w) FROM r WHERE w <> 0",
		"SELECT count(*), sum(v) FROM r WHERE v <= 2147483647",
	} {
		laneSweepMaxCost(t, s, sql, 1331)
	}
	laneSweepLifetime(t, s, "SELECT count(*), sum(v) FROM r WHERE v >= 0", 2081)
	laneSweepLifetime(t, s, "SELECT min(v), max(v) FROM r", 2081)
}

// Both neutral lanes used for masking are valid sign-flipped values.
// Put the opposite endpoint in NULL slots, including adjacent slots at
// both ends of the run and across bitmap word boundaries.
func TestLeafNullableMinMaxEndpoints(t *testing.T) {
	var body [256 * 4]byte
	r := leafRun32{body: body[:], n: 256, width: 4}
	for _, value := range []uint32{0, math.MaxUint32} {
		for _, mask := range []byte{0, 0x55, 0xff} {
			var nulls [32]byte
			for i := range nulls {
				nulls[i] = mask
			}
			for _, i := range []int{0, 1, 63, 64, 127, 128, 254, 255} {
				nulls[i/8] |= 0x80 >> (i % 8)
			}
			for i := range r.n {
				x := value
				if nulls[i/8]&(0x80>>(i%8)) != 0 {
					x = ^x
				}
				binary.BigEndian.PutUint32(body[4*i:], x)
			}
			lo, hi, ok := r.minMax(nulls[:], 0)
			if ok != (mask != 0xff) || ok && (lo != value || hi != value) {
				t.Fatalf("value=%d mask=%x: got %d/%d present=%t", value, mask, lo, hi, ok)
			}
		}
	}
}

// Compare the direct reduction against explicitly compacted words.
// Arbitrary bytes in NULL slots must cancel even when a dense run uses
// a correction. End each run at the last slot to exercise bitmap tails.
func TestLeafNullable32Reduction(t *testing.T) {
	const size = 263
	rng := rand.New(rand.NewSource(802))
	for _, w := range []int{0, 1, 2, 4} {
		body := make([]byte, 1+size*w)[1:]
		rng.Read(body)
		base := uint32(1<<31) - (uint32(1)<<(8*w))/2
		if w == 4 {
			base = 0
		}
		var words [size * 4]byte
		for i := range size {
			slot := body[w*i : w*(i+1)]
			if i%19 == 0 {
				clear(slot)
			} else if i%17 == 0 {
				putBEUint(slot, math.MaxUint32)
			}
			binary.BigEndian.PutUint32(words[4*i:], base+uint32(beUint(slot)))
		}
		for _, density := range []int{0, 1, 12, 13, 50, 87, 88, 99, 100} {
			var nulls [(size + 7) / 8]byte
			for i := range size {
				if (i*37)%100 < density {
					nulls[i/8] |= 0x80 >> (i % 8)
				}
			}
			for n := 1; n <= 256; n++ {
				first := size - n
				r := leafRun32{n: n, width: w, base: base, body: body[first*w:]}
				var dst [256 * 4]byte
				compact := dst[:0]
				for i := first; i < size; i++ {
					if nulls[i/8]&(0x80>>(i%8)) == 0 {
						compact = append(compact, words[4*i:4*i+4]...)
					}
				}
				lo, hi, ok := r.minMax(nulls[:], first)
				if ok != (len(compact) != 0) {
					t.Fatalf("w=%d density=%d n=%d present=%t, compact length=%d", w, density, n, ok, len(compact))
				}
				if ok {
					l, h := scalarMinMax32(compact)
					if lo != l || hi != h {
						t.Fatalf("w=%d density=%d n=%d extrema %d/%d want %d/%d", w, density, n, lo, hi, l, h)
					}
				}
				for _, op := range []binaryOp{opEq, opNe, opLt, opLe, opGt, opGe} {
					f, _ := rangePredicate32(op, 1<<31)
					f.filtered = true
					for _, sum := range []bool{false, true} {
						f.sum = sum
						got, total := r.nullableCountSum(f, nulls[:], first)
						want, expected := scalarRange32(compact, f)
						if got != want || total != expected {
							t.Fatalf("w=%d density=%d n=%d filter=%+v got %d/%d want %d/%d", w, density, n, f, got, total, want, expected)
						}
					}
				}
				all := rangeFold32{span: math.MaxUint32, sum: true}
				got, total := r.nullableCountSum(all, nulls[:], first)
				want, expected := scalarRange32(compact, all)
				if got != want || total != expected {
					t.Fatalf("w=%d density=%d n=%d unfiltered got %d/%d want %d/%d", w, density, n, got, total, want, expected)
				}
			}
		}
	}
}
