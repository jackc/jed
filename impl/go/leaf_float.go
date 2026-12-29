package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
	"simd"
)

func leafFloatType(t *colType) bool {
	if t.Composite || t.Elem != nil || t.RangeElem != nil || t.Enum != nil || t.DecSlot != 0 || t.Host.carriesClass() {
		return false
	}
	layout, ok := t.Scalar.layout()
	return ok && (layout.class == layoutFloat32 || layout.class == layoutFloat64) && layout.order == ruleClass && layout.equality == ruleClass
}

func floatPredicate(op binaryOp, x float64) (wordTest, bool) {
	return wordPredicate(op, float64OrderWord(math.Float64bits(x)), math.MaxUint64)
}

// Keep real slots at their stored width through projections and arithmetic.
func (r *paxRegion) unpackReal(first int, out []float32) {
	body := r.body[4*first:]
	i, n := 0, (simd.Float32s{}).Len()
	for ; i+n <= len(out); i += n {
		loadLeaf32(body[4*i:]).BitsToFloat32().Store(out[i:])
	}
	for ; i < len(out); i++ {
		out[i] = math.Float32frombits(binary.BigEndian.Uint32(body[4*i:]))
	}
}

// Plain IEEE slots are big endian. Widen before comparing so a float64
// boundary between two adjacent float32 values stays between them.
func (r *paxRegion) unpackFloats(first int, out []float64) {
	i, n := 0, (simd.Uint64s{}).Len()
	body := r.body[first*r.width:]
	if r.width == 4 {
		// Conversion uses the low half, but the load reads a full vector.
		for ; i+2*n <= len(out); i += n {
			loadLeaf32(body[4*i:]).BitsToFloat32().ConvertToFloat64().Store(out[i:])
		}
		for ; i < len(out); i++ {
			out[i] = float64(math.Float32frombits(binary.BigEndian.Uint32(body[4*i:])))
		}
		return
	}
	for ; i+n <= len(out); i += n {
		loadLeaf32(body[8*i:]).ReshapeToUint64s().RotateAllLeft(32).BitsToFloat64().Store(out[i:])
	}
	for ; i < len(out); i++ {
		out[i] = math.Float64frombits(binary.BigEndian.Uint64(body[8*i:]))
	}
}

// Vector equivalent of float64OrderWord. SQL puts every NaN above +Inf
// and equates the two zeros. Keep the original values for the reductions.
func floatOrderWords(values []float64, out *[256]uint64) {
	var zero simd.Uint64s
	sign := simd.BroadcastUint64s(1 << 63)
	magMask := simd.BroadcastUint64s(math.MaxInt64)
	all := simd.BroadcastUint64s(math.MaxUint64)
	nan := simd.BroadcastUint64s(canonicalNaN64Bits)
	inf := simd.BroadcastUint64s(math.Float64bits(math.Inf(1)))
	i, n := 0, sign.Len()
	for ; i+n <= len(values); i += n {
		x := simd.LoadFloat64s(values[i:]).ToBits()
		mag := x.And(magMask)
		x = zero.IfElse(mag.Equal(zero), x)
		x = nan.IfElse(mag.Greater(inf), x)
		flip := all.IfElse(x.GreaterEqual(sign), sign)
		x.Xor(flip).Store(out[i:])
	}
	for ; i < len(values); i++ {
		out[i] = float64OrderWord(math.Float64bits(values[i]))
	}
}

func (r *paxRegion) matchFloat(first, rows int, f wordTest, match *[32]byte) {
	var words [256]uint64
	r.floatWords(first, rows, &words)
	matchWide(words[:rows], f, match)
}

func (r *paxRegion) floatWords(first, rows int, words *[256]uint64) {
	var values [256]float64
	r.unpackFloats(first, values[:rows])
	floatOrderWords(values[:rows], words)
}

// Recover the representative from the stored IEEE slot before canonicalization.
func (r *paxRegion) floatKey(row int) Value {
	if r.width == 4 {
		return Value{kind: ValFloat32, num: int64(binary.BigEndian.Uint32(r.body[4*row:]))}
	}
	return Value{kind: ValFloat64, num: int64(binary.BigEndian.Uint64(r.body[8*row:]))}
}

// Only zero and NaN lost information in the order transform. Recover
// the first selected slot for ties in those two equivalence classes.
func floatWinner(word uint64, values []float64, present *[32]byte) float64 {
	if word>>63 == 0 {
		return math.Float64frombits(^word)
	}
	x := math.Float64frombits(word ^ (1 << 63))
	if x == 0 || math.IsNaN(x) {
		for i, v := range values {
			if present[i/8]&(0x80>>(i%8)) != 0 && floatTotalCmp(v, x) == 0 {
				return v
			}
		}
	}
	return x
}

// Fixed-width comparisons carry no extra charge. Construct a Value
// only when a candidate beats the current group winner.
func (a *acc) mergeFloatExtremum(width int, x float64) {
	if a.hasCur {
		cmp := floatTotalCmp(a.cur.asF64(), x)
		if a.plan == planMin && cmp <= 0 || a.plan == planMax && cmp >= 0 {
			return
		}
	}
	a.hasCur = true
	if width == 4 {
		a.cur = Float32Value(float32(x))
	} else {
		a.cur = Float64Value(x)
	}
}

// The producer shares both the decoded numbers and their order words
// with the reductions. Other columns intersect the selection with their
// own NULL bitmap before deciding whether any values are needed.
func (c *multiColumn) foldFloat(r *paxRegion, first, end int, selected *[32]byte, test *wordTest, present *[32]byte) int {
	rows := end - first
	var values [256]float64
	var words [256]uint64
	var raw [32]byte
	if test != nil {
		r.unpackFloats(first, values[:rows])
		floatOrderWords(values[:rows], &words)
		matchWide(words[:rows], *test, &raw)
		selected = &raw
	}
	count := selectedBitmap(rows, r.bitmap, first, selected, 0, present)
	if count == 0 {
		return 0
	}
	addCountsAndSum(c.accs, count, count, 0)
	if !c.sum && !c.extrema {
		return count
	}
	if test == nil {
		r.unpackFloats(first, values[:rows])
		if c.extrema {
			floatOrderWords(values[:rows], &words)
		}
	}
	c.reduceFloat(values[:rows], r.width, &words, present, count)
	return count
}

func (c *multiColumn) reduceFloat(values []float64, width int, words *[256]uint64, present *[32]byte, count int) {
	rows := len(values)
	if c.extrema {
		lo, hi := wideExtrema(words[:rows], present, count)
		for _, a := range c.accs {
			switch a.plan {
			case planMin:
				a.mergeFloatExtremum(width, floatWinner(lo, values[:rows], present))
			case planMax:
				a.mergeFloatExtremum(width, floatWinner(hi, values[:rows], present))
			}
		}
	}
	if c.sum {
		var total *floatSumAcc
		for _, a := range c.accs {
			if a.floatSum == nil {
				continue
			}
			// A single column sees one selection and one scan order.
			// Keep independent totals if row evaluation resumes.
			if total != nil {
				*a.floatSum = *total
				continue
			}
			total = a.floatSum
			if count == rows {
				if total.is32 {
					addFloatRun[float32](total, values)
				} else {
					addFloatRun[float64](total, values)
				}
				continue
			}
			for j := 0; j < rows; j += 64 {
				active := bits.Reverse64(binary.BigEndian.Uint64(present[j/8:]))
				for ; active != 0; active &= active - 1 {
					total.addNumber(values[j+bits.TrailingZeros64(active)])
				}
			}
		}
	}
}

// A strict comparison keeps the first representative of a tie, including
// signed zeros. Only a NaN on the right can reverse the IEEE answer.
func floatLess(x, y float64) bool {
	return x < y || math.IsNaN(y) && !math.IsNaN(x)
}

// The direct and hash indexes supply group ordinals in physical order.
// Continue each group's existing sum across promotion and batch boundaries.
func (d *denseGroups) scatterFloat(c *denseColumn, values []float64, nulls []byte, first int) {
	f := c.floats
	f.stats = f.stats.grow(d.n)
	for j := 0; j < len(values); j += 64 {
		present := d.selected[j/64] &^ leafBitmapWord(nulls, first+j)
		for active := bits.Reverse64(present); active != 0; active &= active - 1 {
			i := j + bits.TrailingZeros64(active)
			s := f.stats.at(d.ids[i])
			x := values[i]
			if s.total.count == 0 {
				s.lo, s.hi = x, x
				s.total.is32 = c.width == 4
			} else {
				if f.min && floatLess(x, s.lo) {
					s.lo = x
				}
				if f.max && floatLess(s.hi, x) {
					s.hi = x
				}
			}
			if f.sum {
				s.total.addNumber(x)
			} else {
				s.total.count++
			}
		}
	}
}
