//go:build goexperiment.simd

package jed

import "simd"

func leafRange32(body []byte, f rangeFold32) (int, int64) {
	var counts simd.Uint32s
	var sums simd.Uint64s
	var matches [16]uint32
	var totals [8]uint64
	n := counts.Len()
	stride := 4 * n
	if simd.Emulated() || n > len(matches) || len(body) < 2*stride {
		return scalarRange32(body, f)
	}
	start := simd.BroadcastUint32s(f.start)
	span := simd.BroadcastUint32s(f.span)
	one := simd.BroadcastUint32s(1)
	low := simd.BroadcastUint64s(0xffffffff)
	for len(body) >= stride {
		x := simd.LoadUint8s(body).ReshapeToUint16s().RotateAllLeft(8).ReshapeToUint32s().RotateAllLeft(16)
		keep := x.Sub(start).LessEqual(span)
		counts = counts.Add(one.Masked(keep))
		if f.sum {
			// Add the two zero-extended halves of each pair. A batch's
			// unsigned total is below 2^40. Undo the bias once at the end.
			pair := x.Masked(keep).ReshapeToUint64s()
			sums = sums.Add(pair.And(low)).Add(pair.ShiftAllRight(32))
		}
		body = body[stride:]
	}
	counts.Store(matches[:])
	count := 0
	for _, c := range matches[:n] {
		count += int(c)
	}
	var sum int64
	if f.sum {
		sums.Store(totals[:])
		for _, s := range totals[:n/2] {
			sum += int64(s)
		}
		sum -= int64(count) << 31
	}
	finishLeafVector()
	tailCount, tailSum := scalarRange32(body, f)
	return count + tailCount, sum + tailSum
}
