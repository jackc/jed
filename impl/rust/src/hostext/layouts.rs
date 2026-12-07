//! jed's test extension for host layout classes (spec/design/host-types.md §11.1): one host type of
//! each class a host may claim besides `varbytes` — `ord16`, `ord32` and `ord64` (the integer
//! classes) and `hex3`, `hex8` and `hex16` (`bytes(n)`) — two `varbytes` types of the other kinds
//! (`icase`, a custom key; `opaque`, not comparable — §2.3), `label`, a `varbytes` type of the
//! string category with an implicit cast to `text` (§2.4, §5.2, §5.3), and two types with a type
//! modifier (§2.5) — `bounded` (`varbytes`, a length) and `step64` (`int64`, a step) — with a few
//! functions, casts and an operator, so the corpus can exercise every class's bytes, keys and plans,
//! a host type's unification with a built-in one, and typmods. It has no PostgreSQL counterpart.
//!
//! ```
//! let env = jed::hostext::layouts::register(jed::Environment::builder())?.build();
//! # Ok::<(), jed::EngineError>(())
//! ```

use crate::{
    CastContext, EngineError, EnvironmentBuilder, HostFunction, HostIntClass, HostKernel, HostType,
    Result, SqlState, Value, Volatility,
};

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

/// `step64`'s typmod: its step, 1 … 1000000.
fn step64_typmod_in(mods: &[i64]) -> Result<i32> {
    one_modifier(
        mods,
        1,
        1_000_000,
        "step for type step64 must be between 1 and 1000000",
    )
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

/// `step64(n)`: `v` rounded toward zero to a multiple of `n` (the remainder takes `v`'s sign), which
/// cannot overflow.
fn step64_apply(v: i64, n: i32, _explicit: bool) -> Result<i64> {
    Ok(v - v % i64::from(n))
}

/// An integer argument.
fn int_arg(v: &Value) -> i64 {
    match v {
        Value::Int(n) => *n,
        _ => 0,
    }
}

struct Function {
    name: &'static str,
    args: Vec<&'static str>,
    result: &'static str,
    kernel: HostKernel,
}

/// Add the eleven types, their functions, the `i64`/`ord64` and `i64`/`step64` casts, the implicit
/// `label → text` cast and `ord64 + i64` to `b`.
pub fn register(mut b: EnvironmentBuilder) -> Result<EnvironmentBuilder> {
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
            kernel: Box::new(move |args| Ok(h.int_value(int_arg(&args[0])))),
        });
        fs.push(Function {
            name: "ord_value",
            args: vec![name],
            result: "i64",
            kernel: Box::new(|args| Ok(Value::Int(args[0].as_host_int().unwrap_or_default()))),
        });
    }
    let ord64 = types[2].handle();
    fs.push(Function {
        name: "ord_add",
        args: vec!["ord64", "i64"],
        result: "ord64",
        kernel: Box::new(move |args| {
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
            kernel: Box::new(move |args| {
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
            kernel: Box::new(|args| {
                Ok(Value::Bytea(
                    args[0].host_body().unwrap_or_default().to_vec(),
                ))
            }),
        });
    }
    // icase and opaque are varbytes types of the two kinds of host-types.md §2.3: icase compares by
    // a custom key (its text with ASCII letters lowered), opaque is not comparable.
    types.push(HostType::new("icase", COMPONENT_ID, text_input, text_output).with_key(icase_key));
    types.push(HostType::new("opaque", COMPONENT_ID, text_input, text_output).not_comparable());
    // label is a varbytes type of PostgreSQL's string category S, not preferred, with an implicit
    // cast to text: it unifies with text and fills a built-in text slot as varchar does.
    types.push(HostType::new("label", COMPONENT_ID, text_input, text_output).with_category('S'));
    fs.push(Function {
        name: "label_text",
        args: vec!["label"],
        result: "text",
        kernel: Box::new(|args| {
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
        kernel: Box::new(move |args| Ok(step64_handle.int_value(int_arg(&args[0])))),
    });
    fs.push(Function {
        name: "step_value",
        args: vec!["step64"],
        result: "i64",
        kernel: Box::new(|args| Ok(Value::Int(args[0].as_host_int().unwrap_or_default()))),
    });
    for t in types {
        b = b.register_type(t)?;
    }
    for f in fs {
        let id = format!("{COMPONENT_ID}/{}({})", f.name, f.args.join(","));
        let hf = HostFunction::new(f.name, f.args, f.result, f.kernel)
            .volatility(Volatility::Immutable)
            .cross_core(true)
            .component_id(id);
        b = b.register_function(hf)?;
    }
    b = b.register_cast("i64", "ord64", "ord64", CastContext::Assignment)?;
    b = b.register_cast("ord64", "i64", "ord_value", CastContext::Explicit)?;
    b = b.register_cast("label", "text", "label_text", CastContext::Implicit)?;
    b = b.register_operator("+", "ord_add", "ord64", "i64")?;
    b = b.register_cast("i64", "step64", "step64", CastContext::Assignment)?;
    b.register_cast("step64", "i64", "step_value", CastContext::Explicit)
}
