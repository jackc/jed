package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
	"simd"
)

// Restore a batch in key order. A narrow load can read more slots than
// it extends, so leave the last partial load to the ordinary offset reader.
func (r *paxRegion) unpack64(first, end int, dst *[256]uint64) {
	out := dst[:end-first]
	base := simd.BroadcastUint64s(r.forBase)
	n := base.Len()
	i := 0
	if !r.isFOR {
		body := r.body[8*first : 8*end]
		for ; i+n <= len(out); i += n {
			loadLeaf32(body[8*i:]).ReshapeToUint64s().RotateAllLeft(32).Store(out[i:])
		}
		for ; i < len(out); i++ {
			out[i] = binary.BigEndian.Uint64(body[8*i:])
		}
		return
	}
	switch r.forBW {
	case 0:
		for ; i+n <= len(out); i += n {
			base.Store(out[i:])
		}
	case 1:
		for ; i+8*n <= len(out); i += n {
			x := simd.LoadUint8s(r.packed[first+i:]).ExtendToUint16().ExtendToUint32().ExtendToUint64()
			x.Add(base).Store(out[i:])
		}
	case 2:
		for ; i+4*n <= len(out); i += n {
			x := simd.LoadUint8s(r.packed[2*(first+i):]).ReshapeToUint16s().RotateAllLeft(8).ExtendToUint32().ExtendToUint64()
			x.Add(base).Store(out[i:])
		}
	case 4:
		for ; i+2*n <= len(out); i += n {
			loadLeaf32(r.packed[4*(first+i):]).ExtendToUint64().Add(base).Store(out[i:])
		}
	}
	for ; i < len(out); i++ {
		out[i] = r.forBase + r.forAt(first+i)
	}
	for k := 0; r.exc != nil && k < len(r.exc.rows)/2; k++ {
		row := int(binary.BigEndian.Uint16(r.exc.rows[2*k:]))
		if row >= first && row < end {
			out[row-first] = binary.BigEndian.Uint64(r.exc.bodies[8*k:])
		}
	}
}

// Lane zero corresponds to the high bit of the next bitmap word.
func wideBitWeights() simd.Uint64s {
	var lanes [maxLeafSumLanes]uint64
	for i := range lanes {
		lanes[i] = 1 << (31 - i)
	}
	return simd.LoadUint64s(lanes[:])
}

func (r *paxRegion) matchInteger(first, rows int, f wordTest, match *[32]byte) {
	if r.width <= 4 {
		r.matchRows32(first, rows, f.narrow(), match)
		return
	}
	var values [256]uint64
	r.unpack64(first, first+rows, &values)
	matchWide(values[:rows], f, match)
}

func matchWide(values []uint64, f wordTest, match *[32]byte) {
	rows := len(values)
	start, span := simd.BroadcastUint64s(f.start), simd.BroadcastUint64s(f.span)
	i, n := 0, start.Len()
	if n <= maxLeafSumLanes && 32%n == 0 {
		weights := wideBitWeights()
		for i+n <= rows {
			at := i / 8
			var word uint32
			for j := 0; j < 32 && i+n <= rows; j += n {
				keep := simd.LoadUint64s(values[i:]).Sub(start).LessEqual(span)
				word |= weights.Masked(keep).ReshapeToUint32s().ReduceSum() >> j
				i += n
			}
			binary.BigEndian.PutUint32(match[at:], word)
		}
	}
	for ; i < rows; i++ {
		if values[i]-f.start <= f.span {
			match[i/8] |= 0x80 >> (i % 8)
		}
	}
}

func wideExtrema(values []uint64, present *[32]byte, count int) (uint64, uint64) {
	if count == len(values) {
		present = nil
	} else if 2*count <= len(values) {
		// Only the extrema of the order keys matter here. Visit set bits
		// from the low end of each MSB-first word.
		lo, hi := uint64(math.MaxUint64), uint64(0)
		for j := 0; j < len(values); j += 64 {
			word := binary.BigEndian.Uint64(present[j/8:])
			word &= ^uint64(0) << (64 - min(64, len(values)-j))
			for ; word != 0; word &= word - 1 {
				x := values[j+63-bits.TrailingZeros64(word)]
				lo, hi = min(lo, x), max(hi, x)
			}
		}
		return lo, hi
	}

	// Bias the keys once so both comparisons use signed order.
	const sign = uint64(1) << 63
	bias := simd.BroadcastUint64s(sign)
	low := simd.BroadcastInt64s(math.MaxInt64)
	high := simd.BroadcastInt64s(math.MinInt64)
	i, n := 0, low.Len()
	if n <= maxLeafSumLanes && 32%n == 0 {
		weights := wideBitWeights()
		for ; i+n <= len(values); i += n {
			x := simd.LoadUint64s(values[i:]).Xor(bias).BitsToInt64()
			less, greater := x.Less(low), x.Greater(high)
			if present != nil {
				word := binary.BigEndian.Uint32(present[i/32*4:]) << (i % 32)
				keep := simd.BroadcastUint64s(uint64(word)).And(weights).Equal(weights)
				less, greater = less.And(keep), greater.And(keep)
			}
			low = x.IfElse(less, low)
			high = x.IfElse(greater, high)
		}
	}
	lo, hi := uint64(low.ReduceMin())^sign, uint64(high.ReduceMax())^sign
	for ; i < len(values); i++ {
		if present == nil || present[i/8]&(0x80>>(i%8)) != 0 {
			lo, hi = min(lo, values[i]), max(hi, values[i])
		}
	}
	return lo, hi
}

// Consume at most one 256-row window. Dense inputs need neither a
// bitmap walk nor a separate meter call for each prefix.
func (a *acc) addWide(values []uint64, present *[32]byte, count int, unitCost int64, m *costMeter) error {
	var units int64
	if count == len(values) {
		for _, word := range values {
			work, _ := a.sumDec.addInteger(int64(word ^ 1<<63))
			units += work
		}
	} else {
		for j := 0; j < len(values); j += 64 {
			word := binary.BigEndian.Uint64(present[j/8:])
			for active := bits.Reverse64(word); active != 0; active &= active - 1 {
				work, _ := a.sumDec.addInteger(int64(values[j+bits.TrailingZeros64(active)] ^ 1<<63))
				units += work
			}
		}
	}
	if a.plan == planAvg {
		a.count += int64(count)
	} else {
		a.seen = true
	}
	m.Charge(units * unitCost)
	if err := m.pollBatch(count); err != nil {
		return err
	}
	return m.Guard()
}

func (c *multiColumn) fold64(r *paxRegion, first, end int, selected *[32]byte, m *costMeter) error {
	var present [32]byte
	count := selectedBitmap(end-first, r.bitmap, first, selected, 0, &present)
	var values [256]uint64
	if count != 0 && (c.sum || c.extrema) {
		r.unpack64(first, end, &values)
	}
	return c.reduce64(values[:end-first], &present, count, m)
}

func (c *multiColumn) reduce64(values []uint64, present *[32]byte, count int, m *costMeter) error {
	if count == 0 {
		return nil
	}
	addCountsAndSum(c.accs, count, count, 0)
	if c.sum {
		unitCost := decimalWorkCost(int64(c.extra))
		for _, a := range c.accs {
			if a.plan != planSumDecimal && a.plan != planAvg {
				continue
			}
			if err := a.addWide(values, present, count, unitCost, m); err != nil {
				return err
			}
		}
	}
	if !c.extrema {
		return nil
	}
	lo, hi := wideExtrema(values, present, count)
	return mergeIntegerExtrema(c.ty, c.accs, 8, lo, hi, m)
}
