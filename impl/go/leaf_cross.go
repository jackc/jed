package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// crossLeaf32 applies a comparison to the predicate column at the same row
// positions. The two NULL bitmaps must never be compacted independently.
type crossLeaf32 struct {
	filter *paxRegion
	plain  bool
}

func (c crossLeaf32) fold(f rangeFold32, values *leafRun32, first int, nulls []byte, accs []*acc, m *costMeter) (int, bool) {
	rows := values.n
	if !f.canFold(rows, accs, m) {
		return 0, false
	}
	var kept, count int
	var sum int64
	if c.plain && (!f.sum || values.width == 4) {
		body := c.filter.body[first*4 : (first+rows)*4]
		if f.sum {
			count, sum = leafCrossSum32(body, values.body, f)
		} else {
			count, _ = leafRange32(body, f)
		}
		kept = count
	} else {
		// Mask positions within this run. The value run already stops at
		// its next exception. The predicate can have exceptions elsewhere.
		var match [32]byte
		kept, count = c.selectRows(first, rows, f, nulls, &match)
		if f.sum && count != 0 {
			sum = values.selectedSum(&match, count)
		}
	}
	m.Charge(int64(rows) * f.charge)
	addCountsAndSum(accs, kept, count, sum)
	return kept, true
}

// All lanes are unsigned. A plain word has an implicit base of zero.
// The largest possible total for 256 slots fits in 40 bits.
func (r *leafRun32) selectedSum(match *[32]byte, count int) int64 {
	base := int64(r.base) - 1<<31
	if r.width == 0 {
		return int64(count) * base
	}
	// Sparse selections can visit just the set bits before SIMD dispatch.
	if count*8 <= r.n {
		return scalarSelectedTotal(r, match, 0) + int64(count)*base
	}
	// At most one rejection per eight slots on average. The unfiltered
	// reduction plus a sparse correction avoids scanning every set bit.
	if (r.n-count)*8 <= r.n {
		all := rangeFold32{sum: true, span: math.MaxUint32}
		var sum int64
		if r.width == 4 {
			_, sum = leafRange32(r.body, all)
		} else {
			_, sum = r.offsetCountSum(all)
		}
		if count != r.n {
			excluded := r.excluded(match)
			sum -= scalarSelectedTotal(r, &excluded, 0) + int64(r.n-count)*base
		}
		return sum
	}
	return leafSelectedTotal(r, match) + int64(count)*base
}

// Sum only selected slots at or after first. Taking the lowest set bit
// first visits each word backwards. canFold has checked every prefix.
func scalarSelectedTotal(r *leafRun32, match *[32]byte, first int) int64 {
	var total int64
	for j := first &^ 63; j < r.n; j += 64 {
		b := binary.BigEndian.Uint64(match[j/8:])
		if j < first {
			b &= math.MaxUint64 >> (first - j)
		}
		for ; b != 0; b &= b - 1 {
			i := j + 63 - bits.TrailingZeros64(b)
			switch r.width {
			case 1:
				total += int64(r.body[i])
			case 2:
				total += int64(binary.BigEndian.Uint16(r.body[2*i:]))
			case 4:
				total += int64(binary.BigEndian.Uint32(r.body[4*i:]))
			}
		}
	}
	return total
}

// Write raw matches into a zeroed bitmap. The caller applies NULLs
// according to the surrounding boolean expression.
func (r *paxRegion) matchRows32(first, rows int, f rangeFold32, match *[32]byte) {
	if r.isFOR {
		r.matchOffsets(first, rows, f, match)
	} else if r.width == 2 {
		f.matchOffsets(r.body[first*2:(first+rows)*2], 2, r.bias32(), match[:(rows+7)/8])
	} else {
		leafPlainMatches(r.body[first*4:(first+rows)*4], f, match)
	}
}

// Return the counts before and after excluding NULL aggregate inputs.
// In the zeroed bitmap set only the bits for present matching values.
func (c crossLeaf32) selectRows(first, rows int, f rangeFold32, nulls []byte, match *[32]byte) (kept, count int) {
	r := c.filter
	r.matchRows32(first, rows, f, match)
	// The scratch bitmap holds four full words, even for a partial run.
	for j := 0; j < rows; j += 64 {
		window := uint64(math.MaxUint64) << (64 - min(64, rows-j))
		b := binary.BigEndian.Uint64(match[j/8:]) & window
		b &^= leafBitmapWord(r.bitmap, first+j)
		kept += bits.OnesCount64(b)
		if nulls != nil {
			b &^= leafBitmapWord(nulls, first+j)
		}
		count += bits.OnesCount64(b)
		binary.BigEndian.PutUint64(match[j/8:], b)
	}
	return kept, count
}

// Intersect the circular uint32 interval with [0, limit]. If the
// start is above the limit, only a wrapped low end can match.
func (f rangeFold32) matchOffsets(body []byte, w int, base uint32, dst []byte) {
	limit := uint32(1)<<(8*w) - 1
	lo := f.start - base
	hi := lo + f.span
	if lo <= limit || hi < lo {
		if lo > limit {
			lo = 0
		}
		span := (min(hi, limit) - lo) & limit
		if span == limit { // Includes matching constant runs.
			for i := range dst {
				dst[i] = 0xff
			}
		} else {
			leafOffsetMatches(body, w, lo, span, dst)
		}
	}
}

// The predicate's exceptions need not coincide with the aggregate column's.
func (r *paxRegion) matchOffsets(first, rows int, f rangeFold32, match *[32]byte) {
	w := int(r.forBW)
	f.start -= r.bias32()
	f.matchOffsets(r.packed[first*w:(first+rows)*w], w, uint32(r.forBase), match[:(rows+7)/8])
	for k := 0; r.exc != nil && k < len(r.exc.rows)/2; k++ {
		j := int(binary.BigEndian.Uint16(r.exc.rows[2*k:])) - first
		if j < 0 || j >= rows {
			continue
		}
		bit := byte(0x80 >> (j % 8))
		if r.exception32(k)-f.start <= f.span {
			match[j/8] |= bit
		} else {
			match[j/8] &^= bit
		}
	}
}

// Read up to 64 MSB-first bits even when a run begins mid-byte or ends
// in the last few bytes of the page bitmap.
func leafBitmapWord(bitmap []byte, row int) uint64 {
	i, shift := row/8, row%8
	var b uint64
	if len(bitmap)-i >= 8 {
		b = binary.BigEndian.Uint64(bitmap[i:])
	} else {
		var tail [8]byte
		copy(tail[:], bitmap[i:])
		b = binary.BigEndian.Uint64(tail[:])
	}
	b <<= shift
	if shift != 0 && i+8 < len(bitmap) {
		b |= uint64(bitmap[i+8]) >> (8 - shift)
	}
	return b
}

func scalarOffsetMatches(body []byte, w int, lo, span uint32, match []byte) {
	limit := uint32(1)<<(8*w) - 1
	for i := range match {
		var b byte
		for j := 0; j < 8 && len(body) != 0; j++ {
			x := uint32(body[0])
			if w == 2 {
				x = uint32(binary.BigEndian.Uint16(body))
			}
			if (x-lo)&limit <= span {
				b |= 0x80 >> j
			}
			body = body[w:]
		}
		match[i] = b
	}
}

// Both inputs are plain, equally long runs of present sign-flipped words.
func scalarCrossSum32(filter, values []byte, f rangeFold32) (count int, sum int64) {
	for len(filter) >= 4 {
		match := 0
		if binary.BigEndian.Uint32(filter)-f.start <= f.span {
			match = 1
		}
		count += match
		sum += int64(match) * int64(binary.BigEndian.Uint32(values))
		filter, values = filter[4:], values[4:]
	}
	return count, sum - int64(count)<<31
}
