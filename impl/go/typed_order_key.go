package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
	"slices"
)

// sortPositions borrows the high bits of each input position for the
// leading key. A full tie keeps input order through the low bits. The
// same position slice goes back to the caller without a key allocation.
func (src *typedRelation) sortPositions(positions []int, order []orderSlot, compare func(int, int) int) {
	if len(positions) < typedBatchRows || len(order) == 0 || bits.UintSize != 64 {
		slices.SortFunc(positions, compare)
		return
	}
	if slices.IsSortedFunc(positions, compare) {
		return
	}
	width := bits.Len(uint(src.n - 1))
	// Keep the sign bit clear and one bit for NULL placement.
	available := bits.UintSize - 2 - width
	key := order[0]
	class := src.blocks[0].columns[key.idx].class
	if available <= 0 || class == layoutDecimal {
		slices.SortFunc(positions, compare)
		return
	}
	// Subtract the minimum so narrow ranges work even at large offsets.
	// Drop low bits only when the range would overlap the position.
	lo, hi := uint64(math.MaxUint64), uint64(0)
	for _, pos := range positions {
		c, i := src.slot(pos, key.idx)
		if !c.missing(i) {
			w := c.orderPrefix(i)
			lo, hi = min(lo, w), max(hi, w)
		}
	}
	if lo >= hi {
		slices.SortFunc(positions, compare)
		return
	}
	shift := max(0, bits.Len64(hi-lo)-available)
	const flag = 1 << (bits.UintSize - 2)
	null, present := flag, 0
	if key.nullsFirst {
		null, present = present, null
	}
	for j, pos := range positions {
		c, i := src.slot(pos, key.idx)
		if c.missing(i) {
			positions[j] = null | pos
			continue
		}
		w := c.orderPrefix(i)
		code := w - lo
		if key.descending {
			code = hi - w
		}
		positions[j] = present | int(code>>shift)<<width | pos
	}
	slices.Sort(positions)
	mask := (1 << width) - 1
	if shift == 0 && class != layoutVarbytes {
		// The code is exact. Only the remaining keys can break ties.
		if len(order) == 1 {
			for j := range positions {
				positions[j] &= mask
			}
			return
		}
		compare = src.positionCompare(order[1:])
	}
	// Prefix collisions include truncated text, wide ranks with discarded
	// bits and equal leading values followed by further ORDER BY keys.
	for start := 0; start < len(positions); {
		code := positions[start] >> width
		end := start
		for end < len(positions) && positions[end]>>width == code {
			positions[end] &= mask
			end++
		}
		if end > start+1 {
			slices.SortFunc(positions[start:end], compare)
		}
		start = end
	}
}

// Non-NULL only. Zero padding preserves byte order up to ties, including
// a short string followed by one or more zero bytes in a longer key.
func (c *batchColumn) orderPrefix(i int) uint64 {
	switch c.class {
	case layoutVarbytes:
		key := c.text[i]
		if len(key) >= 8 {
			return binary.BigEndian.Uint64(key)
		}
		var prefix [8]byte
		copy(prefix[:], key)
		return binary.BigEndian.Uint64(prefix[:])
	case layoutFloat32, layoutFloat64:
		return float64OrderWord(math.Float64bits(c.number(i)))
	case layoutBool:
		return c.bit(i)
	default:
		return integerWord(c.integer(i), 8)
	}
}
