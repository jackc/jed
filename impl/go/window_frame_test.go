package jed

import "testing"

// frameCtx.nthRow finds by position the row a walk over the frame's kept rows reaches (window.md §4).
func TestNthRowMatchesAWalkOfTheFrame(t *testing.T) {
	t.Parallel()
	const np = 7
	// Peer groups [0,1), [1,4), [4,7).
	c := &frameCtx{np: np, peerStart: []int{0, 1, 1, 1, 4, 4, 4}, peerEnd: []int{1, 4, 4, 4, 7, 7, 7}}
	for _, exclude := range []frameExclusion{frameExcludeNoOthers, frameExcludeCurrentRow, frameExcludeGroup, frameExcludeTies} {
		for pos := range np {
			for lo := 0; lo <= np; lo++ {
				for hi := lo; hi <= np; hi++ {
					var kept []int
					for k := lo; k < hi; k++ {
						if !c.isExcluded(pos, k, exclude) {
							kept = append(kept, k)
						}
					}
					if got := c.keptRows(pos, lo, hi, exclude); got != len(kept) {
						t.Fatalf("exclude %v, row %d, frame [%d, %d): %d rows kept, want %v", exclude, pos, lo, hi, got, kept)
					}
					for nth := 0; nth <= np+1; nth++ {
						k, ok := c.nthRow(pos, lo, hi, int64(nth), exclude)
						if want := nth >= 1 && nth <= len(kept); ok != want || (ok && k != kept[nth-1]) {
							t.Fatalf("exclude %v, row %d, frame [%d, %d), n %d: got %d %v, kept %v", exclude, pos, lo, hi, nth, k, ok, kept)
						}
					}
				}
			}
		}
	}
	if _, ok := c.nthRow(0, 0, np, 1<<62, frameExcludeNoOthers); ok {
		t.Fatal("a huge n found a row")
	}
}
