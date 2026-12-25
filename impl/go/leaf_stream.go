package jed

import "math/bits"

// A streaming scan keeps at most one selection on the current leaf. The
// frame, not the end of this bitmap, is the position reached by the caller.
type leafStream struct {
	profile *pipelineCosts
	*leafProjection
	node       *pnode
	bound      bool
	first, end int
	match      [32]byte
}

func compileLeafStream(plan *selectPlan, store *tableStore, env *evalEnv) *leafStream {
	if plan.limit == nil && plan.offset == nil || plan.filter == nil ||
		plan.distinct || plan.distinctOn != 0 || store.paging == nil {
		return nil
	}
	p := compileLeafProjection(plan, store.colTypes, spillUnitCols(store.colTypes, plan.relMasks[0]), env)
	// This skip-only cursor admits total tests. Arithmetic predicates
	// need the typed cursor, which can replay a failed window.
	if p == nil || p.native != nil {
		return nil
	}
	return &leafStream{leafProjection: p}
}

// skip advances over rejects and OFFSET matches. Leave the next wanted
// row to the ordinary pull, including its guards, projection and LIMIT.
// Recheck the meter even on a cached batch: another pull can have spent
// part of the session budget, and the projection has its own charges.
func (s *leafStream) skip(cur *rangeCursor, passed *int64, offset int64, m *costMeter) error {
	for {
		fr, err := cur.nextLeaf()
		if err != nil || fr == nil {
			return err
		}
		n := m.stepsBeforeCheckpoint(min(256, fr.hi-fr.lo), costs.StorageRowRead+s.selection.charge)
		if n == 0 {
			return nil
		}
		if s.node != fr.node {
			s.node = fr.node
			s.bound = s.bind(fr.node.packed)
			s.first, s.end = 0, 0
		}
		if !s.bound {
			return nil
		}
		l := s.node.packed.dirs
		left := max(0, offset-*passed)
		var charge int64
		var kept int
		fresh := fr.lo >= s.end || fr.hi <= s.first
		if fresh {
			s.first = fr.lo
			if cur.reverse {
				s.first = fr.hi - n
			}
			s.end = s.first + n
			s.match = [32]byte{}
			kept, charge, _ = s.selectRows(l, s.first, n, &s.match)
		} else if cur.reverse {
			n = min(n, fr.hi-s.first)
		} else {
			n = min(n, s.end-fr.lo)
		}
		take := n
		if !fresh || int64(kept) > left {
			start := fr.lo
			if cur.reverse {
				start = fr.hi - n
			}
			take, kept = s.gap(start-s.first, start-s.first+n, cur.reverse, left)
			if take == 0 {
				return nil
			}
			// A split batch owes exactly the short circuits and text
			// lengths reached in this prefix, in either direction.
			charge = int64(take) * s.selection.charge
			if s.logic != nil {
				if cur.reverse {
					start = fr.hi - take
				}
				_, charge, _ = s.selectRows(l, start, take, &[32]byte{})
			}
		}
		if s.profile != nil {
			s.profile.addScan(take, int64(take)*costs.StorageRowRead+charge)
		}
		m.chargeStepsBeforeCheckpoint(take, int64(take)*costs.StorageRowRead+charge)
		*passed += int64(kept)
		if cur.reverse {
			fr.hi -= take
		} else {
			fr.lo += take
		}
		if take < n {
			return nil
		}
	}
}

// gap counts positions before the first wanted match and the number of
// matches consumed by OFFSET. Align each word's next position at the MSB.
func (s *leafStream) gap(lo, hi int, reverse bool, left int64) (rows, kept int) {
	for lo < hi {
		width := min(64, hi-lo)
		var word uint64
		if reverse {
			hi -= width
			word = bits.Reverse64(leafBitmapWord(s.match[:], hi) >> (64 - width))
		} else {
			word = leafBitmapWord(s.match[:], lo)
			word &^= ^uint64(0) >> width
			lo += width
		}
		count := bits.OnesCount64(word)
		if int64(count) > left {
			for range left {
				word &^= uint64(1) << 63 >> bits.LeadingZeros64(word)
			}
			return rows + bits.LeadingZeros64(word), kept + int(left)
		}
		rows += width
		kept += count
		left -= int64(count)
	}
	return rows, kept
}
