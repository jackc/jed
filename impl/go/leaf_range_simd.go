//go:build go1.28 && goexperiment.simd

package jed

import (
	"math"
	"simd"
)

// Add the two zero-extended halves of each pair. A batch's unsigned total
// is below 2^40. Undo the bias once after reducing the lanes.
func addLeaf32(sums simd.Uint64s, x simd.Uint32s) simd.Uint64s {
	pair := x.ReshapeToUint64s()
	return sums.Add(pair.And(simd.BroadcastUint64s(0xffffffff))).Add(pair.ShiftAllRight(32))
}

func leafRange32(body []byte, f rangeFold32) (int, int64) {
	if f.span == math.MaxUint32 && !f.sum {
		return len(body) / 4, 0
	}
	var counts simd.Uint32s
	var sums simd.Uint64s
	var matches [16]uint32
	var totals [8]uint64
	n := counts.Len()
	stride := 4 * n
	if simd.Emulated() || n > len(matches) || len(body) < 2*stride {
		return scalarRange32(body, f)
	}
	count := 0
	if f.span == math.MaxUint32 {
		for len(body) >= stride {
			sums = addLeaf32(sums, loadLeaf32(body))
			body = body[stride:]
			count += n
		}
	} else {
		start := simd.BroadcastUint32s(f.start)
		span := simd.BroadcastUint32s(f.span)
		one := simd.BroadcastUint32s(1)
		for len(body) >= stride {
			x := loadLeaf32(body)
			keep := x.Sub(start).LessEqual(span)
			counts = counts.Add(one.Masked(keep))
			if f.sum {
				sums = addLeaf32(sums, x.Masked(keep))
			}
			body = body[stride:]
		}
		counts.Store(matches[:])
		for _, c := range matches[:n] {
			count += int(c)
		}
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
