package jed

import (
	"encoding/binary"
	"math"
	"math/rand"
	"testing"
)

// Compare every tail length and both offset widths to the same words in a
// plain region. A base near either endpoint exercises wrapping comparisons.
func TestLeafOffset32(t *testing.T) {
	rng := rand.New(rand.NewSource(37))
	for _, width := range []int{0, 1, 2} {
		mask := uint32(1)<<(8*width) - 1
		for _, base := range []uint32{0, 1<<31 - mask/2, math.MaxUint32 - mask} {
			r := paxRegion{width: 4, isFOR: true, forBW: width, forBase: uint64(base), forOff: make([]byte, 1+256*width)[1:]}
			if !r.canFold32() {
				t.Fatal("valid region declined")
			}
			var plain [4 * 256]byte
			for i := range 256 {
				off := rng.Uint32() & mask
				if i%7 == 0 {
					off = mask
				}
				putBEUint(r.forOff[i*width:(i+1)*width], uint64(off))
				binary.BigEndian.PutUint32(plain[4*i:], base+off)
			}
			for n := 1; n <= 256; n++ {
				run := r.offsetRun32(0, n)
				body := plain[:4*n]
				lo, hi := run.offsetMinMax()
				if l, h := scalarMinMax32(body); l != lo || h != hi {
					t.Fatalf("width %d, base %d, n %d: min/max %d/%d, want %d/%d", width, base, n, lo, hi, l, h)
				}
				for _, k := range []uint32{0, base - 1, base, base + mask/2, base + mask, math.MaxUint32} {
					for _, op := range []binaryOp{opEq, opNe, opLt, opLe, opGt, opGe} {
						f, ok := rangePredicate32(op, k)
						if !ok {
							continue
						}
						for _, wantSum := range []bool{false, true} {
							f.sum = wantSum
							c, sum := run.offsetCountSum(f)
							if count, total := scalarRange32(body, f); c != count || sum != total {
								t.Fatalf("width %d, base %d, n %d, filter %+v: got %d/%d, want %d/%d", width, base, n, f, c, sum, count, total)
							}
						}
					}
				}
			}
			r.bitmap = []byte{128}
			if r.canFold32() {
				t.Fatal("nullable region accepted")
			}
			if width != 0 {
				r.bitmap = nil
				r.forBase = math.MaxUint32
				if r.canFold32() {
					t.Fatal("possible overflow accepted")
				}
			}
		}
	}
}

// Runs must include each exception exactly once, even when it is the first
// or last input of a batch or immediately follows another exception.
func TestLeafOffset32Exceptions(t *testing.T) {
	r := paxRegion{width: 4, isFOR: true, forBase: 1<<31 + 7, forBW: 1, forOff: make([]byte, 520)}
	for k, i := range []int{0, 1, 255, 256, 279, 511, 519} {
		r.pfRows = binary.BigEndian.AppendUint16(r.pfRows, uint16(i))
		r.pfBodies = binary.BigEndian.AppendUint32(r.pfBodies, uint32(k))
	}
	for i, k := 0, 0; i < len(r.forOff); {
		end := min(len(r.forOff), i+256-(i&255))
		run := r.offsetRun32(i, end)
		if run.n <= 0 || run.n > end-i {
			t.Fatalf("invalid run at %d: %d", i, run.n)
		}
		want := uint32(r.forBase)
		if i == int(binary.BigEndian.Uint16(r.pfRows[2*k:])) {
			want = uint32(k)
			k++
			if run.n != 1 {
				t.Fatal("exception combined with another row")
			}
		} else if i+run.n > int(binary.BigEndian.Uint16(r.pfRows[2*k:])) {
			t.Fatal("run crossed exception")
		}
		if lo, hi := run.offsetMinMax(); lo != want || hi != want {
			t.Fatalf("run at %d: got %d/%d, want %d", i, lo, hi, want)
		}
		i += run.n
	}
}

func TestLeafOffset32Ceilings(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "offset.jed", []string{
		"CREATE TABLE r (id i32 PRIMARY KEY, v i32, w i32)",
		"INSERT INTO r SELECT g, g % 251 - 125, g * 179 % 60001 - 30000 FROM generate_series(1, 4097) AS g",
		"UPDATE r SET v = -2000000000, w = 2000000000 WHERE id = 257",
	})
	for _, sql := range []string{
		"SELECT min(v), max(v) FROM r",
		"SELECT count(*), sum(w) FROM r",
		"SELECT count(v), sum(v) FROM r WHERE v <> -8",
		"SELECT count(*) FROM r WHERE w < 0",
	} {
		laneSweepMaxCost(t, s, sql, 1103)
	}
	laneSweepLifetime(t, s, "SELECT count(*), sum(w) FROM r WHERE w >= 0", 2053)
}
