//! jed's test extension for host layout classes (spec/design/host-types.md §11.1): one host type of
//! each class a host may claim besides `varbytes` — `ord16`, `ord32` and `ord64` (the integer
//! classes) and `hex3`, `hex8` and `hex16` (`bytes(n)`) — two `varbytes` types of the other kinds
//! (`icase`, a custom key; `opaque`, not comparable — §2.3), `label`, a `varbytes` type of the
//! string category with an implicit cast to `text` (§2.4, §5.2, §5.3), and types with modifiers
//! (§2.5) — `bounded` and `widths` (`varbytes`, a length) and `step64` (`int64`, a step) — `flag`
//! (the `bool` class), and `tag` and `scaled`, whose class follows their typmod (layout-classes.md
//! §13.7 7i) — `wide16`, `wide32` and `wide64`, a widening chain joined by graded implicit kernel
//! casts (builtin-registration.md §3.5 items 2–3, D9) — `isodate` and `rawbytes`, which name the
//! engine type codecs `date_io` and `bytea_io` (builtin-registration.md §3.6 item 1) — `twin16`,
//! with implicit kernel casts to `i32` and `i64` at one cost — with a few functions, casts and an operator, so the corpus can exercise every
//! class's bytes, keys and plans, a host type's unification with a built-in one, and typmods — three
//! functions over the json types, so a preloaded type is a host function's parameter (host-types.md
//! §2.2) — six functions with lane kernels (extensibility.md §4.2.1 "Lane kernels"), one or more per lane
//! form — six aggregates (extensibility.md §4.2.3) covering the folding rules — and `lower(icase)`,
//! `mod(ord64, ord64)` and `twice(text)`: overloads of names dedicated resolvers own and a
//! collatable host result (builtin-registration.md §3.8, §3.3 item 8) — declared planner facts on
//! `ord_value` and `flag_value` (builtin-registration.md §3.3 item 1) — and seven functions over the
//! kernel context, non-strict registration and size-scaled cost (builtin-registration.md §3.2 items
//! 1–2, §3.1 item 3; extensibility.md §4.2.4) — and fourteen functions naming engine kernels instead
//! of callbacks, four of them bound to operators (builtin-registration.md §3.2 item 5, D3;
//! extensibility.md §4.2.5) — and generic signatures (§3.1 items 1–2, extensibility.md §4.2.6) and
//! call notation: named parameters, defaults and VARIADIC (§3.1 item 4, extensibility.md §4.2.7) —
//! and typed kernels, a prepare hook and VARIADIC "any" (§3.2 items 3–4, extensibility.md §4.2.8) —
//! and eight named kernels a `CREATE FUNCTION … LANGUAGE internal` binds (D12 item 1) — and
//! `isots` and `isotstz` (the codecs `timestamp_io` and `timestamptz_io`), `ticks` (a typmod input)
//! and `zstamp` (a session-reading input) (builtin-registration.md §7 step 6c item 6c) — and
//! `celsius` (float64, its own input and output), `kelvin` (`float32_io`), `money2` (`decimal_io`),
//! `lapse` (`interval_io`), `doc` (`jsonb_io`) and `tod` (`time_io`, its stored range)
//! (builtin-registration.md §7 step 6c item 6d).
//! It has no PostgreSQL counterpart.
//!
//! ```
//! let env = jed::hostext::layouts::register(jed::Environment::builder())?.build();
//! # Ok::<(), jed::EngineError>(())
//! ```

use crate::{
    CastContext, EngineError, EnvironmentBuilder, HostAggregate, HostBatchKernel, HostCast,
    HostClass, HostContext, HostFloatClass, HostFunction, HostIntClass, HostKernel, HostLaneKernel,
    HostOperator, HostType, HostTypeHandle, Kernel, KernelField, KernelSlot, Lane, LaneError,
    LaneOut, PreparedState, Result, Selectivity, SqlState, TypeInfo, TypeKind, Value, Volatility,
};
use crate::{HostColumn, HostRows, HostSetKernel, HostWindow, HostWindowKernel, WindowSeek};

/// The component identity recorded for every type and function.
pub const COMPONENT_ID: &str = "jed.example/layouts";

/// The input's own error: the engine's `22P02` wording for the text.
fn input_err(type_name: &str, text: &str) -> EngineError {
    EngineError::new(
        SqlState::InvalidTextRepresentation,
        format!("invalid input syntax for type {type_name}: \"{text}\""),
    )
}

/// `#` then an optional `-` and one or more ASCII digits, read as an `i64`. The class's range is
/// the engine's check.
fn ord_input(type_name: &str, text: &str) -> Result<i64> {
    let Some(rest) = text.strip_prefix('#') else {
        return Err(input_err(type_name, text));
    };
    let digits = rest.strip_prefix('-').unwrap_or(rest);
    if digits.is_empty() || !digits.bytes().all(|c| c.is_ascii_digit()) {
        return Err(input_err(type_name, text));
    }
    rest.parse::<i64>().map_err(|_| input_err(type_name, text))
}

fn ord_output(v: i64) -> String {
    format!("#{v}")
}

/// `flag`'s input: exactly `yes` or `no`.
fn flag_input(text: &str) -> Result<bool> {
    match text {
        "yes" => Ok(true),
        "no" => Ok(false),
        _ => Err(input_err("flag", text)),
    }
}

fn flag_output(v: bool) -> String {
    if v { "yes" } else { "no" }.to_string()
}

/// Exactly `2n` hex digits, either case.
fn hex_input(type_name: &str, n: usize, text: &str) -> Result<Vec<u8>> {
    let b = text.as_bytes();
    if b.len() != 2 * n {
        return Err(input_err(type_name, text));
    }
    let digit = |c: u8| match c {
        b'0'..=b'9' => Some(c - b'0'),
        b'a'..=b'f' => Some(c - b'a' + 10),
        b'A'..=b'F' => Some(c - b'A' + 10),
        _ => None,
    };
    b.chunks(2)
        .map(|p| Some(digit(p[0])? << 4 | digit(p[1])?))
        .collect::<Option<Vec<u8>>>()
        .ok_or_else(|| input_err(type_name, text))
}

fn hex_output(body: &[u8]) -> String {
    body.iter().map(|b| format!("{b:02x}")).collect()
}

/// Any text, kept as written: the body is its UTF-8.
fn text_input(text: &str) -> Result<Vec<u8>> {
    Ok(text.as_bytes().to_vec())
}

fn text_output(body: &[u8]) -> String {
    String::from_utf8_lossy(body).into_owned()
}

/// `icase`'s custom key: the body with ASCII `A`–`Z` lowered.
fn icase_key(body: &[u8]) -> Vec<u8> {
    body.to_ascii_lowercase()
}

/// A typmod of exactly one modifier in `lo … hi`, else `22023` with `msg`.
fn one_modifier(mods: &[i64], lo: i64, hi: i64, msg: &str) -> Result<i32> {
    match mods {
        [m] if (lo..=hi).contains(m) => Ok(*m as i32),
        _ => Err(EngineError::new(SqlState::InvalidParameterValue, msg)),
    }
}

/// `bounded`'s typmod: its length, 1 … 1000.
fn bounded_typmod_in(mods: &[i64]) -> Result<i32> {
    one_modifier(
        mods,
        1,
        1000,
        "length for type bounded must be between 1 and 1000",
    )
}

/// `widths` adds signed adjustments to form one character limit.
fn widths_typmod_in(mods: &[i64]) -> Result<i32> {
    if mods.iter().all(|v| (-1000..=1000).contains(v)) {
        let n = mods.iter().sum::<i64>();
        if (1..=1000).contains(&n) {
            return Ok(n as i32);
        }
    }
    Err(EngineError::new(
        SqlState::InvalidParameterValue,
        "invalid type modifier for type widths",
    ))
}

/// `step64`'s typmod: its step, 1 … 1000000.
fn step64_typmod_in(mods: &[i64]) -> Result<i32> {
    one_modifier(
        mods,
        1,
        1_000_000,
        "step for type step64 must be between 1 and 1000000",
    )
}

/// `ticks`' and `zstamp`'s count: an optional `-` and one or more ASCII digits (`22P02` otherwise,
/// `22003` past `i64`).
fn ticks_input(type_name: &str, text: &str) -> Result<i64> {
    let digits = text.strip_prefix('-').unwrap_or(text);
    if digits.is_empty() || !digits.bytes().all(|c| c.is_ascii_digit()) {
        return Err(input_err(type_name, text));
    }
    text.parse::<i64>().map_err(|_| out_of_range_err(type_name))
}

/// The `22003` of a value past a type's range.
fn out_of_range_err(type_name: &str) -> EngineError {
    EngineError::new(
        SqlState::NumericValueOutOfRange,
        format!("value out of range for type {type_name}"),
    )
}

/// `celsius`' input: an optional `-`, one or more ASCII digits, an optional `.` and digits, and an
/// optional `C` — a temperature in degrees Celsius. Any other text is `22P02`; one beyond `f64`'s
/// range `22003`.
fn celsius_input(text: &str) -> Result<f64> {
    let num = text.strip_suffix('C').unwrap_or(text);
    let mut ok = !num.is_empty() && num != "-";
    let mut dot = false;
    for (i, c) in num.char_indices() {
        match c {
            '0'..='9' => {}
            '-' if i == 0 => {}
            '.' if !dot && i > 0 => dot = true,
            _ => ok = false,
        }
    }
    if !ok || num.ends_with('.') {
        return Err(input_err("celsius", text));
    }
    match num.parse::<f64>() {
        Ok(f) if f.is_finite() => Ok(f),
        _ => Err(out_of_range_err("celsius")),
    }
}

/// `ticks`' typmod: its unit, 1 … 86400 seconds.
fn ticks_typmod_in(mods: &[i64]) -> Result<i32> {
    one_modifier(
        mods,
        1,
        86400,
        "unit for type ticks must be between 1 and 86400",
    )
}

/// `ticks`' typmod input: a count of units of `u` seconds.
fn ticks_typmod_input(text: &str, u: i32) -> Result<i64> {
    ticks_input("ticks", text)?
        .checked_mul(i64::from(u))
        .ok_or_else(|| out_of_range_err("ticks"))
}

/// `zstamp`'s session-reading input: `N`, `N local`, `N coll` or `now` (its registration's comment).
fn zstamp_input(ctx: &mut HostContext<'_>, text: &str) -> Result<i64> {
    if text == "now" {
        return Ok(ctx.transaction_time()?.div_euclid(1_000_000));
    }
    let (num, suffix) = text.split_once(' ').unwrap_or((text, ""));
    let n = ticks_input("zstamp", num).map_err(|_| input_err("zstamp", text))?;
    match suffix {
        "" => Ok(n),
        "coll" => {
            ctx.collation()?;
            Ok(n)
        }
        "local" => {
            // The instant whose wall clock in the session zone is n: n less the zone's offset there,
            // read again at the shifted instant across an offset change.
            if n > i64::MAX / 1_000_000 - 86400 || n < i64::MIN / 1_000_000 + 86400 {
                return Err(out_of_range_err("zstamp"));
            }
            let off = ctx.time_zone_offset(n * 1_000_000)?;
            let inst = n - i64::from(off);
            let off2 = ctx.time_zone_offset(inst * 1_000_000)?;
            Ok(n - i64::from(off2))
        }
        _ => Err(input_err("zstamp", text)),
    }
}

/// A one-modifier typmod rendered `(n)`.
fn paren_typmod_out(typmod: i32) -> String {
    format!("({typmod})")
}

/// `bounded(n)`: a value longer than `n` characters is cut to `n` when explicit, else `22001`.
fn bounded_apply(body: &[u8], n: i32, explicit: bool) -> Result<Vec<u8>> {
    let text = String::from_utf8_lossy(body);
    let n = n as usize;
    if text.chars().count() <= n {
        return Ok(body.to_vec());
    }
    if !explicit {
        return Err(EngineError::new(
            SqlState::StringDataRightTruncation,
            format!("value too long for type bounded({n})"),
        ));
    }
    let end = text.char_indices().nth(n).map_or(text.len(), |(i, _)| i);
    Ok(text.as_bytes()[..end].to_vec())
}

/// `rawbytes(n)` limits the decoded body to n bytes, including arbitrary non-UTF-8 data.
fn rawbytes_apply(body: &[u8], n: i32, explicit: bool) -> Result<Vec<u8>> {
    if !explicit && body.len() > n as usize {
        return Err(EngineError::new(
            SqlState::StringDataRightTruncation,
            format!("value too long for type rawbytes({n})"),
        ));
    }
    Ok(body[..body.len().min(n as usize)].to_vec())
}

/// `step64(n)`: `v` rounded toward zero to a multiple of `n` (the remainder takes `v`'s sign), which
/// cannot overflow.
fn step64_apply(v: i64, n: i32, _explicit: bool) -> Result<i64> {
    Ok(v - v % i64::from(n))
}

/// `tag`'s input: printable ASCII text (`0x20`–`0x7E`), kept as written, so a byte is a character.
fn tag_input(text: &str) -> Result<Vec<u8>> {
    if !text.bytes().all(|c| (0x20..=0x7E).contains(&c)) {
        return Err(input_err("tag", text));
    }
    Ok(text.as_bytes().to_vec())
}

/// `tag`'s typmod: its length, 1 … 255.
fn tag_typmod_in(mods: &[i64]) -> Result<i32> {
    one_modifier(
        mods,
        1,
        255,
        "length for type tag must be between 1 and 255",
    )
}

/// `tag(n)` makes a value exactly `n` bytes, as `char(n)` does: a shorter one is padded with
/// spaces; a longer one is cut to `n` when explicit or when every byte past `n` is a space, else
/// `22001`.
fn tag_apply(body: &[u8], n: i32, explicit: bool) -> Result<Vec<u8>> {
    let n = n as usize;
    if body.len() <= n {
        let mut out = body.to_vec();
        out.resize(n, b' ');
        return Ok(out);
    }
    if !explicit && body[n..].iter().any(|&c| c != b' ') {
        return Err(EngineError::new(
            SqlState::StringDataRightTruncation,
            format!("value too long for type tag({n})"),
        ));
    }
    Ok(body[..n].to_vec())
}

/// `scaled`'s typmod: its precision, 1 … 18.
fn scaled_typmod_in(mods: &[i64]) -> Result<i32> {
    one_modifier(
        mods,
        1,
        18,
        "precision for type scaled must be between 1 and 18",
    )
}

/// `scaled(p)`: `22003` for a value of more than `p` decimal digits (`|v| ≥ 10^p`) in every
/// context; any other value as it is.
fn scaled_apply(v: i64, p: i32, _explicit: bool) -> Result<i64> {
    let lim = 10i64.pow(p as u32);
    if v <= -lim || v >= lim {
        return Err(EngineError::new(
            SqlState::NumericValueOutOfRange,
            format!("value out of range for type scaled({p})"),
        ));
    }
    Ok(v)
}

/// `scaled`'s class rule: `int16` for `p ≤ 4`, `int32` for `p ≤ 9`, `int64` otherwise.
fn scaled_class(p: i32) -> HostClass {
    if p <= 4 {
        HostClass::Int16
    } else if p <= 9 {
        HostClass::Int32
    } else {
        HostClass::Int64
    }
}

/// An integer argument.
fn int_arg(v: &Value) -> i64 {
    match v {
        Value::Int(n) => *n,
        _ => 0,
    }
}

/// The byte length of a json or jsonpath argument's text.
fn text_len(v: &Value) -> i64 {
    let n = match v {
        Value::Json(s) | Value::JsonPath(s) => s.len(),
        _ => 0,
    };
    i64::try_from(n).unwrap_or(i64::MAX)
}

/// A boolean argument.
fn bool_arg(v: &Value) -> bool {
    matches!(v, Value::Bool(true))
}

struct Function {
    name: &'static str,
    args: Vec<&'static str>,
    result: &'static str,
    kernel: HostKernel,
}

struct LaneFunction {
    name: &'static str,
    args: Vec<&'static str>,
    result: &'static str,
    kernel: HostLaneKernel,
}

/// A lane kernel's failure at row `i` with SQLSTATE `state`.
fn lane_fail(i: usize, state: SqlState, msg: &str) -> LaneError {
    LaneError::new(i, EngineError::new(state, msg))
}

/// The functions registered with lane kernels only (host-types.md §11.1), one or more per lane
/// form, so the corpus drives every form through the prefetch sites.
fn lane_functions() -> Vec<LaneFunction> {
    vec![
        // lane_scale(i64, i32) → i64: the product; overflow fails at its row.
        LaneFunction {
            name: "lane_scale",
            args: vec!["i64", "i32"],
            result: "i64",
            kernel: Box::new(
                |_ctx: &mut HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                    let (a, b, out) = (args[0].as_i64(), args[1].as_i32(), out.as_i64());
                    for (i, (&a, &b)) in a.iter().zip(b).enumerate() {
                        match a.checked_mul(i64::from(b)) {
                            Some(p) => out[i] = p,
                            None => {
                                return Err(lane_fail(
                                    i,
                                    SqlState::NumericValueOutOfRange,
                                    "lane_scale out of range",
                                ));
                            }
                        }
                    }
                    Ok(())
                },
            ),
        },
        // lane_ord(ord16) → i16: the value negated; -32768 has no negation in an i16.
        LaneFunction {
            name: "lane_ord",
            args: vec!["ord16"],
            result: "i16",
            kernel: Box::new(
                |_ctx: &mut HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                    let out = out.as_i16();
                    for (i, &v) in args[0].as_i16().iter().enumerate() {
                        match v.checked_neg() {
                            Some(n) => out[i] = n,
                            None => {
                                return Err(lane_fail(
                                    i,
                                    SqlState::NumericValueOutOfRange,
                                    "lane_ord out of range",
                                ));
                            }
                        }
                    }
                    Ok(())
                },
            ),
        },
        // lane_flip(hex8) → hex8: the eight bytes in reverse order.
        LaneFunction {
            name: "lane_flip",
            args: vec!["hex8"],
            result: "hex8",
            kernel: Box::new(
                |_ctx: &mut HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                    let Lane::Fixed { bytes, stride } = args[0] else {
                        return Ok(());
                    };
                    let out = out.as_fixed();
                    for (src, dst) in bytes.chunks(stride).zip(out.chunks_mut(stride)) {
                        for (d, s) in dst.iter_mut().zip(src.iter().rev()) {
                            *d = *s;
                        }
                    }
                    Ok(())
                },
            ),
        },
        // lane_tag(label, bool) → label: ASCII letters raised when the flag is true, lowered when
        // false.
        LaneFunction {
            name: "lane_tag",
            args: vec!["label", "bool"],
            result: "label",
            kernel: Box::new(
                |_ctx: &mut HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                    let flags = args[1].as_bool();
                    for (i, row) in out.as_var().iter_mut().enumerate() {
                        let upper = flags[i];
                        row.extend(args[0].row(i).iter().map(|&c| {
                            if upper {
                                c.to_ascii_uppercase()
                            } else {
                                c.to_ascii_lowercase()
                            }
                        }));
                    }
                    Ok(())
                },
            ),
        },
        // lane_flag_not(flag) → flag: the flag negated, over a bool lane.
        LaneFunction {
            name: "lane_flag_not",
            args: vec!["flag"],
            result: "flag",
            kernel: Box::new(
                |_ctx: &mut HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                    let out = out.as_bool();
                    for (i, &v) in args[0].as_bool().iter().enumerate() {
                        out[i] = !v;
                    }
                    Ok(())
                },
            ),
        },
        // lane_ratio(f32, f64) → f64: the first divided by the second, in f64; a zero divisor fails.
        LaneFunction {
            name: "lane_ratio",
            args: vec!["f32", "f64"],
            result: "f64",
            kernel: Box::new(
                |_ctx: &mut HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                    let (a, b, out) = (args[0].as_f32(), args[1].as_f64(), out.as_f64());
                    for (i, (&a, &b)) in a.iter().zip(b).enumerate() {
                        if b == 0.0 {
                            return Err(lane_fail(i, SqlState::DivisionByZero, "division by zero"));
                        }
                        out[i] = f64::from(a) / b;
                    }
                    Ok(())
                },
            ),
        },
    ]
}

/// The sum of two `ord64` values, `22003` on overflow.
fn ord_sum(a: i64, b: i64) -> Result<i64> {
    a.checked_add(b)
        .ok_or_else(|| EngineError::new(SqlState::NumericValueOutOfRange, "ord64 out of range"))
}

/// The extension's six aggregates (host-types.md §11.1), each with the default cost and a component
/// identity in the functions' style.
fn aggregates(
    ord64: HostTypeHandle,
    hex8: HostTypeHandle,
    label: HostTypeHandle,
) -> Vec<HostAggregate> {
    let ord_step = |ord64: HostTypeHandle| -> crate::HostAggregateStep {
        Box::new(
            move |_ctx: &mut HostContext<'_>, state: &Value, args: &[Value]| {
                let a = state.as_host_int().unwrap_or_default();
                let b = args[0].as_host_int().unwrap_or_default();
                Ok(ord64.int_value(ord_sum(a, b)?))
            },
        )
    };
    let label_out = label.clone();
    vec![
        // ord_sum(ord64) → ord64: no initial state, so the first value is the state.
        HostAggregate::new(
            "ord_sum",
            vec!["ord64"],
            "ord64",
            "ord64",
            ord_step(ord64.clone()),
        )
        .component_id(component_of("ord_sum", &["ord64"])),
        // sum(ord32) → ord64: overloads the built-in sum; the state starts at #0.
        HostAggregate::new(
            "sum",
            vec!["ord32"],
            "ord64",
            "ord64",
            ord_step(ord64.clone()),
        )
        .initial(ord64.int_value(0))
        .component_id(component_of("sum", &["ord32"])),
        // lane_sumsq(i64) → i64: the sum of squares over an int64 lane.
        HostAggregate::lanes(
            "lane_sumsq",
            vec!["i64"],
            "i64",
            "i64",
            Box::new(
                |_ctx: &mut HostContext<'_>, state: &Value, args: &[Lane<'_>]| {
                    let mut acc = int_arg(state);
                    for (i, &v) in args[0].as_i64().iter().enumerate() {
                        let fail = || {
                            lane_fail(
                                i,
                                SqlState::NumericValueOutOfRange,
                                "lane_sumsq out of range",
                            )
                        };
                        let sq = v.checked_mul(v).ok_or_else(fail)?;
                        acc = acc.checked_add(sq).ok_or_else(fail)?;
                    }
                    Ok(Value::Int(acc))
                },
            ),
        )
        .initial(Value::Int(0))
        .component_id(component_of("lane_sumsq", &["i64"])),
        // hex_xor(hex8) → hex8: the bytewise XOR over a bytes(8) lane; the first value is the state.
        HostAggregate::lanes(
            "hex_xor",
            vec!["hex8"],
            "hex8",
            "hex8",
            Box::new(
                move |_ctx: &mut HostContext<'_>, state: &Value, args: &[Lane<'_>]| {
                    let mut acc = state.host_body().unwrap_or_default().to_vec();
                    if let Lane::Fixed { bytes, stride } = args[0] {
                        for row in bytes.chunks(stride) {
                            for (a, b) in acc.iter_mut().zip(row) {
                                *a ^= *b;
                            }
                        }
                    }
                    Ok(hex8.value(acc))
                },
            ),
        )
        .component_id(component_of("hex_xor", &["hex8"])),
        // label_join(label) → text: the labels joined with ',' in fold order, bracketed by the final.
        HostAggregate::new(
            "label_join",
            vec!["label"],
            "label",
            "text",
            Box::new(
                move |_ctx: &mut HostContext<'_>, state: &Value, args: &[Value]| {
                    let mut acc = state.host_body().unwrap_or_default().to_vec();
                    if !acc.is_empty() {
                        acc.push(b',');
                    }
                    acc.extend_from_slice(args[0].host_body().unwrap_or_default());
                    Ok(label.value(acc))
                },
            ),
        )
        .initial(label_out.value(Vec::new()))
        .final_fn(Box::new(|_ctx: &mut HostContext<'_>, state: &Value| {
            let body = String::from_utf8_lossy(state.host_body().unwrap_or_default());
            Ok(Value::Text(format!("[{body}]")))
        }))
        .order_dependent()
        .component_id(component_of("label_join", &["label"])),
        // sum_until_neg(i64) → i64: the sum, until a negative value makes the state NULL for good.
        HostAggregate::new(
            "sum_until_neg",
            vec!["i64"],
            "i64",
            "i64",
            Box::new(
                |_ctx: &mut HostContext<'_>, state: &Value, args: &[Value]| {
                    let v = int_arg(&args[0]);
                    if v < 0 {
                        return Ok(Value::Null);
                    }
                    int_arg(state)
                        .checked_add(v)
                        .map(Value::Int)
                        .ok_or_else(|| {
                            EngineError::new(
                                SqlState::NumericValueOutOfRange,
                                "sum_until_neg out of range",
                            )
                        })
                },
            ),
        )
        .initial(Value::Int(0))
        .component_id(component_of("sum_until_neg", &["i64"])),
    ]
}

/// A function's component identity: the extension's, its name and its argument types.
/// One of the functions registered last, with its own volatility, strictness and size-scaled cost
/// ([`context_functions`]), and one kernel form.
struct ContextFunction {
    name: &'static str,
    args: Vec<&'static str>,
    result: &'static str,
    volatility: Volatility,
    strict: bool,
    per_byte: i64,
    kernel: ContextKernel,
}

/// A context function's kernel form.
enum ContextKernel {
    Row(HostKernel),
    Batch(HostBatchKernel),
    Lane(HostLaneKernel),
}

/// The functions that exercise the kernel context, a non-strict registration and a size-scaled cost
/// (host-types.md §11.1), registered in this order after the aggregates. `ord_or_zero` is a lane
/// kernel and `ctx_burn`, `zone_offset`, `zone_offset_immutable` and `sized_len` are batch kernels,
/// so the prefetch sites (extensibility.md §4.2.1) see a NULL lane row, a speculative charge, a
/// speculative zone read, a speculative gating failure and a prefetched size charge.
fn context_functions() -> Vec<ContextFunction> {
    use std::sync::atomic::{AtomicI64, Ordering};
    let count = crate::SessionKey::with_initializer(|| AtomicI64::new(0));
    let read = count.clone();
    vec![
        // ord_or_zero(ord64) → ord64: its argument, or #0 for NULL — CALLED ON NULL INPUT, a lane
        // kernel reading the lane's NULL mask.
        ContextFunction {
            name: "ord_or_zero",
            args: vec!["ord64"],
            result: "ord64",
            volatility: Volatility::Immutable,
            strict: false,
            per_byte: 0,
            kernel: ContextKernel::Lane(Box::new(
                |ctx: &mut HostContext<'_>, args: &[Lane<'_>], out: &mut LaneOut<'_>| {
                    let nulls = ctx.lane_nulls(0);
                    let out = out.as_i64();
                    for (i, &v) in args[0].as_i64().iter().enumerate() {
                        out[i] = if nulls.is_some_and(|n| n[i]) { 0 } else { v };
                    }
                    Ok(())
                },
            )),
        },
        // ctx_burn(i64) → i64: charges one unit per step for n steps, each charge guarded, and
        // returns n.
        ContextFunction {
            name: "ctx_burn",
            args: vec!["i64"],
            result: "i64",
            volatility: Volatility::Immutable,
            strict: true,
            per_byte: 0,
            kernel: ContextKernel::Batch(Box::new(
                |ctx: &mut HostContext<'_>, args: &[Vec<Value>], out: &mut Vec<Value>| {
                    for v in &args[0] {
                        let n = int_arg(v);
                        for _ in 0..n {
                            ctx.charge(1)?;
                        }
                        out.push(Value::Int(n));
                    }
                    Ok(())
                },
            )),
        },
        // ctx_reserve(i64) → i64: reserves n scalar bytes and returns n.
        ContextFunction {
            name: "ctx_reserve",
            args: vec!["i64"],
            result: "i64",
            volatility: Volatility::Immutable,
            strict: true,
            per_byte: 0,
            kernel: ContextKernel::Row(Box::new(|ctx, args| {
                let n = int_arg(&args[0]);
                ctx.reserve_scalar(n)?;
                Ok(Value::Int(n))
            })),
        },
        // zone_offset(timestamptz) → i64: the session time zone's UTC offset, in seconds, at the
        // instant — STABLE, so it may read the zone.
        ContextFunction {
            name: "zone_offset",
            args: vec!["timestamptz"],
            result: "i64",
            volatility: Volatility::Stable,
            strict: true,
            per_byte: 0,
            kernel: ContextKernel::Batch(Box::new(zone_offsets)),
        },
        // random_i64() → i64: eight bytes of the random source, big-endian — VOLATILE.
        ContextFunction {
            name: "random_i64",
            args: vec![],
            result: "i64",
            volatility: Volatility::Volatile,
            strict: true,
            per_byte: 0,
            kernel: ContextKernel::Row(Box::new(|ctx, _args| {
                let mut b = [0u8; 8];
                ctx.random_fill(&mut b)?;
                Ok(Value::Int(i64::from_be_bytes(b)))
            })),
        },
        // zone_offset_immutable(timestamptz) → i64: zone_offset misdeclared IMMUTABLE, so its read
        // of the zone fails with 38004.
        ContextFunction {
            name: "zone_offset_immutable",
            args: vec!["timestamptz"],
            result: "i64",
            volatility: Volatility::Immutable,
            strict: true,
            per_byte: 0,
            kernel: ContextKernel::Batch(Box::new(zone_offsets)),
        },
        // sized_len(text) → i64: the text's length in bytes, declaring a size-scaled cost of one
        // unit per argument byte.
        ContextFunction {
            name: "sized_len",
            args: vec!["text"],
            result: "i64",
            volatility: Volatility::Immutable,
            strict: true,
            per_byte: 1,
            kernel: ContextKernel::Batch(Box::new(
                |_ctx: &mut HostContext<'_>, args: &[Vec<Value>], out: &mut Vec<Value>| {
                    for v in &args[0] {
                        let n = match v {
                            Value::Text(t) => t.len(),
                            _ => 0,
                        };
                        out.push(Value::Int(i64::try_from(n).unwrap_or(i64::MAX)));
                    }
                    Ok(())
                },
            )),
        },
        ContextFunction {
            name: "ctx_session_count",
            args: vec![],
            result: "i64",
            volatility: Volatility::Volatile,
            strict: true,
            per_byte: 0,
            kernel: ContextKernel::Row(Box::new(move |ctx, _| {
                let n = count.get(ctx)?.expect("initialized session counter");
                Ok(Value::Int(n.fetch_add(1, Ordering::Relaxed) + 1))
            })),
        },
        ContextFunction {
            name: "ctx_session_immutable",
            args: vec![],
            result: "i64",
            volatility: Volatility::Immutable,
            strict: true,
            per_byte: 0,
            kernel: ContextKernel::Row(Box::new(move |ctx, _| {
                let n = read.get(ctx)?.expect("initialized session counter");
                Ok(Value::Int(n.load(Ordering::Relaxed)))
            })),
        },
    ]
}

/// zone_offset's kernel: the session zone's offset at each timestamptz argument.
fn zone_offsets(
    ctx: &mut HostContext<'_>,
    args: &[Vec<Value>],
    out: &mut Vec<Value>,
) -> Result<()> {
    for v in &args[0] {
        let micros = match v {
            Value::Timestamptz(us) => *us,
            _ => 0,
        };
        let off = ctx.time_zone_offset(micros)?;
        out.push(Value::Int(i64::from(off)));
    }
    Ok(())
}

/// One of the functions registered after the context functions, each naming an engine kernel
/// ([`engine_kernel_functions`]).
struct KernelFunction {
    name: &'static str,
    args: Vec<&'static str>,
    result: &'static str,
    kernel: &'static str,
    /// Declares every one of the kernel's facts (IMMUTABLE, traps, strict, no equality
    /// preservation), which a registration may restate but not change.
    restated: bool,
}

/// The functions naming engine kernels (extensibility.md §4.2.5), registered in this order after
/// the context functions: the integer kernels over ord64, ord16 and i64, three text kernels over
/// text, `ord_plus_restated`, int64_add restating the kernel's facts, and `magnitude`, float_abs over
/// the float family with a promoted result. Last is the binary scalar `ord_sum` beside the unary
/// aggregate of the same name (D10). `ord_plus`, `ord_minus`, `ord_quot` and
/// `ord16_plus` also back the operators `ord64 + ord64`, `ord64 - ord64`, `ord64 / ord64` and
/// `ord16 + ord16` ([`register`]).
fn engine_kernel_functions() -> Vec<KernelFunction> {
    let f = |name, args: &[&'static str], result, kernel| KernelFunction {
        name,
        args: args.to_vec(),
        result,
        kernel,
        restated: false,
    };
    let o64 = ["ord64", "ord64"];
    vec![
        f("ord_plus", &o64, "ord64", "int64_add"),
        f("ord_minus", &o64, "ord64", "int64_sub"),
        f("ord_quot", &o64, "ord64", "int64_div"),
        f("ord_negate", &["ord64"], "ord64", "int64_neg"),
        f("ord_magnitude", &["ord64"], "ord64", "int64_abs"),
        f("ord16_plus", &["ord16", "ord16"], "ord16", "int16_add"),
        f("i64_plus", &["i64", "i64"], "i64", "int64_add"),
        f("ord_from_sum", &["i64", "i64"], "ord64", "int64_add"),
        f("shout", &["text"], "text", "text_upper"),
        f("glue", &["text", "text"], "text", "text_concat"),
        f("clip", &["text"], "text", "text_btrim"),
        KernelFunction {
            restated: true,
            ..f("ord_plus_restated", &o64, "ord64", "int64_add")
        },
        // A family slot and a promoted result over a row kernel offered once its rows registered
        // through the public path (builtin-registration.md §7 step 6c item 3).
        f("magnitude", &["family:float"], "promoted", "float_abs"),
        f("ord_sum", &o64, "ord64", "int64_add"),
    ]
}

/// The aggregates naming engine aggregate kernels (builtin-registration.md §8 item 12 (a);
/// host-types.md §11.1), registered in this order after the engine-kernel functions: the built-in
/// sum, var_pop, count(*), count, min, array_agg and string_agg's kernels over ord64 and the
/// polymorphic pseudo-types.
fn engine_kernel_aggregates() -> Vec<KernelFunction> {
    let f = |name, args: &[&'static str], result, kernel| KernelFunction {
        name,
        args: args.to_vec(),
        result,
        kernel,
        restated: false,
    };
    vec![
        f("ksum", &["ord64"], "decimal", "int64_sum"),
        f("kspread", &["ord64"], "decimal", "integer_var_pop"),
        f("kcount", &[], "i64", "star_count"),
        f("kcount", &["any"], "i64", "any_count"),
        f("kmin", &["anyelement"], "anyelement", "any_min"),
        f("kgather", &["anyelement"], "anyarray", "any_array_agg"),
        f("kglue", &["text", "text"], "text", "text_string_agg"),
    ]
}

fn component_of(name: &str, args: &[&str]) -> String {
    format!("{COMPONENT_ID}/{name}({})", args.join(","))
}

/// Add the twenty types (two naming engine type codecs), their functions, `json_size`,
/// `jsonb_count`, `path_size`, `lower(icase)`, `mod(ord64, ord64)`, `twice(text)`, `widest` and `rung`, the
/// `i64`/`ord64`, `i64`/`step64` and `boolean`/`flag` casts, the implicit `label → text` cast, the
/// wide chain's and twin16's kernel casts, `ord64 + i64`, `ord64 <-> ord64`, `ord64 ^ ord64`, `ord64 ## ord64` (ord_near),
/// ord_heavy (declared cost 25), the six lane-kernel functions, the six aggregates, the nine
/// context functions, the fourteen engine-kernel functions, the seven engine-kernel aggregates
/// ([`engine_kernel_aggregates`]), the four operators, the thirteen
/// generic-signature functions ([`signature_functions`]), the nine call-notation functions
/// ([`notation_functions`]) and the five typed functions ([`typed_functions`]) to `b`, then the
/// kernels, prefix operators, aggregate extras, set functions ([`set_functions`]) and set kernels
/// ([`set_kernels`]), the eleven window functions ([`window_functions`]) and three window kernels
/// ([`window_kernels`]), the ordered-set aggregates and their kernel ([`register_ordered_set`]),
/// and last `band64` and its GiST opclass ([`register_band`]), all under the one component
/// [`COMPONENT_ID`]
/// ([`EnvironmentBuilder::component`]), so the overloads among them are ranked together, ambiguous
/// on a tie (builtin-registration.md D1).
pub fn register(b: EnvironmentBuilder) -> Result<EnvironmentBuilder> {
    b.component(COMPONENT_ID, register_all)
}

fn register_all(mut b: EnvironmentBuilder) -> Result<EnvironmentBuilder> {
    let ints = [
        ("ord16", HostIntClass::Int16),
        ("ord32", HostIntClass::Int32),
        ("ord64", HostIntClass::Int64),
    ];
    let bytes = [("hex3", 3usize), ("hex8", 8), ("hex16", 16)];
    let mut fs: Vec<Function> = Vec::new();
    let mut types = Vec::new();
    for (name, class) in ints {
        let t = HostType::new_int(
            name,
            COMPONENT_ID,
            class,
            move |text: &str| ord_input(name, text),
            ord_output,
        );
        let h = t.handle();
        types.push(t);
        fs.push(Function {
            name,
            args: vec!["i64"],
            result: name,
            kernel: Box::new(move |_ctx, args| Ok(h.int_value(int_arg(&args[0])))),
        });
        fs.push(Function {
            name: "ord_value",
            args: vec![name],
            result: "i64",
            kernel: Box::new(|_ctx, args| {
                Ok(Value::Int(args[0].as_host_int().unwrap_or_default()))
            }),
        });
    }
    let ord64 = types[2].handle();
    let agg_ord64 = ord64.clone();
    let mod_ord64 = ord64.clone();
    fs.push(Function {
        name: "ord_add",
        args: vec!["ord64", "i64"],
        result: "ord64",
        kernel: Box::new(move |_ctx, args| {
            let a = args[0].as_host_int().unwrap_or_default();
            match a.checked_add(int_arg(&args[1])) {
                Some(s) => Ok(ord64.int_value(s)),
                None => Err(EngineError::new(
                    SqlState::NumericValueOutOfRange,
                    "ord64 out of range",
                )),
            }
        }),
    });
    fs.push(Function {
        name: "ord_distance",
        args: vec!["ord64", "ord64"],
        result: "i64",
        kernel: Box::new(|_ctx, args| {
            let a = args[0].as_host_int().unwrap_or_default();
            let b = args[1].as_host_int().unwrap_or_default();
            match a.checked_sub(b).and_then(i64::checked_abs) {
                Some(d) => Ok(Value::Int(d)),
                None => Err(EngineError::new(
                    SqlState::NumericValueOutOfRange,
                    "ord_distance out of range",
                )),
            }
        }),
    });
    // ord_near(a, b): whether two ords are at most 1 apart. Bound to the operator `##`, which declares
    // itself its commutator and PostgreSQL's match selectivity (builtin-registration.md §3.3 items 5,
    // 6).
    fs.push(Function {
        name: "ord_near",
        args: vec!["ord64", "ord64"],
        result: "bool",
        kernel: Box::new(|_ctx, args| {
            let a = args[0].as_host_int().unwrap_or_default();
            let b = args[1].as_host_int().unwrap_or_default();
            let (lo, hi) = if a > b { (b, a) } else { (a, b) };
            Ok(Value::Bool((hi as u64).wrapping_sub(lo as u64) <= 1))
        }),
    });
    // ord_heavy(a): ord_value with a declared cost of 25 per call, which the estimator and the
    // conjunct order count (builtin-registration.md §3.3 item 5).
    fs.push(Function {
        name: "ord_heavy",
        args: vec!["ord64"],
        result: "i64",
        kernel: Box::new(|_ctx, args| Ok(Value::Int(args[0].as_host_int().unwrap_or_default()))),
    });
    for (name, n) in bytes {
        let t = HostType::new_bytes(
            name,
            COMPONENT_ID,
            n,
            move |text: &str| hex_input(name, n, text),
            hex_output,
        );
        let h = t.handle();
        types.push(t);
        fs.push(Function {
            name,
            args: vec!["bytea"],
            result: name,
            kernel: Box::new(move |_ctx, args| {
                Ok(h.value(match &args[0] {
                    Value::Bytea(b) => b.clone(),
                    _ => Vec::new(),
                }))
            }),
        });
        fs.push(Function {
            name: "hex_bytes",
            args: vec![name],
            result: "bytea",
            kernel: Box::new(|_ctx, args| {
                Ok(Value::Bytea(
                    args[0].host_body().unwrap_or_default().to_vec(),
                ))
            }),
        });
    }
    // icase and opaque are varbytes types of the two kinds of host-types.md §2.3: icase compares by
    // a custom key (its text with ASCII letters lowered), opaque is not comparable.
    let icase = HostType::new("icase", COMPONENT_ID, text_input, text_output).with_key(icase_key);
    let icase_handle = icase.handle();
    types.push(icase);
    types.push(HostType::new("opaque", COMPONENT_ID, text_input, text_output).not_comparable());
    // label is a varbytes type of PostgreSQL's string category S, not preferred, with an implicit
    // cast to text: it unifies with text and fills a built-in text slot as varchar does.
    types.push(HostType::new("label", COMPONENT_ID, text_input, text_output).with_category('S'));
    fs.push(Function {
        name: "label_text",
        args: vec!["label"],
        result: "text",
        kernel: Box::new(|_ctx, args| {
            Ok(Value::Text(
                String::from_utf8_lossy(args[0].host_body().unwrap_or_default()).into_owned(),
            ))
        }),
    });
    // bounded is varchar(n) as a host type (host-types.md §2.5): any text, whose typmod n
    // (1 … 1000) bounds its length in characters — an explicit cast truncates, a store raises 22001.
    types.push(
        HostType::new("bounded", COMPONENT_ID, text_input, text_output).with_typmod(
            bounded_typmod_in,
            paren_typmod_out,
            bounded_apply,
        ),
    );
    types.push(
        HostType::new("widths", COMPONENT_ID, text_input, text_output).with_typmod(
            widths_typmod_in,
            paren_typmod_out,
            bounded_apply,
        ),
    );
    // step64 is an int64 whose typmod n (1 … 1000000) rounds a value toward zero to a multiple of n
    // in every context.
    let step64 = HostType::new_int(
        "step64",
        COMPONENT_ID,
        HostIntClass::Int64,
        |text: &str| ord_input("step64", text),
        ord_output,
    )
    .with_int_typmod(step64_typmod_in, paren_typmod_out, step64_apply);
    let step64_handle = step64.handle();
    types.push(step64);
    fs.push(Function {
        name: "step64",
        args: vec!["i64"],
        result: "step64",
        kernel: Box::new(move |_ctx, args| Ok(step64_handle.int_value(int_arg(&args[0])))),
    });
    fs.push(Function {
        name: "step_value",
        args: vec!["step64"],
        result: "i64",
        kernel: Box::new(|_ctx, args| Ok(Value::Int(args[0].as_host_int().unwrap_or_default()))),
    });
    // flag is a host type of the bool class (layout-classes.md §13.7 7d): `yes` or `no`, stored,
    // keyed and indexed as a boolean is, but not boolean.
    let flag = HostType::new_bool("flag", COMPONENT_ID, flag_input, flag_output);
    let flag_handle = flag.handle();
    types.push(flag);
    fs.push(Function {
        name: "flag",
        args: vec!["bool"],
        result: "flag",
        kernel: Box::new(move |_ctx, args| Ok(flag_handle.bool_value(bool_arg(&args[0])))),
    });
    // tag and scaled are types whose class follows their typmod (layout-classes.md §13.7 7i): tag is
    // char(n) as a varbytes type whose use tag(n) stores in bytes(n), scaled an int64 whose use
    // scaled(p) stores in the narrowest integer class that holds p decimal digits.
    types.push(
        HostType::new("tag", COMPONENT_ID, tag_input, text_output)
            .with_typmod(tag_typmod_in, paren_typmod_out, tag_apply)
            .with_class_rule(|n| HostClass::Bytes(n as usize)),
    );
    types.push(
        HostType::new_int(
            "scaled",
            COMPONENT_ID,
            HostIntClass::Int64,
            |text: &str| ord_input("scaled", text),
            ord_output,
        )
        .with_int_typmod(scaled_typmod_in, paren_typmod_out, scaled_apply)
        .with_class_rule(scaled_class),
    );
    fs.push(Function {
        name: "flag_value",
        args: vec!["flag"],
        result: "bool",
        kernel: Box::new(|_ctx, args| Ok(Value::Bool(args[0].as_host_bool().unwrap_or_default()))),
    });
    // flag_from_int and ord_from_bool build their result in another class's form, so the engine's
    // 22000 applies (host-types.md §2.1).
    fs.push(Function {
        name: "flag_from_int",
        args: vec!["i64"],
        result: "flag",
        kernel: Box::new(|_ctx, args| Ok(Value::host_int("flag", int_arg(&args[0])))),
    });
    fs.push(Function {
        name: "ord_from_bool",
        args: vec!["bool"],
        result: "ord64",
        kernel: Box::new(|_ctx, args| Ok(Value::host_bool("ord64", bool_arg(&args[0])))),
    });
    // wide16, wide32 and wide64 are a widening chain of the integer classes, joined by implicit
    // kernel casts with graded coercion costs (below).
    for (name, class) in [
        ("wide16", HostIntClass::Int16),
        ("wide32", HostIntClass::Int32),
        ("wide64", HostIntClass::Int64),
    ] {
        types.push(HostType::new_int(
            name,
            COMPONENT_ID,
            class,
            move |text: &str| ord_input(name, text),
            ord_output,
        ));
    }
    // isodate and rawbytes name engine type codecs (builtin-registration.md §3.6 item 1): isodate is
    // an int32 type whose input and output are date's (date_io), rawbytes a varbytes type whose input
    // and output are bytea's (bytea_io). Neither is date or bytea: each has its own name, no function
    // and no cast but the I/O casts to text.
    types.push(HostType::new_codec("isodate", COMPONENT_ID, "date_io"));
    types.push(
        HostType::new_codec("rawbytes", COMPONENT_ID, "bytea_io").with_typmod(
            |mods| {
                one_modifier(
                    mods,
                    1,
                    1000,
                    "length for type rawbytes must be between 1 and 1000",
                )
            },
            paren_typmod_out,
            rawbytes_apply,
        ),
    );
    // A text reader over the same codec exercises folding, quoting and integer rendering.
    types.push(
        HostType::new_codec("shape", COMPONENT_ID, "bytea_io").with_text_typmod(
            |mods| {
                if !matches!(mods.len(), 1 | 2 | 4) {
                    return Err(EngineError::new(
                        SqlState::SyntaxError,
                        "invalid number of type modifiers for type shape",
                    ));
                }
                if mods == ["point", "-12"]
                    || mods == ["point", "-9223372036854775808"]
                    || mods == ["123"]
                    || mods == ["1", "Case"]
                    || mods == ["point", "-12", "Case", "axis"]
                {
                    Ok(2)
                } else {
                    Err(EngineError::new(
                        SqlState::InvalidParameterValue,
                        "invalid type modifier for type shape",
                    ))
                }
            },
            |_| "(point,-12)".to_string(),
            rawbytes_apply,
        ),
    );
    // isots and isotstz name the codecs with a typmod and a session input (builtin-registration.md
    // §7 step 6c item 6c): isots is an int64 type whose input, output and precision typmod are
    // timestamp's (timestamp_io), isotstz one whose are timestamptz's (timestamptz_io): its input
    // reads an offset-less text in the session zone, and it renders in the session zone.
    types.push(HostType::new_codec("isots", COMPONENT_ID, "timestamp_io"));
    types.push(HostType::new_codec(
        "isotstz",
        COMPONENT_ID,
        "timestamptz_io",
    ));
    // ticks is an int64 count of seconds whose typmod u (1 … 86400) is a unit (host-types.md §2.5):
    // typmod_apply cuts a value toward zero to a multiple of u, and its typmod input reads a count of
    // units, so '5'::ticks(60) is 300s where the input and typmod_apply would make it 0s — as
    // PostgreSQL's interval reads '5' under HOUR.
    types.push(
        HostType::new_int(
            "ticks",
            COMPONENT_ID,
            HostIntClass::Int64,
            |text: &str| ticks_input("ticks", text),
            |v: i64| format!("{v}s"),
        )
        .with_int_typmod(ticks_typmod_in, paren_typmod_out, |v, u, _| {
            Ok(v - v % i64::from(u))
        })
        .with_int_typmod_input(ticks_typmod_input),
    );
    // zstamp is an int64 count of seconds since 1970-01-01 00:00:00 UTC whose input reads the
    // session (host-types.md §5.1): `N` is that instant, `N local` a wall clock of N seconds in the
    // session time zone, `now` the transaction clock (to the second) and `N coll` N after reading the
    // input collation. Its output, `@N`, is pure.
    types.push(
        HostType::new_int(
            "zstamp",
            COMPONENT_ID,
            HostIntClass::Int64,
            |text: &str| ticks_input("zstamp", text),
            |v: i64| format!("@{v}"),
        )
        .with_int_session_input(zstamp_input),
    );
    // Host types of the float, decimal, interval and jsonb classes (builtin-registration.md §7 step
    // 6c item 6d): celsius is a float64 type with its own input and output (a decimal number with an
    // optional C suffix, rendered with one), kelvin a float32 type naming float32_io, money2 a
    // decimal type naming decimal_io (and so its (p,s) typmod), lapse an interval type naming
    // interval_io (and so its precision typmod), doc a jsonb type naming jsonb_io, and tod an int64
    // type naming time_io, whose stored range (0 … 24:00:00) a decoded value must meet (XX001). None
    // is the built-in type of its class: each has its own name, no function and no cast but the I/O
    // casts to text.
    types.push(HostType::new_float(
        "celsius",
        COMPONENT_ID,
        HostFloatClass::Float64,
        celsius_input,
        |v: f64| format!("{v}C"),
    ));
    types.push(HostType::new_codec("kelvin", COMPONENT_ID, "float32_io"));
    types.push(HostType::new_codec("money2", COMPONENT_ID, "decimal_io"));
    types.push(HostType::new_codec("lapse", COMPONENT_ID, "interval_io"));
    types.push(HostType::new_codec("doc", COMPONENT_ID, "jsonb_io"));
    types.push(HostType::new_codec("tod", COMPONENT_ID, "time_io"));
    // twin16 casts implicitly to two built-in integer types, i32 and i64, at one cost (below).
    types.push(HostType::new_int(
        "twin16",
        COMPONENT_ID,
        HostIntClass::Int16,
        |text: &str| ord_input("twin16", text),
        ord_output,
    ));
    // widest and rung grade the wide16 → wide32 → wide64 chain's coercion costs (host-types.md
    // §6.2, builtin-registration.md D9): each names the overload it ran.
    for w in ["wide32", "wide64"] {
        fs.push(Function {
            name: "widest",
            args: vec![w],
            result: "text",
            kernel: Box::new(move |_ctx, _args| Ok(Value::Text(w.to_string()))),
        });
    }
    for (x, y) in [("wide32", "wide64"), ("wide64", "wide32")] {
        let label = format!("{x},{y}");
        fs.push(Function {
            name: "rung",
            args: vec![x, y],
            result: "text",
            kernel: Box::new(move |_ctx, _args| Ok(Value::Text(label.clone()))),
        });
    }
    // json_size, jsonb_count and path_size take the json types (host-types.md §2.2, §11.1): any
    // preloaded type may be a host function's parameter.
    fs.push(Function {
        name: "json_size",
        args: vec!["json"],
        result: "i64",
        // A json value's text, as stored.
        kernel: Box::new(|_ctx, args| Ok(Value::Int(text_len(&args[0])))),
    });
    fs.push(Function {
        name: "jsonb_count",
        args: vec!["jsonb"],
        result: "i64",
        kernel: Box::new(|_ctx, args| {
            let n = match &args[0] {
                Value::Jsonb(crate::json::JsonNode::Object(members)) => members.len(),
                Value::Jsonb(crate::json::JsonNode::Array(elems)) => elems.len(),
                _ => 0,
            };
            Ok(Value::Int(i64::try_from(n).unwrap_or(i64::MAX)))
        }),
    });
    fs.push(Function {
        name: "path_size",
        args: vec!["jsonpath"],
        result: "i64",
        // A jsonpath value's canonical text.
        kernel: Box::new(|_ctx, args| Ok(Value::Int(text_len(&args[0])))),
    });
    // lower(icase) → icase and mod(ord64, ord64) → ord64 overload names a dedicated resolver owns
    // (lower/upper's, and mod's among hand_resolved_functions): each is called once the resolver
    // declines the call (extensibility.md §4.2 "A name a dedicated resolver owns").
    fs.push(Function {
        name: "lower",
        args: vec!["icase"],
        result: "icase",
        kernel: Box::new(move |_ctx, args| {
            Ok(icase_handle.value(icase_key(args[0].host_body().unwrap_or_default())))
        }),
    });
    fs.push(Function {
        name: "mod",
        args: vec!["ord64", "ord64"],
        result: "ord64",
        kernel: Box::new(move |_ctx, args| {
            let a = args[0].as_host_int().unwrap_or_default();
            let b = args[1].as_host_int().unwrap_or_default();
            match b {
                0 => Err(EngineError::new(
                    SqlState::DivisionByZero,
                    "division by zero",
                )),
                -1 => Ok(mod_ord64.int_value(0)),
                _ => Ok(mod_ord64.int_value(a % b)),
            }
        }),
    });
    // twice(text) → text: the text written twice, a host function with a collatable result, so the
    // call carries its argument's collation (collation.md §1 "Function results").
    fs.push(Function {
        name: "twice",
        args: vec!["text"],
        result: "text",
        kernel: Box::new(|_ctx, args| {
            let t = match &args[0] {
                Value::Text(t) => t.as_str(),
                _ => "",
            };
            Ok(Value::Text(format!("{t}{t}")))
        }),
    });
    let (agg_hex8, agg_label) = (types[4].handle(), types[8].handle());
    let (prefix_ord64, prefix_hex8) = (types[2].handle(), types[4].handle());
    for t in types {
        b = b.register_type(t)?;
    }
    for f in fs {
        let id = component_of(f.name, &f.args);
        let mut hf = HostFunction::new(f.name, f.args, f.result, f.kernel)
            .volatility(Volatility::Immutable)
            .component_id(id);
        match f.name {
            // Reads the integer an ord value carries: it cannot fail, and equal ords give equal
            // integers. It backs the explicit ord64 → i64 cast, which takes the same facts.
            "ord_value" => hf = hf.traps(false).preserves_equality(true),
            // Reads a flag's boolean: it cannot fail. It preserves equality too, but declares only
            // traps = false — an under-claim, still true — so the corpus shows a function that moves
            // into a plain body and not into a grouped or DISTINCT one (planner.md §3.2).
            "flag_value" => hf = hf.traps(false),
            "ord_heavy" => hf = hf.cost(25),
            // step_value, as total as ord_value, declares neither: a call of it never moves.
            _ => {}
        }
        b = b.register_function(hf)?;
    }
    b = b.register_cast(HostCast::new(
        "i64",
        "ord64",
        "ord64",
        CastContext::Assignment,
    ))?;
    b = b.register_cast(HostCast::new(
        "ord64",
        "i64",
        "ord_value",
        CastContext::Explicit,
    ))?;
    b = b.register_cast(HostCast::new(
        "label",
        "text",
        "label_text",
        CastContext::Implicit,
    ))?;
    for op in [
        HostOperator::new("+", "ord_add", "ord64", "i64"),
        // The distance commutes with itself.
        HostOperator::new("<->", "ord_distance", "ord64", "ord64").commutator("<->"),
        // `^` is ranked on its own rung (tighter than `* / %`) but has no built-in meaning; binding
        // it lets the corpus witness that rung.
        HostOperator::new("^", "ord_distance", "ord64", "ord64"),
        // `##` (at most 1 apart) commutes with itself and estimates as PostgreSQL's match class.
        HostOperator::new("##", "ord_near", "ord64", "ord64")
            .commutator("##")
            .selectivity(Selectivity::Match),
    ] {
        b = b.register_operator(op)?;
    }
    for c in [
        HostCast::new("i64", "step64", "step64", CastContext::Assignment),
        HostCast::new("step64", "i64", "step_value", CastContext::Explicit),
        HostCast::new("bool", "flag", "flag", CastContext::Assignment),
        HostCast::new("flag", "bool", "flag_value", CastContext::Explicit),
        // The wide chain: implicit casts computed directly by the integer conversion kernels,
        // graded by their coercion costs as jed's integer widenings are (1 a step, 2 two steps),
        // and a narrowing assignment cast back (builtin-registration.md §3.5 items 2–3).
        HostCast::engine_kernel("wide16", "wide32", "int16_to_int32", CastContext::Implicit)
            .cost(1),
        HostCast::engine_kernel("wide32", "wide64", "int32_to_int64", CastContext::Implicit)
            .cost(1),
        HostCast::engine_kernel("wide16", "wide64", "int16_to_int64", CastContext::Implicit)
            .cost(2),
        HostCast::engine_kernel(
            "wide64",
            "wide16",
            "int64_to_int16",
            CastContext::Assignment,
        ),
        // twin16 reaches i32 and i64 at the default cost each: a call with one overload per integer
        // type (abs) ties, as PostgreSQL's abs(int4) and abs(int8) would (host-types.md §11.1).
        HostCast::engine_kernel("twin16", "i32", "int16_to_int32", CastContext::Implicit),
        HostCast::engine_kernel("twin16", "i64", "int16_to_int64", CastContext::Implicit),
    ] {
        b = b.register_cast(c)?;
    }
    for f in lane_functions() {
        let id = component_of(f.name, &f.args);
        let hf = HostFunction::lanes(f.name, f.args, f.result, f.kernel)
            .volatility(Volatility::Immutable)
            .component_id(id);
        b = b.register_function(hf)?;
    }
    for a in aggregates(agg_ord64, agg_hex8, agg_label) {
        b = b.register_aggregate(a)?;
    }
    for f in context_functions() {
        let id = component_of(f.name, &f.args);
        let hf = match f.kernel {
            ContextKernel::Row(k) => HostFunction::new(f.name, f.args, f.result, k),
            ContextKernel::Batch(k) => HostFunction::batched(f.name, f.args, f.result, k),
            ContextKernel::Lane(k) => HostFunction::lanes(f.name, f.args, f.result, k),
        };
        b = b.register_function(
            hf.volatility(f.volatility)
                .strict(f.strict)
                .size_cost(f.per_byte)
                .component_id(id),
        )?;
    }
    for f in engine_kernel_functions() {
        let id = component_of(f.name, &f.args);
        let mut hf =
            HostFunction::engine_kernel(f.name, f.args, f.result, f.kernel).component_id(id);
        if f.restated {
            hf = hf
                .volatility(Volatility::Immutable)
                .traps(true)
                .strict(true)
                .preserves_equality(false);
        }
        b = b.register_function(hf)?;
    }
    for a in engine_kernel_aggregates() {
        let id = component_of(a.name, &a.args);
        b = b.register_aggregate(
            HostAggregate::engine_kernel(a.name, a.args, a.result, a.kernel).component_id(id),
        )?;
    }
    for op in [
        HostOperator::new("+", "ord_plus", "ord64", "ord64").commutator("+"),
        HostOperator::new("-", "ord_minus", "ord64", "ord64"),
        HostOperator::new("/", "ord_quot", "ord64", "ord64"),
        HostOperator::new("+", "ord16_plus", "ord16", "ord16").commutator("+"),
    ] {
        b = b.register_operator(op)?;
    }
    for f in signature_functions() {
        let id = component_of(f.name, &f.args);
        b = b.register_function(
            HostFunction::new(f.name, f.args, f.result, f.kernel)
                .volatility(Volatility::Immutable)
                .component_id(id),
        )?;
    }
    for f in notation_functions() {
        b = b.register_function(f)?;
    }
    for f in typed_functions() {
        b = b.register_function(f)?;
    }
    for k in kernels() {
        b = b.register_kernel(k)?;
    }
    b = register_prefix(b, prefix_ord64, prefix_hex8)?;
    b = register_aggregate_extras(b)?;
    for f in set_functions() {
        b = b.register_function(f)?;
    }
    for k in set_kernels() {
        b = b.register_kernel(k)?;
    }
    for f in window_functions() {
        b = b.register_function(f)?;
    }
    for k in window_kernels() {
        b = b.register_kernel(k)?;
    }
    b = register_ordered_set(b)?;
    b = register_band(b)?;
    register_wordset(b)
}

/// A `wordset` body's words: its comma-separated parts, empty parts dropped.
fn words_of(body: &[u8]) -> Vec<Vec<u8>> {
    body.split(|&c| c == b',')
        .filter(|w| !w.is_empty())
        .map(<[u8]>::to_vec)
        .collect()
}

fn probe_words(q: &Value) -> impl Iterator<Item = &[u8]> {
    let Value::Array(a) = q else { unreachable!() };
    a.elements.iter().filter_map(|word| match word {
        Value::Text(s) if !s.is_empty() => Some(s.as_bytes()),
        _ => None,
    })
}

/// `wordset` is a varbytes type whose value is a set of words, written comma-separated
/// (`'red,blue'`), with a GIN operator class of its own (builtin-registration.md §7 step 7e):
/// `a @> b` holds when every word of b is in a, `a && b` when they share a word, and `wordset_ops`
/// indexes each word as a term. The body is the text as written (no canonical order), so two
/// spellings of one set are distinct values.
fn register_wordset(mut b: EnvironmentBuilder) -> Result<EnvironmentBuilder> {
    b = b.register_type(HostType::new(
        "wordset",
        COMPONENT_ID,
        text_input,
        text_output,
    ))?;
    let words = |v: &Value| words_of(v.host_body().unwrap_or_default());
    b = b.register_function(
        HostFunction::new(
            "wordset_contains",
            vec!["wordset", "wordset"],
            "boolean",
            Box::new(move |_ctx, args| {
                let a = words(&args[0]);
                Ok(Value::Bool(words(&args[1]).iter().all(|w| a.contains(w))))
            }),
        )
        .volatility(Volatility::Immutable)
        .component_id(component_of("wordset_contains", &["wordset", "wordset"])),
    )?;
    b = b.register_operator(HostOperator::new(
        "@>",
        "wordset_contains",
        "wordset",
        "wordset",
    ))?;
    // The latter two operators share the overlap strategy on non-NULL inputs
    // but need ordinary evaluation for NULLs or volatile calls.
    for (symbol, name, strict, volatility) in [
        ("&&", "wordset_overlaps", true, Volatility::Immutable),
        ("&#", "wordset_or_null", false, Volatility::Immutable),
        ("&%", "wordset_volatile", true, Volatility::Volatile),
    ] {
        b = b.register_function(
            HostFunction::new(
                name,
                vec!["wordset", "wordset"],
                "boolean",
                Box::new(move |_ctx, args| {
                    if matches!(args[0], Value::Null) || matches!(args[1], Value::Null) {
                        return Ok(Value::Bool(true));
                    }
                    let a = words(&args[0]);
                    Ok(Value::Bool(words(&args[1]).iter().any(|w| a.contains(w))))
                }),
            )
            .strict(strict)
            .volatility(volatility)
            .component_id(component_of(name, &["wordset", "wordset"])),
        )?;
        b = b.register_operator(
            HostOperator::new(symbol, name, "wordset", "wordset").commutator(symbol),
        )?;
    }
    // The same fixed arrays serve ordinary calls, both operator orders and GIN.
    for (name, signature, index) in [
        ("wordset_any", ["wordset", "text[]"], 0),
        ("wordset_any_rev", ["text[]", "wordset"], 1),
    ] {
        b = b.register_function(
            HostFunction::new(
                name,
                signature.to_vec(),
                "boolean",
                Box::new(move |_ctx, args| {
                    let keys = words(&args[index]);
                    Ok(Value::Bool(
                        probe_words(&args[1 - index]).any(|p| keys.iter().any(|k| k == p)),
                    ))
                }),
            )
            .volatility(Volatility::Immutable)
            .component_id(component_of(name, &signature)),
        )?;
    }
    b = b.register_operator(HostOperator::new("?|", "wordset_any", "wordset", "text[]"))?;
    b = b.register_operator(
        HostOperator::new("|?", "wordset_any_rev", "text[]", "wordset").commutator("?|"),
    )?;
    let tokens = move |v: &Value| {
        words(v)
            .into_iter()
            .map(|w| Value::Text(String::from_utf8(w).expect("wordset text")))
    };
    b = b.register_function(
        HostFunction::new(
            "wordset_words",
            vec!["wordset"],
            "text[]",
            Box::new(move |_ctx, args| {
                Ok(Value::Array(crate::ArrayVal::one_dim(
                    tokens(&args[0]).collect(),
                )))
            }),
        )
        .volatility(Volatility::Immutable)
        .component_id(component_of("wordset_words", &["wordset"])),
    )?;
    b = b.register_operator(HostOperator::prefix("%%", "wordset_words", "wordset"))?;
    b = b.register_function(
        HostFunction::new(
            "wordset_matrix",
            vec!["wordset"],
            "text[]",
            Box::new(move |_ctx, args| {
                let mut words = tokens(&args[0]).peekable();
                let n = words.len();
                let mut elements = Vec::with_capacity(2 * n);
                while let Some(word) = words.next() {
                    elements.push(word);
                    elements.push(words.peek().cloned().unwrap_or(Value::Null));
                }
                let (dims, lbs) = if n == 0 {
                    (vec![], vec![])
                } else {
                    (vec![n, 2], vec![0, -1])
                };
                Ok(Value::Array(crate::ArrayVal::try_new(dims, lbs, elements)?))
            }),
        )
        .volatility(Volatility::Immutable)
        .component_id(component_of("wordset_matrix", &["wordset"])),
    )?;
    b.register_gin_opclass(
        "wordset",
        crate::HostGinOpclass {
            name: "wordset_ops".to_string(),
            operators: vec![
                crate::HostGistOperator {
                    symbol: "@>".to_string(),
                    right: "wordset".to_string(),
                },
                crate::HostGistOperator {
                    symbol: "&&".to_string(),
                    right: "wordset".to_string(),
                },
                crate::HostGistOperator {
                    symbol: "&#".to_string(),
                    right: "wordset".to_string(),
                },
                crate::HostGistOperator {
                    symbol: "&%".to_string(),
                    right: "wordset".to_string(),
                },
                crate::HostGistOperator {
                    symbol: "?|".to_string(),
                    right: "text[]".to_string(),
                },
            ],
            extract_value: Some(std::sync::Arc::new(words_of)),
            extract_query: Some(std::sync::Arc::new(|symbol: &str, q: &Value| {
                if symbol == "?|" {
                    return (
                        probe_words(q).map(<[u8]>::to_vec).collect(),
                        crate::GinSearchMode::Any,
                    );
                }
                let terms = words_of(q.host_body().unwrap_or_default());
                if symbol == "@>" {
                    (terms, crate::GinSearchMode::All)
                } else {
                    (terms, crate::GinSearchMode::Any)
                }
            })),
            component_id: String::new(),
            version: 0,
        },
    )
}

/// `floor(v / 10)`: monotonic, so a `[min, max]` bound holds every band between its ends'.
fn band_of(v: i64) -> i64 {
    v.div_euclid(10)
}

/// Decode an int64 key image (big-endian, sign bit flipped) back to its value.
fn band_key(k: &[u8]) -> i64 {
    let mut b = [0u8; 8];
    b.copy_from_slice(&k[..8]);
    (u64::from_be_bytes(b) ^ (1 << 63)) as i64
}

fn band_in(lo: i64, hi: i64, q: &Value) -> bool {
    let range = band_of(lo)..=band_of(hi);
    let member = |v: &Value| matches!(v, Value::Int(n) if range.contains(n));
    match q {
        Value::Array(a) => a.elements.iter().any(member),
        _ => member(q),
    }
}

/// Register `band64`, an int64-class type (`#n`, as ord64) with a GiST operator class of its own
/// (builtin-registration.md §7 step 7c), last: `v ~= q` holds when v lies in band q,
/// `floor(v / 10) = q`, and `band_ops` bounds a subtree by the `[min, max]` of its values, whose
/// routines read the class's key bytes (big-endian, sign bit flipped); it also lists the type's `=`
/// (§7 step 7d). Then `band_has(band64, i64)`,
/// `band64(i64)`, the assignment cast `i64 → band64`, the operator `band64 ~= i64` and the opclass.
fn register_band(mut b: EnvironmentBuilder) -> Result<EnvironmentBuilder> {
    let band64 = HostType::new_int(
        "band64",
        COMPONENT_ID,
        HostIntClass::Int64,
        |text: &str| ord_input("band64", text),
        ord_output,
    );
    let h = band64.handle();
    b = b.register_type(band64)?;
    for rhs in ["i64", "i64[]"] {
        b = b.register_function(
            HostFunction::new(
                "band_has",
                vec!["band64", rhs],
                "boolean",
                Box::new(|_ctx, args| {
                    let v = args[0].as_host_int().unwrap_or_default();
                    Ok(Value::Bool(band_in(v, v, &args[1])))
                }),
            )
            .volatility(Volatility::Immutable)
            .component_id(component_of("band_has", &["band64", rhs])),
        )?;
    }
    b = b.register_function(
        HostFunction::new(
            "band64",
            vec!["i64"],
            "band64",
            Box::new(move |_ctx, args| Ok(h.int_value(int_arg(&args[0])))),
        )
        .volatility(Volatility::Immutable)
        .component_id(component_of("band64", &["i64"])),
    )?;
    b = b.register_cast(HostCast::new(
        "i64",
        "band64",
        "band64",
        CastContext::Assignment,
    ))?;
    for symbol in ["~=", "~", "~~"] {
        b = b.register_operator(HostOperator::new(symbol, "band_has", "band64", "i64"))?;
    }
    b = b.register_operator(HostOperator::new("~=", "band_has", "band64", "i64[]"))?;
    // A NULL-accepting strategy and a volatile commuted call exercise probe eligibility.
    b = b.register_function(
        HostFunction::new(
            "band_or_null",
            vec!["band64", "i64"],
            "boolean",
            Box::new(|_ctx, args| {
                if matches!(args[0], Value::Null) || matches!(args[1], Value::Null) {
                    return Ok(Value::Bool(true));
                }
                let v = args[0].as_host_int().unwrap_or_default();
                Ok(Value::Bool(band_of(v) == int_arg(&args[1])))
            }),
        )
        .strict(false)
        .volatility(Volatility::Immutable)
        .component_id(component_of("band_or_null", &["band64", "i64"])),
    )?;
    b = b.register_operator(HostOperator::new("~#", "band_or_null", "band64", "i64"))?;
    b = b.register_function(
        HostFunction::new(
            "band_volatile",
            vec!["i64", "band64"],
            "boolean",
            Box::new(|_ctx, args| {
                let v = args[1].as_host_int().unwrap_or_default();
                Ok(Value::Bool(band_of(v) == int_arg(&args[0])))
            }),
        )
        .volatility(Volatility::Volatile)
        .component_id(component_of("band_volatile", &["i64", "band64"])),
    )?;
    b = b.register_operator(
        HostOperator::new("~%", "band_volatile", "i64", "band64").commutator("~="),
    )?;
    let lt_args = ["band64", "band64"];
    b = b.register_function(
        HostFunction::engine_kernel("band_lt", lt_args.to_vec(), "boolean", "integer_lt")
            .component_id(component_of("band_lt", &lt_args)),
    )?;
    let near_args = ["band64", "band64", "f64"];
    b = b.register_function(
        HostFunction::new(
            "band_near",
            near_args.to_vec(),
            "boolean",
            Box::new(|_, args| {
                let a = args[0].as_host_int().unwrap() as f64;
                let b = args[1].as_host_int().unwrap() as f64;
                let Value::Float64(r) = args[2] else {
                    unreachable!("band_near scalar requires f64")
                };
                Ok(Value::Bool((a - b).abs() <= r))
            }),
        )
        .volatility(Volatility::Immutable)
        .traps(false)
        .component_id(component_of("band_near", &near_args)),
    )?;
    let mut ordering = Vec::new();
    for (symbol, function, nullable) in [
        ("<^>", "band_distance", false),
        ("<#>", "band_nullable_distance", true),
    ] {
        b = b.register_function(
            HostFunction::new(
                function,
                lt_args.to_vec(),
                "f64",
                Box::new(move |_, args| {
                    let a = args[0].as_host_int().unwrap();
                    let b = args[1].as_host_int().unwrap();
                    if nullable && (a == 0 || b == 0) {
                        return Ok(Value::Null);
                    }
                    Ok(Value::Float64((a as f64 - b as f64).abs()))
                }),
            )
            .volatility(Volatility::Immutable)
            .traps(false)
            .component_id(component_of(function, &lt_args)),
        )?;
        b = b.register_operator(
            HostOperator::new(symbol, function, "band64", "band64").commutator(symbol),
        )?;
        ordering.push(crate::HostGistOrder {
            symbol: symbol.into(),
            right: "band64".into(),
            prepare: std::sync::Arc::new(|q| {
                let q = q.as_host_int().unwrap() as f64;
                Some(Box::new(move |bound| {
                    let lo = band_key(&bound[..8]) as f64;
                    let hi = band_key(&bound[8..]) as f64;
                    (lo - q).max(q - hi).max(0.0)
                }))
            }),
        });
    }
    b = b.register_gist_opclass(
        "band64",
        crate::HostGistOpclass {
            predicate_bounds: vec![
                crate::HostGistPredicate {
                    name: "band_near".into(),
                    args: near_args.map(String::from).to_vec(),
                    indexed_args: vec![0, 1],
                    prepare: std::sync::Arc::new(|_, args| {
                        let q = args[0].as_host_int().unwrap() as f64;
                        let Value::Float64(r) = args[1] else {
                            unreachable!("band_near probe requires f64")
                        };
                        // Deliberately lossy by one unit to exercise the exact recheck.
                        Some(Box::new(move |bound| {
                            band_key(&bound[..8]) as f64 - q <= r + 1.0
                                && q - band_key(&bound[8..]) as f64 <= r + 1.0
                        }))
                    }),
                },
                crate::HostGistPredicate {
                    name: "band_lt".into(),
                    args: lt_args.map(String::from).to_vec(),
                    indexed_args: vec![0],
                    prepare: std::sync::Arc::new(|_, args| {
                        let q = args[0].as_host_int().unwrap();
                        Some(Box::new(move |bound| band_key(&bound[..8]) < q))
                    }),
                },
            ],
            ordering,
            name: "band_ops".to_string(),
            // `=` is the type's own equality (builtin-registration.md §7 step 7d), so `b = q` and
            // EXCLUDE … (b WITH =) take the opclass.
            operators: vec![
                crate::HostGistOperator {
                    symbol: "~=".to_string(),
                    right: "i64".to_string(),
                },
                crate::HostGistOperator {
                    symbol: "~=".to_string(),
                    right: "i64[]".to_string(),
                },
                crate::HostGistOperator {
                    symbol: "~".to_string(),
                    right: "i64".to_string(),
                },
                crate::HostGistOperator {
                    symbol: "~~".to_string(),
                    right: "i64".to_string(),
                },
                crate::HostGistOperator {
                    symbol: "~#".to_string(),
                    right: "i64".to_string(),
                },
                crate::HostGistOperator {
                    symbol: "=".to_string(),
                    right: "band64".to_string(),
                },
            ],
            // A leaf's bound is [v, v]: its key twice.
            leaf_key: Some(std::sync::Arc::new(|key: &[u8]| [key, key].concat())),
            union: Some(std::sync::Arc::new(|a: &[u8], c: &[u8]| {
                let lo = (&a[..8]).min(&c[..8]);
                let hi = (&a[8..]).max(&c[8..]);
                [lo, hi].concat()
            })),
            canonical_union: true,
            consistent: Some(std::sync::Arc::new(
                |bound: &[u8], symbol: &str, q: &Value| {
                    if symbol == "=" {
                        let v = q.as_host_int().unwrap_or_default();
                        return band_key(&bound[..8]) <= v && v <= band_key(&bound[8..]);
                    }
                    band_in(band_key(&bound[..8]), band_key(&bound[8..]), q)
                },
            )),
            component_id: String::new(),
            version: 0,
        },
    )?;
    // The additional class uses a tagged leaf and admits every child.
    // Ordering with unknown bounds exercises exhaustive exact rechecks.
    b.register_named_gist_opclass(
        "band64",
        crate::HostGistOpclass {
            predicate_bounds: Vec::new(),
            ordering: vec![crate::HostGistOrder {
                symbol: "<^>".into(),
                right: "band64".into(),
                prepare: std::sync::Arc::new(|_| None),
            }],
            name: "band_eq_ops".to_string(),
            operators: vec![crate::HostGistOperator {
                symbol: "=".to_string(),
                right: "band64".to_string(),
            }],
            leaf_key: Some(std::sync::Arc::new(|key| [&[1][..], key].concat())),
            union: Some(std::sync::Arc::new(|_, _| vec![0])),
            canonical_union: false,
            consistent: Some(std::sync::Arc::new(|bound, _, q| {
                bound == [0]
                    || (bound.len() == 9
                        && bound[0] == 1
                        && q.as_host_int() == Some(band_key(&bound[1..])))
            })),
            component_id: String::new(),
            version: 0,
        },
    )
}

/// Register the ordered-set aggregates (builtin-registration.md §3.4 item 4; extensibility.md
/// §4.2.11), after [`window_kernels`], in this order, all immutable with their component
/// identities:
///
/// - `sorted_first(ORDER BY anyelement) → anyelement`, strict, no initial state: the first non-NULL
///   value in the WITHIN GROUP order (its step keeps the state);
/// - `pct_disc(f64 ORDER BY i64) → i64`, state `i64[]` (initial `{}`), strict, keeps_inputs: the
///   step appends each value; the final is percentile_disc over the collected values — NULL for
///   none, 22003 "percentile value p is not between 0 and 1" outside [0, 1], else the value at
///   max(ceil(p·N), 1) − 1;
/// - `ordered_join(text ORDER BY text) → text`, state `text[]` (initial `{}`), strict,
///   keeps_inputs: the values joined by the direct argument, NULL for none;
/// - `key_pairs(ORDER BY i64, text) → text`, state `text` (initial the empty string), non-strict:
///   "x:s" per row, joined by ",", a NULL written NULL;
/// - `hypo_rank(i64 ORDER BY i64) → i64`, hypothetical, state `i64[]` (initial `{}`), strict,
///   keeps_inputs: 1 + the number of collected values less than the direct argument (rank's
///   hypothetical row under an ascending order);
///
/// then the kernel `sum_mark3(i64, i64, i64) → i64`, immutable, non-strict: $1 + $2 +
/// coalesce($3, 1000) (NULL when $1 or $2 is NULL; 22003 past i64), a FINALFUNC_EXTRA final for
/// CREATE AGGREGATE.
fn register_ordered_set(mut b: EnvironmentBuilder) -> Result<EnvironmentBuilder> {
    let osa = |name: &str,
               direct: Vec<&str>,
               aggregated: Vec<&str>,
               state: &str,
               result: &str,
               step: crate::HostAggregateStep| {
        let all: Vec<&str> = direct.iter().chain(aggregated.iter()).copied().collect();
        let id = component_of(name, &all);
        HostAggregate::ordered_set(name, direct, aggregated, state, result, step)
            .volatility(Volatility::Immutable)
            .component_id(id)
    };
    let elements = |v: &Value| -> Vec<Value> {
        match v {
            Value::Array(a) => a.elements.clone(),
            _ => Vec::new(),
        }
    };
    let append_to = move || -> crate::HostAggregateStep {
        Box::new(move |_ctx, state, args| {
            let mut out = elements(state);
            out.push(args[0].clone());
            Ok(Value::Array(crate::ArrayVal::one_dim(out)))
        })
    };
    let empty = || Value::Array(crate::ArrayVal::one_dim(Vec::new()));
    let aggs = vec![
        osa(
            "sorted_first",
            vec![],
            vec!["anyelement"],
            "anyelement",
            "anyelement",
            Box::new(|_ctx, state, _args| Ok(state.clone())),
        ),
        osa(
            "pct_disc",
            vec!["f64"],
            vec!["i64"],
            "i64[]",
            "i64",
            append_to(),
        )
        .initial(empty())
        .keeps_inputs()
        .ordered_set_final(Box::new(move |_ctx, state, direct| {
            let p = match direct[0] {
                Value::Float64(p) => p,
                _ => 0.0,
            };
            if !(0.0..=1.0).contains(&p) {
                return Err(EngineError::new(
                    SqlState::NumericValueOutOfRange,
                    format!("percentile value {p} is not between 0 and 1"),
                ));
            }
            let vals = elements(state);
            if vals.is_empty() {
                return Ok(Value::Null);
            }
            let i = ((p * vals.len() as f64).ceil() as usize).max(1) - 1;
            Ok(Value::Int(int_arg(&vals[i])))
        })),
        osa(
            "ordered_join",
            vec!["text"],
            vec!["text"],
            "text[]",
            "text",
            append_to(),
        )
        .initial(empty())
        .keeps_inputs()
        .ordered_set_final(Box::new(move |_ctx, state, direct| {
            let vals = elements(state);
            if vals.is_empty() {
                return Ok(Value::Null);
            }
            let parts: Vec<&str> = vals.iter().map(text_of).collect();
            Ok(Value::Text(parts.join(text_of(&direct[0]))))
        })),
        osa(
            "key_pairs",
            vec![],
            vec!["i64", "text"],
            "text",
            "text",
            Box::new(|_ctx, state, args| {
                let mut s = text_of(state).to_string();
                let x = match &args[0] {
                    Value::Null => "NULL".to_string(),
                    v => int_arg(v).to_string(),
                };
                let t = match &args[1] {
                    Value::Null => "NULL",
                    v => text_of(v),
                };
                if !s.is_empty() {
                    s.push(',');
                }
                Ok(Value::Text(format!("{s}{x}:{t}")))
            }),
        )
        .initial(Value::Text(String::new()))
        .strict(false),
        osa(
            "hypo_rank",
            vec!["i64"],
            vec!["i64"],
            "i64[]",
            "i64",
            append_to(),
        )
        .initial(empty())
        .keeps_inputs()
        .hypothetical()
        .ordered_set_final(Box::new(move |_ctx, state, direct| {
            let h = int_arg(&direct[0]);
            let rank = 1 + elements(state).iter().filter(|v| int_arg(v) < h).count() as i64;
            Ok(Value::Int(rank))
        })),
    ];
    for a in aggs {
        b = b.register_aggregate(a)?;
    }
    let t = KernelSlot::of_type;
    b.register_kernel(
        Kernel::new(
            format!("{KERNEL_PREFIX}sum_mark3"),
            vec![t("i64"), t("i64"), t("i64")],
            t("i64"),
            Box::new(|_ctx, args| {
                if matches!(args[0], Value::Null) || matches!(args[1], Value::Null) {
                    return Ok(Value::Null);
                }
                let c = match &args[2] {
                    Value::Null => 1000,
                    v => int_arg(v),
                };
                int_arg(&args[0])
                    .checked_add(int_arg(&args[1]))
                    .and_then(|s| s.checked_add(c))
                    .map(Value::Int)
                    .ok_or_else(|| {
                        EngineError::new(SqlState::NumericValueOutOfRange, "bigint out of range")
                    })
            }),
        )
        .volatility(Volatility::Immutable)
        .strict(false),
    )
}

/// Register the prefix operators (builtin-registration.md §3.4 item 2), after the kernels, in this
/// order: the functions `ord_neg(ord64) → ord64` (22003 for the least ord), `hex_not(hex8) → hex8`
/// (each byte complemented), `flag_is(flag) → boolean` and `flag_isnt(flag) → boolean`, all
/// immutable with their component identities; then the operators `- ord64` (ord_neg), `~ hex8`
/// (hex_not, PostgreSQL's `~inet` shape), `~ flag` (flag_isnt) and `!! flag` (flag_is, negator `~`,
/// the match selectivity class).
fn register_prefix(
    mut b: EnvironmentBuilder,
    ord64: HostTypeHandle,
    hex8: HostTypeHandle,
) -> Result<EnvironmentBuilder> {
    let fs: Vec<(&str, &str, &str, HostKernel)> = vec![
        (
            "ord_neg",
            "ord64",
            "ord64",
            Box::new(move |_ctx, args| {
                let n = args[0].as_host_int().unwrap_or_default();
                if n == i64::MIN {
                    return Err(EngineError::new(
                        SqlState::NumericValueOutOfRange,
                        "ord64 out of range",
                    ));
                }
                Ok(ord64.int_value(-n))
            }),
        ),
        (
            "hex_not",
            "hex8",
            "hex8",
            Box::new(move |_ctx, args| {
                let body: Vec<u8> = args[0]
                    .host_body()
                    .unwrap_or_default()
                    .iter()
                    .map(|c| !c)
                    .collect();
                Ok(hex8.value(body))
            }),
        ),
        (
            "flag_is",
            "flag",
            "boolean",
            Box::new(|_ctx, args| Ok(Value::Bool(args[0].as_host_bool().unwrap_or_default()))),
        ),
        (
            "flag_isnt",
            "flag",
            "boolean",
            Box::new(|_ctx, args| Ok(Value::Bool(!args[0].as_host_bool().unwrap_or_default()))),
        ),
    ];
    for (name, arg, result, kernel) in fs {
        b = b.register_function(
            HostFunction::new(name, vec![arg], result, kernel)
                .volatility(Volatility::Immutable)
                .component_id(component_of(name, &[arg])),
        )?;
    }
    for op in [
        HostOperator::prefix("-", "ord_neg", "ord64"),
        HostOperator::prefix("~", "hex_not", "hex8"),
        HostOperator::prefix("~", "flag_isnt", "flag"),
        HostOperator::prefix("!!", "flag_is", "flag")
            .negator("~")
            .selectivity(Selectivity::Match),
    ] {
        b = b.register_operator(op)?;
    }
    Ok(b)
}

/// Register the aggregate extras (builtin-registration.md §3.4 item 3), after the prefix
/// operators, in this order:
///
/// - the kernel `nn_sum(i64, i64) → i64`, immutable, non-strict: the sum with NULL as 0 (22003 past
///   i64), a non-strict transition for CREATE AGGREGATE;
/// - `win_sum(i64) → i64`, strict, no initial state: the sum; its moving implementation sums from
///   the moving state i64 (no initial state) and removes a row by subtracting it, except that its
///   inverse returns NULL for the value 3, forcing a refold;
/// - `count_rows(*) → i64`, initial 0: the row count, with a moving implementation (i64, initial 0)
///   whose inverse subtracts 1;
/// - `collect(anycompatible) → anycompatiblearray`, non-strict, keeps inputs, order-dependent: the
///   arguments in fold order, NULLs included, NULL over no rows (PostgreSQL's array_append as a
///   transition);
/// - `nn_count(i64) → i64`, non-strict, initial 0: the row count, NULL arguments included;
/// - `coll_of(text) → text`, stable: the state keeps the first argument; the final returns the
///   call's input collation (`HostContext::collation`);
/// - `coll_of_imm(text) → text`, immutable: the same, whose final's read is 38004;
/// - `null_moving(i64) → i64`: the sum, whose moving step (state i64, no initial state, inverse the
///   difference) returns NULL for a negative value (22004);
/// - last, the kernel `array_append(anycompatiblearray, anycompatible) → anycompatiblearray`,
///   immutable, non-strict, keeps inputs: PostgreSQL's array_append (a NULL array appends to an
///   empty one), the transition of a polymorphic CREATE AGGREGATE that charges its inputs to query
///   memory as array_agg does; then the kernel `array_first(anycompatiblearray) → anycompatible`,
///   immutable and strict: the first element (NULL for an empty array), a polymorphic aggregate's
///   final function.
fn register_aggregate_extras(mut b: EnvironmentBuilder) -> Result<EnvironmentBuilder> {
    let t = KernelSlot::of_type;
    let name = |n: &str| format!("{KERNEL_PREFIX}{n}");
    let overflow = || EngineError::new(SqlState::NumericValueOutOfRange, "bigint out of range");
    b = b.register_kernel(
        Kernel::new(
            name("nn_sum"),
            vec![t("i64"), t("i64")],
            t("i64"),
            Box::new(move |_ctx, args| {
                let a = if matches!(args[0], Value::Null) {
                    0
                } else {
                    int_arg(&args[0])
                };
                let c = if matches!(args[1], Value::Null) {
                    0
                } else {
                    int_arg(&args[1])
                };
                a.checked_add(c).map(Value::Int).ok_or_else(overflow)
            }),
        )
        .volatility(Volatility::Immutable)
        .strict(false),
    )?;
    let add = || -> crate::HostAggregateStep {
        Box::new(|_ctx, state, args| {
            int_arg(state)
                .checked_add(int_arg(&args[0]))
                .map(Value::Int)
                .ok_or_else(|| {
                    EngineError::new(SqlState::NumericValueOutOfRange, "bigint out of range")
                })
        })
    };
    let plus_one = || -> crate::HostAggregateStep {
        Box::new(|_ctx, state, _args| Ok(Value::Int(int_arg(state) + 1)))
    };
    let minus_one = || -> crate::HostAggregateStep {
        Box::new(|_ctx, state, _args| Ok(Value::Int(int_arg(state) - 1)))
    };
    let keep_first =
        || -> crate::HostAggregateStep { Box::new(|_ctx, state, _args| Ok(state.clone())) };
    let coll_name = || -> crate::HostAggregateFinal {
        Box::new(|ctx, _state| Ok(Value::Text(ctx.collation()?)))
    };
    let agg =
        |n: &str, args: Vec<&str>, state: &str, result: &str, step: crate::HostAggregateStep| {
            let id = component_of(n, &args);
            HostAggregate::new(n, args, state, result, step).component_id(id)
        };
    let aggs = vec![
        agg("win_sum", vec!["i64"], "i64", "i64", add()).moving(
            "i64",
            add(),
            Box::new(|_ctx, state, args| {
                if int_arg(&args[0]) == 3 {
                    return Ok(Value::Null); // cannot remove 3: refold
                }
                Ok(Value::Int(int_arg(state) - int_arg(&args[0])))
            }),
        ),
        agg("count_rows", vec![], "i64", "i64", plus_one())
            .initial(Value::Int(0))
            .moving("i64", plus_one(), minus_one())
            .moving_initial(Value::Int(0)),
        agg(
            "collect",
            vec!["anycompatible"],
            "anycompatiblearray",
            "anycompatiblearray",
            Box::new(|_ctx, state, args| {
                let mut elements = match state {
                    Value::Array(a) => a.elements.clone(),
                    _ => Vec::new(),
                };
                elements.push(args[0].clone());
                Ok(Value::Array(crate::ArrayVal::one_dim(elements)))
            }),
        )
        .strict(false)
        .keeps_inputs()
        .order_dependent(),
        agg("nn_count", vec!["i64"], "i64", "i64", plus_one())
            .initial(Value::Int(0))
            .strict(false),
        agg("coll_of", vec!["text"], "text", "text", keep_first())
            .final_fn(coll_name())
            .volatility(Volatility::Stable),
        agg("coll_of_imm", vec!["text"], "text", "text", keep_first()).final_fn(coll_name()),
        agg("null_moving", vec!["i64"], "i64", "i64", add()).moving(
            "i64",
            Box::new(|ctx, state, args| {
                if int_arg(&args[0]) < 0 {
                    return Ok(Value::Null);
                }
                int_arg(state)
                    .checked_add(int_arg(&args[0]))
                    .map(Value::Int)
                    .ok_or_else(|| {
                        let _ = ctx;
                        EngineError::new(SqlState::NumericValueOutOfRange, "bigint out of range")
                    })
            }),
            Box::new(|_ctx, state, args| Ok(Value::Int(int_arg(state) - int_arg(&args[0])))),
        ),
    ];
    for a in aggs {
        b = b.register_aggregate(a)?;
    }
    b = b.register_kernel(
        Kernel::new(
            name("array_append"),
            vec![t("anycompatiblearray"), t("anycompatible")],
            t("anycompatiblearray"),
            Box::new(|_ctx, args| {
                let mut elements = match &args[0] {
                    Value::Array(a) => a.elements.clone(),
                    _ => Vec::new(),
                };
                elements.push(args[1].clone());
                Ok(Value::Array(crate::ArrayVal::one_dim(elements)))
            }),
        )
        .volatility(Volatility::Immutable)
        .strict(false)
        .keeps_inputs(true),
    )?;
    b.register_kernel(
        Kernel::new(
            name("array_first"),
            vec![t("anycompatiblearray")],
            t("anycompatible"),
            Box::new(|_ctx, args| match &args[0] {
                Value::Array(a) => Ok(a.elements.first().cloned().unwrap_or(Value::Null)),
                _ => Ok(Value::Null),
            }),
        )
        .volatility(Volatility::Immutable),
    )
}

/// The prefix qualifying the extension's kernel names: `jed.example/layouts.describe`.
pub const KERNEL_PREFIX: &str = "jed.example/layouts.";

/// The named kernels SQL binds with `CREATE FUNCTION … LANGUAGE internal AS
/// 'jed.example/layouts.<name>'` (builtin-registration.md D12 item 1), registered last in this order:
///
/// - `describe(anyelement) → text`, immutable, non-strict, traps = false: the bound argument type as
///   [`describe_type`] renders it, so one kernel serves every signature a definition gives it;
/// - `int_sum(family:integer, family:integer) → i64`, immutable: the sum (22003 past i64);
/// - `label_of(enum ('sad', 'ok', 'happy')) → text`, immutable, traps = false: `label:` and the label;
/// - `later(enum ('sad', 'ok', 'happy'), the same) → the same enum`, immutable, traps = false: the
///   later of its two labels, PostgreSQL's enum_larger;
/// - `pair_text(composite (x i32, y text)) → text`, immutable, traps = false: the row's text;
/// - `twice(domain over i32) → i64`, immutable, traps = false: twice the value;
/// - `echo(text) → text`, stable, traps = false, cost 3: its argument;
/// - `prefix_all(text, text[]) → text`, immutable, traps = false: the first argument and the array's
///   text, the shape of a VARIADIC text parameter;
/// - `versioned(i64) → i64`, immutable, traps = false, version 2: its argument.
fn kernels() -> Vec<Kernel> {
    let t = KernelSlot::of_type;
    let name = |n: &str| format!("{KERNEL_PREFIX}{n}");
    vec![
        Kernel::new(
            name("describe"),
            vec![t("anyelement")],
            t("text"),
            Box::new(|ctx, _a| Ok(Value::Text(describe_type(ctx.arg_type(0))))),
        )
        .volatility(Volatility::Immutable)
        .strict(false)
        .traps(false),
        Kernel::new(
            name("int_sum"),
            vec![t("family:integer"), t("family:integer")],
            t("i64"),
            Box::new(
                |_ctx, args| match int_arg(&args[0]).checked_add(int_arg(&args[1])) {
                    Some(sum) => Ok(Value::Int(sum)),
                    None => Err(EngineError::new(
                        SqlState::NumericValueOutOfRange,
                        "bigint out of range",
                    )),
                },
            ),
        )
        .volatility(Volatility::Immutable),
        Kernel::new(
            name("label_of"),
            vec![KernelSlot::enum_labels(["sad", "ok", "happy"])],
            t("text"),
            Box::new(|_ctx, args| Ok(Value::Text(format!("label:{}", args[0].render())))),
        )
        .volatility(Volatility::Immutable)
        .traps(false),
        Kernel::new(
            name("later"),
            vec![
                KernelSlot::enum_labels(["sad", "ok", "happy"]),
                KernelSlot::enum_labels(["sad", "ok", "happy"]),
            ],
            KernelSlot::enum_labels(["sad", "ok", "happy"]),
            Box::new(|_ctx, args| {
                let rank = |v: &Value| match v.render().as_str() {
                    "sad" => 0,
                    "ok" => 1,
                    _ => 2,
                };
                if rank(&args[1]) > rank(&args[0]) {
                    Ok(args[1].clone())
                } else {
                    Ok(args[0].clone())
                }
            }),
        )
        .volatility(Volatility::Immutable)
        .traps(false),
        Kernel::new(
            name("pair_text"),
            vec![KernelSlot::composite(vec![
                KernelField::new("x", "i32"),
                KernelField::new("y", "text"),
            ])],
            t("text"),
            Box::new(|_ctx, args| Ok(Value::Text(args[0].render()))),
        )
        .volatility(Volatility::Immutable)
        .traps(false),
        Kernel::new(
            name("twice"),
            vec![KernelSlot::domain("i32")],
            t("i64"),
            Box::new(|_ctx, args| Ok(Value::Int(2 * int_arg(&args[0])))),
        )
        .volatility(Volatility::Immutable)
        .traps(false),
        Kernel::new(
            name("echo"),
            vec![t("text")],
            t("text"),
            Box::new(|_ctx, args| Ok(args[0].clone())),
        )
        .volatility(Volatility::Stable)
        .traps(false)
        .cost(3),
        Kernel::new(
            name("prefix_all"),
            vec![t("text"), t("text[]")],
            t("text"),
            Box::new(|_ctx, args| {
                Ok(Value::Text(format!(
                    "{}{}",
                    args[0].render(),
                    args[1].render()
                )))
            }),
        )
        .volatility(Volatility::Immutable)
        .traps(false),
        Kernel::new(
            name("versioned"),
            vec![t("i64")],
            t("i64"),
            Box::new(|_ctx, args| Ok(args[0].clone())),
        )
        .volatility(Volatility::Immutable)
        .traps(false)
        .version(2),
    ]
}

/// The host functions whose kernels read their call's types or a prepared state
/// (builtin-registration.md §3.2 items 3–4, §3.1 item 4; extensibility.md §4.2.8), registered last
/// in this order, all immutable with their component identities:
///
/// - `describe(anyelement) → text`, non-strict: the argument's type as [`describe_type`] renders
///   it;
/// - `zero_of(anyelement) → anyelement`, non-strict: the zero of the call's result type (0, 0.0,
///   false, the empty string), NULL for any other type;
/// - `any_type("any") → text`, non-strict: the argument's type name;
/// - `join_any(sep text, VARIADIC "any") → text`, non-strict: each variadic argument rendered as its
///   value's text, `::` and its type's name, joined by sep — through the VARIADIC keyword, each
///   element of the array with the element type — and NULL when sep (or the VARIADIC array) is
///   NULL;
/// - `matches(text, text) → boolean`, strict: whether the subject contains one of the pattern's
///   `|`-separated alternatives. Compiling a pattern charges 10 units and fails on an empty
///   alternative (`2201B`); a prepare hook compiles a constant pattern once, and the kernel compiles
///   a non-constant one per call.
fn typed_functions() -> Vec<HostFunction> {
    fn text(v: &Value) -> &str {
        match v {
            Value::Text(s) => s.as_str(),
            _ => "",
        }
    }
    fn render(v: &Value, t: TypeInfo<'_>) -> String {
        format!("{}::{}", v.render(), t.name())
    }
    let f = |name: &'static str, args: &[&'static str], result: &'static str, k: HostKernel| {
        HostFunction::new(name, args.to_vec(), result, k)
            .volatility(Volatility::Immutable)
            .component_id(component_of(name, args))
    };
    vec![
        f(
            "describe",
            &["anyelement"],
            "text",
            Box::new(|ctx, _a| Ok(Value::Text(describe_type(ctx.arg_type(0))))),
        )
        .strict(false),
        f(
            "zero_of",
            &["anyelement"],
            "anyelement",
            Box::new(|ctx, _a| Ok(zero_of(ctx.result_type()))),
        )
        .strict(false),
        f(
            "any_type",
            &["any"],
            "text",
            Box::new(|ctx, _a| Ok(Value::Text(ctx.arg_type(0).name().to_string()))),
        )
        .strict(false),
        f(
            "join_any",
            &["text", "any"],
            "text",
            Box::new(|ctx, a| {
                if matches!(a[0], Value::Null) {
                    return Ok(Value::Null);
                }
                let mut parts: Vec<String> = Vec::new();
                if ctx.variadic() {
                    // The VARIADIC keyword passed one array: its elements are the values.
                    let Value::Array(arr) = &a[1] else {
                        return Ok(Value::Null);
                    };
                    let elem = ctx.arg_type(1).elem();
                    for e in &arr.elements {
                        parts.push(render(e, elem));
                    }
                } else {
                    for (i, v) in a.iter().enumerate().skip(1) {
                        parts.push(render(v, ctx.arg_type(i)));
                    }
                }
                Ok(Value::Text(parts.join(text(&a[0]))))
            }),
        )
        .param_names(&["sep", ""])
        .variadic()
        .strict(false),
        f(
            "matches",
            &["text", "text"],
            "boolean",
            Box::new(|ctx, a| {
                let compiled;
                let alts: &[String] =
                    match ctx.prepared().and_then(|p| p.downcast_ref::<Vec<String>>()) {
                        Some(alts) => alts,
                        None => {
                            compiled = compile_pattern(ctx, text(&a[1]))?;
                            &compiled
                        }
                    };
                let subject = text(&a[0]);
                Ok(Value::Bool(
                    alts.iter().any(|alt| subject.contains(alt.as_str())),
                ))
            }),
        )
        .prepare(Box::new(|ctx| {
            let pattern = match ctx.const_arg(1) {
                Some(Value::Text(p)) => p.clone(),
                _ => return Ok(None),
            };
            let alts = compile_pattern(ctx, &pattern)?;
            Ok(Some(Box::new(alts) as PreparedState))
        })),
    ]
}

/// `matches`' pattern compilation: its `|`-separated alternatives, charging 10 units; an empty
/// alternative is `2201B`.
fn compile_pattern(ctx: &mut HostContext<'_>, pattern: &str) -> Result<Vec<String>> {
    ctx.charge(10)?;
    let alts: Vec<String> = pattern.split('|').map(str::to_string).collect();
    if alts.iter().any(String::is_empty) {
        return Err(EngineError::new(
            SqlState::InvalidRegularExpression,
            "invalid pattern: empty alternative",
        ));
    }
    Ok(alts)
}

/// A type as `describe` reports it: a scalar's name (a host type's followed by `@` and its
/// component identity), an array's or range's name and its element type in angle brackets, an
/// enum's name and labels in braces, and a composite's name and fields in parentheses.
fn describe_type(t: TypeInfo<'_>) -> String {
    match t.kind() {
        TypeKind::Array | TypeKind::Range => {
            format!("{}<{}>", t.name(), describe_type(t.elem()))
        }
        TypeKind::Composite => {
            let parts: Vec<String> = (0..t.num_fields())
                .map(|i| format!("{} {}", t.field_name(i), describe_type(t.field_type(i))))
                .collect();
            format!("{}({})", t.name(), parts.join(", "))
        }
        TypeKind::Enum => {
            let labels: Vec<&str> = (0..t.num_labels()).map(|i| t.label(i)).collect();
            format!("{}{{{}}}", t.name(), labels.join(","))
        }
        _ => match t.component_id() {
            "" => t.name().to_string(),
            c => format!("{}@{c}", t.name()),
        },
    }
}

/// `zero_of`'s value: the zero of an integer, float, boolean or text type, NULL for any other.
fn zero_of(t: TypeInfo<'_>) -> Value {
    match t.name() {
        "i16" | "i32" | "i64" => Value::Int(0),
        "f32" => Value::Float32(0.0),
        "f64" => Value::Float64(0.0),
        "boolean" => Value::Bool(false),
        "text" => Value::Text(String::new()),
        _ => Value::Null,
    }
}

/// The host functions with named parameters, defaults and a VARIADIC parameter
/// (builtin-registration.md §3.1 item 4, extensibility.md §4.2.7), registered last in this order:
/// greet(name text, greeting text DEFAULT 'hello', punct text DEFAULT '!') → text,
/// span_days(weeks i32 DEFAULT 0, days i32 DEFAULT 0) → i64 (make_interval's shape), dflt(i64) and
/// dflt(i64, i64 DEFAULT 10) → text (ambiguous through a default), total(VARIADIC i64[]) → i64,
/// joined(sep text, VARIADIC items anyarray) → text, first_of(VARIADIC anycompatiblearray) →
/// anycompatible, and one_or_many(i64) beside one_or_many(VARIADIC i64[]) → text. All immutable,
/// with their component identities.
fn notation_functions() -> Vec<HostFunction> {
    fn text(v: &Value) -> &str {
        match v {
            Value::Text(s) => s.as_str(),
            _ => "",
        }
    }
    fn elements(v: &Value) -> &[Value] {
        match v {
            Value::Array(a) => &a.elements,
            _ => &[],
        }
    }
    let f = |name: &'static str, args: &[&'static str], result: &'static str, k: HostKernel| {
        HostFunction::new(name, args.to_vec(), result, k)
            .volatility(Volatility::Immutable)
            .component_id(component_of(name, args))
    };
    vec![
        // greeting || ', ' || name || punct.
        f(
            "greet",
            &["text", "text", "text"],
            "text",
            Box::new(|_ctx, a| {
                Ok(Value::Text(format!(
                    "{}, {}{}",
                    text(&a[1]),
                    text(&a[0]),
                    text(&a[2])
                )))
            }),
        )
        .param_names(&["name", "greeting", "punct"])
        .defaults(vec![
            Value::Text("hello".to_string()),
            Value::Text("!".to_string()),
        ]),
        // 7 × weeks + days.
        f(
            "span_days",
            &["i32", "i32"],
            "i64",
            Box::new(|_ctx, a| Ok(Value::Int(7 * int_arg(&a[0]) + int_arg(&a[1])))),
        )
        .param_names(&["weeks", "days"])
        .defaults(vec![Value::Int(0), Value::Int(0)]),
        f(
            "dflt",
            &["i64"],
            "text",
            Box::new(|_ctx, _a| Ok(Value::Text("one".to_string()))),
        ),
        f(
            "dflt",
            &["i64", "i64"],
            "text",
            Box::new(|_ctx, a| Ok(Value::Text(format!("two {}", int_arg(&a[1]))))),
        )
        .defaults(vec![Value::Int(10)]),
        // The sum of the non-NULL elements.
        f(
            "total",
            &["i64[]"],
            "i64",
            Box::new(|_ctx, a| Ok(Value::Int(elements(&a[0]).iter().map(int_arg).sum()))),
        )
        .variadic(),
        // The non-NULL elements' text, joined by sep.
        f(
            "joined",
            &["text", "anyarray"],
            "text",
            Box::new(|_ctx, a| {
                let parts: Vec<String> = elements(&a[1])
                    .iter()
                    .filter(|e| !matches!(e, Value::Null))
                    .map(Value::render)
                    .collect();
                Ok(Value::Text(parts.join(text(&a[0]))))
            }),
        )
        .param_names(&["sep", "items"])
        .variadic(),
        // The first element, of the arguments' common type.
        f(
            "first_of",
            &["anycompatiblearray"],
            "anycompatible",
            Box::new(|_ctx, a| Ok(elements(&a[0]).first().cloned().unwrap_or(Value::Null))),
        )
        .variadic(),
        f(
            "one_or_many",
            &["i64"],
            "text",
            Box::new(|_ctx, _a| Ok(Value::Text("one".to_string()))),
        ),
        f(
            "one_or_many",
            &["i64[]"],
            "text",
            Box::new(|_ctx, a| Ok(Value::Text(format!("many {}", elements(&a[0]).len())))),
        )
        .variadic(),
    ]
}

/// The generic host functions (builtin-registration.md §3.1 items 1–2, extensibility.md §4.2.6),
/// registered last in this order: a family slot beside an exact overload (fam_double), a promoted
/// family result (fam_max), the polymorphic same, first_elem, pick, append_to, range_lo, enum_text
/// and enum_first, and the container fixed slots arr_total, span_len and words.
fn signature_functions() -> Vec<Function> {
    let f = |name, args: &[&'static str], result, kernel: HostKernel| Function {
        name,
        args: args.to_vec(),
        result,
        kernel,
    };
    let array_of = |v: &Value| match v {
        Value::Array(a) => a.elements.clone(),
        _ => Vec::new(),
    };
    vec![
        // Any integer width, the result of the argument's own width: 2n, out of the width's range
        // 22003.
        f(
            "fam_double",
            &["family:integer"],
            "same_as_input",
            Box::new(|_ctx, args| {
                let n = int_arg(&args[0]);
                if n > i64::MAX / 2 || n < i64::MIN / 2 {
                    return Err(EngineError::new(
                        SqlState::NumericValueOutOfRange,
                        "bigint out of range",
                    ));
                }
                Ok(Value::Int(2 * n))
            }),
        ),
        // The exact i32 overload, which an i32 argument selects over the family slot.
        f(
            "fam_double",
            &["i32"],
            "text",
            Box::new(|_ctx, args| Ok(Value::Text(format!("exact {}", int_arg(&args[0]))))),
        ),
        // The larger of two integers of any widths, as their promoted type.
        f(
            "fam_max",
            &["family:integer", "family:integer"],
            "promoted",
            Box::new(|_ctx, args| Ok(Value::Int(int_arg(&args[0]).max(int_arg(&args[1]))))),
        ),
        // The argument itself, of its own type.
        f(
            "same",
            &["anyelement"],
            "anyelement",
            Box::new(|_ctx, args| Ok(args[0].clone())),
        ),
        // An array's first element (NULL for an empty array).
        f(
            "first_elem",
            &["anyarray"],
            "anyelement",
            Box::new(move |_ctx, args| {
                Ok(array_of(&args[0]).into_iter().next().unwrap_or(Value::Null))
            }),
        ),
        // The first argument, converted to the two arguments' common type.
        f(
            "pick",
            &["anycompatible", "anycompatible"],
            "anycompatible",
            Box::new(|_ctx, args| Ok(args[0].clone())),
        ),
        // An array with one more element, all of their common type.
        f(
            "append_to",
            &["anycompatiblearray", "anycompatible"],
            "anycompatiblearray",
            Box::new(move |_ctx, args| {
                let mut elements = array_of(&args[0]);
                elements.push(args[1].clone());
                Ok(Value::Array(crate::value::ArrayVal::one_dim(elements)))
            }),
        ),
        // A range's lower bound, of its subtype (NULL when unbounded below or empty).
        f(
            "range_lo",
            &["anyrange"],
            "anyelement",
            Box::new(|_ctx, args| {
                Ok(match &args[0] {
                    Value::Range(r) => r.lower.as_deref().cloned().unwrap_or(Value::Null),
                    _ => Value::Null,
                })
            }),
        ),
        // An enum value's label.
        f(
            "enum_text",
            &["anyenum"],
            "text",
            Box::new(|_ctx, args| {
                Ok(match &args[0] {
                    Value::Enum(e) => Value::Text(e.label.clone()),
                    _ => Value::Null,
                })
            }),
        ),
        // The first of two values of one enum type.
        f(
            "enum_first",
            &["anyenum", "anyenum"],
            "anyenum",
            Box::new(|_ctx, args| Ok(args[0].clone())),
        ),
        // The sum of an i64 array's non-NULL elements (an i16[] or i32[] argument widens to it).
        f(
            "arr_total",
            &["i64[]"],
            "i64",
            Box::new(move |_ctx, args| {
                Ok(Value::Int(array_of(&args[0]).iter().map(int_arg).sum()))
            }),
        ),
        // An int8range's width (NULL when unbounded or empty).
        f(
            "span_len",
            &["int8range"],
            "i64",
            Box::new(|_ctx, args| {
                Ok(match &args[0] {
                    Value::Range(r) => match (&r.lower, &r.upper) {
                        (Some(lo), Some(hi)) => Value::Int(int_arg(hi) - int_arg(lo)),
                        _ => Value::Null,
                    },
                    _ => Value::Null,
                })
            }),
        ),
        // A text's space-separated words, a fixed text[] result.
        f(
            "words",
            &["text"],
            "text[]",
            Box::new(|_ctx, args| {
                let s = match &args[0] {
                    Value::Text(s) => s.as_str(),
                    _ => "",
                };
                let words = s.split_whitespace().map(|w| Value::Text(w.to_string()));
                Ok(Value::Array(crate::value::ArrayVal::one_dim(
                    words.collect(),
                )))
            }),
        ),
    ]
}

/// A row stream of `n` rows, row `i` (1-based) given by `row`, one per `next`.
fn counted<F>(n: i64, mut row: F) -> Option<Box<dyn HostRows>>
where
    F: FnMut(&mut HostContext<'_>, i64) -> Vec<Value> + Send + 'static,
{
    let mut i = 0i64;
    Some(Box::new(move |ctx: &mut HostContext<'_>| {
        if i >= n {
            return Ok(None);
        }
        i += 1;
        Ok(Some(row(ctx, i)))
    }))
}

/// Row `i` of `rows_of` for the call's declared columns (`ctx.result_type()`): column `j` is
/// 10·i + j for an integer column, `r<i>c<j>` for text, whether `i` is even for boolean, NULL
/// otherwise.
fn record_row(ctx: &HostContext<'_>, i: i64) -> Vec<Value> {
    let rt = ctx.result_type();
    (0..rt.num_fields())
        .map(|j| match rt.field_type(j).name() {
            "i16" | "i32" | "i64" => Value::Int(10 * i + j as i64),
            "text" => Value::Text(format!("r{i}c{j}")),
            "boolean" => Value::Bool(i % 2 == 0),
            _ => Value::Null,
        })
        .collect()
}

/// `split_on`'s separator: an empty one is `22023`.
fn split_sep(sep: &str) -> Result<String> {
    if sep.is_empty() {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            "split_on: the separator is empty",
        ));
    }
    Ok(sep.to_string())
}

/// A text argument's text (`""` for another value).
fn text_of(v: &Value) -> &str {
    match v {
        Value::Text(s) => s.as_str(),
        _ => "",
    }
}

/// The set-returning host functions (builtin-registration.md §3.4 item 1; extensibility.md
/// §4.2.9), registered after [`kernels`] in this order, all immutable with their component
/// identities:
///
/// - `series(i64, i64) → SETOF i64`, cost 2: start … stop, ascending (none when start > stop), the
///   default row estimate (1000);
/// - `pairs(i64) → TABLE(n i64, label text)`, ROWS 5: (i, '#i') for i in 1 … n;
/// - `squares(i32) → TABLE(sq i64)`: i·i for i in 1 … n;
/// - `rows_of(i64) → SETOF record`: n rows of [`record_row`], so a call declares its columns;
/// - `nullable_series(i64) → SETOF text`, non-strict: 'v1' … 'vn', or one row 'null' for a NULL
///   argument;
/// - `repeat_elem(anyelement, i64) → SETOF anyelement`, non-strict: its first argument n times (no
///   rows for a NULL count);
/// - `split_on(text, text) → SETOF text`: the first argument's pieces between occurrences of the
///   separator. A prepare hook takes a constant separator once, charging 5 units; an empty
///   separator is 22023 (from the hook for a constant one, else at the call);
/// - `bad_rows(i64) → SETOF i32`: argument 1 gives a row of two values (22000), 2 the value 2^40
///   (22003), 3 a text value (22000), 4 the row 1 and then fails with 22012, anything else no rows.
fn set_functions() -> Vec<HostFunction> {
    let f = |name: &'static str, args: &[&'static str], result: &'static str, k: HostSetKernel| {
        HostFunction::set_returning(name, args.to_vec(), result, k)
            .volatility(Volatility::Immutable)
            .component_id(component_of(name, args))
    };
    let table =
        |name: &'static str, args: &[&'static str], cols: Vec<HostColumn>, k: HostSetKernel| {
            HostFunction::table_returning(name, args.to_vec(), cols, k)
                .volatility(Volatility::Immutable)
                .component_id(component_of(name, args))
        };
    vec![
        f(
            "series",
            &["i64", "i64"],
            "i64",
            Box::new(|_ctx, a| {
                let (start, stop) = (int_arg(&a[0]), int_arg(&a[1]));
                Ok(counted(
                    stop.wrapping_sub(start).wrapping_add(1),
                    move |_, i| vec![Value::Int(start.wrapping_add(i - 1))],
                ))
            }),
        )
        .cost(2),
        table(
            "pairs",
            &["i64"],
            vec![
                HostColumn::new("n", "i64"),
                HostColumn::new("label", "text"),
            ],
            Box::new(|_ctx, a| {
                Ok(counted(int_arg(&a[0]), |_, i| {
                    vec![Value::Int(i), Value::Text(format!("#{i}"))]
                }))
            }),
        )
        .rows(5),
        table(
            "squares",
            &["i32"],
            vec![HostColumn::new("sq", "i64")],
            Box::new(|_ctx, a| Ok(counted(int_arg(&a[0]), |_, i| vec![Value::Int(i * i)]))),
        ),
        f(
            "rows_of",
            &["i64"],
            "record",
            Box::new(|_ctx, a| Ok(counted(int_arg(&a[0]), |ctx, i| record_row(ctx, i)))),
        ),
        f(
            "nullable_series",
            &["i64"],
            "text",
            Box::new(|_ctx, a| {
                if matches!(a[0], Value::Null) {
                    return Ok(counted(1, |_, _| vec![Value::Text("null".to_string())]));
                }
                Ok(counted(int_arg(&a[0]), |_, i| {
                    vec![Value::Text(format!("v{i}"))]
                }))
            }),
        )
        .strict(false),
        f(
            "repeat_elem",
            &["anyelement", "i64"],
            "anyelement",
            Box::new(|_ctx, a| {
                if matches!(a[1], Value::Null) {
                    return Ok(None);
                }
                let v = a[0].clone();
                Ok(counted(int_arg(&a[1]), move |_, _| vec![v.clone()]))
            }),
        )
        .strict(false),
        f(
            "split_on",
            &["text", "text"],
            "text",
            Box::new(|ctx, a| {
                let sep = match ctx.prepared().and_then(|p| p.downcast_ref::<String>()) {
                    Some(sep) => sep.clone(),
                    None => split_sep(text_of(&a[1]))?,
                };
                let parts: Vec<String> = text_of(&a[0])
                    .split(sep.as_str())
                    .map(str::to_string)
                    .collect();
                Ok(counted(parts.len() as i64, move |_, i| {
                    vec![Value::Text(parts[(i - 1) as usize].clone())]
                }))
            }),
        )
        .prepare(Box::new(|ctx| {
            let sep = match ctx.const_arg(1) {
                None | Some(Value::Null) => return Ok(None),
                Some(v) => text_of(v).to_string(),
            };
            ctx.charge(5)?;
            Ok(Some(Box::new(split_sep(&sep)?) as PreparedState))
        })),
        f(
            "bad_rows",
            &["i64"],
            "i32",
            Box::new(|_ctx, a| {
                Ok(match int_arg(&a[0]) {
                    1 => counted(1, |_, _| vec![Value::Int(1), Value::Int(2)]),
                    2 => counted(1, |_, _| vec![Value::Int(1 << 40)]),
                    3 => counted(1, |_, _| vec![Value::Text("x".to_string())]),
                    4 => {
                        let mut i = 0;
                        Some(Box::new(move |_ctx: &mut HostContext<'_>| {
                            i += 1;
                            if i == 1 {
                                return Ok(Some(vec![Value::Int(1)]));
                            }
                            Err(EngineError::new(
                                SqlState::DivisionByZero,
                                "bad_rows: division by zero",
                            ))
                        }) as Box<dyn HostRows>)
                    }
                    _ => None,
                })
            }),
        ),
    ]
}

/// The named set-returning kernels (builtin-registration.md §3.4 item 1, D12), registered after
/// [`set_functions`] in this order, all immutable:
///
/// - `series(i64, i64) → SETOF i64`, cost 2, ROWS 10: series's rows;
/// - `pairs(i64) → TABLE(n i64, label text)`: pairs's rows;
/// - `rows_of(i64) → SETOF record`: rows_of's rows.
fn set_kernels() -> Vec<Kernel> {
    let t = KernelSlot::of_type;
    let name = |n: &str| format!("{KERNEL_PREFIX}{n}");
    vec![
        Kernel::set_returning(
            name("series"),
            vec![t("i64"), t("i64")],
            t("i64"),
            Box::new(|_ctx, a| {
                let (start, stop) = (int_arg(&a[0]), int_arg(&a[1]));
                Ok(counted(
                    stop.wrapping_sub(start).wrapping_add(1),
                    move |_, i| vec![Value::Int(start.wrapping_add(i - 1))],
                ))
            }),
        )
        .volatility(Volatility::Immutable)
        .cost(2)
        .rows(10),
        Kernel::set_returning(
            name("pairs"),
            vec![t("i64")],
            KernelSlot::composite(vec![
                KernelField::new("n", "i64"),
                KernelField::new("label", "text"),
            ]),
            Box::new(|_ctx, a| {
                Ok(counted(int_arg(&a[0]), |_, i| {
                    vec![Value::Int(i), Value::Text(format!("#{i}"))]
                }))
            }),
        )
        .volatility(Volatility::Immutable),
        Kernel::set_returning(
            name("rows_of"),
            vec![t("i64")],
            t("record"),
            Box::new(|_ctx, a| Ok(counted(int_arg(&a[0]), |ctx, i| record_row(ctx, i)))),
        )
        .volatility(Volatility::Immutable),
    ]
}

/// `win_dense_rank`'s partition state: the current peer group's start and its rank.
struct DenseState {
    group: i64,
    rank: i64,
}

/// `win_lag`'s and the `lag` kernel's value: the first argument `offset` rows before the current
/// one, NULL outside the partition or for a NULL offset.
fn lag_value(w: &mut HostWindow<'_, '_>) -> Result<Value> {
    let off = w.arg_current(1)?;
    if matches!(off, Value::Null) {
        return Ok(Value::Null);
    }
    Ok(
        w.arg_in_partition(0, int_arg(&off).wrapping_neg(), WindowSeek::Current)?
            .unwrap_or(Value::Null),
    )
}

/// The host window functions (builtin-registration.md §3.4 item 5; extensibility.md §4.2.10),
/// registered after [`set_kernels`] in this order, all immutable with their component identities,
/// not frame-sensitive unless stated:
///
/// - `win_row_number() → i64`: the current position + 1 (row_number);
/// - `win_rank() → i64`, cost 3: the current row's peer group's first position + 1 (rank);
/// - `win_dense_rank() → i64`: the number of peer groups through the current row's, kept as
///   partition state (dense_rank);
/// - `win_lag(value anyelement, offset i64 DEFAULT 1) → anyelement`: value at the current
///   position − offset, NULL outside the partition or for a NULL offset (lag);
/// - `win_pos() → text`: `<position>/<partition row count>`;
/// - `win_tail(anyelement) → anyelement`: the value at the partition's last row;
/// - `frame_sum(i64) → i64`, frame-sensitive, cost 2: the sum of the frame's non-NULL values read
///   from its head, NULL for none (22003 past i64);
/// - `frame_last(anyelement) → anyelement`, frame-sensitive: the value at the frame's tail
///   (last_value);
/// - `frame_bounds() → text`, frame-sensitive: `<start>..<end>`, the frame's bounds before EXCLUDE;
/// - `frame_peek() → i64`: reads its frame bounds without declaring frame sensitivity (0A000);
/// - `bad_window(i64) → i32`, frame-sensitive: by its argument at the current row — 1 the value
///   2^40 (22003), 2 a text value (22000), 3 a read of argument 5 (22023), 4 a frame read seeking
///   the current row (22023), 5 `rows_are_peers(−1, 0)` (22023), 6 its own 22012 at the
///   partition's second row (the first gives 1), 7 a read of argument 5 whose error it ignores,
///   returning 1 (22023 still), anything else the argument.
fn window_functions() -> Vec<HostFunction> {
    let f =
        |name: &'static str, args: &[&'static str], result: &'static str, k: HostWindowKernel| {
            HostFunction::window(name, args.to_vec(), result, k)
                .volatility(Volatility::Immutable)
                .component_id(component_of(name, args))
        };
    vec![
        f(
            "win_row_number",
            &[],
            "i64",
            Box::new(|w| Ok(Value::Int(w.current_position() + 1))),
        ),
        f(
            "win_rank",
            &[],
            "i64",
            Box::new(|w| Ok(Value::Int(w.peer_group().0 + 1))),
        )
        .cost(3),
        f(
            "win_dense_rank",
            &[],
            "i64",
            Box::new(|w| {
                let (start, _) = w.peer_group();
                if w.partition_state().is_none() {
                    w.set_partition_state(Box::new(DenseState { group: -1, rank: 0 }));
                }
                let st = w
                    .partition_state()
                    .and_then(|s| s.downcast_mut::<DenseState>())
                    .expect("win_dense_rank's state");
                if st.group != start {
                    st.group = start;
                    st.rank += 1;
                }
                Ok(Value::Int(st.rank))
            }),
        ),
        f(
            "win_lag",
            &["anyelement", "i64"],
            "anyelement",
            Box::new(lag_value),
        )
        .param_names(&["value", "offset"])
        .defaults(vec![Value::Int(1)]),
        f(
            "win_pos",
            &[],
            "text",
            Box::new(|w| {
                Ok(Value::Text(format!(
                    "{}/{}",
                    w.current_position(),
                    w.partition_row_count()
                )))
            }),
        ),
        f(
            "win_tail",
            &["anyelement"],
            "anyelement",
            Box::new(|w| {
                Ok(w.arg_in_partition(0, 0, WindowSeek::Tail)?
                    .unwrap_or(Value::Null))
            }),
        ),
        f("frame_sum", &["i64"], "i64", Box::new(frame_sum))
            .frame_sensitive(true)
            .cost(2),
        f(
            "frame_last",
            &["anyelement"],
            "anyelement",
            Box::new(|w| {
                Ok(w.arg_in_frame(0, 0, WindowSeek::Tail)?
                    .unwrap_or(Value::Null))
            }),
        )
        .frame_sensitive(true),
        f(
            "frame_bounds",
            &[],
            "text",
            Box::new(|w| {
                let (start, end) = w.frame_bounds()?;
                Ok(Value::Text(format!("{start}..{end}")))
            }),
        )
        .frame_sensitive(true),
        f(
            "frame_peek",
            &[],
            "i64",
            Box::new(|w| Ok(Value::Int(w.frame_bounds()?.0))),
        ),
        f(
            "bad_window",
            &["i64"],
            "i32",
            Box::new(|w| {
                let a = w.arg_current(0)?;
                match int_arg(&a) {
                    1 => Ok(Value::Int(1 << 40)),
                    2 => Ok(Value::Text("x".to_string())),
                    3 => w.arg_current(5).map(|_| Value::Null),
                    4 => w
                        .arg_in_frame(0, 0, WindowSeek::Current)
                        .map(|_| Value::Null),
                    5 => w.rows_are_peers(-1, 0).map(|_| Value::Null),
                    6 if w.current_position() == 1 => Err(EngineError::new(
                        SqlState::DivisionByZero,
                        "bad_window: division by zero",
                    )),
                    6 => Ok(Value::Int(1)),
                    7 => {
                        let _ = w.arg_current(5);
                        Ok(Value::Int(1))
                    }
                    _ => Ok(a),
                }
            }),
        )
        .frame_sensitive(true),
    ]
}

/// `frame_sum`: the sum of the frame's non-NULL i64 values, read from the frame's head; NULL when
/// it has none.
fn frame_sum(w: &mut HostWindow<'_, '_>) -> Result<Value> {
    let mut sum = 0i64;
    let mut seen = false;
    let mut i = 0i64;
    while let Some(v) = w.arg_in_frame(0, i, WindowSeek::Head)? {
        i += 1;
        if matches!(v, Value::Null) {
            continue;
        }
        sum = sum.checked_add(int_arg(&v)).ok_or_else(|| {
            EngineError::new(
                SqlState::NumericValueOutOfRange,
                "frame_sum: bigint out of range",
            )
        })?;
        seen = true;
    }
    Ok(if seen { Value::Int(sum) } else { Value::Null })
}

/// The named window kernels (builtin-registration.md §3.4 item 5, D12), registered after
/// [`window_functions`] in this order, all immutable:
///
/// - `row_number() → i64`: win_row_number's value;
/// - `frame_sum(i64) → i64`, frame-sensitive, cost 2: frame_sum's value;
/// - `lag(anyelement, i64) → anyelement`: win_lag's value.
fn window_kernels() -> Vec<Kernel> {
    let t = KernelSlot::of_type;
    let name = |n: &str| format!("{KERNEL_PREFIX}{n}");
    vec![
        Kernel::window(
            name("row_number"),
            Vec::new(),
            t("i64"),
            Box::new(|w| Ok(Value::Int(w.current_position() + 1))),
        )
        .volatility(Volatility::Immutable),
        Kernel::window(
            name("frame_sum"),
            vec![t("i64")],
            t("i64"),
            Box::new(frame_sum),
        )
        .volatility(Volatility::Immutable)
        .frame_sensitive(true)
        .cost(2),
        Kernel::window(
            name("lag"),
            vec![t("anyelement"), t("i64")],
            t("anyelement"),
            Box::new(lag_value),
        )
        .volatility(Volatility::Immutable),
    ]
}
