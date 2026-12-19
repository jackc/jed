package jed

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
func (a *acc) addSlot(words u128, scale int16, m *costMeter) error {
	neg, mag := words.signedMagnitude()
	display := uint32(max(scale, 0))
	if err := a.beginDecimal(slotDigits(mag, scale), display, m); err != nil {
		return err
	}
	if a.sumDec.wide == nil {
		v, ok := mag, true
		if scale < 0 && !mag.isZero() {
			shift := int(-scale)
			ok = shift < len(pow10U128)
			if ok {
				v, ok = mulU128(mag, pow10U128[shift])
			}
		}
		if ok && a.sumDec.addSmall(v, neg, display) {
			return nil
		}
	}
	a.sumDec.addLimbs(decimalFromWide(neg, mag, int32(scale)))
	return nil
}

func slotDigits(mag u128, scale int16) uint32 {
	digits := mag.digits()
	if scale < 0 && digits != 0 {
		digits += uint32(-scale)
	}
	return digits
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

// The ordinary evaluator can feed a block during replay. Only a direct
// reference with a proven slot declaration can reach this bridge.
func (c *batchColumn) putDecimal(i int, d *Decimal) {
	v, ok := d.signedCoefficient(int32(c.decScale))
	if !ok || len(c.i64) == typedBatchRows && v != signedWords(int64(v.lo)) {
		panic("BUG: fixed decimal column lost its declared scale or width")
	}
	c.putWords(i, v)
}

func (c *batchColumn) decimalValue(i int) Value {
	if len(c.i64) == typedBatchRows {
		return decimalValueSlot(c.i64[i], c.decScale)
	}
	neg, mag := c.words(i).signedMagnitude()
	return DecimalValue(decimalFromWide(neg, mag, int32(c.decScale)))
}

// payloadBytes follows memory.md, including the logical zeros of a
// negative scale. Fixed-width integer and floating values owe no payload.
func (c *batchColumn) payloadBytes(i int) int64 {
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
	_, mag := c.words(i).signedMagnitude()
	return int64((slotDigits(mag, c.decScale)+3)/4) * memoryDecimalGroup
}
