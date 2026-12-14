package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// crossLeaf32 applies a comparison to a separate column at the same row
// positions. The two NULL bitmaps must never be compacted independently.
type crossLeaf32 struct {
	filter *paxRegion
	plain  bool
}

func (c crossLeaf32) fold(f rangeFold32, values *leafRun32, first int, nulls []byte, dst *[256 * 4]byte, accs []*acc, m *costMeter) (int, bool) {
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
		var skip [32]byte
		kept, count = c.selectRows(first, rows, f, nulls, &skip)
		if f.sum && count != 0 {
			selected := *values
			if count != rows {
				selected = values.selectPresent(skip[:], 0, dst)
			}
			all := rangeFold32{sum: true, span: math.MaxUint32}
			if selected.width == 4 {
				_, sum = leafRange32(selected.body, all)
			} else {
				_, sum = selected.offsetCountSum(all)
			}
		}
	}
	m.Charge(int64(rows) * f.charge)
	addCountsAndSum(accs, kept, count, sum)
	return kept, true
}

// Return the counts before and after excluding NULL aggregate inputs.
// Mark both rejected rows and NULL aggregate inputs in skip.
func (c crossLeaf32) selectRows(first, rows int, f rangeFold32, nulls []byte, skip *[32]byte) (kept, count int) {
	r := c.filter
	if r.isFOR {
		return r.selectOffsets(first, rows, f, nulls, skip)
	}
	for j := 0; j < rows; j++ {
		i := first + j
		bit := byte(0x80 >> (i % 8))
		if r.bitmap[i/8]&bit == 0 {
			x := binary.BigEndian.Uint32(r.body[i*4:])
			if x-f.start <= f.span {
				kept++
				if nulls == nil || nulls[i/8]&bit == 0 {
					count++
					continue
				}
			}
		}
		skip[j/8] |= 0x80 >> (j % 8)
	}
	return kept, count
}

// Use skip as a temporary match bitmap. The predicate's exceptions need
// not coincide with those of the aggregate column.
func (r *paxRegion) selectOffsets(first, rows int, f rangeFold32, nulls []byte, skip *[32]byte) (kept, count int) {
	w := r.forBW
	match := skip[:(rows+7)/8]
	// Intersect the circular uint32 interval with [0, limit]. If the
	// start is above the limit, only a wrapped low end can match.
	limit := uint32(1)<<(8*w) - 1
	lo := f.start - uint32(r.forBase)
	hi := lo + f.span
	if lo <= limit || hi < lo {
		if lo > limit {
			lo = 0
		}
		span := (min(hi, limit) - lo) & limit
		if span == limit { // Includes matching constant runs.
			for i := range match {
				match[i] = 0xff
			}
		} else {
			leafOffsetMatches(r.forOff[first*w:(first+rows)*w], w, lo, span, match)
		}
	}
	for k := 0; k < len(r.pfRows)/2; k++ {
		j := int(binary.BigEndian.Uint16(r.pfRows[2*k:])) - first
		if j < 0 || j >= rows {
			continue
		}
		bit := byte(0x80 >> (j % 8))
		if binary.BigEndian.Uint32(r.pfBodies[4*k:])-f.start <= f.span {
			match[j/8] |= bit
		} else {
			match[j/8] &^= bit
		}
	}
	// The scratch bitmap holds four full words, even for a partial run.
	for j := 0; j < rows; j += 64 {
		window := uint64(math.MaxUint64) << (64 - min(64, rows-j))
		b := binary.BigEndian.Uint64(skip[j/8:]) & window
		b &^= leafBitmapWord(r.bitmap, first+j)
		kept += bits.OnesCount64(b)
		if nulls != nil {
			b &^= leafBitmapWord(nulls, first+j)
		}
		count += bits.OnesCount64(b)
		binary.BigEndian.PutUint64(skip[j/8:], window&^b)
	}
	return kept, count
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
