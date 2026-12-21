package jed

import (
	"math"
	"math/bits"
	"strconv"
	"strings"
)

// Exact base-10 decimal / numeric (spec/design/decimal.md). A value is
// (neg, coefficient, scale) = (-1)^neg · coefficient · 10^(-scale). The coefficient is a
// hand-rolled big integer in base 10^9 limbs, least-significant-first (the order is internal —
// only the rendered value and on-disk bytes are cross-core contracts, CLAUDE.md §2). No bignum
// library (math/big is permitted only as a test oracle, never on the value path), so the limb
// algorithm is the spec, identical across cores. Always finite (no NaN/±Infinity) and
// normalized (no high zero limbs, no negative zero). Rounding is half away from zero (§3).

const (
	decBase       = uint64(1_000_000_000) // 10^9: a uint32 limb holds 9 digits
	decBaseDigits = 9
	// MaxPrecision is the max DECLARABLE precision of numeric(p,s), and the division
	// display-scale clamp — spec/types/scalars.toml max_precision (PG NUMERIC_MAX_PRECISION,
	// which is also its NUMERIC_MAX_DISPLAY_SCALE). NOT a cap on what a value may carry.
	maxPrecision = 1000
	// MaxIntDigits is the max integer-part digits ANY value may carry — spec/types/
	// scalars.toml max_int_digits (PG (NUMERIC_WEIGHT_MAX+1)*DEC_DIGITS; decimal.md §2).
	decimalMaxIntDigits = 131072
	// MaxScale is the max digits after the point ANY value may carry — spec/types/
	// scalars.toml max_scale (PG NUMERIC_DSCALE_MAX; decimal.md §2).
	maxScale = 16383
	// expLimit is the magnitude clamp for a decimal literal's scientific e-notation exponent,
	// tied to the format caps so lexing/parsing stays bounded — 1e9999999999 must not
	// materialize a gigabyte of coefficient zeros — without changing any outcome: an exponent
	// this large already drives the value past the caps (so it traps 22003 at resolve), and a
	// zero coefficient still normalizes to 0 (spec/design/grammar.md §14). Callers clamp the
	// exponent magnitude to ±expLimit while scanning (both to honor this bound and to keep the
	// accumulation inside i64).
	expLimit = int64(decimalMaxIntDigits) + int64(maxScale) + 2
)

// Decimal is an exact base-10 number, the Go form of a SQL decimal (numeric) value. It is always
// finite and has no negative zero. Besides its numeric value it carries a scale, the number of
// digits after the decimal point: 1.50 has scale 2, and 1.5 has scale 1. The scale affects only
// the text form; 1.50 and 1.5 compare equal.
//
// The zero Decimal is 0 with scale 0. Build one with [ParseDecimal].
type Decimal struct {
	neg   bool
	scale uint32
	limbs []uint32
}

func decimalOverflow() error {
	return newError(NumericValueOutOfRange, "value out of range for type decimal").withDataType("decimal")
}

// decimalTypmodOverflow is a value that does not fit numeric(precision, scale): 22003 `numeric field
// overflow` with PostgreSQL's apply_typmod Detail (spec/design/error-fields.md §9.10). The bound is
// 10^(p−s), written `1` when p − s is 0.
func decimalTypmodOverflow(precision, scale int64) error {
	bound := "1"
	if precision-scale != 0 {
		bound = "10^" + strconv.FormatInt(precision-scale, 10)
	}
	return newError(NumericValueOutOfRange, "numeric field overflow").withDetail(
		"A field with precision " + strconv.FormatInt(precision, 10) + ", scale " + strconv.FormatInt(scale, 10) +
			" must round to an absolute value less than " + bound + ".")
}

func decimalDivByZero() error {
	return newError(DivisionByZero, "division by zero")
}

// newDecimal constructs from raw parts, normalizing (trim high zero limbs; force Neg=false for
// zero). The single choke-point every constructor ends with.
func newDecimal(neg bool, scale uint32, limbs []uint32) Decimal {
	limbs = magTrim(limbs)
	if len(limbs) == 0 {
		neg = false
	}
	return Decimal{neg: neg, scale: scale, limbs: limbs}
}

// DecimalZero is zero at the given display scale.
func decimalZero(scale uint32) Decimal { return Decimal{neg: false, scale: scale, limbs: nil} }

// DecimalFromInt64 is the exact decimal of an integer (the lossless int→decimal cast, scale 0).
func decimalFromInt64(v int64) Decimal {
	neg := v < 0
	u := uint64(v)
	if neg {
		u = -u // unsigned negation = |v| (handles MinInt64)
	}
	return newDecimal(neg, 0, magFromUint64(u))
}

// DecimalFromDigitsScale builds from a sign, an unscaled coefficient as a decimal-digit string
// (leading zeros allowed), and a scale. The literal/parse entry point — it does NOT enforce the
// precision/scale caps (the caller checks them at resolve, trapping 22003).
func decimalFromDigitsScale(neg bool, digits string, scale uint32) Decimal {
	return newDecimal(neg, scale, magFromDecimalStr(digits))
}

// ParseDecimal parses s as a decimal: an optional sign, digits with at most one '.', and an
// optional exponent ("1.5e3"). The scale is as written, so "1.50" has scale 2. Malformed input
// fails with SQLSTATE 22P02.
func ParseDecimal(s string) (Decimal, error) { return parseDecimalLiteral(s) }

// decimalFromParts is the canonical (coefficient digits, scale) for a decimal literal, from its
// mantissa (intPart+frac) and an optional scientific exponent (already clamped to ±expLimit by the
// caller's scanner; hasExp false means no exponent). The display scale is max(0, fracLen-exp); when
// the exponent drives it below zero the coefficient absorbs the surplus as trailing zeros at
// scale 0, so the value still reads coefficient × 10^(-scale). Shared by the lexer (bare 1.5e3)
// and the text→decimal coercion (numeric '1.5e3') so both spell the SAME value
// (spec/design/grammar.md §14); the result is fed to DecimalFromDigitsScale and cap-checked at
// resolve.
func decimalFromParts(intPart, frac string, hasExp bool, exp int64) (string, uint32) {
	fracLen := int64(len(frac))
	if !hasExp {
		return intPart + frac, uint32(fracLen)
	}
	effScale := fracLen - exp
	if effScale >= 0 {
		return intPart + frac, uint32(effScale)
	}
	zeros := int(-effScale)
	digits := make([]byte, 0, len(intPart)+len(frac)+zeros)
	digits = append(digits, intPart...)
	digits = append(digits, frac...)
	for k := 0; k < zeros; k++ {
		digits = append(digits, '0')
	}
	return string(digits), 0
}

// decimalFromRadixDigits is the integer whose radix-base (2, 8, or 16) digits are digits (ASCII,
// no separators), at scale 0 — PostgreSQL numeric_in's non-decimal integer input (numeric '0xff',
// decimal.md §2). A value certainly above the MaxIntDigits cap traps 22003 before any conversion
// work (a resource guard: base^(n-1) >= 2^435412 > 10^131072); the caller's cap check decides the
// rest.
func decimalFromRadixDigits(neg bool, digits string, base int) (Decimal, error) {
	sig := strings.TrimLeft(digits, "0")
	bits := map[int]int{2: 1, 8: 3, 16: 4}[base]
	if len(sig) > 0 && (len(sig)-1)*bits >= 435412 {
		return Decimal{}, decimalOverflow()
	}
	// Fold the digits in groups worth at most 2^28 (< decBase), so each step is one
	// multiply-by-small and add over the LSB-first base-10^9 limbs.
	group := 28 / bits
	var limbs []uint32
	for start := 0; start < len(sig); start += group {
		end := min(start+group, len(sig))
		carry, mul := uint64(0), uint64(1)
		for k := start; k < end; k++ {
			carry = carry*uint64(base) + uint64(radixDigitValue(sig[k], base))
			mul *= uint64(base)
		}
		for k := range limbs {
			cur := uint64(limbs[k])*mul + carry
			limbs[k] = uint32(cur % decBase)
			carry = cur / decBase
		}
		for carry != 0 {
			limbs = append(limbs, uint32(carry%decBase))
			carry /= decBase
		}
	}
	return newDecimal(neg, 0, limbs), nil
}

// IsZero reports whether d is zero, at any scale.
func (d Decimal) IsZero() bool { return len(d.limbs) == 0 }

// precision is the number of significant digits in the coefficient (0 for zero).
func (d Decimal) precision() uint32 { return magDigitCount(d.limbs) }

// checkCap traps 22003 if this (unconstrained) value exceeds the numeric-format caps
// (spec/design/decimal.md §2): more than MaxIntDigits integer-part digits or a scale over
// MaxScale — PG's make_result / numeric_in checks.
func (d Decimal) checkCap() (Decimal, error) {
	intDigits := uint32(0)
	if p := d.precision(); p > d.scale {
		intDigits = p - d.scale
	}
	if intDigits > decimalMaxIntDigits || d.scale > maxScale {
		return Decimal{}, decimalOverflow()
	}
	return d, nil
}

// canonical returns the value-canonical (neg, coeff-digits, scale) with trailing fractional
// zeros stripped: 1.50 → ("15",1), 10.0 → ("10",0), 100 → ("100",0). Two values equal in value
// share this form — the key for equality and DISTINCT/GROUP BY (spec/design/decimal.md §5).
func (d Decimal) canonical() (bool, string, uint32) {
	if len(d.limbs) == 0 {
		return false, "0", 0
	}
	digits := magToDecimalStr(d.limbs)
	scale := d.scale
	for scale > 0 && strings.HasSuffix(digits, "0") {
		digits = digits[:len(digits)-1]
		scale--
	}
	return d.neg, digits, scale
}

// canonicalString is a collision-free string of the value-canonical form, for DISTINCT dedup.
func (d Decimal) canonicalString() string {
	neg, digits, scale := d.canonical()
	sign := "+"
	if neg {
		sign = "-"
	}
	return sign + digits + "e" + strconv.FormatUint(uint64(scale), 10)
}

// Cmp compares d and o by numeric value, ignoring scale. It returns -1 if d < o, 0 if they are
// equal, and +1 if d > o.
func (d Decimal) Cmp(o Decimal) int {
	if d.neg != o.neg {
		if d.neg { // neg sorts below non-neg; zero is non-neg
			return -1
		}
		return 1
	}
	m, ok := cmpSmall(d, o)
	if !ok {
		m = d.cmpMagLimbs(o)
	}
	if d.neg {
		return -m
	}
	return m
}

// cmpMagLimbs compares the two magnitudes at their common scale — the limb path of CmpValue.
func (d Decimal) cmpMagLimbs(o Decimal) int {
	s := d.scale
	if o.scale > s {
		s = o.scale
	}
	a := magMulPow10(d.limbs, s-d.scale)
	b := magMulPow10(o.limbs, s-o.scale)
	return magCmp(a, b)
}

// String returns d in plain decimal notation: an optional '-', the integer digits, and, when the
// scale is above 0, a '.' followed by exactly scale digits. ParseDecimal("1.50").String() is
// "1.50".
func (d Decimal) String() string {
	digits := magToDecimalStr(d.limbs) // "0" for zero
	var b strings.Builder
	if d.neg {
		b.WriteByte('-')
	}
	if d.scale == 0 {
		b.WriteString(digits)
		return b.String()
	}
	scale := int(d.scale)
	want := scale + 1
	if len(digits) < want {
		digits = strings.Repeat("0", want-len(digits)) + digits
	}
	point := len(digits) - scale
	b.WriteString(digits[:point])
	b.WriteByte('.')
	b.WriteString(digits[point:])
	return b.String()
}

// negate flips the sign (zero stays +0).
func (d Decimal) negate() Decimal {
	return newDecimal(!d.neg, d.scale, d.limbs)
}

// addUncapped is exact addition, result scale max(s1,s2), WITHOUT the §2 format-cap check —
// the running form for the SUM/AVG accumulator, which (like PG) checks the cap only on the
// FINAL result, not each intermediate (spec/design/decimal.md §2, determinism.md §7). That
// makes the trap order-independent: whether a fold overflows no longer depends on the order
// rows are summed. Standalone arithmetic uses Add (capped).
func (d Decimal) addUncapped(o Decimal) Decimal {
	if r, ok := addSmall(d, o); ok {
		return r
	}
	return d.addLimbs(o)
}

// addLimbs is the limb path of AddUncapped.
func (d Decimal) addLimbs(o Decimal) Decimal {
	s := d.scale
	if o.scale > s {
		s = o.scale
	}
	// magAdd and magSub own their results. Borrow already aligned limbs.
	a, b := d.limbs, o.limbs
	if d.scale < s {
		a = magMulPow10(a, s-d.scale)
	} else if o.scale < s {
		b = magMulPow10(b, s-o.scale)
	}
	if d.neg == o.neg {
		return newDecimal(d.neg, s, magAdd(a, b))
	}
	switch magCmp(a, b) {
	case 0:
		return decimalZero(s)
	case 1:
		return newDecimal(d.neg, s, magSub(a, b))
	default:
		return newDecimal(o.neg, s, magSub(b, a))
	}
}

// add is exact addition, result scale max(s1,s2); traps 22003 at the cap.
func (d Decimal) add(o Decimal) (Decimal, error) {
	return d.addUncapped(o).checkCap()
}

// subtract is d - o (= d + (-o)).
func (d Decimal) subtract(o Decimal) (Decimal, error) { return d.add(o.negate()) }

// mul is exact multiplication, result scale s1+s2; traps 22003 at the integer-digit cap.
// A product scale over MaxScale ROUNDS to it instead of trapping (PG numeric_mul rounds the
// exact product — spec/design/decimal.md §2).
func (d Decimal) mul(o Decimal) (Decimal, error) {
	scale := d.scale + o.scale
	product, ok := mulSmall(d, o)
	if !ok {
		product = magMul(d.limbs, o.limbs)
	}
	exact := newDecimal(d.neg != o.neg, scale, product)
	if scale > maxScale {
		exact = exact.roundToScale(maxScale)
	}
	return exact.checkCap()
}

// div is d / o with PG's select_div_scale result scale, rounded half away from zero
// (spec/design/decimal.md §4). Traps 22012 on a zero divisor, 22003 at the cap.
func (d Decimal) div(o Decimal) (Decimal, error) {
	return d.divInto(o, nil)
}

func (d Decimal) divInto(o Decimal, digits *decimalDigits) (Decimal, error) {
	if o.IsZero() {
		return Decimal{}, decimalDivByZero()
	}
	return d.divRound(o, int64(selectDivScale(d, o)), digits).checkCap()
}

// divRound takes a nonzero divisor and leaves the cap check to the caller.
func (d Decimal) divRound(o Decimal, rscale int64, digits *decimalDigits) Decimal {
	scale := uint32(maxI64(rscale, 0))
	if d.IsZero() {
		return decimalZero(scale)
	}
	// The display clamp can make the shift negative. Move that power
	// of ten to the divisor before choosing a division algorithm.
	e := rscale + int64(o.scale) - int64(d.scale)
	denom := o.limbs
	if e < 0 {
		denom = magMulPow10(denom, uint32(-e))
	}
	if word, ok := magToU128(denom); ok && word.hi == 0 {
		// The quotient must never alias a running total or a saved value.
		q := magMulPow10Into(d.limbs, uint32(max(e, 0)), digits)
		return newDecimal(d.neg != o.neg, scale, magDivRoundWord(q, word.lo))
	}
	numer := d.limbs
	if e > 0 {
		numer = magMulPow10(numer, uint32(e))
	}
	q, r := magDivMod(numer, denom)
	if magCmp(magAdd(r, r), denom) >= 0 {
		q = magAdd(q, []uint32{1})
	}
	return newDecimal(d.neg != o.neg, scale, q)
}

// rem is d % o — remainder of truncated division; result scale max(s1,s2), sign of the
// dividend (matches the integer %). Traps 22012 on a zero divisor.
func (d Decimal) rem(o Decimal) (Decimal, error) {
	if o.IsZero() {
		return Decimal{}, decimalDivByZero()
	}
	s := d.scale
	if o.scale > s {
		s = o.scale
	}
	a := magMulPow10(d.limbs, s-d.scale)
	b := magMulPow10(o.limbs, s-o.scale)
	_, r := magDivMod(a, b)
	return newDecimal(d.neg, s, r), nil
}

// roundToScale rounds to target scale, half away from zero (spec/design/decimal.md §3).
// Increasing the scale only appends zeros (exact).
func (d Decimal) roundToScale(target uint32) Decimal {
	if target >= d.scale {
		return newDecimal(d.neg, target, magMulPow10(d.limbs, target-d.scale))
	}
	pow := magPow10(d.scale - target)
	q, r := magDivMod(d.limbs, pow)
	if magCmp(magAdd(r, r), pow) >= 0 {
		q = magAdd(q, []uint32{1})
	}
	return newDecimal(d.neg, target, q)
}

// abs is the magnitude, preserving scale — the abs(numeric) scalar function
// (spec/design/functions.md §9). Cannot overflow.
func (d Decimal) abs() Decimal {
	return newDecimal(false, d.scale, append([]uint32(nil), d.limbs...))
}

// roundPlaces is PG round(numeric, n) (spec/design/functions.md §9): round half away from zero
// to n fractional places. n >= 0 rounds to scale n (delegating to RoundToScale, with n clamped
// at MaxScale like PG numeric_round); n < 0 rounds to the LEFT of the point — result scale 0,
// value a multiple of 10^-n (round(150, -2) = 200). roundPlaces(0) is round(x). Traps 22003
// when the round-up carry pushes a value at the integer-digit cap over it (decimal.md §4).
func (d Decimal) roundPlaces(n int64) (Decimal, error) {
	if n >= 0 {
		target := uint32(maxScale)
		if n < int64(maxScale) {
			target = uint32(n)
		}
		return d.roundToScale(target).checkCap()
	}
	// Drop d.Scale + k digits of the magnitude (rounding half away), then re-append the k
	// integer zeros. k is capped at the digit count + 1: beyond that every value rounds to 0
	// (or a single carried 1), so the clamp changes no result but bounds the work.
	mag := uint64(-n) // two's-complement: the correct magnitude even for MinInt64
	k := d.precision() + 1
	if mag < uint64(k) {
		k = uint32(mag)
	}
	pow := magPow10(d.scale + k)
	q, r := magDivMod(d.limbs, pow)
	if magCmp(magAdd(r, r), pow) >= 0 {
		q = magAdd(q, []uint32{1})
	}
	return newDecimal(d.neg, 0, magMulPow10(q, k)).checkCap()
}

// truncToScale truncates toward zero to target scale — drop the dropped fractional digits, no
// rounding. Increasing the scale only appends zeros (exact). Truncation never grows the
// magnitude, so it cannot overflow. The toward-zero core of trunc (spec/design/functions.md §9).
func (d Decimal) truncToScale(target uint32) Decimal {
	if target >= d.scale {
		return newDecimal(d.neg, target, magMulPow10(d.limbs, target-d.scale))
	}
	pow := magPow10(d.scale - target)
	q, _ := magDivMod(d.limbs, pow)
	return newDecimal(d.neg, target, q)
}

// truncPlaces is PG trunc(numeric, n) (spec/design/functions.md §9): truncate toward zero to n
// fractional places. n >= 0 truncates to scale n (trunc(1.567, 2) = 1.56, clamped at MaxScale);
// n < 0 truncates to the LEFT of the point — result scale 0, a multiple of 10^-n
// (trunc(1234.5, -2) = 1200). truncPlaces(0) is trunc(x). Cannot overflow (truncation never grows
// the magnitude — mirrors RoundPlaces minus the round-up carry).
func (d Decimal) truncPlaces(n int64) Decimal {
	if n >= 0 {
		target := uint32(maxScale)
		if n < int64(maxScale) {
			target = uint32(n)
		}
		return d.truncToScale(target)
	}
	mag := uint64(-n) // two's-complement: the correct magnitude even for MinInt64
	k := d.precision() + 1
	if mag < uint64(k) {
		k = uint32(mag)
	}
	pow := magPow10(d.scale + k)
	q, _ := magDivMod(d.limbs, pow)
	return newDecimal(d.neg, 0, magMulPow10(q, k))
}

// ceil is ceil(numeric) — round toward +∞ to scale 0 (spec/design/functions.md §9).
func (d Decimal) ceil() (Decimal, error) { return d.roundToBound(false) }

// floor is floor(numeric) — round toward −∞ to scale 0.
func (d Decimal) floor() (Decimal, error) { return d.roundToBound(true) }

// roundToBound is the shared kernel for Ceil/Floor to scale 0: drop the fraction toward zero, then
// grow the magnitude by one iff a fraction was dropped AND the requested direction points away
// from zero for this sign — Ceil (towardNeg = false) grows a positive value, Floor (towardNeg =
// true) grows a negative one. A carry can push a value at the integer-digit cap over it → 22003
// (like round).
func (d Decimal) roundToBound(towardNeg bool) (Decimal, error) {
	if d.scale == 0 {
		return d, nil
	}
	pow := magPow10(d.scale)
	q, r := magDivMod(d.limbs, pow)
	hasFrac := false
	for _, x := range r {
		if x != 0 {
			hasFrac = true
			break
		}
	}
	if hasFrac && d.neg == towardNeg {
		q = magAdd(q, []uint32{1})
	}
	return newDecimal(d.neg, 0, q).checkCap()
}

// coerceToTypmod coerces into numeric(precision, scale): round to scale (half away; a negative scale
// rounds left of the point and leaves display scale 0), then trap 22003 unless the unscaled integer
// |d × 10^scale| is below 10^precision (spec/design/decimal.md §2). The scale may be negative or
// exceed the precision (PostgreSQL 15+).
func (d Decimal) coerceToTypmod(precision uint32, scale int32) (Decimal, error) {
	var rounded Decimal
	zeros := uint32(0)
	if scale >= 0 {
		rounded = d.roundToScale(uint32(scale))
	} else {
		r, err := d.roundPlaces(int64(scale))
		if err != nil {
			return Decimal{}, err
		}
		rounded, zeros = r, uint32(-scale)
	}
	// The rounded coefficient is the unscaled integer followed by `zeros` zeros; zero always fits.
	if !rounded.IsZero() && rounded.precision() > precision+zeros {
		return Decimal{}, decimalTypmodOverflow(int64(precision), int64(scale))
	}
	return rounded, nil
}

// unscaledWide is the magnitude of the value's unscaled integer at column scale `scale` — |d| ×
// 10^scale — as a u128, for a 16-byte numeric(p,s) slot (format v61; the hand-written 128-bit
// arithmetic of spec/design/decimal.md §6a). ok is false when the value is not already at that
// scale's rounding — more than max(scale, 0) fractional digits, or (a negative scale) an integer that
// is not a multiple of 10^|scale| — or the magnitude is 2^128 or more: a value store-coercion has not
// brought to the column's typmod. neg is the value's sign (false for zero).
func (d Decimal) unscaledWide(scale int32) (neg bool, m u128, ok bool) {
	limbs := d.limbs
	if scale >= 0 {
		s := uint32(scale)
		if d.scale > s {
			return false, u128{}, false
		}
		if d.scale < s {
			limbs = magMulPow10(limbs, s-d.scale)
		}
	} else {
		if d.scale != 0 {
			return false, u128{}, false
		}
		// Division is exact. Drop whole zero limbs, then divide by
		// at most 10^8. A 128-bit quotient needs at most five limbs
		// and its dividend at most one more. Keep both off the heap.
		shift := uint32(-scale)
		skip := min(int(shift/decBaseDigits), len(limbs))
		for _, word := range limbs[:skip] {
			if word != 0 {
				return false, u128{}, false
			}
		}
		limbs = limbs[skip:]
		if k := shift % decBaseDigits; k != 0 {
			var q [6]uint32
			if len(limbs) > len(q) {
				return false, u128{}, false
			}
			divisor, rem := pow10(k), uint64(0)
			for i := len(limbs) - 1; i >= 0; i-- {
				n := rem*decBase + uint64(limbs[i])
				q[i], rem = uint32(n/divisor), n%divisor
			}
			if rem != 0 {
				return false, u128{}, false
			}
			limbs = magTrim(q[:len(limbs)])
		}
	}
	if m, ok := magToU128(limbs); ok {
		return d.neg, m, true
	}
	if len(limbs) > 5 { // 10^45 > 2^128
		return false, u128{}, false
	}
	for i := len(limbs) - 1; i >= 0; i-- {
		// m = m × 10^9 + limb, refusing a carry out of 128 bits.
		var stepOK bool
		if m, stepOK = mulU128(m, u128{0, decBase}); !stepOK {
			return false, u128{}, false
		}
		if m, stepOK = addU128(m, u128{0, uint64(limbs[i])}); !stepOK {
			return false, u128{}, false
		}
	}
	return d.neg, m, true
}

// decimalFromWide is the value whose unscaled integer at column scale `scale` has magnitude m — the
// inverse of unscaledWide, the load path for a 16-byte slot — at display scale max(scale, 0): a
// negative scale reads the integer m × 10^|scale|.
func decimalFromWide(neg bool, m u128, scale int32) Decimal {
	limbs := u128ToMag(m)
	if scale < 0 {
		return newDecimal(neg, 0, magMulPow10(limbs, uint32(-scale)))
	}
	return newDecimal(neg, uint32(scale), limbs)
}

// toInt64Round rounds to an integer (scale 0, half away) and returns it as i64 if it fits,
// else ok=false (the decimal→int cast; the caller range-checks the target int type).
func (d Decimal) toInt64Round() (int64, bool) {
	r := d.roundToScale(0)
	if len(r.limbs) > 3 { // > 27 digits, far beyond i64
		return 0, false
	}
	var u uint64
	for i := len(r.limbs) - 1; i >= 0; i-- {
		hi := u * decBase
		if u != 0 && hi/decBase != u { // multiply overflow
			return 0, false
		}
		next := hi + uint64(r.limbs[i])
		if next < hi { // add overflow
			return 0, false
		}
		u = next
	}
	if r.neg {
		const minMag = uint64(1) << 63 // |math.MinInt64|
		if u > minMag {
			return 0, false
		}
		if u == minMag {
			return math.MinInt64, true
		}
		return -int64(u), true
	}
	if u > uint64(math.MaxInt64) {
		return 0, false
	}
	return int64(u), true
}

// toCodec returns (neg, scale, base-10^4 coefficient groups MS-first) for the value codec.
// Zero → no groups (spec/fileformat/format.md).
func (d Decimal) toCodec() (bool, uint32, []uint16) {
	return d.neg, d.scale, magToNbase4(d.limbs)
}

// DecimalFromCodec is the inverse of ToCodec (used on load).
func decimalFromCodec(neg bool, scale uint32, groups []uint16) Decimal {
	return newDecimal(neg, scale, magFromNbase4(groups))
}

// encodeKey returns the order-preserving KEY body for a decimal (method
// decimal-order-preserving, spec/design/encoding.md §2.5). Self-delimiting; sorts byte-for-byte
// under bytes.Compare identically to numeric value, INDEPENDENT of display scale — 1.5 and 1.50
// produce identical bytes (they are equal, so a UNIQUE decimal index treats them as one). A PK is
// NOT NULL, so the stored key is this bare body; the §2.2 nullable slot prepends the presence tag
// and §2.3 descending inverts the whole component (both at the caller).
//
// Normalize the value to (sign, base-100 mantissa pairs, E) with value = 0.<pairs> × 100^E, then
// emit: a sign/class byte (0x03 neg < 0x04 zero < 0x05 pos); the exponent E as a 4-byte
// order-preserving int-be-signflip i32 (§2.1 — larger E sorts later for positives); the mantissa
// pairs most-significant first, each as pair+1 ∈ [0x01, 0x64] (0x00 reserved for the terminator);
// and a 0x00 terminator (a shorter mantissa sorts before one that extends it). For NEGATIVE values
// the exponent, mantissa, and terminator are bitwise-complemented so "more negative" sorts first.
func (d Decimal) encodeKey() []byte {
	// Zero is the single class byte 0x04 (neg 0x03 < zero 0x04 < pos 0x05).
	if d.IsZero() {
		return []byte{0x04}
	}
	// Significant digits (no leading zeros) and the base-10 decimal-point exponent:
	// value = 0.<digits> × 10^decpt, with decpt = precision − scale.
	digits := []byte(magToDecimalStr(d.limbs))
	decpt := int32(d.precision()) - int32(d.scale)
	// Drop trailing zero digits (the least-significant ones): the mantissa keeps only its
	// significant part and decpt is unchanged, so 1.50 ("150") collapses onto 1.5 ("15").
	for len(digits) > 0 && digits[len(digits)-1] == '0' {
		digits = digits[:len(digits)-1]
	}
	// Base-100 exponent E (value = 0.<pairs> × 100^E) and pair alignment: prepend a '0' when
	// decpt is odd so the leading base-100 pair is "0 d1", then pad right to an even length.
	e := floorDiv2(decpt + 1)
	grouped := make([]byte, 0, len(digits)+2)
	if mod2(decpt) == 1 {
		grouped = append(grouped, '0')
	}
	grouped = append(grouped, digits...)
	if len(grouped)%2 == 1 {
		grouped = append(grouped, '0')
	}
	// Body: 4-byte order-preserving exponent ‖ mantissa pairs (pair+1) ‖ 0x00 terminator.
	body := make([]byte, 0, 4+len(grouped)/2+1)
	body = append(body, encodeInt(scalarInt32, int64(e))...)
	for i := 0; i < len(grouped); i += 2 {
		v := (grouped[i]-'0')*10 + (grouped[i+1] - '0')
		body = append(body, v+1)
	}
	body = append(body, 0x00)
	// Assemble with the sign/class byte; negatives complement the body (E+mantissa+terminator).
	out := make([]byte, 0, 1+len(body))
	if d.neg {
		out = append(out, 0x03)
		for _, b := range body {
			out = append(out, ^b)
		}
	} else {
		out = append(out, 0x05)
		out = append(out, body...)
	}
	return out
}

// floorDiv2 is floor(n/2) for any int32 (Go's / truncates toward zero, so negative odd n needs
// the adjustment) — the order-preserving base-100 exponent math in EncodeKey.
func floorDiv2(n int32) int32 {
	if n >= 0 {
		return n / 2
	}
	return -((-n + 1) / 2)
}

// mod2 is the Euclidean n mod 2 ∈ {0,1} for any int32 (so a negative odd decpt reads as odd).
func mod2(n int32) int32 {
	return ((n % 2) + 2) % 2
}

// selectDivScale is PG's select_div_scale (spec/design/decimal.md §4): >=16 significant
// quotient digits, no fewer fractional digits than either input, in PG's base-10^4 units.
func selectDivScale(a, b Decimal) uint32 {
	w1, f1 := nbase4WeightLead(a)
	w2, f2 := nbase4WeightLead(b)
	qweight := w1 - w2
	if f1 <= f2 {
		qweight--
	}
	rscale := 16 - 4*qweight
	if int64(a.scale) > rscale {
		rscale = int64(a.scale)
	}
	if int64(b.scale) > rscale {
		rscale = int64(b.scale)
	}
	if rscale < 0 {
		rscale = 0
	}
	// PG's display-scale clamp: NUMERIC_MAX_DISPLAY_SCALE = NUMERIC_MAX_PRECISION (1000),
	// deliberately NOT the MaxScale value cap (spec/design/decimal.md §4).
	if rscale > maxPrecision {
		rscale = maxPrecision
	}
	return uint32(rscale)
}

// nbase4WeightLead returns a decimal value's PG base-10^4 weight (the power of 10^4 of the
// most-significant digit group) and the leading group f (0..9999). Zero → (0, 0).
func nbase4WeightLead(d Decimal) (int64, int64) {
	if d.IsZero() {
		return 0, 0
	}
	i := len(d.limbs) - 1
	top := d.limbs[i]
	n := limbDigits(top)
	e := int64(i*decBaseDigits) + int64(n) - 1 - int64(d.scale)
	w := floorDiv4(e)
	g := uint32(e - 4*w + 1) // 1..4 digits in the leading group
	if n >= g {
		return w, int64(uint64(top) / pow10(n-g))
	}
	// Complete a short high limb from the next limb, or pad with zeros.
	f := uint64(top) * pow10(g-n)
	if i != 0 {
		f += uint64(d.limbs[i-1]) / pow10(decBaseDigits-(g-n))
	}
	return w, int64(f)
}

// floorDiv4 is floor(e / 4) toward negative infinity.
func floorDiv4(e int64) int64 {
	if e >= 0 {
		return e / 4
	}
	return -((-e + 3) / 4)
}

// ============================================================================
// decimal_work group counts (spec/design/cost.md §3 "decimal_work") — an operation's work W
// in base-10^4 digit groups, computed from LOGICAL significant-digit counts, never from this
// core's internal limb count (the cross-core contract, decimal.md §7 #11). All return W >= 1;
// the evaluator charges decimal_work × (W − 1).
// ============================================================================

// decGroups is max(1, ceil(n/4)) — the base-10^4 group count of an n-digit coefficient.
func decGroups(n uint32) int64 {
	g := (int64(n) + 3) / 4
	if g < 1 {
		g = 1
	}
	return g
}

// alignedDigits is both operands' digit counts after aligning to the common scale
// max(s1, s2) (the digit count once the lower-scale coefficient is multiplied up — exactly
// the add/sub/cmp work).
func alignedDigits(ad, as, bd, bs uint32) (uint32, uint32) {
	s := max(as, bs)
	return ad + (s - as), bd + (s - bs)
}

// WorkLinear is W for add/sub/compare: the larger aligned operand.
func workLinear(a, b Decimal) int64 {
	return workLinearDigits(a.precision(), a.scale, b.precision(), b.scale)
}

func workLinearDigits(ad, as, bd, bs uint32) int64 {
	a1, a2 := alignedDigits(ad, as, bd, bs)
	return decGroups(max(a1, a2))
}

// WorkMul is W for mul: the product of the (unaligned) operand group counts —
// schoolbook-quadratic.
func workMul(a, b Decimal) int64 {
	return decGroups(a.precision()) * decGroups(b.precision())
}

// WorkDiv is W for div: numerator groups × divisor groups, where the rescale shift
// E = rscale + s2 − s1 (the same selectDivScale as the result) widens the dividend when E ≥ 0 and
// the divisor when E < 0 (s1 > 1000, past the display clamp) — the operands Div actually divides
// (cost.md §3). A zero divisor returns 1 — the operation traps 22012 before any work.
func workDiv(a, b Decimal) int64 {
	if b.IsZero() {
		return 1
	}
	rscale := selectDivScale(a, b)
	e := int64(rscale) + int64(b.scale) - int64(a.scale)
	if e >= 0 {
		return decGroups(a.precision()+uint32(e)) * decGroups(b.precision())
	}
	return decGroups(a.precision()) * decGroups(b.precision()+uint32(-e))
}

// WorkMod is W for mod: the aligned divmod — the product of the aligned group counts. A zero
// divisor returns 1.
func workMod(a, b Decimal) int64 {
	if b.IsZero() {
		return 1
	}
	a1, a2 := alignedDigits(a.precision(), a.scale, b.precision(), b.scale)
	return decGroups(a1) * decGroups(a2)
}

// ============================================================================
// Exact-numeric transcendentals — sqrt / ln / exp / log / power over decimal
// (spec/design/decimal.md §8). A hand-rolled, byte-exact port of PostgreSQL's
// arbitrary-precision numeric.c (sqrt_var / ln_var / exp_var / log_var /
// power_var / power_var_int), identical to the Rust and TS cores by construction
// (every step is exact-decimal limb arithmetic; the scale estimates use no libm
// transcendental — only the correctly-rounded string→f64 path PG keeps).
// ============================================================================

const (
	minSigDigits    = int64(16)               // PG NUMERIC_MIN_SIG_DIGITS
	decDigits       = int64(4)                // PG DEC_DIGITS — base-10⁴ group size
	maxDisplayScale = int64(maxPrecision)     // PG NUMERIC_MAX_DISPLAY_SCALE (1000)
	maxResultScale  = int64(maxPrecision) * 2 // PG NUMERIC_MAX_RESULT_SCALE (2000)
	numericWeightMx = int64(32767)            // PG NUMERIC_WEIGHT_MAX (PG_INT16_MAX)
)

func logZero() error {
	return newError(InvalidArgumentForLog, "cannot take logarithm of zero")
}

func logNegative() error {
	return newError(InvalidArgumentForLog, "cannot take logarithm of a negative number")
}

// nbaseWeight is PG NumericVar `weight`: the base-10⁴ weight of the MSD = floor((precision−1−scale)/4)
// (the decimal exponent of the MSD floored into base-10⁴ groups). Zero → 0. Value-derived, so
// identical across cores regardless of internal limb base (decimal.md §7 #11).
func (d Decimal) nbaseWeight() int64 {
	if d.IsZero() {
		return 0
	}
	return floorDiv4(int64(d.precision()) - 1 - int64(d.scale))
}

// toF64Estimate is PG `numericvar_to_double_no_overflow` = strtod(get_str_from_var()): the
// correctly-rounded nearest f64, deterministic across cores. Used ONLY by the scale estimates.
func (d Decimal) toF64Estimate() float64 {
	f, _ := strconv.ParseFloat(d.String(), 64) // ±Inf on range error, as PG ignores ERANGE
	return f
}

// mulExact is the exact product (scale s1+s2), NO cap check (PG mul_var; make_result caps later).
func (d Decimal) mulExact(o Decimal) Decimal {
	return newDecimal(d.neg != o.neg, d.scale+o.scale, magMul(d.limbs, o.limbs))
}

// mulVar is PG `mul_var(a, b, result, rscale)`: exact product rounded half-away to `rscale`
// fractional digits, result scale exactly `rscale`. rscale ≥ 0.
func (d Decimal) mulVar(o Decimal, rscale int64) Decimal {
	return d.mulExact(o).roundVar(rscale)
}

// roundVar is PG `round_var(var, rscale)`: round half-away to `rscale` fractional digits, uncapped.
// rscale ≥ 0 → result scale exactly rscale; rscale < 0 → round to a multiple of 10^(−rscale),
// result scale 0 (jed represents PG's transient negative dscale as the equal value at scale 0).
func (d Decimal) roundVar(rscale int64) Decimal {
	if rscale >= 0 {
		return d.roundToScale(uint32(rscale))
	}
	k := uint32(-rscale)
	pow := magPow10(d.scale + k)
	q, r := magDivMod(d.limbs, pow)
	if magCmp(magAdd(r, r), pow) >= 0 {
		q = magAdd(q, []uint32{1})
	}
	return newDecimal(d.neg, 0, magMulPow10(q, k))
}

// divVar is PG `div_var(a, b, result, rscale, round=true)`: a/b to exactly `rscale` fractional
// digits, half-away. rscale ≥ 0. Traps 22012 on a zero divisor. Uncapped.
func (d Decimal) divVar(o Decimal, rscale int64) (Decimal, error) {
	if o.IsZero() {
		return Decimal{}, decimalDivByZero()
	}
	return d.divRound(o, rscale, nil), nil
}

// divVarInt is PG `div_var_int(a, ival, 0, result, rscale, round=true)`.
func (d Decimal) divVarInt(ival int64, rscale int64) (Decimal, error) {
	var buf [3]uint32
	return d.divVar(decimalFromInt64Buf(ival, &buf), rscale)
}

// toI32IfInteger reports whether the value is an exact integer fitting int32 (PG's power_var_int
// gate). ok=false otherwise.
func (d Decimal) toI32IfInteger() (int32, bool) {
	if d.truncToScale(0).Cmp(d) != 0 {
		return 0, false
	}
	v, ok := d.toInt64Round()
	if !ok || v < math.MinInt32 || v > math.MaxInt32 {
		return 0, false
	}
	return int32(v), true
}

func maxI64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// sqrtVar is PG `sqrt_var(arg, result, rscale)`: √self rounded half-away to `rscale` fractional
// digits (rscale may be negative). Traps 2201F on a negative operand.
func (d Decimal) sqrtVar(rscale int64, m *costMeter) (Decimal, error) {
	if d.IsZero() {
		return decimalZero(uint32(maxI64(rscale, 0))), nil
	}
	if d.neg {
		return Decimal{}, newError(InvalidArgumentForPowerFunction,
			"cannot take square root of a negative number")
	}
	if err := decimalMathStep(m, rscale, true, d); err != nil {
		return Decimal{}, err
	}
	s := int64(d.scale)
	kc := maxI64(rscale, 0) + 1
	if 2*kc < s {
		kc = (s+1)/2 + 1 // ensure E = 2·kc − scale ≥ 0; extra guard never changes the rounded result
	}
	e := 2*kc - s
	n := magMulPow10(d.limbs, uint32(e))
	g := magIsqrt(n)
	atGuard := newDecimal(false, uint32(kc), g)
	return atGuard.roundVar(rscale), nil
}

// decSqrtMetered is sqrt(numeric) (PG numeric_sqrt): choose rscale for ≥ minSigDigits significant digits.
func (d Decimal) decSqrtMetered(m *costMeter) (Decimal, error) {
	if err := decimalMathStep(m, 0, false, d); err != nil {
		return Decimal{}, err
	}
	sweight := d.nbaseWeight()*decDigits/2 + 1
	rscale := minSigDigits - sweight
	rscale = minI64(maxI64(maxI64(rscale, int64(d.scale)), 0), maxDisplayScale)
	r, err := d.sqrtVar(rscale, m)
	if err != nil {
		return Decimal{}, err
	}
	return r.checkCap()
}

func minI64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// expVar is PG `exp_var(arg, result, rscale)`: e^self to `rscale` digits via a range-reduced
// Taylor series. Traps 22003 on overflow.
func (d Decimal) expVar(rscale int64, m *costMeter) (Decimal, error) {
	if err := decimalMathStep(m, rscale, false, d); err != nil {
		return Decimal{}, err
	}
	x := d
	val := d.toF64Estimate()
	if math.Abs(val) >= float64(maxResultScale*3) {
		if val > 0 {
			return Decimal{}, decimalOverflow()
		}
		return decimalZero(uint32(maxI64(rscale, 0))), nil
	}
	dweight := int64(val * 0.434294481903252)
	var ndiv2 int64
	if math.Abs(val) > 0.01 {
		n := int64(1)
		val /= 2
		for math.Abs(val) > 0.01 {
			n++
			val /= 2
		}
		ndiv2 = n
		localRscale := int64(x.scale) + ndiv2
		var err error
		x, err = x.divVarInt(int64(1)<<uint(ndiv2), localRscale)
		if err != nil {
			return Decimal{}, err
		}
	}
	sigDigits := 1 + dweight + rscale + int64(float64(ndiv2)*0.301029995663981)
	sigDigits = maxI64(sigDigits, 0) + 8
	localRscale := sigDigits - 1
	result := decimalFromInt64(1).addUncapped(x)
	elem := x.mulVar(x, localRscale)
	ni := int64(2)
	var err error
	elem, err = elem.divVarInt(ni, localRscale)
	if err != nil {
		return Decimal{}, err
	}
	for !elem.IsZero() {
		if err := decimalMathStep(m, localRscale, false, result, elem, x); err != nil {
			return Decimal{}, err
		}
		result = result.addUncapped(elem)
		elem = elem.mulVar(x, localRscale)
		ni++
		elem, err = elem.divVarInt(ni, localRscale)
		if err != nil {
			return Decimal{}, err
		}
	}
	for k := ndiv2; k > 0; k-- {
		if err := decimalMathStep(m, rscale, false, result); err != nil {
			return Decimal{}, err
		}
		lr := maxI64(sigDigits-result.nbaseWeight()*2*decDigits, 0)
		result = result.mulVar(result, lr)
	}
	return result.roundVar(rscale), nil
}

// decExpMetered is exp(numeric) (PG numeric_exp): choose rscale, then expVar.
func (d Decimal) decExpMetered(m *costMeter) (Decimal, error) {
	if err := decimalMathStep(m, 0, false, d); err != nil {
		return Decimal{}, err
	}
	val := d.toF64Estimate() * 0.434294481903252
	if val < float64(-maxResultScale) {
		val = float64(-maxResultScale)
	}
	if val > float64(maxResultScale) {
		val = float64(maxResultScale)
	}
	rscale := minSigDigits - int64(val)
	rscale = minI64(maxI64(maxI64(rscale, int64(d.scale)), 0), maxDisplayScale)
	r, err := d.expVar(rscale, m)
	if err != nil {
		return Decimal{}, err
	}
	return r.checkCap()
}

// lnVar is PG `ln_var(arg, result, rscale)`: the natural log of self (> 0) to `rscale` digits via
// sqrt range reduction + the atanh series. The caller guarantees self > 0.
func (d Decimal) lnVar(rscale int64, m *costMeter) (Decimal, error) {
	if err := decimalMathStep(m, rscale, false, d); err != nil {
		return Decimal{}, err
	}
	nineTenths := decimalFromDigitsScale(false, "9", 1)    // 0.9
	elevenTenths := decimalFromDigitsScale(false, "11", 1) // 1.1
	two := decimalFromInt64(2)
	one := decimalFromInt64(1)
	x := d
	fact := two
	nsqrt := int64(0)
	for x.Cmp(nineTenths) <= 0 {
		localRscale := rscale - x.nbaseWeight()*decDigits/2 + 8
		var err error
		x, err = x.sqrtVar(localRscale, m)
		if err != nil {
			return Decimal{}, err
		}
		fact = fact.mulVar(two, 0)
		nsqrt++
	}
	for x.Cmp(elevenTenths) >= 0 {
		localRscale := rscale - x.nbaseWeight()*decDigits/2 + 8
		var err error
		x, err = x.sqrtVar(localRscale, m)
		if err != nil {
			return Decimal{}, err
		}
		fact = fact.mulVar(two, 0)
		nsqrt++
	}
	localRscale := rscale + int64(float64(nsqrt+1)*0.301029995663981) + 8
	result, _ := x.sub(one).divVar(x.addUncapped(one), localRscale)
	xx := result
	zsq := result.mulVar(result, localRscale)
	ni := int64(1)
	for {
		if err := decimalMathStep(m, localRscale, false, result, xx, zsq); err != nil {
			return Decimal{}, err
		}
		ni += 2
		xx = xx.mulVar(zsq, localRscale)
		elem, _ := xx.divVarInt(ni, localRscale)
		if elem.IsZero() {
			break
		}
		result = result.addUncapped(elem)
		if elem.nbaseWeight() < result.nbaseWeight()-localRscale*2/decDigits {
			break
		}
	}
	return result.mulVar(fact, rscale), nil
}

// sub is the uncapped subtraction (x − o), the kernels' running form.
func (d Decimal) sub(o Decimal) Decimal { return d.addUncapped(o.negate()) }

// estimateLnDweight is the deterministic PG `estimate_ln_dweight(var)` — an estimate of
// trunc(log10(|ln(var)|)) (PG truncates toward zero via (int)), computed WITHOUT libm. var > 0.
func (d Decimal) estimateLnDweight(m *costMeter) (int64, error) {
	if d.IsZero() || d.neg {
		return 0, nil
	}
	nineTenths := decimalFromDigitsScale(false, "9", 1)
	elevenTenths := decimalFromDigitsScale(false, "11", 1)
	if d.Cmp(nineTenths) >= 0 && d.Cmp(elevenTenths) <= 0 {
		x := d.sub(decimalFromInt64(1))
		if x.IsZero() {
			return 0, nil
		}
		return int64(x.precision()) - 1 - int64(x.scale), nil // floor(log10(|var−1|))
	}
	t, err := d.lnVar(20, m)
	if err != nil {
		return 0, err
	}
	if t.IsZero() {
		return 0, nil
	}
	dw := int64(t.precision()) - 1 - int64(t.scale) // floor(log10(|ln(var)|))
	if dw < 0 {
		return dw + 1, nil
	}
	return dw, nil
}

// decLnMetered is ln(numeric) (PG numeric_ln).
func (d Decimal) decLnMetered(m *costMeter) (Decimal, error) {
	if err := decimalMathStep(m, 0, false, d); err != nil {
		return Decimal{}, err
	}
	if d.IsZero() {
		return Decimal{}, logZero()
	}
	if d.neg {
		return Decimal{}, logNegative()
	}
	lnDweight, err := d.estimateLnDweight(m)
	if err != nil {
		return Decimal{}, err
	}
	rscale := minSigDigits - lnDweight
	rscale = minI64(maxI64(maxI64(rscale, int64(d.scale)), 0), maxDisplayScale)
	r, err := d.lnVar(rscale, m)
	if err != nil {
		return Decimal{}, err
	}
	return r.checkCap()
}

// DecLog is log(base, num) (PG numeric_log / log_var): ln(num)/ln(base). Both > 0 (else 2201E).
func decLogMetered(base, num Decimal, m *costMeter) (Decimal, error) {
	if err := decimalMathStep(m, 0, false, base, num); err != nil {
		return Decimal{}, err
	}
	for _, v := range []Decimal{base, num} {
		if v.IsZero() {
			return Decimal{}, logZero()
		}
		if v.neg {
			return Decimal{}, logNegative()
		}
	}
	lnBaseDweight, err := base.estimateLnDweight(m)
	if err != nil {
		return Decimal{}, err
	}
	lnNumDweight, err := num.estimateLnDweight(m)
	if err != nil {
		return Decimal{}, err
	}
	resultDweight := lnNumDweight - lnBaseDweight
	rscale := minSigDigits - resultDweight
	rscale = minI64(maxI64(maxI64(maxI64(rscale, int64(base.scale)), int64(num.scale)), 0), maxDisplayScale)
	lnBaseRscale := maxI64(rscale+resultDweight-lnBaseDweight+8, 0)
	lnNumRscale := maxI64(rscale+resultDweight-lnNumDweight+8, 0)
	lnBase, err := base.lnVar(lnBaseRscale, m)
	if err != nil {
		return Decimal{}, err
	}
	lnNum, err := num.lnVar(lnNumRscale, m)
	if err != nil {
		return Decimal{}, err
	}
	r, err := lnNum.divVar(lnBase, rscale)
	if err != nil {
		return Decimal{}, err
	}
	return r.checkCap()
}

// decLog10Metered is log(numeric)/log10(numeric) — base-10 logarithm (PG one-arg log = log(10, x)).
func (d Decimal) decLog10Metered(m *costMeter) (Decimal, error) {
	if err := decimalMathStep(m, 0, false, d); err != nil {
		return Decimal{}, err
	}
	return decLogMetered(decimalFromInt64(10), d, m)
}

// log10Estimate is log10(self) = ln(self)/ln(10) to a ~30-digit guard — the deterministic
// libm-free replacement for power_var_int's log10(double) weight estimate. self > 0.
func (d Decimal) log10Estimate(m *costMeter) (Decimal, error) {
	guard := int64(30)
	lnSelf, err := d.lnVar(guard, m)
	if err != nil {
		return Decimal{}, err
	}
	lnTen, err := decimalFromInt64(10).lnVar(guard, m)
	if err != nil {
		return Decimal{}, err
	}
	r, _ := lnSelf.divVar(lnTen, guard)
	return r, nil
}

// powerVarInt is PG `power_var_int(base, exp, exp_dscale)`: base^exp for an integer exp.
func powerVarInt(base Decimal, exp int32, expDscale uint32, m *costMeter) (Decimal, error) {
	var f float64
	if !base.IsZero() {
		estimate, err := base.abs().log10Estimate(m)
		if err != nil {
			return Decimal{}, err
		}
		f = estimate.mulExact(decimalFromInt64(int64(exp))).toF64Estimate()
	}
	if f > float64(numericWeightMx+1)*float64(decDigits) {
		return Decimal{}, decimalOverflow()
	}
	if f+1 < float64(-maxDisplayScale) {
		return decimalZero(uint32(maxDisplayScale)), nil
	}
	fi := int64(f)
	rscale := minSigDigits - fi
	rscale = minI64(maxI64(maxI64(maxI64(rscale, int64(base.scale)), int64(expDscale)), 0), maxDisplayScale)
	switch exp {
	case 0:
		return decimalFromInt64(1).roundVar(rscale), nil
	case 1:
		return base.roundVar(rscale), nil
	case -1:
		r, err := decimalFromInt64(1).divVar(base, rscale)
		if err != nil {
			return Decimal{}, err
		}
		return r.checkCap()
	case 2:
		return base.mulVar(base, rscale).checkCap()
	}
	if base.IsZero() {
		if exp < 0 {
			return Decimal{}, decimalDivByZero()
		}
		return decimalZero(uint32(rscale)), nil
	}
	sigDigits := 1 + rscale + fi
	mask := uint32(exp)
	if exp < 0 {
		mask = uint32(-int64(exp))
	}
	guard, err := intLnFloor(uint64(mask), m)
	if err != nil {
		return Decimal{}, err
	}
	sigDigits += guard + 8
	neg := exp < 0
	baseProd := base
	var result Decimal
	if mask&1 == 1 {
		result = base
	} else {
		result = decimalFromInt64(1)
	}
	overflowed := false
	for {
		mask >>= 1
		if mask == 0 {
			break
		}
		if err := decimalMathStep(m, rscale, false, baseProd, result); err != nil {
			return Decimal{}, err
		}
		lr := maxI64(minI64(sigDigits-2*baseProd.nbaseWeight()*decDigits, 2*int64(baseProd.scale)), 0)
		baseProd = baseProd.mulVar(baseProd, lr)
		if mask&1 == 1 {
			lr2 := maxI64(minI64(sigDigits-(baseProd.nbaseWeight()+result.nbaseWeight())*decDigits,
				int64(baseProd.scale)+int64(result.scale)), 0)
			result = baseProd.mulVar(result, lr2)
		}
		if baseProd.nbaseWeight() > numericWeightMx || result.nbaseWeight() > numericWeightMx {
			if !neg {
				return Decimal{}, decimalOverflow()
			}
			result = decimalZero(0)
			overflowed = true
			break
		}
	}
	if neg && !overflowed {
		r, err := decimalFromInt64(1).divVar(result, rscale)
		if err != nil {
			return Decimal{}, err
		}
		return r.checkCap()
	}
	return result.roundVar(rscale).checkCap()
}

// powerVar is PG `power_var(base, exp, result)`: base^exp for a general exponent.
func powerVar(base, exp Decimal, m *costMeter) (Decimal, error) {
	if iexp, ok := exp.toI32IfInteger(); ok {
		return powerVarInt(base, iexp, exp.scale, m)
	}
	if base.IsZero() {
		return decimalZero(uint32(minSigDigits)), nil
	}
	// A negative base insists on an integer exponent (PG power_var): an integer exponent outside
	// power_var_int's int32 gate still arrives here, so integrality is tested by value, not by
	// the gate. The result's sign is the exponent's parity (odd → negative) and its magnitude is
	// computed over |base| (decimal.md §8).
	resNeg := false
	if base.neg {
		intExp := exp.truncToScale(0)
		if intExp.Cmp(exp) != 0 {
			return Decimal{}, newError(InvalidArgumentForPowerFunction,
				"a negative number raised to a non-integer power yields a complex result")
		}
		// Limbs are little-endian base 10^9 (even), so the units digit's parity is limb 0's.
		resNeg = len(intExp.limbs) > 0 && intExp.limbs[0]%2 == 1
		base = base.abs()
	}
	lnDweight, err := base.estimateLnDweight(m)
	if err != nil {
		return Decimal{}, err
	}
	localRscale := maxI64(8-lnDweight, 0)
	lnBase, err := base.lnVar(localRscale, m)
	if err != nil {
		return Decimal{}, err
	}
	lnNum := lnBase.mulVar(exp, localRscale)
	val := lnNum.toF64Estimate()
	if math.Abs(val) > float64(maxResultScale)*3.01 {
		if val > 0 {
			return Decimal{}, decimalOverflow()
		}
		return decimalZero(uint32(maxDisplayScale)), nil
	}
	val *= 0.434294481903252
	vi := int64(val)
	rscale := minSigDigits - vi
	rscale = minI64(maxI64(maxI64(maxI64(rscale, int64(base.scale)), int64(exp.scale)), 0), maxDisplayScale)
	sigDigits := maxI64(rscale+vi, 0)
	localRscale = maxI64(sigDigits-lnDweight+8, 0)
	lnBase, err = base.lnVar(localRscale, m)
	if err != nil {
		return Decimal{}, err
	}
	lnNum = lnBase.mulVar(exp, localRscale)
	r, err := lnNum.expVar(rscale, m)
	if err != nil {
		return Decimal{}, err
	}
	if resNeg && !r.IsZero() {
		r = r.negate() // a zero result stays positive (no negative zero)
	}
	return r.checkCap()
}

// DecPower is power(base, exp) over numeric (PG numeric_power, finite path). 0 ^ negative → 2201F.
func decPowerMetered(base, exp Decimal, m *costMeter) (Decimal, error) {
	if err := decimalMathStep(m, 0, false, base, exp); err != nil {
		return Decimal{}, err
	}
	sign1 := 1
	if base.IsZero() {
		sign1 = 0
	} else if base.neg {
		sign1 = -1
	}
	sign2 := 1
	if exp.IsZero() {
		sign2 = 0
	} else if exp.neg {
		sign2 = -1
	}
	if sign1 == 0 && sign2 < 0 {
		return Decimal{}, newError(InvalidArgumentForPowerFunction,
			"zero raised to a negative power is undefined")
	}
	return powerVar(base, exp, m)
}

// intLnFloor is floor(ln(n)) for n ≥ 1, computed deterministically via the exact ln (no libm) —
// PG's (int)log(fabs(exp)) guard in power_var_int.
func intLnFloor(n uint64, m *costMeter) (int64, error) {
	if n <= 1 {
		return 0, nil
	}
	r, err := decimalFromInt64(int64(n)).lnVar(12, m)
	if err != nil {
		return 0, err
	}
	v, _ := r.truncToScale(0).toInt64Round()
	return v, nil
}

// magIsqrt is floor(√n) for a magnitude n (base-10⁹ LSB-first), via Newton's method on big
// integers (x ← (x + n/x)/2 from x₀ = 10^⌈digits/2⌉ ≥ √n).
func magIsqrt(n []uint32) []uint32 {
	if len(n) == 0 {
		return nil
	}
	half := (magDigitCount(n) + 1) / 2
	x := magPow10(half)
	for {
		nDivX, _ := magDivMod(n, x)
		sum := magAdd(x, nDivX)
		y, _ := magDivMod(sum, []uint32{2})
		if magCmp(y, x) >= 0 {
			return x
		}
		x = y
	}
}

// ============================================================================
// Magnitude helpers — base 10^9, LSB-first, normalized (no high zero limbs).
// ============================================================================

func magTrim(limbs []uint32) []uint32 {
	n := len(limbs)
	for n > 0 && limbs[n-1] == 0 {
		n--
	}
	if n == 0 {
		return nil // a zero magnitude is always nil (so reflect.DeepEqual treats zeros equally)
	}
	return limbs[:n]
}

func magFromUint64(v uint64) []uint32 {
	return u128ToMag(u128{0, v})
}

// magFromDecimalStr parses a decimal-digit string (leading zeros allowed) into LSB-first
// base-10^9 limbs.
func magFromDecimalStr(s string) []uint32 {
	digits := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			digits = append(digits, s[i])
		}
	}
	var out []uint32
	end := len(digits)
	for end > 0 {
		start := end - decBaseDigits
		if start < 0 {
			start = 0
		}
		var limb uint32
		for _, c := range digits[start:end] {
			limb = limb*10 + uint32(c-'0')
		}
		out = append(out, limb)
		end = start
	}
	return magTrim(out)
}

// magToDecimalStr renders LSB-first limbs to a decimal-digit string with no leading zeros
// ("0" for zero).
func magToDecimalStr(limbs []uint32) string {
	if len(limbs) == 0 {
		return "0"
	}
	var b strings.Builder
	b.WriteString(strconv.FormatUint(uint64(limbs[len(limbs)-1]), 10))
	for i := len(limbs) - 2; i >= 0; i-- {
		s := strconv.FormatUint(uint64(limbs[i]), 10)
		b.WriteString(strings.Repeat("0", decBaseDigits-len(s)))
		b.WriteString(s)
	}
	return b.String()
}

func magDigitCount(limbs []uint32) uint32 {
	if len(limbs) == 0 {
		return 0
	}
	return limbDigits(limbs[len(limbs)-1]) + uint32(len(limbs)-1)*decBaseDigits
}

func magCmp(a, b []uint32) int {
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	for i := len(a) - 1; i >= 0; i-- {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func magAdd(a, b []uint32) []uint32 {
	n := len(a)
	if len(b) > n {
		n = len(b)
	}
	out := make([]uint32, 0, n+1)
	var carry uint64
	for i := 0; i < n; i++ {
		var x, y uint64
		if i < len(a) {
			x = uint64(a[i])
		}
		if i < len(b) {
			y = uint64(b[i])
		}
		sum := x + y + carry
		out = append(out, uint32(sum%decBase))
		carry = sum / decBase
	}
	if carry != 0 {
		out = append(out, uint32(carry))
	}
	return magTrim(out)
}

// magSub is a - b assuming a >= b.
func magSub(a, b []uint32) []uint32 {
	out := make([]uint32, 0, len(a))
	var borrow int64
	for i := 0; i < len(a); i++ {
		x := int64(a[i])
		var y int64
		if i < len(b) {
			y = int64(b[i])
		}
		diff := x - y - borrow
		if diff < 0 {
			diff += int64(decBase)
			borrow = 1
		} else {
			borrow = 0
		}
		out = append(out, uint32(diff))
	}
	return magTrim(out)
}

func magMul(a, b []uint32) []uint32 {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	out := make([]uint64, len(a)+len(b))
	for i, ai := range a {
		var carry uint64
		for j, bj := range b {
			cur := out[i+j] + uint64(ai)*uint64(bj) + carry
			out[i+j] = cur % decBase
			carry = cur / decBase
		}
		out[i+len(b)] += carry
	}
	res := make([]uint32, len(out))
	for i, x := range out {
		res[i] = uint32(x)
	}
	return magTrim(res)
}

// magMulSmall multiplies a magnitude by a single small factor s (0 <= s < BASE).
func magMulSmall(a []uint32, s uint64) []uint32 {
	if s == 0 || len(a) == 0 {
		return nil
	}
	return appendSmallProduct(make([]uint32, 0, len(a)+1), a, s)
}

// The caller can reserve low zero limbs for a decimal shift.
func appendSmallProduct(out, a []uint32, s uint64) []uint32 {
	var carry uint64
	for _, ai := range a {
		cur := uint64(ai)*s + carry
		out = append(out, uint32(cur%decBase))
		carry = cur / decBase
	}
	for carry != 0 {
		out = append(out, uint32(carry%decBase))
		carry /= decBase
	}
	return magTrim(out)
}

// magMulPow10 returns an owned product even when e is zero. Short
// division overwrites this buffer with the quotient.
func magMulPow10(a []uint32, e uint32) []uint32 {
	return magMulPow10Into(a, e, nil)
}

func magMulPow10Into(a []uint32, e uint32, digits *decimalDigits) []uint32 {
	if len(a) == 0 {
		return nil
	}
	if e == 0 {
		return append(digits.take(len(a)), a...)
	}
	full := int(e / decBaseDigits)
	rem := e % decBaseDigits
	shifted := digits.take(full + len(a) + 1)[:full]
	if rem == 0 {
		return append(shifted, a...)
	}
	return appendSmallProduct(shifted, a, pow10(rem))
}

// magPow10 is 10^e as a magnitude.
func magPow10(e uint32) []uint32 { return magMulPow10([]uint32{1}, e) }

func pow10(n uint32) uint64 {
	r := uint64(1)
	for i := uint32(0); i < n; i++ {
		r *= 10
	}
	return r
}

// magDivRoundWord overwrites a private numerator with its quotient,
// rounded half away from zero. The remainder is always below den, so
// each quotient digit fits one base-10^9 limb, even for a 64-bit count.
func magDivRoundWord(q []uint32, den uint64) []uint32 {
	var rem uint64
	for i := len(q) - 1; i >= 0; i-- {
		hi, lo := bits.Mul64(rem, decBase)
		lo, c := bits.Add64(lo, uint64(q[i]), 0)
		digit, r := bits.Div64(hi+c, lo, den)
		q[i], rem = uint32(digit), r
	}
	// Compare 2*rem >= den without overflowing a word. The rounded
	// quotient cannot exceed the original numerator, so the carry fits.
	if rem >= den-rem {
		for i, x := range q {
			if x+1 < uint32(decBase) {
				q[i]++
				break
			}
			q[i] = 0
		}
	}
	return magTrim(q)
}

// magDivMod is long division: (quotient, remainder) of num / den (den != 0). Each quotient
// limb is found by binary search in [0, BASE) — boring and identical across cores.
func magDivMod(num, den []uint32) ([]uint32, []uint32) {
	if magCmp(num, den) < 0 {
		return nil, append([]uint32(nil), num...)
	}
	quo := make([]uint32, len(num))
	var rem []uint32
	for i := len(num) - 1; i >= 0; i-- {
		// rem = rem*BASE + num[i] (shift up one limb, set the low limb).
		rem = append([]uint32{num[i]}, rem...)
		rem = magTrim(rem)
		lo, hi := uint64(0), decBase-1
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if magCmp(magMulSmall(den, mid), rem) <= 0 {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		quo[i] = uint32(lo)
		rem = magSub(rem, magMulSmall(den, lo))
	}
	return magTrim(quo), rem
}

// codecGroupCount is the number of base-10^4 groups the canonical codec (magToNbase4) would emit —
// ceil(digits / 4) of the unscaled magnitude, 0 for zero — without allocating them (the
// query-memory size schedule, spec/design/memory.md §3).
func (d *Decimal) codecGroupCount() int {
	if len(d.limbs) == 0 {
		return 0
	}
	return (9*(len(d.limbs)-1) + int(limbDigits(d.limbs[len(d.limbs)-1])) + 3) / 4
}

// magToNbase4 converts LSB-first base-10^9 limbs to MS-first base-10^4 groups. Zero → empty.
func magToNbase4(limbs []uint32) []uint16 {
	if len(limbs) == 0 {
		return nil
	}
	if out, ok := magToNbase4Small(limbs); ok {
		return out
	}
	return magToNbase4Limbs(limbs)
}

// magToNbase4Limbs is the general path of magToNbase4, through the decimal digit string.
func magToNbase4Limbs(limbs []uint32) []uint16 {
	s := magToDecimalStr(limbs)
	pad := (4 - len(s)%4) % 4
	padded := strings.Repeat("0", pad) + s
	out := make([]uint16, 0, len(padded)/4)
	for i := 0; i < len(padded); i += 4 {
		var g uint16
		for _, c := range padded[i : i+4] {
			g = g*10 + uint16(c-'0')
		}
		out = append(out, g)
	}
	return out
}

// magFromNbase4 converts MS-first base-10^4 groups to LSB-first base-10^9 limbs.
func magFromNbase4(groups []uint16) []uint32 {
	if len(groups) == 0 {
		return nil
	}
	if len(groups) <= smallNbase4Groups {
		return magFromNbase4Small(groups)
	}
	return magFromNbase4Limbs(groups)
}

// magFromNbase4Limbs is the general path of magFromNbase4, through the decimal digit string.
func magFromNbase4Limbs(groups []uint16) []uint32 {
	var b strings.Builder
	b.WriteString(strconv.FormatUint(uint64(groups[0]), 10))
	for _, g := range groups[1:] {
		s := strconv.FormatUint(uint64(g), 10)
		b.WriteString(strings.Repeat("0", 4-len(s)))
		b.WriteString(s)
	}
	return magFromDecimalStr(b.String())
}

// decimalMathStep reserves logical work and scratch before exact-kernel work (cost.md §8).
func decimalMathStep(m *costMeter, scale int64, sqrt bool, args ...Decimal) error {
	if m == nil {
		return nil
	}
	if scale < 0 {
		scale = -scale
	}
	digits := int64(32) + scale
	for _, a := range args {
		digits += int64(a.precision()) + int64(a.scale)
	}
	groups := (digits + 3) / 4
	work := groups * groups
	if sqrt {
		bits := int64(0)
		for n := digits; n > 0; n >>= 1 {
			bits++
		}
		work *= bits
	}
	m.Charge(costs.DecimalTranscend * work)
	if err := m.Checkpoint(); err != nil {
		return err
	}
	return m.ReserveScalar(8 * digits)
}

func (d Decimal) decSqrt() (Decimal, error)       { return d.decSqrtMetered(nil) }
func (d Decimal) decExp() (Decimal, error)        { return d.decExpMetered(nil) }
func (d Decimal) decLn() (Decimal, error)         { return d.decLnMetered(nil) }
func (d Decimal) decLog10() (Decimal, error)      { return d.decLog10Metered(nil) }
func decLog(base, num Decimal) (Decimal, error)   { return decLogMetered(base, num, nil) }
func decPower(base, exp Decimal) (Decimal, error) { return decPowerMetered(base, exp, nil) }

// ============================================================================
// Small-coefficient fast paths for Decimal (spec/design/decimal.md §1 "Inline small coefficients").
//
// A Decimal's coefficient is base-10^9 limbs. Almost every decimal a query meets — a numeric(12,2)
// column, a running sum, a product of two such values — has a coefficient far below 2^128, where the
// limb routines pay for slices they do not need. The operations a scan runs per row (decode, add,
// multiply, compare) first try these paths: lift both coefficients into a 128-bit integer, compute
// with math/bits, and lower the result back to limbs. Any step that does not fit reports false and
// the caller runs the limb routine, so results are bit-identical on either path (decimal_small_test.go
// holds the two to each other); decimal_work is computed from logical digit counts and is unaffected.

// u128 is an unsigned 128-bit integer.
type u128 struct{ hi, lo uint64 }

// smallMaxLimbs is the limb count that always fits a u128: four base-10^9 limbs are below 10^36.
const smallMaxLimbs = 4

// pow10U128[e] is 10^e for every e that fits a u128 (10^38 < 2^128 < 10^39).
var pow10U128 = func() [39]u128 {
	var t [39]u128
	t[0] = u128{0, 1}
	for e := 1; e < len(t); e++ {
		v, ok := mulU128(t[e-1], u128{0, 10})
		if !ok {
			panic("pow10U128: 10^38 must fit a u128")
		}
		t[e] = v
	}
	return t
}()

func (a u128) isZero() bool { return a.hi == 0 && a.lo == 0 }

func cmpU128(a, b u128) int {
	switch {
	case a.hi != b.hi:
		if a.hi < b.hi {
			return -1
		}
		return 1
	case a.lo != b.lo:
		if a.lo < b.lo {
			return -1
		}
		return 1
	}
	return 0
}

// addU128 is a + b; ok is false on overflow.
func addU128(a, b u128) (u128, bool) {
	lo, c := bits.Add64(a.lo, b.lo, 0)
	hi, c := bits.Add64(a.hi, b.hi, c)
	return u128{hi, lo}, c == 0
}

// subU128 is a - b for a >= b.
func subU128(a, b u128) u128 {
	lo, bw := bits.Sub64(a.lo, b.lo, 0)
	hi, _ := bits.Sub64(a.hi, b.hi, bw)
	return u128{hi, lo}
}

// mulU128 is a * b; ok is false on overflow.
func mulU128(a, b u128) (u128, bool) {
	if a.hi != 0 && b.hi != 0 {
		return u128{}, false
	}
	hi, lo := bits.Mul64(a.lo, b.lo)
	// At most one cross term is nonzero; its own high half must be zero.
	ch, cl := bits.Mul64(a.hi, b.lo)
	if a.hi == 0 {
		ch, cl = bits.Mul64(a.lo, b.hi)
	}
	if ch != 0 {
		return u128{}, false
	}
	hi, c := bits.Add64(hi, cl, 0)
	return u128{hi, lo}, c == 0
}

// magToU128 lifts base-10^9 limbs (at most smallMaxLimbs of them) into a u128.
func magToU128(l []uint32) (u128, bool) {
	switch len(l) {
	case 0:
		return u128{}, true
	case 1:
		return u128{0, uint64(l[0])}, true
	case 2:
		return u128{0, uint64(l[1])*decBase + uint64(l[0])}, true
	case 3, 4:
		// The top two limbs fit a uint64 (below 10^18); each further limb is one ×10^9 + limb step,
		// which cannot overflow below 10^36.
		v := u128{0, uint64(l[len(l)-1])*decBase + uint64(l[len(l)-2])}
		for i := len(l) - 3; i >= 0; i-- {
			hi, lo := bits.Mul64(v.lo, decBase)
			hi += v.hi * decBase
			lo, c := bits.Add64(lo, uint64(l[i]), 0)
			v = u128{hi + c, lo}
		}
		return v, true
	}
	return u128{}, false
}

// u128ToMag lowers v to canonical limbs: least-significant first, no high zero limb, nil for zero.
func u128ToMag(v u128) []uint32 {
	if v.hi == 0 {
		switch {
		case v.lo == 0:
			return nil
		case v.lo < decBase:
			return []uint32{uint32(v.lo)}
		case v.lo < decBase*decBase:
			return []uint32{uint32(v.lo % decBase), uint32(v.lo / decBase)}
		}
		return []uint32{uint32(v.lo % decBase), uint32(v.lo / decBase % decBase), uint32(v.lo / (decBase * decBase))}
	}
	return appendU128(make([]uint32, 0, 5), v)
}

func appendU128(out []uint32, v u128) []uint32 {
	for !v.isZero() {
		qhi, r := v.hi/decBase, v.hi%decBase
		qlo, rem := bits.Div64(r, v.lo, decBase)
		out = append(out, uint32(rem))
		v = u128{qhi, qlo}
	}
	return out
}

// smallDecimal builds a Decimal from a u128 coefficient, normalized as newDecimal does (zero is never
// negative).
func smallDecimal(neg bool, scale uint32, v u128) Decimal {
	limbs := u128ToMag(v)
	if limbs == nil {
		neg = false
	}
	return Decimal{neg: neg, scale: scale, limbs: limbs}
}

// smallAligned lifts d's and o's coefficients to their common scale max(d.Scale, o.Scale).
func smallAligned(d, o Decimal) (a, b u128, s uint32, ok bool) {
	if len(d.limbs) > smallMaxLimbs || len(o.limbs) > smallMaxLimbs {
		return a, b, 0, false
	}
	a, _ = magToU128(d.limbs)
	b, _ = magToU128(o.limbs)
	return alignU128(a, d.scale, b, o.scale)
}

// Only the operand with the smaller scale needs rescaling.
func alignU128(a u128, sa uint32, b u128, sb uint32) (u128, u128, uint32, bool) {
	s := max(sa, sb)
	if s-min(sa, sb) >= uint32(len(pow10U128)) {
		return a, b, s, false
	}
	ok := true
	if sa < s {
		a, ok = mulU128(a, pow10U128[s-sa])
	} else if sb < s {
		b, ok = mulU128(b, pow10U128[s-sb])
	}
	return a, b, s, ok
}

// addSmall is AddUncapped when both aligned coefficients and their sum fit a u128.
func addSmall(d, o Decimal) (Decimal, bool) {
	a, b, s, ok := smallAligned(d, o)
	if !ok {
		return Decimal{}, false
	}
	v, neg, ok := addSigned128(a, d.neg, b, o.neg)
	if !ok {
		return Decimal{}, false
	}
	return smallDecimal(neg, s, v), true
}

// addSigned128 combines aligned magnitudes, normalizing cancellation to +0.
func addSigned128(a u128, negA bool, b u128, negB bool) (u128, bool, bool) {
	if negA == negB {
		sum, ok := addU128(a, b)
		return sum, negA, ok
	}
	switch cmpU128(a, b) {
	case 0:
		return u128{}, false, true
	case 1:
		return subU128(a, b), negA, true
	}
	return subU128(b, a), negB, true
}

// cmpSmall is the magnitude comparison of d and o at their common scale, when both fit a u128.
func cmpSmall(d, o Decimal) (int, bool) {
	a, b, _, ok := smallAligned(d, o)
	if !ok {
		return 0, false
	}
	return cmpU128(a, b), true
}

// mulSmall is the exact coefficient product when it fits a u128.
func mulSmall(d, o Decimal) ([]uint32, bool) {
	if len(d.limbs) > smallMaxLimbs || len(o.limbs) > smallMaxLimbs {
		return nil, false
	}
	a, _ := magToU128(d.limbs)
	b, _ := magToU128(o.limbs)
	p, ok := mulU128(a, b)
	if !ok {
		return nil, false
	}
	return u128ToMag(p), true
}

// smallNbase4Groups is the group count whose value always fits a u128: nine base-10^4 groups are
// below 10^36.
const smallNbase4Groups = 9

// magFromNbase4Small converts at most smallNbase4Groups MS-first base-10^4 groups to limbs.
func magFromNbase4Small(groups []uint16) []uint32 {
	if len(groups) <= 4 { // below 10^16: one uint64
		var v uint64
		for _, g := range groups {
			v = v*10_000 + uint64(g)
		}
		return u128ToMag(u128{0, v})
	}
	var v u128
	for _, g := range groups {
		hi, lo := bits.Mul64(v.lo, 10_000)
		hi += v.hi * 10_000
		lo, c := bits.Add64(lo, uint64(g), 0)
		v = u128{hi + c, lo}
	}
	return u128ToMag(v)
}

// magToNbase4Small converts limbs that fit a u128 to MS-first base-10^4 groups (none for zero, and
// no leading zero group — the form magToNbase4 emits).
func magToNbase4Small(limbs []uint32) ([]uint16, bool) {
	v, ok := magToU128(limbs)
	if !ok {
		return nil, false
	}
	if v.isZero() {
		return nil, true
	}
	var rev [10]uint16 // a u128 has at most ten base-10^4 groups
	n := 0
	for !v.isZero() {
		qhi, r := v.hi/10_000, v.hi%10_000
		qlo, rem := bits.Div64(r, v.lo, 10_000)
		rev[n] = uint16(rem)
		n++
		v = u128{qhi, qlo}
	}
	out := make([]uint16, n)
	for i := range out {
		out[i] = rev[n-1-i]
	}
	return out, true
}

// limbDigits is the decimal digit count of a nonzero limb (below 10^9).
func limbDigits(v uint32) uint32 {
	switch {
	case v < 10:
		return 1
	case v < 100:
		return 2
	case v < 1_000:
		return 3
	case v < 10_000:
		return 4
	case v < 100_000:
		return 5
	case v < 1_000_000:
		return 6
	case v < 10_000_000:
		return 7
	case v < 100_000_000:
		return 8
	}
	return 9
}

// decimalBox co-allocates a short decimal's limbs with the value, so a decoded numeric of at most 18
// digits is one allocation rather than two.
type decimalBox struct {
	d     Decimal
	limbs [2]uint32
}

// smallBoxMax is the first coefficient that needs a third limb.
const smallBoxMax = decBase * decBase

// decimalValueU64 is DecimalValue of the decimal (neg, scale, v) for v below smallBoxMax, normalized
// as newDecimal does.
func decimalValueU64(neg bool, scale uint32, v uint64) Value {
	b := &decimalBox{}
	b.d = shortDecimal(neg, scale, v, b.limbs[:])
	return Value{kind: ValDecimal, ref: &b.d}
}

// shortDecimal writes a coefficient below smallBoxMax into two private limbs.
func shortDecimal(neg bool, scale uint32, v uint64, buf []uint32) Decimal {
	if v == 0 {
		return decimalZero(scale)
	}
	buf[0] = uint32(v % decBase)
	n := 1
	if v >= decBase {
		buf[1] = uint32(v / decBase)
		n++
	}
	return Decimal{neg: neg, scale: scale, limbs: buf[:n]}
}

// decimalValueInt64 is DecimalValue of the decimal whose unscaled integer at display scale `scale`
// is u — the load path for a fixed-width numeric(p,s) slot (spec/fileformat/format.md "Fixed-width
// column slot"), the inverse of Decimal.unscaledInt64.
func decimalValueInt64(u int64, scale uint32) Value {
	neg := u < 0
	m := uint64(u)
	if neg {
		m = -m // unsigned negation = |u| (handles MinInt64)
	}
	if m < smallBoxMax {
		return decimalValueU64(neg, scale, m)
	}
	// A magnitude of 10^18 or more is outside every fixed-width column's typmod; any bit pattern is
	// still a value.
	d := decimalFromInt64(u)
	d.scale = scale
	return DecimalValue(d)
}

// unscaledInt64 is the value's unscaled integer at column scale `columnScale` — d × 10^scale, the
// scale possibly negative — for a fixed-width numeric(p,s) leaf slot of 8 bytes or less. ok is false when the value has more than `scale` fractional
// digits or the integer is outside int64: a value store-coercion has not brought to the column's
// typmod.
func (d Decimal) unscaledInt64(columnScale int32) (int64, bool) {
	if columnScale < 0 {
		// A negative scale (spec/design/decimal.md §2): the integer divided by 10^|scale|.
		neg, m, ok := d.unscaledWide(columnScale)
		if !ok || m.hi != 0 || m.lo > 1<<63 || (m.lo == 1<<63 && !neg) {
			return 0, false
		}
		if neg {
			return -int64(m.lo), true // m.lo == 1<<63 wraps to MinInt64, the value meant
		}
		return int64(m.lo), true
	}
	scale := uint32(columnScale)
	if d.scale > scale || len(d.limbs) > 3 {
		return 0, false
	}
	var m uint64
	for i := len(d.limbs) - 1; i >= 0; i-- {
		hi, lo := bits.Mul64(m, decBase)
		if hi != 0 {
			return 0, false
		}
		var carry uint64
		m, carry = bits.Add64(lo, uint64(d.limbs[i]), 0)
		if carry != 0 {
			return 0, false
		}
	}
	for up := scale - d.scale; up > 0 && m != 0; up-- {
		hi, lo := bits.Mul64(m, 10)
		if hi != 0 {
			return 0, false
		}
		m = lo
	}
	if d.neg {
		if m > 1<<63 {
			return 0, false
		}
		return -int64(m), true // m == 1<<63 wraps to MinInt64, the value meant
	}
	if m > math.MaxInt64 {
		return 0, false
	}
	return int64(m), true
}

// decimalFromInt64Buf is decimalFromInt64 with the limbs in buf, for a caller whose operand does not
// outlive the call it is passed to (an accumulator's fold): no allocation when buf stays on its stack.
func decimalFromInt64Buf(v int64, buf *[3]uint32) Decimal {
	neg := v < 0
	u := uint64(v)
	if neg {
		u = -u // unsigned negation = |v| (handles MinInt64)
	}
	n := 0
	for u != 0 {
		buf[n] = uint32(u % decBase)
		u /= decBase
		n++
	}
	if n == 0 {
		return Decimal{}
	}
	return Decimal{neg: neg, limbs: buf[:n:n]}
}
