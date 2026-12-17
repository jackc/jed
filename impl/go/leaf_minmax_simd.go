package jed

import (
	"encoding/binary"
	"math"
	"simd"
)

// Reshape groups bytes low-first. Exchanging bytes in each halfword and then
// the halfwords restores the page's big-endian order without an unsafe cast.
func loadLeaf32(body []byte) simd.Uint32s {
	return simd.LoadUint8s(body).ReshapeToUint16s().RotateAllLeft(8).ReshapeToUint32s().RotateAllLeft(16)
}

// leafMinMax32 keeps two vector accumulators, folding their lanes just once.
func leafMinMax32(body []byte) (uint32, uint32) {
	var hi simd.Uint32s
	n := hi.Len()
	stride := 4 * n
	if len(body) < 2*stride {
		return scalarMinMax32(body)
	}
	lo := simd.BroadcastUint32s(^uint32(0))
	for len(body) >= stride {
		x := loadLeaf32(body)
		lo = lo.Min(x)
		hi = hi.Max(x)
		body = body[stride:]
	}
	l, h := lo.ReduceMin(), hi.ReduceMax()
	if len(body) != 0 {
		a, b := scalarMinMax32(body)
		l, h = min(l, a), max(h, b)
	}
	return l, h
}

// Both plain runs are non-NULL. Count the matches for aggregate charges
// while using the same mask to exclude rejected lanes from both extrema.
func leafFilteredMinMax32(filter, values []byte, f rangeFold32) (uint32, uint32, int) {
	l, h, count := uint32(math.MaxUint32), uint32(0), 0
	var counts, hi simd.Uint32s
	stride := 4 * counts.Len()
	if len(filter) >= stride {
		same := &filter[0] == &values[0]
		start := simd.BroadcastUint32s(f.start)
		span := simd.BroadcastUint32s(f.span)
		one := simd.BroadcastUint32s(1)
		top := simd.BroadcastUint32s(math.MaxUint32)
		lo := top
		for len(filter) >= stride {
			x := loadLeaf32(filter)
			keep := x.Sub(start).LessEqual(span)
			if !same {
				x = loadLeaf32(values)
			}
			counts = counts.Add(one.Masked(keep))
			lo = lo.Min(x.IfElse(keep, top))
			hi = hi.Max(x.Masked(keep))
			filter, values = filter[stride:], values[stride:]
		}
		l, h, count = lo.ReduceMin(), hi.ReduceMax(), int(counts.ReduceSum())
	}
	for len(filter) >= 4 {
		if binary.BigEndian.Uint32(filter)-f.start <= f.span {
			x := binary.BigEndian.Uint32(values)
			l, h = min(l, x), max(h, x)
			count++
		}
		filter, values = filter[4:], values[4:]
	}
	return l, h, count
}

// Each lane holds one plain word, two halfwords or four bytes. The low
// slot is the last row of the lane in big-endian storage. Move left in
// the presence bitmap as we shift the next slot down.
func leafPresentMinMax(r *leafRun32, present *[32]byte) (uint32, uint32) {
	var lanes [16]uint32
	var hi simd.Uint32s
	n := hi.Len()
	per := 4 / r.width
	step := n * per
	if n > len(lanes) || 32%step != 0 || r.n < 2*step {
		return scalarPresentMinMax(r, present, 0)
	}
	for i := range n {
		lanes[i] = 1 << (32 - (i+1)*per)
	}
	last := simd.LoadUint32s(lanes[:])
	top := simd.BroadcastUint32s(math.MaxUint32)
	lo := top
	i := 0
	if r.width == 4 {
		// The next n presence bits occupy the high end of word.
		full := uint32(math.MaxUint32) << (32 - n)
		for ; i+n <= r.n; i += n {
			word := binary.BigEndian.Uint32(present[i/32*4:]) << (i % 32)
			x := loadLeaf32(r.body[4*i:])
			if word >= full {
				lo = lo.Min(x)
				hi = hi.Max(x)
				continue
			}
			keep := simd.BroadcastUint32s(word).And(last).Equal(last)
			lo = lo.Min(x.IfElse(keep, top))
			hi = hi.Max(x.Masked(keep))
		}
	} else {
		mask := simd.BroadcastUint32s(1<<(8*r.width) - 1)
		for ; i+step <= r.n; i += step {
			word := binary.BigEndian.Uint32(present[i/32*4:]) << (i % 32)
			valid := simd.BroadcastUint32s(word)
			x := loadLeaf32(r.body[i*r.width:])
			bit := last
			for j := 0; j < per; j++ {
				keep := valid.And(bit).Equal(bit)
				slot := x.And(mask)
				lo = lo.Min(slot.IfElse(keep, top))
				hi = hi.Max(slot.Masked(keep))
				bit = bit.ShiftAllLeft(1)
				if r.width == 1 {
					x = x.ShiftAllRight(8)
				} else {
					x = x.ShiftAllRight(16)
				}
			}
		}
	}
	l, h := lo.ReduceMin(), hi.ReduceMax()
	if i != r.n {
		a, b := scalarPresentMinMax(r, present, i)
		l, h = min(l, a), max(h, b)
	}
	return l, h
}
