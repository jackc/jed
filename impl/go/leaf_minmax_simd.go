//go:build goexperiment.simd

package jed

import "simd"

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
