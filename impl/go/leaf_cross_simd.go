//go:build goexperiment.simd

package jed

import "simd"

// The comparison mask selects the corresponding lanes of the value column.
func leafCrossSum32(filter, values []byte, f rangeFold32) (int, int64) {
	var counts simd.Uint32s
	var sums simd.Uint64s
	var matches [16]uint32
	var totals [8]uint64
	n := counts.Len()
	stride := 4 * n
	if simd.Emulated() || n > len(matches) || len(filter) < 2*stride {
		return scalarCrossSum32(filter, values, f)
	}
	start := simd.BroadcastUint32s(f.start)
	span := simd.BroadcastUint32s(f.span)
	one := simd.BroadcastUint32s(1)
	for len(filter) >= stride {
		keep := loadLeaf32(filter).Sub(start).LessEqual(span)
		counts = counts.Add(one.Masked(keep))
		sums = addLeaf32(sums, loadLeaf32(values).Masked(keep))
		filter, values = filter[stride:], values[stride:]
	}
	counts.Store(matches[:])
	count := 0
	for _, c := range matches[:n] {
		count += int(c)
	}
	sums.Store(totals[:])
	var sum int64
	for _, s := range totals[:n/2] {
		sum += int64(s)
	}
	finishLeafVector()
	tailCount, tailSum := scalarCrossSum32(filter, values, f)
	return count + tailCount, sum - int64(count)<<31 + tailSum
}
