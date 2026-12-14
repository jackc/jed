package jed

import (
	"encoding/binary"
	"math"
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
		kept = c.selectRows(first, rows, f, nulls, &skip)
		selected := values.selectPresent(skip[:], 0, dst)
		count = selected.n
		if f.sum && count != 0 {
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

// Return the number of rows surviving WHERE, marking both rejected rows
// and NULL aggregate inputs in skip. Never read a NULL slot's contents.
func (c crossLeaf32) selectRows(first, rows int, f rangeFold32, nulls []byte, skip *[32]byte) int {
	r := c.filter
	kept := 0
	for j := 0; j < rows; j++ {
		i := first + j
		bit := byte(0x80 >> (i % 8))
		if r.bitmap[i/8]&bit == 0 {
			var x uint32
			if r.isFOR {
				x = uint32(r.forValue(i))
			} else {
				x = binary.BigEndian.Uint32(r.body[i*4:])
			}
			if x-f.start <= f.span {
				kept++
				if nulls == nil || nulls[i/8]&bit == 0 {
					continue
				}
			}
		}
		skip[j/8] |= 0x80 >> (j % 8)
	}
	return kept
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
