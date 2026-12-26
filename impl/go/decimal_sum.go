package jed

import "math/bits"

// decimalSum keeps the running coefficient in the same space as a Decimal.
// Wide totals are immutable so a window snapshot or speculative fold can
// copy the accumulator by value. No sum ever points into operand scratch.
type decimalSum struct {
	mag   u128
	scale uint32
	neg   bool
	wide  *Decimal
}

// unpackDecimalSum accepts an owned, immutable decimal from a packed
// accumulator or the result of a wide addition.
func unpackDecimalSum(d *Decimal) decimalSum {
	if v, ok := magToU128(d.limbs); ok {
		return decimalSum{mag: v, scale: d.scale, neg: d.neg}
	}
	return decimalSum{wide: d, scale: d.scale}
}

func (s *decimalSum) decimal() Decimal {
	if s.wide != nil {
		return *s.wide
	}
	return smallDecimal(s.neg, s.scale, s.mag)
}

// Group results share chunks of fresh digit storage. Cap each slice
// at its reservation, so neither rounding nor an append can change a
// neighbor. Scalar division and unusually wide values allocate directly.
type decimalDigits []uint32

func (d *decimalDigits) take(n int) []uint32 {
	const chunk = 1024
	if d == nil || n > chunk {
		return make([]uint32, 0, n)
	}
	if len(*d) < n {
		*d = make([]uint32, chunk)
	}
	out := (*d)[:0:n]
	*d = (*d)[n:]
	return out
}

// Dense exact totals and extrema can pack their short output digits
// into the same bounded chunks, without retaining any input scratch.
func (d *decimalDigits) coefficient(neg bool, scale uint32, mag u128) Decimal {
	if mag.isZero() {
		return decimalZero(scale)
	}
	n := (mag.digits() + decBaseDigits - 1) / decBaseDigits
	return newDecimal(neg, scale, appendU128(d.take(int(n)), mag))
}

// Only the final result is capped. A wide running total may shrink
// through cancellation or division before it becomes a SQL value.
func (s *decimalSum) finalize(plan aggPlan, count int64, digits *decimalDigits) (Decimal, error) {
	if plan == planAvg {
		return s.average(count, digits)
	}
	if digits != nil && s.wide == nil {
		return digits.coefficient(s.neg, s.scale, s.mag).checkCap()
	}
	return s.decimal().checkCap()
}

// AVG divides the uncapped total before checking the quotient. A u128
// fits in five limbs. Neither input buffer escapes into the result.
func (s *decimalSum) average(count int64, digits *decimalDigits) (Decimal, error) {
	var num [5]uint32
	var den [3]uint32
	total := s.wide
	if total == nil {
		d := newDecimal(s.neg, s.scale, appendU128(num[:0], s.mag))
		total = &d
	}
	return total.divInto(decimalFromInt64Buf(count, &den), digits)
}

// Pack the usual short coefficient and its digits in one allocation.
func (s *decimalSum) value() Value {
	if s.wide == nil && s.mag.hi == 0 && s.mag.lo < smallBoxMax {
		return decimalValueU64(s.neg, s.scale, s.mag.lo)
	}
	return DecimalValue(s.decimal())
}

// storeResident updates a private packed SUM or AVG. Only short totals
// with their own digit buffer can be overwritten. The shared initial zero
// has no buffer, and unpackDecimalSum copies short coefficients by value.
func (s *decimalSum) storeResident(dst *Value) {
	d := dst.decimal()
	if cap(d.limbs) == 2 && s.wide == nil && s.mag.hi == 0 && s.mag.lo < smallBoxMax {
		*d = shortDecimal(s.neg, s.scale, s.mag.lo, d.limbs[:2])
		return
	}
	*dst = s.value()
}

// precision counts coefficient digits for both work and residency. For
// bit lengths 0..128, floor(bits * 1233/4096) gives the digit count
// or one less. Compare with the exact power of ten to
// resolve the boundary. Zero has zero digits (cost.md §3).
func (s *decimalSum) precision() uint32 {
	if s.wide != nil {
		return s.wide.precision()
	}
	return s.mag.digits()
}

func (v u128) digits() uint32 {
	n := bits.Len64(v.lo)
	if v.hi != 0 {
		n = 64 + bits.Len64(v.hi)
	}
	digits := uint32(n * 1233 >> 12)
	if cmpU128(v, pow10U128[digits]) >= 0 {
		digits++
	}
	return digits
}

// The caller has already charged the prefix. Commit only after both
// alignment and addition succeed. A larger sum can shrink again.
func (s *decimalSum) add(in Decimal) {
	if s.wide == nil {
		if v, ok := magToU128(in.limbs); ok && s.addSmall(v, in.neg, in.scale) {
			return
		}
	}
	s.addLimbs(in)
}

func (s *decimalSum) addLimbs(in Decimal) {
	d := s.decimal().addLimbs(in)
	*s = unpackDecimalSum(&d)
}

func (s *decimalSum) addSmall(v u128, negative bool, inputScale uint32) bool {
	a, scale := s.mag, s.scale
	if scale != inputScale {
		var ok bool
		a, v, scale, ok = alignU128(a, scale, v, inputScale)
		if !ok {
			return false
		}
	}
	sum, neg, ok := addSigned128(a, s.neg, v, negative)
	if ok {
		s.mag, s.scale, s.neg = sum, scale, neg
	}
	return ok
}

// An integer SUM or AVG has scale zero. Even MaxInt64 operands of
// magnitude 2^63 fit in 127 bits. Keep the ordered prefix in place,
// returning its decimal work and its previous resident group count.
func (s *decimalSum) addInteger(x int64) (work, before int64) {
	v := uint64(x)
	if x < 0 {
		v = 0 - v // includes MinInt64
	}
	before = integerSumGroups(s.mag)
	work = max(before, integerWordGroups(v), 1) - 1
	if s.neg == (x < 0) {
		lo, carry := bits.Add64(s.mag.lo, v, 0)
		s.mag.lo = lo
		s.mag.hi += carry
	} else {
		s.mag, s.neg, _ = addSigned128(s.mag, s.neg, u128{lo: v}, x < 0)
	}
	return work, before
}

// A coefficient packs four digits per group. Zero has no payload.
func integerSumGroups(x u128) int64 {
	if x.hi == 0 {
		return integerWordGroups(x.lo)
	}
	return int64((x.digits() + 3) / 4)
}

func integerWordGroups(x uint64) int64 {
	switch {
	case x == 0:
		return 0
	case x < 10000:
		return 1
	case x < 100000000:
		return 2
	case x < 1000000000000:
		return 3
	case x < 10000000000000000:
		return 4
	default:
		return 5
	}
}
