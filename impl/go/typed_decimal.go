package jed

import (
	"cmp"
	"encoding/binary"
	"math"
	"math/bits"
)

// Slot words are sign-extended two's complement, with the storage bias
// removed. Narrow columns may use base plus offsets with exceptions.
func (r *paxRegion) decimalWords(i int) u128 {
	if r.width == 16 {
		return wideSlotWords(r.body[16*i:])
	}
	var v int64
	if r.isFOR {
		v = int64(r.forValue(i) - uint64(1)<<(8*r.width-1))
	} else {
		v = decodeFixedDecimalSlot(r.body[i*r.width : (i+1)*r.width])
	}
	return signedWords(v)
}

func signedWords(v int64) u128 {
	return u128{uint64(v >> 63), uint64(v)}
}

// SUM and AVG consume signed words from either a page or an owned block.
// The logical coefficient at a negative scale includes the trailing zeros.
// Charge the exact prefix before doing any potentially large expansion.
func (a *acc) addSlot(words u128, scale int16, unitCost int64, m *costMeter) error {
	if err := a.sumDec.addSlot(words, scale, unitCost, m); err != nil {
		return err
	}
	a.markDecimal()
	return nil
}

func (s *decimalSum) addSlot(words u128, scale int16, unitCost int64, m *costMeter) error {
	neg, mag := words.signedMagnitude()
	display := uint32(max(scale, 0))
	if err := s.begin(slotDigits(mag, scale), display, unitCost, m); err != nil {
		return err
	}
	if s.wide == nil {
		v, ok := mag, true
		if scale < 0 && !mag.isZero() {
			shift := int(-scale)
			ok = shift < len(pow10U128)
			if ok {
				v, ok = mulU128(mag, pow10U128[shift])
			}
		}
		if ok && s.addSmall(v, neg, display) {
			return nil
		}
	}
	s.addLimbs(decimalFromWide(neg, mag, int32(scale)))
	return nil
}

func slotDigits(mag u128, scale int16) uint32 {
	digits := mag.digits()
	if scale < 0 && digits != 0 {
		digits += uint32(-scale)
	}
	return digits
}

func variableDecimal(t *colType) bool {
	return t.DecSlot == 0 && t.Host == nil && t.Scalar.IsDecimal() && !t.Composite && t.Elem == nil && t.RangeElem == nil
}

func fixedDecimalColumn(t *colType) bool {
	return t.DecSlot != 0 && t.Host == nil && t.Scalar.isClass(layoutDecimal)
}

// A block uses the integer backing slice, with a second plane of high
// words only for 16-byte slots. No per-row pointers or scale copies.
func (c *batchColumn) initDecimal(t *colType) {
	c.class, c.decScale = layoutDecimal, t.DecScale
	n := typedBatchRows
	if t.DecSlot == 16 {
		n *= 2
	}
	c.i64 = make([]int64, n)
}

func (c *batchColumn) putWords(i int, v u128) {
	c.i64[i] = int64(v.lo)
	if len(c.i64) > typedBatchRows {
		c.i64[typedBatchRows+i] = int64(v.hi)
	}
}

// A signed 128-bit coefficient has at most 39 digits. The canonical
// key adds a sign, four exponent bytes and a terminator to its pairs.
type decimalKeyBuffer [1 + 4 + 20 + 1]byte

// Encode directly from a slot (encoding.md §2.5). Build backwards so
// the low zero pairs can be skipped without changing the exponent.
func (b *decimalKeyBuffer) encode(words u128, scale int16) []byte {
	neg, mag := words.signedMagnitude()
	if mag.isZero() {
		b[0] = 0x04
		return b[:1]
	}
	decpt := int32(mag.digits()) - int32(scale)
	at := len(b) - 1
	b[at] = 0
	if scale%2 != 0 {
		// Pair the last digit with a right padding zero. This also
		// handles odd negative scales without expanding the integer.
		var digit byte
		mag, digit = decimalKeyDiv(mag, 10)
		if digit != 0 {
			at--
			b[at] = 10*digit + 1
		}
	}
	for !mag.isZero() {
		var pair byte
		mag, pair = decimalKeyDiv(mag, 100)
		if pair != 0 || at != len(b)-1 {
			at--
			b[at] = pair + 1
		}
	}
	at -= 5
	binary.BigEndian.PutUint32(b[at+1:], uint32(floorDiv2(decpt+1))^(1<<31))
	b[at] = 0x05
	if neg {
		b[at] = 0x03
		for j := at + 1; j < len(b); j++ {
			b[j] = ^b[j]
		}
	}
	return b[at:]
}

func decimalKeyDiv(v u128, base uint64) (u128, byte) {
	if v.hi == 0 {
		return u128{lo: v.lo / base}, byte(v.lo % base)
	}
	lo, rem := bits.Div64(v.hi%base, v.lo, base)
	return u128{v.hi / base, lo}, byte(rem)
}

// Integer AVG and bigint SUM enter the same fold at scale zero.
func (c *batchColumn) words(i int) u128 {
	if c.class == layoutInt16 || c.class == layoutInt32 {
		return signedWords(c.integer(i))
	}
	lo := c.i64[i]
	hi := lo >> 63
	if len(c.i64) > typedBatchRows {
		hi = c.i64[typedBatchRows+i]
	}
	return u128{uint64(hi), uint64(lo)}
}

// The ordinary evaluator can feed a block during replay. Exact results
// own immutable digits. Fixed slots require a proven scale and width.
func (c *batchColumn) putDecimal(i int, d *Decimal) {
	if c.decimals != nil {
		c.decimals[i] = *d
		return
	}
	v, ok := d.signedCoefficient(int32(c.decScale))
	if !ok || len(c.i64) == typedBatchRows && v != signedWords(int64(v.lo)) {
		panic("BUG: fixed decimal column exceeded its proven scale or width")
	}
	c.putWords(i, v)
}

func (c *batchColumn) decimalValue(i int) Value {
	if c.decimals != nil {
		// The gather block can be overwritten on the next pull.
		return DecimalValue(c.decimals[i])
	}
	if len(c.i64) == typedBatchRows {
		return decimalValueSlot(c.i64[i], c.decScale)
	}
	neg, mag := c.words(i).signedMagnitude()
	return DecimalValue(decimalFromWide(neg, mag, int32(c.decScale)))
}

// payloadBytes follows memory.md, including the logical zeros of a
// negative scale. Fixed-width integer and floating values owe no payload.
func (c *batchColumn) payloadBytes(i int) int64 {
	if c.binary != nil {
		return memPayloadBytes(c.binary[i])
	}
	if c.spans != nil {
		return max(0, int64(c.spans.refs[i].size())-1)
	}
	if c.text != nil {
		return int64(len(c.text[i]))
	}
	if c.class != layoutDecimal {
		return 0
	}
	return c.decimalBytes(i)
}

func (c *batchColumn) decimalBytes(i int) int64 {
	if c.missing(i) {
		return 0
	}
	if c.decimals != nil {
		return int64(c.decimals[i].codecGroupCount()) * memoryDecimalGroup
	}
	return decimalWordBytes(c.words(i), c.decScale)
}

func decimalWordBytes(v u128, scale int16) int64 {
	_, mag := v.signedMagnitude()
	return int64((slotDigits(mag, scale)+3)/4) * memoryDecimalGroup
}

// Bind integer operands at scale zero. Broadcast a literal or parameter
// once per execution. Leave failed conversions and wider constants to
// the ordinary evaluator, which observes short-circuit evaluation.
func (p *typedExpressions) decimalOperand(e *rExpr, types []colType, env *evalEnv) *typedExpr {
	if e.kreg != nil && e.kreg.hostResult != nil {
		return nil
	}
	switch e.kind {
	case reColumn:
		if e.index < 0 || e.index >= len(types) {
			return nil
		}
		t := &types[e.index]
		if fixedDecimalColumn(t) || t.Host == nil && leafIntegerLayout(t) {
			return p.bindProjection(e, types, env)
		}
		return nil
	case reCast:
		// Parameter types have already been checked for this execution.
		if e.castElem != nil || !e.result.IsInteger() && !e.result.isClass(layoutDecimal) {
			return nil
		}
		switch e.operand.kind {
		case reParam:
			v := env.params[e.operand.index]
			if v.kind != ValInt && v.kind != ValDecimal {
				return nil
			}
		case reConstInt, reConstDecimal:
		default:
			return nil
		}
	case reNeg, reArith:
		if decimalExpression(e) {
			return p.decimalArithmetic(e, types, env, nil)
		}
		if e.result.IsInteger() {
			return p.bind(e, types, env)
		}
		return nil
	case reConstInt, reConstDecimal, reParam:
	default:
		return nil
	}
	m := newMeterWithLimit(foldCostLimit)
	v, err := e.eval(nil, env, m)
	if err != nil {
		return nil
	}
	var words u128
	var scale int16
	switch v.kind {
	case ValInt:
		words = signedWords(v.num)
	case ValDecimal:
		d := v.decimal()
		if d.scale > math.MaxInt16 {
			return nil
		}
		scale = int16(d.scale)
		var ok bool
		words, ok = d.signedCoefficient(int32(scale))
		if !ok {
			return nil
		}
	default:
		return nil
	}
	x := p.add(layoutDecimal)
	if x != nil {
		x.cost = m.Accrued
		c := &p.batch.columns[x.slot]
		width := uint8(8)
		if words != signedWords(int64(words.lo)) {
			width = 16
		}
		c.initDecimal(&colType{DecSlot: width, DecScale: scale})
		for i := range typedBatchRows {
			c.putWords(i, words)
		}
	}
	return x
}

// Keep the variable work charges out of the integer comparison loop.
// Streaming readers may consume only a prefix of the selected positions.
func (x *typedComparison) evalDecimal(b *predicateBatch, active *[4]uint64, a, rhs *batchColumn) leafTruth {
	var result leafTruth
	for j, word := range active {
		present := word &^ (binary.BigEndian.Uint64(a.nulls[j*8:]) | binary.BigEndian.Uint64(rhs.nulls[j*8:]))
		for live := present; live != 0; live &= live - 1 {
			i := 64*j + 63 - bits.TrailingZeros64(live)
			order, extra := compareDecimalSlots(a.words(i), a.decScale, rhs.words(i), rhs.decScale)
			b.charge += extra
			if b.perRow != nil {
				b.perRow[i] += extra
			}
			if typedMatch(x.op, order) {
				result.yes[j] |= live & -live
			}
		}
		result.no[j] = present &^ result.yes[j]
	}
	return result
}

func compareSlotWords(x, y u128) int {
	if x.hi != y.hi {
		return cmp.Compare(int64(x.hi), int64(y.hi))
	}
	return cmp.Compare(x.lo, y.lo)
}

// Work uses the logical coefficients, including the zero padding of
// negative scales. Alignment can charge padding even on zero, so handle
// zero before comparing aligned digit counts.
func compareDecimalSlots(x u128, xs int16, y u128, ys int16) (int, int64) {
	xneg, a := x.signedMagnitude()
	yneg, b := y.signedMagnitude()
	ad, bd := alignedDigits(slotDigits(a, xs), uint32(max(xs, 0)), slotDigits(b, ys), uint32(max(ys, 0)))
	extra := costs.DecimalWork * (decGroups(max(ad, bd)) - 1)
	if xs == ys || xneg != yneg || a.isZero() || b.isZero() {
		return compareSlotWords(x, y), extra
	}
	order := cmp.Compare(ad, bd)
	if order == 0 {
		// Equal aligned lengths imply a shift of at most 38 digits.
		// A carry out of the product makes it larger than the other word.
		if xs < ys {
			order = compareShifted(a, b, int(ys)-int(xs))
		} else {
			order = -compareShifted(b, a, int(xs)-int(ys))
		}
	}
	if xneg {
		order = -order
	}
	return order, extra
}

func compareShifted(a, b u128, shift int) int {
	v, ok := mulU128(a, pow10U128[shift])
	if !ok {
		return 1
	}
	return cmpU128(v, b)
}

// Maximum retained prefix after at most 2^63 inputs. Integer inputs
// need at most 38 digits. Wider slots can have 39 before accumulation.
func decimalPrefixGroups(t *colType) int64 {
	if fixedDecimalColumn(t) {
		return decGroups(39 + 19 + uint32(max(-t.DecScale, 0)))
	}
	return 10
}

func decimalPrefixBytes(t *colType) int64 {
	return decimalPrefixGroups(t) * memoryDecimalGroup
}

// Extrema compare coefficients at one scale. Track the exact size change
// on each replacement, but construct a Decimal only for the final winner.
func (op *pendingReduction) decimalStep(input *batchColumn, row, slot int, cur Value) int64 {
	var prior u128
	pos := op.pending[slot]
	if pos != 0 {
		prior = input.words(int(pos - 1))
	} else if !cur.IsNull() {
		var ok bool
		prior, ok = cur.decimal().signedCoefficient(int32(input.decScale))
		if !ok {
			// Replay can leave an exact computed winner outside the slot's
			// signed range. At the same scale its sign decides the order
			// against every representable candidate.
			if cur.decimal().neg == (op.plan == planMin) {
				return 0
			}
			op.pending[slot] = uint16(row + 1)
			return input.decimalBytes(row) - memPayloadBytes(cur)
		}
	} else {
		op.pending[slot] = uint16(row + 1)
		return input.decimalBytes(row)
	}
	return op.compareDecimal(input.words(row), prior, input.decScale, row, slot)
}

func (op *pendingReduction) compareDecimal(v, prior u128, scale int16, row, slot int) int64 {
	order := compareSlotWords(v, prior)
	if op.plan == planMin && order >= 0 || op.plan == planMax && order <= 0 {
		return 0
	}
	op.pending[slot] = uint16(row + 1)
	return decimalWordBytes(v, scale) - decimalWordBytes(prior, scale)
}

// Visit selected coefficients in source order so the exact running prefix
// and its work charge match the row fold.
func (a *acc) addSlots(col *batchColumn, active *[4]uint64, unitCost int64, m *costMeter) error {
	// Integer inputs stay at scale zero, and a 256-row batch has a
	// bounded amount of prefix work. Keep the per-input checkpoints
	// when cancellation can observe them.
	if layoutClasses[col.class].integer && m.cancel == nil && a.sumDec.wide == nil && a.sumDec.scale == 0 {
		var units int64
		for j, w := range active {
			present := w &^ binary.BigEndian.Uint64(col.nulls[8*j:])
			for live := bits.Reverse64(present); live != 0; live &= live - 1 {
				i := 64*j + bits.TrailingZeros64(live)
				work, _ := a.sumDec.addInteger(col.integer(i))
				units += work
				a.markDecimal()
			}
		}
		m.Charge(units * unitCost)
		return m.Guard()
	}
	for j, w := range active {
		present := w &^ binary.BigEndian.Uint64(col.nulls[8*j:])
		for live := bits.Reverse64(present); live != 0; live &= live - 1 {
			i := 64*j + bits.TrailingZeros64(live)
			if err := a.addSlot(col.words(i), col.decScale, unitCost, m); err != nil {
				return err
			}
		}
	}
	return nil
}
