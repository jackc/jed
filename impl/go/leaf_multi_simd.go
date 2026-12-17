package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
	"simd"
)

// Reduce the predicate column and pack its matches for the remaining
// columns. Each lane holds one word, two halfwords or four bytes.
// The last slot in each big-endian word occupies its lowest bits.
func leafShared32(r *leafRun32, present, match *[32]byte, f rangeFold32) leafStats32 {
	stats := leafStats32{lo: math.MaxUint32}
	var hi, sums simd.Uint32s
	var wide simd.Uint64s
	var lanes [2 * maxLeafSumLanes]uint32
	n := hi.Len()
	per := 4 / r.width
	step := per * n
	if n > len(lanes) || 32%step != 0 || r.n < step {
		stats.tail(r, nil, present, f, 0, match)
		return stats
	}
	for j := range n {
		lanes[j] = 1 << (32 - (j+1)*per)
	}
	last := simd.LoadUint32s(lanes[:])
	mask := simd.BroadcastUint32s(1<<(8*r.width) - 1)
	top := simd.BroadcastUint32s(math.MaxUint32)
	lo := top
	start, span := simd.BroadcastUint32s(f.start), simd.BroadcastUint32s(f.span)
	i := 0
	for ; i+step <= r.n; i += step {
		at := i / 32 * 4
		valid := simd.BroadcastUint32s(binary.BigEndian.Uint32(present[at:]) << (i % 32))
		x := loadLeaf32(r.body[i*r.width:])
		bit := last
		var matches simd.Uint32s
		for j := 0; j < per; j++ {
			slot := x.And(mask)
			keep := slot.Sub(start).LessEqual(span).And(valid.And(bit).Equal(bit))
			matches = matches.Or(bit.Masked(keep))
			lo = lo.Min(slot.IfElse(keep, top))
			slot = slot.Masked(keep)
			hi = hi.Max(slot)
			if f.sum {
				if r.width == 4 {
					wide = addLeaf32(wide, slot)
				} else {
					sums = sums.Add(slot)
				}
			}
			bit = bit.ShiftAllLeft(1)
			if r.width == 1 {
				x = x.ShiftAllRight(8)
			} else {
				x = x.ShiftAllRight(16)
			}
		}
		// Distinct bit weights make the horizontal sum a bitmap.
		word := matches.ReduceSum() >> (i % 32)
		stats.count += bits.OnesCount32(word)
		binary.BigEndian.PutUint32(match[at:], binary.BigEndian.Uint32(match[at:])|word)
	}
	stats.lo, stats.hi = lo.ReduceMin(), hi.ReduceMax()
	if f.sum {
		if r.width == 4 {
			stats.sum = sumLeaf64(wide)
		} else {
			stats.sum = int64(sums.ReduceSum())
		}
	}
	if i != r.n {
		stats.tail(r, nil, present, f, i, match)
	}
	return stats
}
