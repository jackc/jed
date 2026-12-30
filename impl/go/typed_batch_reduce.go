package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
	"simd"
)

// Common reduction admission for storage, inline and materialized
// readers. Each source separately validates its encoding and lifetime.
func batchReduction(s *aggSpec, t *colType) bool {
	switch s.plan {
	case planCount, planMin, planMax:
		return leafIntegerLayout(t) || leafFloatType(t) || fixedDecimalColumn(t) || textAggregate(s, t) ||
			s.plan == planCount && (leafBool(t) || typedHostSpan(t))
	case planSumInt:
		return leafIntegerLayout(t) && !t.Scalar.isClass(layoutInt64)
	case planSumDecimal:
		return fixedDecimalColumn(t) || leafIntegerLayout(t) && t.Scalar.isClass(layoutInt64)
	case planAvg:
		return fixedDecimalColumn(t) || leafIntegerLayout(t)
	case planSumFloat32, planSumFloat64, planAvgFloat32, planAvgFloat64:
		return leafFloatType(t)
	}
	return false
}

// Both group strategies use binary64 inputs to the ordered reductions.
// Widen real only after rounding the expression at its declared width.
func (c *batchColumn) floats(scratch []float64) []float64 {
	if c.class == layoutFloat64 {
		return c.f64[:len(scratch)]
	}
	i, n := 0, (simd.Float64s{}).Len()
	for ; i+2*n <= len(scratch); i += n {
		simd.LoadFloat32s(c.f32[i:]).ConvertToFloat64().Store(scratch[i:])
	}
	for ; i < len(scratch); i++ {
		scratch[i] = float64(c.f32[i])
	}
	return scratch
}

// The wide extrema and ordered decimal kernels share unsigned order words.
func (c *batchColumn) order64(dst []uint64) {
	// Grouping keys and integer AVG use the same full-width words.
	if c.class == layoutInt32 {
		for i, v := range c.i32[:len(dst)] {
			dst[i] = integerWord(int64(v), 8)
		}
		return
	}
	if c.class != layoutInt64 {
		for i := range dst {
			dst[i] = integerWord(c.integer(i), 8)
		}
		return
	}
	sign := simd.BroadcastUint64s(1 << 63)
	i, n := 0, sign.Len()
	for ; i+n <= len(dst); i += n {
		simd.LoadInt64s(c.i64[i:]).ToBits().Xor(sign).Store(dst[i:])
	}
	for ; i < len(dst); i++ {
		dst[i] = uint64(c.i64[i]) ^ 1<<63
	}
}

// Apply a bound integer comparison to a decoded input column. In the
// 32-bit ring, moving the sign bias into the bound leaves each SIMD
// lane in its native representation. Narrow inputs sign-extend into
// that same ring. Apply the selection and NULL masks to both outcomes.
func (c *batchColumn) matchInteger(f wordTest, rows int, active *[4]uint64) leafTruth {
	var match [32]byte
	if c.class == layoutInt64 {
		var words [typedBatchRows]uint64
		c.order64(words[:rows])
		matchWide(words[:rows], f, &match)
	} else {
		start, span := uint32(f.start)^1<<31, uint32(f.span)
		i, n := 0, (simd.Uint32s{}).Len()
		if c.class == layoutInt32 && n <= 16 && 32%n == 0 {
			base, width := simd.BroadcastUint32s(start), simd.BroadcastUint32s(span)
			for i+n <= rows {
				var word simd.Uint32s
				at := i / 8
				for j := 0; j < 32 && i+n <= rows; j += n {
					keep := simd.LoadInt32s(c.i32[i:]).ToBits().Sub(base).LessEqual(width)
					word = word.Or(simd.LoadUint32s(leafMatchWeights[j:]).Masked(keep))
					i += n
				}
				binary.BigEndian.PutUint32(match[at:], word.ReduceSum())
			}
		}
		for ; i < rows; i++ {
			if uint32(c.integer(i))-start <= span {
				match[i/8] |= 0x80 >> (i % 8)
			}
		}
	}
	var result leafTruth
	for j, w := range active {
		present := w &^ binary.BigEndian.Uint64(c.nulls[8*j:])
		yes := binary.BigEndian.Uint64(match[8*j:])
		result.yes[j], result.no[j] = present&yes, present&^yes
	}
	return result
}

func (c *multiColumn) foldBatch(col *batchColumn, rows int, selected *[32]byte, m *costMeter) error {
	if c.slots {
		var active [4]uint64
		selectionWords(&active, selected, rows, selected != nil)
		for _, a := range c.accs {
			if err := a.addSlots(col, &active, decimalWorkCost(int64(c.extra)), m); err != nil {
				return err
			}
		}
		return nil
	}
	var present [32]byte
	count := selectedBitmap(rows, col.nulls[:], 0, selected, 0, &present)
	if count == 0 {
		return nil
	}
	if !c.sum && !c.extrema {
		addCountsAndSum(c.accs, count, count, 0)
		return nil
	}
	switch col.class {
	case layoutFloat32, layoutFloat64:
		var scratch [typedBatchRows]float64
		var words [typedBatchRows]uint64
		values := col.floats(scratch[:rows])
		if c.extrema {
			floatOrderWords(values, &words)
		}
		addCountsAndSum(c.accs, count, count, 0)
		c.reduceFloat(values, layoutClasses[col.class].bodyWidth, &words, &present, count)
		return nil
	case layoutInt64:
		var words [typedBatchRows]uint64
		col.order64(words[:rows])
		return c.reduce64(words[:rows], &present, count, m)
	default:
		return c.merge(col.stats32(rows, &present, count, c.sum, c.extrema), m)
	}
}

// Accumulate unsigned order words in registers and remove the bias once.
// Sparse masks and the tail visit only present slots.
func (c *batchColumn) stats32(rows int, present *[32]byte, count int, sum, extrema bool) leafStats32 {
	s := leafStats32{count: count, lo: math.MaxUint32}
	var wide simd.Uint64s
	var hi simd.Uint32s
	i, n := 0, hi.Len()
	if count*8 > rows && n <= 2*maxLeafSumLanes && 32%n == 0 {
		var lanes [2 * maxLeafSumLanes]uint32
		if count != rows {
			for j := range n {
				lanes[j] = 1 << (31 - j)
			}
		}
		weights := simd.LoadUint32s(lanes[:])
		sign := simd.BroadcastUint32s(1 << 31)
		top := simd.BroadcastUint32s(math.MaxUint32)
		lo := top
		for ; i+n <= rows; i += n {
			var x simd.Uint32s
			if c.class == layoutInt16 {
				if i+2*n > rows {
					break
				}
				x = simd.LoadInt16s(c.i16[i:]).ExtendToInt32().ToBits()
			} else {
				x = simd.LoadInt32s(c.i32[i:]).ToBits()
			}
			x = x.Xor(sign)
			minInput := x
			if count != rows {
				word := binary.BigEndian.Uint32(present[i/32*4:]) << (i % 32)
				keep := simd.BroadcastUint32s(word).And(weights).Equal(weights)
				minInput = x.IfElse(keep, top)
				x = x.Masked(keep)
			}
			if extrema {
				lo, hi = lo.Min(minInput), hi.Max(x)
			}
			if sum {
				wide = addLeaf32(wide, x)
			}
		}
		if extrema {
			s.lo, s.hi = lo.ReduceMin(), hi.ReduceMax()
		}
		if sum {
			s.sum = sumLeaf64(wide)
		}
	}
	for j := i &^ 63; j < rows; j += 64 {
		active := binary.BigEndian.Uint64(present[j/8:])
		if j < i {
			active &= math.MaxUint64 >> (i - j)
		}
		for ; active != 0; active &= active - 1 {
			at := j + 63 - bits.TrailingZeros64(active)
			var x int32
			if c.class == layoutInt16 {
				x = int32(c.i16[at])
			} else {
				x = c.i32[at]
			}
			word := uint32(x) ^ 1<<31
			s.sum += int64(word)
			s.lo, s.hi = min(s.lo, word), max(s.hi, word)
		}
	}
	s.restoreBase(0, sum)
	return s
}
