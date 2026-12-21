package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
	"slices"
	"sync/atomic"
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
	longest := 0
	for _, pos := range positions {
		c, i := src.slot(pos, key.idx)
		if c.missing(i) {
			hasNull = true
			continue
		}
		var w uint64
		if class == layoutVarbytes {
			v := c.textAt(i)
			longest = max(longest, len(v))
			w = textOrderWord(v)
		} else {
			w = c.orderPrefix(i)
		}
		lo, hi = min(lo, w), max(hi, w)
	}
	// Skip only bytes common to every zero-padded prefix. Bound
	// the newly exposed bytes without a third pass over the spans.
	skip := 0
	if longest > 8 {
		skip = min(longest-8, bits.LeadingZeros64(lo^hi)/8)
		lo <<= 8 * skip
		hi = ^(^hi << (8 * skip))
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
	keyBits := width + bits.Len(uint(top))
	narrow := top <= math.MaxUint16 && keyBits <= 32
	radix := (len(positions) >= 2048 || narrow && len(positions) >= 1024) &&
		slices.IsSorted(positions)
	for j, pos := range positions {
		c, i := src.slot(pos, key.idx)
		if c.missing(i) {
			positions[j] = null<<width | pos
			continue
		}
		var w uint64
		if class == layoutVarbytes {
			v := c.textAt(i)
			w = textOrderWord(v[min(len(v), skip):])
		} else {
			w = c.orderPrefix(i)
		}
		code := w - lo
		if key.descending {
			code = hi - w
		}
		positions[j] = (present+int(code>>shift))<<width | pos
	}
	switch {
	case !radix:
		slices.Sort(positions)
	case slices.IsSortedFunc(positions, func(a, b int) int { return b - a }):
		slices.Reverse(positions)
	case narrow:
		radixPositions(positions, width, top)
	default:
		wideRadixPositions(positions, width, keyBits)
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

// Padding preserves byte order up to ties, including a short string
// followed by one or more zero bytes in a longer key.
func textOrderWord(key []byte) uint64 {
	if len(key) >= 8 {
		return binary.BigEndian.Uint64(key)
	}
	var prefix [8]byte
	copy(prefix[:], key)
	return binary.BigEndian.Uint64(prefix[:])
}

// Fixed-width, non-NULL keys only.
func (c *batchColumn) orderPrefix(i int) uint64 {
	switch c.class {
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

// A sort borrows one 128 KiB buffer across all buckets. Keep at most
// one idle buffer across sessions, even after a burst of parallel sorts.
type wideRadixScratch [16384]int

var idleRadixScratch atomic.Pointer[wideRadixScratch]

func wideRadixPositions(positions []int, width, keyBits int) {
	scratch := idleRadixScratch.Swap(nil)
	if scratch == nil {
		scratch = new(wideRadixScratch)
	}
	scratch.sort(positions, width, keyBits)
	// Packed text prefixes may contain user data.
	clear(scratch[:min(len(positions), len(scratch))])
	idleRadixScratch.Store(scratch)
}

// Sort bits [low, high). Above high all items in this bucket agree.
// Initially low skips the already ordered source ordinals.
func (scratch *wideRadixScratch) sort(positions []int, low, high int) {
	if len(positions) <= len(scratch) {
		scratch.scatter(positions, low, high)
		return
	}
	// Split on the next four high bits. Unique packed positions
	// require at least 15 remaining bits for an oversized bucket.
	shift := high - 4
	ends := splitRadixPositions(positions, shift)
	start := 0
	for _, end := range ends {
		// The in-place split can shuffle ties. Include the ordinal
		// in every subsequent sort to recover the stable order.
		if end-start >= 1024 {
			scratch.sort(positions[start:end], 0, shift)
		} else if end-start > 1 {
			slices.Sort(positions[start:end])
		}
		start = end
	}
}

// Stable byte passes alternate between the bucket and the shared buffer.
// A constant digit needs no pass and leaves the current input in place.
func (scratch *wideRadixScratch) scatter(positions []int, low, high int) {
	from, to := positions, scratch[:len(positions)]
	for shift := low; shift < high; shift += 8 {
		var next [256]int
		for _, p := range from {
			next[byte(p>>shift)]++
		}
		if next[byte(from[0]>>shift)] == len(from) {
			continue
		}
		offset := 0
		for i, count := range next {
			next[i] = offset
			offset += count
		}
		for _, p := range from {
			b := byte(p >> shift)
			to[next[b]] = p
			next[b]++
		}
		from, to = to, from
	}
	if &from[0] != &positions[0] {
		copy(positions, from)
	}
}

// Move each item directly to the next free slot of its bucket. Follow
// displaced items until the cycle returns to the bucket being filled.
func splitRadixPositions(positions []int, shift int) [16]int {
	var ends, next [16]int
	for _, p := range positions {
		ends[(p>>shift)&15]++
	}
	total := 0
	for i, n := range ends {
		next[i] = total
		total += n
		ends[i] = total
	}
	for i, end := range ends {
		for next[i] < end {
			j := next[i]
			p := positions[j]
			for b := (p >> shift) & 15; b != i; b = (p >> shift) & 15 {
				k := next[b]
				p, positions[k] = positions[k], p
				next[b]++
			}
			positions[j] = p
			next[i]++
		}
	}
	return ends
}
