package jed

import (
	"encoding/binary"
	"math"
)

// The vector and tail loops reduce unsigned slots. Restore the base and
// sign once, after combining the two parts of the run.
type leafStats32 struct {
	count  int
	sum    int64
	lo, hi uint32
}

// mixedStats runs after canFold has checked the entire batch. A predicate
// on another column selects rows independently of NULLs in the value column.
func (c crossLeaf32) mixedStats(r *leafRun32, nulls []byte, first int, f rangeFold32) (int, leafStats32) {
	kept, present := r.n, r.n
	var match [32]byte
	var filter []byte
	switch {
	case c.filter != nil && c.plain && r.width == 4:
		filter = c.filter.body[first*4 : (first+r.n)*4]
	case c.filter != nil:
		kept, present = c.selectRows(first, r.n, f, nulls, &match)
		// The predicate was applied to the other column. All selected
		// values now qualify, regardless of their own magnitude.
		f.filtered, f.span = false, math.MaxUint32
	case nulls != nil:
		present = r.presentBitmap(nulls, first, &match)
	}
	var stats leafStats32
	switch {
	case present == 0:
		// All NULLs or no matches. COUNT(*) may still have work.
	case r.width == 0:
		if r.base-f.start <= f.span {
			stats.count = present
		}
	default:
		var selected *[32]byte
		if present != r.n {
			selected = &match
		}
		f.start -= r.base
		stats = leafMixed32(r, filter, selected, f)
	}
	if f.filtered {
		kept = stats.count
	}
	if stats.count != 0 {
		stats.lo += r.base
		stats.hi += r.base
		if f.sum {
			stats.sum += int64(stats.count) * (int64(r.base) - 1<<31)
		}
	}
	return kept, stats
}

// With a separate plain filter both slices contain whole, non-NULL words.
// Otherwise compare the loaded value itself, after checking the bitmap.
func (s *leafStats32) tail(r *leafRun32, filter []byte, selected *[32]byte, f rangeFold32, first int) {
	for i := first; i < r.n; i++ {
		if selected != nil && selected[i/8]&(0x80>>(i%8)) == 0 {
			continue
		}
		var x uint32
		switch r.width {
		case 1:
			x = uint32(r.body[i])
		case 2:
			x = uint32(binary.BigEndian.Uint16(r.body[2*i:]))
		case 4:
			x = binary.BigEndian.Uint32(r.body[4*i:])
		}
		key := x
		if filter != nil {
			key = binary.BigEndian.Uint32(filter[4*i:])
		}
		if key-f.start <= f.span {
			s.count++
			if f.sum {
				s.sum += int64(x)
			}
			s.lo, s.hi = min(s.lo, x), max(s.hi, x)
		}
	}
}
