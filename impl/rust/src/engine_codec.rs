//! Type codecs (spec/functions/kernels.toml `[[codec]]`; spec/design/builtin-registration.md §3.6
//! item 1): the named engine kernels that supply a scalar type's text input and output and, for a
//! type that takes one, its type modifier's packing. Every built-in scalar type names its codec when
//! `register_builtins` registers it through `register_type`; a host type may name one whose row
//! says `host` ([`HostType::new_codec`](crate::HostType::new_codec)). The rows (name, type, class,
//! typmod, session input, host flag) are generated (kernels_gen.rs); the binding of a name to its
//! code is this file, hand-written (CLAUDE.md §5), and a unit test checks that every row has a
//! binder.

use std::sync::{Arc, OnceLock};

use crate::decimal::Decimal;
use crate::error::{EngineError, Result};
use crate::format::type_directory::{
    DECIMAL_TYPMOD, INTERVAL_TYPMOD, LENGTH_TYPMOD, PRECISION_TYPMOD, TypmodPacking,
};
use crate::host_type::{
    ClockLiteral, DecimalInput, DecimalOutput, DeclTypmod, FloatInput, FloatOutput, HostBoolInput,
    HostBoolOutput, HostIntInput, HostIntOutput, HostTypeInput, HostTypeOutput, InlineKind,
    InlineTypmod, IntervalInput, IntervalOutput, JsonbInput, JsonbOutput, SessionInput,
    StoredValid, StringInput, StringOutput, TypmodInput, WidthOfTypmod,
};
use crate::kernels_gen::{ENGINE_CODEC_ROWS, EngineCodecRow};
use crate::sqlstate::SqlState;
use crate::types::ScalarType;

/// A codec's bound code: the input and output of every value form it serves.
pub(crate) struct EngineCodec {
    pub(crate) row: &'static EngineCodecRow,
    // The host forms — a body (varbytes, bytes(n)), an integer or a boolean: what a host type naming
    // the codec takes, and what a body-held built-in (uuid, bytea) runs on.
    pub(crate) input: Option<HostTypeInput>,
    pub(crate) output: Option<HostTypeOutput>,
    pub(crate) int_input: Option<HostIntInput>,
    pub(crate) int_output: Option<HostIntOutput>,
    pub(crate) bool_input: Option<HostBoolInput>,
    pub(crate) bool_output: Option<HostBoolOutput>,
    // The inline forms of the built-in types whose values are not host values (layout-classes.md
    // §13.7): no host type takes them (the classes are not a host's to claim yet, or the codec has a
    // typmod or a session input).
    pub(crate) float_input: Option<FloatInput>,
    pub(crate) float_output: Option<FloatOutput>,
    pub(crate) string_input: Option<StringInput>,
    pub(crate) string_output: Option<StringOutput>,
    /// The value kind an inline-only codec's values take (text, bpchar, json and jsonpath for the
    /// string-valued ones, jsonb): its inline value form, which the type's values keep, a
    /// string-valued one's held and stored as the varbytes class's body (layout-classes.md §13.7 7g,
    /// 7j; builtin-registration.md §3.6 item 5).
    pub(crate) value_kind: Option<InlineKind>,
    /// The codec's cast rules (builtin-registration.md §3.6 item 5), its entry's, which the host
    /// cast branch and every literal read take. `session_input` is the input a cast or a literal
    /// reads under the session: `jsonpath_in` compiles under the session's casing table
    /// (jsonpath.md §2.3), and a per-row cast passes its meter, which the compile charges (§7);
    /// `None` reads `string_input`. It reads no time zone.
    pub(crate) session_input: Option<SessionInput>,
    /// The input a literal, a store, a cast from text or a bound parameter reads under the
    /// session's time zone: `timestamptz_in` reads an offset-less wall clock in the session zone
    /// and reports the consult (timezones.md §9.3) — the kernels row's `session_input`, which the
    /// type-level input (`int_input`, UTC) does not read; `None` for every other codec.
    pub(crate) zone_input: Option<crate::host_type::ZoneInput>,
    /// A cast of a value of the type into the type is its operand, with no cast node
    /// (PostgreSQL's), where an inline built-in's otherwise keeps its node (its cost).
    pub(crate) cast_identity_bare: bool,
    /// A bare string literal an `INSERT ... SELECT` list projects adapts to a column of the type,
    /// read by its input when the statement is analyzed (grammar.md §24) — the datetime codecs'. A
    /// built-in type whose codec does not say so takes the literal as text (42804) when its values
    /// are inline (`json`, `jsonb`, `jsonpath`), as PostgreSQL's unknown literal does not.
    pub(crate) select_literal: bool,
    /// The range a stored integer-class body of a built-in's inline values must hold, checked on read
    /// (`XX001`): `time`'s `0 ..= 24:00:00` (time.md §5); `None` for every other codec.
    pub(crate) stored_valid: Option<StoredValid>,
    /// Applies a declared typmod to a built-in's inline value: `time(p)` rounds to the precision
    /// (time.md §4), a qualified interval is cut to its qualifier and precision (interval.md §6.1);
    /// `None` for every other codec.
    pub(crate) inline_typmod: Option<InlineTypmod>,
    /// Reads text under a declared typmod, where that is not reading it and then applying the
    /// typmod: an interval literal or stored string is read under its qualifier (`'5'` is 5 hours
    /// under `HOUR`, interval.md §6.1). `None` for a codec whose typmod applies after the input.
    pub(crate) typmod_input: Option<TypmodInput>,
    /// Validates a declared typmod of a built-in with no scalar member (`time(p)`) by the codec's
    /// typmod rule; `None` for a codec whose types read theirs elsewhere.
    pub(crate) decl_typmod: Option<DeclTypmod>,
    /// Classifies a literal of the type that names the transaction clock rather than a value:
    /// `date`'s `'today'`, `'now'`, `'tomorrow'` and `'yesterday'` and its constant `'epoch'`
    /// (date.md §6), which a literal read takes ahead of the input (a STABLE node, never a folded
    /// constant); `None` for every other codec.
    pub(crate) clock_literal: Option<ClockLiteral>,
    pub(crate) jsonb_input: Option<JsonbInput>,
    pub(crate) jsonb_output: Option<JsonbOutput>,
    pub(crate) decimal_input: Option<DecimalInput>,
    pub(crate) decimal_output: Option<DecimalOutput>,
    pub(crate) interval_input: Option<IntervalInput>,
    pub(crate) interval_output: Option<IntervalOutput>,
    /// The codec's rule from a typmod to a table column's slot width (decimal's, layout-classes.md
    /// §14 item 11); `None` for every other codec.
    pub(crate) width_of_typmod: Option<WidthOfTypmod>,
    /// The codec's typmod packing into a type reference's `i32` and back (format.md *Type
    /// reference*, the row's typmod); `None` for a codec with none.
    pub(crate) packing: Option<TypmodPacking>,
    /// The codec's typmod rules as a host type naming it takes them (host-types.md §2.5,
    /// builtin-registration.md §7 step 6c item 6c): the precision rule's `typmod_in` (0 … 6, a
    /// larger one taken as 6), `(p)`, and the rounding of an integer-class value to `p` fractional
    /// digits (timestamp.md §8). `None` for a codec with another typmod or none.
    pub(crate) host_typmod: Option<crate::host_type::HostTypmod>,
    /// A float, decimal, interval or jsonb codec's input and output as a host type naming it takes
    /// them (builtin-registration.md §7 step 6c item 6d): over the class's built-in carrier value, a
    /// `float32_io` value rounded to binary32 as `f32`'s is. `None` for every other codec.
    pub(crate) host_class_input: Option<crate::host_class_lanes::ClassInput>,
    pub(crate) host_class_output: Option<crate::host_class_lanes::ClassOutput>,
    /// `interval_io`'s typmod input as a host type naming it takes it: text read under the
    /// precision (interval.md §6.1). `None` for every other codec.
    pub(crate) host_class_typmod_input: Option<crate::host_class_lanes::ClassTypmodInput>,
}

impl EngineCodec {
    /// Whether the codec has code for its class's value form.
    pub(crate) fn bound(&self) -> bool {
        self.input.is_some()
            || self.int_input.is_some()
            || self.bool_input.is_some()
            || self.float_input.is_some()
            || self.string_input.is_some()
            || self.jsonb_input.is_some()
            || self.decimal_input.is_some()
            || self.interval_input.is_some()
    }
}

/// Every bound codec, indexed like [`ENGINE_CODEC_ROWS`].
pub(crate) fn bound_codecs() -> &'static [EngineCodec] {
    static CODECS: OnceLock<Vec<EngineCodec>> = OnceLock::new();
    CODECS.get_or_init(|| ENGINE_CODEC_ROWS.iter().map(bind_codec).collect())
}

/// The codec named `name`, if any.
pub(crate) fn engine_codec_named(name: &str) -> Option<&'static EngineCodec> {
    bound_codecs().iter().find(|c| c.row.name == name)
}

/// The names of the type codecs a host type may name
/// ([`HostType::new_codec`](crate::HostType::new_codec)), in catalog order
/// (spec/functions/kernels.toml `[[codec]]` with `host = true`). The names are jed's public API.
pub fn engine_codecs() -> Vec<String> {
    ENGINE_CODEC_ROWS
        .iter()
        .filter(|r| r.host)
        .map(|r| r.name.to_string())
        .collect()
}

/// A host type's registration error for naming `codec`: `42883` for an unknown one, `0A000` for one
/// the catalog does not offer a host type (its class not yet a host's to claim, a typmod or a
/// session input: kernels.toml's `host` flag).
pub(crate) fn host_codec_error(type_name: &str, codec: &str) -> Result<()> {
    match engine_codec_named(codec) {
        None => Err(EngineError::new(
            SqlState::UndefinedFunction,
            format!("host type {type_name}: type codec \"{codec}\" does not exist"),
        )),
        Some(c) if !c.row.host => Err(EngineError::new(
            SqlState::FeatureNotSupported,
            format!("host type {type_name}: type codec {codec} is not offered to a host type"),
        )),
        Some(_) => Ok(()),
    }
}

/// Bind one codec row to its code by name, with its typmod packing from the row's typmod.
fn bind_codec(row: &'static EngineCodecRow) -> EngineCodec {
    let mut c = EngineCodec {
        row,
        input: None,
        output: None,
        int_input: None,
        int_output: None,
        bool_input: None,
        bool_output: None,
        float_input: None,
        float_output: None,
        string_input: None,
        string_output: None,
        value_kind: None,
        session_input: None,
        zone_input: None,
        cast_identity_bare: false,
        select_literal: false,
        stored_valid: None,
        inline_typmod: None,
        typmod_input: None,
        decl_typmod: None,
        clock_literal: None,
        jsonb_input: None,
        jsonb_output: None,
        decimal_input: None,
        decimal_output: None,
        interval_input: None,
        interval_output: None,
        width_of_typmod: None,
        packing: None,
        host_typmod: None,
        host_class_input: None,
        host_class_output: None,
        host_class_typmod_input: None,
    };
    bind_codec_code(&mut c);
    match row.typmod {
        "length" => c.packing = Some(LENGTH_TYPMOD),
        "decimal" => {
            c.packing = Some(DECIMAL_TYPMOD);
            c.width_of_typmod = Some(crate::host_type::decimal_width_of_typmod);
            // numeric(p,s) as a host type naming decimal_io takes it (§7 step 6c item 6d).
            c.host_typmod = Some(crate::host_type::HostTypmod {
                input: crate::host_type::HostTypmodReader::Integer(Arc::new(
                    decimal_host_typmod_in,
                )),
                output: Arc::new(decimal_host_typmod_out),
                apply: crate::host_type::HostTypmodApplyFn::Class(
                    crate::host_class_lanes::ClassLane::Decimal,
                    Arc::new(decimal_host_typmod_apply),
                ),
            });
        }
        "precision" => {
            c.packing = Some(PRECISION_TYPMOD);
            c.decl_typmod = Some(decl_precision_typmod);
            // time(p) rounds a time of day (time.md §4); its stored range is the codec's (A-3, §7
            // step 6c item 6d).
            let apply: crate::host_type::HostIntTypmodApply = if row.name == "time_io" {
                Arc::new(time_precision_typmod_apply)
            } else {
                Arc::new(precision_typmod_apply)
            };
            c.host_typmod = Some(crate::host_type::HostTypmod {
                input: crate::host_type::HostTypmodReader::Integer(Arc::new(precision_typmod_in)),
                output: Arc::new(|tm: i32| format!("({tm})")),
                apply: crate::host_type::HostTypmodApplyFn::Int(apply),
            });
        }
        // The interval rule: its qualifier and precision (interval.md §6.1), validated as the
        // precision rule's. A host type name takes no field qualifier, so a type naming
        // interval_io takes the precision alone (§7 step 6c item 6d).
        "interval" => {
            c.packing = Some(INTERVAL_TYPMOD);
            c.decl_typmod = Some(decl_precision_typmod);
            c.host_typmod = Some(crate::host_type::HostTypmod {
                input: crate::host_type::HostTypmodReader::Integer(Arc::new(precision_typmod_in)),
                output: Arc::new(|tm: i32| format!("({tm})")),
                apply: crate::host_type::HostTypmodApplyFn::Class(
                    crate::host_class_lanes::ClassLane::Interval,
                    Arc::new(interval_host_typmod_apply),
                ),
            });
            c.host_class_typmod_input = Some(Arc::new(interval_host_typmod_input));
        }
        _ => {}
    }
    bind_host_class_codec(&mut c);
    c
}

/// Give a float, decimal, interval or jsonb codec its input and output as a host type naming it
/// takes them (builtin-registration.md §7 step 6c item 6d): over the class's built-in carrier value,
/// a `float32_io` value rounded to binary32 as `f32`'s is.
fn bind_host_class_codec(c: &mut EngineCodec) {
    use crate::value::Value;
    if let (Some(input), Some(output)) = (c.float_input.clone(), c.float_output.clone()) {
        let f32 = c.row.class == crate::layout_gen::LayoutClass::Float32;
        c.host_class_input = Some(Arc::new(move |text: &str| {
            let f = input(text)?;
            Ok(if f32 {
                Value::Float32(f as f32)
            } else {
                Value::Float64(f)
            })
        }));
        c.host_class_output = Some(Arc::new(move |v: &Value| match v {
            Value::Float32(f) => output(f64::from(*f)),
            Value::Float64(f) => output(*f),
            _ => String::new(),
        }));
    } else if let (Some(input), Some(output)) = (c.decimal_input.clone(), c.decimal_output.clone())
    {
        c.host_class_input = Some(Arc::new(move |text: &str| Ok(Value::Decimal(input(text)?))));
        c.host_class_output = Some(Arc::new(move |v: &Value| match v {
            Value::Decimal(d) => output(d),
            _ => String::new(),
        }));
    } else if let (Some(input), Some(output)) =
        (c.interval_input.clone(), c.interval_output.clone())
    {
        c.host_class_input = Some(Arc::new(move |text: &str| {
            Ok(Value::Interval(input(text)?))
        }));
        c.host_class_output = Some(Arc::new(move |v: &Value| match v {
            Value::Interval(iv) => output(iv),
            _ => String::new(),
        }));
    } else if let (Some(input), Some(output)) = (c.jsonb_input.clone(), c.jsonb_output.clone()) {
        c.host_class_input = Some(Arc::new(move |text: &str| Ok(Value::Jsonb(input(text)?))));
        c.host_class_output = Some(Arc::new(move |v: &Value| match v {
            Value::Jsonb(n) => output(n),
            _ => String::new(),
        }));
    }
}

/// `numeric(p,s)`'s rule as a host `typmod_in` (decimal.md §2): the written modifiers as
/// [`crate::executor::validate_decimal_typmod`] reads them (`1 … 1000`, a scale of `−1000 … 1000`),
/// packed as a type reference packs `decimal`'s (`p << 16 | s` as an `i16`), never negative.
pub(crate) fn decimal_host_typmod_in(mods: &[i64]) -> Result<i32> {
    if mods.len() > 2 {
        return Err(EngineError::new(
            SqlState::SyntaxError,
            "a numeric type takes at most a precision and a scale",
        ));
    }
    let tm = crate::ast::TypeMod {
        precision: mods.first().copied(),
        scale: mods.get(1).copied(),
        ..Default::default()
    };
    let d = crate::executor::validate_decimal_typmod(&tm)?;
    Ok((DECIMAL_TYPMOD.pack)((Some(d), None, None)))
}

/// A packed `numeric(p,s)` typmod rendered, `(p,s)`.
pub(crate) fn decimal_host_typmod_out(tm: i32) -> String {
    match (DECIMAL_TYPMOD.unpack)(tm) {
        Some((Some(d), _, _)) => format!("({},{})", d.precision, d.scale),
        _ => format!("({tm})"),
    }
}

/// A decimal rounded to a packed `numeric(p,s)` typmod's scale with its precision checked (`22003`),
/// as a `numeric(p,s)` store or cast does, in every context.
pub(crate) fn decimal_host_typmod_apply(
    c: crate::value::Value,
    tm: i32,
    _explicit: bool,
) -> Result<crate::value::Value> {
    match (c, (DECIMAL_TYPMOD.unpack)(tm)) {
        (crate::value::Value::Decimal(d), Some((t @ Some(_), _, _))) => Ok(
            crate::value::Value::Decimal(crate::executor::coerce_decimal(d, t)?),
        ),
        (c, _) => Ok(c),
    }
}

/// An interval rounded to `tm` fractional digits (interval.md §6.1), in every context.
fn interval_host_typmod_apply(
    c: crate::value::Value,
    tm: i32,
    _explicit: bool,
) -> Result<crate::value::Value> {
    match c {
        crate::value::Value::Interval(iv) => Ok(crate::value::Value::Interval(
            crate::executor::adjust_interval_typmod(iv, Some(precision_temporal(tm)))?,
        )),
        c => Ok(c),
    }
}

/// Interval text read under precision `tm` (interval.md §6.1).
fn interval_host_typmod_input(text: &str, tm: i32) -> Result<crate::value::Value> {
    Ok(crate::value::Value::Interval(
        crate::interval::parse_interval_typmod(text, Some(precision_temporal(tm)))?,
    ))
}

/// The temporal typmod of precision `tm` with no field qualifier.
fn precision_temporal(tm: i32) -> crate::types::TemporalTypmod {
    crate::types::TemporalTypmod {
        fields: 0,
        precision: Some(tm as u8),
    }
}

/// A time of day's microseconds rounded to `tm` fractional digits (time.md §4), in every context.
fn time_precision_typmod_apply(v: i64, tm: i32, _explicit: bool) -> Result<i64> {
    Ok(crate::executor::adjust_time_typmod(
        v,
        Some(precision_temporal(tm)),
    ))
}

/// Set `c`'s code from its name. The inputs and outputs are PostgreSQL's typinput and typoutput as
/// each type's design doc states them, with their error texts.
fn bind_codec_code(c: &mut EngineCodec) {
    match c.row.name {
        "int16_io" => bind_int_codec(c, ScalarType::Int16),
        "int32_io" => bind_int_codec(c, ScalarType::Int32),
        "int64_io" => bind_int_codec(c, ScalarType::Int64),
        "bool_io" => {
            c.bool_input = Some(Arc::new(crate::executor::parse_bool_literal));
            c.bool_output = Some(Arc::new(|v: bool| if v { "t" } else { "f" }.to_string()));
        }
        "text_io" | "bpchar_io" => {
            // textin / bpcharin: a NUL byte is 22021 (an invalid sequence cannot reach a &str).
            // bpchar's padding is its length typmod's, applied where a use declares one (bpchar.md
            // §3).
            c.string_input = Some(Arc::new(|text: &str| {
                crate::executor::decode_utf8_text(text.as_bytes())
            }));
            c.string_output = Some(Arc::new(|v: &str| v.to_string()));
            c.value_kind = Some(if c.row.name == "bpchar_io" {
                InlineKind::Bpchar
            } else {
                InlineKind::Text
            });
        }
        "decimal_io" => {
            // numeric_in with the value caps of an unconstrained numeric (decimal.md §6);
            // numeric_out.
            c.decimal_input = Some(Arc::new(|text: &str| {
                crate::executor::parse_decimal_literal(text)?.check_cap()
            }));
            c.decimal_output = Some(Arc::new(Decimal::render));
        }
        "bytea_io" => {
            // byteain / byteaout (types.md §13).
            c.input = Some(Arc::new(crate::host_type::byteain));
            c.output = Some(Arc::new(|body: &[u8]| crate::value::render_bytea_hex(body)));
        }
        "uuid_io" => {
            // uuid_in / uuid_out (types.md §14).
            c.input = Some(Arc::new(|text: &str| {
                crate::host_type::uuid_in(text).map(|b| b.to_vec())
            }));
            c.output = Some(Arc::new(|body: &[u8]| match <&[u8; 16]>::try_from(body) {
                Ok(u) => crate::value::render_uuid(u),
                Err(_) => String::new(),
            }));
        }
        "timestamp_io" => {
            // A built-in timestamp's values keep their inline kind (`Value::Timestamp`), stored as
            // the int64 class's body; timestamp(p) rounds a value (timestamp.md §8).
            c.int_input = Some(Arc::new(crate::timestamp::parse_timestamp));
            c.int_output = Some(Arc::new(crate::timestamp::render_timestamp));
            c.value_kind = Some(InlineKind::Timestamp);
            c.select_literal = true;
            c.inline_typmod = Some(timestamp_inline_typmod);
        }
        "timestamptz_io" => {
            // timestamptz_in / timestamptz_out at the type level read no environment, so they take
            // the instant in UTC (the canonical +00); a cast, a literal, a store and a bound
            // parameter read the session zone (`zone_input`, the row's session_input, timestamp.md
            // §3). A built-in timestamptz's values keep their inline kind (`Value::Timestamptz`),
            // stored as the int64 class's body; timestamptz(p) rounds a value (timestamp.md §8).
            c.int_input = Some(Arc::new(|text: &str| {
                crate::timestamp::parse_timestamptz(text, &crate::timezone::ZoneRef::Fixed(0))
            }));
            c.int_output = Some(Arc::new(crate::timestamp::render_timestamptz));
            c.zone_input = Some(crate::timestamp::parse_timestamptz_in);
            c.value_kind = Some(InlineKind::Timestamptz);
            c.select_literal = true;
            c.inline_typmod = Some(timestamptz_inline_typmod);
        }
        "interval_io" => {
            // A built-in interval's values keep their inline kind (`Value::Interval`), stored in the
            // interval class; a declared qualifier or precision cuts a value (`inline_typmod`) and
            // reads a string under the qualifier (`typmod_input`, interval.md §6.1).
            c.interval_input = Some(Arc::new(crate::interval::parse_interval));
            c.interval_output = Some(Arc::new(crate::interval::render_interval));
            c.value_kind = Some(InlineKind::Interval);
            c.select_literal = true;
            c.inline_typmod = Some(interval_inline_typmod);
            c.typmod_input = Some(interval_typmod_input);
        }
        "float32_io" => {
            // float4in carried widened; float4out narrows it back (float.md §4, §9).
            c.float_input = Some(Arc::new(|text: &str| {
                crate::executor::parse_f32_literal(text).map(f64::from)
            }));
            c.float_output = Some(Arc::new(|v: f64| crate::value::render_float_pg(v, true)));
        }
        "float64_io" => {
            c.float_input = Some(Arc::new(crate::executor::parse_f64_literal));
            c.float_output = Some(Arc::new(|v: f64| crate::value::render_float_pg(v, false)));
        }
        "date_io" => {
            c.int_input = Some(Arc::new(|text: &str| {
                crate::date::parse_date(text).map(i64::from)
            }));
            // A date value is an i32 day count; the output takes it widened. A built-in date's
            // values keep their inline kind (`Value::Date`), stored as the int32 class's body; a
            // literal may name the transaction clock's day (date.md §6).
            c.int_output = Some(Arc::new(|v: i64| crate::date::render_date(v as i32)));
            c.value_kind = Some(InlineKind::Date);
            c.select_literal = true;
            c.clock_literal = Some(crate::date::date_clock_special);
        }
        "time_io" => {
            // A built-in time's values keep their inline kind (`Value::Time`), stored as the int64
            // class's body, which must hold a time of day (time.md §5).
            c.int_input = Some(Arc::new(crate::time::parse_time));
            c.int_output = Some(Arc::new(crate::time::render_time));
            c.value_kind = Some(InlineKind::Time);
            c.stored_valid = Some((0, crate::time::MICROS_PER_DAY));
            c.select_literal = true;
            c.inline_typmod = Some(time_inline_typmod);
        }
        "json_io" => {
            // json_in keeps the text verbatim once it is well formed (json.md §4).
            c.string_input = Some(Arc::new(|text: &str| {
                crate::json::validate_json(text)?;
                Ok(text.to_string())
            }));
            c.string_output = Some(Arc::new(|v: &str| v.to_string()));
            c.value_kind = Some(InlineKind::Json);
        }
        "jsonb_io" => {
            c.jsonb_input = Some(Arc::new(crate::json::jsonb_in));
            c.jsonb_output = Some(Arc::new(crate::json::jsonb_out));
            c.value_kind = Some(InlineKind::Jsonb);
        }
        "jsonpath_io" => {
            // jsonpath_in compiles under the ASCII casing table (the type-level input reads no
            // environment) and keeps the canonical render (jsonpath.md §2.3).
            c.string_input = Some(Arc::new(|text: &str| {
                Ok(crate::jsonpath::JsonPath::compile(text, None)?.render())
            }));
            c.string_output = Some(Arc::new(|v: &str| v.to_string()));
            c.value_kind = Some(InlineKind::JsonPath);
            // A cast or a literal compiles under the session's casing table (its like_regex `i`
            // flag folds the pattern), and a cast's per-row compile is metered as jsonpath_compile
            // (jsonpath.md §7). As PostgreSQL's, an identity cast is its operand.
            c.session_input = Some(crate::jsonpath::jsonpath_session_input);
            c.cast_identity_bare = true;
        }
        _ => {}
    }
}

/// The precision rule's declared typmod (`time(p)`, `timestamp(p)`): `0..6`.
fn decl_precision_typmod(tm: &crate::ast::TypeMod) -> Result<crate::executor::Typmod> {
    Ok(crate::executor::Typmod {
        temporal: Some(crate::executor::validate_temporal_typmod(tm)?),
        ..crate::executor::Typmod::NONE
    })
}

/// The precision rule as a host `typmod_in`: the written modifiers as [`decl_precision_typmod`]
/// reads them, its precision the typmod.
fn precision_typmod_in(mods: &[i64]) -> Result<i32> {
    let tm = crate::ast::TypeMod {
        precision: mods.first().copied(),
        scale: mods.get(1).copied(),
        ..Default::default()
    };
    let t = crate::executor::validate_temporal_typmod(&tm)?;
    Ok(i32::from(
        t.precision
            .unwrap_or(crate::timestamp::MAX_TIMESTAMP_PRECISION),
    ))
}

/// The precision rule as a host `typmod_apply`: a timestamp's or timestamptz's microseconds rounded
/// to `tm` fractional digits (timestamp.md §8), in every context.
fn precision_typmod_apply(v: i64, tm: i32, _explicit: bool) -> Result<i64> {
    crate::timestamp::adjust_timestamp_for_typmod(v, tm as u8)
}

/// `time(p)` over a time value: round to the precision (time.md §4).
fn time_inline_typmod(
    v: crate::value::Value,
    tm: &crate::executor::Typmod,
) -> Result<crate::value::Value> {
    match v {
        crate::value::Value::Time(t) if tm.temporal.is_some() => Ok(crate::value::Value::Time(
            crate::executor::adjust_time_typmod(t, tm.temporal),
        )),
        v => Ok(v),
    }
}

/// A `timestamp(p)` over a timestamp value: rounded to `p` fractional digits (timestamp.md §8).
fn timestamp_inline_typmod(
    v: crate::value::Value,
    tm: &crate::executor::Typmod,
) -> Result<crate::value::Value> {
    match v {
        crate::value::Value::Timestamp(m) if tm.temporal.is_some() => {
            Ok(crate::value::Value::Timestamp(
                crate::executor::adjust_timestamp_typmod(m, tm.temporal)?,
            ))
        }
        v => Ok(v),
    }
}

/// A `timestamptz(p)` over a timestamptz value: rounded to `p` fractional digits (timestamp.md §8).
fn timestamptz_inline_typmod(
    v: crate::value::Value,
    tm: &crate::executor::Typmod,
) -> Result<crate::value::Value> {
    match v {
        crate::value::Value::Timestamptz(m) if tm.temporal.is_some() => {
            Ok(crate::value::Value::Timestamptz(
                crate::executor::adjust_timestamp_typmod(m, tm.temporal)?,
            ))
        }
        v => Ok(v),
    }
}

/// A qualified or precise interval over an interval value: cut to the qualifier and precision
/// (interval.md §6.1).
fn interval_inline_typmod(
    v: crate::value::Value,
    tm: &crate::executor::Typmod,
) -> Result<crate::value::Value> {
    match v {
        crate::value::Value::Interval(iv) if tm.temporal.is_some() => {
            Ok(crate::value::Value::Interval(
                crate::executor::adjust_interval_typmod(iv, tm.temporal)?,
            ))
        }
        v => Ok(v),
    }
}

/// Interval text read under a declared qualifier and precision (interval.md §6.1): a bare field
/// reads as the qualifier's last field, then the value is cut to it.
fn interval_typmod_input(text: &str, tm: &crate::executor::Typmod) -> Result<crate::value::Value> {
    Ok(crate::value::Value::Interval(
        crate::interval::parse_interval_typmod(text, tm.temporal)?,
    ))
}

/// Bind an integer's int2in/int4in/int8in (the integer text input: types.md §5's 22P02 and 22003)
/// and its decimal-digit output.
fn bind_int_codec(c: &mut EngineCodec, s: ScalarType) {
    c.int_input = Some(Arc::new(move |text: &str| {
        crate::executor::parse_int_literal(text, s)
    }));
    c.int_output = Some(Arc::new(|v: i64| v.to_string()));
}

#[cfg(test)]
mod tests {
    use super::*;

    // Every codec row is bound.
    #[test]
    fn every_codec_is_bound() {
        for c in bound_codecs() {
            assert!(c.bound(), "codec {} has no binder", c.row.name);
            // The row's session_input is a zone input: the codec reads the session's time zone.
            assert_eq!(
                c.row.session_input,
                c.zone_input.is_some(),
                "codec {}: session_input vs zone input bound",
                c.row.name
            );
        }
    }

    // engine_codecs lists exactly the codecs a host may name, in catalog order.
    #[test]
    fn engine_codecs_enumeration() {
        assert_eq!(
            engine_codecs(),
            [
                "int16_io",
                "int32_io",
                "int64_io",
                "bool_io",
                "decimal_io",
                "bytea_io",
                "uuid_io",
                "timestamp_io",
                "timestamptz_io",
                "interval_io",
                "float32_io",
                "float64_io",
                "date_io",
                "time_io",
                "jsonb_io"
            ]
        );
    }
}
