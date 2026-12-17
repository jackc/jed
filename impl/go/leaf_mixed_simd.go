package jed

import (
	"encoding/binary"
	"math"
	"simd"
)

// Reduce every requested aggregate before loading the next vector. Plain
// sums need wide lanes. Even 256 maximum two-byte offsets fit in uint32.
func leafMixed32(r *leafRun32, filter []byte, selected *[32]byte, f rangeFold32) leafStats32 {
	stats := leafStats32{lo: math.MaxUint32}
	var counts, sums, hi simd.Uint32s
	var wide simd.Uint64s
	var lanes [2 * maxLeafSumLanes]uint32
	n := counts.Len()
	per := 4 / r.width
	step := per * n
	if n > len(lanes) || r.n < step || selected != nil && 32%step != 0 {
		stats.tail(r, filter, selected, f, 0, nil)
		return stats
	}
	var last simd.Uint32s
	if selected != nil {
		for j := range n {
			lanes[j] = 1 << (32 - (j+1)*per)
		}
		last = simd.LoadUint32s(lanes[:])
	}
	top := simd.BroadcastUint32s(math.MaxUint32)
	lo := top
	one := simd.BroadcastUint32s(1)
	start, span := simd.BroadcastUint32s(f.start), simd.BroadcastUint32s(f.span)
	mask := simd.BroadcastUint32s(1<<(8*r.width) - 1)
	densePlain := r.width == 4 && selected == nil && f.span == math.MaxUint32
	i := 0
	for ; i+step <= r.n; i += step {
		x := loadLeaf32(r.body[i*r.width:])
		var valid simd.Uint32s
		if selected != nil {
			word := binary.BigEndian.Uint32(selected[i/32*4:]) << (i % 32)
			valid = simd.BroadcastUint32s(word)
		}
		if r.width == 4 {
			if densePlain {
				lo, hi = lo.Min(x), hi.Max(x)
				if f.sum {
					wide = addLeaf32(wide, x)
				}
				continue
			}
			key := x
			if filter != nil {
				key = loadLeaf32(filter[4*i:])
			}
			keep := key.Sub(start).LessEqual(span)
			if selected != nil {
				keep = keep.And(valid.And(last).Equal(last))
			}
			counts = counts.Add(one.Masked(keep))
			lo = lo.Min(x.IfElse(keep, top))
			x = x.Masked(keep)
			hi = hi.Max(x)
			if f.sum {
				wide = addLeaf32(wide, x)
			}
			continue
		}
		// The lowest offset is the last row in the big-endian word.
		bit := last
		for j := 0; j < per; j++ {
			off := x.And(mask)
			keep := off.Sub(start).LessEqual(span)
			if selected != nil {
				keep = keep.And(valid.And(bit).Equal(bit))
				bit = bit.ShiftAllLeft(1)
			}
			counts = counts.Add(one.Masked(keep))
			lo = lo.Min(off.IfElse(keep, top))
			off = off.Masked(keep)
			hi = hi.Max(off)
			if f.sum {
				sums = sums.Add(off)
			}
			if r.width == 1 {
				x = x.ShiftAllRight(8)
			} else {
				x = x.ShiftAllRight(16)
			}
		}
	}
	if densePlain {
		stats.count = i
	} else {
		stats.count = int(counts.ReduceSum())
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
		stats.tail(r, filter, selected, f, i, nil)
	}
	return stats
}
