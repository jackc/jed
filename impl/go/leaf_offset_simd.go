package jed

import (
	"math"
	"simd"
)

func leafOffsetMinMax(body []byte, width int) (uint32, uint32) {
	stride := simd.VectorBits() / 8
	if len(body) < 2*stride {
		return scalarOffsetMinMax(body, width)
	}
	var l, h uint32
	if width == 1 {
		lo := simd.BroadcastUint8s(math.MaxUint8)
		var hi simd.Uint8s
		for len(body) >= stride {
			x := simd.LoadUint8s(body)
			lo, hi = lo.Min(x), hi.Max(x)
			body = body[stride:]
		}
		l, h = uint32(lo.ReduceMin()), uint32(hi.ReduceMax())
	} else {
		lo := simd.BroadcastUint16s(math.MaxUint16)
		var hi simd.Uint16s
		for len(body) >= stride {
			x := simd.LoadUint8s(body).ReshapeToUint16s().RotateAllLeft(8)
			lo, hi = lo.Min(x), hi.Max(x)
			body = body[stride:]
		}
		l, h = uint32(lo.ReduceMin()), uint32(hi.ReduceMax())
	}
	a, b := scalarOffsetMinMax(body, width)
	return min(l, a), max(h, b)
}

func leafOffsetRange(body []byte, width int, f rangeFold32) (int, uint32) {
	var counts, sums simd.Uint32s
	n := sums.Len()
	stride := n * 4
	if len(body) < 2*stride {
		return scalarOffsetRange(body, width, f)
	}
	count := 0
	if f.span == math.MaxUint32 {
		// Pair adjacent bytes into 16-bit sums, then adjacent halfwords
		// into 32-bit sums. Only two-byte offsets need a byte swap.
		low8 := simd.BroadcastUint16s(255)
		low16 := simd.BroadcastUint32s(65535)
		for len(body) >= stride {
			x := simd.LoadUint8s(body).ReshapeToUint16s()
			if width == 1 {
				x = x.And(low8).Add(x.ShiftAllRight(8))
			} else {
				x = x.RotateAllLeft(8)
			}
			p := x.ReshapeToUint32s()
			sums = sums.Add(p.And(low16)).Add(p.ShiftAllRight(16))
			body = body[stride:]
			count += stride
		}
		count /= width
	} else {
		// Compare in uint32 lanes so the translated interval can wrap
		// at 2^32 even for a threshold outside the offset domain.
		start, span := simd.BroadcastUint32s(f.start), simd.BroadcastUint32s(f.span)
		one := simd.BroadcastUint32s(1)
		mask := simd.BroadcastUint32s(1<<(8*width) - 1)
		for len(body) >= stride {
			x := simd.LoadUint8s(body).ReshapeToUint16s()
			if width == 2 {
				x = x.RotateAllLeft(8)
			}
			p := x.ReshapeToUint32s()
			for i := 0; i < 4; i += width {
				off := p.And(mask)
				keep := off.Sub(start).LessEqual(span)
				counts = counts.Add(one.Masked(keep))
				sums = sums.Add(off.Masked(keep))
				// Keep the shift counts constant for both offset widths.
				if width == 1 {
					p = p.ShiftAllRight(8)
				} else {
					p = p.ShiftAllRight(16)
				}
			}
			body = body[stride:]
		}
		count = int(counts.ReduceSum())
	}
	total := sums.ReduceSum()
	tailCount, tailSum := scalarOffsetRange(body, width, f)
	return count + tailCount, total + tailSum
}
