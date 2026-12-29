import { isPgSpace, radixPrefix, radixDigitValue } from "./numeric_input.ts";
import type { Meter } from "./cost.ts";
import { COSTS } from "./costs.ts";
// Exact base-10 decimal / numeric (spec/design/decimal.md).
//
// A value is (neg, coefficient, scale) = (-1)^neg · coefficient · 10^(-scale). The
// coefficient is a hand-rolled big integer in BASE-10^4 limbs, least-significant-first (the
// limb base/order is internal — only the rendered value and on-disk bytes are cross-core
// contracts, CLAUDE.md §2). Base 10^4 (not 10^9 like Rust/Go) keeps a limb product within JS's
// safe-integer range (2^53) WITHOUT bigint on the value path (bigint is permitted only as a
// test oracle, never here — the design forbids it so division rounding can't silently diverge).
// Always finite (no NaN/±Infinity) and normalized (no high zero limbs, no negative zero).
// Rounding is half away from zero (spec/design/decimal.md §3).

import { encodeInt } from "./encoding.ts";
import { engineError, type EngineError } from "./errors.ts";

const BASE = 10000; // 10^4: a limb holds 4 digits; products fit JS safe integers
const MAX_SAFE_BIG = BigInt(Number.MAX_SAFE_INTEGER);
const MIN_SAFE_BIG = -MAX_SAFE_BIG;
const BASE_DIGITS = 4;
// Max DECLARABLE precision of numeric(p,s), and the division display-scale clamp —
// spec/types/scalars.toml max_precision (PG NUMERIC_MAX_PRECISION, which is also its
// NUMERIC_MAX_DISPLAY_SCALE). NOT a cap on what an unconstrained value may carry.
export const MAX_PRECISION = 1000;
// Max integer-part digits ANY value may carry — spec/types/scalars.toml max_int_digits
// (PG (NUMERIC_WEIGHT_MAX + 1) * DEC_DIGITS; spec/design/decimal.md §2).
export const MAX_INT_DIGITS = 131072;
// Max digits after the point ANY value may carry — spec/types/scalars.toml max_scale
// (PG NUMERIC_DSCALE_MAX; spec/design/decimal.md §2).
export const MAX_SCALE = 16383;

// The magnitude clamp for a decimal literal's scientific e-notation exponent, tied to the format
// caps so lexing/parsing stays bounded — 1e9999999999 must not materialize a gigabyte of
// coefficient zeros — without changing any outcome: an exponent this large already drives the
// value past the caps (so it traps 22003 at resolve), and a zero coefficient still normalizes to 0
// (spec/design/grammar.md §14). Callers clamp the exponent magnitude to ±EXP_LIMIT while scanning.
export const EXP_LIMIT = MAX_INT_DIGITS + MAX_SCALE + 2;

// PG numeric.c constants for the exact-numeric transcendentals (spec/design/decimal.md §8).
const MIN_SIG_DIGITS = 16; // PG NUMERIC_MIN_SIG_DIGITS
const DEC_DIGITS = 4; // PG DEC_DIGITS — base-10⁴ group size
const MAX_DISPLAY_SCALE = MAX_PRECISION; // PG NUMERIC_MAX_DISPLAY_SCALE (1000)
const MAX_RESULT_SCALE = MAX_PRECISION * 2; // PG NUMERIC_MAX_RESULT_SCALE (2000)
const NUMERIC_WEIGHT_MAX = 32767; // PG NUMERIC_WEIGHT_MAX (PG_INT16_MAX)

function logZero(): EngineError {
  return engineError("invalid_argument_for_log", "cannot take logarithm of zero");
}
function logNegative(): EngineError {
  return engineError("invalid_argument_for_log", "cannot take logarithm of a negative number");
}

// decimalFromParts is the canonical [coefficient digits, scale] for a decimal literal, from its
// mantissa (intPart+frac) and an optional scientific exponent (already clamped to ±EXP_LIMIT by the
// caller's scanner; null means no exponent). The display scale is max(0, fracLen-exp); when the
// exponent drives it below zero the coefficient absorbs the surplus as trailing zeros at scale 0, so
// the value still reads coefficient × 10^(-scale). Shared by the lexer (bare 1.5e3) and the
// text→decimal coercion (numeric '1.5e3') so both spell the SAME value (spec/design/grammar.md §14);
// the result is fed to Decimal.fromDigitsScale and cap-checked at resolve.
export function decimalFromParts(
  intPart: string,
  frac: string,
  exp: number | null,
): [string, number] {
  const fracLen = frac.length;
  if (exp === null) return [intPart + frac, fracLen];
  const effScale = fracLen - exp;
  if (effScale >= 0) return [intPart + frac, effScale];
  return [intPart + frac + "0".repeat(-effScale), 0];
}

function overflow(): EngineError {
  return engineError(
    "numeric_value_out_of_range",
    "value out of range for type decimal",
  ).withDataType("decimal");
}

// numericFieldOverflow is 22003 for a value whose rounded value does not fit numeric(precision,
// scale): PostgreSQL's apply_typmod message and Detail (spec/design/error-fields.md §9.10). The bound
// is 10^(p−s), written `1` when p − s is 0. DataTypeName is left to the caller (a typmod coercion
// sets decimal; to_number's template typmod keeps it unset).
export function numericFieldOverflow(precision: number, scale: number): EngineError {
  const digits = precision - scale;
  const bound = digits === 0 ? "1" : `10^${digits}`;
  return engineError("numeric_value_out_of_range", "numeric field overflow").withDetail(
    `A field with precision ${precision}, scale ${scale} must round to an absolute value less than ${bound}.`,
  );
}

function divByZero(): EngineError {
  return engineError("division_by_zero", "division by zero");
}

// Decimal is an exact base-10 decimal. `neg` is the sign (always false for zero — no negative
// zero); `scale` is the display scale; `limbs` is the coefficient magnitude (base 10^4,
// LSB-first, no high zero limbs; empty == zero).
export class Decimal {
  /** Read the same finite numeric text as a SQL decimal literal, preserving scale. */
  static parse(text: string): Decimal {
    return parseDecimalLiteral(text).checkCap();
  }

  /** Exact decimal notation including trailing fractional zeros. */
  toString(): string {
    return this.render();
  }

  /** Serialize as a string so ordinary JSON readers never round the coefficient. */
  toJSON(): string {
    return this.render();
  }

  readonly neg: boolean;
  readonly scale: number;
  readonly limbs: number[];

  private constructor(neg: boolean, scale: number, limbs: number[]) {
    this.neg = neg;
    this.scale = scale;
    this.limbs = limbs;
  }

  // fromParts constructs from raw parts, normalizing (trim high zero limbs; force neg=false
  // for zero). The single choke-point every constructor ends with.
  static fromParts(neg: boolean, scale: number, limbs: number[]): Decimal {
    const trimmed = magTrim(limbs);
    return new Decimal(trimmed.length === 0 ? false : neg, scale, trimmed);
  }

  // zero is zero at the given display scale.
  static zero(scale: number): Decimal {
    return new Decimal(false, scale, []);
  }

  // fromBigInt is the exact decimal of an integer (the lossless int→decimal cast, scale 0).
  static fromBigInt(v: bigint): Decimal {
    return Decimal.fromCoefficient(v, 0);
  }

  // Exact signed coefficient at a nonnegative display scale. Unpack three
  // limbs per bigint division until the remaining magnitude is safe.
  static fromCoefficient(v: bigint, scale: number): Decimal {
    if (v >= MIN_SAFE_BIG && v <= MAX_SAFE_BIG) return Decimal.fromUnscaledNumber(Number(v), scale);
    const neg = v < 0n;
    let mag = neg ? -v : v;
    const limbs: number[] = [];
    while (mag > MAX_SAFE_BIG) {
      const chunk = Number(mag % 1_000_000_000_000n);
      mag /= 1_000_000_000_000n;
      const q = Math.floor(chunk / BASE);
      const high = Math.floor(q / BASE);
      limbs.push(chunk - q * BASE, q - high * BASE, high);
    }
    let top = Number(mag);
    while (top > 0) {
      const q = Math.floor(top / BASE);
      limbs.push(top - q * BASE);
      top = q;
    }
    return new Decimal(neg, scale, limbs);
  }

  // fromRadixDigits is the integer whose radix-base (2, 8, or 16) digits are `digits` (ASCII, no
  // separators), at scale 0 — PostgreSQL numeric_in's non-decimal integer input (numeric '0xff',
  // decimal.md §2). A value certainly above the MAX_INT_DIGITS cap traps 22003 before any
  // conversion work (a resource guard: base^(n-1) >= 2^435412 > 10^131072); the caller's cap check
  // decides the rest.
  static fromRadixDigits(neg: boolean, digits: string, base: number): Decimal {
    const sig = digits.replace(/^0+/, "");
    const bits = base === 16 ? 4 : base === 8 ? 3 : 1;
    if (sig.length > 0 && (sig.length - 1) * bits >= 435412) throw overflow();
    // Fold the digits in groups worth at most 2^28, so each step is one multiply-by-small and add
    // over the LSB-first limbs (products stay exact in a JS number).
    const group = Math.floor(28 / bits);
    const limbs: number[] = [];
    for (let start = 0; start < sig.length; start += group) {
      const end = Math.min(start + group, sig.length);
      let carry = 0;
      let mul = 1;
      for (let k = start; k < end; k++) {
        carry = carry * base + parseInt(sig[k]!, base);
        mul *= base;
      }
      for (let k = 0; k < limbs.length; k++) {
        const cur = limbs[k]! * mul + carry;
        limbs[k] = cur % BASE;
        carry = Math.floor(cur / BASE);
      }
      while (carry !== 0) {
        limbs.push(carry % BASE);
        carry = Math.floor(carry / BASE);
      }
    }
    return Decimal.fromParts(neg, 0, limbs);
  }

  // fromDigitsScale builds from a sign, an unscaled coefficient as a decimal-digit string
  // (leading zeros allowed), and a scale. The literal/parse entry point — it does NOT enforce
  // the precision/scale caps (the caller checks them at resolve, trapping 22003).
  static fromDigitsScale(neg: boolean, digits: string, scale: number): Decimal {
    return Decimal.fromParts(neg, scale, magFromDecimalStr(digits));
  }

  // exactFromFloat64 builds the EXACT base-10 decimal equal to a finite IEEE binary64
  // (spec/design/float.md §6; the cross-core float→decimal contract). A binary64 is
  // mantissa·2^exp; for exp ≥ 0 the value is mantissa·2^exp (an integer, scale 0); for exp < 0
  // it is mantissa·5^|exp| · 10^(-|exp|) (since 2^-k = 5^k·10^-k), an exact terminating decimal
  // of scale |exp|. Computed with the limb machinery (magMulSmall by 2 or 5) so it is
  // byte-identical across cores — NOT via Number#toString's shortest round-trip form. Matches Go
  // `exactDecimalFromFloat64`. The caller must reject NaN/±Infinity (→ 22003) before calling.
  static exactFromFloat64(f: number): Decimal {
    if (f === 0) return Decimal.zero(0); // +0 and -0 both → exact 0
    const buf = new DataView(new ArrayBuffer(8));
    buf.setFloat64(0, f, false); // big-endian (layout is irrelevant — we read the same bits back)
    const bits = buf.getBigUint64(0, false);
    return exactFromBits(bits, 11, 52, 1075, -1074);
  }

  // exactFromFloat32 is exactFromFloat64 on the IEEE binary32 significand/exponent (24-bit
  // mantissa: 23 stored + the implicit leading 1; 8-bit exponent, bias 127). The exact value of a
  // binary32 is identical whether the source is read as 32-bit or widened to 64-bit, so the cast
  // operates on the binary32 bit pattern directly (spec/design/float.md §6).
  static exactFromFloat32(f: number): Decimal {
    if (f === 0) return Decimal.zero(0);
    const buf = new DataView(new ArrayBuffer(4));
    buf.setFloat32(0, f, false);
    const bits = BigInt(buf.getUint32(0, false));
    return exactFromBits(bits, 8, 23, 150, -149);
  }

  // fromFloat64DblDig is PostgreSQL's float8_numeric: the binary64 value printed with %.15g
  // (DBL_DIG significant digits) and read back as a numeric. Used by the jsonpath .double() method
  // (spec/design/jsonpath.md §3.1) and a float PASSING value; the caller has already rejected NaN
  // and ±Infinity.
  static fromFloat64DblDig(f: number): Decimal {
    return Decimal.fromFloatSigDigits(f, 15);
  }

  // fromFloat32FltDig is PostgreSQL's float4_numeric: %.6g (FLT_DIG) of the binary32 value (held
  // widened, exactly, in a Number).
  static fromFloat32FltDig(f: number): Decimal {
    return Decimal.fromFloatSigDigits(f, 6);
  }

  // fromFloatSigDigits is a finite float printed with %.<sig>g and read back as a numeric. The
  // digits come from the EXACT decimal expansion (exactFromFloat64), rounded to sig significant
  // digits half-to-even (glibc's printf rounds the exact value to nearest, ties to even), with
  // trailing fractional zeros trimmed — %g drops them, and an exponent form reads back at display
  // scale max(0, digits − exponent). Pure integer arithmetic, so every core agrees bit-for-bit.
  private static fromFloatSigDigits(f: number, sig: number): Decimal {
    const exact = Decimal.exactFromFloat64(f);
    const digits = exact.precision();
    if (digits <= sig) return exact;
    const drop = digits - sig;
    const pow = magPow10(drop);
    const [quotient, r] = magDivMod(exact.limbs, pow);
    let q = quotient;
    const c = magCmp(magAdd(r, r), pow);
    if (c > 0 || (c === 0 && q.length > 0 && q[0]! % 2 === 1)) {
      q = magAdd(q, [1]);
    }
    const rounded =
      exact.scale >= drop
        ? Decimal.fromParts(exact.neg, exact.scale - drop, q)
        : Decimal.fromParts(exact.neg, 0, magMulPow10(q, drop - exact.scale));
    // Trim trailing fractional zeros (the value is unchanged).
    let coeff = magToDecimalStr(rounded.limbs);
    let scale = rounded.scale;
    while (scale > 0 && coeff.endsWith("0")) {
      coeff = coeff.slice(0, -1);
      scale--;
    }
    return Decimal.fromDigitsScale(rounded.neg, coeff, scale);
  }

  isZero(): boolean {
    return this.limbs.length === 0;
  }

  // precision is the number of significant digits in the coefficient (0 for zero).
  precision(): number {
    return magDigitCount(this.limbs);
  }

  // checkCap traps 22003 if this (unconstrained) value exceeds the numeric-format caps
  // (spec/design/decimal.md §2): more than MAX_INT_DIGITS integer-part digits or a scale
  // over MAX_SCALE — PG's make_result / numeric_in checks.
  checkCap(): Decimal {
    const p = this.precision();
    const intDigits = p > this.scale ? p - this.scale : 0;
    if (intDigits > MAX_INT_DIGITS || this.scale > MAX_SCALE) throw overflow();
    return this;
  }

  // canonicalString is a collision-free string of the value-canonical form (trailing
  // fractional zeros stripped), for DISTINCT dedup — so 1.5 and 1.50 collapse (decimal.md §5).
  canonicalString(): string {
    if (this.limbs.length === 0) return "+0e0";
    let digits = magToDecimalStr(this.limbs);
    let scale = this.scale;
    while (scale > 0 && digits.endsWith("0")) {
      digits = digits.slice(0, -1);
      scale--;
    }
    return `${this.neg ? "-" : "+"}${digits}e${scale}`;
  }

  // cmpValue is the total order over finite decimals by value: <0, 0, >0.
  cmpValue(o: Decimal): number {
    if (this.neg !== o.neg) return this.neg ? -1 : 1; // neg < non-neg; zero is non-neg
    let m: number;
    if (this.scale === o.scale) {
      m = magCmp(this.limbs, o.limbs);
    } else {
      const az = this.limbs.length === 0;
      const bz = o.limbs.length === 0;
      if (az || bz) {
        // A zero stays zero at any scale.
        m = az ? (bz ? 0 : -1) : 1;
      } else {
        // Aligned to the common scale, the coefficient with more digits is the larger: the digit
        // counts settle most comparisons without building the scaled coefficients.
        const s = Math.max(this.scale, o.scale);
        const da = magDigitCount(this.limbs) + (s - this.scale);
        const db = magDigitCount(o.limbs) + (s - o.scale);
        if (da !== db) {
          m = da < db ? -1 : 1;
        } else if (da <= 15) {
          // Both aligned coefficients are below 10^15 < 2^53 (and each shift below 15 digits):
          // exact as JS numbers.
          const x = magToNumber(this.limbs) * 10 ** (s - this.scale);
          const y = magToNumber(o.limbs) * 10 ** (s - o.scale);
          m = x < y ? -1 : x > y ? 1 : 0;
        } else {
          m = magCmp(magMulPow10(this.limbs, s - this.scale), magMulPow10(o.limbs, s - o.scale));
        }
      }
    }
    return this.neg ? -m : m;
  }

  // render is the canonical decimal string (spec/design/decimal.md §6): optional '-', the
  // integer digits, and — iff scale > 0 — '.' and exactly `scale` fractional digits.
  render(): string {
    let digits = magToDecimalStr(this.limbs); // "0" for zero
    const sign = this.neg ? "-" : "";
    if (this.scale === 0) return sign + digits;
    const want = this.scale + 1;
    if (digits.length < want) digits = "0".repeat(want - digits.length) + digits;
    const point = digits.length - this.scale;
    return `${sign}${digits.slice(0, point)}.${digits.slice(point)}`;
  }

  // negate flips the sign (zero stays +0).
  negate(): Decimal {
    return Decimal.fromParts(!this.neg, this.scale, this.limbs);
  }

  // addUncapped is exact addition, result scale max(s1,s2), WITHOUT the §2 format-cap check —
  // the running form for the SUM/AVG accumulator, which (like PG) checks the cap only on the
  // FINAL result, not each intermediate (spec/design/decimal.md §2, determinism.md §7). That
  // makes the trap order-independent: whether a fold overflows no longer depends on the order
  // rows are summed. Standalone arithmetic uses add (capped).
  addUncapped(o: Decimal): Decimal {
    if (this.scale === o.scale && this.limbs.length <= 3 && o.limbs.length <= 3) {
      // Both magnitudes are below 10^12: the signed sum is exact in a number.
      const x = magToNumber(this.limbs);
      const y = magToNumber(o.limbs);
      const r = (this.neg ? -x : x) + (o.neg ? -y : y);
      return Decimal.fromUnscaledNumber(r, this.scale);
    }
    const s = Math.max(this.scale, o.scale);
    // magAdd / magSub / magCmp only read their operands, so an operand already at the common scale
    // is used as is.
    const a = s === this.scale ? this.limbs : magMulPow10(this.limbs, s - this.scale);
    const b = s === o.scale ? o.limbs : magMulPow10(o.limbs, s - o.scale);
    if (this.neg === o.neg) return Decimal.fromParts(this.neg, s, magAdd(a, b));
    const c = magCmp(a, b);
    if (c === 0) return Decimal.zero(s);
    if (c > 0) return Decimal.fromParts(this.neg, s, magSub(a, b));
    return Decimal.fromParts(o.neg, s, magSub(b, a));
  }

  // add is exact addition, result scale max(s1,s2); traps 22003 at the cap.
  add(o: Decimal): Decimal {
    return this.addUncapped(o).checkCap();
  }

  // sub is this - o (= this + (-o)).
  sub(o: Decimal): Decimal {
    return this.add(o.negate());
  }

  // mul is exact multiplication, result scale s1+s2; traps 22003 at the integer-digit cap.
  // A product scale over MAX_SCALE ROUNDS to it instead of trapping (PG numeric_mul rounds
  // the exact product — spec/design/decimal.md §2).
  mul(o: Decimal): Decimal {
    const scale = this.scale + o.scale;
    if (this.limbs.length <= 2 && o.limbs.length <= 2 && scale <= MAX_SCALE) {
      // Both magnitudes are below 10^8: a product below 2^53 is exact in a number, and its at most 16
      // digits are within the integer-digit cap.
      const p = magToNumber(this.limbs) * magToNumber(o.limbs);
      if (p <= Number.MAX_SAFE_INTEGER) {
        return Decimal.fromUnscaledNumber(this.neg !== o.neg ? -p : p, scale);
      }
    }
    let exact = Decimal.fromParts(this.neg !== o.neg, scale, magMul(this.limbs, o.limbs));
    if (scale > MAX_SCALE) exact = exact.roundToScale(MAX_SCALE);
    return exact.checkCap();
  }

  // div is this / o with PG's select_div_scale result scale, rounded half away from zero
  // (spec/design/decimal.md §4). Traps 22012 on a zero divisor, 22003 at the cap.
  div(o: Decimal): Decimal {
    if (o.isZero()) throw divByZero();
    const rscale = selectDivScale(this, o);
    if (this.isZero()) return Decimal.zero(rscale);
    // E = rscale + s2 − s1. It is negative when the dividend's scale exceeds select_div_scale's
    // 1000-digit display clamp (s1 > 1000): the quotient then has FEWER fractional digits than the
    // dividend, so the shift moves to the divisor instead (N = |C1|, D = |C2|·10^−E) — never a
    // negative array length (decimal.md §4).
    const e = rscale + o.scale - this.scale;
    const numer = e >= 0 ? magMulPow10(this.limbs, e) : this.limbs;
    const denom = e >= 0 ? o.limbs : magMulPow10(o.limbs, -e);
    const [q, r] = magDivMod(numer, denom);
    // Round half away from zero: if 2*r >= |divisor|, round the magnitude up.
    let quo = q;
    if (magCmp(magAdd(r, r), denom) >= 0) quo = magAdd(quo, [1]);
    return Decimal.fromParts(this.neg !== o.neg, rscale, quo).checkCap();
  }

  // rem is this % o — remainder of truncated division; result scale max(s1,s2), sign of the
  // dividend (matches the integer %). Traps 22012 on a zero divisor.
  rem(o: Decimal): Decimal {
    if (o.isZero()) throw divByZero();
    const s = Math.max(this.scale, o.scale);
    const a = magMulPow10(this.limbs, s - this.scale);
    const b = magMulPow10(o.limbs, s - o.scale);
    const [, r] = magDivMod(a, b);
    return Decimal.fromParts(this.neg, s, r);
  }

  // roundToScale rounds to target scale, half away from zero (spec/design/decimal.md §3).
  // Increasing the scale only appends zeros (exact).
  roundToScale(target: number): Decimal {
    if (target >= this.scale) {
      return Decimal.fromParts(this.neg, target, magMulPow10(this.limbs, target - this.scale));
    }
    const pow = magPow10(this.scale - target);
    const [q, r] = magDivMod(this.limbs, pow);
    let quo = q;
    if (magCmp(magAdd(r, r), pow) >= 0) quo = magAdd(quo, [1]);
    return Decimal.fromParts(this.neg, target, quo);
  }

  // abs is the magnitude, preserving scale — the abs(numeric) scalar function
  // (spec/design/functions.md §9). Cannot overflow.
  abs(): Decimal {
    return Decimal.fromParts(false, this.scale, this.limbs.slice());
  }

  // roundPlaces is PG round(numeric, n) (spec/design/functions.md §9): round half away from zero
  // to n fractional places. n >= 0 rounds to scale n (delegating to roundToScale, with n clamped
  // at MAX_SCALE like PG numeric_round); n < 0 rounds to the LEFT of the point — result scale 0,
  // value a multiple of 10^-n (round(150, -2) = 200). roundPlaces(0) is round(x). Traps 22003
  // when the round-up carry pushes a value at the integer-digit cap over it (decimal.md §4).
  roundPlaces(n: number): Decimal {
    if (n >= 0) {
      return this.roundToScale(Math.min(n, MAX_SCALE)).checkCap();
    }
    // Drop this.scale + k digits of the magnitude (rounding half away), then re-append the k
    // integer zeros. k is capped at the digit count + 1: beyond that every value rounds to 0
    // (or a single carried 1), so the clamp changes no result but bounds the work.
    const k = Math.min(-n, this.precision() + 1);
    const pow = magPow10(this.scale + k);
    const [q, r] = magDivMod(this.limbs, pow);
    let quo = q;
    if (magCmp(magAdd(r, r), pow) >= 0) quo = magAdd(quo, [1]);
    return Decimal.fromParts(this.neg, 0, magMulPow10(quo, k)).checkCap();
  }

  // truncToScale truncates toward zero to target scale — drop the dropped fractional digits, no
  // rounding. Increasing the scale only appends zeros (exact). Truncation never grows the
  // magnitude, so it cannot overflow. The toward-zero core of trunc (spec/design/functions.md §9).
  truncToScale(target: number): Decimal {
    if (target >= this.scale) {
      return Decimal.fromParts(this.neg, target, magMulPow10(this.limbs, target - this.scale));
    }
    const pow = magPow10(this.scale - target);
    const [q] = magDivMod(this.limbs, pow);
    return Decimal.fromParts(this.neg, target, q);
  }

  // truncPlaces is PG trunc(numeric, n) (spec/design/functions.md §9): truncate toward zero to n
  // fractional places. n >= 0 truncates to scale n (trunc(1.567, 2) = 1.56, clamped at MAX_SCALE);
  // n < 0 truncates to the LEFT of the point — result scale 0, a multiple of 10^-n
  // (trunc(1234.5, -2) = 1200). truncPlaces(0) is trunc(x). Cannot overflow (truncation never
  // grows the magnitude — mirrors roundPlaces minus the round-up carry).
  truncPlaces(n: number): Decimal {
    if (n >= 0) {
      return this.truncToScale(Math.min(n, MAX_SCALE));
    }
    const k = Math.min(-n, this.precision() + 1);
    const pow = magPow10(this.scale + k);
    const [q] = magDivMod(this.limbs, pow);
    return Decimal.fromParts(this.neg, 0, magMulPow10(q, k));
  }

  // ceil is ceil(numeric) — round toward +∞ to scale 0 (spec/design/functions.md §9).
  ceil(): Decimal {
    return this.roundToBound(false);
  }

  // floor is floor(numeric) — round toward −∞ to scale 0.
  floor(): Decimal {
    return this.roundToBound(true);
  }

  // roundToBound is the shared kernel for ceil/floor to scale 0: drop the fraction toward zero,
  // then grow the magnitude by one iff a fraction was dropped AND the requested direction points
  // away from zero for this sign — ceil (towardNeg = false) grows a positive value, floor
  // (towardNeg = true) grows a negative one. A carry can push a value at the integer-digit cap
  // over it → 22003 (like round).
  roundToBound(towardNeg: boolean): Decimal {
    if (this.scale === 0) return this;
    const pow = magPow10(this.scale);
    const [q, r] = magDivMod(this.limbs, pow);
    let quo = q;
    const hasFrac = r.some((x) => x !== 0);
    if (hasFrac && this.neg === towardNeg) quo = magAdd(quo, [1]);
    return Decimal.fromParts(this.neg, 0, quo).checkCap();
  }

  // coerceToTypmod coerces into numeric(precision, scale): round to scale (half away), then
  // trap 22003 if the integer-part digits exceed precision-scale (spec/design/decimal.md §2).
  coerceToTypmod(precision: number, scale: number): Decimal {
    // A negative scale rounds left of the point (display scale 0) and leaves |scale| trailing zeros
    // after the unscaled integer; the scale may also exceed the precision (PostgreSQL 15+).
    const rounded = scale >= 0 ? this.roundToScale(scale) : this.roundPlaces(scale);
    const zeros = scale >= 0 ? 0 : -scale;
    // |value × 10^scale| < 10^precision; zero always fits.
    if (!rounded.isZero() && rounded.precision() > precision + zeros) {
      throw numericFieldOverflow(precision, scale).withDataType("decimal");
    }
    return rounded;
  }

  // toBigIntRound rounds to an integer (scale 0, half away) and returns it as a bigint, or
  // null if it would exceed the i64 range (the decimal→int cast; caller range-checks).
  toBigIntRound(): bigint | null {
    const r = this.roundToScale(0);
    let v = 0n;
    const base = BigInt(BASE);
    for (let i = r.limbs.length - 1; i >= 0; i--) {
      v = v * base + BigInt(r.limbs[i]!);
    }
    const signed = r.neg ? -v : v;
    if (signed < -9223372036854775808n || signed > 9223372036854775807n) return null;
    return signed;
  }

  // ── EXACT-numeric transcendentals — sqrt / ln / exp / log / power over decimal
  // (spec/design/decimal.md §8). A hand-rolled, byte-exact port of PostgreSQL's
  // arbitrary-precision numeric.c, identical to the Rust and Go cores by construction (every step
  // is exact-decimal limb arithmetic; the scale estimates use no libm transcendental — only the
  // correctly-rounded string→f64 path PG keeps). Integer math uses Math.trunc/Math.floor to match
  // the cores' i64 semantics; the bit shifts use >>> to stay in uint32. ───────────────────────────

  // nbaseWeight is PG NumericVar `weight`: floor((precision−1−scale)/4) (the MSD's decimal exponent
  // floored into base-10⁴ groups). Zero → 0. Value-derived ⇒ identical across cores.
  nbaseWeight(): number {
    if (this.isZero()) return 0;
    return Math.floor((this.precision() - 1 - this.scale) / 4);
  }

  // toF64Estimate is PG numericvar_to_double_no_overflow = strtod(render()): the correctly-rounded
  // nearest f64 (deterministic across cores). Used ONLY by the scale estimates. ±Inf on overflow.
  toF64Estimate(): number {
    return Number(this.render());
  }

  // mulExact is the exact product (scale s1+s2), NO cap check (PG mul_var; make_result caps later).
  mulExact(o: Decimal): Decimal {
    return Decimal.fromParts(this.neg !== o.neg, this.scale + o.scale, magMul(this.limbs, o.limbs));
  }

  // mulVar is PG mul_var(a, b, rscale): exact product rounded half-away to `rscale` digits, result
  // scale exactly `rscale` (rscale ≥ 0 in every kernel use).
  mulVar(o: Decimal, rscale: number): Decimal {
    return this.mulExact(o).roundVar(rscale);
  }

  // roundVar is PG round_var(var, rscale): round half-away to `rscale` digits, uncapped. rscale ≥ 0
  // → result scale exactly rscale; rscale < 0 → round to a multiple of 10^(−rscale), result scale 0
  // (jed represents PG's transient negative dscale as the equal value at scale 0).
  roundVar(rscale: number): Decimal {
    if (rscale >= 0) return this.roundToScale(rscale);
    const k = -rscale;
    const pow = magPow10(this.scale + k);
    let [q, r] = magDivMod(this.limbs, pow);
    if (magCmp(magAdd(r, r), pow) >= 0) q = magAdd(q, [1]);
    return Decimal.fromParts(this.neg, 0, magMulPow10(q, k));
  }

  // divVar is PG div_var(a, b, rscale, round=true): a/b to exactly `rscale` digits, half-away.
  // rscale ≥ 0. Throws 22012 on a zero divisor. Uncapped.
  divVar(o: Decimal, rscale: number): Decimal {
    if (o.isZero()) throw divByZero();
    if (this.isZero()) return Decimal.zero(Math.max(rscale, 0));
    const e = rscale + o.scale - this.scale;
    let numer: number[];
    let denom: number[];
    if (e >= 0) {
      numer = magMulPow10(this.limbs, e);
      denom = o.limbs;
    } else {
      numer = this.limbs;
      denom = magMulPow10(o.limbs, -e);
    }
    let [q, r] = magDivMod(numer, denom);
    if (magCmp(magAdd(r, r), denom) >= 0) q = magAdd(q, [1]);
    return Decimal.fromParts(this.neg !== o.neg, Math.max(rscale, 0), q);
  }

  // divVarInt is PG div_var_int(a, ival, 0, rscale, round=true).
  divVarInt(ival: number, rscale: number): Decimal {
    return this.divVar(Decimal.fromBigInt(BigInt(ival)), rscale);
  }

  // subUncapped is the uncapped subtraction (x − o), the kernels' running form.
  subUncapped(o: Decimal): Decimal {
    return this.addUncapped(o.negate());
  }

  // toI32IfInteger returns the value as an i32 if it is an exact integer fitting int32, else null.
  toI32IfInteger(): number | null {
    if (this.truncToScale(0).cmpValue(this) !== 0) return null;
    const v = this.toBigIntRound();
    if (v === null || v < -2147483648n || v > 2147483647n) return null;
    return Number(v);
  }

  // sqrtVar is PG sqrt_var(arg, rscale): √self rounded half-away to `rscale` digits (rscale may be
  // negative). Throws 2201F on a negative operand.
  sqrtVar(rscale: number, m?: Meter): Decimal {
    if (this.isZero()) return Decimal.zero(Math.max(rscale, 0));
    if (this.neg)
      throw engineError(
        "invalid_argument_for_power_function",
        "cannot take square root of a negative number",
      );
    decimalMathStep(m, rscale, true, this);
    const s = this.scale;
    let kc = Math.max(rscale, 0) + 1;
    if (2 * kc < s) kc = Math.trunc((s + 1) / 2) + 1; // ensure E = 2·kc − s ≥ 0
    const e = 2 * kc - s;
    const g = magIsqrt(magMulPow10(this.limbs, e));
    return Decimal.fromParts(false, kc, g).roundVar(rscale);
  }

  // decSqrt is sqrt(numeric) (PG numeric_sqrt): choose rscale for ≥ 16 significant digits.
  decSqrt(m?: Meter): Decimal {
    decimalMathStep(m, 0, false, this);
    const sweight = Math.trunc((this.nbaseWeight() * DEC_DIGITS) / 2) + 1;
    let rscale = MIN_SIG_DIGITS - sweight;
    rscale = Math.min(Math.max(Math.max(rscale, this.scale), 0), MAX_DISPLAY_SCALE);
    return this.sqrtVar(rscale, m).checkCap();
  }

  // expVar is PG exp_var(arg, rscale): e^self to `rscale` digits via a range-reduced Taylor series.
  // Throws 22003 on overflow.
  expVar(rscale: number, m?: Meter): Decimal {
    decimalMathStep(m, rscale, false, this);
    let x: Decimal = this;
    let val = this.toF64Estimate();
    if (Math.abs(val) >= MAX_RESULT_SCALE * 3) {
      if (val > 0) throw overflow();
      return Decimal.zero(Math.max(rscale, 0));
    }
    // biome-ignore lint/suspicious/noApproximativeNumericConstant: log10(e) truncated to match the Rust+Go cores' literal (decimal.rs/decimal.go) so the ln/log/exp result-scale pick is byte-identical cross-core; Math.LOG10E is a different f64.
    const dweight = Math.trunc(val * 0.434294481903252);
    let ndiv2 = 0;
    if (Math.abs(val) > 0.01) {
      let n = 1;
      val /= 2;
      while (Math.abs(val) > 0.01) {
        n++;
        val /= 2;
      }
      ndiv2 = n;
      const localRscale = x.scale + ndiv2;
      x = x.divVarInt(2 ** ndiv2, localRscale);
    }
    let sigDigits = 1 + dweight + rscale + Math.trunc(ndiv2 * 0.301029995663981);
    sigDigits = Math.max(sigDigits, 0) + 8;
    const localRscale = sigDigits - 1;
    let result = Decimal.fromBigInt(1n).addUncapped(x);
    let elem = x.mulVar(x, localRscale);
    let ni = 2;
    elem = elem.divVarInt(ni, localRscale);
    while (!elem.isZero()) {
      decimalMathStep(m, localRscale, false, result, elem, x);
      result = result.addUncapped(elem);
      elem = elem.mulVar(x, localRscale);
      ni++;
      elem = elem.divVarInt(ni, localRscale);
    }
    for (let k = ndiv2; k > 0; k--) {
      decimalMathStep(m, rscale, false, result);
      const lr = Math.max(sigDigits - result.nbaseWeight() * 2 * DEC_DIGITS, 0);
      result = result.mulVar(result, lr);
    }
    return result.roundVar(rscale);
  }

  // decExp is exp(numeric) (PG numeric_exp): choose rscale, then expVar.
  decExp(m?: Meter): Decimal {
    decimalMathStep(m, 0, false, this);
    // biome-ignore lint/suspicious/noApproximativeNumericConstant: log10(e) truncated to match the Rust+Go cores' literal (decimal.rs/decimal.go) so the ln/log/exp result-scale pick is byte-identical cross-core; Math.LOG10E is a different f64.
    let val = this.toF64Estimate() * 0.434294481903252;
    val = Math.max(-MAX_RESULT_SCALE, Math.min(MAX_RESULT_SCALE, val));
    let rscale = MIN_SIG_DIGITS - Math.trunc(val);
    rscale = Math.min(Math.max(Math.max(rscale, this.scale), 0), MAX_DISPLAY_SCALE);
    return this.expVar(rscale, m).checkCap();
  }

  // lnVar is PG ln_var(arg, rscale): the natural log of self (> 0) to `rscale` digits via sqrt
  // range reduction + the atanh series. The caller guarantees self > 0.
  lnVar(rscale: number, m?: Meter): Decimal {
    decimalMathStep(m, rscale, false, this);
    const nineTenths = Decimal.fromDigitsScale(false, "9", 1); // 0.9
    const elevenTenths = Decimal.fromDigitsScale(false, "11", 1); // 1.1
    const two = Decimal.fromBigInt(2n);
    const one = Decimal.fromBigInt(1n);
    let x: Decimal = this;
    let fact = two;
    let nsqrt = 0;
    while (x.cmpValue(nineTenths) <= 0) {
      const localRscale = rscale - Math.trunc((x.nbaseWeight() * DEC_DIGITS) / 2) + 8;
      x = x.sqrtVar(localRscale, m); // self > 0 ⇒ never throws
      fact = fact.mulVar(two, 0);
      nsqrt++;
    }
    while (x.cmpValue(elevenTenths) >= 0) {
      const localRscale = rscale - Math.trunc((x.nbaseWeight() * DEC_DIGITS) / 2) + 8;
      x = x.sqrtVar(localRscale, m);
      fact = fact.mulVar(two, 0);
      nsqrt++;
    }
    const localRscale = rscale + Math.trunc((nsqrt + 1) * 0.301029995663981) + 8;
    let result = x.subUncapped(one).divVar(x.addUncapped(one), localRscale);
    let xx = result;
    const zsq = result.mulVar(result, localRscale);
    let ni = 1;
    for (;;) {
      decimalMathStep(m, localRscale, false, result, xx, zsq);
      ni += 2;
      xx = xx.mulVar(zsq, localRscale);
      const elem = xx.divVarInt(ni, localRscale);
      if (elem.isZero()) break;
      result = result.addUncapped(elem);
      if (elem.nbaseWeight() < result.nbaseWeight() - Math.trunc((localRscale * 2) / DEC_DIGITS))
        break;
    }
    return result.mulVar(fact, rscale);
  }

  // estimateLnDweight is the deterministic PG estimate_ln_dweight(var) — an estimate of
  // trunc(log10(|ln(var)|)) (PG truncates toward zero via (int)), computed WITHOUT libm. var > 0.
  estimateLnDweight(m?: Meter): number {
    if (this.isZero() || this.neg) return 0;
    const nineTenths = Decimal.fromDigitsScale(false, "9", 1);
    const elevenTenths = Decimal.fromDigitsScale(false, "11", 1);
    if (this.cmpValue(nineTenths) >= 0 && this.cmpValue(elevenTenths) <= 0) {
      const x = this.subUncapped(Decimal.fromBigInt(1n));
      if (x.isZero()) return 0;
      return x.precision() - 1 - x.scale; // floor(log10(|var−1|))
    }
    const t = this.lnVar(20, m);
    if (t.isZero()) return 0;
    const dw = t.precision() - 1 - t.scale; // floor(log10(|ln(var)|))
    return dw < 0 ? dw + 1 : dw;
  }

  // decLn is ln(numeric) (PG numeric_ln).
  decLn(m?: Meter): Decimal {
    decimalMathStep(m, 0, false, this);
    if (this.isZero()) throw logZero();
    if (this.neg) throw logNegative();
    const lnDweight = this.estimateLnDweight(m);
    let rscale = MIN_SIG_DIGITS - lnDweight;
    rscale = Math.min(Math.max(Math.max(rscale, this.scale), 0), MAX_DISPLAY_SCALE);
    return this.lnVar(rscale, m).checkCap();
  }

  // decLog is log(base, num) (PG numeric_log / log_var): ln(num)/ln(base). Both > 0 (else 2201E).
  static decLog(base: Decimal, num: Decimal, m?: Meter): Decimal {
    decimalMathStep(m, 0, false, base, num);
    for (const v of [base, num]) {
      if (v.isZero()) throw logZero();
      if (v.neg) throw logNegative();
    }
    const lnBaseDweight = base.estimateLnDweight(m);
    const lnNumDweight = num.estimateLnDweight(m);
    const resultDweight = lnNumDweight - lnBaseDweight;
    let rscale = MIN_SIG_DIGITS - resultDweight;
    rscale = Math.min(
      Math.max(Math.max(Math.max(rscale, base.scale), num.scale), 0),
      MAX_DISPLAY_SCALE,
    );
    const lnBaseRscale = Math.max(rscale + resultDweight - lnBaseDweight + 8, 0);
    const lnNumRscale = Math.max(rscale + resultDweight - lnNumDweight + 8, 0);
    const lnBase = base.lnVar(lnBaseRscale, m);
    const lnNum = num.lnVar(lnNumRscale, m);
    return lnNum.divVar(lnBase, rscale).checkCap();
  }

  // decLog10 is log(numeric)/log10(numeric) — base-10 logarithm (PG one-arg log = log(10, x)).
  decLog10(m?: Meter): Decimal {
    decimalMathStep(m, 0, false, this);
    return Decimal.decLog(Decimal.fromBigInt(10n), this, m);
  }

  // log10Estimate is log10(self) = ln(self)/ln(10) to a ~30-digit guard — the deterministic
  // libm-free replacement for power_var_int's log10(double) weight estimate. self > 0.
  log10Estimate(m?: Meter): Decimal {
    const guard = 30;
    return this.lnVar(guard, m).divVar(Decimal.fromBigInt(10n).lnVar(guard, m), guard);
  }

  // powerVarInt is PG power_var_int(base, exp, exp_dscale): base^exp for an integer exp.
  static powerVarInt(base: Decimal, exp: number, expDscale: number, m?: Meter): Decimal {
    let f = 0;
    if (!base.isZero()) {
      f = base
        .abs()
        .log10Estimate(m)
        .mulExact(Decimal.fromBigInt(BigInt(exp)))
        .toF64Estimate();
    }
    if (f > (NUMERIC_WEIGHT_MAX + 1) * DEC_DIGITS) throw overflow();
    if (f + 1 < -MAX_DISPLAY_SCALE) return Decimal.zero(MAX_DISPLAY_SCALE);
    const fi = Math.trunc(f);
    let rscale = MIN_SIG_DIGITS - fi;
    rscale = Math.min(
      Math.max(Math.max(Math.max(rscale, base.scale), expDscale), 0),
      MAX_DISPLAY_SCALE,
    );
    switch (exp) {
      case 0:
        return Decimal.fromBigInt(1n).roundVar(rscale);
      case 1:
        return base.roundVar(rscale);
      case -1:
        return Decimal.fromBigInt(1n).divVar(base, rscale).checkCap();
      case 2:
        return base.mulVar(base, rscale).checkCap();
    }
    if (base.isZero()) {
      if (exp < 0) throw divByZero();
      return Decimal.zero(rscale);
    }
    let sigDigits = 1 + rscale + fi;
    let mask = exp < 0 ? -exp : exp; // |exp|, ≤ 2^31 (fits uint32 for >>> )
    sigDigits += intLnFloor(mask, m) + 8;
    const neg = exp < 0;
    let baseProd = base;
    let result = mask & 1 ? base : Decimal.fromBigInt(1n);
    let overflowed = false;
    for (;;) {
      mask = mask >>> 1;
      if (mask === 0) break;
      decimalMathStep(m, rscale, false, baseProd, result);
      const lr = Math.max(
        Math.min(sigDigits - 2 * baseProd.nbaseWeight() * DEC_DIGITS, 2 * baseProd.scale),
        0,
      );
      baseProd = baseProd.mulVar(baseProd, lr);
      if (mask & 1) {
        const lr2 = Math.max(
          Math.min(
            sigDigits - (baseProd.nbaseWeight() + result.nbaseWeight()) * DEC_DIGITS,
            baseProd.scale + result.scale,
          ),
          0,
        );
        result = baseProd.mulVar(result, lr2);
      }
      if (
        baseProd.nbaseWeight() > NUMERIC_WEIGHT_MAX ||
        result.nbaseWeight() > NUMERIC_WEIGHT_MAX
      ) {
        if (!neg) throw overflow();
        result = Decimal.zero(0);
        overflowed = true;
        break;
      }
    }
    if (neg && !overflowed) {
      return Decimal.fromBigInt(1n).divVar(result, rscale).checkCap();
    }
    return result.roundVar(rscale).checkCap();
  }

  // powerVar is PG power_var(base, exp): base^exp for a general exponent.
  static powerVar(base: Decimal, exp: Decimal, m?: Meter): Decimal {
    const iexp = exp.toI32IfInteger();
    if (iexp !== null) return Decimal.powerVarInt(base, iexp, exp.scale, m);
    if (base.isZero()) return Decimal.zero(MIN_SIG_DIGITS);
    // A negative base insists on an integer exponent (PG power_var): an integer exponent outside
    // power_var_int's int32 gate still arrives here, so integrality is tested by value, not by the
    // gate. The result's sign is the exponent's parity (odd → negative) and its magnitude is
    // computed over |base| (decimal.md §8).
    let resNeg = false;
    if (base.neg) {
      const intExp = exp.truncToScale(0);
      if (intExp.cmpValue(exp) !== 0)
        throw engineError(
          "invalid_argument_for_power_function",
          "a negative number raised to a non-integer power yields a complex result",
        );
      // Limbs are little-endian base 10^4 (even), so the units digit's parity is limb 0's.
      resNeg = intExp.limbs.length > 0 && intExp.limbs[0]! % 2 === 1;
      base = base.abs();
    }
    const lnDweight = base.estimateLnDweight(m);
    let localRscale = Math.max(8 - lnDweight, 0);
    let lnBase = base.lnVar(localRscale, m);
    let lnNum = lnBase.mulVar(exp, localRscale);
    let val = lnNum.toF64Estimate();
    if (Math.abs(val) > MAX_RESULT_SCALE * 3.01) {
      if (val > 0) throw overflow();
      return Decimal.zero(MAX_DISPLAY_SCALE);
    }
    // biome-ignore lint/suspicious/noApproximativeNumericConstant: log10(e) truncated to match the Rust+Go cores' literal (decimal.rs/decimal.go) so the ln/log/exp result-scale pick is byte-identical cross-core; Math.LOG10E is a different f64.
    val *= 0.434294481903252;
    const vi = Math.trunc(val);
    let rscale = MIN_SIG_DIGITS - vi;
    rscale = Math.min(
      Math.max(Math.max(Math.max(rscale, base.scale), exp.scale), 0),
      MAX_DISPLAY_SCALE,
    );
    const sigDigits = Math.max(rscale + vi, 0);
    localRscale = Math.max(sigDigits - lnDweight + 8, 0);
    lnBase = base.lnVar(localRscale, m);
    lnNum = lnBase.mulVar(exp, localRscale);
    let r = lnNum.expVar(rscale, m);
    if (resNeg && !r.isZero()) r = r.negate(); // a zero result stays positive (no negative zero)
    return r.checkCap();
  }

  // decPower is power(base, exp) over numeric (PG numeric_power, finite path). 0 ^ negative → 2201F.
  static decPower(base: Decimal, exp: Decimal, m?: Meter): Decimal {
    decimalMathStep(m, 0, false, base, exp);
    const sign1 = base.isZero() ? 0 : base.neg ? -1 : 1;
    const sign2 = exp.isZero() ? 0 : exp.neg ? -1 : 1;
    if (sign1 === 0 && sign2 < 0)
      throw engineError(
        "invalid_argument_for_power_function",
        "zero raised to a negative power is undefined",
      );
    return Decimal.powerVar(base, exp, m);
  }

  // fromUnscaledNumber is the value whose unscaled integer at display scale `scale` is `m` — a safe
  // integer (|m| < 2^53). The load path for a fixed-width numeric(p,s) slot (format.md "Fixed-width
  // column slot"), which builds the limbs with number arithmetic alone.
  static fromUnscaledNumber(m: number, scale: number): Decimal {
    const neg = m < 0;
    if (neg) m = -m;
    if (scale < 0) return Decimal.fromParts(neg, 0, magMulPow10(safeLimbs(m), -scale));
    return new Decimal(m === 0 ? false : neg, scale, safeLimbs(m));
  }

  // unscaledNumber is the signed unscaled integer of this value at its own display scale when that
  // is a safe integer (|·| < 2^53), else NaN — the entry to a running sum kept as a JS number (the
  // columnar SUM/AVG fold, executor.ts foldSmallDecimal).
  unscaledNumber(): number {
    const l = this.limbs;
    if (l.length > 4) return Number.NaN;
    const m = magToNumber(l);
    if (!Number.isSafeInteger(m)) return Number.NaN;
    return this.neg ? -m : m;
  }

  // fromUnscaledWords is fromUnscaledNumber for a magnitude hi·2^32 + lo given as two unsigned
  // 32-bit words below 2^64 — an 8-byte slot whose value is outside the safe integers. One long
  // division by the limb base takes the low limb (the partial dividend r·2^32 + lo stays below
  // 10^4·2^32 < 2^53); the quotient is below 2^64 / 10^4 < 2^53, a safe integer.
  static fromUnscaledWords(neg: boolean, hi: number, lo: number, scale: number): Decimal {
    const qh = Math.floor(hi / BASE);
    const t = (hi - qh * BASE) * 4294967296 + lo;
    const ql = Math.floor(t / BASE);
    const limbs = safeLimbs(qh * 4294967296 + ql);
    limbs.unshift(t - ql * BASE);
    if (scale < 0) return Decimal.fromParts(neg, 0, magMulPow10(limbs, -scale));
    return Decimal.fromParts(neg, scale, limbs);
  }

  // fromUnscaledWords4 is the value of a 16-byte slot (format v61): magnitude given as four
  // unsigned 32-bit words, least significant first, read at column scale `scale` (display scale
  // max(scale, 0); a negative scale appends |scale| zeros). Repeated short division by the limb base
  // takes the limbs: each partial dividend r·2^32 + word stays below 10^4·2^32 < 2^53.
  static fromUnscaledWords4(neg: boolean, words: number[], scale: number): Decimal {
    const w = words.slice();
    const limbs: number[] = [];
    while (w[0] !== 0 || w[1] !== 0 || w[2] !== 0 || w[3] !== 0) {
      let r = 0;
      for (let i = 3; i >= 0; i--) {
        const t = r * 4294967296 + w[i]!;
        const q = Math.floor(t / BASE);
        r = t - q * BASE;
        w[i] = q;
      }
      limbs.push(r);
    }
    if (scale < 0) return Decimal.fromParts(neg, 0, magMulPow10(limbs, -scale));
    return Decimal.fromParts(neg, scale, limbs);
  }

  // unscaledLimbs is the magnitude of this value's unscaled integer at column scale `scale` —
  // |this| × 10^scale — as base-10^4 limbs, or null when the value is not already at that scale's
  // rounding: more than max(scale, 0) fractional digits, or (a negative scale) an integer that is
  // not a multiple of 10^|scale|.
  private unscaledLimbs(scale: number): number[] | null {
    if (scale >= 0) {
      if (this.scale === scale) return this.limbs;
      if (this.scale > scale) return null;
      return this.roundToScale(scale).limbs; // raising the scale only appends zeros (exact)
    }
    if (this.scale !== 0) return null;
    const [q, r] = magDivMod(this.limbs, magPow10(-scale));
    return r.length === 0 ? q : null;
  }

  // unscaledWords4 writes the magnitude of the unscaled integer at column scale `scale` into out as
  // four unsigned 32-bit words, least significant first, for a 16-byte slot (format v61). False
  // when unscaledLimbs refuses the value or the magnitude is 2^128 or more.
  unscaledWords4(scale: number, out: number[]): boolean {
    const limbs = this.unscaledLimbs(scale);
    if (limbs === null || limbs.length > 10) return false; // 10^40 > 2^128
    out[0] = out[1] = out[2] = out[3] = 0;
    for (let i = limbs.length - 1; i >= 0; i--) {
      // out = out · 10^4 + limb, word by word: each t < 2^32·10^4 + 10^4, exact.
      let carry = limbs[i]!;
      for (let k = 0; k < 4; k++) {
        const t = out[k]! * BASE + carry;
        carry = Math.floor(t / 4294967296);
        out[k] = t - carry * 4294967296;
      }
      if (carry !== 0) return false;
    }
    return true;
  }

  // unscaledWords writes the value's unscaled integer magnitude at display scale `scale` — |this| ×
  // 10^scale — into out as two unsigned 32-bit words (magnitude = hi·2^32 + lo), for a fixed-width
  // numeric(p,s) slot. False when the value has more than `scale` fractional digits or the magnitude
  // is 2^64 or more: a value store-coercion has not brought to the column's typmod.
  unscaledWords(scale: number, out: { hi: number; lo: number }): boolean {
    const limbs = this.unscaledLimbs(scale);
    if (limbs === null || limbs.length > 5) return false; // 10^20 > 2^64
    let hi = 0;
    let lo = 0;
    for (let i = limbs.length - 1; i >= 0; i--) {
      const t = lo * BASE + limbs[i]!; // < 2^32·10^4 + 10^4, exact
      const carry = Math.floor(t / 4294967296);
      lo = t - carry * 4294967296;
      hi = hi * BASE + carry;
      if (hi >= 4294967296) return false;
    }
    out.hi = hi;
    out.lo = lo;
    return true;
  }

  // toCodec returns [neg, scale, base-10^4 coefficient groups MS-first] for the value codec.
  // Zero → no groups (spec/fileformat/format.md). The limbs ARE base-10^4, so the groups are
  // the limbs reversed (MS-first).
  toCodec(): [boolean, number, number[]] {
    return [this.neg, this.scale, this.limbs.slice().reverse()];
  }

  // fromLimbs is fromParts for limbs the caller built and will not touch again (LSB-first; high
  // zero limbs are trimmed here) — the value codec's load path, which reads the stored groups
  // straight into limb order.
  static fromLimbs(neg: boolean, scale: number, limbs: number[]): Decimal {
    return Decimal.fromParts(neg, scale, limbs);
  }

  // fromCodec is the inverse of toCodec (used on load).
  static fromCodec(neg: boolean, scale: number, groups: number[]): Decimal {
    return Decimal.fromParts(neg, scale, magTrim(groups.slice().reverse()));
  }

  // encodeKey returns the order-preserving KEY body for a decimal (method
  // decimal-order-preserving, spec/design/encoding.md §2.5). Self-delimiting; sorts byte-for-byte
  // identically to numeric value, INDEPENDENT of display scale — 1.5 and 1.50 produce identical
  // bytes (they are equal, so a UNIQUE decimal index treats them as one). A PK is NOT NULL, so the
  // stored key is this bare body; the §2.2 nullable slot prepends the presence tag and §2.3
  // descending inverts the whole component (both at the caller).
  //
  // Normalize the value to (sign, base-100 mantissa pairs, E) with value = 0.<pairs> × 100^E, then
  // emit: a sign/class byte (0x03 neg < 0x04 zero < 0x05 pos); the exponent E as a 4-byte
  // order-preserving int-be-signflip i32 (§2.1 — larger E sorts later for positives); the mantissa
  // pairs most-significant first, each as pair+1 ∈ [0x01, 0x64] (0x00 reserved for the terminator);
  // and a 0x00 terminator (a shorter mantissa sorts before one that extends it). For NEGATIVE values
  // the exponent, mantissa, and terminator are bitwise-complemented so "more negative" sorts first.
  encodeKey(): Uint8Array {
    // Zero is the single class byte 0x04 (neg 0x03 < zero 0x04 < pos 0x05).
    if (this.isZero()) return new Uint8Array([0x04]);
    // Significant digits (no leading zeros) and the base-10 decimal-point exponent:
    // value = 0.<digits> × 10^decpt, with decpt = precision − scale.
    let digits = magToDecimalStr(this.limbs);
    const decpt = this.precision() - this.scale;
    // Drop trailing zero digits (the least-significant ones): the mantissa keeps only its
    // significant part and decpt is unchanged, so 1.50 ("150") collapses onto 1.5 ("15").
    let end = digits.length;
    while (end > 0 && digits.charCodeAt(end - 1) === 0x30) end--;
    digits = digits.slice(0, end);
    // Base-100 exponent E (value = 0.<pairs> × 100^E) and pair alignment: prepend a '0' when decpt
    // is odd so the leading base-100 pair is "0 d1", then pad right to an even length.
    const e = Math.floor((decpt + 1) / 2);
    let grouped = ((decpt % 2) + 2) % 2 === 1 ? "0" + digits : digits;
    if (grouped.length % 2 === 1) grouped += "0";
    // Body: 4-byte order-preserving exponent ‖ mantissa pairs (pair+1) ‖ 0x00 terminator.
    const expBytes = encodeInt("i32", BigInt(e));
    const body: number[] = [];
    for (let i = 0; i < expBytes.length; i++) body.push(expBytes[i]!);
    for (let i = 0; i < grouped.length; i += 2) {
      const v = (grouped.charCodeAt(i) - 0x30) * 10 + (grouped.charCodeAt(i + 1) - 0x30);
      body.push(v + 1);
    }
    body.push(0x00);
    // Assemble with the sign/class byte; negatives complement the body (E+mantissa+terminator).
    if (this.neg) return Uint8Array.from([0x03, ...body.map((b) => b ^ 0xff)]);
    return Uint8Array.from([0x05, ...body]);
  }
}

// selectDivScale is PG's select_div_scale (spec/design/decimal.md §4): >=16 significant
// quotient digits, no fewer fractional digits than either input, in PG's base-10^4 units.
function selectDivScale(a: Decimal, b: Decimal): number {
  const [w1, f1] = nbase4WeightLead(a);
  const [w2, f2] = nbase4WeightLead(b);
  let qweight = w1 - w2;
  if (f1 <= f2) qweight--;
  let rscale = 16 - 4 * qweight;
  rscale = Math.max(rscale, a.scale, b.scale, 0);
  // PG's display-scale clamp: NUMERIC_MAX_DISPLAY_SCALE = NUMERIC_MAX_PRECISION (1000),
  // deliberately NOT the MAX_SCALE value cap (spec/design/decimal.md §4).
  rscale = Math.min(rscale, MAX_PRECISION);
  return rscale;
}

// nbase4WeightLead returns a decimal value's PG base-10^4 weight (the power of 10^4 of the
// most-significant digit group) and the leading group f (0..9999). Zero → [0, 0].
function nbase4WeightLead(d: Decimal): [number, number] {
  if (d.isZero()) return [0, 0];
  const i = d.limbs.length - 1;
  const top = d.limbs[i]!;
  const w = i - Math.floor(d.scale / BASE_DIGITS);
  const shift = d.scale % BASE_DIGITS;
  if (!shift) return [w, top];
  const divisor = 10 ** shift;
  // A partial scale shift can move the entire top limb into the
  // next group. Supply trailing zeros if there is no second limb.
  if (top >= divisor) return [w, Math.floor(top / divisor)];
  return [w - 1, Math.floor((top * BASE + (d.limbs[i - 1] ?? 0)) / divisor)];
}

// ============================================================================
// decimal_work group counts (spec/design/cost.md §3 "decimal_work") — an operation's work W
// in base-10⁴ digit groups, computed from LOGICAL significant-digit counts, never from this
// core's internal limb count (the cross-core contract, decimal.md §7 #11; this core's limbs
// happen to be base-10⁴ too, but the contract is the logical digit count). All return
// W >= 1; the evaluator charges decimal_work × (W − 1) as a bigint.
// ============================================================================

// max(1, ceil(n/4)) — the base-10⁴ group count of an n-digit coefficient.
export function decGroups(n: number): number {
  return Math.max(1, Math.ceil(n / 4));
}

// A safe integer has at most four groups of four digits. A zero
// coefficient needs no resident groups, even though work starts at one.
export function safeIntegerGroups(x: number): number {
  const v = Math.abs(x);
  return v === 0 ? 0 : v < 10000 ? 1 : v < 100000000 ? 2 : v < 1000000000000 ? 3 : 4;
}

// Both operands' digit counts after aligning to the common scale max(s1, s2) (the digit count
// once the lower-scale coefficient is multiplied up — exactly the add/sub/cmp work).
function alignedDigits(a: Decimal, b: Decimal): [number, number] {
  const s = Math.max(a.scale, b.scale);
  return [a.precision() + (s - a.scale), b.precision() + (s - b.scale)];
}

// safeDigitCount is the digit count of a non-negative safe integer (0 for zero) — precision() of
// the decimal whose unscaled integer it is.
export function safeDigitCount(m: number): number {
  if (m < 1e8) {
    if (m < 1e4) return m < 10 ? (m === 0 ? 0 : 1) : m < 100 ? 2 : m < 1000 ? 3 : 4;
    return m < 1e5 ? 5 : m < 1e6 ? 6 : m < 1e7 ? 7 : 8;
  }
  if (m < 1e12) return m < 1e9 ? 9 : m < 1e10 ? 10 : m < 1e11 ? 11 : 12;
  return m < 1e13 ? 13 : m < 1e14 ? 14 : m < 1e15 ? 15 : 16;
}

// W for add/sub/compare: the larger aligned operand.
export function workLinear(a: Decimal, b: Decimal): number {
  const s = a.scale > b.scale ? a.scale : b.scale;
  const a1 = a.precision() + (s - a.scale);
  const a2 = b.precision() + (s - b.scale);
  return decGroups(a1 > a2 ? a1 : a2);
}

// workLinearInt is workLinear(a, the scale-0 decimal of the integer b), without building it.
export function workLinearInt(a: Decimal, b: bigint): number {
  const mag = b < 0n ? -b : b;
  const db = mag <= MAX_SAFE_BIG ? safeDigitCount(Number(mag)) : magDigitCount(magFromBigUint(mag));
  const a1 = a.precision();
  const a2 = db + a.scale;
  return decGroups(a1 > a2 ? a1 : a2);
}

// safeLimbs is the base-10^4 limbs (least-significant first, no high zero limb) of a non-negative
// safe integer — at most four, since 2^53 < 10^16. Each array is built at its exact length.
function safeLimbs(m: number): number[] {
  if (m < BASE) return m === 0 ? [] : [m];
  const q1 = Math.floor(m / BASE);
  const l0 = m - q1 * BASE;
  if (q1 < BASE) return [l0, q1];
  const q2 = Math.floor(q1 / BASE);
  const l1 = q1 - q2 * BASE;
  if (q2 < BASE) return [l0, l1, q2];
  const q3 = Math.floor(q2 / BASE);
  return [l0, l1, q2 - q3 * BASE, q3];
}

// W for mul: the product of the (unaligned) operand group counts — schoolbook-quadratic.
export function workMul(a: Decimal, b: Decimal): number {
  return decGroups(a.precision()) * decGroups(b.precision());
}

// W for div: numerator groups × divisor groups, where the rescale shift E = rscale + s2 − s1 (the
// same selectDivScale as the result) widens the dividend when E ≥ 0 and the divisor when E < 0
// (s1 > 1000, past the display clamp) — the operands div actually divides (cost.md §3). A zero
// divisor returns 1 — the operation traps 22012 before any work.
export function workDiv(a: Decimal, b: Decimal): number {
  if (b.isZero()) return 1;
  const rscale = selectDivScale(a, b);
  const e = rscale + b.scale - a.scale;
  if (e >= 0) return decGroups(a.precision() + e) * decGroups(b.precision());
  return decGroups(a.precision()) * decGroups(b.precision() - e);
}

// W for mod: the aligned divmod — the product of the aligned group counts. A zero divisor
// returns 1.
export function workMod(a: Decimal, b: Decimal): number {
  if (b.isZero()) return 1;
  const [a1, a2] = alignedDigits(a, b);
  return decGroups(a1) * decGroups(a2);
}

// ============================================================================
// Magnitude helpers — base 10^4, LSB-first, normalized (no high zero limbs).
// ============================================================================

// exactFromBits builds the exact decimal of a finite IEEE float from its raw bit pattern, shared
// by exactFromFloat64/32. `expBits`/`mantBits` are the field widths; `normBias` is the exponent
// adjustment for a normal value (bias + mantBits) and `subExp` the true exponent of a subnormal
// (1 − bias − mantBits). The implicit leading 1 is added for normals only (subnormals omit it).
// value = mant·2^exp: for exp ≥ 0 it is the integer mant·2^exp (scale 0); for exp < 0 it is
// mant·5^|exp| at scale |exp| (since 2^exp = 5^|exp|/10^|exp|), then trailing-zero-trimmed to the
// minimal display scale so the form matches PG's float→numeric (0.5, not 0.500…0). Mirrors Go
// `exactDecimalFromFloat64`.
function exactFromBits(
  bits: bigint,
  expBits: number,
  mantBits: number,
  normBias: number,
  subExp: number,
): Decimal {
  const neg = bits >> BigInt(expBits + mantBits) !== 0n;
  const expMask = (1n << BigInt(expBits)) - 1n;
  const mantMask = (1n << BigInt(mantBits)) - 1n;
  const biasedExp = Number((bits >> BigInt(mantBits)) & expMask);
  let mant = bits & mantMask;
  let exp: number;
  if (biasedExp === 0) {
    exp = subExp; // subnormal: no implicit leading 1
  } else {
    mant |= 1n << BigInt(mantBits); // implicit leading 1
    exp = biasedExp - normBias;
  }
  let mag = magFromBigUint(mant);
  if (exp >= 0) {
    for (let i = 0; i < exp; i++) mag = magMulSmall(mag, 2); // value = mant·2^exp, integer
    return Decimal.fromParts(neg, 0, mag);
  }
  const k = -exp;
  for (let i = 0; i < k; i++) mag = magMulSmall(mag, 5); // value = mant·5^k at scale k
  const d = Decimal.fromParts(neg, k, mag);
  // Trim trailing fractional zeros to the minimal display scale (value unchanged — only zero
  // digits removed), matching PG's float→numeric canonical form.
  const cs = d.canonicalString(); // "+digits e scale" (trailing fractional zeros stripped)
  const ePos = cs.indexOf("e");
  const csNeg = cs[0] === "-";
  const digits = cs.slice(1, ePos);
  const scale = Number(cs.slice(ePos + 1));
  return Decimal.fromDigitsScale(csNeg, digits, scale);
}

// magFromBigUint converts a non-negative bigint into LSB-first base-10^4 limbs (the IEEE
// significand → magnitude step). bigint is permitted here only for the bit extraction; the value
// math below stays on the limb path.
function magFromBigUint(v: bigint): number[] {
  const out: number[] = [];
  const base = BigInt(BASE);
  while (v !== 0n) {
    out.push(Number(v % base));
    v /= base;
  }
  return out;
}

function magTrim(limbs: number[]): number[] {
  let n = limbs.length;
  while (n > 0 && limbs[n - 1] === 0) n--;
  return n === limbs.length ? limbs : limbs.slice(0, n);
}

// magFromDecimalStr parses a decimal-digit string (leading zeros allowed) into LSB-first
// base-10^4 limbs.
function magFromDecimalStr(s: string): number[] {
  let digits = "";
  for (const ch of s) if (ch >= "0" && ch <= "9") digits += ch;
  const out: number[] = [];
  let end = digits.length;
  while (end > 0) {
    const start = Math.max(0, end - BASE_DIGITS);
    out.push(Number(digits.slice(start, end)));
    end = start;
  }
  return magTrim(out);
}

// magToDecimalStr renders LSB-first limbs to a decimal-digit string with no leading zeros
// ("0" for zero).
function magToDecimalStr(limbs: number[]): string {
  if (limbs.length === 0) return "0";
  let out = String(limbs[limbs.length - 1]);
  for (let i = limbs.length - 2; i >= 0; i--) {
    out += String(limbs[i]).padStart(BASE_DIGITS, "0");
  }
  return out;
}

// magToNumber is the magnitude as a JS number — exact only for a magnitude below 2^53 (the caller
// bounds the digit count).
function magToNumber(limbs: number[]): number {
  let n = 0;
  for (let i = limbs.length - 1; i >= 0; i--) n = n * BASE + limbs[i]!;
  return n;
}

function magDigitCount(limbs: number[]): number {
  if (limbs.length === 0) return 0;
  const top = limbs[limbs.length - 1]!;
  const digits = top < 10 ? 1 : top < 100 ? 2 : top < 1000 ? 3 : 4;
  return digits + (limbs.length - 1) * BASE_DIGITS;
}

function magCmp(a: number[], b: number[]): number {
  if (a.length !== b.length) return a.length < b.length ? -1 : 1;
  for (let i = a.length - 1; i >= 0; i--) {
    if (a[i] !== b[i]) return a[i]! < b[i]! ? -1 : 1;
  }
  return 0;
}

function magAdd(a: number[], b: number[]): number[] {
  const long = a.length >= b.length ? a : b;
  const short = long === a ? b : a;
  const out: number[] = new Array(long.length);
  let carry = 0;
  let i = 0;
  // Two limbs and a carry sum below 2 × BASE, so the carry is 0 or 1.
  for (; i < short.length; i++) {
    const sum = long[i]! + short[i]! + carry;
    if (sum >= BASE) {
      out[i] = sum - BASE;
      carry = 1;
    } else {
      out[i] = sum;
      carry = 0;
    }
  }
  for (; i < long.length; i++) {
    const sum = long[i]! + carry;
    if (sum >= BASE) {
      out[i] = sum - BASE;
      carry = 1;
    } else {
      out[i] = sum;
      carry = 0;
    }
  }
  if (carry !== 0) out.push(carry);
  return magTrim(out);
}

// magSub is a - b assuming a >= b.
function magSub(a: number[], b: number[]): number[] {
  const out: number[] = [];
  let borrow = 0;
  for (let i = 0; i < a.length; i++) {
    let diff = a[i]! - (b[i] ?? 0) - borrow;
    if (diff < 0) {
      diff += BASE;
      borrow = 1;
    } else {
      borrow = 0;
    }
    out.push(diff);
  }
  return magTrim(out);
}

function magMul(a: number[], b: number[]): number[] {
  if (a.length === 0 || b.length === 0) return [];
  const out = new Array<number>(a.length + b.length).fill(0);
  for (let i = 0; i < a.length; i++) {
    let carry = 0;
    for (let j = 0; j < b.length; j++) {
      const cur = out[i + j]! + a[i]! * b[j]! + carry;
      out[i + j] = cur % BASE;
      carry = Math.floor(cur / BASE);
    }
    out[i + b.length] += carry;
  }
  return magTrim(out);
}

// magMulSmall multiplies a magnitude by a single small factor s (0 <= s < BASE).
function magMulSmall(a: number[], s: number): number[] {
  if (s === 0 || a.length === 0) return [];
  const out: number[] = [];
  let carry = 0;
  for (let i = 0; i < a.length; i++) {
    const cur = a[i]! * s + carry;
    out.push(cur % BASE);
    carry = Math.floor(cur / BASE);
  }
  while (carry !== 0) {
    out.push(carry % BASE);
    carry = Math.floor(carry / BASE);
  }
  return magTrim(out);
}

// magMulPow10 multiplies by 10^e.
function magMulPow10(a: number[], e: number): number[] {
  if (a.length === 0 || e === 0) return a.slice();
  const full = Math.floor(e / BASE_DIGITS);
  const rem = e % BASE_DIGITS;
  let shifted = new Array<number>(full).fill(0).concat(a); // prepend `full` zero limbs
  if (rem > 0) shifted = magMulSmall(shifted, 10 ** rem);
  return magTrim(shifted);
}

function magPow10(e: number): number[] {
  return magMulPow10([1], e);
}

// magDivMod returns [quotient, remainder] of num / den (den != 0).
function magDivMod(num: number[], den: number[]): [number[], number[]] {
  if (magCmp(num, den) < 0) return [[], num.slice()];
  const quo = new Array<number>(num.length);
  if (den.length <= 2) {
    // Common for AVG. Each partial dividend is below 10^12 and a
    // nonintegral quotient digit is at least 10^-8 from an integer.
    const divisor = magToNumber(den);
    let carry = 0;
    for (let i = num.length - 1; i >= 0; i--) {
      const n = carry * BASE + num[i]!;
      const digit = Math.floor(n / divisor);
      quo[i] = digit;
      carry = n - digit * divisor;
    }
    return [magTrim(quo), safeLimbs(carry)];
  }
  let rem: number[] = [];
  for (let i = num.length - 1; i >= 0; i--) {
    rem = magTrim([num[i]!, ...rem]); // rem = rem*BASE + num[i]
    let lo = 0;
    let hi = BASE - 1;
    while (lo < hi) {
      const mid = (lo + hi + 1) >> 1;
      if (magCmp(magMulSmall(den, mid), rem) <= 0) lo = mid;
      else hi = mid - 1;
    }
    quo[i] = lo;
    rem = magSub(rem, magMulSmall(den, lo));
  }
  return [magTrim(quo), rem];
}

// magIsqrt is floor(√n) for a magnitude n (LSB-first), via Newton's method on big integers
// (x ← (x + n/x)/2 from x₀ = 10^⌈digits/2⌉ ≥ √n). The exact integer square root underlying
// sqrtVar — deterministic, no float seed (spec/design/decimal.md §8).
function magIsqrt(n: number[]): number[] {
  if (n.length === 0) return [];
  const half = Math.floor((magDigitCount(n) + 1) / 2); // ⌈digits/2⌉
  let x = magPow10(half); // ≥ √n
  for (;;) {
    const [nDivX] = magDivMod(n, x);
    const [y] = magDivMod(magAdd(x, nDivX), [2]); // (x + n/x) / 2
    if (magCmp(y, x) >= 0) return x;
    x = y;
  }
}

// intLnFloor is floor(ln(n)) for n ≥ 1, computed deterministically via the exact ln (no libm) —
// PG's (int)log(fabs(exp)) guard term in power_var_int.
function intLnFloor(n: number, m?: Meter): number {
  if (n <= 1) return 0;
  const v = Decimal.fromBigInt(BigInt(n)).lnVar(12, m).truncToScale(0).toBigIntRound();
  return v === null ? 0 : Number(v);
}

function decimalMathStep(
  m: Meter | undefined,
  scale: number,
  sqrt: boolean,
  ...args: Decimal[]
): void {
  if (m === undefined) return;
  let digits = 32 + Math.abs(scale);
  for (const a of args) digits += a.precision() + a.scale;
  const groups = BigInt(Math.ceil(digits / 4));
  let work = groups * groups;
  if (sqrt) {
    let bits = 0n;
    for (let n = digits; n > 0; n = Math.floor(n / 2)) bits++;
    work *= bits;
  }
  m.charge(COSTS.decimalTranscend * work);
  m.guard();
  m.reserveScalar(8n * BigInt(digits));
}

// floatShortestExact is PostgreSQL's shortest decimal of the finite, nonzero float m·2^e
// (spec/design/float.md §9) by exact decimal arithmetic over its rounding interval: for each
// length n from minLen, the n-digit decimals just below and just above the value, kept if strictly
// inside the interval; the first length with one wins, the nearer of two, a tie to the even last
// digit. lowerTight says the interval's lower half is a quarter ulp (m is a power of two above the
// lowest binade). minLen is at most the answer's length. Returns the significant digits (no
// trailing zeros) and the decimal exponent of the first digit. Mirrors Go `floatShortestExact`.
export function floatShortestExact(
  m: bigint,
  e: number,
  lowerTight: boolean,
  minLen: number,
): { digits: string; exp: number } {
  const lower = lowerTight ? exactDyadic(4n * m - 1n, e - 2) : exactDyadic(2n * m - 1n, e - 1);
  const upper = exactDyadic(2n * m + 1n, e - 1);
  let o = m;
  let k = e;
  while ((o & 1n) === 0n) {
    o >>= 1n;
    k++;
  }
  const x = exactDyadic(o, k);
  let xd = magToDecimalStr(x.limbs);
  let xs = x.scale;
  while (xs > 0 && xd.endsWith("0")) {
    xd = xd.slice(0, -1);
    xs--;
  }
  const top = xd.length - 1 - xs; // the decimal exponent of the value's first digit
  for (let n = minLen; ; n++) {
    const q = top - n + 1; // the decimal exponent of an n-digit candidate's last digit
    const lo = xd.length > n ? xd.slice(0, n) : xd + "0".repeat(n - xd.length);
    const rest = xd.length > n ? xd.slice(n) : "";
    const hi = incrementDigits(lo);
    const loIn = decimalTimesPow10(lo, q).cmpValue(lower) > 0;
    const hiIn = decimalTimesPow10(hi, q).cmpValue(upper) < 0;
    let pick: string;
    if (loIn && hiIn) {
      // The digits after the n-th against one half of the n-th digit's unit.
      const r = rest.replace(/0+$/, "");
      const loEven = Number(lo[n - 1]) % 2 === 0;
      pick = r === "" || r[0]! < "5" || (r === "5" && loEven) ? lo : hi;
    } else if (loIn) {
      pick = lo;
    } else if (hiIn) {
      pick = hi;
    } else {
      continue;
    }
    return { digits: pick.replace(/0+$/, ""), exp: q + pick.length - 1 };
  }
}

// exactDyadic is the exact decimal of the nonnegative o·2^k, multiplying by 2^30 or 5^13 a step.
function exactDyadic(o: bigint, k: number): Decimal {
  let mag = magFromBigUint(o);
  let left = Math.abs(k);
  if (k >= 0) {
    for (; left >= 30; left -= 30) mag = magMulSmall(mag, 2 ** 30);
    return Decimal.fromParts(false, 0, magMulSmall(mag, 2 ** left));
  }
  for (; left >= 13; left -= 13) mag = magMulSmall(mag, 1220703125); // 5^13
  return Decimal.fromParts(false, -k, magMulSmall(mag, 5 ** left));
}

// decimalTimesPow10 is the nonnegative decimal digits·10^q.
function decimalTimesPow10(digits: string, q: number): Decimal {
  return q >= 0
    ? Decimal.fromDigitsScale(false, digits + "0".repeat(q), 0)
    : Decimal.fromDigitsScale(false, digits, -q);
}

// incrementDigits adds one to a decimal digit string, growing it by a digit on a carry out.
function incrementDigits(digits: string): string {
  const b = digits.split("");
  for (let i = b.length - 1; i >= 0; i--) {
    if (b[i]! < "9") {
      b[i] = String(Number(b[i]) + 1);
      return b.join("");
    }
    b[i] = "0";
  }
  return `1${b.join("")}`;
}

// momentVariance is PostgreSQL's numeric_stddev_internal (spec/design/aggregates.md §23) over the
// exact moments of `n` non-NULL inputs (sx = Σx, sxx = Σx²): null over no input (or one, for a
// sample); else (N·Σx² − (Σx)²) / (N·N) for the population or / (N·(N−1)) for a sample, divided at
// select_div_scale and rounded half away from zero, then (for a standard deviation) its square root
// at the same scale. A numerator that is not positive yields 0. Throws 22003 past the cap.
export function momentVariance(
  n: bigint,
  sx: Decimal,
  sxx: Decimal,
  sample: boolean,
  stddev: boolean,
): Decimal | null {
  if (n === 0n || (sample && n <= 1n)) return null;
  const count = Decimal.fromBigInt(n);
  const rscale = sx.scale * 2;
  const numerator = count.mulVar(sxx, rscale).subUncapped(sx.mulVar(sx, rscale));
  if (numerator.neg || numerator.isZero()) return Decimal.fromBigInt(0n);
  const denominator = count.mulExact(sample ? Decimal.fromBigInt(n - 1n) : count);
  const scale = selectDivScale(numerator, denominator);
  let result = numerator.divVar(denominator, scale);
  if (stddev) result = result.sqrtVar(scale);
  return result.checkCap();
}

// parseDecimalLiteral parses a string's content as a decimal — the text→decimal coercion for
// NUMERIC '1.5' / CAST('1.5' AS numeric) and every other decimal input (grammar.md §36).
// PostgreSQL's numeric_in: surrounding whitespace skipped, an optional sign, then either a
// 0x/0o/0b radix integer (numeric '0x10' is 16) or ASCII digits with at most one "." (a digit
// after a leading "."), optional scientific e-notation (numeric '1.5e3' → 1500), and single "_"
// separators between digits (1_000.000_1; not next to the ".", leading, trailing, or doubled). The
// decimal form builds the SAME (digits, scale) the lexer feeds Decimal.fromDigitsScale (via the
// shared decimalFromParts), so NUMERIC 'x' is byte-identical to writing x. NO NaN / Infinity
// (22P02 — jed's decimal is always finite, a documented PG divergence). Caller applies typmod /
// cap-check.
export function parseDecimalLiteral(s: string): Decimal {
  const invalid = (): Error =>
    engineError("invalid_text_representation", `invalid input syntax for type numeric: "${s}"`);
  const isDig = (c: string | undefined): boolean => c !== undefined && c >= "0" && c <= "9";
  let p = 0;
  while (p < s.length && isPgSpace(s[p])) p++;
  const neg = s[p] === "-";
  if (neg || s[p] === "+") p++;
  // Every finite numeric starts with a digit or a "." (anything else is PostgreSQL's NaN /
  // Infinity, which jed's decimal does not have).
  if (!isDig(s[p]) && s[p] !== ".") throw invalid();
  let value: Decimal;
  const base = radixPrefix(s, p);
  if (base !== 10) {
    p += 2;
    const first = p;
    let digits = "";
    for (;;) {
      if (radixDigitValue(s[p], base) >= 0) {
        digits += s[p];
        p++;
      } else if (s[p] === "_") {
        p++;
        if (radixDigitValue(s[p], base) < 0) throw invalid();
      } else {
        break;
      }
    }
    if (p === first) throw invalid();
    value = Decimal.fromRadixDigits(neg, digits, base);
  } else {
    let intPart = "";
    let frac = "";
    let haveDp = false;
    if (s[p] === ".") {
      haveDp = true;
      p++;
    }
    if (!isDig(s[p])) throw invalid();
    for (;;) {
      const c = s[p];
      if (isDig(c)) {
        if (haveDp) frac += c;
        else intPart += c;
        p++;
      } else if (c === ".") {
        // A second ".", or a "_" right after the ".", is malformed.
        if (haveDp || s[p + 1] === "_") throw invalid();
        haveDp = true;
        p++;
      } else if (c === "_") {
        p++;
        if (!isDig(s[p])) throw invalid();
      } else {
        break;
      }
    }
    let exp: number | null = null;
    if (s[p] === "e" || s[p] === "E") {
      p++;
      const eneg = s[p] === "-";
      if (eneg || s[p] === "+") p++;
      if (!isDig(s[p])) throw invalid();
      // Clamp the magnitude to EXP_LIMIT while accumulating (bounds the coefficient the shared
      // builder may materialize).
      let v = 0;
      for (;;) {
        const c = s[p];
        if (isDig(c)) {
          if (v < EXP_LIMIT) v = Math.min(v * 10 + (s.charCodeAt(p) - 48), EXP_LIMIT);
          p++;
        } else if (c === "_") {
          p++;
          if (!isDig(s[p])) throw invalid();
        } else {
          break;
        }
      }
      exp = eneg ? -v : v;
    }
    const [digits, scale] = decimalFromParts(intPart, frac, exp);
    value = Decimal.fromDigitsScale(neg, digits, scale);
  }
  while (p < s.length && isPgSpace(s[p])) p++;
  if (p !== s.length) throw invalid();
  return value;
}
