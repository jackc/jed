//! The `time` time-of-day type — parsing, rendering, typmod rounding, and the wrap arithmetic
//! (spec/design/time.md). A value is an `i64` count of microseconds since midnight,
//! `0 ..= 86_400_000_000`; the top value is `24:00:00`, a distinct end-of-day time. The field
//! readers are timestamp's (spec/design/timestamp.md §3), so the digit and whitespace rules cannot
//! drift between the datetime types.

use crate::error::Result;
use crate::timestamp::{
    days_in_month, expect, field_overflow, invalid_format, read_frac, read_uint, trim_ascii_ws,
};

/// Microseconds in one day — the exclusive bound of arithmetic results and the value of `24:00:00`.
pub const MICROS_PER_DAY: i64 = 86_400_000_000;

const MICROS_PER_SEC: i64 = 1_000_000;

/// The largest `time(p)` precision; a larger declared precision is reduced to it.
pub const MAX_TIME_PRECISION: u8 = 6;

/// Whether `micros` is a valid stored `time` (`0 ..= 24:00:00`). A reader rejects any other value
/// as `XX001` (spec/design/time.md §5).
pub fn is_valid_time(micros: i64) -> bool {
    (0..=MICROS_PER_DAY).contains(&micros)
}

fn bad() -> crate::error::EngineError {
    invalid_format("invalid input syntax for type time")
}

/// Parse a `time` input string (spec/design/time.md §2): `[date ' '] H:M[:S[.frac]]`, an
/// optional numeric offset (validated, ignored) and an optional trailing era (ignored), or the
/// constant `allballs`. Malformed syntax traps `22007`; a field out of range `22008`.
pub fn parse_time(input: &str) -> Result<i64> {
    let s = trim_ascii_ws(input);
    let low = s.to_ascii_lowercase();
    if low == "allballs" {
        return Ok(0);
    }

    // Trailing era ` BC` / ` AD` (case-insensitive): accepted and unused, as in PostgreSQL.
    let mut bc = false;
    let mut body = s;
    if low.ends_with(" bc") {
        bc = true;
        body = trim_ascii_ws(&s[..s.len() - 3]);
    } else if low.ends_with(" ad") {
        body = trim_ascii_ws(&s[..s.len() - 3]);
    }

    let b = body.as_bytes();
    let mut i = 0usize;

    // An optional leading date: digits followed by '-'. It is validated as a timestamp's date is,
    // then dropped.
    let mut j = 0usize;
    while j < b.len() && b[j].is_ascii_digit() {
        j += 1;
    }
    if j > 0 && j < b.len() && b[j] == b'-' {
        let year = read_uint(b, &mut i)?;
        expect(b, &mut i, b'-')?;
        let month = read_uint(b, &mut i)?;
        expect(b, &mut i, b'-')?;
        let day = read_uint(b, &mut i)?;
        if i < b.len() && b[i] == b' ' {
            i += 1;
        } else {
            return Err(bad()); // a date alone has no time
        }
        if !(1..=999_999).contains(&year) {
            return Err(field_overflow("year out of range"));
        }
        if !(1..=12).contains(&month) {
            return Err(field_overflow("month out of range"));
        }
        let astro = if bc { 1 - year } else { year };
        if day < 1 || day > days_in_month(astro, month as u32) as i64 {
            return Err(field_overflow("day out of range for month"));
        }
    }

    // time: hour ':' minute [ ':' second [ '.' frac ] ]
    let hour = read_uint(b, &mut i)?;
    expect(b, &mut i, b':')?;
    let minute = read_uint(b, &mut i)?;
    let mut second: i64 = 0;
    let mut micro: i64 = 0;
    if i < b.len() && b[i] == b':' {
        i += 1;
        second = read_uint(b, &mut i)?;
        if i < b.len() && b[i] == b'.' {
            i += 1;
            micro = read_frac(b, &mut i)?;
        }
    }

    // optional offset (Z / +HH[:MM[:SS]] / -HH[:MM[:SS]]) — validated, then ignored.
    if i < b.len() {
        match b[i] {
            b'Z' | b'z' => i += 1,
            b'+' | b'-' => {
                i += 1;
                let oh = read_uint(b, &mut i)?;
                let mut om = 0i64;
                let mut os = 0i64;
                if i < b.len() && b[i] == b':' {
                    i += 1;
                    om = read_uint(b, &mut i)?;
                    if i < b.len() && b[i] == b':' {
                        i += 1;
                        os = read_uint(b, &mut i)?;
                    }
                }
                if oh > 15 || om > 59 || os > 59 {
                    return Err(field_overflow("time zone offset out of range"));
                }
            }
            _ => return Err(bad()),
        }
    }
    if i != b.len() {
        return Err(bad());
    }

    // hour 0..=23, plus 24 with zero minutes, seconds and rounded fraction.
    let is24 = hour == 24 && minute == 0 && second == 0 && micro == 0;
    if hour > 23 && !is24 {
        return Err(field_overflow("date/time field value out of range"));
    }
    if minute > 59 || second > 59 {
        return Err(field_overflow("date/time field value out of range"));
    }
    // ≤ 23:59:59 + 1 s of carried fraction = 24:00:00 exactly; never past it.
    Ok(((hour * 60 + minute) * 60 + second) * MICROS_PER_SEC + micro)
}

/// Render a `time` value as `HH:MM:SS[.ffffff]` (trailing fraction zeros trimmed; `24:00:00` at the
/// top of the range).
pub fn render_time(micros: i64) -> String {
    let us = micros % MICROS_PER_SEC;
    let secs = micros / MICROS_PER_SEC;
    let (h, m, s) = (secs / 3600, secs / 60 % 60, secs % 60);
    let mut out = format!("{h:02}:{m:02}:{s:02}");
    if us != 0 {
        let frac = format!("{us:06}");
        out.push('.');
        out.push_str(frac.trim_end_matches('0'));
    }
    out
}

/// Round a `time` to `precision` fractional-second digits — PostgreSQL's `AdjustTimeForTypmod`:
/// half up from midnight (time is never negative, so this is half away from zero). May reach
/// `24:00:00`; never past it, since every valid input is at most `24:00:00`.
pub fn adjust_time_for_typmod(micros: i64, precision: u8) -> i64 {
    if precision >= MAX_TIME_PRECISION {
        return micros;
    }
    let scale = 10i64.pow(u32::from(MAX_TIME_PRECISION - precision));
    (micros + scale / 2) / scale * scale
}

/// `t + span_micros` wrapped into one day with a floor modulo (PostgreSQL's `time_pl_interval`).
/// The span is reduced modulo a day first so the sum cannot overflow.
pub fn time_add_micros(t: i64, span_micros: i64) -> i64 {
    (t + span_micros.rem_euclid(MICROS_PER_DAY)).rem_euclid(MICROS_PER_DAY)
}

/// `t − span_micros` wrapped into one day (PostgreSQL's `time_mi_interval`).
pub fn time_sub_micros(t: i64, span_micros: i64) -> i64 {
    (t - span_micros.rem_euclid(MICROS_PER_DAY)).rem_euclid(MICROS_PER_DAY)
}

/// The time of day of a wall-clock instant (µs since the 1970 epoch) — the `timestamp → time` cast.
pub fn time_of_day(wall_micros: i64) -> i64 {
    wall_micros.rem_euclid(MICROS_PER_DAY)
}

/// Build a `time` from its fields — PostgreSQL's `make_time` with `float_time_overflows`' checks
/// (spec/design/time.md §8): hour `0..=24`, minute `0..=59`, `sec` rounded to µs in
/// `0 ..= 60 s`, and the total not past `24:00:00`, else `22008`. `sec` folds to µs as
/// `make_timestamp`'s does (one correctly-rounded multiply, half away from zero).
pub fn make_time(hour: i64, minute: i64, sec: f64) -> Result<i64> {
    let err = || field_overflow("time field value out of range");
    if !(0..=24).contains(&hour) || !(0..=59).contains(&minute) {
        return Err(err());
    }
    let sec_micros = (sec * MICROS_PER_SEC as f64).round();
    if !sec_micros.is_finite() || !(0.0..=60_000_000.0).contains(&sec_micros) {
        return Err(err());
    }
    let t = ((hour * 60 + minute) * 60) * MICROS_PER_SEC + sec_micros as i64;
    if t > MICROS_PER_DAY {
        return Err(err());
    }
    Ok(t)
}
