//go:build go1.28 && goexperiment.simd

package jed

import (
	"encoding/binary"
	"math/bits"
	"simd"
)

func leafNullableRange(r *leafRun32, f rangeFold32, match *[32]byte) (int, int64) {
	if r.width == 4 {
		return leafNullablePlain(r, f, match)
	}
	// The value run already stops at each stored exception.
	var offsets [32]byte
	f.matchOffsets(r.body, r.width, r.base, offsets[:(r.n+7)/8])
	count := 0
	for i := 0; i < r.n; i += 64 {
		b := binary.BigEndian.Uint64(match[i/8:]) & binary.BigEndian.Uint64(offsets[i/8:])
		count += bits.OnesCount64(b)
		binary.BigEndian.PutUint64(match[i/8:], b)
	}
	if !f.sum || count == 0 {
		return count, 0
	}
	return count, r.selectedSum(match, count)
}

// Intersect the comparison with one presence bit per plain lane before
// either reduction. The first row in each bitmap word is its high bit.
func leafNullablePlain(r *leafRun32, f rangeFold32, present *[32]byte) (int, int64) {
	var counts simd.Uint32s
	var sums simd.Uint64s
	var lanes [16]uint32
	var totals [8]uint64
	n := counts.Len()
	if simd.Emulated() || n > len(lanes) || 32%n != 0 || r.n < 2*n {
		return r.scalarNullableRange(f, present, 0)
	}
	for i := range n {
		lanes[i] = 1 << (31 - i)
	}
	laneBits := simd.LoadUint32s(lanes[:])
	start := simd.BroadcastUint32s(f.start)
	span := simd.BroadcastUint32s(f.span)
	one := simd.BroadcastUint32s(1)
	i := 0
	for ; i+n <= r.n; i += n {
		word := binary.BigEndian.Uint32(present[i/32*4:]) << (i % 32)
		valid := simd.BroadcastUint32s(word).And(laneBits).Equal(laneBits)
		x := loadLeaf32(r.body[4*i:])
		keep := x.Sub(start).LessEqual(span).And(valid)
		counts = counts.Add(one.Masked(keep))
		if f.sum {
			sums = addLeaf32(sums, x.Masked(keep))
		}
	}
	counts.Store(lanes[:])
	count := 0
	for _, x := range lanes[:n] {
		count += int(x)
	}
	var sum int64
	if f.sum {
		sums.Store(totals[:])
		for _, x := range totals[:n/2] {
			sum += int64(x)
		}
		sum -= int64(count) << 31
	}
	finishLeafVector()
	tailCount, tailSum := r.scalarNullableRange(f, present, i)
	return count + tailCount, sum + tailSum
}
