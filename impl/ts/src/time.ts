// The `time` time-of-day type — parsing, rendering, typmod rounding, and the wrap arithmetic
// (spec/design/time.md). A value is an i64 count of microseconds since midnight,
// 0 ..= 86_400_000_000, held as a `bigint`; the top value is 24:00:00, a distinct end-of-day
// time. The field readers are timestamp's (spec/design/timestamp.md §3), so the digit and
// whitespace rules cannot drift between the datetime types.
//
// Determinism (time.md §11): every wrap is a FLOOR modulo (floorMod below) — never JS `%` on a
// possibly-negative operand — and all µs math is bigint (an interval operand exceeds 2^53).

import type { EngineError } from "./errors.ts";
import {
  type Cur,
  daysInMonth,
  expectChar,
  fieldOverflow,
  invalidDatetime,
  readFrac,
  readUint,
  trimASCIIWS,
} from "./timestamp.ts";

// MICROS_PER_DAY is the microseconds in one day — the exclusive bound of arithmetic results and
// the value of 24:00:00.
export const MICROS_PER_DAY = 86_400_000_000n;

const MICROS_PER_SEC = 1_000_000n;

// MAX_TIME_PRECISION is the largest time(p) precision; a larger declared precision is reduced to it.
export const MAX_TIME_PRECISION = 6;

// floorMod is the modulo rounding toward negative infinity (always in [0, b) for b > 0).
function floorMod(a: bigint, b: bigint): bigint {
  let m = a % b;
  if (m !== 0n && m < 0n !== b < 0n) m += b;
  return m;
}

// isValidTime reports whether micros is a valid stored time (0 ..= 24:00:00). A reader rejects any
// other value as XX001 (spec/design/time.md §5).
export function isValidTime(micros: bigint): boolean {
  return micros >= 0n && micros <= MICROS_PER_DAY;
}

function bad(): EngineError {
  return invalidDatetime("invalid input syntax for type time");
}

// parseTime parses a time input string (spec/design/time.md §2): `[date ' '] H:M[:S[.frac]]`, an
// optional numeric offset (validated, ignored) and an optional trailing era (ignored), or the
// constant `allballs`. Malformed syntax traps 22007; a field out of range 22008.
export function parseTime(input: string): bigint {
  const s = trimASCIIWS(input);
  // ASCII-only folding (Rust's to_ascii_lowercase): a full Unicode lowercase can change the
  // string's length and so the era slice below.
  const low = s.replace(/[A-Z]/g, (c) => String.fromCharCode(c.charCodeAt(0) + 32));
  if (low === "allballs") return 0n;

  // Trailing era ` BC` / ` AD` (case-insensitive): accepted and unused, as in PostgreSQL.
  let bc = false;
  let body = s;
  if (low.endsWith(" bc")) {
    bc = true;
    body = trimASCIIWS(s.slice(0, s.length - 3));
  } else if (low.endsWith(" ad")) {
    body = trimASCIIWS(s.slice(0, s.length - 3));
  }

  const b = body;
  const cur: Cur = { i: 0 };

  // An optional leading date: digits followed by '-'. It is validated as a timestamp's date is,
  // then dropped.
  let j = 0;
  while (j < b.length && b.charCodeAt(j) >= 48 && b.charCodeAt(j) <= 57) j++;
  if (j > 0 && j < b.length && b[j] === "-") {
    const year = readUint(b, cur);
    expectChar(b, cur, "-");
    const month = readUint(b, cur);
    expectChar(b, cur, "-");
    const day = readUint(b, cur);
    if (cur.i < b.length && b[cur.i] === " ") {
      cur.i++;
    } else {
      throw bad(); // a date alone has no time
    }
    if (year < 1n || year > 999_999n) throw fieldOverflow("year out of range");
    if (month < 1n || month > 12n) throw fieldOverflow("month out of range");
    const astro = bc ? 1n - year : year;
    if (day < 1n || day > daysInMonth(astro, month)) {
      throw fieldOverflow("day out of range for month");
    }
  }

  // time: hour ':' minute [ ':' second [ '.' frac ] ]
  const hour = readUint(b, cur);
  expectChar(b, cur, ":");
  const minute = readUint(b, cur);
  let second = 0n;
  let micro = 0n;
  if (cur.i < b.length && b[cur.i] === ":") {
    cur.i++;
    second = readUint(b, cur);
    if (cur.i < b.length && b[cur.i] === ".") {
      cur.i++;
      micro = readFrac(b, cur);
    }
  }

  // optional offset (Z / +HH[:MM[:SS]] / -HH[:MM[:SS]]) — validated, then ignored.
  if (cur.i < b.length) {
    const c = b[cur.i];
    if (c === "Z" || c === "z") {
      cur.i++;
    } else if (c === "+" || c === "-") {
      cur.i++;
      const oh = readUint(b, cur);
      let om = 0n;
      let os = 0n;
      if (cur.i < b.length && b[cur.i] === ":") {
        cur.i++;
        om = readUint(b, cur);
        if (cur.i < b.length && b[cur.i] === ":") {
          cur.i++;
          os = readUint(b, cur);
        }
      }
      if (oh > 15n || om > 59n || os > 59n) {
        throw fieldOverflow("time zone offset out of range");
      }
    } else {
      throw bad();
    }
  }
  if (cur.i !== b.length) throw bad();

  // hour 0..=23, plus 24 with zero minutes, seconds and rounded fraction.
  const is24 = hour === 24n && minute === 0n && second === 0n && micro === 0n;
  if (hour > 23n && !is24) throw fieldOverflow("date/time field value out of range");
  if (minute > 59n || second > 59n) throw fieldOverflow("date/time field value out of range");
  // ≤ 23:59:59 + 1 s of carried fraction = 24:00:00 exactly; never past it.
  return ((hour * 60n + minute) * 60n + second) * MICROS_PER_SEC + micro;
}

function pad2(n: bigint): string {
  return n.toString().padStart(2, "0");
}

// renderTime renders a time value as HH:MM:SS[.ffffff] (trailing fraction zeros trimmed; 24:00:00
// at the top of the range). The value is never negative, so truncating `/` and `%` are exact here.
export function renderTime(micros: bigint): string {
  const us = micros % MICROS_PER_SEC;
  const secs = micros / MICROS_PER_SEC;
  const h = secs / 3600n;
  const m = (secs / 60n) % 60n;
  const s = secs % 60n;
  let out = `${pad2(h)}:${pad2(m)}:${pad2(s)}`;
  if (us !== 0n) {
    out += "." + us.toString().padStart(6, "0").replace(/0+$/, "");
  }
  return out;
}

// adjustTimeForTypmod rounds a time to `precision` fractional-second digits — PostgreSQL's
// AdjustTimeForTypmod: half up from midnight (time is never negative, so this is half away from
// zero). May reach 24:00:00; never past it, since every valid input is at most 24:00:00.
export function adjustTimeForTypmod(micros: bigint, precision: number): bigint {
  if (precision >= MAX_TIME_PRECISION) return micros;
  const scale = 10n ** BigInt(MAX_TIME_PRECISION - precision);
  return ((micros + scale / 2n) / scale) * scale;
}

// timeAddMicros is `t + span` wrapped into one day with a floor modulo (PostgreSQL's
// time_pl_interval). The span is reduced modulo a day first (mirroring the other cores' overflow
// guard; bigint itself cannot overflow).
export function timeAddMicros(t: bigint, span: bigint): bigint {
  return floorMod(t + floorMod(span, MICROS_PER_DAY), MICROS_PER_DAY);
}

// timeSubMicros is `t − span` wrapped into one day (PostgreSQL's time_mi_interval).
export function timeSubMicros(t: bigint, span: bigint): bigint {
  return floorMod(t - floorMod(span, MICROS_PER_DAY), MICROS_PER_DAY);
}

// timeOfDay is the time of day of a wall-clock instant (µs since the 1970 epoch) — the
// timestamp → time cast.
export function timeOfDay(wallMicros: bigint): bigint {
  return floorMod(wallMicros, MICROS_PER_DAY);
}

// makeTime builds a time from its fields — PostgreSQL's make_time with float_time_overflows' checks
// (spec/design/time.md §8): hour 0..=24, minute 0..=59, sec rounded to µs in 0 ..= 60 s, and the
// total not past 24:00:00, else 22008. sec folds to µs as make_timestamp's does (one
// correctly-rounded multiply, half away from zero).
export function makeTime(hour: bigint, minute: bigint, sec: number): bigint {
  const err = (): EngineError => fieldOverflow("time field value out of range");
  if (hour < 0n || hour > 24n || minute < 0n || minute > 59n) throw err();
  const product = sec * 1_000_000;
  // round half-away-from-zero (Rust f64::round); JS Math.round is half-UP, so handle the sign.
  const secMicros = product < 0 ? -Math.round(-product) : Math.round(product);
  if (!Number.isFinite(secMicros) || !(secMicros >= 0 && secMicros <= 60_000_000)) throw err();
  const t = (hour * 60n + minute) * 60n * MICROS_PER_SEC + BigInt(secMicros);
  if (t > MICROS_PER_DAY) throw err();
  return t;
}
