//go:build go1.28 && goexperiment.simd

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
	var lanes [16]uint32
	var hi simd.Uint32s
	n := hi.Len()
	stride := 4 * n
	if simd.Emulated() || n > len(lanes) || len(body) < 2*stride {
		return scalarMinMax32(body)
	}
	lo := simd.BroadcastUint32s(^uint32(0))
	for len(body) >= stride {
		x := loadLeaf32(body)
		lo = lo.Min(x)
		hi = hi.Max(x)
		body = body[stride:]
	}
	l, h := ^uint32(0), uint32(0)
	if len(body) != 0 {
		l, h = scalarMinMax32(body)
	}
	lo.Store(lanes[:])
	for _, x := range lanes[:n] {
		l = min(l, x)
	}
	hi.Store(lanes[:])
	for _, x := range lanes[:n] {
		h = max(h, x)
	}
	finishLeafVector()
	return l, h
}

// Each lane holds one plain word, two halfwords or four bytes. The low
// slot is the last row of the lane in big-endian storage. Move left in
// the presence bitmap as we shift the next slot down.
func leafPresentMinMax(r *leafRun32, present *[32]byte, count int) (uint32, uint32) {
	var lanes [16]uint32
	var hi simd.Uint32s
	n := hi.Len()
	per := 4 / r.width
	step := n * per
	if simd.Emulated() || n > len(lanes) || 32%step != 0 || r.n < 2*step || count*8 <= r.n {
		return r.scalarMinMax(present, count)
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
	l, h := uint32(math.MaxUint32), uint32(0)
	lo.Store(lanes[:])
	for _, x := range lanes[:n] {
		l = min(l, x)
	}
	hi.Store(lanes[:])
	for _, x := range lanes[:n] {
		h = max(h, x)
	}
	finishLeafVector()
	if i != r.n {
		a, b := scalarPresentMinMax(r, present, i)
		l, h = min(l, a), max(h, b)
	}
	return l, h
}
