//go:build go1.28 && goexperiment.simd

package jed

import (
	"encoding/binary"
	"simd"
)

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

// Pack eight matches per bitmap byte, first row in the high bit. Reshape
// puts the first lane in the low bits of each word. Multiplication adds
// the distinct bit weights in the top byte (or top halfword for four
// 16-bit lanes). The lane values are all zero or one, so no sum carries.
func leafOffsetMatches(body []byte, w int, lo, span uint32, match []byte) {
	var words [8]uint64
	var v simd.Uint64s
	n := v.Len()
	stride := 8 * n
	if simd.Emulated() || n > len(words) || n%2 != 0 || len(body) < stride {
		scalarOffsetMatches(body, w, lo, span, match)
		return
	}
	if w == 1 {
		start, width := simd.BroadcastUint8s(byte(lo)), simd.BroadcastUint8s(byte(span))
		one := simd.BroadcastUint8s(1)
		for len(body) >= stride {
			x := simd.LoadUint8s(body).Sub(start)
			keep := x.Min(width).Equal(x)
			one.Masked(keep).ReshapeToUint64s().Store(words[:])
			for i, word := range words[:n] {
				match[i] = byte(word * 0x8040201008040201 >> 56)
			}
			body, match = body[stride:], match[n:]
		}
	} else {
		start, width := simd.BroadcastUint16s(uint16(lo)), simd.BroadcastUint16s(uint16(span))
		one := simd.BroadcastUint16s(1)
		for len(body) >= stride {
			x := simd.LoadUint8s(body).ReshapeToUint16s().RotateAllLeft(8)
			keep := x.Sub(start).LessEqual(width)
			one.Masked(keep).ReshapeToUint64s().Store(words[:])
			for i := 0; i < n; i += 2 {
				a := words[i] * 0x0008000400020001 >> 48
				b := words[i+1] * 0x0008000400020001 >> 48
				match[i/2] = byte(a<<4 | b)
			}
			body, match = body[stride:], match[n/2:]
		}
	}
	finishLeafVector()
	scalarOffsetMatches(body, w, lo, span, match)
}

// Each uint32 lane holds one plain value, two halfwords or four bytes.
// Broadcast the next bitmap bits and test the bit for each lane's low
// slot. Moving to the next higher slot moves one bit left in the bitmap.
func leafSelectedTotal(r *leafRun32, match *[32]byte, count int) int64 {
	var sums simd.Uint32s
	var wide simd.Uint64s
	var lanes [16]uint32
	var totals [8]uint64
	n := sums.Len()
	per := 4 / r.width
	step := n * per
	if simd.Emulated() || n > len(lanes) || 32%step != 0 || r.n < 2*step || count*8 <= r.n {
		return scalarSelectedTotal(r, match, 0)
	}
	for i := range n {
		lanes[i] = 1 << (32 - (i+1)*per)
	}
	last := simd.LoadUint32s(lanes[:])
	mask := simd.BroadcastUint32s(1<<(8*r.width) - 1)
	i := 0
	for ; i+step <= r.n; i += step {
		word := binary.BigEndian.Uint32(match[i/32*4:]) << (i % 32)
		selected := simd.BroadcastUint32s(word)
		x := loadLeaf32(r.body[i*r.width:])
		if r.width == 4 {
			wide = addLeaf32(wide, x.Masked(selected.And(last).Equal(last)))
			continue
		}
		// At most 256 uint16 offsets contribute, so uint32 sums suffice.
		bit := last
		for j := 0; j < per; j++ {
			sums = sums.Add(x.And(mask).Masked(selected.And(bit).Equal(bit)))
			bit = bit.ShiftAllLeft(1)
			if r.width == 1 {
				x = x.ShiftAllRight(8)
			} else {
				x = x.ShiftAllRight(16)
			}
		}
	}
	var total int64
	if r.width == 4 {
		wide.Store(totals[:])
		for _, x := range totals[:n/2] {
			total += int64(x)
		}
	} else {
		sums.Store(lanes[:])
		for _, x := range lanes[:n] {
			total += int64(x)
		}
	}
	finishLeafVector()
	return total + scalarSelectedTotal(r, match, i)
}
