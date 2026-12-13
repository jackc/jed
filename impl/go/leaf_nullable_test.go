package jed

import (
	"bytes"
	"math/rand"
	"testing"
)

// Check the bitmap selection independently of the reduction. Random nonzero
// bytes in NULL slots must never reach any kernel. A second run has no body
// at all so a count that reads past the bitmap would panic.
func TestLeafNullable32Selection(t *testing.T) {
	rng := rand.New(rand.NewSource(304))
	var body [264 * 4]byte
	var bitmap [33]byte
	var dst, expected [256 * 4]byte
	rng.Read(body[:])
	for _, w := range []int{0, 1, 2, 4} {
		for first := range 8 {
			for n := 1; n <= 256; n++ {
				rng.Read(bitmap[:])
				bitmap[0] = byte(n - 1)
				bitmap[1] = 0
				bitmap[2] = 0xff
				bitmap[3] = 0x04
				want, count := expected[:0], 0
				for i := first; i < first+n; i++ {
					if bitmap[i/8]&(0x80>>(i%8)) == 0 {
						want = append(want, body[w*i:w*(i+1)]...)
						count++
					}
				}
				run := leafRun32{body: body[w*first : w*(first+n)], width: w, n: n}
				run = run.selectPresent(bitmap[:], first, &dst)
				if run.n != count || !bytes.Equal(run.body, want) {
					t.Fatalf("width %d, first %d, length %d: got %d present, want %d", w, first, n, run.n, count)
				}
				run = leafRun32{n: n}.selectPresent(bitmap[:], first, nil)
				if run.n != count {
					t.Fatalf("bitmap count %d, want %d", run.n, count)
				}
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
}
