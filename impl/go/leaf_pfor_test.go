package jed

import (
	"math/rand"
	"slices"
	"testing"
)

// A removal pforAcc follows exactly must leave the facts a fresh measurement of the remaining
// values gives: the same layout at every width and row count, and the same span. Values repeat
// and counts start small, so complete and overlapping lists are covered, at both depths.
func TestPforAccRemoveMatchesFreshMeasurement(t *testing.T) {
	if leafPFOR == 0 {
		t.Skip("kind 6 off")
	}
	widths := []int{2, 4, 8}
	exactRemoves := 0
	for seed := int64(1); seed <= 400; seed++ {
		r := rand.New(rand.NewSource(seed))
		deep := seed%2 == 0
		spread := []uint64{4, 300, 70000, 1 << 40}[r.Intn(4)]
		gen := func() uint64 {
			if r.Intn(20) == 0 {
				return r.Uint64() // an outlier
			}
			return 1000 + uint64(r.Int63n(int64(spread)))
		}
		var vals []uint64
		for i := r.Intn(200); i >= 0; i-- {
			vals = append(vals, gen())
		}
		build := func(vs []uint64, deep bool) forRange {
			fr := forRange{pf: newPforAcc()}
			if deep {
				fr.pf = newPforAccDeep()
			}
			for _, v := range vs {
				fr.add(v)
			}
			return fr
		}
		fr := build(vals, deep)
		for step := 0; step < 300 && len(vals) > 0; step++ {
			if r.Intn(3) == 0 {
				v := gen()
				vals = append(vals, v)
				fr.add(v)
			} else {
				// Mostly take an end, as sequential deletes do.
				s := slices.Sorted(slices.Values(vals))
				var v uint64
				switch r.Intn(3) {
				case 0:
					v = s[0]
				case 1:
					v = s[len(s)-1]
				default:
					v = s[r.Intn(len(s))]
				}
				vals = slices.Delete(vals, slices.Index(vals, v), slices.Index(vals, v)+1)
				if fr.forRemoved(v) {
					fr = build(vals, true) // measured again, as refresh does
					continue
				}
				exactRemoves++
			}
			if len(vals) == 0 {
				break
			}
			want := build(vals, false)
			if fr.lo != want.lo || fr.hi != want.hi {
				t.Fatalf("seed %d step %d: span [%d, %d], fresh [%d, %d]", seed, step, fr.lo, fr.hi, want.lo, want.hi)
			}
			for _, w := range widths {
				for _, n := range []int{len(vals), len(vals) + 7, 4 * len(vals)} {
					gp, gs := fr.pf.plan(n, w)
					wp, ws := want.pf.plan(n, w)
					if gp != wp || gs != ws {
						t.Fatalf("seed %d step %d (w %d, n %d, deep %v): plan %+v size %d, fresh %+v size %d", seed, step, w, n, deep, gp, gs, wp, ws)
					}
				}
			}
		}
	}
	if exactRemoves < 10000 {
		t.Fatalf("only %d removals were followed exactly", exactRemoves)
	}
}

// Removing ascending values from the low end, as a range delete does, needs a new measurement every
// time at depth k+1 and about once per pforDeep − (k+1) removals at pforDeep.
func TestPforAccDeepAbsorbsEndRemovals(t *testing.T) {
	if leafPFOR == 0 {
		t.Skip("kind 6 off")
	}
	count := func(fresh func() *pforAcc) int {
		build := func(from uint64) forRange {
			fr := forRange{pf: fresh()}
			for v := from; v < 2000; v++ {
				fr.add(v)
			}
			return fr
		}
		fr, stale := build(0), 0
		for v := uint64(0); v < 1000; v++ {
			if fr.forRemoved(v) {
				stale++
				fr = build(v + 1)
			}
		}
		return stale
	}
	shallow, deep := count(newPforAcc), count(newPforAccDeep)
	if shallow != 1000 || deep > 1000/(pforDeep-pforMaxK-1)+1 {
		t.Fatalf("new measurements: %d at depth k+1, %d at pforDeep", shallow, deep)
	}
}
