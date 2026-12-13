package jed

import (
	"encoding/binary"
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
	} {
		laneSweepMaxCost(t, s, sql, 503)
	}
	laneSweepLifetime(t, s, "SELECT min(v), max(v) FROM mm", 1021)
}
