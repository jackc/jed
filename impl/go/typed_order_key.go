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
	hasNull := false
	for _, pos := range positions {
		c, i := src.slot(pos, key.idx)
		if c.missing(i) {
			hasNull = true
			continue
		}
		w := c.orderPrefix(i)
		lo, hi = min(lo, w), max(hi, w)
	}
	if lo >= hi {
		slices.SortFunc(positions, compare)
		return
	}
	shift := max(0, bits.Len64(hi-lo)-available)
	// Put NULL immediately outside the rank range. A distant flag bit
	// would need an extra radix pass even for a small nullable column.
	top := int((hi - lo) >> shift)
	null, present := 0, 0
	if hasNull {
		top++
		if key.nullsFirst {
			present = 1
		} else {
			null = top
		}
	}
	// Stable rank passes preserve the ordinal only for source-ordered
	// positions. A heap can return its survivors in arbitrary order.
	radix := len(positions) >= 1024 && top <= math.MaxUint16 &&
		width+bits.Len(uint(top)) <= 32 && slices.IsSorted(positions)
	for j, pos := range positions {
		c, i := src.slot(pos, key.idx)
		if c.missing(i) {
			positions[j] = null<<width | pos
			continue
		}
		w := c.orderPrefix(i)
		code := w - lo
		if key.descending {
			code = hi - w
		}
		positions[j] = (present+int(code>>shift))<<width | pos
	}
	if radix {
		radixPositions(positions, width, top)
	} else {
		slices.Sort(positions)
	}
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

// radixPositions sorts the one or two rank bytes above the ordinal.
// Each packed item fits in 32 bits, so the high halves of the same
// vector can hold the first pass while the low halves are still live.
func radixPositions(positions []int, width, top int) {
	// Preserve the linear reverse-order shortcut of slices.Sort.
	if slices.IsSortedFunc(positions, func(a, b int) int { return b - a }) {
		slices.Reverse(positions)
		return
	}
	// The position width is at most 31 bits, so counts fit in uint32.
	var low, high [256]uint32
	for _, p := range positions {
		low[byte(p>>width)]++
		high[byte(p>>(width+8))]++
	}
	var x, y uint32
	for i := range low {
		x, low[i] = x+low[i], x
		y, high[i] = y+high[i], y
	}
	for _, v := range positions {
		p := uint32(v)
		b := byte(p >> width)
		positions[low[b]] |= int(uint64(p) << 32)
		low[b]++
	}
	if top <= math.MaxUint8 {
		for i, v := range positions {
			positions[i] = int(uint64(v) >> 32)
		}
		return
	}
	// Scatter back into the low halves without disturbing unread input.
	for _, v := range positions {
		p := uint64(v) >> 32
		b := byte(p >> (width + 8))
		j := high[b]
		positions[j] = int(uint64(positions[j])&^math.MaxUint32 | p)
		high[b]++
	}
	for i, v := range positions {
		positions[i] = int(uint32(v))
	}
}
