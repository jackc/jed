package jed

import (
	"encoding/binary"
	"math"
	"math/rand"
	"testing"
)

// Exercise all tails and unaligned starts independently of page packing and
// the machine's vector width. Check in signed order before the sign flip.
func TestLeafMinMax32(t *testing.T) {
	rng := rand.New(rand.NewSource(15))
	for offset := range 8 {
		body := make([]byte, 4*256+offset)[offset:]
		for n := 1; n <= 256; n++ {
			var lo, hi int32
			for i := range n {
				x := int32(rng.Uint32())
				if i == 0 || x < lo {
					lo = x
				}
				if i == 0 || x > hi {
					hi = x
				}
				binary.BigEndian.PutUint32(body[4*i:], uint32(x)^1<<31)
			}
			l, h := leafMinMax32(body[: 4*n : 4*n])
			if int32(l^1<<31) != lo || int32(h^1<<31) != hi {
				t.Fatalf("offset %d, length %d: got %08x/%08x, want %d/%d", offset, n, l, h, lo, hi)
			}
		}
	}
}

// Compare signed extrema with the vector reduction for every tail length.
// Both neutral lane values must also work as the only selected value.
func TestLeafMinMaxFiltered32(t *testing.T) {
	rng := rand.New(rand.NewSource(782))
	keys, values := make([]byte, 1025)[1:], make([]byte, 1027)[3:]
	rng.Read(keys)
	rng.Read(values)
	binary.BigEndian.PutUint32(keys, 0)
	binary.BigEndian.PutUint32(keys[4:], math.MaxUint32)
	binary.BigEndian.PutUint32(values, math.MaxUint32)
	binary.BigEndian.PutUint32(values[4:], 0)
	for _, body := range [][]byte{keys, values} {
		for _, k := range []uint32{0, 1 << 31, math.MaxUint32} {
			for _, op := range []binaryOp{opEq, opNe, opLt, opLe, opGt, opGe} {
				f, ok := rangePredicate32(op, k)
				if !ok {
					continue
				}
				var lo, hi int32
				count := 0
				for i := 0; i < len(body); i += 4 {
					if binary.BigEndian.Uint32(keys[i:])-f.start <= f.span {
						v := int32(binary.BigEndian.Uint32(body[i:]) ^ 1<<31)
						if count == 0 || v < lo {
							lo = v
						}
						if count == 0 || v > hi {
							hi = v
						}
						count++
					}
					end := i + 4
					l, h, n := leafFilteredMinMax32(keys[:end:end], body[:end:end], f)
					if n != count || n > 0 && (int32(l^1<<31) != lo || int32(h^1<<31) != hi) {
						t.Fatalf("op=%v k=%d rows=%d got %d/%d count=%d, want %d/%d count=%d", op, k, end/4, int32(l^1<<31), int32(h^1<<31), n, lo, hi, count)
					}
				}
			}
		}
	}
}

// Compare the columnar attempt to forced row execution. Cross both leaf and
// checkpoint boundaries, with the last (nullable) leaf providing the maximum.
func TestLeafMinMaxCeilings(t *testing.T) {
	t.Parallel()
	s := laneSession(t, "minmax.jed", []string{
		"CREATE TABLE mm (id i32 PRIMARY KEY, v i32)",
		"INSERT INTO mm SELECT g, (g - 1000) * 1000000 FROM generate_series(1, 2001) AS g",
		"INSERT INTO mm VALUES (2002, NULL), (2003, 2147483647)",
	})
	for _, sql := range []string{
		"SELECT min(v) FROM mm",
		"SELECT max(v) FROM mm",
		"SELECT max(v), min(v) FROM mm",
		"SELECT min(v), max(v) FROM mm WHERE 0 <= v",
		"SELECT min(v) FROM mm WHERE v <> 0",
		"SELECT max(v) FROM mm WHERE v > 2147483647",
		"SELECT max(v), min(v) FROM mm WHERE v <= 2147483647",
		"SELECT min(v), count(*) FROM mm WHERE v < 0",
	} {
		laneSweepMaxCost(t, s, sql, 503)
	}
	laneSweepLifetime(t, s, "SELECT min(v), max(v) FROM mm", 1021)
	laneSweepLifetime(t, s, "SELECT min(v), max(v) FROM mm WHERE v >= 0", 1021)
}
