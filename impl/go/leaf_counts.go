package jed

import "math/bits"

// countColumns binds COUNT-only reductions, including key-backed slots
// and fixed widths outside the integer value kernels. A star uses -1.
func countColumns(specs []aggSpec, types []colType) []int {
	hasColumn := false
	for _, s := range specs {
		if s.plan == planCountStar {
			continue
		}
		if s.plan != planCount || s.operand == nil || s.operand.kind != reColumn {
			return nil
		}
		if _, fixed := fixedValueWidth(types[s.operand.index]); !fixed {
			return nil
		}
		hasColumn = true
	}
	if !hasColumn {
		return nil
	}
	cols := make([]int, len(specs))
	for i, s := range specs {
		cols[i] = -1
		if s.plan == planCount {
			cols[i] = s.operand.index
		}
	}
	return cols
}

// The last word can include bits from the next checkpoint or past a
// range bound. Elided key members have no bitmap and are never NULL.
func countFixed(bitmap []byte, first, end int) int {
	count := end - first
	if len(bitmap) != 0 {
		for i := first; i < end; i += 64 {
			word := leafBitmapWord(bitmap, i)
			count -= bits.OnesCount64(word >> (64 - min(64, end-i)))
		}
	}
	return count
}
