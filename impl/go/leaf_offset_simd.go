//go:build go1.28 && goexperiment.simd

package jed

import (
	"math"
	"simd"
)

func leafOffsetMinMax(body []byte, width int) (uint32, uint32) {
	var lanes [32]uint16
	var lo, hi simd.Uint16s
	n := lo.Len()
	stride := n * 2
	if simd.Emulated() || n > len(lanes) || len(body) < 2*stride {
		return scalarOffsetMinMax(body, width)
	}
	if width == 1 {
		a := simd.BroadcastUint8s(math.MaxUint8)
		var b simd.Uint8s
		for len(body) >= stride {
			x := simd.LoadUint8s(body)
			a, b = a.Min(x), b.Max(x)
			body = body[stride:]
		}
		// Merge neighboring byte lanes before reducing the halfwords.
		mask := simd.BroadcastUint16s(255)
		l, h := a.ReshapeToUint16s(), b.ReshapeToUint16s()
		lo = l.And(mask).Min(l.ShiftAllRight(8))
		hi = h.And(mask).Max(h.ShiftAllRight(8))
	} else {
		lo = simd.BroadcastUint16s(math.MaxUint16)
		for len(body) >= stride {
			x := simd.LoadUint8s(body).ReshapeToUint16s().RotateAllLeft(8)
			lo, hi = lo.Min(x), hi.Max(x)
			body = body[stride:]
		}
	}
	l, h := scalarOffsetMinMax(body, width)
	lo.Store(lanes[:])
	for _, x := range lanes[:n] {
		l = min(l, uint32(x))
	}
	hi.Store(lanes[:])
	for _, x := range lanes[:n] {
		h = max(h, uint32(x))
	}
	finishLeafVector()
	return l, h
}

func leafOffsetRange(body []byte, width int, f rangeFold32) (int, uint32) {
	var lanes [16]uint32
	var counts, sums simd.Uint32s
	n := sums.Len()
	stride := n * 4
	if simd.Emulated() || n > len(lanes) || len(body) < 2*stride {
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
				// A variable shift emits legacy SSE inside the AVX loop on Go 1.27.
				if width == 1 {
					p = p.ShiftAllRight(8)
				} else {
					p = p.ShiftAllRight(16)
				}
			}
			body = body[stride:]
		}
		counts.Store(lanes[:])
		for _, x := range lanes[:n] {
			count += int(x)
		}
	}
	sums.Store(lanes[:])
	var total uint32
	for _, x := range lanes[:n] {
		total += x
	}
	finishLeafVector()
	tailCount, tailSum := scalarOffsetRange(body, width, f)
	return count + tailCount, total + tailSum
}
