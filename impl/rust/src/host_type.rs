//! Host types, host casts, host operators and host GiST opclasses (spec/design/host-types.md).
//!
//! A host type is a name, a layout class (host-types.md §2.1) and a text input and output. A value of
//! class `varbytes` or `bytes(n)` is a CANONICAL BODY — the byte string the input produces — one of
//! class `int16`/`int32`/`int64` an integer, and one of class `bool` a boolean; equality and order
//! are the class's (host-types.md §1), so the engine never calls host code to compare, hash or key a
//! value — unless a `varbytes` type registers a custom key (§2.3), whose bytes then order, equate
//! and key it, or registers as not comparable, so it has no equality or order at all. On disk a
//! value takes every byte rule of the built-in type of its class (§8); only the type descriptor
//! (code 25) is new. A host value carries its registered type, so it renders itself through the
//! type's output.

use std::collections::BTreeMap;
use std::sync::{Arc, Mutex, OnceLock};

use crate::decimal::Decimal;
use crate::error::{EngineError, Result};
use crate::executor::{GenSlot, Typmod};
use crate::interval::Interval;
use crate::json::JsonNode;
use crate::layout_gen::LayoutClass;
use crate::sqlstate::SqlState;
use crate::types::ScalarType;
use crate::value::Value;

/// A host type's text input (its `typinput`): text → canonical body, or an error, which is raised as
/// is (an input that rejects text raises `22P02` itself). Must be a pure function of the text.
pub type HostTypeInput = Arc<dyn Fn(&str) -> Result<Vec<u8>> + Send + Sync>;

/// A host type's text output (its `typoutput`): canonical body → text. Must be a pure function of
/// the body; it cannot fail.
pub type HostTypeOutput = Arc<dyn Fn(&[u8]) -> String + Send + Sync>;

/// An integer-class host type's text input (host-types.md §2.1): text → its value, or an error,
/// raised as for [`HostTypeInput`]. Must be a pure function of the text. A value outside the class's
/// range is the engine's check (`22003`).
pub type HostIntInput = Arc<dyn Fn(&str) -> Result<i64> + Send + Sync>;

/// An integer-class host type's text output: its value → text. Must be a pure function of the value.
pub type HostIntOutput = Arc<dyn Fn(i64) -> String + Send + Sync>;

/// A bool-class host type's text input (host-types.md §2.1): text → its value, or an error, raised
/// as for [`HostTypeInput`]. Must be a pure function of the text.
pub type HostBoolInput = Arc<dyn Fn(&str) -> Result<bool> + Send + Sync>;

/// A bool-class host type's text output: its value → text. Must be a pure function of the value.
pub type HostBoolOutput = Arc<dyn Fn(bool) -> String + Send + Sync>;

/// A preloaded float's text input (layout-classes.md §13.7 7f): `float4in`/`float8in`, an `f32`'s
/// value carried as the `f64` of its binary32 value. Crate-private: no host type claims a float
/// class.
pub(crate) type FloatInput = Arc<dyn Fn(&str) -> Result<f64> + Send + Sync>;

/// A preloaded float's text output: `float4out`/`float8out`, the shortest round trip (float.md §9),
/// an `f32`'s value narrowed on the way out.
pub(crate) type FloatOutput = Arc<dyn Fn(f64) -> String + Send + Sync>;

/// The text input of a preloaded type whose inline value is a string (layout-classes.md §13.7 7g,
/// 7j): `textin`/`bpcharin`, the UTF-8 check (`22021`) over the text as written; `json_in`, the
/// well-formedness check with the text kept verbatim; `jsonpath_in`, the compiler and the canonical
/// render. Crate-private: its values stay inline ([`Value::Text`], [`Value::Bpchar`],
/// [`Value::Json`], [`Value::JsonPath`]), never bodies, so it has no API type.
pub(crate) type StringInput = Arc<dyn Fn(&str) -> Result<String> + Send + Sync>;

/// A codec's session input (builtin-registration.md §3.6 item 5): the input a cast or a literal reads
/// under the session, its casing table given (`None`: the ASCII table) and, for a per-row cast, its
/// meter, which the read charges — `jsonpath_in` compiling with the session's `like_regex` folding
/// (jsonpath.md §2.3, §7). Its result is the canonical string of the type's string-valued kind.
pub(crate) type SessionInput = fn(
    &str,
    Option<&crate::collation::PropertyTable>,
    Option<&mut crate::cost::Meter>,
) -> Result<String>;

/// A codec's stored range (builtin-registration.md §3.6 item 5): the inclusive bounds an
/// integer-class body of the type's inline values must hold, checked where one is read from storage
/// (`time`'s `0 ..= 24:00:00`, `XX001` otherwise — time.md §5). Data, not a callback: it is asked
/// per stored value.
pub(crate) type StoredValid = (i64, i64);

/// A codec's rule applying a declared typmod to an inline value of the type (`time(p)` rounds,
/// time.md §4).
pub(crate) type InlineTypmod = fn(Value, &crate::executor::Typmod) -> Result<Value>;

/// A codec's declared-typmod rule: validates a typmod declared on a built-in with no scalar member
/// (`time(p)`: the precision rule, `0..6`).
pub(crate) type DeclTypmod = fn(&crate::ast::TypeMod) -> Result<crate::executor::Typmod>;

/// A codec's input under a declared typmod (an interval read under its qualifier, interval.md
/// §6.1), where reading the text and then applying the typmod would differ.
pub(crate) type TypmodInput = fn(&str, &crate::executor::Typmod) -> Result<Value>;

/// A codec's classification of a literal naming the transaction clock rather than a value (date.md
/// §6): `date`'s `'today'`, `'now'`, `'tomorrow'` and `'yesterday'` (the day offset from the clock's
/// day in the session zone, `false`) and its constant `'epoch'` (`true`), which a literal read takes
/// ahead of the input (a STABLE node, never a folded constant); `None` for any other text.
pub(crate) type ClockLiteral = fn(&str) -> Option<(i32, bool)>;

/// A codec's input under the session's time zone (`timestamptz_in`'s, the kernels row's
/// `session_input`): the text read as an instant, an offset-less wall clock in `zone`, and whether it
/// consulted the zone (timezones.md §9.3). The caller records the consult.
pub(crate) type ZoneInput = fn(&str, &crate::timezone::ZoneRef) -> Result<(i64, bool)>;

/// A preloaded string-valued type's text output: `textout`/`bpcharout`/`json_out`/`jsonpath_out`,
/// the text itself.
pub(crate) type StringOutput = Arc<dyn Fn(&str) -> String + Send + Sync>;

/// The inline value form an inline-only codec's values take, which the type's values keep (its
/// codec names it): [`Value::Text`], [`Value::Bpchar`], [`Value::Json`] and [`Value::JsonPath`] for
/// the string-valued ones, held and stored as the varbytes class's body, [`Value::Jsonb`], and
/// [`Value::Time`], held and stored as the int64 class's body (layout-classes.md §13.7 7g, 7j;
/// builtin-registration.md §3.6 item 5).
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub(crate) enum InlineKind {
    Text,
    Bpchar,
    Json,
    JsonPath,
    Jsonb,
    Time,
    Interval,
    Date,
    Timestamp,
    Timestamptz,
}

impl InlineKind {
    /// The value of this string-valued kind holding `s`.
    pub(crate) fn string_value(self, s: String) -> Value {
        match self {
            InlineKind::Bpchar => Value::Bpchar(s),
            InlineKind::Json => Value::Json(s),
            InlineKind::JsonPath => Value::JsonPath(s),
            InlineKind::Text => Value::Text(s),
            InlineKind::Jsonb
            | InlineKind::Time
            | InlineKind::Interval
            | InlineKind::Date
            | InlineKind::Timestamp
            | InlineKind::Timestamptz => {
                unreachable!("jsonb's and the datetime types' values are not strings")
            }
        }
    }

    /// Whether `v` is of this kind.
    pub(crate) fn holds(self, v: &Value) -> bool {
        matches!(
            (self, v),
            (InlineKind::Text, Value::Text(_))
                | (InlineKind::Bpchar, Value::Bpchar(_))
                | (InlineKind::Json, Value::Json(_))
                | (InlineKind::JsonPath, Value::JsonPath(_))
                | (InlineKind::Jsonb, Value::Jsonb(_))
                | (InlineKind::Time, Value::Time(_))
                | (InlineKind::Interval, Value::Interval(_))
                | (InlineKind::Date, Value::Date(_))
                | (InlineKind::Timestamp, Value::Timestamp(_))
                | (InlineKind::Timestamptz, Value::Timestamptz(_))
        )
    }
}

/// The preloaded `jsonb`'s text input (layout-classes.md §13.7 7j): `jsonb_in`, the canonicalized
/// node tree. Crate-private: its values stay inline ([`Value::Jsonb`]) and no host type claims the
/// class `jsonb`, so it has no API type.
pub(crate) type JsonbInput = Arc<dyn Fn(&str) -> Result<JsonNode> + Send + Sync>;

/// The preloaded `jsonb`'s text output: `jsonb_out`, the canonical rendering.
pub(crate) type JsonbOutput = Arc<dyn Fn(&JsonNode) -> String + Send + Sync>;

/// The preloaded `decimal`'s text input (layout-classes.md §13.7 7h): `numeric_in` with no typmod,
/// the decimal literal parse plus the unconstrained value caps. Crate-private: its values stay
/// inline ([`Value::Decimal`]) and no host type claims the class, so it has no API type.
pub(crate) type DecimalInput = Arc<dyn Fn(&str) -> Result<Decimal> + Send + Sync>;

/// The preloaded `decimal`'s text output: `numeric_out`, the value at its display scale.
pub(crate) type DecimalOutput = Arc<dyn Fn(&Decimal) -> String + Send + Sync>;

/// The preloaded `interval`'s text input (layout-classes.md §13.7 7h): `interval_in` with no typmod.
/// Crate-private: its values stay inline ([`Value::Interval`]) and no host type claims the class.
pub(crate) type IntervalInput = Arc<dyn Fn(&str) -> Result<Interval> + Send + Sync>;

/// The preloaded `interval`'s text output: `interval_out` (`IntervalStyle = postgres`).
pub(crate) type IntervalOutput = Arc<dyn Fn(&Interval) -> String + Send + Sync>;

/// A type's rule from a declared typmod to the stored width of a table column's slot
/// (layout-classes.md §14 item 11; §13.7 7h item 2): 0 keeps the class's variable-width codec.
/// Read once per column when its stored type is built ([`crate::catalog::store_col_type`]), never
/// per value.
pub(crate) type WidthOfTypmod = fn(Typmod) -> u8;

/// A host type's custom key (spec/design/host-types.md §2.3): a total function of a value's body
/// whose bytes order and equate the type's values. It cannot fail.
pub type HostTypeKey = Arc<dyn Fn(&[u8]) -> Vec<u8> + Send + Sync>;

/// A host type's `typmod_in` (spec/design/host-types.md §2.5): the integer modifiers written after
/// the type's name (`bounded(3)`: `[3]`) → its typmod, a non-negative `i32`, or an error, raised as
/// is. Must be a pure function of the modifiers.
pub type HostTypmodIn = Arc<dyn Fn(&[i64]) -> Result<i32> + Send + Sync>;

/// [`HostTypmodIn`] for modifiers accepting identifiers. Integers use canonical decimal text,
/// bare identifiers are folded and quoted identifiers keep their case.
pub type HostTextTypmodIn = Arc<dyn Fn(&[String]) -> Result<i32> + Send + Sync>;

#[derive(Clone)]
pub(crate) enum HostTypmodReader {
    Integer(HostTypmodIn),
    Text(HostTextTypmodIn),
}

/// A host type's `typmod_out`: a typmod → the text that follows the type's name (`(3)`). Must be a
/// pure function of the typmod; it cannot fail.
pub type HostTypmodOut = Arc<dyn Fn(i32) -> String + Send + Sync>;

/// A bytes-class host type's `typmod_apply` (spec/design/host-types.md §2.5): a value's body, a
/// typmod and whether the context is explicit (a cast or typed literal; false for a store into a
/// column, field, domain or array element declared with it) → the body coerced to the typmod, or an
/// error. Must be a pure function of its arguments.
pub type HostTypmodApply = Arc<dyn Fn(&[u8], i32, bool) -> Result<Vec<u8>> + Send + Sync>;

/// [`HostTypmodApply`] for an integer-class host type: it takes and returns the value.
pub type HostIntTypmodApply = Arc<dyn Fn(i64, i32, bool) -> Result<i64> + Send + Sync>;

/// A bytes-class host type's typmod-aware input (spec/design/host-types.md §2.5), PostgreSQL's
/// `typinput(text, typioparam, typmod)`: text and a declared typmod → the canonical body. It replaces
/// the input followed by `typmod_apply` wherever text is read into a use declared with a typmod. Must
/// be a pure function of its arguments; its errors are raised as the input's are.
pub type HostTypmodInput = Arc<dyn Fn(&str, i32) -> Result<Vec<u8>> + Send + Sync>;

/// [`HostTypmodInput`] for an integer-class host type: it returns the value.
pub type HostIntTypmodInput = Arc<dyn Fn(&str, i32) -> Result<i64> + Send + Sync>;

/// A bytes-class host type's session-reading input (spec/design/host-types.md §5.1): it reads text
/// as [`HostTypeInput`] does, and may read the session time zone, the input collation and the
/// transaction clock through the context ([`HostContext::time_zone_offset`],
/// [`HostContext::collation`], [`HostContext::transaction_time`]), which makes the type's input
/// STABLE, as `timestamptz`'s is. It must be a pure function of its arguments and what it reads
/// through the context; the random source is not readable (SQLSTATE `38004`).
///
/// [`HostContext::time_zone_offset`]: crate::HostContext::time_zone_offset
/// [`HostContext::collation`]: crate::HostContext::collation
/// [`HostContext::transaction_time`]: crate::HostContext::transaction_time
pub type HostSessionInput =
    Arc<dyn Fn(&mut crate::HostContext<'_>, &str) -> Result<Vec<u8>> + Send + Sync>;

/// [`HostSessionInput`] for an integer-class host type: it returns the value.
pub type HostIntSessionInput =
    Arc<dyn Fn(&mut crate::HostContext<'_>, &str) -> Result<i64> + Send + Sync>;

/// A bytes-class host type's typmod-aware input that reads the session: a [`HostTypmodInput`] taking
/// the context of a [`HostSessionInput`].
pub type HostSessionTypmodInput =
    Arc<dyn Fn(&mut crate::HostContext<'_>, &str, i32) -> Result<Vec<u8>> + Send + Sync>;

/// [`HostSessionTypmodInput`] for an integer-class host type.
pub type HostIntSessionTypmodInput =
    Arc<dyn Fn(&mut crate::HostContext<'_>, &str, i32) -> Result<i64> + Send + Sync>;

/// A registered typmod-aware input (host-types.md §2.5, builtin-registration.md §7 step 6c item 6c,
/// A-2) in its lane's form, pure or reading the session.
#[derive(Clone)]
pub(crate) enum HostTypmodRead {
    Bytes(HostTypmodInput),
    Int(HostIntTypmodInput),
    SessionBytes(HostSessionTypmodInput),
    SessionInt(HostIntSessionTypmodInput),
    /// A carried class's codec typmod input over its class's built-in value (interval_io's,
    /// builtin-registration.md §7 step 6c item 6d); only a codec gives one.
    Class(crate::host_class_lanes::ClassTypmodInput),
}

impl HostTypmodRead {
    /// Whether the input reads the session (its registration's STABLE form).
    pub(crate) fn reads_session(&self) -> bool {
        matches!(
            self,
            HostTypmodRead::SessionBytes(_) | HostTypmodRead::SessionInt(_)
        )
    }

    /// Whether the input is in the integer lane's form.
    fn integer(&self) -> bool {
        matches!(self, HostTypmodRead::Int(_) | HostTypmodRead::SessionInt(_))
    }
}

/// A registered session-reading input (host-types.md §5.1, C2) in its lane's form.
#[derive(Clone)]
pub(crate) enum HostSessionRead {
    Bytes(HostSessionInput),
    Int(HostIntSessionInput),
}

/// A registered type modifier's three functions (host-types.md §2.5).
#[derive(Clone)]
pub(crate) struct HostTypmod {
    pub(crate) input: HostTypmodReader,
    pub(crate) output: HostTypmodOut,
    pub(crate) apply: HostTypmodApplyFn,
}

/// A `typmod_apply` in its class's form.
#[derive(Clone)]
pub(crate) enum HostTypmodApplyFn {
    Bytes(HostTypmodApply),
    Int(HostIntTypmodApply),
    /// A float, decimal, interval or jsonb class's, over its class's built-in carrier value
    /// (builtin-registration.md §7 step 6c item 6d), registered in `lane`'s form.
    Class(
        crate::host_class_lanes::ClassLane,
        crate::host_class_lanes::ClassTypmodApply,
    ),
}

/// The layout class of an integer host type: the width its values are stored in
/// (spec/design/host-types.md §2.1).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum HostIntClass {
    /// Values from -32768 to 32767, stored in two bytes.
    Int16,
    /// Values from -2147483648 to 2147483647, stored in four bytes.
    Int32,
    /// Any `i64`, stored in eight bytes.
    Int64,
}

/// A layout class a class rule names (spec/design/host-types.md §2.1, §2.5; layout-classes.md
/// §13.7 7i). A rule may name only a class of its type's registered value form: `Int16`, `Int32` or
/// `Int64` for an integer type, `Bytes(n)` (`1 ≤ n ≤ 255`) or `Varbytes` for a bytes type. `Bool`
/// names the bool class, which no rule may name.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum HostClass {
    /// Values from -32768 to 32767, stored in two bytes.
    Int16,
    /// Values from -2147483648 to 2147483647, stored in four bytes.
    Int32,
    /// Any `i64`, stored in eight bytes.
    Int64,
    /// Values of exactly `n` bytes.
    Bytes(usize),
    /// Values of bytes of any length.
    Varbytes,
    /// Booleans.
    Bool,
}

impl std::fmt::Display for HostClass {
    /// The class as jed's messages name it: `int16`, `bytes(3)`, `varbytes`, ….
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            HostClass::Int16 => f.write_str("int16"),
            HostClass::Int32 => f.write_str("int32"),
            HostClass::Int64 => f.write_str("int64"),
            HostClass::Bytes(n) => write!(f, "bytes({n})"),
            HostClass::Varbytes => f.write_str("varbytes"),
            HostClass::Bool => f.write_str("bool"),
        }
    }
}

/// A type's class rule (spec/design/host-types.md §2.5; layout-classes.md §13.7 7i): the layout
/// class a use declared with `typmod` stores in. It must be a pure function of `typmod` and may name
/// only a class of the registered class's value form.
pub type HostClassRule = Arc<dyn Fn(i32) -> HostClass + Send + Sync>;

/// A host GiST opclass's leaf key: one stored body → its bound.
pub type HostGistLeafKey = Arc<dyn Fn(&[u8]) -> Vec<u8> + Send + Sync>;

/// A host GiST opclass's union: a bound covering both bounds.
pub type HostGistUnion = Arc<dyn Fn(&[u8], &[u8]) -> Vec<u8> + Send + Sync>;

/// A host GiST opclass's consistent: could a row whose value lies under `bound` satisfy
/// `value SYMBOL query`? It may answer true too often (the row is rechecked), never false wrongly.
pub type HostGistConsistent = Arc<dyn Fn(&[u8], &str, &Value) -> bool + Send + Sync>;

/// A host GIN opclass's value extraction (builtin-registration.md §7 step 7e): the terms of one
/// stored value, in any order (duplicates are dropped).
pub type HostGinExtractValue = Arc<dyn Fn(&[u8]) -> Vec<Vec<u8>> + Send + Sync>;

/// A host GIN opclass's query extraction: the terms a row must hold to satisfy
/// `value SYMBOL query`, and how they combine.
pub type HostGinExtractQuery =
    Arc<dyn Fn(&str, &Value) -> (Vec<Vec<u8>>, GinSearchMode) + Send + Sync>;

/// How a host GIN opclass's query terms combine (builtin-registration.md §7 step 7e; PostgreSQL's
/// GIN search modes).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum GinSearchMode {
    /// A row holding any of the terms is a candidate; no terms match nothing.
    Any,
    /// A row holding every term is a candidate; no terms make every row one.
    All,
    /// Every row is a candidate (the index cannot narrow the query).
    Everything,
}

/// A scalar type written by the host that SQL can store, compare, index and cast
/// (spec/design/host-types.md §2). Create one with [`HostType::new`] and register it with
/// [`EnvironmentBuilder::register_type`](crate::EnvironmentBuilder::register_type) before the
/// functions, casts and operators that name it.
///
/// A host type's values are byte strings (bodies) its input produces. Two values are equal when their
/// bodies are equal, and they sort by their bodies' bytes, so design the body to sort the way the type
/// should — or give a `varbytes` type a custom key ([`HostType::with_key`]) to compare by, or make it
/// [`not_comparable`](HostType::not_comparable). The database records the type's name, component identity and version wherever it stores
/// the type; a database whose recorded identity no longer matches the registered type treats the type
/// as unavailable (SQLSTATE `XX002` for statements that touch it).
#[derive(Clone)]
pub struct HostType {
    pub(crate) name: String,
    pub(crate) component_id: String,
    pub(crate) version: u32,
    /// The layout class (host-types.md §2.1): `Varbytes` unless built by [`HostType::new_bytes`]
    /// (`Bytes`, with `width`), [`HostType::new_int`] or [`HostType::new_bool`].
    pub(crate) class: LayoutClass,
    /// A `bytes(n)` type's `n`, unchecked until registration (`22023` outside 1 … 255).
    pub(crate) width: usize,
    /// The input and output of a bytes class (`varbytes`, `bytes(n)`).
    pub(crate) input: Option<HostTypeInput>,
    pub(crate) output: Option<HostTypeOutput>,
    /// The input and output of an integer class.
    pub(crate) int_input: Option<HostIntInput>,
    pub(crate) int_output: Option<HostIntOutput>,
    /// The input and output of the bool class.
    pub(crate) bool_input: Option<HostBoolInput>,
    pub(crate) bool_output: Option<HostBoolOutput>,
    /// A custom key ([`HostType::with_key`]) and a non-comparable type
    /// ([`HostType::not_comparable`]), host-types.md §2.3; registration rejects both together or
    /// either off `varbytes`.
    pub(crate) key: Option<HostTypeKey>,
    pub(crate) not_comparable: bool,
    /// PostgreSQL's `typcategory` and `typispreferred` (host-types.md §2.4): `'U'` and false unless
    /// [`HostType::with_category`] / [`HostType::preferred`] set them.
    pub(crate) category: char,
    pub(crate) preferred: bool,
    /// The type modifier ([`HostType::with_typmod`] / [`HostType::with_int_typmod`],
    /// host-types.md §2.5); `None` when the type takes none.
    pub(crate) typmod: Option<HostTypmod>,
    /// The class rule ([`HostType::with_class_rule`], layout-classes.md §13.7 7i): the class a use
    /// with a typmod takes; `None` when every use takes the registered class.
    pub(crate) class_rule: Option<HostClassRule>,
    /// The typmod-aware input ([`HostType::with_typmod_input`] and its forms, host-types.md §2.5);
    /// `None` when the type has none.
    pub(crate) typmod_read: Option<HostTypmodRead>,
    /// The session-reading input ([`HostType::with_session_input`] /
    /// [`HostType::with_int_session_input`], host-types.md §5.1), which replaces the input the type
    /// was built with wherever text is read; `None` when the type's input reads no session.
    pub(crate) session_read: Option<HostSessionRead>,
    /// The named type codec (spec/functions/kernels.toml `[[codec]]`) the type's input and output
    /// come from — [`HostType::new_codec`]'s, or a built-in type's (builtin-registration.md §3.6
    /// item 1); `None` for a type with its own callbacks.
    pub(crate) codec: Option<String>,
    /// The scalars.toml row of one of jed's own types, registered by `register_builtins` under the
    /// reserved component (builtin-registration.md §3.6, D5, D6); `None` for a host type. Its family
    /// binding, its inline value form and its role are fields a host type does not set (§5).
    pub(crate) builtin: Option<&'static crate::layout_gen::ScalarLayoutRow>,
    /// A built-in type's one process-wide entry (§3.6 item 2): `register_type` registers it in every
    /// environment, so a built-in's entry is the same object everywhere.
    pub(crate) interned: Option<HostEntry>,
    /// The input and output of a type of the float32, float64, decimal, interval or jsonb class
    /// ([`HostType::new_float`], …; builtin-registration.md §7 step 6c item 6d), over its class's
    /// built-in carrier value.
    pub(crate) class_input: Option<crate::host_class_lanes::ClassInput>,
    pub(crate) class_output: Option<crate::host_class_lanes::ClassOutput>,
    /// An integer-class type's stored-range check ([`HostType::with_stored_range`], A-3): a value
    /// decoded from storage it rejects is `XX001`.
    pub(crate) stored_range: Option<crate::host_class_lanes::HostStoredRange>,
}

impl HostType {
    /// A host type named `name` (a lowercase SQL identifier) with the given component identity — a
    /// stable string naming the implementation, such as `"com.example/inet"` — and text input and
    /// output. Its version starts at 0. Its values are byte strings of any length (layout class
    /// `varbytes`).
    pub fn new(
        name: impl Into<String>,
        component_id: impl Into<String>,
        input: impl Fn(&str) -> Result<Vec<u8>> + Send + Sync + 'static,
        output: impl Fn(&[u8]) -> String + Send + Sync + 'static,
    ) -> Self {
        HostType {
            name: name.into(),
            component_id: component_id.into(),
            version: 0,
            class: LayoutClass::Varbytes,
            width: 0,
            input: Some(Arc::new(input)),
            output: Some(Arc::new(output)),
            int_input: None,
            int_output: None,
            bool_input: None,
            bool_output: None,
            key: None,
            not_comparable: false,
            category: 'U',
            preferred: false,
            typmod: None,
            class_rule: None,
            typmod_read: None,
            session_read: None,
            codec: None,
            builtin: None,
            interned: None,
            class_input: None,
            class_output: None,
            stored_range: None,
        }
    }

    /// A host type whose values are exactly `n` bytes (layout class `bytes(n)`, `1 ≤ n ≤ 255`;
    /// spec/design/host-types.md §2.1). Its values are stored, keyed and indexed as a fixed-width
    /// column, as `uuid`'s 16 bytes are, and compare bytewise. `input` must return `n` bytes.
    pub fn new_bytes(
        name: impl Into<String>,
        component_id: impl Into<String>,
        n: usize,
        input: impl Fn(&str) -> Result<Vec<u8>> + Send + Sync + 'static,
        output: impl Fn(&[u8]) -> String + Send + Sync + 'static,
    ) -> Self {
        let mut t = HostType::new(name, component_id, input, output);
        t.class = LayoutClass::Bytes;
        t.width = n;
        t
    }

    /// A host type whose values are integers of the given class (spec/design/host-types.md §2.1).
    /// Its values are stored, keyed and indexed as the built-in integer of that width is, and
    /// compare numerically. Build values with [`HostTypeHandle::int_value`] or [`Value::host_int`]
    /// and read them with [`Value::as_host_int`].
    pub fn new_int(
        name: impl Into<String>,
        component_id: impl Into<String>,
        class: HostIntClass,
        input: impl Fn(&str) -> Result<i64> + Send + Sync + 'static,
        output: impl Fn(i64) -> String + Send + Sync + 'static,
    ) -> Self {
        HostType {
            name: name.into(),
            component_id: component_id.into(),
            version: 0,
            class: match class {
                HostIntClass::Int16 => LayoutClass::Int16,
                HostIntClass::Int32 => LayoutClass::Int32,
                HostIntClass::Int64 => LayoutClass::Int64,
            },
            width: 0,
            input: None,
            output: None,
            int_input: Some(Arc::new(input)),
            int_output: Some(Arc::new(output)),
            bool_input: None,
            bool_output: None,
            key: None,
            not_comparable: false,
            category: 'U',
            preferred: false,
            typmod: None,
            class_rule: None,
            typmod_read: None,
            session_read: None,
            codec: None,
            builtin: None,
            interned: None,
            class_input: None,
            class_output: None,
            stored_range: None,
        }
    }

    /// A host type whose values are booleans (layout class `bool`, spec/design/host-types.md §2.1).
    /// Its values are stored, keyed and indexed as the built-in `boolean` is, false before true, but
    /// it is not `boolean`: `WHERE` and the other places that need a boolean do not take it. Build
    /// values with [`HostTypeHandle::bool_value`] or [`Value::host_bool`] and read them with
    /// [`Value::as_host_bool`].
    pub fn new_bool(
        name: impl Into<String>,
        component_id: impl Into<String>,
        input: impl Fn(&str) -> Result<bool> + Send + Sync + 'static,
        output: impl Fn(bool) -> String + Send + Sync + 'static,
    ) -> Self {
        HostType {
            name: name.into(),
            component_id: component_id.into(),
            version: 0,
            class: LayoutClass::Bool,
            width: 0,
            input: None,
            output: None,
            int_input: None,
            int_output: None,
            bool_input: Some(Arc::new(input)),
            bool_output: Some(Arc::new(output)),
            key: None,
            not_comparable: false,
            category: 'U',
            preferred: false,
            typmod: None,
            class_rule: None,
            typmod_read: None,
            session_read: None,
            codec: None,
            builtin: None,
            interned: None,
            class_input: None,
            class_output: None,
            stored_range: None,
        }
    }

    /// A host type whose text input and output are the named engine type codec
    /// (spec/functions/kernels.toml `[[codec]]`, spec/design/builtin-registration.md §3.6 item 1),
    /// such as `"date_io"`: its layout class is the codec's, and its values are of that class's host
    /// form — a body for `bytes(n)` and `varbytes`, an integer for an integer class, a boolean for
    /// `bool`. [`engine_codecs`](crate::engine_codecs) lists the codecs offered; naming one that does
    /// not exist is SQLSTATE `42883` at registration, and one not offered to a host type (its class
    /// not yet a host's, or it has a type modifier or reads the session) `0A000`.
    pub fn new_codec(
        name: impl Into<String>,
        component_id: impl Into<String>,
        codec: impl Into<String>,
    ) -> Self {
        let codec = codec.into();
        let (class, width) = match crate::engine_codec::engine_codec_named(&codec) {
            Some(c) => (c.row.class, usize::from(c.row.param)),
            None => (LayoutClass::Varbytes, 0),
        };
        HostType {
            name: name.into(),
            component_id: component_id.into(),
            version: 0,
            class,
            width,
            input: None,
            output: None,
            int_input: None,
            int_output: None,
            bool_input: None,
            bool_output: None,
            key: None,
            not_comparable: false,
            category: 'U',
            preferred: false,
            typmod: None,
            class_rule: None,
            typmod_read: None,
            session_read: None,
            codec: Some(codec),
            builtin: None,
            interned: None,
            class_input: None,
            class_output: None,
            stored_range: None,
        }
    }

    /// Set the type's version (default 0). Increase it whenever a change to the body format or its
    /// byte order would make stored values or index entries wrong.
    pub fn with_version(mut self, v: u32) -> Self {
        self.version = v;
        self
    }

    /// Make the type compare by a custom key instead of its body (spec/design/host-types.md §2.3):
    /// two values are equal iff their keys are equal, and one sorts before another iff its key is
    /// bytewise smaller. The key must be a total, pure function of the body. A `varbytes` type
    /// only.
    pub fn with_key(mut self, key: impl Fn(&[u8]) -> Vec<u8> + Send + Sync + 'static) -> Self {
        self.key = Some(Arc::new(key));
        self
    }

    /// Set the type's category (spec/design/host-types.md §2.4), PostgreSQL's `typcategory`: one
    /// printable ASCII character, `'U'` (user-defined) by default. The upper-case letters are
    /// PostgreSQL's own categories (`N` numeric, `S` string, `I` network, …), and a type may claim one
    /// to join it. The category steers which host candidate an unknown argument selects and how the
    /// type unifies with others in `CASE`, `COALESCE`, `VALUES` and set operations. Registration
    /// rejects a character outside `0x20`–`0x7E` (SQLSTATE `22023`).
    pub fn with_category(mut self, c: char) -> Self {
        self.category = c;
        self
    }

    /// Mark the type as a preferred type of its category (spec/design/host-types.md §2.4),
    /// PostgreSQL's `typispreferred`, as `text` is among the string types.
    pub fn preferred(mut self) -> Self {
        self.preferred = true;
        self
    }

    /// Make the type have no equality or order, as `json` has none (spec/design/host-types.md
    /// §2.3): comparisons, `DISTINCT`, `GROUP BY`, `ORDER BY` and keys over it are errors. A
    /// `varbytes` type only.
    pub fn not_comparable(mut self) -> Self {
        self.not_comparable = true;
        self
    }

    /// Give a bytes-class type (`varbytes` or `bytes(n)`) a type modifier, as `varchar(n)` has one
    /// (spec/design/host-types.md §2.5): `input` reads the modifiers written after the name,
    /// `output` renders a typmod after the name, and `apply` coerces a value to a typmod wherever one
    /// is declared or cast to. Registration rejects it on an integer class (SQLSTATE `22023`; use
    /// [`HostType::with_int_typmod`]).
    pub fn with_typmod(
        mut self,
        input: impl Fn(&[i64]) -> Result<i32> + Send + Sync + 'static,
        output: impl Fn(i32) -> String + Send + Sync + 'static,
        apply: impl Fn(&[u8], i32, bool) -> Result<Vec<u8>> + Send + Sync + 'static,
    ) -> Self {
        self.typmod = Some(HostTypmod {
            input: HostTypmodReader::Integer(Arc::new(input)),
            output: Arc::new(output),
            apply: HostTypmodApplyFn::Bytes(Arc::new(apply)),
        });
        self
    }

    /// Like [`HostType::with_typmod`], with 1 through 32 identifier or integer modifiers.
    /// The reader sees the arguments as text ([`HostTextTypmodIn`]).
    pub fn with_text_typmod(
        mut self,
        input: impl Fn(&[String]) -> Result<i32> + Send + Sync + 'static,
        output: impl Fn(i32) -> String + Send + Sync + 'static,
        apply: impl Fn(&[u8], i32, bool) -> Result<Vec<u8>> + Send + Sync + 'static,
    ) -> Self {
        self.typmod = Some(HostTypmod {
            input: HostTypmodReader::Text(Arc::new(input)),
            output: Arc::new(output),
            apply: HostTypmodApplyFn::Bytes(Arc::new(apply)),
        });
        self
    }

    /// [`HostType::with_typmod`] for an integer-class type, whose `apply` takes and returns the
    /// value. Registration rejects it on a bytes class (SQLSTATE `22023`).
    pub fn with_int_typmod(
        mut self,
        input: impl Fn(&[i64]) -> Result<i32> + Send + Sync + 'static,
        output: impl Fn(i32) -> String + Send + Sync + 'static,
        apply: impl Fn(i64, i32, bool) -> Result<i64> + Send + Sync + 'static,
    ) -> Self {
        self.typmod = Some(HostTypmod {
            input: HostTypmodReader::Integer(Arc::new(input)),
            output: Arc::new(output),
            apply: HostTypmodApplyFn::Int(Arc::new(apply)),
        });
        self
    }

    /// Give a type that takes a type modifier a class rule (spec/design/host-types.md §2.5;
    /// layout-classes.md §13.7 7i): a use declared with a typmod — a column, composite field, array
    /// element or domain base written `t(3)` — stores, keys and indexes its values in `rule(3)`'s
    /// class, while its values keep the registered class's form, equality and order everywhere else.
    /// Registration rejects it on a type with no type modifier, a custom key or not comparable
    /// (SQLSTATE `22023`), and `register_gist_opclass` on a type that has one.
    pub fn with_class_rule(
        mut self,
        rule: impl Fn(i32) -> HostClass + Send + Sync + 'static,
    ) -> Self {
        self.class_rule = Some(Arc::new(rule));
        self
    }

    /// Give a bytes-class type with a type modifier a typmod-aware input (spec/design/host-types.md
    /// §2.5), PostgreSQL's `typinput(text, typmod)`: a typed or cast literal `h(3) '…'`, a cast of
    /// text to `h(3)`, a store of text into an `h(3)` use and a record or array text read under a
    /// declared typmod read the text with it, in place of the input followed by `typmod_apply`. A
    /// value that is not text still takes `typmod_apply`. Registration rejects it on a type with no
    /// type modifier or of an integer class (SQLSTATE `22023`; use
    /// [`HostType::with_int_typmod_input`]).
    pub fn with_typmod_input(
        mut self,
        input: impl Fn(&str, i32) -> Result<Vec<u8>> + Send + Sync + 'static,
    ) -> Self {
        self.typmod_read = Some(HostTypmodRead::Bytes(Arc::new(input)));
        self
    }

    /// [`HostType::with_typmod_input`] for an integer-class type, whose input returns the value.
    /// Registration rejects it on a bytes class (SQLSTATE `22023`).
    pub fn with_int_typmod_input(
        mut self,
        input: impl Fn(&str, i32) -> Result<i64> + Send + Sync + 'static,
    ) -> Self {
        self.typmod_read = Some(HostTypmodRead::Int(Arc::new(input)));
        self
    }

    /// [`HostType::with_typmod_input`] with an input that reads the session through its context, as
    /// [`HostType::with_session_input`]'s does; it makes the type's input STABLE.
    pub fn with_session_typmod_input(
        mut self,
        input: impl Fn(&mut crate::HostContext<'_>, &str, i32) -> Result<Vec<u8>>
        + Send
        + Sync
        + 'static,
    ) -> Self {
        self.typmod_read = Some(HostTypmodRead::SessionBytes(Arc::new(input)));
        self
    }

    /// [`HostType::with_session_typmod_input`] for an integer-class type.
    pub fn with_int_session_typmod_input(
        mut self,
        input: impl Fn(&mut crate::HostContext<'_>, &str, i32) -> Result<i64> + Send + Sync + 'static,
    ) -> Self {
        self.typmod_read = Some(HostTypmodRead::SessionInt(Arc::new(input)));
        self
    }

    /// Give a bytes-class type a session-reading input (spec/design/host-types.md §5.1,
    /// builtin-registration.md §4 C2) in place of the input it was built with, which is then never
    /// called: every cast, literal, store and bound parameter reads text with it, passing the
    /// session context. Its input is STABLE, as `timestamptz`'s is: a literal whose read consulted
    /// the session (a context read of the time zone, the input collation or the transaction clock)
    /// is not folded into a cached plan and is not admitted in an index expression or predicate or a
    /// generated column (SQLSTATE `42P17`), and a cast of text to the type is STABLE; a literal that
    /// read nothing stays immutable. The output stays pure. Registration rejects it on an integer or
    /// bool class (SQLSTATE `22023`; use [`HostType::with_int_session_input`]).
    pub fn with_session_input(
        mut self,
        input: impl Fn(&mut crate::HostContext<'_>, &str) -> Result<Vec<u8>> + Send + Sync + 'static,
    ) -> Self {
        self.session_read = Some(HostSessionRead::Bytes(Arc::new(input)));
        self
    }

    /// [`HostType::with_session_input`] for an integer-class type, in place of its integer input.
    /// Registration rejects it on a bytes or bool class (SQLSTATE `22023`).
    pub fn with_int_session_input(
        mut self,
        input: impl Fn(&mut crate::HostContext<'_>, &str) -> Result<i64> + Send + Sync + 'static,
    ) -> Self {
        self.session_read = Some(HostSessionRead::Int(Arc::new(input)));
        self
    }

    /// A handle that builds values of this type ([`HostTypeHandle::value`]). It resolves the type
    /// once, here, so building a value through it takes no lock and looks nothing up — a kernel that
    /// returns many values should build them this way (spec/design/host-types.md §3 "Building a
    /// value"). Take it before registering the type; it stays valid after.
    pub fn handle(&self) -> HostTypeHandle {
        HostTypeHandle {
            entry: name_only_entry(&self.name),
        }
    }
}

/// Builds values of one host type (spec/design/host-types.md §3 "Building a value"), from
/// [`HostType::handle`]. Cheap to clone and `Send + Sync`, so a kernel can capture one.
#[derive(Clone)]
pub struct HostTypeHandle {
    pub(crate) entry: HostEntry,
}

impl HostTypeHandle {
    /// A value of this type with the given canonical body, to return from a host function or bind as
    /// a parameter. It is the same value as [`Value::host`] with the type's name, but resolves
    /// nothing per call. The body is taken as canonical: it is not run through the type's input.
    pub fn value(&self, body: impl Into<Vec<u8>>) -> Value {
        host_value_of(&self.entry, body.into())
    }

    /// A value of this integer-class type, to return from a host function or bind as a parameter
    /// (spec/design/host-types.md §3). It resolves nothing per call and allocates nothing. A value
    /// outside the class's range is `22003` where the engine receives it.
    pub fn int_value(&self, v: i64) -> Value {
        host_int_value_of(&self.entry, v)
    }

    /// A value of this bool-class type, to return from a host function or bind as a parameter
    /// (spec/design/host-types.md §3). It resolves nothing per call and allocates nothing.
    pub fn bool_value(&self, v: bool) -> Value {
        host_bool_value_of(&self.entry, v)
    }

    /// The type's name.
    pub fn name(&self) -> &str {
        &self.entry.name
    }
}

impl std::fmt::Debug for HostTypeHandle {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "HostTypeHandle({})", self.entry.name)
    }
}

impl std::fmt::Debug for HostType {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostType")
            .field("name", &self.name)
            .field("component_id", &self.component_id)
            .field("version", &self.version)
            .field("class", &self.class)
            .field("custom_key", &self.key.is_some())
            .field("not_comparable", &self.not_comparable)
            .field("category", &self.category)
            .field("preferred", &self.preferred)
            .field("typmod", &self.typmod.is_some())
            .finish_non_exhaustive()
    }
}

/// One operator a [`HostGistOpclass`] accelerates: a host operator registered with this symbol, the
/// opclass's type on the left, and `right` on the right.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct HostGistOperator {
    /// Operator symbol.
    pub symbol: String,
    /// Right operand type name.
    pub right: String,
}

/// A pure, possibly lossy bound test for a single probe. It must keep every subtree
/// or leaf where the predicate could match or raise an error.
pub type HostGistTest = Box<dyn Fn(&[u8]) -> bool>;

/// Prepare a [`HostGistTest`] for the indexed argument position and the remaining,
/// non-NULL values in declaration order. Return `None` to admit all candidates.
pub type HostGistPrepare = Arc<dyn Fn(usize, &[Value]) -> Option<HostGistTest> + Send + Sync>;

/// One strict immutable boolean function accelerated by a [`HostGistOpclass`]
/// (spec/design/host-types.md §7.2.1). Every candidate is rechecked with the scalar call.
#[derive(Clone)]
pub struct HostGistPredicate {
    /// Registered predicate function name.
    pub name: String,
    /// The complete concrete argument signature.
    pub args: Vec<String>,
    /// Zero-based positions that may match the index key.
    pub indexed_args: Vec<usize>,
    /// Prepare a search bound for this predicate.
    pub prepare: HostGistPrepare,
}

/// A lower bound on every non-NULL distance under a leaf or union bound. Use negative
/// infinity for unknown bounds (including any that may raise errors). NaN is also unknown.
pub type HostGistDistance = Box<dyn Fn(&[u8]) -> f64>;

/// Prepare once for a non-NULL probe. Returning `None` makes every lower bound unknown.
pub type HostGistOrderPrepare = Arc<dyn Fn(&Value) -> Option<HostGistDistance> + Send + Sync>;

/// A strict immutable binary f64 operator for nearest-neighbor search. The indexed type
/// is on the left. An overestimated bound can silently omit a nearer row or an error.
#[derive(Clone)]
pub struct HostGistOrder {
    /// Ordering operator symbol.
    pub symbol: String,
    /// Right operand type name.
    pub right: String,
    /// Prepare a distance bound for this operator.
    pub prepare: HostGistOrderPrepare,
}

/// A GiST operator class for a host type (spec/design/host-types.md §7). The index stores a bound
/// for every row (`leaf_key` of its body) and, for every subtree, a bound covering its rows
/// (`union`). A query `col SYMBOL q` descends only into subtrees whose bound is `consistent` with
/// `q`, and every row found is rechecked by evaluating the operator.
#[derive(Clone, Default)]
pub struct HostGistOpclass {
    /// The opclass name, accepted after the column in `CREATE INDEX … USING gist (col name)`.
    pub name: String,
    /// The operators the index can accelerate.
    pub operators: Vec<HostGistOperator>,
    /// Predicate overloads the index can accelerate.
    pub predicate_bounds: Vec<HostGistPredicate>,
    /// Distance operators for nearest-neighbor queries.
    pub ordering: Vec<HostGistOrder>,
    /// The bound of one value. `None` means the body itself.
    pub leaf_key: Option<HostGistLeafKey>,
    /// A bound covering both bounds. Required.
    pub union: Option<HostGistUnion>,
    /// For any nonempty cover and every descendant leaf, `union(cover, leaf)`
    /// returns the exact bytes of the cover, even for a single leaf. Set this
    /// to enable pruning during removal. A false promise can leave stale entries.
    pub canonical_union: bool,
    /// Whether a row under a bound could satisfy `value SYMBOL query`. Required for search operators.
    pub consistent: Option<HostGistConsistent>,
    /// The identity of the opclass's routines, which a GiST index over it records
    /// (builtin-registration.md §7 step 7c): a reopen under another identity or version makes the
    /// index unusable until REINDEX. Empty takes the type's own component.
    pub component_id: String,
    /// The routines' version; 0 takes the type's own.
    pub version: u32,
}

/// A GIN operator class for a host type that is not an array (builtin-registration.md §7 step 7e):
/// the index holds, for every row, the terms `extract_value` yields from its value, and answers
/// `col SYMBOL query` from the terms `extract_query` yields. jed sorts and deduplicates terms by
/// their bytes and rechecks every candidate row with the operator, so a term set that is too wide
/// costs work, never a wrong row. A bytes-class type's routines see its body; an integer- or
/// bool-class type's its key bytes, as a GiST opclass's do.
#[derive(Clone, Default)]
pub struct HostGinOpclass {
    /// The opclass name, accepted after the column in `CREATE INDEX … USING gin (col name)`.
    pub name: String,
    /// The operators the index can accelerate: each a registered host operator (symbol, the type,
    /// right).
    pub operators: Vec<HostGistOperator>,
    /// The terms of one stored value. Required.
    pub extract_value: Option<HostGinExtractValue>,
    /// The terms a row must hold to satisfy `value SYMBOL query`, and how they combine. Required.
    pub extract_query: Option<HostGinExtractQuery>,
    /// The identity of the opclass's routines, which a GIN index over it records: a reopen under
    /// another identity or version makes the index unusable until REINDEX. Empty takes the type's
    /// own component.
    pub component_id: String,
    /// The routines' version; 0 takes the type's own.
    pub version: u32,
}

/// Where a registered host cast applies (spec/design/host-types.md §5.2). Ordered by reach: an
/// implicit cast also applies in an assignment, an assignment cast also explicitly.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub enum CastContext {
    /// Only `CAST(x AS T)` and `x::T`.
    Explicit,
    /// Also storing into a column, field or domain of the target type.
    Assignment,
    /// Also reconciling comparison operands and host function and operator arguments.
    Implicit,
}

/// A declared argument or result type of a host function: a built-in scalar, or a type named by
/// its SQL name — a built-in scalar name (`"i64"`) or a registered host type (`"inet"`), resolved
/// when the function is registered (spec/design/host-types.md §2).
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum DeclaredType {
    /// Built-in scalar type.
    Scalar(ScalarType),
    /// SQL type identified by name.
    Named(String),
}

impl From<ScalarType> for DeclaredType {
    fn from(s: ScalarType) -> Self {
        // A class carrier names no type (builtin-registration.md §3.6 item 5): declared by its
        // carrier name, which no type has, so registering it is 42704.
        if s.is_carrier() {
            return DeclaredType::Named(s.canonical_name().to_string());
        }
        DeclaredType::Scalar(s)
    }
}

impl From<&str> for DeclaredType {
    fn from(s: &str) -> Self {
        DeclaredType::Named(s.to_string())
    }
}

impl From<String> for DeclaredType {
    fn from(s: String) -> Self {
        DeclaredType::Named(s)
    }
}

// ---- engine-side entries ----------------------------------------------------------------------

/// A registered host type, or a placeholder for a persisted identity the environment does not
/// provide (`unavailable` set).
pub struct HostTypeEntry {
    pub(crate) name: String,
    pub(crate) component_id: String,
    /// The tier of the extension-level component that registered the type, which owns its casts
    /// and GiST opclass (builtin-registration.md D1 item 5; [`HostTypeRegistry::component_order`]);
    /// distinct from `component_id`, the type's persisted identity. 0 for jed's own types and a
    /// placeholder.
    pub(crate) component: usize,
    pub(crate) version: u32,
    /// The layout class (host-types.md §2.1, §8): its descriptor byte (layout_classes.toml `code`;
    /// one a host may claim — registration and the descriptor reader check it — or a preloaded
    /// type's own class, the floats', layout-classes.md §13.7 7f) and, for
    /// `bytes(n)`, `n`. A placeholder carries the class its descriptor records, so its bytes stay
    /// readable (§9).
    pub(crate) layout: HostLayout,
    pub(crate) input: Option<HostTypeInput>,
    pub(crate) output: Option<HostTypeOutput>,
    pub(crate) int_input: Option<HostIntInput>,
    pub(crate) int_output: Option<HostIntOutput>,
    pub(crate) bool_input: Option<HostBoolInput>,
    pub(crate) bool_output: Option<HostBoolOutput>,
    /// A preloaded float's input and output (layout-classes.md §13.7 7f): no host type claims a
    /// float class, so they have no API type. An `f32`'s value is carried as the `f64` of its
    /// binary32 value.
    pub(crate) float_input: Option<FloatInput>,
    pub(crate) float_output: Option<FloatOutput>,
    /// The input and output of a preloaded type whose inline value is a string (layout-classes.md
    /// §13.7 7g, 7j): `text`, `bpchar`, `json` and `jsonpath` share `bytea`'s class but not its body
    /// form, so these, not `input`/`output`, are theirs.
    pub(crate) string_input: Option<StringInput>,
    pub(crate) string_output: Option<StringOutput>,
    /// An inline-only preloaded type's value kind, its codec's ([`InlineKind`]); `None` for every
    /// other entry.
    pub(crate) value_kind: Option<InlineKind>,
    /// Its codec's cast rules ([`crate::engine_codec::EngineCodec`]): `jsonpath`'s session-aware,
    /// metered compile and its node-free identity cast (builtin-registration.md §3.6 item 5).
    pub(crate) session_input: Option<SessionInput>,
    pub(crate) cast_identity_bare: bool,
    /// Its codec's input under the session's time zone (`timestamptz`'s,
    /// [`crate::engine_codec::EngineCodec`]); `None` for every other entry.
    pub(crate) zone_input: Option<ZoneInput>,
    /// Its codec's literal and typmod rules ([`crate::engine_codec::EngineCodec`]): a bare string
    /// literal an `INSERT ... SELECT` list projects adapts to it, the range its stored integer-class
    /// body must hold, the rule applying a declared typmod to an inline value, and the rule
    /// validating one declared on it (`time`'s: builtin-registration.md §3.6 item 5).
    pub(crate) select_literal: bool,
    pub(crate) stored_valid: Option<StoredValid>,
    pub(crate) inline_typmod: Option<InlineTypmod>,
    pub(crate) decl_typmod: Option<DeclTypmod>,
    /// Its codec's input under a declared typmod (an interval read under its qualifier,
    /// interval.md §6.1); `None` where the typmod applies after the input.
    pub(crate) typmod_input: Option<TypmodInput>,
    /// Its codec's classification of a literal naming the transaction clock (`date`'s `'today'`,
    /// date.md §6); `None` for none.
    pub(crate) clock_literal: Option<ClockLiteral>,
    /// The preloaded `decimal`'s and `interval`'s input and output (layout-classes.md §13.7 7h):
    /// their values stay inline ([`Value::Decimal`], [`Value::Interval`]), and no host type claims
    /// either class, so they have no API type.
    pub(crate) decimal_input: Option<DecimalInput>,
    pub(crate) decimal_output: Option<DecimalOutput>,
    pub(crate) interval_input: Option<IntervalInput>,
    pub(crate) interval_output: Option<IntervalOutput>,
    /// The preloaded `jsonb`'s input and output (layout-classes.md §13.7 7j): its values stay inline
    /// ([`Value::Jsonb`]), and no host type claims the class, so they have no API type.
    pub(crate) jsonb_input: Option<JsonbInput>,
    pub(crate) jsonb_output: Option<JsonbOutput>,
    /// The type's rule from a declared typmod to a table column's stored slot width
    /// ([`WidthOfTypmod`]; layout-classes.md §14 item 11, §13.7 7h item 2). Only the preloaded
    /// `decimal` has one; `None` for every other type.
    pub(crate) width_of_typmod: Option<WidthOfTypmod>,
    pub(crate) gist: Option<Arc<HostGistEntry>>,
    named_gist: Vec<Arc<HostGistEntry>>,
    /// The type's own GIN opclass (builtin-registration.md §7 step 7e), `None` when none.
    pub(crate) gin: Option<Arc<HostGinEntry>>,
    /// A registered custom-key type's key (host-types.md §2.3); `None` for every other type and for
    /// a placeholder, which never compares (its kind is in `layout`).
    pub(crate) key: Option<HostTypeKey>,
    /// The reason the type cannot be used (`None` for a registered type).
    pub(crate) unavailable: Option<String>,
    /// An inline preloaded type's own scalar member (the integers', the temporal types', ...);
    /// `None` for a host-registered type, a placeholder, and the body-held preloaded types `uuid`
    /// and `bytea`, which have no scalar member (builtin-registration.md §3.6 item 5).
    pub(crate) scalar: Option<ScalarType>,
    /// Whether this is one of jed's preloaded types (host-types.md §2.2), the built-in types.
    pub(crate) is_preloaded: bool,
    /// A preloaded type's type-directory flags, its scalars.toml rules (layout-classes.md §13.8
    /// item 3; format.md *Type directory entry*); 0 for any other entry.
    pub(crate) dir_flags: u8,
    /// A preloaded type's typmod packing into a type reference's `i32` and back (§13.8 item 5;
    /// format.md *Type reference*); `None` for a type that takes no typmod (and any other entry).
    pub(crate) packing: Option<crate::format::type_directory::TypmodPacking>,
    /// The type's `typcategory` and `typispreferred` (host-types.md §2.4); `'U'` and false on a
    /// placeholder or a name-only entry.
    pub(crate) category: u8,
    pub(crate) preferred: bool,
    /// A registered type's type modifier (host-types.md §2.5); `None` when it takes none (and on a
    /// placeholder).
    pub(crate) typmod: Option<HostTypmod>,
    /// A registered type's class rule (host-types.md §2.5; layout-classes.md §13.7 7i): the class a
    /// use with a typmod stores in. `None` when every use takes the registered class (and on a
    /// placeholder, which carries the class its descriptor records).
    pub(crate) class_rule: Option<HostClassRule>,
    /// A registered type's typmod-aware input (host-types.md §2.5, builtin-registration.md §7 step
    /// 6c item 6c, A-2), in its class's lane form, reading the session or not; `None` for none.
    pub(crate) host_typmod_read: Option<HostTypmodRead>,
    /// A registered type's session-reading input (host-types.md §5.1, C2), which replaces the input
    /// wherever text is read; `None` for none.
    pub(crate) host_session_read: Option<HostSessionRead>,
    /// A type whose value renders in the session time zone wherever the engine renders a
    /// `timestamptz` in it (timezones.md §9.5): a host type naming `timestamptz_io`, whose codec's
    /// session output is `timestamptz_out` (§7 step 6c item 6c). Its output renders in UTC where no
    /// session is in scope.
    pub(crate) zone_output: bool,
    /// A host-registered type's input and output of the float32, float64, decimal, interval or jsonb
    /// class (builtin-registration.md §7 step 6c item 6d), each over its class's built-in carrier
    /// value; `None` for every other entry.
    pub(crate) class_input: Option<crate::host_class_lanes::ClassInput>,
    pub(crate) class_output: Option<crate::host_class_lanes::ClassOutput>,
    /// A host-registered integer-class type's stored-range check (A-3,
    /// [`HostType::with_stored_range`]); `None` for every other entry (a codec's own range is
    /// `stored_valid`).
    pub(crate) stored_range: Option<crate::host_class_lanes::HostStoredRange>,
    /// The process-local id a spilled value carries (assigned on first spill).
    spill_id: OnceLock<u32>,
}

impl HostTypeEntry {
    pub(crate) fn placeholder(
        name: &str,
        component_id: &str,
        version: u32,
        layout: HostLayout,
        reason: impl Into<String>,
    ) -> HostEntry {
        HostEntry(Arc::new(HostTypeEntry {
            name: name.to_string(),
            component_id: component_id.to_string(),
            component: 0,
            version,
            layout,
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
            decl_typmod: None,
            typmod_input: None,
            clock_literal: None,
            decimal_input: None,
            decimal_output: None,
            interval_input: None,
            interval_output: None,
            jsonb_input: None,
            jsonb_output: None,
            width_of_typmod: None,
            gist: None,
            named_gist: Vec::new(),
            gin: None,
            key: None,
            unavailable: Some(reason.into()),
            scalar: None,
            is_preloaded: false,
            dir_flags: 0,
            packing: None,
            category: b'U',
            preferred: false,
            typmod: None,
            class_rule: None,
            host_typmod_read: None,
            host_session_read: None,
            zone_output: false,
            class_input: None,
            class_output: None,
            stored_range: None,
            spill_id: OnceLock::new(),
        }))
    }

    /// Whether the type registers a type modifier (host-types.md §2.5).
    pub(crate) fn has_typmod(&self) -> bool {
        self.typmod.is_some()
    }

    /// Whether this is one of jed's preloaded types (host-types.md §2.2): a built-in name, persisted
    /// in the type directory with the reserved empty component, never a host value at the API.
    pub(crate) fn preloaded(&self) -> bool {
        self.is_preloaded
    }

    /// Whether this is the preloaded `uuid` (host-types.md §2.2), whose values are held inline as
    /// [`Value::Uuid`].
    pub(crate) fn is_uuid(&self) -> bool {
        self.is_preloaded && self.scalar.is_none() && self.layout.class() == LayoutClass::Bytes
    }

    /// Whether this is the preloaded `bytea` (layout-classes.md §13.7), whose values are held
    /// inline as [`Value::Bytea`].
    pub(crate) fn is_bytea(&self) -> bool {
        self.is_preloaded
            && self.scalar.is_none()
            && self.value_kind.is_none()
            && self.layout.class() == LayoutClass::Varbytes
    }

    /// Whether this is the preloaded `json` (builtin-registration.md §3.6 item 5), whose values are
    /// held inline as [`Value::Json`].
    pub(crate) fn is_json(&self) -> bool {
        self.is_preloaded && self.scalar.is_none() && self.value_kind == Some(InlineKind::Json)
    }

    /// Whether this is the preloaded `jsonb` (builtin-registration.md §3.6 item 5), whose values are
    /// held inline as [`Value::Jsonb`].
    pub(crate) fn is_jsonb(&self) -> bool {
        self.is_preloaded && self.scalar.is_none() && self.value_kind == Some(InlineKind::Jsonb)
    }

    /// Whether this is the preloaded `jsonpath` (builtin-registration.md §3.6 item 5), whose values
    /// are held inline as [`Value::JsonPath`].
    pub(crate) fn is_jsonpath(&self) -> bool {
        self.is_preloaded && self.scalar.is_none() && self.value_kind == Some(InlineKind::JsonPath)
    }

    /// Whether this is the preloaded `time` (builtin-registration.md §3.6 item 5), whose values are
    /// held inline as [`Value::Time`].
    pub(crate) fn is_time(&self) -> bool {
        self.is_preloaded && self.scalar.is_none() && self.value_kind == Some(InlineKind::Time)
    }

    /// Whether this is the preloaded `interval` (builtin-registration.md §3.6 item 5), whose values
    /// are held inline as [`Value::Interval`].
    pub(crate) fn is_interval(&self) -> bool {
        self.is_preloaded && self.scalar.is_none() && self.value_kind == Some(InlineKind::Interval)
    }

    /// Whether this is the preloaded `date` (builtin-registration.md §3.6 item 5), whose values are
    /// held inline as [`Value::Date`].
    pub(crate) fn is_date(&self) -> bool {
        self.is_preloaded && self.scalar.is_none() && self.value_kind == Some(InlineKind::Date)
    }

    /// Whether this is the preloaded `timestamp` (builtin-registration.md §3.6 item 5), whose values
    /// are held inline as [`Value::Timestamp`].
    pub(crate) fn is_timestamp(&self) -> bool {
        self.is_preloaded && self.scalar.is_none() && self.value_kind == Some(InlineKind::Timestamp)
    }

    /// Whether this is the preloaded `timestamptz` (builtin-registration.md §3.6 item 5), whose
    /// values are held inline as [`Value::Timestamptz`].
    pub(crate) fn is_timestamptz(&self) -> bool {
        self.is_preloaded
            && self.scalar.is_none()
            && self.value_kind == Some(InlineKind::Timestamptz)
    }

    /// Whether the type's input reads the session (its casing table or its time zone): a codec
    /// with a session input or a zone input, or a host type with a session-reading input or typmod
    /// input (host-types.md §5.1, C2).
    pub(crate) fn reads_session(&self) -> bool {
        self.session_input.is_some() || self.zone_input.is_some() || self.stable_input()
    }

    /// Whether the type's input is STABLE (host-types.md §5.1, builtin-registration.md §4 C2): a
    /// host type with a session-reading input or typmod input, or one naming `timestamptz_io` (its
    /// zone input). A cast of runtime text to it is then STABLE, never folded and not admitted where
    /// an immutable expression is required. jsonpath's codec reads the casing table but stays
    /// immutable, as PostgreSQL declares `jsonpath_in` (§7 step 6c item 6c records it for a
    /// decision).
    pub(crate) fn stable_input(&self) -> bool {
        self.host_session_read.is_some()
            || self
                .host_typmod_read
                .as_ref()
                .is_some_and(HostTypmodRead::reads_session)
            || (self.zone_input.is_some() && !self.is_preloaded)
    }

    /// Whether the type has a typmod-aware input (host-types.md §2.5, A-2).
    pub(crate) fn has_typmod_input(&self) -> bool {
        self.host_typmod_read.is_some()
    }

    /// Whether the type's typmod input reads the session.
    pub(crate) fn typmod_reads_session(&self) -> bool {
        self.host_typmod_read
            .as_ref()
            .is_some_and(HostTypmodRead::reads_session)
    }

    /// Whether a literal of the type names a moment of the transaction clock (`date`'s `'today'`,
    /// `'now'`, `'tomorrow'`, `'yesterday'`; not `'epoch'`, a constant — date.md §6).
    pub(crate) fn clock_relative(&self, text: &str) -> bool {
        self.clock_literal
            .is_some_and(|f| matches!(f(text), Some((_, false))))
    }

    /// Whether a literal of the type names the transaction clock or its constant `'epoch'` (date.md
    /// §6).
    pub(crate) fn clock_special(&self, text: &str) -> bool {
        self.clock_literal.is_some_and(|f| f(text).is_some())
    }

    /// Whether a bare string literal in an `INSERT ... SELECT` list adapts to the type (grammar.md
    /// §24): every host type and every built-in entry with a class codec, and an inline one whose
    /// codec says so (`time`'s); any other inline one (`json`, `jsonb`, `jsonpath`:
    /// builtin-registration.md §3.6 item 5) takes it as `text` and is 42804, as its scalar was.
    pub(crate) fn select_literal_adapts(&self) -> bool {
        self.inline_scalarless().is_none() || self.select_literal
    }

    /// Validate a typmod declared on a built-in with no scalar member by its codec's rule (`time(p)`:
    /// `0..6`, `22023` otherwise); `0A000` for a type that takes none.
    pub(crate) fn decl_typmod_of(
        &self,
        tm: &crate::ast::TypeMod,
    ) -> Result<crate::executor::Typmod> {
        match (self.decl_typmod, self.inline_typmod) {
            (Some(rule), Some(_)) => rule(tm),
            _ => Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!("a type modifier is not supported for type {}", self.name),
            )),
        }
    }

    /// Apply a declared typmod `tm` to a built-in's inline value `v` by its codec's rule (`time(p)`
    /// rounds, time.md §4); `v` unchanged when the type has none or `tm` is empty.
    pub(crate) fn apply_inline_typmod(
        &self,
        v: Value,
        tm: &crate::executor::Typmod,
    ) -> Result<Value> {
        match self.inline_typmod {
            Some(rule) if *tm != crate::executor::Typmod::NONE => rule(v, tm),
            _ => Ok(v),
        }
    }

    /// Whether the type has a key encoding: a comparable one, but not one of the `jsonb` class, which
    /// has an equality and no key yet — kept by name of the class (layout-classes.md §13.7 7j item
    /// 3; no host type may claim the class).
    pub(crate) fn keyable(&self) -> bool {
        self.comparable() && self.class() != LayoutClass::Jsonb
    }

    /// Whether this is a built-in type with no scalar member (`uuid`, `bytea`, `json`, `jsonb`:
    /// builtin-registration.md §3.6 item 5): it is its registered entry alone.
    pub(crate) fn scalarless_builtin(&self) -> bool {
        self.is_preloaded && self.scalar.is_none()
    }

    /// The value kind of a built-in type with no scalar member whose values are inline (`json`'s
    /// [`InlineKind::Json`], `jsonb`'s [`InlineKind::Jsonb`], `jsonpath`'s [`InlineKind::JsonPath`]:
    /// builtin-registration.md §3.6 item 5), `None` for every other entry.
    pub(crate) fn inline_scalarless(&self) -> Option<InlineKind> {
        if self.is_preloaded && self.scalar.is_none() {
            self.value_kind
        } else {
            None
        }
    }

    /// The scalar member a preloaded type's family binds (an inline type's own), the context a
    /// sibling literal adapts to as to a built-in type (host-types.md §2.2); `None` for a
    /// host-registered type and for a built-in with no scalar member (`uuid`, `bytea`), which is
    /// its entry alone (builtin-registration.md §3.6 item 5).
    pub(crate) fn family_scalar(&self) -> Option<ScalarType> {
        self.scalar
    }

    /// The scalar of a preloaded type whose values keep their built-in inline form and whose catalog
    /// type is that scalar (every built-in scalar but `uuid` and `bytea`: the integers, the temporal
    /// types, `boolean`, the floats, the string types, `decimal`, `interval`, `json`, `jsonb` and
    /// `jsonpath`, layout-classes.md §13.7 7b, 7c, 7d, 7f, 7g, 7h, 7j): its values are never host
    /// values and it never runs on the host path. It is the type's own scalar, never its class's
    /// carrier (`date` is not `i32`; `time`, `timestamp` and `timestamptz` are not `i64`; `f32` is
    /// not `f64`; `text` and `bpchar` are not `bytea`, nor each other; `decimal` is not `interval`,
    /// nor an integer; `json` and `jsonpath` are not `text` or `bytea`, and `json` is not `jsonb`).
    /// `None` for every other entry, `uuid` and `bytea` included (their catalog type is the host
    /// path, their inline value forms notwithstanding): of class `varbytes`, only `bytea` is held as
    /// a body.
    pub(crate) fn inline_scalar(&self) -> Option<ScalarType> {
        self.scalar
    }

    /// The entry's layout class.
    pub(crate) fn class(&self) -> LayoutClass {
        self.layout.class()
    }

    /// Whether the class is an integer class.
    pub(crate) fn is_int(&self) -> bool {
        self.layout.is_int()
    }

    /// Whether the class is `bool` (layout-classes.md §13.7 7d).
    pub(crate) fn is_bool(&self) -> bool {
        self.class() == LayoutClass::Bool
    }

    /// The form a value of this type's class is built in (host-types.md §2.1): `an integer` for an
    /// integer class, `a boolean` for `bool`, `bytes` for `bytes(n)` and `varbytes` — the form the
    /// `22000` of a value built in another names.
    pub(crate) fn value_form(&self) -> &'static str {
        if self.is_bool() {
            "a boolean"
        } else if self.is_int() {
            "an integer"
        } else if crate::host_class_lanes::carried_class(self.class()) {
            crate::host_class_lanes::class_form(self.class())
        } else {
            "bytes"
        }
    }

    /// A `bytes(n)` type's `n`; `None` for every other class.
    pub(crate) fn bytes_width(&self) -> Option<usize> {
        self.layout.bytes_width()
    }

    /// The built-in scalar whose byte rules a column of this type takes (host-types.md §8):
    /// `i16`/`i32`/`i64` for the integer classes, `boolean` for `bool`, `uuid` for `bytes(n)` (its
    /// width read from the entry wherever a width is taken), `bytea` for `varbytes`.
    pub(crate) fn carrier(&self) -> ScalarType {
        self.layout.carrier()
    }

    /// Whether the type compares by a custom key (host-types.md §2.3).
    pub(crate) fn custom_key(&self) -> bool {
        self.layout.custom_key()
    }

    /// Whether the type has an equality and an order (host-types.md §2.3).
    pub(crate) fn comparable(&self) -> bool {
        self.layout.comparable()
    }

    /// Whether the type registers its own GiST opclass: the descriptor's flags bit 6.
    pub(crate) fn own_gist(&self) -> bool {
        self.gist.is_some() || self.layout.gist
    }

    /// The layout the descriptor records: the class, its width and the own-GiST flag.
    pub(crate) fn recorded_layout(&self) -> HostLayout {
        HostLayout {
            gist: self.own_gist(),
            ..self.layout
        }
    }

    /// The layout a use of the type declared with typmod `tm` stores in (layout-classes.md §13.7
    /// 7i): its class rule's class for a use with a typmod, the registered class otherwise, with the
    /// type's kind and own-GiST flag. `None` when the rule names a class of another value form than
    /// the registered class's (item 2) — `int16`, `int32` or `int64` for an integer type, `bytes(n)`
    /// with `1 ≤ n ≤ 255` or `varbytes` for a bytes type.
    pub(crate) fn use_layout(&self, tm: Option<i32>) -> Option<HostLayout> {
        let registered = self.recorded_layout();
        let (Some(tm), Some(rule)) = (tm, &self.class_rule) else {
            return Some(registered);
        };
        let c = rule(tm);
        let (class, width) = match c {
            HostClass::Int16 if self.is_int() => (LayoutClass::Int16, 0),
            HostClass::Int32 if self.is_int() => (LayoutClass::Int32, 0),
            HostClass::Int64 if self.is_int() => (LayoutClass::Int64, 0),
            HostClass::Varbytes if self.bytes_family() => (LayoutClass::Varbytes, 0),
            HostClass::Bytes(n) if self.bytes_family() && (1..=255).contains(&n) => {
                (LayoutClass::Bytes, n as u8)
            }
            _ => return None,
        };
        Some(HostLayout {
            gist: registered.gist,
            kind: registered.kind,
            ..HostLayout::of_class(class, width)
        })
    }

    /// Whether the registered class is a bytes class (`bytes(n)` or `varbytes`).
    fn bytes_family(&self) -> bool {
        matches!(self.class(), LayoutClass::Bytes | LayoutClass::Varbytes)
    }

    /// The `22023` of a class rule naming a class outside the registered class's value form for
    /// typmod `tm` (layout-classes.md §13.7 7i item 2), raised where the typmod is resolved.
    pub(crate) fn check_class_rule(&self, tm: i32) -> Result<()> {
        let Some(rule) = &self.class_rule else {
            return Ok(());
        };
        if self.use_layout(Some(tm)).is_some() {
            return Ok(());
        }
        Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!(
                "class rule for type {} returned class {}",
                self.name,
                rule(tm)
            ),
        ))
    }

    /// The `22003` of an integer outside an integer class's range (host-types.md §2.1).
    pub(crate) fn check_int(&self, n: i64) -> Result<()> {
        let (lo, hi) = match self.class() {
            LayoutClass::Int16 => (i64::from(i16::MIN), i64::from(i16::MAX)),
            LayoutClass::Int32 => (i64::from(i32::MIN), i64::from(i32::MAX)),
            _ => (i64::MIN, i64::MAX),
        };
        if n < lo || n > hi {
            return Err(self.out_of_range());
        }
        Ok(())
    }

    /// The `22003` of an integer the type's class cannot hold ([`check_int`](Self::check_int)).
    pub(crate) fn out_of_range(&self) -> EngineError {
        EngineError::new(
            SqlState::NumericValueOutOfRange,
            format!("value out of range for type {}", self.name),
        )
    }

    /// The `22000` of a `bytes(n)` value that is not `n` bytes long (host-types.md §2.1).
    pub(crate) fn check_bytes(&self, m: usize) -> Result<()> {
        match self.bytes_width() {
            Some(n) if n != m => Err(EngineError::new(
                SqlState::DataException,
                format!(
                    "a value of host type {} must be {n} bytes, not {m}",
                    self.name
                ),
            )),
            _ => Ok(()),
        }
    }

    /// The `XX002` a statement touching an unavailable host type raises (host-types.md §9).
    pub(crate) fn unavailable_err(&self) -> EngineError {
        EngineError::new(
            SqlState::CollationVersionMismatch,
            format!(
                "type \"{}\" is not available: {}",
                self.name,
                self.unavailable.as_deref().unwrap_or("")
            ),
        )
    }

    /// A copy of this entry's registration (not its spill id).
    fn copy(&self) -> HostTypeEntry {
        HostTypeEntry {
            name: self.name.clone(),
            component_id: self.component_id.clone(),
            component: self.component,
            version: self.version,
            layout: self.layout,
            input: self.input.clone(),
            output: self.output.clone(),
            int_input: self.int_input.clone(),
            int_output: self.int_output.clone(),
            bool_input: self.bool_input.clone(),
            bool_output: self.bool_output.clone(),
            float_input: self.float_input.clone(),
            float_output: self.float_output.clone(),
            string_input: self.string_input.clone(),
            string_output: self.string_output.clone(),
            value_kind: self.value_kind,
            session_input: self.session_input,
            zone_input: self.zone_input,
            cast_identity_bare: self.cast_identity_bare,
            select_literal: self.select_literal,
            stored_valid: self.stored_valid,
            inline_typmod: self.inline_typmod,
            decl_typmod: self.decl_typmod,
            typmod_input: self.typmod_input,
            clock_literal: self.clock_literal,
            decimal_input: self.decimal_input.clone(),
            decimal_output: self.decimal_output.clone(),
            interval_input: self.interval_input.clone(),
            interval_output: self.interval_output.clone(),
            jsonb_input: self.jsonb_input.clone(),
            jsonb_output: self.jsonb_output.clone(),
            width_of_typmod: self.width_of_typmod,
            gist: self.gist.clone(),
            named_gist: self.named_gist.clone(),
            gin: self.gin.clone(),
            key: self.key.clone(),
            unavailable: self.unavailable.clone(),
            scalar: self.scalar,
            is_preloaded: self.is_preloaded,
            dir_flags: self.dir_flags,
            packing: self.packing,
            category: self.category,
            preferred: self.preferred,
            typmod: self.typmod.clone(),
            class_rule: self.class_rule.clone(),
            host_typmod_read: self.host_typmod_read.clone(),
            host_session_read: self.host_session_read.clone(),
            zone_output: self.zone_output,
            class_input: self.class_input.clone(),
            class_output: self.class_output.clone(),
            stored_range: self.stored_range.clone(),
            spill_id: OnceLock::new(),
        }
    }
}

/// A shared handle to a [`HostTypeEntry`]. Two handles are the same type when their names are equal
/// (one registry never holds two types of one name).
#[derive(Clone)]
pub struct HostEntry(pub(crate) Arc<HostTypeEntry>);

impl std::ops::Deref for HostEntry {
    type Target = HostTypeEntry;
    fn deref(&self) -> &HostTypeEntry {
        &self.0
    }
}

impl PartialEq for HostEntry {
    fn eq(&self, other: &HostEntry) -> bool {
        self.0.name == other.0.name
    }
}

impl Eq for HostEntry {}

impl std::hash::Hash for HostEntry {
    fn hash<H: std::hash::Hasher>(&self, state: &mut H) {
        self.0.name.hash(state);
    }
}

impl std::fmt::Debug for HostEntry {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "HostEntry({})", self.0.name)
    }
}

/// Whether a host type of layout class `c` may register its own GiST opclass (host-types.md §7;
/// builtin-registration.md §7 step 7c): the bytes classes, whose routines see the stored body, and
/// the integer and bool classes, whose routines see the class's key bytes.
pub(crate) fn host_gist_class(c: LayoutClass) -> bool {
    matches!(
        c,
        LayoutClass::Varbytes | LayoutClass::Bytes | LayoutClass::Bool
    ) || crate::layout::class_info(c).integer
}

/// A distance operator resolved at registration. Its function ID is local to this environment.
pub(crate) struct GistOrdering {
    pub(crate) symbol: String,
    pub(crate) func: usize,
    pub(crate) right: GenSlot,
    pub(crate) prepare: HostGistOrderPrepare,
}

/// A resolved host GiST opclass.
pub struct HostGistEntry {
    pub(crate) name: String,
    /// The opclass's identity, recorded by a GiST index over it (builtin-registration.md §7 step 7c).
    pub(crate) component_id: String,
    pub(crate) version: u32,
    pub(crate) ops: Vec<(String, GenSlot)>,
    /// Frozen function id and indexed argument position. Never persisted.
    pub(crate) predicates: BTreeMap<(usize, usize), HostGistPrepare>,
    pub(crate) ordering: Vec<GistOrdering>,
    pub(crate) leaf_key: Option<HostGistLeafKey>,
    pub(crate) union: HostGistUnion,
    pub(crate) canonical_union: bool,
    pub(crate) consistent: Option<HostGistConsistent>,
}

impl HostGistEntry {
    /// Whether the opclass lists its type's own `=` (builtin-registration.md §7 step 7d), which
    /// serves `col = q` and `EXCLUDE … WITH =`.
    pub(crate) fn lists_equal(&self) -> bool {
        self.ops.iter().any(|(s, _)| s == "=")
    }

    /// Whether the opclass serves `col symbol right`.
    pub(crate) fn accelerates(&self, symbol: &str, right: &GenSlot) -> bool {
        self.ops.iter().any(|(s, r)| s == symbol && r == right)
    }

    /// A row's bound: `leaf_key` of its body, or the body itself.
    pub(crate) fn leaf_bound(&self, body: &[u8]) -> Vec<u8> {
        match &self.leaf_key {
            Some(k) => k(body),
            None => body.to_vec(),
        }
    }

    /// Whether this opclass has its routines (not the missing placeholder).
    pub(crate) fn usable(&self) -> bool {
        self.consistent.is_some() || !self.predicates.is_empty() || !self.ordering.is_empty()
    }

    /// A bound covering both bounds.
    pub(crate) fn union_bounds(&self, a: &[u8], b: &[u8]) -> Vec<u8> {
        (self.union)(a, b)
    }

    /// Whether a row under `bound` could satisfy `value symbol query` (false for the missing
    /// placeholder, which is never searched).
    pub(crate) fn consistent(&self, bound: &[u8], symbol: &str, query: &Value) -> bool {
        match &self.consistent {
            Some(c) => c(bound, symbol, query),
            None => false,
        }
    }
}

impl std::fmt::Debug for HostGistEntry {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "HostGistEntry({})", self.name)
    }
}

/// Two opclass entries are the same opclass only when they are the same registration.
impl PartialEq for HostGistEntry {
    fn eq(&self, other: &HostGistEntry) -> bool {
        std::ptr::eq(self, other)
    }
}

impl Eq for HostGistEntry {}

/// A resolved host GIN opclass (builtin-registration.md §7 step 7e).
pub struct HostGinEntry {
    pub(crate) name: String,
    /// The opclass's identity, recorded by a GIN index over it.
    pub(crate) component_id: String,
    pub(crate) version: u32,
    pub(crate) ops: Vec<(String, GenSlot)>,
    pub(crate) extract_value: HostGinExtractValue,
    pub(crate) extract_query: HostGinExtractQuery,
}

impl HostGinEntry {
    /// The position of (`symbol`, `right`) in the opclass's operator list.
    pub(crate) fn op_index(&self, symbol: &str, right: &GenSlot) -> Option<usize> {
        self.ops.iter().position(|(s, r)| s == symbol && r == right)
    }
}

impl std::fmt::Debug for HostGinEntry {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "HostGinEntry({})", self.name)
    }
}

/// Two opclass entries are the same opclass only when they are the same registration.
impl PartialEq for HostGinEntry {
    fn eq(&self, other: &HostGinEntry) -> bool {
        std::ptr::eq(self, other)
    }
}

impl Eq for HostGinEntry {}

/// The opclass of a GiST index over a host type whose opclass this environment does not provide (an
/// unavailable type, or one registered without an opclass): its bounds decode, but it has no
/// routines, so no resident tree is built and the index is never used (§9). A commit still rewrites
/// the R-tree from its unchanged leaf entries, with every interior bound empty — the empty union.
pub(crate) fn missing_host_gist() -> Arc<HostGistEntry> {
    static MISSING: OnceLock<Arc<HostGistEntry>> = OnceLock::new();
    MISSING
        .get_or_init(|| {
            Arc::new(HostGistEntry {
                name: String::new(),
                component_id: String::new(),
                version: 0,
                ops: Vec::new(),
                predicates: BTreeMap::new(),
                ordering: Vec::new(),
                leaf_key: None,
                union: Arc::new(|_: &[u8], _: &[u8]| Vec::new()),
                canonical_union: false,
                consistent: None,
            })
        })
        .clone()
}

/// The `XX002` of maintaining a GiST index over a host type whose opclass this environment does not
/// provide.
pub(crate) fn missing_gist_err(h: &HostTypeRef) -> EngineError {
    if let Some(e) = &h.entry
        && e.unavailable.is_some()
    {
        return e.unavailable_err();
    }
    EngineError::new(
        SqlState::CollationVersionMismatch,
        format!(
            "type \"{}\" is not available: it registers no GiST operator class",
            h.name
        ),
    )
}

// ---- the built-in types as registrations (builtin-registration.md §3.6 items 1–2, D6) ----------

/// The built-in scalar types are registrations (builtin-registration.md §3.6 items 1–2, D6): each is
/// a [`HostType`] built from its scalars.toml row that names its type codec
/// (spec/functions/kernels.toml `[[codec]]`), and `register_builtins` registers every one through
/// `register_type`, the role types first. A built-in's entry is built once per process by the same
/// conversion `register_type` applies to a host type ([`HostType::new_entry`]), in a fixed order
/// ([`BUILTIN_ID_ORDER`]: uuid first, then bytea, the integers, the temporal types, boolean, the
/// floats, the string types, decimal, interval and the json types, host-types.md §2.2), so every
/// environment registers the same entry.
///
/// `uuid` and `bytea` hold their values as host bodies (layout-classes.md §13.2, §13.7; inline as
/// [`Value::Uuid`] and [`Value::Bytea`], no type handle per value); every other built-in keeps its
/// inline value form (`Value::Int`, `Value::Date`, `Value::Text`, `Value::Jsonb`, …: 7b item 6, 7c
/// item 4, 7d item 4, 7f item 3, 7g item 5, 7h item 5, 7j item 6) and its catalog type stays
/// `Type::Scalar` of its own scalar, never its class's carrier, bound to its entry through
/// [`preloaded_of_scalar`]. The type-level input and output are its codec's; the session-zone input
/// and rendering of `timestamptz`, the typmods' application and every cast, operator and function
/// stay the engine's (7c item 3, 7g item 3, 7h item 3).
struct Builtins {
    /// Every built-in type as a registration, in scalars.toml order (§3.6 item 1). Each names its
    /// codec, the codec row naming the type.
    types: Vec<HostType>,
    /// The process-wide entries, in [`BUILTIN_ID_ORDER`].
    entries: Vec<HostEntry>,
}

/// The order the built-in entries are built in (host-types.md §2.2); the `*_entry` accessors index
/// it.
const BUILTIN_ID_ORDER: [&str; 19] = [
    "uuid",
    "bytea",
    "i16",
    "i32",
    "i64",
    "date",
    "time",
    "timestamp",
    "timestamptz",
    "boolean",
    "f32",
    "f64",
    "text",
    "bpchar",
    "decimal",
    "interval",
    "json",
    "jsonb",
    "jsonpath",
];

/// The built-in types and their process-wide entries, built on first use.
fn builtins() -> &'static Builtins {
    static BUILTINS: OnceLock<Builtins> = OnceLock::new();
    BUILTINS.get_or_init(|| {
        let mut types: Vec<HostType> = crate::layout_gen::SCALAR_LAYOUTS
            .iter()
            .map(builtin_type)
            .collect();
        let mut entries = Vec::with_capacity(BUILTIN_ID_ORDER.len());
        for name in BUILTIN_ID_ORDER {
            let Some(t) = types.iter_mut().find(|t| t.name == name) else {
                panic!("BUG: no built-in type {name}");
            };
            let kind = if t.not_comparable {
                HOST_KIND_NOT_COMPARABLE
            } else {
                HOST_KIND_CLASS
            };
            let e = HostEntry(Arc::new(t.new_entry(kind, t.width as u8)));
            t.interned = Some(e.clone());
            entries.push(e);
        }
        Builtins { types, entries }
    })
}

/// A built-in type as a registration, from its scalars.toml row (no value entry is built here).
fn builtin_type(row: &'static crate::layout_gen::ScalarLayoutRow) -> HostType {
    use crate::layout_gen::RULE_NONE;
    let codec = crate::kernels_gen::ENGINE_CODEC_ROWS
        .iter()
        .find(|c| c.builtin == row.id)
        .map(|c| c.name.to_string());
    HostType {
        name: row.id.to_string(),
        component_id: String::new(),
        version: 0,
        class: row.class,
        width: usize::from(row.param),
        input: None,
        output: None,
        int_input: None,
        int_output: None,
        bool_input: None,
        bool_output: None,
        key: None,
        // A row whose equality and order are `none` (json, jsonpath) is a not-comparable type
        // (layout-classes.md §13.3 item 4, §13.7 7j item 3). bpchar's custom comparison stays the
        // engine's (7g item 3), so it keeps the class kind.
        not_comparable: row.equality == RULE_NONE && row.order == RULE_NONE,
        category: char::from(row.category),
        preferred: row.preferred,
        typmod: None,
        class_rule: None,
        typmod_read: None,
        session_read: None,
        codec,
        builtin: Some(row),
        interned: None,
        class_input: None,
        class_output: None,
        stored_range: None,
    }
}

impl HostType {
    /// `register_type`'s check of a type's typmod-aware and session-reading inputs
    /// (builtin-registration.md §7 step 6c item 6c): each in its class's lane form, a bool class
    /// taking neither, and a typmod input only on a type with a type modifier (SQLSTATE `22023`).
    fn check_input_forms(&self) -> Result<()> {
        let integer = crate::layout::class_info(self.class).integer;
        let err = |what: &str| {
            Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!("host type {}: {what}", self.name),
            ))
        };
        match &self.session_read {
            Some(_) if self.class == LayoutClass::Bool => {
                return err("a bool class takes no session input");
            }
            Some(HostSessionRead::Bytes(_)) if integer => {
                return err("an integer class takes its session input with with_int_session_input");
            }
            Some(HostSessionRead::Int(_)) if !integer => {
                return err("a bytes class takes its session input with with_session_input");
            }
            _ => {}
        }
        let Some(read) = &self.typmod_read else {
            return Ok(());
        };
        if self.typmod.is_none() {
            return err("a typmod input needs a type modifier");
        }
        match (integer, read.integer()) {
            (true, false) => {
                err("an integer class takes its typmod input with with_int_typmod_input")
            }
            (false, true) => err("a bytes class takes its typmod input with with_typmod_input"),
            _ => Ok(()),
        }
    }

    /// The entry `register_type` registers for this type (kind and width validated by it): its own
    /// callbacks, or its codec's input and output in its class's value form. A built-in's entry also
    /// takes its codec's inline forms and typmod packing, its scalar binding and its directory flags
    /// (builtin-registration.md §3.6 item 1).
    pub(crate) fn new_entry(&self, kind: u8, width: u8) -> HostTypeEntry {
        let mut e = HostTypeEntry {
            name: self.name.clone(),
            component_id: self.component_id.clone(),
            component: 0,
            version: self.version,
            layout: HostLayout {
                kind,
                ..HostLayout::of_class(self.class, width)
            },
            input: self.input.clone(),
            output: self.output.clone(),
            int_input: self.int_input.clone(),
            int_output: self.int_output.clone(),
            bool_input: self.bool_input.clone(),
            bool_output: self.bool_output.clone(),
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
            decl_typmod: None,
            typmod_input: None,
            clock_literal: None,
            decimal_input: None,
            decimal_output: None,
            interval_input: None,
            interval_output: None,
            jsonb_input: None,
            jsonb_output: None,
            width_of_typmod: None,
            gist: None,
            named_gist: Vec::new(),
            gin: None,
            key: self.key.clone(),
            unavailable: None,
            scalar: None,
            is_preloaded: false,
            dir_flags: 0,
            packing: None,
            category: self.category as u8,
            preferred: self.preferred,
            typmod: self.typmod.clone(),
            class_rule: self.class_rule.clone(),
            host_typmod_read: self.typmod_read.clone(),
            host_session_read: self.session_read.clone(),
            zone_output: false,
            class_input: self.class_input.clone(),
            class_output: self.class_output.clone(),
            stored_range: self.stored_range.clone(),
            spill_id: OnceLock::new(),
        };
        let Some(c) = self
            .codec
            .as_deref()
            .and_then(crate::engine_codec::engine_codec_named)
        else {
            return e;
        };
        e.input.clone_from(&c.input);
        e.output.clone_from(&c.output);
        e.int_input.clone_from(&c.int_input);
        e.int_output.clone_from(&c.int_output);
        e.bool_input.clone_from(&c.bool_input);
        e.bool_output.clone_from(&c.bool_output);
        let Some(row) = self.builtin else {
            // A host type naming a codec takes its typmod rules and session input as the host
            // fields express them (builtin-registration.md §7 step 6c items 6c, 6d):
            // timestamp_io's, timestamptz_io's and time_io's precision as typmod_in / typmod_out /
            // typmod_apply, timestamptz_io's zone input, and its session output, rendering in the
            // session zone; time_io's stored range (A-3); a float, decimal, interval or jsonb
            // codec's input and output in its class's lane, with decimal_io's numeric(p,s) and
            // interval_io's precision (and its typmod input).
            if let Some(tm) = &c.host_typmod {
                e.typmod = Some(tm.clone());
            }
            if c.row.session_input {
                e.zone_input = c.zone_input;
                e.zone_output = true;
            }
            e.stored_valid = c.stored_valid;
            e.class_input.clone_from(&c.host_class_input);
            e.class_output.clone_from(&c.host_class_output);
            if let Some(read) = &c.host_class_typmod_input {
                e.host_typmod_read = Some(HostTypmodRead::Class(read.clone()));
            }
            // decimal_io's typmod is numeric(p,s)'s packing, recorded in the type directory (flags
            // bit 7), so a column declared with one takes numeric(p,s)'s fixed-width slot (§7 step
            // 7f).
            e.layout.dec_pack = c.row.typmod == "decimal";
            return e;
        };
        e.float_input.clone_from(&c.float_input);
        e.float_output.clone_from(&c.float_output);
        e.string_input.clone_from(&c.string_input);
        e.string_output.clone_from(&c.string_output);
        e.value_kind = c.value_kind;
        e.session_input = c.session_input;
        e.zone_input = c.zone_input;
        e.cast_identity_bare = c.cast_identity_bare;
        e.select_literal = c.select_literal;
        e.stored_valid = c.stored_valid;
        e.inline_typmod = c.inline_typmod;
        e.decl_typmod = c.decl_typmod;
        e.typmod_input = c.typmod_input;
        e.clock_literal = c.clock_literal;
        e.jsonb_input.clone_from(&c.jsonb_input);
        e.jsonb_output.clone_from(&c.jsonb_output);
        e.decimal_input.clone_from(&c.decimal_input);
        e.decimal_output.clone_from(&c.decimal_output);
        e.interval_input.clone_from(&c.interval_input);
        e.interval_output.clone_from(&c.interval_output);
        e.width_of_typmod = c.width_of_typmod;
        e.packing = c.packing;
        // A built-in type with a scalar member keeps its inline value form and its scalar. One with
        // none is its entry alone (builtin-registration.md §3.6 item 5): its values are host bodies
        // (uuid, bytea), or keep the inline value form its codec gives them (json's
        // `Value::Json`), which no host form shares.
        e.is_preloaded = true;
        e.scalar = ScalarType::from_name(row.id);
        e.dir_flags = preloaded_dir_flags(row);
        e
    }
}

/// The built-in types as registrations, in scalars.toml order.
pub(crate) fn builtin_types() -> &'static [HostType] {
    &builtins().types
}

/// The preloaded `uuid` (layout-classes.md §13.2, host-types.md §2.2): class `bytes(16)`, codec
/// `uuid_io` (`uuid_in`/`uuid_out`).
pub(crate) fn uuid_entry() -> &'static HostEntry {
    &builtins().entries[0]
}

/// The persisted reference of a `uuid` column, field or element type: the preloaded entry, bound.
pub(crate) fn uuid_type_ref() -> HostTypeRef {
    HostTypeRef::of_entry(uuid_entry())
}

/// `uuid_in` (types.md §14): PostgreSQL's flexible uuid input over text, `22P02` on malformed
/// input. The `uuid_io` codec's input.
pub(crate) fn uuid_in(text: &str) -> Result<[u8; 16]> {
    crate::value::parse_uuid(text).map_err(|detail| {
        EngineError::new(
            SqlState::InvalidTextRepresentation,
            format!("invalid input syntax for type uuid: {detail}"),
        )
    })
}

/// The preloaded `bytea` (layout-classes.md §13.7, host-types.md §2.2): class `varbytes`, codec
/// `bytea_io` (`byteain`/`byteaout`, types.md §13).
pub(crate) fn bytea_entry() -> &'static HostEntry {
    &builtins().entries[1]
}

/// The persisted reference of a `bytea` column, field or element type: the preloaded entry, bound.
pub(crate) fn bytea_type_ref() -> HostTypeRef {
    HostTypeRef::of_entry(bytea_entry())
}

/// `byteain` (types.md §13): the `\x` hex or the escape input form, `22P02` on malformed input.
/// The `bytea_io` codec's input.
pub(crate) fn byteain(text: &str) -> Result<Vec<u8>> {
    crate::executor::decode_bytea_literal(text)
}

/// The preloaded integers (layout-classes.md §13.7 7b): classes `int16`, `int32` and `int64`, codecs
/// `int16_io`, `int32_io` and `int64_io`.
pub(crate) fn i16_entry() -> &'static HostEntry {
    &builtins().entries[2]
}

/// The preloaded `i32` ([`i16_entry`]).
pub(crate) fn i32_entry() -> &'static HostEntry {
    &builtins().entries[3]
}

/// The preloaded `i64` ([`i16_entry`]).
pub(crate) fn i64_entry() -> &'static HostEntry {
    &builtins().entries[4]
}

/// The preloaded temporal types (layout-classes.md §13.7 7c): `date` of class `int32`, `time`,
/// `timestamp` and `timestamptz` of class `int64`, codecs `date_io`, `time_io`, `timestamp_io` and
/// `timestamptz_io` (the last taken in UTC).
pub(crate) fn date_entry() -> &'static HostEntry {
    &builtins().entries[5]
}

/// The preloaded `time` ([`date_entry`]).
pub(crate) fn time_entry() -> &'static HostEntry {
    &builtins().entries[6]
}

/// The preloaded `timestamp` ([`date_entry`]).
pub(crate) fn timestamp_entry() -> &'static HostEntry {
    &builtins().entries[7]
}

/// The preloaded `timestamptz` ([`date_entry`]).
pub(crate) fn timestamptz_entry() -> &'static HostEntry {
    &builtins().entries[8]
}

/// The preloaded `boolean` (layout-classes.md §13.7 7d): class `bool`, codec `bool_io`.
pub(crate) fn bool_entry() -> &'static HostEntry {
    &builtins().entries[9]
}

/// The preloaded floats (layout-classes.md §13.7 7f): classes `float32` and `float64`, codecs
/// `float32_io` and `float64_io`. No host type may claim a float class.
pub(crate) fn f32_entry() -> &'static HostEntry {
    &builtins().entries[10]
}

/// The preloaded `f64` ([`f32_entry`]).
pub(crate) fn f64_entry() -> &'static HostEntry {
    &builtins().entries[11]
}

/// The preloaded string types (layout-classes.md §13.7 7g): `text` and `bpchar`, both of class
/// `varbytes`, codecs `text_io` and `bpchar_io`. `varchar(n)` is `text` with a length typmod, so it
/// has no entry.
pub(crate) fn text_entry() -> &'static HostEntry {
    &builtins().entries[12]
}

/// The preloaded `bpchar` ([`text_entry`]).
pub(crate) fn bpchar_entry() -> &'static HostEntry {
    &builtins().entries[13]
}

/// The preloaded `decimal` and `interval` (layout-classes.md §13.7 7h): classes `decimal` and
/// `interval`, codecs `decimal_io` (with its typmod-to-width rule, [`decimal_width_of_typmod`]) and
/// `interval_io`. No host type may claim either class.
pub(crate) fn decimal_entry() -> &'static HostEntry {
    &builtins().entries[14]
}

/// The preloaded `interval` ([`decimal_entry`]).
pub(crate) fn interval_entry() -> &'static HostEntry {
    &builtins().entries[15]
}

/// `decimal`'s rule from typmod to stored width (layout-classes.md §13.7 7h item 2; decimal.md
/// §6a), its codec's: a `numeric(p,s)` table column takes a 2-byte slot for `p ≤ 4`, 4 for `p ≤ 9`,
/// 8 for `p ≤ 18` and 16 for `p ≤ 38` (format.md "Fixed-width column slot"; v61 for 16); a wider
/// precision or an unconstrained `numeric` keeps the variable-width codec (0). The class is
/// `decimal` at every width (§14 item 10).
pub(crate) fn decimal_width_of_typmod(tm: Typmod) -> u8 {
    match tm.decimal.map(|d| d.precision) {
        Some(1..=4) => 2,
        Some(5..=9) => 4,
        Some(10..=18) => 8,
        Some(19..=38) => 16,
        _ => 0,
    }
}

/// The preloaded `json`, `jsonb` and `jsonpath` (layout-classes.md §13.7 7j): `json` and `jsonpath`
/// of class `varbytes`, both not comparable (their rows' `equality` and `order` are `none`), and
/// `jsonb` of its own class `jsonb`; codecs `json_io`, `jsonb_io` and `jsonpath_io`. Every one is
/// storable (a `jsonpath` value as its canonical text, jsonpath.md §1, format v75). No host type may
/// claim the class `jsonb`.
pub(crate) fn json_entry() -> &'static HostEntry {
    &builtins().entries[16]
}

/// The preloaded `jsonb` ([`json_entry`]).
pub(crate) fn jsonb_entry() -> &'static HostEntry {
    &builtins().entries[17]
}

/// The preloaded `jsonpath` ([`json_entry`]).
pub(crate) fn jsonpath_entry() -> &'static HostEntry {
    &builtins().entries[18]
}

/// The preloaded type the catalog family of scalar `s` names (every built-in scalar has one —
/// host-types.md §2.2). A body-held one (`uuid`, `bytea`) is the catalog type itself
/// ([`crate::types::Type::of_scalar`]); every other built-in scalar's catalog type (an integer's, a
/// temporal type's, `boolean`'s, a float's, a string type's, `decimal`'s, `interval`'s, a json
/// type's) is its own scalar, bound to this entry.
pub(crate) fn preloaded_of_scalar(s: ScalarType) -> Option<&'static HostEntry> {
    match s {
        ScalarType::Int16 => Some(i16_entry()),
        ScalarType::Int32 => Some(i32_entry()),
        ScalarType::Int64 => Some(i64_entry()),
        ScalarType::Bool => Some(bool_entry()),
        ScalarType::Float32 => Some(f32_entry()),
        ScalarType::Float64 => Some(f64_entry()),
        ScalarType::Text => Some(text_entry()),
        ScalarType::Bpchar => Some(bpchar_entry()),
        ScalarType::Decimal => Some(decimal_entry()),
        // A class carrier names no type (builtin-registration.md §3.6 item 5).
        ScalarType::CarrierBytes
        | ScalarType::CarrierVarbytes
        | ScalarType::CarrierJsonb
        | ScalarType::CarrierInterval => None,
    }
}

/// The built-in type named `name` that has no scalar member (`uuid`, `bytea`, `json`, `jsonb`,
/// `jsonpath`, `time`: builtin-registration.md §3.6 item 5), by its id or one of its scalars.toml
/// aliases (`time without time zone`), if any. Every other built-in scalar (the integers, the
/// temporal types with a scalar member, `boolean`, the floats, the string types, `decimal`,
/// `interval`) is named through [`ScalarType::from_name`] (its aliases included; `char`/`character`
/// through the type grammar's `bpchar`) and answers there as the built-in scalar it is bound to.
pub(crate) fn preloaded_named(name: &str) -> Option<&'static HostEntry> {
    // Each spelling of a scalarless row, to its entry's place in [`BUILTIN_ID_ORDER`]: read from the
    // layout rows alone, so a lookup touches the entries only for such a name.
    static NAMES: OnceLock<std::collections::HashMap<&'static str, usize>> = OnceLock::new();
    let names = NAMES.get_or_init(|| {
        let mut m = std::collections::HashMap::new();
        for row in crate::layout_gen::SCALAR_LAYOUTS {
            if ScalarType::from_name(row.id).is_some() {
                continue;
            }
            let i = BUILTIN_ID_ORDER
                .iter()
                .position(|n| *n == row.id)
                .expect("every built-in type has an entry");
            m.insert(row.id, i);
            for a in row.aliases {
                m.insert(*a, i);
            }
        }
        m
    });
    names.get(name).map(|&i| &builtins().entries[i])
}

/// The non-role built-in type named `slot` (`uuid`, `date`, `json`, …: builtin-registration.md §3.6
/// item 5), if any: a catalog slot naming it is that entry's exact slot (§7 step 6c item 6b), as a
/// host function's `family:uuid` is. The role types (D6) are not among them: a slot naming one of
/// their groups is a family slot.
pub(crate) fn type_slot_entry(slot: &str) -> Option<&'static HostEntry> {
    scalarless_builtin_named(slot).filter(|e| e.name == slot)
}

/// The built-in type named `name` that has no scalar member (`uuid`, `bytea`, `json`, `jsonb`:
/// builtin-registration.md §3.6 item 5), if any: such a type is its registered entry alone, and
/// every place a built-in type name resolves reads it as that entry ([`Type::builtin_named`],
/// [`SigType::builtin_named`]).
pub(crate) fn scalarless_builtin_named(name: &str) -> Option<&'static HostEntry> {
    preloaded_named(name).filter(|e| e.scalarless_builtin())
}

/// A preloaded type's type-directory flags (layout-classes.md §13.8 item 3; format.md *Type directory
/// entry*): its scalars.toml rules, `equality`/`order`/`key` `custom` setting bits 0–2 and
/// `equality`/`order` `none` bits 3–4 (`bpchar` `0x07`, `json` and `jsonpath` `0x18`, every other 0).
pub(crate) fn preloaded_dir_flags(row: &crate::layout_gen::ScalarLayoutRow) -> u8 {
    use crate::layout_gen::{RULE_CUSTOM, RULE_NONE};
    let mut f = 0u8;
    if row.equality == RULE_CUSTOM {
        f |= 0x01;
    }
    if row.order == RULE_CUSTOM {
        f |= 0x02;
    }
    if row.key == RULE_CUSTOM {
        f |= 0x04;
    }
    if row.equality == RULE_NONE {
        f |= 0x08;
    }
    if row.order == RULE_NONE {
        f |= 0x10;
    }
    f
}

/// The preloaded type named `name` by its scalars.toml id (the type directory's key, layout-classes.md
/// §13.8 item 1), if any: every built-in scalar's entry.
pub(crate) fn preloaded_by_id(name: &str) -> Option<&'static HostEntry> {
    ScalarType::from_name(name)
        .and_then(preloaded_of_scalar)
        .or_else(|| scalarless_builtin_named(name))
        .filter(|e| e.name == name)
}

/// A type directory entry's flags bit 6: the type registers its own GiST opclass, so a GiST index
/// over it uses the host bound codec, not the scalar `=` opclass's (layout-classes.md §9,
/// host-types.md §8). Bits 0–4 are the kind ([`HOST_KIND_MASK`], §2.3), bit 5 the class-rule pairs
/// (format.md *Type directory entry*), bit 7 [`HOST_FLAG_DEC_PACK`].
pub(crate) const HOST_FLAG_GIST: u8 = 0x40;

/// A type directory entry's flags bit 7 (format v89; builtin-registration.md §7 step 7f): a
/// `decimal`-class host type naming `decimal_io`, so its typmod is `numeric(p,s)`'s packing and a
/// table column declared with one stores in `numeric(p,s)`'s 2-, 4-, 8- or 16-byte slot. `XX001` on
/// any other class or on a preloaded entry.
pub(crate) const HOST_FLAG_DEC_PACK: u8 = 0x80;

/// A host type's kind (host-types.md §2.3) as its descriptor flags bits 0–4 record it (§8,
/// format v69): compares by its class.
pub(crate) const HOST_KIND_CLASS: u8 = 0;
/// A custom key: custom equality, order and key.
pub(crate) const HOST_KIND_CUSTOM_KEY: u8 = 0x07;
/// Not comparable: not equatable, not orderable.
pub(crate) const HOST_KIND_NOT_COMPARABLE: u8 = 0x18;
/// The descriptor flags bits that record the kind.
pub(crate) const HOST_KIND_MASK: u8 = 0x1F;

/// A host type's layout as its descriptor records it (host-types.md §8, format v69): the class's
/// descriptor byte (layout_classes.toml `code`), a `bytes(n)` class's `n` (0 otherwise), the
/// flags bit 6 (the type registers its own GiST opclass), bit 7 (it names `decimal_io`'s typmod
/// packing, v89) and bits 0–4 (the kind, §2.3).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub(crate) struct HostLayout {
    pub(crate) code: u8,
    pub(crate) width: u8,
    pub(crate) gist: bool,
    /// [`HOST_FLAG_DEC_PACK`]: a `decimal`-class type naming `decimal_io`, whose table columns
    /// declared `(p,s)` take `numeric(p,s)`'s fixed-width slot (builtin-registration.md §7 step 7f).
    /// A registered entry sets it from its codec, a placeholder from its recorded descriptor, so the
    /// slot decodes without the registration (host-types.md §9).
    pub(crate) dec_pack: bool,
    /// [`HOST_KIND_CLASS`], [`HOST_KIND_CUSTOM_KEY`] or [`HOST_KIND_NOT_COMPARABLE`].
    pub(crate) kind: u8,
}

impl HostLayout {
    /// The `varbytes` layout with no GiST opclass.
    pub(crate) const VARBYTES: HostLayout = HostLayout {
        code: 0,
        width: 0,
        gist: false,
        dec_pack: false,
        kind: HOST_KIND_CLASS,
    };

    /// The layout a descriptor records as its class code, width and flags (bits 0–4, 6 and 7).
    pub(crate) fn of_dir(code: u8, width: u8, flags: u8) -> HostLayout {
        HostLayout {
            code,
            width,
            gist: flags & HOST_FLAG_GIST != 0,
            dec_pack: flags & HOST_FLAG_DEC_PACK != 0,
            kind: flags & HOST_KIND_MASK,
        }
    }

    /// The descriptor flags this layout records: the kind, bit 6 and bit 7.
    pub(crate) fn dir_flags(&self) -> u8 {
        let mut flags = self.kind;
        if self.gist {
            flags |= HOST_FLAG_GIST;
        }
        if self.dec_pack {
            flags |= HOST_FLAG_DEC_PACK;
        }
        flags
    }

    /// The layout of class `c` (a class a host may claim, or a preloaded float's) with width `width`
    /// (`bytes(n)` only).
    pub(crate) fn of_class(c: LayoutClass, width: u8) -> HostLayout {
        HostLayout {
            code: crate::layout::class_info(c).code,
            width: if c == LayoutClass::Bytes { width } else { 0 },
            gist: false,
            dec_pack: false,
            kind: HOST_KIND_CLASS,
        }
    }

    /// Whether the type compares by a custom key (host-types.md §2.3).
    pub(crate) fn custom_key(&self) -> bool {
        self.kind == HOST_KIND_CUSTOM_KEY
    }

    /// Whether the type has an equality and an order (host-types.md §2.3).
    pub(crate) fn comparable(&self) -> bool {
        self.kind != HOST_KIND_NOT_COMPARABLE
    }

    /// Whether a use of this layout has a key encoding: a comparable type's, but not the `jsonb`
    /// class's, which has an equality and no key yet — kept by name of the class (layout-classes.md
    /// §13.7 7j item 3; no host type may claim the class).
    pub(crate) fn keyable(&self) -> bool {
        self.comparable() && self.class() != LayoutClass::Jsonb
    }

    /// The class. The code is one a host may claim (registration and the descriptor reader check
    /// it), or a preloaded type's own class (the floats', layout-classes.md §13.7 7f).
    pub(crate) fn class(&self) -> LayoutClass {
        crate::layout::class_of_code(self.code).unwrap_or(LayoutClass::Varbytes)
    }

    /// Whether the class is an integer class.
    pub(crate) fn is_int(&self) -> bool {
        crate::layout::class_info(self.class()).integer
    }

    /// A `bytes(n)` class's `n`; `None` for every other class.
    pub(crate) fn bytes_width(&self) -> Option<usize> {
        (self.class() == LayoutClass::Bytes).then_some(self.width as usize)
    }

    /// The stored body's constant width: a `bytes(n)` class's `n`, an integer class's width; `None`
    /// for a variable-width class (varbytes). A table load: it is asked per stored value.
    pub(crate) fn fixed_width(&self) -> Option<usize> {
        crate::layout::host_fixed_width(self.code, self.width)
    }

    /// The built-in scalar whose byte rules the class takes ([`HostTypeEntry::carrier`]).
    pub(crate) fn carrier(&self) -> ScalarType {
        match self.class() {
            LayoutClass::Bool => ScalarType::Bool,
            LayoutClass::Int16 => ScalarType::Int16,
            LayoutClass::Int32 => ScalarType::Int32,
            LayoutClass::Int64 => ScalarType::Int64,
            LayoutClass::Bytes => ScalarType::CarrierBytes,
            LayoutClass::Jsonb => ScalarType::CarrierJsonb,
            LayoutClass::Interval => ScalarType::CarrierInterval,
            // The float and decimal classes' carriers are their built-in types
            // (builtin-registration.md §7 step 6c item 6d).
            LayoutClass::Float32 => ScalarType::Float32,
            LayoutClass::Float64 => ScalarType::Float64,
            LayoutClass::Decimal => ScalarType::Decimal,
            _ => ScalarType::CarrierVarbytes,
        }
    }

    /// Whether a use of this layout holds `v`, a non-NULL value of a type of its value form
    /// (layout-classes.md §13.7 7i): an integer in an integer class's range, a body of a `bytes(n)`
    /// class's width; every value of another class.
    pub(crate) fn holds(&self, v: &HostValue) -> bool {
        if let Some(n) = v.as_int() {
            return !self.is_int() || self.carrier().in_range(n);
        }
        match self.bytes_width() {
            Some(w) => v.bytes().map(<[u8]>::len) == Some(w),
            None => true,
        }
    }

    /// Whether the scalar `=` GiST opclass serves a column of this layout: the type registers no
    /// opclass of its own and its class has a constant key width (`int*`, `bool`, `bytes(n)`, and
    /// `interval`, whose one type is the preloaded interval; host-types.md §4, gist.md §6).
    pub(crate) fn gist_scalar(&self) -> bool {
        !self.gist
            && (self.is_int()
                || matches!(
                    self.class(),
                    LayoutClass::Bool
                        | LayoutClass::Bytes
                        | LayoutClass::Interval
                        | LayoutClass::Float32
                        | LayoutClass::Float64
                ))
    }

    /// The class's constant key width: 2/4/8 for an integer class, 1 for `bool`, `n` for
    /// `bytes(n)`, 16 for `interval`, 0 for `varbytes` — the width the planner's fixed-width key
    /// paths take (`peel_width`).
    pub(crate) fn key_width(&self) -> usize {
        match self.bytes_width() {
            Some(n) => n,
            None if self.is_int()
                || matches!(
                    self.class(),
                    LayoutClass::Bool
                        | LayoutClass::Interval
                        | LayoutClass::Float32
                        | LayoutClass::Float64
                ) =>
            {
                self.carrier().class_key_width()
            }
            None => 0,
        }
    }

    /// The built-in scalar a key bound over this layout seeks by: the class's carrier for an
    /// integer class, `bool` and `bytes(16)`, `bytea` (the terminated key form, which no
    /// fixed-width rule reads) otherwise. The bound encoders key a host value by its class whatever
    /// this is.
    pub(crate) fn key_scalar(&self) -> ScalarType {
        match self.class() {
            LayoutClass::Bool | LayoutClass::Int16 | LayoutClass::Int32 | LayoutClass::Int64 => {
                self.carrier()
            }
            LayoutClass::Bytes if self.width == 16 => ScalarType::CarrierBytes,
            // A float, decimal, interval or jsonb class's carrier: the key of the built-in type of
            // the class (builtin-registration.md §7 step 6c item 6d).
            LayoutClass::Interval
            | LayoutClass::Float32
            | LayoutClass::Float64
            | LayoutClass::Decimal
            | LayoutClass::Jsonb => self.carrier(),
            _ => ScalarType::CarrierVarbytes,
        }
    }

    /// The layout as a message names it: the class name, `bytes(n)` with its width, its kind
    /// (host-types.md §2.3), and whether the type has its own GiST opclass.
    pub(crate) fn name(&self) -> String {
        let mut name = match self.bytes_width() {
            Some(n) => format!("bytes({n})"),
            None => crate::layout::class_info(self.class()).name.to_string(),
        };
        match self.kind {
            HOST_KIND_CUSTOM_KEY => name.push_str(" with a custom key"),
            HOST_KIND_NOT_COMPARABLE => name.push_str(", not comparable"),
            _ => {}
        }
        if self.gist {
            name.push_str(" with a GiST operator class");
        }
        if self.dec_pack {
            name.push_str(" with numeric(p,s) slots");
        }
        name
    }
}

/// A use of a host type as a resolved storage type ([`ColType::Host`](crate::catalog::ColType)):
/// the type's entry, whose registered form every value decoded from the use takes, and the layout
/// the use stores in, which a class rule may make differ from the entry's (layout-classes.md §13.7
/// 7i). Every byte rule of the use — the codec body, the leaf slot and regions, the key image, the
/// GIN terms — reads `layout`, never the entry's; every value it decodes carries `entry`.
#[derive(Clone, PartialEq, Eq, Debug)]
pub struct HostUse {
    pub(crate) entry: HostEntry,
    pub(crate) layout: HostLayout,
    /// A table column's fixed-width `numeric(p,s)` slot (format v89, builtin-registration.md §7
    /// step 7f): a use of a `decimal`-class type naming `decimal_io` ([`HostLayout::dec_pack`])
    /// declared `(p,s)` with `p ≤ 38` stores in the leaf as [`ColType::FixedDecimal`]
    /// (crate::catalog::ColType) does. Set only by [`store_col_type`](crate::catalog::store_col_type)
    /// for a top-level column; a field, an element and every other use keep the variable-width codec.
    /// Its values stay host values: the slot's encoders read the carried decimal and its decoders wrap
    /// the decimal in the use's type.
    pub(crate) slot: Option<DecSlot>,
}

/// A fixed-width decimal slot: its width (2, 4, 8 or 16 bytes) and the column scale its unscaled
/// integer is read at (spec/fileformat/format.md "Fixed-width column slot").
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub(crate) struct DecSlot {
    pub(crate) width: u8,
    pub(crate) scale: i16,
}

impl HostUse {
    /// The use of `e` in its registered class: an expression's type, a cast's target, a use with
    /// no typmod.
    pub(crate) fn of(e: HostEntry) -> HostUse {
        let layout = e.recorded_layout();
        HostUse {
            entry: e,
            layout,
            slot: None,
        }
    }

    /// The use a persisted reference records: its bound entry (or an unavailable placeholder) in
    /// the class the reference records (its typmod's under a class rule, §13.7 7i item 3).
    pub(crate) fn of_ref(h: &HostTypeRef) -> HostUse {
        HostUse {
            entry: h.entry_or_placeholder(),
            layout: h.layout,
            slot: None,
        }
    }

    /// The use's layout class.
    pub(crate) fn class(&self) -> LayoutClass {
        self.layout.class()
    }

    /// Whether the use's class is an integer class (the type's is then one too).
    pub(crate) fn is_int(&self) -> bool {
        self.layout.is_int()
    }

    /// Whether the use's class is `bool`.
    pub(crate) fn is_bool(&self) -> bool {
        self.class() == LayoutClass::Bool
    }

    /// The use's `bytes(n)` `n`; `None` for every other class.
    pub(crate) fn bytes_width(&self) -> Option<usize> {
        self.layout.bytes_width()
    }

    /// The built-in scalar whose byte rules the use takes ([`HostLayout::carrier`]).
    pub(crate) fn carrier(&self) -> ScalarType {
        self.layout.carrier()
    }

    /// Whether the use's class holds `v`, a non-NULL value of the type (§13.7 7i item 6).
    pub(crate) fn fits(&self, v: &HostValue) -> bool {
        self.layout.holds(v)
    }

    /// The class error of a value the use's class cannot hold (layout-classes.md §13.7 7i item 5),
    /// as host-types.md §2.1 raises one for the type's own class: `22003` outside an integer class's
    /// range, `22000` for a `bytes(n)` body of another width. A use's class is of its type's value
    /// form, so no other mismatch can arise.
    pub(crate) fn check(&self, v: &Value) -> Result<()> {
        let Value::Host(h) = v else {
            return Ok(());
        };
        if self.fits(h) {
            return Ok(());
        }
        if let Some(n) = self.bytes_width() {
            return Err(EngineError::new(
                SqlState::DataException,
                format!(
                    "a value of host type {} must be {n} bytes, not {}",
                    self.entry.name,
                    h.bytes().map_or(0, <[u8]>::len)
                ),
            ));
        }
        Err(EngineError::new(
            SqlState::NumericValueOutOfRange,
            format!("value out of range for type {}", self.entry.name),
        ))
    }
}

/// A persisted host type identity (host-types.md §8).
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub struct HostIdent {
    pub(crate) name: String,
    pub(crate) component_id: String,
    pub(crate) version: u32,
    pub(crate) layout: HostLayout,
    /// Whether this is a preloaded type's identity: a built-in type with no scalar member (`uuid`,
    /// `bytea`), whose signature type is its entry (builtin-registration.md §3.6 item 5) and which
    /// is no host type ([`SigType::is_host`]).
    pub(crate) preloaded: bool,
}

/// One declared type of a host function, cast or operator: a built-in scalar, or a host type. Two
/// host signature types are equal when their names are.
#[derive(Clone, Debug)]
pub enum SigType {
    Scalar(ScalarType),
    Host(Arc<HostIdent>),
}

impl PartialEq for SigType {
    fn eq(&self, other: &SigType) -> bool {
        match (self, other) {
            (SigType::Scalar(a), SigType::Scalar(b)) => a == b,
            (SigType::Host(a), SigType::Host(b)) => a.name == b.name,
            _ => false,
        }
    }
}

impl Eq for SigType {}

/// Consistent with [`PartialEq`]: a type's identity is its name (layout-classes.md §14 item 13).
impl std::hash::Hash for SigType {
    fn hash<H: std::hash::Hasher>(&self, state: &mut H) {
        match self {
            SigType::Scalar(s) => {
                state.write_u8(0);
                s.canonical_name().hash(state);
            }
            SigType::Host(h) => {
                state.write_u8(1);
                h.name.hash(state);
            }
        }
    }
}

impl SigType {
    /// Whether this type's values are text that must be UTF-8 (`text`/`varchar`, `bpchar`, `json`,
    /// `jsonpath`: a type whose codec's value form is a string): a host lane result of one is UTF-8
    /// checked (layout-classes.md §13.7 item 5, extensibility.md §4.2.1).
    pub(crate) fn output_is_utf8_text(&self) -> bool {
        let e = match self {
            SigType::Scalar(s) => preloaded_of_scalar(*s),
            SigType::Host(_) => self.scalarless_builtin(),
        };
        e.is_some_and(|e| e.string_input.is_some())
    }

    /// [`Type::builtin_named`] as a signature type: a scalar member's, or a scalarless built-in's
    /// entry (builtin-registration.md §3.6 item 5).
    pub(crate) fn builtin_named(name: &str) -> Option<SigType> {
        if let Some(s) = ScalarType::from_name(name) {
            return Some(SigType::Scalar(s));
        }
        scalarless_builtin_named(name).map(|e| SigType::of_entry(e))
    }

    /// The signature type of a type entry. A preloaded type is the built-in scalar its catalog
    /// family names (`uuid`, `bytea`, the integers, the temporal types, `boolean`, the floats, the
    /// string types, `decimal`, `interval`), as a host function declares it by name (host-types.md §2.2), so a persisted
    /// signature writes the same bytes.
    pub(crate) fn of_entry(e: &HostTypeEntry) -> SigType {
        if let Some(s) = e.family_scalar() {
            return SigType::Scalar(s);
        }
        SigType::Host(Arc::new(HostIdent {
            name: e.name.clone(),
            component_id: e.component_id.clone(),
            version: e.version,
            layout: e.recorded_layout(),
            preloaded: e.preloaded(),
        }))
    }

    /// Whether this is a host-registered type: a built-in type, the scalarless ones (`uuid`,
    /// `bytea`) whose signature is their entry included, is none.
    pub(crate) fn is_host(&self) -> bool {
        matches!(self, SigType::Host(h) if !h.preloaded)
    }

    /// The preloaded entry of a built-in type with no scalar member (`uuid`, `bytea`), if this is
    /// one's signature (builtin-registration.md §3.6 item 5).
    pub(crate) fn scalarless_builtin(&self) -> Option<&'static HostEntry> {
        match self {
            SigType::Host(h) if h.preloaded => scalarless_builtin_named(&h.name),
            _ => None,
        }
    }

    /// Whether a value of this type carries a collation (`text` or `bpchar`, collation.md §1); a
    /// host type carries none.
    pub(crate) fn collatable(&self) -> bool {
        matches!(self, SigType::Scalar(s) if s.is_text_like())
    }

    /// The scalar type (a host type's class carrier, whose byte rules its values take).
    pub(crate) fn scalar(&self) -> ScalarType {
        match self {
            SigType::Scalar(s) => *s,
            SigType::Host(h) => h.layout.carrier(),
        }
    }

    /// The host type name, if a host type.
    pub(crate) fn host_name(&self) -> Option<&str> {
        match self {
            SigType::Host(h) => Some(&h.name),
            SigType::Scalar(_) => None,
        }
    }

    /// The type's name for messages and EXPLAIN.
    pub(crate) fn canonical_name(&self) -> String {
        match self {
            SigType::Scalar(s) => s.canonical_name().to_string(),
            SigType::Host(h) => h.name.clone(),
        }
    }
}

/// The host typmod a catalog type carries (host-types.md §2.5): a host type's, or an array's host
/// element's; `None` for none.
pub(crate) fn host_typmod_of(ty: &crate::types::Type) -> Option<i32> {
    match ty {
        crate::types::Type::Array(elem) => host_typmod_of(elem),
        crate::types::Type::Host(h) => h.typmod,
        _ => None,
    }
}

/// Host type `e` named with typmod `tm`: its name followed by `typmod_out` (`bounded(3)`), as jed
/// names a built-in type with its modifier.
pub(crate) fn host_typmod_name(e: &HostTypeEntry, tm: Option<i32>) -> String {
    match (tm, &e.typmod) {
        (Some(tm), Some(fns)) => format!("{}{}", e.name, (fns.output)(tm)),
        _ => e.name.clone(),
    }
}

/// A persisted host reference's name with its use's typmod.
pub(crate) fn host_ref_name(h: &HostTypeRef) -> String {
    match (&h.entry, h.typmod) {
        (Some(e), Some(_)) => host_typmod_name(e, h.typmod),
        _ => h.name.clone(),
    }
}

/// A persisted reference to a host type: its identity as the file records it (host-types.md §8),
/// bound to the environment's entry (or an unavailable placeholder) when the catalog is loaded or the
/// type is named in DDL. Equality is the identity.
#[derive(Clone)]
pub struct HostTypeRef {
    pub(crate) name: String,
    pub(crate) component_id: String,
    pub(crate) version: u32,
    /// The recorded layout (class, width, own-GiST flag): it fixes the bytes of the type's values
    /// and of a GiST index over it even when the type is not registered (§8, §9).
    pub(crate) layout: HostLayout,
    /// This use's type modifier (host-types.md §2.5: a column, field, element or domain base
    /// declared `bounded(3)`), `None` for none — the descriptor's flags bit 5 and its `i32` (§8,
    /// format v70). It is part of the use, not of the type's identity: two references of one type
    /// compare equal whatever their typmods.
    pub(crate) typmod: Option<i32>,
    pub(crate) entry: Option<HostEntry>,
}

impl HostTypeRef {
    pub(crate) fn of_entry(e: &HostEntry) -> HostTypeRef {
        HostTypeRef {
            name: e.name.clone(),
            component_id: e.component_id.clone(),
            version: e.version,
            layout: e.recorded_layout(),
            typmod: None,
            entry: Some(e.clone()),
        }
    }

    /// The bound entry, or an unavailable placeholder when unbound.
    pub(crate) fn entry_or_placeholder(&self) -> HostEntry {
        match &self.entry {
            Some(e) => e.clone(),
            None => HostTypeEntry::placeholder(
                &self.name,
                &self.component_id,
                self.version,
                self.layout,
                "it is not registered",
            ),
        }
    }

    /// Whether the scalar `=` GiST opclass serves a column of this type ([`HostLayout::gist_scalar`]).
    pub(crate) fn gist_scalar(&self) -> bool {
        self.layout.gist_scalar()
    }

    /// Whether this references a preloaded type (host-types.md §2.2), persisted by its stable type
    /// code.
    pub(crate) fn preloaded(&self) -> bool {
        self.entry.as_ref().is_some_and(|e| e.preloaded())
    }

    /// The type's name.
    pub fn name(&self) -> &str {
        &self.name
    }
}

impl PartialEq for HostTypeRef {
    fn eq(&self, other: &HostTypeRef) -> bool {
        self.name == other.name
            && self.component_id == other.component_id
            && self.version == other.version
    }
}

impl Eq for HostTypeRef {}

impl std::fmt::Debug for HostTypeRef {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            f,
            "HostTypeRef({} {} v{})",
            self.name, self.component_id, self.version
        )
    }
}

// ---- values -----------------------------------------------------------------------------------

/// A host value's representation (host-types.md §3): the canonical body of a bytes class
/// (`varbytes`, `bytes(n)`), the integer of an integer class, or the boolean of the `bool` class —
/// the last two held inline, as an `i64`'s and a `boolean`'s are, so building one allocates nothing
/// (layout-classes.md §6) — or the built-in value of a float, interval, decimal or jsonb class
/// (its carrier, builtin-registration.md §7 step 6c item 6d): a float32 class's binary32 and a
/// float64 class's binary64 and an interval held inline, a decimal or a jsonb tree boxed as the
/// built-in [`Value`]. Every form fits the `Vec`'s three words. The form is the value's own: a value
/// built by name ([`Value::host_bool`], [`Value::host_float`]) carries no class until it is bound
/// (a float built by name holds a binary64 until then).
#[derive(Clone)]
pub(crate) enum HostRepr {
    Body(Vec<u8>),
    Int(i64),
    Bool(bool),
    F32(f32),
    F64(f64),
    Interval(Interval),
    /// A decimal class's [`Value::Decimal`] or a jsonb class's [`Value::Jsonb`].
    Boxed(Box<Value>),
}

impl HostRepr {
    /// A fixed rank of the form, ordering values of different forms (never of one type).
    fn form_rank(&self) -> u8 {
        match self {
            HostRepr::Int(_) => 0,
            HostRepr::Bool(_) => 1,
            HostRepr::Body(_) => 2,
            HostRepr::F32(_) | HostRepr::F64(_) => 3,
            HostRepr::Interval(_) => 4,
            HostRepr::Boxed(_) => 5,
        }
    }

    /// The built-in value of a float, interval, decimal or jsonb class's form (its carrier,
    /// builtin-registration.md §7 step 6c item 6d), which every byte rule reads as it reads the
    /// built-in type's; `None` for a body, an integer or a boolean. A boxed carrier is borrowed.
    pub(crate) fn carried(&self) -> Option<std::borrow::Cow<'_, Value>> {
        use std::borrow::Cow;
        match self {
            HostRepr::F32(f) => Some(Cow::Owned(Value::Float32(*f))),
            HostRepr::F64(f) => Some(Cow::Owned(Value::Float64(*f))),
            HostRepr::Interval(iv) => Some(Cow::Owned(Value::Interval(*iv))),
            HostRepr::Boxed(v) => Some(Cow::Borrowed(v)),
            HostRepr::Body(_) | HostRepr::Int(_) | HostRepr::Bool(_) => None,
        }
    }
}

impl PartialEq for HostRepr {
    /// By form: a body, integer or boolean by its value; a carried form by its carrier's value
    /// equality (`-0` equals `0`, `1.5` equals `1.50`, `'1 day'` equals `'24 hours'`).
    fn eq(&self, other: &HostRepr) -> bool {
        match (self, other) {
            (HostRepr::Body(a), HostRepr::Body(b)) => a == b,
            (HostRepr::Int(a), HostRepr::Int(b)) => a == b,
            (HostRepr::Bool(a), HostRepr::Bool(b)) => a == b,
            (a, b) => match (a.carried(), b.carried()) {
                (Some(x), Some(y)) => x == y,
                _ => false,
            },
        }
    }
}

impl Eq for HostRepr {}

impl std::hash::Hash for HostRepr {
    /// Consistent with [`PartialEq`]: a carried form hashes its carrier.
    fn hash<H: std::hash::Hasher>(&self, state: &mut H) {
        match self {
            HostRepr::Body(b) => b.hash(state),
            HostRepr::Int(n) => n.hash(state),
            HostRepr::Bool(b) => b.hash(state),
            r => {
                if let Some(c) = r.carried() {
                    c.hash(state);
                }
            }
        }
    }
}

/// The payload of a [`Value::Host`]: the value's type and its body or integer.
#[derive(Clone)]
pub struct HostValue {
    pub(crate) ty: HostEntry,
    pub(crate) repr: HostRepr,
}

impl HostValue {
    /// The host type's name.
    pub fn type_name(&self) -> &str {
        &self.ty.name
    }

    /// The canonical body of a bytes-class value (empty for an integer- or bool-class value; read
    /// those with [`as_int`](Self::as_int) and [`as_bool`](Self::as_bool)).
    pub fn body(&self) -> &[u8] {
        match &self.repr {
            HostRepr::Body(b) => b,
            _ => &[],
        }
    }

    /// The value of an integer-class value; `None` for a value of any other class.
    pub fn as_int(&self) -> Option<i64> {
        match self.repr {
            HostRepr::Int(n) => Some(n),
            _ => None,
        }
    }

    /// The value of a bool-class value; `None` for a value of any other class.
    pub fn as_bool(&self) -> Option<bool> {
        match self.repr {
            HostRepr::Bool(b) => Some(b),
            _ => None,
        }
    }

    /// The value of a float-class value (a float32 class's widened); `None` for a value of any
    /// other class (builtin-registration.md §7 step 6c item 6d).
    pub fn as_float(&self) -> Option<f64> {
        match self.repr {
            HostRepr::F32(f) => Some(f64::from(f)),
            HostRepr::F64(f) => Some(f),
            _ => None,
        }
    }

    /// The value of a decimal-class value; `None` for a value of any other class.
    pub fn as_decimal(&self) -> Option<&Decimal> {
        match &self.repr {
            HostRepr::Boxed(v) => match &**v {
                Value::Decimal(d) => Some(d),
                _ => None,
            },
            _ => None,
        }
    }

    /// The value of an interval-class value; `None` for a value of any other class.
    pub fn as_interval(&self) -> Option<Interval> {
        match self.repr {
            HostRepr::Interval(iv) => Some(iv),
            _ => None,
        }
    }

    /// The value of a jsonb-class value; `None` for a value of any other class.
    pub fn as_jsonb(&self) -> Option<&JsonNode> {
        match &self.repr {
            HostRepr::Boxed(v) => match &**v {
                Value::Jsonb(n) => Some(n),
                _ => None,
            },
            _ => None,
        }
    }

    /// The built-in value of a float, interval, decimal or jsonb class's value (its carrier,
    /// [`HostRepr::carried`]); `None` for a value of a bytes, integer or bool class.
    pub(crate) fn carried(&self) -> Option<std::borrow::Cow<'_, Value>> {
        self.repr.carried()
    }

    /// The value's inline lane integer (host-types.md §8): an integer-class value's integer, a
    /// bool-class value's 0 or 1; `None` for a bytes-class value.
    pub(crate) fn inline_num(&self) -> Option<i64> {
        match self.repr {
            HostRepr::Int(n) => Some(n),
            HostRepr::Bool(b) => Some(i64::from(b)),
            _ => None,
        }
    }

    /// The body of a bytes-class value; `None` for an integer- or bool-class one.
    pub(crate) fn bytes(&self) -> Option<&[u8]> {
        match &self.repr {
            HostRepr::Body(b) => Some(b),
            _ => None,
        }
    }

    /// Whether this is a value of class `varbytes` (a bytea body): the class whose comparisons
    /// charge `varlen_compare` and whose body is a string payload (host-types.md §10).
    pub(crate) fn is_varbytes(&self) -> bool {
        matches!(self.repr, HostRepr::Body(_)) && self.ty.class() == LayoutClass::Varbytes
    }

    /// The value's key: the key of the built-in value of its class (host-types.md §8) — an integer
    /// class's integer key at its width, a `bool` value's `boolean` key (its one byte), a `bytes(n)`
    /// body's `n` bytes unframed, a `varbytes` body's
    /// `bytea` key — or a custom-key type's key under the `bytea` framing (§2.3). A custom-key type
    /// without its host code (an unavailable type, §9) has no key: its `XX002`.
    pub(crate) fn key(&self) -> Result<Vec<u8>> {
        self.key_in(&self.ty.layout)
    }

    /// The value's key in a slot of `layout`, the class of the use it keys into (host-types.md §8;
    /// layout-classes.md §13.7 7i): an integer as the integer of the slot's width, a body as a
    /// `bytes(n)` slot's raw bytes or a `varbytes` slot's terminated bytes. The caller has checked the
    /// value fits the slot's class; a use's class is of the type's value form, and a custom-key type
    /// has no class rule, so its slot is its own class.
    pub(crate) fn key_in(&self, layout: &HostLayout) -> Result<Vec<u8>> {
        Ok(match &self.repr {
            HostRepr::Int(n) if layout.is_int() => {
                crate::encoding::encode_int(layout.carrier(), *n)
            }
            HostRepr::Int(n) => crate::encoding::encode_int(self.ty.carrier(), *n),
            HostRepr::Bool(b) => crate::encoding::encode_bool(*b),
            HostRepr::Body(b) if layout.class() == LayoutClass::Bytes => b.clone(),
            HostRepr::Body(b) => match &self.ty.key {
                Some(k) => crate::encoding::encode_terminated(&k(b)),
                None if self.ty.custom_key() => return Err(self.ty.unavailable_err()),
                None => crate::encoding::encode_terminated(b),
            },
            // A float, interval, decimal or jsonb class's value keys as the built-in value of its
            // class (builtin-registration.md §7 step 6c item 6d).
            r => {
                let c = r.carried().expect("a carried form");
                crate::executor::encode_key_value(layout.carrier(), &c, None)?
            }
        })
    }

    /// A custom-key value's key bytes (host-types.md §2.3), unframed; `None` for any other value.
    pub(crate) fn custom_key_bytes(&self) -> Option<Vec<u8>> {
        match (&self.repr, &self.ty.key) {
            (HostRepr::Body(b), Some(k)) => Some(k(b)),
            _ => None,
        }
    }

    /// Whether two values of one host type are equal (host-types.md §1, §2.3): by their bodies or
    /// integers, or a custom-key type's by its keys.
    pub(crate) fn same(&self, other: &HostValue) -> bool {
        match (&self.repr, &other.repr) {
            (HostRepr::Body(a), HostRepr::Body(b)) => match &self.ty.key {
                Some(k) => k(a) == k(b),
                None => a == b,
            },
            (a, b) => a == b,
        }
    }

    /// Hash the value consistently with [`HostValue::same`]: a custom-key value by its key.
    pub(crate) fn hash_into<H: std::hash::Hasher>(&self, state: &mut H) {
        use std::hash::Hash;
        match (&self.repr, &self.ty.key) {
            (HostRepr::Body(b), Some(k)) => k(b).hash(state),
            (repr, _) => repr.hash(state),
        }
    }

    /// The order of two values of one host type (host-types.md §1): an integer class numerically,
    /// `bool` false before true, a bytes class by its body's bytes, a custom-key type by its keys'
    /// bytes (§2.3).
    pub(crate) fn class_cmp(&self, other: &HostValue) -> std::cmp::Ordering {
        match (&self.repr, &other.repr) {
            (HostRepr::Int(a), HostRepr::Int(b)) => a.cmp(b),
            (HostRepr::Bool(a), HostRepr::Bool(b)) => a.cmp(b),
            (HostRepr::Body(a), HostRepr::Body(b)) => match &self.ty.key {
                Some(k) => k(a).cmp(&k(b)),
                None => a.cmp(b),
            },
            // A float, interval, decimal or jsonb class's values order as the built-in type of the
            // class does (builtin-registration.md §7 step 6c item 6d).
            (a, b) if a.form_rank() == b.form_rank() && a.form_rank() >= 3 => {
                match (a.carried(), b.carried()) {
                    (Some(x), Some(y)) => crate::executor::value_cmp(&x, &y),
                    _ => std::cmp::Ordering::Equal,
                }
            }
            // Values of one type share a form; a fixed order keeps the comparator total.
            (a, b) => a.form_rank().cmp(&b.form_rank()),
        }
    }

    /// The value rendered through its type's output (host-types.md §3).
    pub fn output(&self) -> String {
        match &self.repr {
            HostRepr::Int(n) => match &self.ty.int_output {
                Some(out) => out(*n),
                None => format!("{}:{n}", self.ty.name),
            },
            HostRepr::Bool(b) => match &self.ty.bool_output {
                Some(out) => out(*b),
                None => format!("{}:{b}", self.ty.name),
            },
            HostRepr::Body(body) => match &self.ty.output {
                Some(out) => out(body),
                // An unbound or unavailable value is never rendered by the engine (§9); a host
                // printing its own unbound value gets a neutral form.
                None => {
                    let mut s = format!("{}:\\x", self.ty.name);
                    for b in body {
                        s.push_str(&format!("{b:02x}"));
                    }
                    s
                }
            },
            r => {
                let c = r.carried().expect("a carried form");
                match &self.ty.class_output {
                    Some(out) => out(&c),
                    // An unchecked or unavailable value renders in its class's built-in form (§9).
                    None => format!("{}:{}", self.ty.name, c.render()),
                }
            }
        }
    }
}

impl std::fmt::Debug for HostValue {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match &self.repr {
            HostRepr::Body(b) => write!(f, "Host({}, {:?})", self.ty.name, b),
            HostRepr::Int(n) => write!(f, "Host({}, {n})", self.ty.name),
            HostRepr::Bool(b) => write!(f, "Host({}, {b})", self.ty.name),
            r => write!(f, "Host({}, {:?})", self.ty.name, r.carried()),
        }
    }
}

/// The shared entry of a host value built by name alone ([`Value::host`]), not yet bound.
pub(crate) fn name_only_entry(name: &str) -> HostEntry {
    static NAME_ONLY: Mutex<Vec<HostEntry>> = Mutex::new(Vec::new());
    let mut all = NAME_ONLY.lock().unwrap_or_else(|p| p.into_inner());
    if let Some(e) = all.iter().find(|e| e.name == name) {
        return e.clone();
    }
    let e = HostEntry(Arc::new(HostTypeEntry {
        name: name.to_string(),
        component_id: String::new(),
        component: 0,
        version: 0,
        layout: HostLayout::VARBYTES,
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
        decl_typmod: None,
        typmod_input: None,
        clock_literal: None,
        decimal_input: None,
        decimal_output: None,
        interval_input: None,
        interval_output: None,
        jsonb_input: None,
        jsonb_output: None,
        width_of_typmod: None,
        gist: None,
        named_gist: Vec::new(),
        gin: None,
        key: None,
        unavailable: Some("a value built by name".to_string()),
        scalar: None,
        is_preloaded: false,
        dir_flags: 0,
        packing: None,
        category: b'U',
        preferred: false,
        typmod: None,
        class_rule: None,
        host_typmod_read: None,
        host_session_read: None,
        zone_output: false,
        class_input: None,
        class_output: None,
        stored_range: None,
        spill_id: OnceLock::new(),
    }));
    all.push(e.clone());
    e
}

/// The process-local spill table: a spilled host value records its entry's id here.
static SPILL_TABLE: Mutex<Vec<HostEntry>> = Mutex::new(Vec::new());

/// The id a spilled value of entry `e` carries (assigned on first use).
pub(crate) fn spill_id(e: &HostEntry) -> u32 {
    *e.spill_id.get_or_init(|| {
        let mut t = SPILL_TABLE.lock().unwrap_or_else(|p| p.into_inner());
        t.push(e.clone());
        t.len() as u32 - 1
    })
}

/// The entry a spill id names.
pub(crate) fn spill_entry(id: u32) -> Option<HostEntry> {
    let t = SPILL_TABLE.lock().unwrap_or_else(|p| p.into_inner());
    t.get(id as usize).cloned()
}

/// A host value of a registered (or placeholder) type of a bytes class (`varbytes`, `bytes(n)`). A
/// string-valued built-in's body (`json`'s) is its value of its inline kind
/// (builtin-registration.md §3.6 item 5); a body read from storage goes through
/// [`stored_host_value`], which checks its UTF-8 (and decodes a `jsonb` body).
pub(crate) fn host_value_of(e: &HostEntry, body: Vec<u8>) -> Value {
    if let Some(k) = e.inline_scalarless()
        && k != InlineKind::Jsonb
    {
        return k.string_value(
            String::from_utf8(body)
                .unwrap_or_else(|b| String::from_utf8_lossy(b.as_bytes()).into_owned()),
        );
    }
    if e.is_bytea() {
        // The preloaded bytea's values are held inline (layout-classes.md §13.7).
        return Value::Bytea(body);
    }
    if e.is_uuid()
        && let Ok(u) = <[u8; 16]>::try_from(body.as_slice())
    {
        // The preloaded uuid's values are held inline (host-types.md §2.2).
        return Value::Uuid(u);
    }
    Value::Host(HostValue {
        ty: e.clone(),
        repr: HostRepr::Body(body),
    })
}

/// [`host_value_of`] over a body read from storage: a string-valued inline type's body (`json`'s)
/// must be UTF-8, as the scalar codec checked it (`XX001`, format.md *Value codec*).
pub(crate) fn stored_host_value(e: &HostEntry, body: Vec<u8>) -> Result<Value> {
    if let Some(k) = e.inline_scalarless() {
        if k == InlineKind::Jsonb {
            // The jsonb class's tagged-node tree (json.md §2), as its carrier reads it.
            return crate::format::jsonb_from_payload(&body);
        }
        let s = String::from_utf8(body).map_err(|_| {
            EngineError::new(
                SqlState::DataCorrupted,
                format!("non-UTF-8 {} value", e.name),
            )
        })?;
        if k == InlineKind::JsonPath {
            crate::jsonpath::JsonPath::validate_stored(&s)?;
        }
        return Ok(k.string_value(s));
    }
    Ok(host_value_of(e, body))
}

/// A host value of a registered (or placeholder) integer-class type: the integer held inline, as
/// an `i64`'s is (layout-classes.md §6: no allocation per value).
#[inline]
pub(crate) fn host_int_value_of(e: &HostEntry, n: i64) -> Value {
    match e.value_kind {
        // A built-in's inline value (date's, time's, timestamp's): its kind, the integer held as it
        // (builtin-registration.md §3.6 item 5). A date's integer is its i32 day count.
        Some(InlineKind::Time) => return Value::Time(n),
        Some(InlineKind::Date) => return Value::Date(n as i32),
        Some(InlineKind::Timestamp) => return Value::Timestamp(n),
        Some(InlineKind::Timestamptz) => return Value::Timestamptz(n),
        _ => {}
    }
    Value::Host(HostValue {
        ty: e.clone(),
        repr: HostRepr::Int(n),
    })
}

/// [`host_int_value_of`] over an integer read from storage: a built-in's stored body must hold its
/// codec's range (`time`'s, `XX001` — time.md §5).
#[inline]
pub(crate) fn stored_int_value_of(e: &HostEntry, n: i64) -> Result<Value> {
    if let Some((lo, hi)) = e.stored_valid
        && !(lo..=hi).contains(&n)
    {
        return Err(stored_out_of_range(e));
    }
    if let Some(valid) = &e.stored_range
        && !valid(n)
    {
        // A host's own stored range (A-3, builtin-registration.md §7 step 6c item 6d).
        return Err(stored_out_of_range(e));
    }
    Ok(host_int_value_of(e, n))
}

/// [`stored_int_value_of`]'s `XX001`, out of line: the decode it guards is asked per stored value.
#[cold]
#[inline(never)]
fn stored_out_of_range(e: &HostEntry) -> EngineError {
    EngineError::new(
        SqlState::DataCorrupted,
        format!("{} value out of range", e.name),
    )
}

/// A host value of a registered (or placeholder) bool-class type: the boolean held inline, as a
/// `boolean`'s is (layout-classes.md §6: no allocation per value).
pub(crate) fn host_bool_value_of(e: &HostEntry, b: bool) -> Value {
    Value::Host(HostValue {
        ty: e.clone(),
        repr: HostRepr::Bool(b),
    })
}

/// A host value of an inline class (an integer class or `bool`) of entry `e` from its lane integer
/// `n` (a boolean's 0 or 1): the form `e`'s class takes (host-types.md §8).
pub(crate) fn host_inline_value_of(e: &HostEntry, n: i64) -> Value {
    if e.is_bool() {
        host_bool_value_of(e, n != 0)
    } else {
        host_int_value_of(e, n)
    }
}

/// `h`, a value of a host type named as `e` is, carrying `e`: its form is kept and nothing is
/// checked.
pub(crate) fn retag_host(h: HostValue, e: &HostEntry) -> Value {
    Value::Host(HostValue {
        ty: e.clone(),
        repr: h.repr,
    })
}

/// Attach a host value to the expected type entry: a value built with [`Value::host`],
/// [`Value::host_int`], [`Value::host_bool`] or a [`HostTypeHandle`] carries only a type name. A
/// value of another type, or built in another form than its class's (bytes, an integer or a
/// boolean), is `22000`; a
/// value its class cannot hold is [`HostTypeEntry::check_int`]'s or
/// [`HostTypeEntry::check_bytes`]'s error (host-types.md §2.1).
pub(crate) fn bind_host(v: Value, e: &HostEntry) -> Result<Value> {
    match v {
        Value::Host(h) => {
            if Arc::ptr_eq(&h.ty.0, &e.0) {
                return Ok(Value::Host(h));
            }
            if h.ty.name != e.name {
                return Err(EngineError::new(
                    SqlState::DataException,
                    format!(
                        "a value of host type {} where {} was expected",
                        h.ty.name, e.name
                    ),
                ));
            }
            if e.is_uuid()
                && let HostRepr::Body(b) = &h.repr
                && let Ok(u) = <[u8; 16]>::try_from(b.as_slice())
            {
                // A uuid built by name is the preloaded type's inline value (host-types.md §2.2).
                return Ok(Value::Uuid(u));
            }
            if e.is_bytea()
                && let HostRepr::Body(b) = h.repr
            {
                // A bytea built by name is the preloaded type's inline value (layout-classes.md
                // §13.7).
                return Ok(Value::Bytea(b));
            }
            match &h.repr {
                HostRepr::Int(n) if e.is_int() => e.check_int(*n)?,
                // Every boolean is a value of the class.
                HostRepr::Bool(_) if e.is_bool() => {}
                HostRepr::Body(b)
                    if !e.is_int()
                        && !e.is_bool()
                        && !crate::host_class_lanes::carried_class(e.class()) =>
                {
                    e.check_bytes(b.len())?
                }
                // A float, decimal, interval or jsonb class's form: a float32 class rounds to
                // binary32, and a decimal is checked against its class's limits (§7 step 6c item
                // 6d).
                r if crate::host_class_lanes::repr_fits_class(r, e.class()) => {
                    return crate::host_class_lanes::bind_carried(h, e);
                }
                _ => {
                    return Err(EngineError::new(
                        SqlState::DataException,
                        format!(
                            "a value of host type {} must be built from {}",
                            e.name,
                            e.value_form()
                        ),
                    ));
                }
            }
            Ok(retag_host(h, e))
        }
        other => Ok(other),
    }
}

/// [`parse_host`] for a cast, a literal, a store or a bound parameter read in session input
/// context `iz` (`None`: none — the ASCII casing table, UTC): a type whose codec reads the session
/// (builtin-registration.md §3.6 item 5) reads the text under it — `jsonpath`'s compile under the
/// context's casing table, unmetered; `timestamptz`'s offset-less wall clock in the context's zone,
/// the consult recorded in it (timezones.md §9.3); any other type is [`parse_host`].
pub(crate) fn parse_host_in(
    e: &HostEntry,
    text: &str,
    iz: Option<&crate::timestamp::InputZone>,
) -> Result<Value> {
    parse_host_metered(e, text, iz, None)
}

/// [`parse_host_in`] charging `meter` (a per-row cast's) for what a host type's session-reading
/// input charges (host-types.md §5.1); with none, a charge is recorded on `iz` for the store that
/// drains it.
pub(crate) fn parse_host_metered(
    e: &HostEntry,
    text: &str,
    iz: Option<&crate::timestamp::InputZone>,
    meter: Option<&mut crate::cost::Meter>,
) -> Result<Value> {
    if let Some(read) = &e.host_session_read {
        return read_session_input(e, read, text, iz, meter);
    }
    if let (Some(input), Some(iz)) = (e.zone_input, iz) {
        let (n, consulted) = input(text, iz.zone())?;
        if consulted {
            iz.note_consult();
        }
        return Ok(host_int_value_of(e, n));
    }
    match (e.session_input, e.value_kind) {
        (Some(input), Some(k)) => {
            Ok(k.string_value(input(text, iz.and_then(|z| z.casing()), None)?))
        }
        _ => parse_host(e, text),
    }
}

/// Read `text` as a value of type `e` under declared typmod `tm`: its codec's typmod input where it
/// has one (an interval under its qualifier, interval.md §6.1), else [`parse_host_in`] in session
/// input context `iz` with the typmod then applied (`timestamp(p)` and `time(p)` round,
/// timestamp.md §8).
pub(crate) fn read_under_typmod(
    e: &HostEntry,
    text: &str,
    tm: &crate::executor::Typmod,
    iz: Option<&crate::timestamp::InputZone>,
) -> Result<Value> {
    if let (Some(htm), Some(_)) = (tm.host, &e.host_typmod_read) {
        // A host type's typmod input (host-types.md §2.5): in place of the input and typmod_apply.
        return read_typmod_input(e, text, htm, iz, None);
    }
    match e.typmod_input {
        Some(input) if *tm != crate::executor::Typmod::NONE => input(text, tm),
        _ => e.apply_inline_typmod(parse_host_in(e, text, iz)?, tm),
    }
}

/// Record a session-reading input call's session reads in its text-input context `iz`: the literal
/// it read then consulted the session (not folded into a cached plan, not admitted where an
/// immutable expression is required — [`crate::executor::ParamTypes::note_input_zone`]).
fn note_input_read(ctx: &crate::HostContext<'_>, iz: Option<&crate::timestamp::InputZone>) {
    if let (true, Some(iz)) = (ctx.input_read(), iz) {
        iz.note_consult();
    }
}

/// Run host type `e`'s session-reading input `read` over `text` in text-input context `iz`
/// (`None`: no session — UTC, the `C` collation, no transaction clock), charging `meter` when
/// given (host-types.md §5.1, C2). Its error is raised as is, a context failure it dropped is
/// raised, and the result is checked against the class.
pub(crate) fn read_session_input(
    e: &HostEntry,
    read: &HostSessionRead,
    text: &str,
    iz: Option<&crate::timestamp::InputZone>,
    meter: Option<&mut crate::cost::Meter>,
) -> Result<Value> {
    if e.unavailable.is_some() {
        return Err(e.unavailable_err());
    }
    let mut ctx = crate::HostContext::for_input(&e.name, iz, meter);
    match read {
        HostSessionRead::Int(input) => {
            let r = input(&mut ctx, text);
            note_input_read(&ctx, iz);
            let n = r?;
            if let Some(err) = ctx.unreported() {
                return Err(err);
            }
            e.check_int(n)?;
            Ok(host_int_value_of(e, n))
        }
        HostSessionRead::Bytes(input) => {
            let r = input(&mut ctx, text);
            note_input_read(&ctx, iz);
            let body = r?;
            if let Some(err) = ctx.unreported() {
                return Err(err);
            }
            e.check_bytes(body.len())?;
            Ok(host_value_of(e, body))
        }
    }
}

/// Run host type `e`'s typmod input over `text` under typmod `tm` in text-input context `iz`
/// (`None`: none), charging `meter` when given, in place of the input followed by `typmod_apply`
/// (host-types.md §2.5, A-2): its errors are the input's, and its result is checked as
/// `typmod_apply`'s is, against the class the use declared with `tm` stores in (layout-classes.md
/// §13.7 7i item 5).
pub(crate) fn read_typmod_input(
    e: &HostEntry,
    text: &str,
    tm: i32,
    iz: Option<&crate::timestamp::InputZone>,
    meter: Option<&mut crate::cost::Meter>,
) -> Result<Value> {
    if e.unavailable.is_some() {
        return Err(e.unavailable_err());
    }
    let Some(read) = &e.host_typmod_read else {
        unreachable!("a typmod input read of a type that has none")
    };
    let v = match read {
        HostTypmodRead::Int(input) => {
            let n = input(text, tm)?;
            e.check_int(n)?;
            host_int_value_of(e, n)
        }
        HostTypmodRead::Bytes(input) => {
            let body = input(text, tm)?;
            e.check_bytes(body.len())?;
            host_value_of(e, body)
        }
        HostTypmodRead::SessionInt(input) => {
            let mut ctx = crate::HostContext::for_input(&e.name, iz, meter);
            let r = input(&mut ctx, text, tm);
            note_input_read(&ctx, iz);
            let n = r?;
            if let Some(err) = ctx.unreported() {
                return Err(err);
            }
            e.check_int(n)?;
            host_int_value_of(e, n)
        }
        // A carried class's codec typmod input (interval_io's, §7 step 6c item 6d).
        HostTypmodRead::Class(input) => {
            crate::host_class_lanes::host_class_value_of(e, input(text, tm)?)
        }
        HostTypmodRead::SessionBytes(input) => {
            let mut ctx = crate::HostContext::for_input(&e.name, iz, meter);
            let r = input(&mut ctx, text, tm);
            note_input_read(&ctx, iz);
            let body = r?;
            if let Some(err) = ctx.unreported() {
                return Err(err);
            }
            e.check_bytes(body.len())?;
            host_value_of(e, body)
        }
    };
    if e.class_rule.is_some()
        && let Some(layout) = e.use_layout(Some(tm))
    {
        HostUse {
            entry: e.clone(),
            layout,
            slot: None,
        }
        .check(&v)?;
    }
    Ok(v)
}

/// Run a host type's input over text (the I/O cast, a literal, a text parameter). The result is
/// checked against the class (host-types.md §2.1).
pub(crate) fn parse_host(e: &HostEntry, text: &str) -> Result<Value> {
    if let Some(read) = &e.host_session_read {
        // A session-reading input read where no session is in scope (an aggregate's INITCOND).
        return read_session_input(e, read, text, None, None);
    }
    if e.is_uuid() {
        // The preloaded uuid: uuid_in straight to the inline value (host-types.md §2.2).
        return Ok(Value::Uuid(uuid_in(text)?));
    }
    if e.is_bytea() {
        // The preloaded bytea: byteain straight to the inline value (layout-classes.md §13.7).
        return Ok(Value::Bytea(byteain(text)?));
    }
    if e.scalar == Some(ScalarType::Bool) {
        // The preloaded boolean: boolin straight to the inline value, never a host value
        // (layout-classes.md §13.7 7d).
        return Ok(Value::Bool(crate::executor::parse_bool_literal(text)?));
    }
    if let Some(input) = &e.float_input {
        // A preloaded float: float4in/float8in straight to its own scalar's inline value, never a
        // host value (layout-classes.md §13.7 7f); no host type claims a float class.
        let f = input(text)?;
        return Ok(if e.scalar == Some(ScalarType::Float32) {
            Value::Float32(f as f32)
        } else {
            Value::Float64(f)
        });
    }
    if let Some(input) = &e.string_input {
        // A preloaded string-valued type: textin/bpcharin/json_in/jsonpath_in straight to its own
        // scalar's inline value, never a body (layout-classes.md §13.7 7g, 7j): bytea shares the
        // class, text, bpchar, json and jsonpath do not share its form. An unbounded bpchar keeps
        // the text as written (padding is the typmod's).
        let s = input(text)?;
        return Ok(e.value_kind.unwrap_or(InlineKind::Text).string_value(s));
    }
    if let Some(input) = &e.jsonb_input {
        // The preloaded jsonb: jsonb_in straight to the inline value, never a host value
        // (layout-classes.md §13.7 7j); no host type claims the class.
        return Ok(Value::Jsonb(input(text)?));
    }
    if let Some(input) = &e.decimal_input {
        // The preloaded decimal: numeric_in straight to the inline value, never a host value
        // (layout-classes.md §13.7 7h); no host type claims the class. A typmod is not the
        // type-level input's.
        return Ok(Value::Decimal(input(text)?));
    }
    if let Some(input) = &e.interval_input {
        // Likewise the preloaded interval's (7h).
        return Ok(Value::Interval(input(text)?));
    }
    if e.inline_scalar().is_some() {
        // An inline preloaded integer: its input straight to its own scalar's inline value, never a
        // host value (layout-classes.md §13.7 7b).
        let input = e
            .int_input
            .as_ref()
            .expect("an inline preloaded type has an input");
        return Ok(Value::Int(input(text)?));
    }
    if e.unavailable.is_some() {
        return Err(e.unavailable_err());
    }
    if let Some(input) = &e.class_input {
        // A host type of a float, decimal, interval or jsonb class (§7 step 6c item 6d): its
        // input's value in its class's built-in form, carried with the type (a decimal checked
        // against its class's limits, 22003).
        let c = match input(text)? {
            Value::Decimal(d) => Value::Decimal(d.check_cap()?),
            c => c,
        };
        return Ok(crate::host_class_lanes::host_class_value_of(e, c));
    }
    if e.is_bool() {
        let input = e
            .bool_input
            .as_ref()
            .expect("a registered bool host type has an input");
        return Ok(host_bool_value_of(e, input(text)?));
    }
    if e.is_int() {
        let input = e
            .int_input
            .as_ref()
            .expect("a registered integer host type has an input");
        let n = input(text)?;
        e.check_int(n)?;
        return Ok(host_int_value_of(e, n));
    }
    let input = e
        .input
        .as_ref()
        .expect("a registered host type has an input");
    let body = input(text)?;
    e.check_bytes(body.len())?;
    Ok(host_value_of(e, body))
}

// ---- registration helpers ----------------------------------------------------------------------

/// Whether `name` is a valid host type name: a lowercase identifier of at most 63 bytes.
pub(crate) fn is_host_type_name(name: &str) -> bool {
    if name.is_empty() || name.len() > 63 {
        return false;
    }
    name.bytes()
        .enumerate()
        .all(|(i, c)| c.is_ascii_lowercase() || c == b'_' || (c.is_ascii_digit() && i > 0))
}

/// Whether `name` is a built-in type name or alias.
pub(crate) fn builtin_type_name(name: &str) -> bool {
    if SigType::builtin_named(name).is_some() {
        return true;
    }
    matches!(
        name,
        "record"
            | "char"
            | "character"
            | "bpchar"
            | "time"
            | "varchar"
            | "int4range"
            | "int8range"
            | "numrange"
            | "tsrange"
            | "tstzrange"
            | "daterange"
            | "i32range"
            | "i64range"
    )
}

/// A registered cast (host-types.md §5.2), or a database's catalog cast (D12b).
#[derive(Clone)]
pub(crate) struct HostCastEntry {
    pub(crate) source: SigType,
    pub(crate) target: SigType,
    /// The host function id.
    pub(crate) func: usize,
    pub(crate) context: CastContext,
    /// An implicit cast's coercion cost ([`HostCast::cost`], builtin-registration.md D9).
    pub(crate) cost: u32,
    /// A catalog cast's source and target ([`HostTypeRegistry::catalog_casts`]), whose signature
    /// types are the placeholder; `None` for a registered cast.
    pub(crate) src_rt: Option<crate::executor::ResolvedType>,
    pub(crate) dst_rt: Option<crate::executor::ResolvedType>,
}

impl std::fmt::Debug for HostCastEntry {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostCastEntry")
            .field("source", &self.source)
            .field("target", &self.target)
            .field("func", &self.func)
            .field("context", &self.context)
            .finish_non_exhaustive()
    }
}

impl HostCastEntry {
    /// The type the cast converts to (its signature target as `registry` resolves it).
    pub(crate) fn target_type(
        &self,
        registry: &crate::extension::ExtensionRegistry,
    ) -> crate::executor::ResolvedType {
        match &self.dst_rt {
            Some(t) => t.clone(),
            None => crate::executor::sig_resolved(registry, &self.target),
        }
    }
}

/// A registered host operator (extensibility.md §4.2.2) with its declared planner facts
/// (builtin-registration.md §3.3 items 5, 6): the symbols of its commutator (an operator registered
/// for (right, left)) and its negator (one registered for (left, right)), `None` when it has none,
/// and its estimator selectivity class.
#[derive(Clone, Debug)]
pub(crate) struct HostOperatorEntry {
    pub(crate) symbol: String,
    pub(crate) left: GenSlot,
    pub(crate) right: GenSlot,
    pub(crate) func: usize,
    pub(crate) commutator: Option<String>,
    pub(crate) negator: Option<String>,
    pub(crate) selectivity: Selectivity,
    /// A prefix operator (no left operand, `left` the placeholder).
    pub(crate) prefix: bool,
    /// The database's operator definition this entry binds (executor/opdef.rs), `None` for a
    /// preloaded one.
    pub(crate) def: Option<Arc<crate::executor::OperDef>>,
    /// The tier of the extension-level component that registered the operator (not its
    /// function's; builtin-registration.md D1); 0 for a database's operator, which is of the file
    /// tier.
    pub(crate) component: usize,
    /// One of jed's own operators (the reserved tier's, registered while it seeds,
    /// builtin-registration.md §7 step 6c item 3): `func` is then an id of the reserved tier's
    /// operator functions, not of the registry's — the first level of an operator's two-level
    /// function id.
    pub(crate) reserved: bool,
    /// A reserved comparison or pattern operator closed to SQL definitions (D8).
    /// A host predicate with its own operand type is a separate registration.
    pub(crate) closed: bool,
}

impl HostOperatorEntry {
    /// The operator's tier (builtin-registration.md D1): the reserved tier for one of jed's own,
    /// the place of the component that registered the operator, not its function's, plus one
    /// (after the reserved tier), or [`FILE_TIER`](crate::extension::FILE_TIER) for a database's
    /// operator definition.
    pub(crate) fn tier(&self) -> usize {
        if self.reserved {
            return crate::extension::RESERVED_TIER;
        }
        if self.def.is_some() {
            return crate::extension::FILE_TIER;
        }
        self.component + 1
    }

    /// Whether the operator's operands are concrete types (not a polymorphic operator's
    /// pseudo-types).
    pub(crate) fn concrete(&self) -> bool {
        !self.left.polymorphic() && !self.right.polymorphic()
    }

    /// The pseudo-types a reserved operator's polymorphic binding expects.
    pub(crate) fn polymorphic_slots(&self) -> [&'static str; 2] {
        [self.left.kind, self.right.kind].map(crate::executor::polymorphic_slot_name)
    }
}

/// An operator's estimator selectivity class (spec/design/estimator.md §4): the fraction of a
/// relation's rows the planner assumes a predicate `a OP b` keeps when it has no statistics for it.
/// A built-in operator's comes from the function catalog; a host operator's is declared with
/// [`HostOperator::selectivity`] and trusted as declared.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Selectivity {
    /// jed's fallback for a predicate it knows nothing about, 1/3 (the default).
    #[default]
    Opaque,
    /// PostgreSQL's `DEFAULT_MATCH_SEL`, 1/200: the class of LIKE and the regular-expression
    /// operators.
    Match,
    /// PostgreSQL's `DEFAULT_MATCHING_SEL`, 1/100: another matching operator (containment or
    /// overlap, for example).
    Matching,
}

impl Selectivity {
    /// The selectivity's estimator.toml class id.
    pub(crate) fn class(self) -> &'static str {
        match self {
            Selectivity::Opaque => "opaque",
            Selectivity::Match => "match",
            Selectivity::Matching => "matching",
        }
    }
}

/// A binary operator a host binds to one of its functions (spec/design/extensibility.md §4.2.2),
/// with the planner facts PostgreSQL's CREATE OPERATOR declares. Create one with
/// [`HostOperator::new`], declare its facts with the builder setters, and register it with
/// [`EnvironmentBuilder::register_operator`](crate::EnvironmentBuilder::register_operator).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct HostOperator {
    pub(crate) symbol: String,
    pub(crate) function: String,
    pub(crate) left: String,
    pub(crate) right: String,
    pub(crate) commutator: Option<String>,
    pub(crate) negator: Option<String>,
    pub(crate) selectivity: Selectivity,
    /// A prefix operator ([`prefix`](Self::prefix)): `left` is unset.
    pub(crate) prefix: bool,
}

impl HostOperator {
    /// The prefix operator `symbol` over an operand of type `operand` (PostgreSQL's CREATE
    /// OPERATOR without LEFTARG), computed by the registered host function `function` taking
    /// exactly `(operand)`: `~ x`, `- x`. The symbol is unary minus or any symbol the grammar parses
    /// as a prefix operator (grammar.md §4) — not one it parses only as infix (`+`, `*`, `/`, `%`,
    /// `^`, a comparison). It starts with no negator and the [`Selectivity::Opaque`] class; a
    /// prefix operator has no commutator.
    pub fn prefix(
        symbol: impl Into<String>,
        function: impl Into<String>,
        operand: impl Into<String>,
    ) -> Self {
        HostOperator {
            symbol: symbol.into(),
            function: function.into(),
            left: String::new(),
            right: operand.into(),
            commutator: None,
            negator: None,
            selectivity: Selectivity::Opaque,
            prefix: true,
        }
    }

    /// The binary operator `symbol` over operands of types `left` and `right`, computed by the
    /// registered host function `function` taking exactly `(left, right)`. It starts with no
    /// commutator, no negator and the [`Selectivity::Opaque`] class.
    pub fn new(
        symbol: impl Into<String>,
        function: impl Into<String>,
        left: impl Into<String>,
        right: impl Into<String>,
    ) -> Self {
        HostOperator {
            symbol: symbol.into(),
            function: function.into(),
            left: left.into(),
            right: right.into(),
            commutator: None,
            negator: None,
            selectivity: Selectivity::Opaque,
            prefix: false,
        }
    }

    /// Declare the operator's commutator (PostgreSQL's COMMUTATOR): the operator `symbol` over
    /// `(right, left)` for which `a OP b` equals `b symbol a` for every `a` and `b`. The planner reads
    /// it to serve `constant OP column` as `column symbol constant` — a GiST operator class listing
    /// the commutator then bounds the scan. The commutator must already be registered when this
    /// operator is, unless it is this operator itself (the same symbol, with `left` equal to
    /// `right`); registering this operator then records it as the commutator's commutator too, so
    /// only the later of a pair declares it. jed trusts the declaration: a false one can make an
    /// index scan miss rows.
    pub fn commutator(mut self, symbol: impl Into<String>) -> Self {
        self.commutator = Some(symbol.into());
        self
    }

    /// Declare the operator's negator (PostgreSQL's NEGATOR): the operator `symbol` over
    /// `(left, right)` for which `NOT (a OP b)` equals `a symbol b` whenever both operands are
    /// non-NULL. Both operators must return boolean, and an operator cannot be its own negator. The
    /// negator must already be registered when this operator is; registering this operator records
    /// it as the negator's negator too. jed trusts the declaration.
    pub fn negator(mut self, symbol: impl Into<String>) -> Self {
        self.negator = Some(symbol.into());
        self
    }

    /// Declare the operator's selectivity class (default [`Selectivity::Opaque`]): what fraction
    /// of rows the estimator assumes a predicate `a OP b` keeps. Only an operator that returns
    /// boolean may declare one other than `Opaque`. The estimate picks plans; it never changes
    /// results.
    pub fn selectivity(mut self, s: Selectivity) -> Self {
        self.selectivity = s;
        self
    }
}

/// An implicit cast's coercion cost when its registration declares none ([`HostCast::cost`],
/// builtin-registration.md D9).
pub const DEFAULT_COERCION_COST: i64 = 10;

/// A cast a host registers (spec/design/host-types.md §5.2): from a source to a target type, in a
/// context, computed by a registered host function ([`HostCast::new`]) or directly by a named engine
/// kernel ([`HostCast::engine_kernel`]). Declare an implicit cast's coercion cost with
/// [`HostCast::cost`], and register it with
/// [`EnvironmentBuilder::register_cast`](crate::EnvironmentBuilder::register_cast).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct HostCast {
    pub(crate) source: String,
    pub(crate) target: String,
    /// The backing host function's name, empty for a kernel cast.
    pub(crate) function: String,
    /// The engine kernel computing the cast, empty for a function cast.
    pub(crate) kernel: String,
    pub(crate) context: CastContext,
    pub(crate) cost: i64,
    pub(crate) cost_set: bool,
}

impl HostCast {
    /// The cast from `source` to `target` computed by the registered host function `function`
    /// (taking exactly `source` and returning `target`), applying in `context`. An implicit cast's
    /// coercion cost starts at [`DEFAULT_COERCION_COST`].
    pub fn new(
        source: impl Into<String>,
        target: impl Into<String>,
        function: impl Into<String>,
        context: CastContext,
    ) -> Self {
        HostCast {
            source: source.into(),
            target: target.into(),
            function: function.into(),
            kernel: String::new(),
            context,
            cost: DEFAULT_COERCION_COST,
            cost_set: false,
        }
    }

    /// The cast from `source` to `target` computed directly by the engine kernel `kernel`
    /// (spec/functions/kernels.toml, builtin-registration.md §3.5 item 3), applying in `context`: no
    /// SQL-callable function backs it. The kernel's contract must admit `source` as its one argument
    /// and `target` as its result, as for a function naming it
    /// ([`HostFunction::engine_kernel`](crate::HostFunction::engine_kernel)).
    pub fn engine_kernel(
        source: impl Into<String>,
        target: impl Into<String>,
        kernel: impl Into<String>,
        context: CastContext,
    ) -> Self {
        HostCast {
            source: source.into(),
            target: target.into(),
            function: String::new(),
            kernel: kernel.into(),
            context,
            cost: DEFAULT_COERCION_COST,
            cost_set: false,
        }
    }

    /// Declare an implicit cast's coercion cost (builtin-registration.md D9): what an argument
    /// converted through it adds to a candidate's cost when function and operator overloads are
    /// graded (arg-coercion.md §3). A positive number, [`DEFAULT_COERCION_COST`] when undeclared.
    /// jed's own implicit casts cost 1 or 2 inside a family and 3 leaving one, so a host's widening
    /// chain declares rising costs (1 for one step, 2 for two) to grade as jed's integers do. Only an
    /// implicit cast declares one.
    pub fn cost(mut self, cost: i64) -> Self {
        self.cost = cost;
        self.cost_set = true;
        self
    }
}

/// The comparison and pattern symbols SQL definitions may not bind (builtin-registration.md D8): their
/// meaning comes from a type's equality and order, or is the regex / LIKE match. `~~` and its
/// relatives are PostgreSQL's spellings of LIKE, which jed lexes as generic operators.
pub(crate) const CLOSED_OPERATORS: &[&str] = &[
    "=", "<>", "!=", "<", ">", "<=", ">=", "~", "~*", "!~", "!~*", "~~", "~~*", "!~~", "!~~*",
];

/// Whether `symbol` lexes as exactly one operator token (grammar.md §4).
pub(crate) fn lexed_binary_symbol(symbol: &str) -> bool {
    crate::lexer::is_operator_symbol(symbol)
}

/// Whether SQL may bind `symbol` (extensibility.md §4.2.2): a generic operator (a symbol the
/// grammar does not rank), or a ranked symbol whose built-in meaning an overload extends
/// (catalog.toml `overloadable_operators`) — never a closed comparison or pattern symbol.
pub(crate) fn overloadable_symbol(symbol: &str) -> bool {
    if CLOSED_OPERATORS.contains(&symbol) {
        return false;
    }
    crate::operators::OVERLOADABLE_OPERATORS.contains(&symbol)
        || matches!(
            crate::lexer::operator_token(symbol),
            crate::token::Token::Op(_)
        )
}

/// Whether `symbol` has a prefix form a host or a database may bind (builtin-registration.md §3.4
/// item 2): unary minus, or a symbol the grammar parses as a prefix operator (grammar.md §4) — a
/// generic operator, or a symbol jed ranks at the "any other operator" or pattern rung. The closed
/// comparison and pattern operators (D8) are infix forms: a prefix `~` is not the regular-expression
/// match.
pub(crate) fn prefix_symbol(symbol: &str) -> bool {
    symbol == "-"
        || crate::parser::prefix_operator_symbol(&crate::lexer::operator_token(symbol)).is_some()
}

/// Whether a built-in prefix operator accepts an operand of type `t`: unary minus over the numeric
/// families and interval, and `~` over the integers.
pub(crate) fn builtin_prefix_accepts(symbol: &str, t: &crate::executor::ResolvedType) -> bool {
    !matches!(t, crate::executor::ResolvedType::Host(_))
        && crate::executor::prefix_accepts(symbol, t)
}

/// The registry-side state of the host types, casts and operators (the functions live beside them
/// in [`ExtensionRegistry`](crate::extension::ExtensionRegistry)).
#[derive(Clone, Default)]
pub(crate) struct HostTypeRegistry {
    /// Every registered host type (host-types.md §2), searched by name.
    pub(crate) types: Vec<HostEntry>,
    /// jed's own types, which `register_builtins` registers first (builtin-registration.md §3.6), in
    /// registration order: process-wide entries, shared by every environment and never copied (a
    /// registry's clone shares the list). SQL still names them through the built-in names
    /// (`ScalarType::from_name`, [`preloaded_named`]), so they are kept apart from the host types the
    /// name lookups search.
    pub(crate) builtins: Arc<Vec<HostEntry>>,
    /// Set while `register_builtins` registers jed's own types, the only registrations the reserved
    /// empty component admits (builtin-registration.md §3.6 item 3).
    seeding: bool,
    /// The extension-level component the builder's registrations belong to (builtin-registration.md
    /// D1, [`EnvironmentBuilder::component`](crate::EnvironmentBuilder::component)): the innermost
    /// scope's name, or the host's default component (`""`) outside every one.
    pub(crate) scope: String,
    /// The host components in the order of their first registrations: a registration's tier is its
    /// component's index here (D1's ranking; jed's reserved component precedes every one, a
    /// database's definitions follow every one,
    /// [`FILE_TIER`](crate::extension::FILE_TIER)).
    pub(crate) component_order: Vec<String>,
    /// Every registered cast, in registration order; added only by [`add_cast`](Self::add_cast).
    pub(crate) casts: Vec<HostCastEntry>,
    /// The registered entries of the cast registry (layout-classes.md §13.9): each registered cast's
    /// position in `casts`, by its pair. The preloaded entries are casts.toml's, shared by every
    /// registry (crate::cast_registry).
    cast_index: std::collections::HashMap<(SigType, SigType), usize>,
    pub(crate) operators: Vec<HostOperatorEntry>,
    /// The operators by symbol (registry_index.rs), kept current with `operators`.
    operator_names: crate::registry_index::NameIndex,
    /// A database's casts whose source or target is no signature type (an enum, composite or table
    /// row type, an array or a range: CREATE CAST, builtin-registration.md D12b), matched by
    /// resolved type ([`catalog_cast`](Self::catalog_cast)). Only a database's registry view has
    /// them.
    pub(crate) catalog_casts: Vec<HostCastEntry>,
}

impl HostTypeRegistry {
    /// Append operator `o`, recording its symbol.
    pub(crate) fn push_operator(&mut self, o: HostOperatorEntry) {
        self.operator_names.add(&o.symbol, self.operators.len());
        self.operators.push(o);
    }

    /// Replace the operators with `ops` (a database's view, executor/opdef.rs), reindexing them.
    pub(crate) fn set_operators(&mut self, ops: Vec<HostOperatorEntry>) {
        self.operator_names =
            crate::registry_index::NameIndex::of(ops.iter().map(|o| o.symbol.as_str()));
        self.operators = ops;
    }

    /// The indexes into `operators` of the operators of `symbol` (prefix and infix), in
    /// registration order.
    #[inline]
    pub(crate) fn operators_spelled(&self, symbol: &str) -> &[usize] {
        self.operator_names.get(symbol)
    }

    /// The registered host type named `name`, if any.
    pub(crate) fn host_type(&self, name: &str) -> Option<&HostEntry> {
        self.types.iter().find(|e| e.name == name)
    }

    /// The entry a host signature type's identity `h` names: a scalarless built-in's preloaded
    /// entry (builtin-registration.md §3.6 item 5), else the registered host type of its name.
    pub(crate) fn sig_host(&self, h: &HostIdent) -> Option<&HostEntry> {
        if h.preloaded {
            return scalarless_builtin_named(&h.name);
        }
        self.host_type(&h.name)
    }

    /// The type entry SQL finds by name on the host-type path: a preloaded type, else a registered
    /// host type (host-types.md §2.2).
    pub(crate) fn named(&self, name: &str) -> Option<&HostEntry> {
        match preloaded_named(name) {
            Some(e) => Some(e),
            None => self.host_type(name),
        }
    }

    /// Whether a registered assignment or implicit cast stores a non-host value into host type `e`
    /// (host-types.md §5.2).
    pub(crate) fn stores_non_host_into(&self, e: &HostTypeEntry) -> bool {
        self.casts.iter().any(|c| {
            c.context != CastContext::Explicit
                && !c.source.is_host()
                && c.target.host_name() == Some(e.name.as_str())
        })
    }

    /// Register jed's own scalar types through [`register_type`](Self::register_type)'s path, as a
    /// host registers its own (builtin-registration.md §2, §3.6, D6): the role types first, then
    /// every other built-in type, each group in scalars.toml order, under the reserved empty
    /// component, which only this routine may register under (§3.6 item 3). A builder calls it
    /// before the host's first call, so a host type reusing a built-in's name is `42710` like any
    /// duplicate (D6).
    pub(crate) fn register_builtins(&mut self) {
        self.seeding = true;
        for role in [true, false] {
            for t in builtin_types() {
                if t.builtin.is_some_and(|r| r.role == role)
                    && let Err(e) = self.register(t)
                {
                    panic!("BUG: registering the built-in type {}: {e}", t.name);
                }
            }
        }
        self.seeding = false;
    }

    /// Place the current component at its first registration and return its tier (its index in
    /// `component_order`). jed's own registrations (while seeding) are not placed: the reserved
    /// component precedes every other.
    pub(crate) fn note_component(&mut self) -> usize {
        if self.seeding {
            return 0;
        }
        if let Some(i) = self.component_order.iter().position(|c| *c == self.scope) {
            return i;
        }
        self.component_order.push(self.scope.clone());
        self.component_order.len() - 1
    }

    /// Whether host type `e` was registered by the current component (builtin-registration.md D1
    /// item 5): the types a cast or GiST opclass registered in it may be over.
    pub(crate) fn owns_type(&self, e: &HostTypeEntry) -> bool {
        !e.preloaded()
            && self
                .host_type(&e.name)
                .is_some_and(|r| std::ptr::eq(&**r, e))
            && self.component_order.get(e.component) == Some(&self.scope)
    }

    /// Register a host type (the checks of `register_type`).
    pub(crate) fn register_type(&mut self, t: HostType) -> Result<()> {
        self.register(&t)
    }

    /// The one registration path of a type, a host's or (while seeding) one of jed's own: the
    /// checks of `register_type`, then the entry. A built-in registers its one process-wide entry
    /// (§3.6 item 2), built by the same conversion ([`HostType::new_entry`]).
    fn register(&mut self, t: &HostType) -> Result<()> {
        let reserved = t.builtin.is_some() && self.seeding;
        if !is_host_type_name(&t.name) {
            return Err(EngineError::new(
                SqlState::InvalidName,
                format!("invalid host type name \"{}\"", t.name),
            ));
        }
        // A polymorphic pseudo-type name is a host signature's slot (extensibility.md §4.2.6).
        if (!reserved && builtin_type_name(&t.name))
            || crate::executor::is_polymorphic_type_name(&t.name)
            || self.host_type(&t.name).is_some()
            || (reserved && self.builtins.iter().any(|e| e.name == t.name))
        {
            return Err(EngineError::new(
                SqlState::DuplicateObject,
                format!("type \"{}\" already exists", t.name),
            ));
        }
        if t.component_id.is_empty() && !reserved {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!("host type {}: component identity must not be empty", t.name),
            ));
        }
        if let Some(codec) = &t.codec
            && !reserved
        {
            crate::engine_codec::host_codec_error(&t.name, codec)?;
            // The codec supplies the input and output, and its typmod rules and session input
            // (builtin-registration.md §7 step 6c item 6c).
            if t.session_read.is_some() || t.typmod_read.is_some() {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!(
                        "host type {}: a type naming a codec takes its input from the codec",
                        t.name
                    ),
                ));
            }
            if crate::engine_codec::engine_codec_named(codec)
                .is_some_and(|c| c.row.typmod != "none")
                && t.typmod.is_some()
            {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!(
                        "host type {}: type codec {codec} brings its own type modifier",
                        t.name
                    ),
                ));
            }
            if crate::engine_codec::engine_codec_named(codec)
                .is_some_and(|c| c.stored_valid.is_some())
                && t.stored_range.is_some()
            {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!(
                        "host type {}: type codec {codec} brings its own stored range",
                        t.name
                    ),
                ));
            }
        }
        if !reserved && crate::host_class_lanes::carried_class(t.class) {
            // A float, decimal, interval or jsonb class (builtin-registration.md §7 step 6c item
            // 6d).
            t.check_class_lanes()?;
        }
        t.check_input_forms()?;
        let mut width = 0u8;
        if t.class == LayoutClass::Bytes {
            if !(1..=255).contains(&t.width) {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!(
                        "host type {}: a bytes width must be 1 to 255, not {}",
                        t.name, t.width
                    ),
                ));
            }
            width = t.width as u8;
        }
        if !(' '..='~').contains(&t.category) {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!(
                    "host type {}: a category must be one printable ASCII character, not {}",
                    t.name, t.category as u32
                ),
            ));
        }
        if let Some(tm) = &t.typmod {
            if t.class == LayoutClass::Bool {
                // A bool type takes no typmod (layout-classes.md §13.7 7d item 2).
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!("host type {}: a bool class takes no type modifier", t.name),
                ));
            }
            let lane = crate::host_class_lanes::lane_of_class(t.class);
            if crate::host_class_lanes::lane_of_apply(&tm.apply) != lane {
                return Err(crate::host_class_lanes::wrong_lane_typmod(&t.name, lane));
            }
        }
        if t.stored_range.is_some() && !crate::layout::class_info(t.class).integer {
            // A stored range is an integer class's (A-3, builtin-registration.md §7 step 6c item
            // 6d).
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!(
                    "host type {}: a stored range needs an integer class",
                    t.name
                ),
            ));
        }
        if t.class_rule.is_some() {
            // A class rule maps a typmod to a class, over the class's own equality, order and key
            // (layout-classes.md §13.7 7i item 1).
            if t.typmod.is_none() {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!("host type {}: a class rule needs a type modifier", t.name),
                ));
            }
            if t.key.is_some() || t.not_comparable {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!(
                        "host type {}: a class rule needs the class's own equality, order and key",
                        t.name
                    ),
                ));
            }
        }
        let kind = match (t.key.is_some(), t.not_comparable) {
            (true, true) => {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!(
                        "host type {}: a custom key and not comparable cannot be combined",
                        t.name
                    ),
                ));
            }
            (false, false) => HOST_KIND_CLASS,
            _ if t.class != LayoutClass::Varbytes => {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    format!(
                        "host type {}: a custom key or not comparable needs layout class varbytes",
                        t.name
                    ),
                ));
            }
            (true, false) => HOST_KIND_CUSTOM_KEY,
            (false, true) => HOST_KIND_NOT_COMPARABLE,
        };
        if reserved {
            let Some(e) = &t.interned else {
                panic!("BUG: built-in type {} has no process-wide entry", t.name);
            };
            Arc::make_mut(&mut self.builtins).push(e.clone());
            return Ok(());
        }
        let mut e = t.new_entry(kind, width);
        e.component = self.note_component();
        self.types.push(HostEntry(Arc::new(e)));
        Ok(())
    }

    /// Resolve a declared type name of a host function, cast or operator: a built-in scalar name or
    /// a registered host type (`42704` otherwise).
    pub(crate) fn sig_type(&self, name: &str) -> Result<SigType> {
        if let Some(sig) = SigType::builtin_named(name) {
            // A built-in name, or a preloaded type's (its aliases included): the type's signature.
            return Ok(sig);
        }
        if let Some(e) = self.host_type(&name.to_lowercase()) {
            return Ok(SigType::of_entry(e));
        }
        Err(EngineError::new(
            SqlState::UndefinedObject,
            format!("type \"{name}\" does not exist"),
        ))
    }

    /// Operator declarations and index strategies share the function slot reader.
    pub(crate) fn operator_slot(&self, name: &str) -> Result<GenSlot> {
        let sl = crate::executor::parse_host_slot(self, &DeclaredType::Named(name.into()))?;
        if sl.operator_type() {
            return Ok(sl);
        }
        Err(EngineError::new(
            SqlState::UndefinedObject,
            format!("type \"{name}\" does not exist"),
        ))
    }

    /// Resolve a declared type.
    pub(crate) fn declared(&self, d: &DeclaredType) -> Result<SigType> {
        match d {
            DeclaredType::Scalar(s) => Ok(SigType::Scalar(*s)),
            DeclaredType::Named(n) => self.sig_type(n),
        }
    }

    /// Give a registered host type its GiST opclass (the checks of `register_gist_opclass`).
    pub(crate) fn register_gist_opclass(
        &mut self,
        type_name: &str,
        op: HostGistOpclass,
        named: bool,
        functions: &[Arc<crate::extension::HostFunction>],
    ) -> Result<()> {
        let Some(pos) = self.types.iter().position(|e| e.name == type_name) else {
            if self.builtins.iter().any(|e| e.name == type_name) {
                // jed's own types are the reserved component's (builtin-registration.md D1's
                // ownership, as a cast's): a host gives an opclass only to a type it registered.
                return Err(EngineError::new(
                    SqlState::InsufficientPrivilege,
                    format!("must be owner of type {type_name}"),
                ));
            }
            return Err(EngineError::new(
                SqlState::UndefinedObject,
                format!("type \"{type_name}\" does not exist"),
            ));
        };
        let e = self.types[pos].clone();
        if !self.owns_type(&e) {
            // A type is its registering component's (builtin-registration.md D1 item 5's
            // ownership, as a cast's): a component gives an opclass only to a type it registered.
            return Err(EngineError::new(
                SqlState::InsufficientPrivilege,
                format!("must be owner of type {type_name}"),
            ));
        }
        if named && e.gist.is_none() {
            return Err(EngineError::new(
                SqlState::UndefinedObject,
                "register the default GiST operator class first",
            ));
        }
        if (!named && e.gist.is_some()) || e.gist_named(Some(&op.name)).is_some() {
            return Err(EngineError::new(
                SqlState::DuplicateObject,
                format!("type \"{type_name}\" already has a GiST operator class"),
            ));
        }
        if e.class_rule.is_some() {
            // A type whose class follows its typmod has the scalar `=` opclass of each use's class,
            // if any (layout-classes.md §13.7 7i item 1).
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!(
                    "host type {type_name}: a type with a class rule takes no GiST operator class"
                ),
            ));
        }
        if !host_gist_class(e.class()) {
            // A type of another class has the scalar `=` opclass of its class, if any, instead
            // (host-types.md §7): only the bytes, integer and bool classes take an opclass of
            // their own.
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!(
                    "a GiST operator class on host type \"{type_name}\" of class {} is not supported yet",
                    e.layout.name()
                ),
            ));
        }
        if op.name.is_empty() {
            return Err(EngineError::new(
                SqlState::InvalidName,
                format!("host type {}: GiST opclass name must not be empty", e.name),
            ));
        }
        let needs_consistent =
            !op.operators.is_empty() || (op.predicate_bounds.is_empty() && op.ordering.is_empty());
        let Some(union) = op
            .union
            .filter(|_| !needs_consistent || op.consistent.is_some())
        else {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!(
                    "host type {}: GiST opclass needs union and consistent",
                    e.name
                ),
            ));
        };
        let mut ops = Vec::with_capacity(op.operators.len());
        for o in &op.operators {
            let right = self.operator_slot(&o.right)?;
            if o.symbol == "=" {
                // The type's own equality (D8, not an overload): listed over (type, type), on a
                // type that has one (builtin-registration.md §7 step 7d).
                if right.sig.host_name() != Some(e.name.as_str()) || !e.comparable() {
                    return Err(EngineError::new(
                        SqlState::UndefinedFunction,
                        format!("operator does not exist: {} = {}", e.name, right.name()),
                    ));
                }
                ops.push((o.symbol.clone(), right));
                continue;
            }
            let found = self.operators.iter().any(|ho| {
                ho.symbol == o.symbol
                    && ho.left.sig.host_name() == Some(&e.name)
                    && ho.right == right
            });
            if !found {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!(
                        "operator does not exist: {} {} {}",
                        e.name,
                        o.symbol,
                        right.name()
                    ),
                ));
            }
            ops.push((o.symbol.clone(), right));
        }
        let mut predicates = BTreeMap::new();
        for p in op.predicate_bounds {
            let args = p
                .args
                .iter()
                .map(|name| self.sig_type(name))
                .collect::<Result<Vec<_>>>()?;
            let Some((id, f)) = functions.iter().enumerate().find(|(_, f)| {
                f.name == p.name && f.scalar() && f.generic.is_none() && f.signature_matches(&args)
            }) else {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!(
                        "GiST predicate function does not exist: {}({})",
                        p.name,
                        p.args.join(", ")
                    ),
                ));
            };
            if f.component != e.component {
                return Err(EngineError::new(
                    SqlState::InsufficientPrivilege,
                    "GiST predicate must belong to the indexed type's component",
                ));
            }
            if !f.strict
                || f.variadic
                || f.volatility != crate::extension::Volatility::Immutable
                || f.result != SigType::Scalar(ScalarType::Bool)
            {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    "GiST predicate must be a strict immutable boolean function",
                ));
            }
            if p.indexed_args.is_empty() {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    "GiST predicate requires an indexed argument",
                ));
            }
            for pos in p.indexed_args {
                if args.get(pos).and_then(SigType::host_name) != Some(type_name)
                    || predicates.insert((id, pos), p.prepare.clone()).is_some()
                {
                    return Err(EngineError::new(
                        SqlState::InvalidParameterValue,
                        "invalid or repeated GiST predicate key position",
                    ));
                }
            }
        }
        let mut ordering: Vec<GistOrdering> = Vec::new();
        for o in op.ordering {
            let right = self.operator_slot(&o.right)?;
            let Some(ho) = self.operators_for(&o.symbol).find(|ho| {
                !ho.reserved && ho.left.sig.host_name() == Some(type_name) && ho.right == right
            }) else {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!(
                        "operator does not exist: {} {} {}",
                        e.name,
                        o.symbol,
                        right.name()
                    ),
                ));
            };
            let func = ho.func;
            let f = &functions[func];
            if f.component != e.component {
                return Err(EngineError::new(
                    SqlState::InsufficientPrivilege,
                    "GiST ordering function must belong to the indexed type's component",
                ));
            }
            if !f.strict
                || f.variadic
                || f.volatility != crate::extension::Volatility::Immutable
                || f.result != SigType::Scalar(ScalarType::Float64)
                || ordering
                    .iter()
                    .any(|d| d.symbol == o.symbol && d.func == func)
            {
                return Err(EngineError::new(
                    SqlState::InvalidParameterValue,
                    "GiST ordering requires a unique strict immutable f64 operator",
                ));
            }
            ordering.push(GistOrdering {
                symbol: o.symbol,
                func,
                right,
                prepare: o.prepare,
            });
        }
        let mut copy = e.copy();
        let component_id = if op.component_id.is_empty() {
            e.component_id.clone()
        } else {
            op.component_id
        };
        let version = if op.version == 0 {
            e.version
        } else {
            op.version
        };
        let class = Arc::new(HostGistEntry {
            name: op.name,
            component_id,
            version,
            ops,
            predicates,
            ordering,
            leaf_key: op.leaf_key,
            union,
            canonical_union: op.canonical_union,
            consistent: op.consistent,
        });
        if named {
            copy.named_gist.push(class);
        } else {
            copy.gist = Some(class);
        }
        self.types[pos] = HostEntry(Arc::new(copy));
        self.note_component();
        Ok(())
    }

    /// Give a registered host type that is not an array its GIN opclass (the checks of
    /// `register_gin_opclass`; builtin-registration.md §7 step 7e). The type must be of a bytes,
    /// integer or bool class, as for a GiST opclass.
    pub(crate) fn register_gin_opclass(
        &mut self,
        type_name: &str,
        op: HostGinOpclass,
    ) -> Result<()> {
        let Some(pos) = self.types.iter().position(|e| e.name == type_name) else {
            if self.builtins.iter().any(|e| e.name == type_name) {
                // jed's own types are the reserved component's (builtin-registration.md D1).
                return Err(EngineError::new(
                    SqlState::InsufficientPrivilege,
                    format!("must be owner of type {type_name}"),
                ));
            }
            return Err(EngineError::new(
                SqlState::UndefinedObject,
                format!("type \"{type_name}\" does not exist"),
            ));
        };
        let e = self.types[pos].clone();
        if !self.owns_type(&e) {
            return Err(EngineError::new(
                SqlState::InsufficientPrivilege,
                format!("must be owner of type {type_name}"),
            ));
        }
        if e.gin.is_some() {
            return Err(EngineError::new(
                SqlState::DuplicateObject,
                format!("type \"{type_name}\" already has a GIN operator class"),
            ));
        }
        if e.class_rule.is_some() {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!(
                    "host type {type_name}: a type with a class rule takes no GIN operator class"
                ),
            ));
        }
        if !host_gist_class(e.class()) {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!(
                    "a GIN operator class on host type \"{type_name}\" of class {} is not supported yet",
                    e.layout.name()
                ),
            ));
        }
        if op.name.is_empty() {
            return Err(EngineError::new(
                SqlState::InvalidName,
                format!("host type {}: GIN opclass name must not be empty", e.name),
            ));
        }
        let (Some(extract_value), Some(extract_query)) = (op.extract_value, op.extract_query)
        else {
            return Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!(
                    "host type {}: GIN opclass needs extract_value and extract_query",
                    e.name
                ),
            ));
        };
        let mut ops = Vec::with_capacity(op.operators.len());
        for o in &op.operators {
            let right = self.operator_slot(&o.right)?;
            let found = self.operators.iter().any(|ho| {
                ho.symbol == o.symbol
                    && ho.left.sig.host_name() == Some(&e.name)
                    && ho.right == right
            });
            if !found {
                return Err(EngineError::new(
                    SqlState::UndefinedFunction,
                    format!(
                        "operator does not exist: {} {} {}",
                        e.name,
                        o.symbol,
                        right.name()
                    ),
                ));
            }
            ops.push((o.symbol.clone(), right));
        }
        let mut copy = e.copy();
        copy.gin = Some(Arc::new(HostGinEntry {
            name: op.name,
            component_id: if op.component_id.is_empty() {
                e.component_id.clone()
            } else {
                op.component_id
            },
            version: if op.version == 0 {
                e.version
            } else {
                op.version
            },
            ops,
            extract_value,
            extract_query,
        }));
        self.types[pos] = HostEntry(Arc::new(copy));
        self.note_component();
        Ok(())
    }

    /// The registered cast from `source` to `target`, if any: the cast registry's entry for the pair
    /// when it is a registered one (layout-classes.md §13.9).
    pub(crate) fn cast(&self, source: &SigType, target: &SigType) -> Option<&HostCastEntry> {
        if self.casts.is_empty() {
            return None;
        }
        self.cast_index
            .get(&(source.clone(), target.clone()))
            .map(|&i| &self.casts[i])
    }

    /// Add a registered cast (the checks of `register_cast` already made) and enter it in the cast
    /// registry's index.
    pub(crate) fn add_cast(&mut self, c: HostCastEntry) {
        let key = (c.source.clone(), c.target.clone());
        self.cast_index.insert(key, self.casts.len());
        self.casts.push(c);
    }

    /// Keep family inference, catalog lookup and exact pair lookup on the same
    /// set of registered conversions in a stored expression's registry.
    pub(crate) fn retain_casts(&mut self, keep: impl Fn(usize) -> bool) {
        self.catalog_casts.retain(|c| keep(c.func));
        let old_len = self.casts.len();
        self.casts.retain(|c| keep(c.func));
        if self.casts.len() != old_len {
            self.cast_index.clear();
            for (i, c) in self.casts.iter().enumerate() {
                self.cast_index
                    .insert((c.source.clone(), c.target.clone()), i);
            }
        }
    }

    /// The registered implicit cast from `source` to `target`, if any.
    pub(crate) fn implicit_cast(
        &self,
        source: &SigType,
        target: &SigType,
    ) -> Option<&HostCastEntry> {
        self.cast(source, target)
            .filter(|c| c.context == CastContext::Implicit)
    }

    /// The binary host operators registered for `symbol`, in registration order.
    pub(crate) fn operators_for<'a>(
        &'a self,
        symbol: &'a str,
    ) -> impl Iterator<Item = &'a HostOperatorEntry> + 'a {
        self.operators_spelled(symbol)
            .iter()
            .map(|&i| &self.operators[i])
            .filter(|o| !o.prefix)
    }

    /// The prefix operators of `symbol` (a database's, executor/opdef.rs), in order.
    pub(crate) fn prefix_operators_for<'a>(
        &'a self,
        symbol: &'a str,
    ) -> impl Iterator<Item = &'a HostOperatorEntry> + 'a {
        self.operators_spelled(symbol)
            .iter()
            .map(|&i| &self.operators[i])
            .filter(|o| o.prefix)
    }

    /// A database's catalog cast from `from` to `to` that applies in context `ctx` (an assignment
    /// cast in an assignment, an implicit one anywhere), if any (builtin-registration.md D12b).
    pub(crate) fn catalog_cast(
        &self,
        from: &crate::executor::ResolvedType,
        to: &crate::executor::ResolvedType,
        ctx: CastContext,
    ) -> Option<&HostCastEntry> {
        self.catalog_casts.iter().find(|c| {
            c.context >= ctx && c.src_rt.as_ref() == Some(from) && c.dst_rt.as_ref() == Some(to)
        })
    }

    /// The index of the prefix host operator `symbol` over `(right)` in `operators`.
    pub(crate) fn prefix_operator_index(&self, symbol: &str, right: &GenSlot) -> Option<usize> {
        self.operators_spelled(symbol).iter().copied().find(|&i| {
            let o = &self.operators[i];
            o.prefix && o.right == *right
        })
    }

    /// The index of the host operator `symbol` over `(left, right)` in `operators`.
    pub(crate) fn operator_index(
        &self,
        symbol: &str,
        left: &GenSlot,
        right: &GenSlot,
    ) -> Option<usize> {
        self.operators_spelled(symbol).iter().copied().find(|&i| {
            let o = &self.operators[i];
            !o.prefix && o.left == *left && o.right == *right
        })
    }

    /// The host operator `symbol` whose function is `func` (within one symbol a function's exact
    /// signature names one operator).
    pub(crate) fn operator_of(&self, symbol: &str, func: usize) -> Option<&HostOperatorEntry> {
        self.operators_spelled(symbol)
            .iter()
            .map(|&i| &self.operators[i])
            .find(|o| o.func == func)
    }
}

impl HostTypeEntry {
    /// A bare key selects the default. A recorded name always selects that exact class.
    pub(crate) fn gist_named(&self, name: Option<&str>) -> Option<&Arc<HostGistEntry>> {
        let default = self.gist.as_ref()?;
        match name {
            Some(n) if n != default.name => self.named_gist.iter().find(|g| g.name == n),
            _ => Some(default),
        }
    }
}

/// Whether the named class is registered for the key's type and method (host-types.md §7.3).
pub(crate) fn opclass_known(
    kind: crate::catalog::IndexKind,
    ty: Option<&crate::types::Type>,
    name: &str,
) -> bool {
    if kind == crate::catalog::IndexKind::Gin {
        // A host type's own GIN opclass (builtin-registration.md §7 step 7e).
        return matches!(ty, Some(crate::types::Type::Host(h)) if h
            .entry
            .as_ref()
            .and_then(|e| e.gin.as_ref())
            .is_some_and(|g| g.name == name));
    }
    if kind != crate::catalog::IndexKind::Gist {
        return false;
    }
    match ty {
        Some(crate::types::Type::Host(h)) => h
            .entry
            .as_ref()
            .and_then(|e| e.gist_named(Some(name)))
            .is_some(),
        _ => false,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::types::Type;

    /// i16, i32 and i64 are the preloaded types of classes int16, int32 and int64
    /// (layout-classes.md §13.7 7b): their entries are type-level only, their catalog type is their
    /// own scalar bound to the entry, their input is the integer text input with its 22P02 and 22003,
    /// and their values stay inline. The SQL and host-API side is tests/host_types.rs
    /// `integers_are_preloaded_types`. Mirrors impl/go TestIntegersArePreloadedTypes.
    #[test]
    fn integers_are_preloaded_entries() {
        let registry = HostTypeRegistry::default();
        for (e, s, class, alias) in [
            (
                i16_entry(),
                ScalarType::Int16,
                LayoutClass::Int16,
                "smallint",
            ),
            (
                i32_entry(),
                ScalarType::Int32,
                LayoutClass::Int32,
                "integer",
            ),
            (i64_entry(), ScalarType::Int64, LayoutClass::Int64, "bigint"),
        ] {
            let name = s.canonical_name();
            assert!(e.preloaded() && e.unavailable.is_none(), "{name}");
            assert_eq!(e.name, name);
            assert_eq!(e.inline_scalar(), Some(s), "{name}");
            assert_eq!(e.family_scalar(), Some(s), "{name}");
            assert_eq!(e.scalar, Some(s), "{name}");
            assert_eq!(e.dir_flags, preloaded_dir_flags(s.layout()), "{name}");
            assert_eq!(e.class(), class, "{name}");
            assert!(e.is_int() && !e.is_uuid() && !e.is_bytea(), "{name}");
            assert!(
                Arc::ptr_eq(&preloaded_of_scalar(s).unwrap().0, &e.0),
                "{name}"
            );
            assert_eq!((e.category, e.preferred), (b'N', false), "{name}");
            // The catalog type is the scalar, never the host path; the signature type is the scalar.
            assert_eq!(Type::of_entry(e), Type::Scalar(s), "{name}");
            assert_eq!(Type::of_scalar(s), Type::Scalar(s), "{name}");
            assert!(!Type::of_scalar(s).is_host() && Type::of_scalar(s).is_integer());
            assert_eq!(SigType::of_entry(e), SigType::Scalar(s), "{name}");
            for n in [name, alias] {
                assert_eq!(registry.sig_type(n).unwrap(), SigType::Scalar(s), "{n}");
                assert!(builtin_type_name(n), "{n}");
                assert!(registry.named(n).is_none(), "{n} is not on the host path");
            }
            // The input is int2in/int4in/int8in, with its 22P02 and 22003; the value is inline.
            assert_eq!(parse_host(e, " -12 ").unwrap(), Value::Int(-12), "{name}");
            assert_eq!(
                parse_host(e, "x").unwrap_err().code(),
                "22P02",
                "{name} input x"
            );
            assert_eq!(
                parse_host(e, "99999999999999999999").unwrap_err().code(),
                "22003",
                "{name} input overflow"
            );
            assert_eq!((e.int_output.as_ref().unwrap())(-12), "-12", "{name}");
        }
        // The width's range is the input's (int2in's 22003 at 32768).
        assert_eq!(
            parse_host(i16_entry(), "32768").unwrap_err().code(),
            "22003"
        );
        assert_eq!(parse_host(i32_entry(), "32768").unwrap(), Value::Int(32768));
    }

    /// date, time, timestamp and timestamptz are the preloaded types of classes int32 and int64
    /// (layout-classes.md §13.7 7c), each with no scalar member (builtin-registration.md §3.6 item 5):
    /// its entry alone, never its class's carrier (date is not i32, the others are not i64), its
    /// type-level input the zone-free, clock-free literal parsing with its 22007/22008, its output the
    /// canonical rendering, and its values its codec's inline kind. The SQL and host-API side is
    /// tests/host_types.rs `temporal_types_are_preloaded_types`. Mirrors impl/go
    /// TestTemporalTypesArePreloadedTypes.
    #[test]
    fn temporal_types_are_preloaded_entries() {
        // timestamptz: its entry alone; its type-level input reads no zone (UTC), its zone input
        // the session's (timezones.md §9.3).
        let tze = timestamptz_entry();
        assert!(tze.preloaded() && tze.scalar.is_none() && tze.scalarless_builtin());
        assert_eq!(tze.class(), LayoutClass::Int64);
        assert_eq!(tze.inline_scalarless(), Some(InlineKind::Timestamptz));
        assert!(tze.is_timestamptz() && tze.is_int() && tze.reads_session());
        assert!(Arc::ptr_eq(
            &preloaded_named("timestamp with time zone").unwrap().0,
            &tze.0
        ));
        assert!(ScalarType::from_name("timestamptz").is_none());
        assert_eq!(
            Type::of_entry(tze),
            Type::Host(HostTypeRef::of_entry(tze)),
            "timestamptz's catalog type is its entry"
        );
        assert_eq!(HostUse::of(tze.clone()).carrier(), ScalarType::Int64);
        let v = parse_host(tze, "2026-12-07 04:05:06-02").unwrap();
        assert_eq!(
            v,
            Value::Timestamptz(crate::timestamp::parse_timestamp("2026-12-07 06:05:06").unwrap())
        );
        assert_eq!(v.render(), "2026-12-07 06:05:06+00");
        for bad in ["x", "now", "today"] {
            assert_eq!(parse_host(tze, bad).unwrap_err().code(), "22007", "{bad}");
        }
        // The zone input reads an offset-less wall clock in the context's zone and records the
        // consult; an explicit offset consults nothing.
        let zone = crate::timezone::ZoneRef::Fixed(3600);
        let iz = crate::timestamp::InputZone::new(&zone);
        let v = parse_host_in(tze, "2026-12-07 06:05:06+00", Some(&iz)).unwrap();
        assert!(!iz.consulted());
        assert_eq!(v.render(), "2026-12-07 06:05:06+00");
        let v = parse_host_in(tze, "2026-12-07 07:05:06", Some(&iz)).unwrap();
        assert!(iz.consulted());
        assert_eq!(v.render(), "2026-12-07 06:05:06+00");
        // time has no scalar member (builtin-registration.md §3.6 item 5): its entry alone, its
        // value its codec's inline kind, its stored form its class's carrier.
        let te = time_entry();
        assert!(te.preloaded() && te.scalar.is_none() && te.scalarless_builtin());
        assert_eq!(te.class(), LayoutClass::Int64);
        assert_eq!(te.inline_scalarless(), Some(InlineKind::Time));
        assert!(te.is_time());
        assert!(Arc::ptr_eq(
            &preloaded_named("time without time zone").unwrap().0,
            &te.0
        ));
        assert!(ScalarType::from_name("time").is_none());
        assert_eq!(
            Type::of_entry(te),
            Type::Host(HostTypeRef::of_entry(te)),
            "time's catalog type is its entry"
        );
        assert_eq!(HostUse::of(te.clone()).carrier(), ScalarType::Int64);
        let v = parse_host(te, "04:05:06.5").unwrap();
        let Value::Time(n) = v else {
            panic!("time input: {v:?}")
        };
        assert_eq!((te.int_output.as_ref().unwrap())(n), "04:05:06.5");
        assert_eq!(parse_host(te, "x").unwrap_err().code(), "22007");
        // A stored body outside 0..=24:00:00 is corrupt (time.md §5).
        assert_eq!(
            stored_int_value_of(te, crate::time::MICROS_PER_DAY + 1)
                .unwrap_err()
                .code(),
            "XX001"
        );
        // date has no scalar member either: its entry alone, its value its codec's inline kind,
        // its stored form the int32 class's carrier; a literal naming the transaction clock is its
        // codec's property (date.md §6), never its input's.
        let de = date_entry();
        assert!(de.preloaded() && de.scalar.is_none() && de.scalarless_builtin());
        assert_eq!(de.class(), LayoutClass::Int32);
        assert_eq!(de.inline_scalarless(), Some(InlineKind::Date));
        assert!(de.is_date() && de.is_int());
        assert!(Arc::ptr_eq(&preloaded_named("date").unwrap().0, &de.0));
        assert!(ScalarType::from_name("date").is_none());
        assert_eq!(
            Type::of_entry(de),
            Type::Host(HostTypeRef::of_entry(de)),
            "date's catalog type is its entry"
        );
        assert_eq!(HostUse::of(de.clone()).carrier(), ScalarType::Int32);
        assert!(de.clock_relative("today") && !de.clock_relative("epoch"));
        assert!(de.clock_special("epoch") && !de.clock_special("2026-12-07"));
        let v = parse_host(de, " 2026-12-07 ").unwrap();
        let Value::Date(d) = v else {
            panic!("date input: {v:?}")
        };
        assert_eq!(
            (de.int_output.as_ref().unwrap())(i64::from(d)),
            "2026-12-07"
        );
        for bad in ["x", "now", "today"] {
            assert_eq!(parse_host(de, bad).unwrap_err().code(), "22007", "{bad}");
        }
        assert_eq!(parse_host(de, "2026-13-01").unwrap_err().code(), "22008");
        // timestamp has no scalar member either: its entry alone, its value its codec's inline
        // kind, its stored form the int64 class's carrier, timestamp(p) its codec's rounding.
        let tse = timestamp_entry();
        assert!(tse.preloaded() && tse.scalar.is_none() && tse.scalarless_builtin());
        assert_eq!(tse.class(), LayoutClass::Int64);
        assert_eq!(tse.inline_scalarless(), Some(InlineKind::Timestamp));
        assert!(tse.is_timestamp() && tse.is_int());
        assert!(Arc::ptr_eq(
            &preloaded_named("timestamp without time zone").unwrap().0,
            &tse.0
        ));
        assert!(ScalarType::from_name("timestamp").is_none());
        assert_eq!(
            Type::of_entry(tse),
            Type::Host(HostTypeRef::of_entry(tse)),
            "timestamp's catalog type is its entry"
        );
        assert_eq!(HostUse::of(tse.clone()).carrier(), ScalarType::Int64);
        let v = parse_host(tse, "2026-12-07 04:05:06").unwrap();
        let Value::Timestamp(n) = v else {
            panic!("timestamp input: {v:?}")
        };
        assert_eq!((tse.int_output.as_ref().unwrap())(n), "2026-12-07 04:05:06");
        let rounded = tse
            .apply_inline_typmod(
                parse_host(tse, "2026-12-07 04:05:06.98765").unwrap(),
                &crate::executor::Typmod {
                    temporal: Some(crate::types::TemporalTypmod {
                        fields: 0,
                        precision: Some(3),
                    }),
                    ..crate::executor::Typmod::NONE
                },
            )
            .unwrap();
        assert_eq!(rounded.render(), "2026-12-07 04:05:06.988");
        for bad in ["x", "now", "today"] {
            assert_eq!(parse_host(tse, bad).unwrap_err().code(), "22007", "{bad}");
        }
        // timestamptz's entry reads an offset-less input in UTC, never the session zone.
        assert_eq!(
            parse_host(timestamptz_entry(), "2026-12-07 04:05:06")
                .unwrap()
                .render(),
            "2026-12-07 04:05:06+00"
        );
    }

    /// boolean is the preloaded type of class bool (layout-classes.md §13.7 7d): its entry is
    /// type-level only, its catalog type is its own scalar bound to the entry, its input is boolin
    /// (the literal forms, 22P02) and its output boolout (t/f), and its values stay inline. The SQL
    /// and host-API side is tests/host_types.rs `boolean_is_a_preloaded_type`. Mirrors impl/go
    /// TestBooleanIsAPreloadedType.
    #[test]
    fn boolean_is_a_preloaded_entry() {
        let registry = HostTypeRegistry::default();
        let e = bool_entry();
        let s = ScalarType::Bool;
        assert!(e.preloaded() && e.unavailable.is_none());
        assert_eq!(e.name, "boolean");
        assert_eq!(e.inline_scalar(), Some(s));
        assert_eq!(e.family_scalar(), Some(s));
        assert_eq!(e.scalar, Some(s));
        assert_eq!(e.dir_flags, 0);
        assert_eq!(e.class(), LayoutClass::Bool);
        assert!(e.is_bool() && !e.is_int() && !e.is_uuid() && !e.is_bytea());
        assert_eq!(e.carrier(), s);
        assert!(Arc::ptr_eq(&preloaded_of_scalar(s).unwrap().0, &e.0));
        assert_eq!((e.category, e.preferred), (b'B', true));
        assert_eq!(Type::of_entry(e), Type::Scalar(s));
        assert_eq!(Type::of_scalar(s), Type::Scalar(s));
        assert!(!Type::of_scalar(s).is_host());
        assert_eq!(SigType::of_entry(e), SigType::Scalar(s));
        assert_eq!(e.layout.key_width(), 1);
        assert_eq!(e.layout.key_scalar(), s);
        assert_eq!(e.layout.fixed_width(), Some(1));
        for n in ["boolean", "bool"] {
            assert_eq!(ScalarType::from_name(n), Some(s), "{n}");
            assert_eq!(registry.sig_type(n).unwrap(), SigType::Scalar(s), "{n}");
            assert!(builtin_type_name(n), "{n}");
            assert!(registry.named(n).is_none(), "{n} is not on the host path");
        }
        // The input is boolin, the output boolout; the value is a boolean, never a host value.
        for (text, want) in [
            (" TRUE ", true),
            ("yes", true),
            ("on", true),
            ("1", true),
            ("f", false),
            ("off", false),
        ] {
            assert_eq!(parse_host(e, text).unwrap(), Value::Bool(want), "{text:?}");
        }
        assert_eq!(parse_host(e, "o").unwrap_err().code(), "22P02");
        let out = e.bool_output.as_ref().unwrap();
        assert_eq!((out(true).as_str(), out(false).as_str()), ("t", "f"));
    }

    /// f32 and f64 are the preloaded types of classes float32 and float64 (layout-classes.md
    /// §13.7 7f): their entries are type-level only, their catalog type is their own scalar bound
    /// to the entry (f32 is never f64, and neither is an integer), their input is float4in/float8in
    /// (22P02, 22003) and their output the shortest round trip, their values stay inline, and the
    /// float classes stay closed to host types. The SQL and host-API side is tests/host_types.rs
    /// `floats_are_preloaded_types`. Mirrors impl/go TestFloatsArePreloadedTypes.
    #[test]
    fn floats_are_preloaded_entries() {
        let registry = HostTypeRegistry::default();
        for (e, s, class, preferred, aliases) in [
            (
                f32_entry(),
                ScalarType::Float32,
                LayoutClass::Float32,
                false,
                &["real", "float4"][..],
            ),
            (
                f64_entry(),
                ScalarType::Float64,
                LayoutClass::Float64,
                false,
                &["double precision", "float", "float8"][..],
            ),
        ] {
            let name = s.canonical_name();
            assert!(e.preloaded() && e.unavailable.is_none(), "{name}");
            assert_eq!(e.name, name);
            assert_eq!(e.inline_scalar(), Some(s), "{name}");
            assert_eq!(e.family_scalar(), Some(s), "{name}");
            assert_eq!(e.scalar, Some(s), "{name}");
            assert_eq!(e.dir_flags, preloaded_dir_flags(s.layout()), "{name}");
            // The entry's class is its own (class_of_code answers every class), and a host may
            // claim it (builtin-registration.md §7 step 6c item 6d).
            assert_eq!(e.class(), class, "{name}");
            assert!(crate::layout::class_info(class).host, "{name}");
            assert_eq!(
                crate::layout::host_class_of_code(e.layout.code),
                Some(class)
            );
            assert!(!e.is_int() && !e.is_bool() && !e.is_uuid() && !e.is_bytea());
            assert!(
                Arc::ptr_eq(&preloaded_of_scalar(s).unwrap().0, &e.0),
                "{name}"
            );
            assert_eq!((e.category, e.preferred), (b'N', preferred), "{name}");
            // The catalog type is the scalar, never the host path; the signature type is the scalar.
            assert_eq!(Type::of_entry(e), Type::Scalar(s), "{name}");
            assert_eq!(Type::of_scalar(s), Type::Scalar(s), "{name}");
            let t = Type::of_scalar(s);
            assert!(!t.is_host() && t.is_float() && !t.is_integer(), "{name}");
            assert_eq!(SigType::of_entry(e), SigType::Scalar(s), "{name}");
            for n in std::iter::once(name).chain(aliases.iter().copied()) {
                assert_eq!(ScalarType::from_name(n), Some(s), "{n}");
                assert_eq!(registry.sig_type(n).unwrap(), SigType::Scalar(s), "{n}");
                assert!(builtin_type_name(n), "{n}");
                assert!(registry.named(n).is_none(), "{n} is not on the host path");
            }
            // The input is float4in/float8in, the output the shortest round trip; the value is
            // the type's own inline form.
            let out = e.float_output.as_ref().unwrap();
            for (text, want) in [
                (" 1.5 ", "1.5"),
                ("0.1", "0.1"),
                ("-Infinity", "-Infinity"),
                ("nan", "NaN"),
                ("-0", "-0"),
            ] {
                let v = parse_host(e, text).unwrap();
                let f = match v {
                    Value::Float32(f) if s == ScalarType::Float32 => f64::from(f),
                    Value::Float64(f) if s == ScalarType::Float64 => f,
                    ref v => panic!("{name} input {text:?}: {v:?}"),
                };
                assert_eq!(v.render(), want, "{name} input {text:?}");
                assert_eq!(out(f), want, "{name} output {text:?}");
            }
            let err = parse_host(e, "x").unwrap_err();
            assert_eq!(err.code(), "22P02", "{name} input x");
            assert_eq!(
                err.message(),
                format!("invalid input syntax for type {name}: \"x\"")
            );
            assert_eq!(
                parse_host(e, "1e400").unwrap_err().code(),
                "22003",
                "{name} input 1e400"
            );
            let want = if s == ScalarType::Float32 {
                "0.1"
            } else {
                "0.10000000149011612"
            };
            assert_eq!(out(f64::from(0.1f32)), want, "{name} output");
        }
        assert_eq!(parse_host(f32_entry(), "1e40").unwrap_err().code(), "22003");
        // f32 is never f64, nor either an integer of its width.
        assert_ne!(
            Type::of_scalar(ScalarType::Float32),
            Type::of_scalar(ScalarType::Float64)
        );
        assert_ne!(
            SigType::of_entry(f32_entry()),
            SigType::of_entry(f64_entry())
        );
        assert_ne!(f32_entry().class(), i32_entry().class());
        assert_ne!(f64_entry().class(), i64_entry().class());
    }

    /// text and bpchar are the preloaded types of class varbytes (layout-classes.md §13.7 7g):
    /// their entries are type-level only, their catalog type is their own scalar bound to the entry
    /// (text is never bpchar, and neither is bytea, the body-held type of the same class), their
    /// input is textin/bpcharin (the text as written, a NUL byte 22021) and their output the text
    /// itself, and their values stay inline. The SQL and host-API side is tests/host_types.rs
    /// `string_types_are_preloaded_types`. Mirrors impl/go TestStringTypesArePreloadedTypes.
    #[test]
    fn string_types_are_preloaded_entries() {
        let registry = HostTypeRegistry::default();
        for (e, s, preferred, aliases) in [
            (
                text_entry(),
                ScalarType::Text,
                true,
                &["varchar", "character varying", "string"][..],
            ),
            (bpchar_entry(), ScalarType::Bpchar, false, &[][..]),
        ] {
            let name = s.canonical_name();
            assert!(e.preloaded() && e.unavailable.is_none(), "{name}");
            assert_eq!(e.name, name);
            assert_eq!(e.inline_scalar(), Some(s), "{name}");
            assert_eq!(e.family_scalar(), Some(s), "{name}");
            assert_eq!(e.scalar, Some(s), "{name}");
            assert_eq!(e.dir_flags, preloaded_dir_flags(s.layout()), "{name}");
            // bytea's class, but never its body form: not bytea, not the body-held set.
            assert_eq!(e.class(), LayoutClass::Varbytes, "{name}");
            assert!(s.is_class(LayoutClass::Varbytes), "{name}");
            assert!(!e.is_int() && !e.is_bool() && !e.is_uuid() && !e.is_bytea());
            assert!(
                e.input.is_none() && e.output.is_none(),
                "{name} has no body I/O"
            );
            assert!(preloaded_named(name).is_none(), "{name} is not body-held");
            assert!(
                Arc::ptr_eq(&preloaded_of_scalar(s).unwrap().0, &e.0),
                "{name}"
            );
            assert_eq!((e.category, e.preferred), (b'S', preferred), "{name}");
            // The catalog type is the scalar, never the host path; the signature type is the
            // scalar; the type and its array stay collatable.
            assert_eq!(Type::of_entry(e), Type::Scalar(s), "{name}");
            assert_eq!(Type::of_scalar(s), Type::Scalar(s), "{name}");
            let t = Type::of_scalar(s);
            assert!(
                !t.is_host() && !t.has_host() && t.is_text_like() && t.is_collatable(),
                "{name}"
            );
            assert!(!t.is_bytea(), "{name}");
            assert!(Type::Array(Box::new(t.clone())).is_collatable(), "{name}");
            assert_eq!(SigType::of_entry(e), SigType::Scalar(s), "{name}");
            for n in std::iter::once(name).chain(aliases.iter().copied()) {
                assert_eq!(ScalarType::from_name(n), Some(s), "{n}");
                assert_eq!(registry.sig_type(n).unwrap(), SigType::Scalar(s), "{n}");
                assert!(builtin_type_name(n), "{n}");
                assert!(registry.named(n).is_none(), "{n} is not on the host path");
            }
            // The input is textin/bpcharin: the text as written (an unbounded bpchar keeps its
            // trailing spaces; padding is the length typmod's). The output is the text itself, and
            // the value the type's own inline form.
            let out = e.string_output.as_ref().unwrap();
            for text in ["", " a b  ", "é€😀"] {
                let v = parse_host(e, text).unwrap();
                match &v {
                    Value::Text(x) if s == ScalarType::Text => assert_eq!(x, text),
                    Value::Bpchar(x) if s == ScalarType::Bpchar => assert_eq!(x, text),
                    v => panic!("{name} input {text:?}: {v:?}"),
                }
                assert_eq!(v.host_type_name(), None, "{name} input {text:?}");
                assert_eq!(out(text), text, "{name} output {text:?}");
            }
            // A NUL byte is 22021 naming it; an invalid UTF-8 sequence cannot reach a &str.
            for text in ["a\0", "\0b"] {
                let err = parse_host(e, text).unwrap_err();
                assert_eq!(err.code(), "22021", "{name} input {text:?}");
                assert_eq!(
                    err.message(),
                    "invalid byte sequence for encoding \"UTF8\": 0x00"
                );
            }
        }
        // text is never bpchar, bytea or json, though all four are of class varbytes; only bytea
        // is held as a body.
        for other in ["bpchar", "bytea", "json", "jsonpath"] {
            assert_ne!(
                Type::builtin_named("text"),
                Type::builtin_named(other),
                "{other}"
            );
            assert_ne!(
                registry.sig_type("text").unwrap(),
                registry.sig_type(other).unwrap(),
                "{other}"
            );
            let e = preloaded_named(other)
                .or_else(|| ScalarType::from_name(other).and_then(preloaded_of_scalar))
                .unwrap_or_else(|| panic!("{other} has no entry"));
            assert_eq!(e.class(), LayoutClass::Varbytes, "{other}");
        }
        assert!(!Arc::ptr_eq(&text_entry().0, &bpchar_entry().0));
        assert!(!Arc::ptr_eq(&text_entry().0, &bytea_entry().0));
        assert_eq!(text_entry().class(), bytea_entry().class());
        // bytea has no scalar member (builtin-registration.md §3.6 item 5): its name resolves to its
        // entry, stored through the varbytes class carrier.
        assert_eq!(preloaded_named("bytea").and_then(|e| e.scalar), None);
        assert_eq!(bytea_entry().carrier(), ScalarType::CarrierVarbytes);
        assert!(Type::builtin_named("bytea").is_some_and(|t| t.is_host()));
    }

    /// decimal and interval are the preloaded types of classes decimal and interval
    /// (layout-classes.md §13.7 7h): their entries are type-level only, their catalog type is their
    /// own scalar bound to the entry (decimal is never interval, nor an integer or a float), their
    /// input is numeric_in / interval_in with no typmod and their output numeric_out /
    /// interval_out, their values stay inline, and decimal's entry carries its rule from typmod to
    /// stored width (7h item 2). The SQL and host-API side is tests/host_types.rs
    /// `decimal_interval_are_preloaded_types`. Mirrors impl/go TestDecimalIntervalArePreloadedTypes.
    #[test]
    fn decimal_interval_are_preloaded_entries() {
        let registry = HostTypeRegistry::default();
        for (e, s, class, category, preferred, aliases) in [(
            decimal_entry(),
            ScalarType::Decimal,
            LayoutClass::Decimal,
            b'N',
            false,
            &["numeric", "dec"][..],
        )] {
            let name = s.canonical_name();
            assert!(e.preloaded() && e.unavailable.is_none(), "{name}");
            assert_eq!(e.name, name);
            assert_eq!(e.inline_scalar(), Some(s), "{name}");
            assert_eq!(e.family_scalar(), Some(s), "{name}");
            assert_eq!(e.scalar, Some(s), "{name}");
            assert_eq!(e.dir_flags, preloaded_dir_flags(s.layout()), "{name}");
            // The entry's class is its own, and a host may claim it (§7 step 6c item 6d).
            assert_eq!(e.class(), class, "{name}");
            assert!(s.is_class(class), "{name}");
            assert!(crate::layout::class_info(class).host, "{name}");
            assert_eq!(
                crate::layout::host_class_of_code(e.layout.code),
                Some(class)
            );
            assert!(!e.is_int() && !e.is_bool() && !e.is_uuid() && !e.is_bytea());
            assert!(
                e.input.is_none() && e.output.is_none(),
                "{name} has no body I/O"
            );
            assert!(preloaded_named(name).is_none(), "{name} is not body-held");
            assert!(
                Arc::ptr_eq(&preloaded_of_scalar(s).unwrap().0, &e.0),
                "{name}"
            );
            assert_eq!((e.category, e.preferred), (category, preferred), "{name}");
            // The catalog type is the scalar, never the host path; the signature type is the
            // scalar; neither is an integer or a float.
            assert_eq!(Type::of_entry(e), Type::Scalar(s), "{name}");
            assert_eq!(Type::of_scalar(s), Type::Scalar(s), "{name}");
            let t = Type::of_scalar(s);
            assert!(
                !t.is_host() && !t.has_host() && !t.is_integer() && !t.is_float(),
                "{name}"
            );
            assert_eq!(t.is_decimal(), s == ScalarType::Decimal, "{name}");
            assert!(!t.is_interval(), "{name}");
            assert!(!Type::Array(Box::new(t.clone())).has_host(), "{name}");
            assert_eq!(SigType::of_entry(e), SigType::Scalar(s), "{name}");
            for n in std::iter::once(name).chain(aliases.iter().copied()) {
                assert_eq!(ScalarType::from_name(n), Some(s), "{n}");
                assert_eq!(registry.sig_type(n).unwrap(), SigType::Scalar(s), "{n}");
                assert!(builtin_type_name(n), "{n}");
                assert!(registry.named(n).is_none(), "{n} is not on the host path");
            }
        }
        // decimal's input is numeric_in (decimal.md §6, 22P02 and the value caps' 22003), its
        // output the value at its display scale; the value is the inline decimal.
        let out = decimal_entry().decimal_output.as_ref().unwrap();
        for (text, want) in [
            (" 1.50 ", "1.50"),
            ("-0.000", "0.000"),
            ("1_000.5", "1000.5"),
            ("1.5e3", "1500"),
            ("0x10", "16"),
            (".5", "0.5"),
        ] {
            let v = parse_host(decimal_entry(), text).unwrap();
            match &v {
                Value::Decimal(d) => assert_eq!(out(d), want, "decimal input {text:?}"),
                v => panic!("decimal input {text:?}: {v:?}"),
            }
            assert_eq!(v.render(), want, "decimal input {text:?}");
            assert_eq!(v.host_type_name(), None, "decimal input {text:?}");
        }
        let err = parse_host(decimal_entry(), "x").unwrap_err();
        assert_eq!(err.code(), "22P02");
        assert_eq!(
            err.message(),
            "invalid input syntax for type numeric: \"x\""
        );
        for text in ["NaN", "Infinity"] {
            let err = parse_host(decimal_entry(), text).unwrap_err();
            assert_eq!(err.code(), "22P02", "decimal input {text}");
        }
        let err = parse_host(decimal_entry(), "1e131072").unwrap_err();
        assert_eq!(err.code(), "22003");
        // interval's input is interval_in (interval.md §3, 22007 and 22008), its output
        // IntervalStyle postgres; the value is the inline interval. The type-level input takes no
        // qualifier.
        let out = interval_entry().interval_output.as_ref().unwrap();
        for (text, want) in [
            ("1 day 2 hours", "1 day 02:00:00"),
            ("P1Y2M", "1 year 2 mons"),
            (" 90 ", "00:01:30"),
            ("@ 3 days ago", "-3 days"),
            ("0", "00:00:00"),
        ] {
            let v = parse_host(interval_entry(), text).unwrap();
            match &v {
                Value::Interval(iv) => assert_eq!(out(iv), want, "interval input {text:?}"),
                v => panic!("interval input {text:?}: {v:?}"),
            }
            assert_eq!(v.render(), want, "interval input {text:?}");
            assert_eq!(v.host_type_name(), None, "interval input {text:?}");
        }
        let err = parse_host(interval_entry(), "x").unwrap_err();
        assert_eq!(err.code(), "22007");
        assert_eq!(
            err.message(),
            "invalid input syntax for type interval: \"x\""
        );
        let err = parse_host(interval_entry(), "2000000000 days 2000000000 days").unwrap_err();
        assert_eq!(err.code(), "22008");
        // decimal's typmod-to-width rule: 2/4/8/16 bytes by precision, else the variable-width
        // codec; no other entry has one.
        let rule = decimal_entry().width_of_typmod.unwrap();
        let at = |precision: u16| {
            rule(Typmod {
                decimal: Some(crate::types::DecimalTypmod {
                    precision,
                    scale: 2,
                }),
                ..Typmod::NONE
            })
        };
        for (p, want) in [
            (1, 2),
            (4, 2),
            (5, 4),
            (9, 4),
            (10, 8),
            (18, 8),
            (19, 16),
            (38, 16),
            (39, 0),
            (1000, 0),
        ] {
            assert_eq!(at(p), want, "decimal width at p = {p}");
        }
        assert_eq!(rule(Typmod::NONE), 0, "unconstrained decimal width");
        for e in [
            interval_entry(),
            text_entry(),
            i64_entry(),
            f64_entry(),
            uuid_entry(),
            bytea_entry(),
        ] {
            assert!(
                e.width_of_typmod.is_none(),
                "{} carries a width rule",
                e.name
            );
        }
        // interval has no scalar member (builtin-registration.md §3.6 item 5): its entry alone, its
        // value its codec's inline kind, its stored form its class's carrier; the class is open to
        // hosts (§7 step 6c item 6d).
        let ie = interval_entry();
        assert!(ie.preloaded() && ie.unavailable.is_none() && ie.scalar.is_none());
        assert!(ie.scalarless_builtin() && ie.is_interval());
        assert_eq!(ie.inline_scalarless(), Some(InlineKind::Interval));
        assert_eq!(ie.class(), LayoutClass::Interval);
        assert!(crate::layout::class_info(LayoutClass::Interval).host);
        assert_eq!(
            crate::layout::host_class_of_code(ie.layout.code),
            Some(LayoutClass::Interval)
        );
        assert_eq!((ie.category, ie.preferred), (b'T', true));
        assert!(Arc::ptr_eq(&preloaded_named("interval").unwrap().0, &ie.0));
        assert!(ScalarType::from_name("interval").is_none());
        let it = Type::of_entry(ie);
        assert_eq!(it, Type::Host(HostTypeRef::of_entry(ie)));
        assert!(it.is_interval() && it.is_host());
        assert_eq!(Type::builtin_named("interval"), Some(it));
        assert_eq!(ie.carrier(), ScalarType::CarrierInterval);
        assert_eq!(
            HostUse::of(ie.clone()).carrier(),
            ScalarType::CarrierInterval
        );
        assert_eq!(ie.layout.key_scalar(), ScalarType::CarrierInterval);
        assert_eq!(
            registry.sig_type("interval").unwrap(),
            SigType::of_entry(ie)
        );
        // Its typmod input reads under the qualifier: '5' under HOUR is five hours (interval.md
        // §6.1), where the type-level input reads five seconds.
        let hour = Typmod {
            temporal: Some(crate::types::TemporalTypmod {
                fields: 4,
                precision: None,
            }),
            ..Typmod::NONE
        };
        let five = |v: Value| match v {
            Value::Interval(iv) => iv.micros,
            v => panic!("interval input: {v:?}"),
        };
        assert_eq!(
            five(read_under_typmod(ie, "5", &hour, None).unwrap()),
            18_000_000_000
        );
        assert_eq!(
            five(read_under_typmod(ie, "5", &Typmod::NONE, None).unwrap()),
            5_000_000
        );
        // decimal is never interval, nor either an integer or a float.
        assert!(!Arc::ptr_eq(&decimal_entry().0, &interval_entry().0));
        assert_ne!(decimal_entry().class(), i64_entry().class());
        assert_ne!(interval_entry().class(), i64_entry().class());
        assert_ne!(
            registry.sig_type("decimal").unwrap(),
            registry.sig_type("interval").unwrap()
        );
        for other in [
            ScalarType::Int16,
            ScalarType::Int32,
            ScalarType::Int64,
            ScalarType::Float64,
        ] {
            assert_ne!(Type::of_scalar(ScalarType::Decimal), Type::of_scalar(other));
            assert_ne!(
                registry.sig_type("numeric").unwrap(),
                registry.sig_type(other.canonical_name()).unwrap(),
                "{other:?}"
            );
        }
    }

    /// json, jsonb and jsonpath are the preloaded types of classes varbytes, jsonb and varbytes
    /// (layout-classes.md §13.7 7j), none with a scalar member (builtin-registration.md §3.6 item
    /// 5): each entry is its type in the catalog, a signature and a column, its values stay inline,
    /// json and jsonpath are not comparable by their entries' rule (their scalars.toml rows'
    /// `none`), their input is json_in / jsonb_in / jsonpath_in and their output json_out /
    /// jsonb_out / jsonpath_out, and every one is storable (jsonpath from format v75, jsonpath.md
    /// §1). The SQL and host-API side is tests/host_types.rs `json_types_are_preloaded_types`.
    /// Mirrors impl/go TestJSONTypesArePreloadedTypes.
    #[test]
    fn json_types_are_preloaded_entries() {
        let registry = HostTypeRegistry::default();
        // json has no scalar member (builtin-registration.md §3.6 item 5): its entry is its type in
        // the catalog, a signature and a column, its values stay inline (Value::Json), held and
        // stored as the varbytes class's body, and it is not comparable by its entry's rule.
        let je = json_entry();
        assert!(je.preloaded() && je.unavailable.is_none() && je.scalar.is_none());
        assert!(je.is_json() && je.scalarless_builtin() && !je.is_bytea() && !je.is_uuid());
        assert_eq!(je.inline_scalarless(), Some(InlineKind::Json));
        assert_eq!(je.class(), LayoutClass::Varbytes);
        assert!(!je.comparable() && !je.custom_key());
        assert_eq!((je.category, je.preferred), (b'U', false));
        assert_eq!(je.dir_flags, 0x18);
        assert!(Arc::ptr_eq(&preloaded_named("json").unwrap().0, &je.0));
        assert!(ScalarType::from_name("json").is_none());
        let jt = Type::of_entry(je);
        assert!(jt.is_host() && jt.is_json() && !jt.is_jsonb() && !jt.equatable());
        assert!(!jt.is_text_like() && !jt.is_bytea() && !jt.is_collatable());
        assert_eq!(Type::builtin_named("json"), Some(jt));
        let jsig = registry.sig_type("json").unwrap();
        assert_eq!(jsig, SigType::of_entry(je));
        assert!(!jsig.is_host() && jsig.output_is_utf8_text());
        assert!(jsig.scalarless_builtin().is_some_and(|e| e.is_json()));
        assert_eq!(je.carrier(), ScalarType::CarrierVarbytes);
        assert_eq!(
            host_value_of(je, br#"{"k": 1}"#.to_vec()),
            Value::Json(r#"{"k": 1}"#.to_string())
        );
        let err = stored_host_value(je, vec![0xff]).unwrap_err();
        assert_eq!(err.code(), "XX001");
        assert!(builtin_type_name("json") && registry.named("json").is_some());
        // jsonb has no scalar member either: its values stay inline (Value::Jsonb), held and stored
        // as the jsonb class's tree through that class's carrier, and it is comparable by its
        // entry's rule but has no key yet (the jsonb class's deferral).
        let jbe = jsonb_entry();
        assert!(jbe.preloaded() && jbe.unavailable.is_none() && jbe.scalar.is_none());
        assert!(jbe.is_jsonb() && !jbe.is_json() && jbe.scalarless_builtin());
        assert_eq!(jbe.inline_scalarless(), Some(InlineKind::Jsonb));
        assert_eq!(jbe.class(), LayoutClass::Jsonb);
        assert!(jbe.comparable() && !jbe.keyable() && !jbe.custom_key());
        assert_eq!((jbe.category, jbe.preferred), (b'U', false));
        assert!(Arc::ptr_eq(&preloaded_named("jsonb").unwrap().0, &jbe.0));
        assert!(ScalarType::from_name("jsonb").is_none());
        assert_eq!(jbe.carrier(), ScalarType::CarrierJsonb);
        assert!(ScalarType::CarrierJsonb.is_class(LayoutClass::Jsonb));
        assert!(ScalarType::CarrierJsonb.is_carrier() && !ScalarType::CarrierJsonb.is_keyable());
        let jbt = Type::of_entry(jbe);
        assert!(jbt.is_host() && jbt.is_jsonb() && !jbt.is_json() && jbt.equatable());
        assert!(!jbt.is_text_like() && !jbt.is_bytea() && !jbt.is_collatable());
        assert_eq!(Type::builtin_named("jsonb"), Some(jbt));
        let jbsig = registry.sig_type("jsonb").unwrap();
        assert_eq!(jbsig, SigType::of_entry(jbe));
        assert!(!jbsig.is_host() && !jbsig.output_is_utf8_text());
        assert!(jbsig.scalarless_builtin().is_some_and(|e| e.is_jsonb()));
        assert_ne!(Type::of_entry(je), Type::of_entry(jbe));
        assert_ne!(SigType::of_entry(je), SigType::of_entry(jbe));
        // jsonpath has no scalar member either: its values stay inline (Value::JsonPath), held and
        // stored as the varbytes class's body, not comparable by its entry's rule, and its codec
        // binds its cast rules: a session input (the compile under the session's casing table), a
        // bare identity and the 42846 refusal (jsonpath.md §1); json and jsonb bind none.
        let jpe = jsonpath_entry();
        assert!(jpe.preloaded() && jpe.unavailable.is_none() && jpe.scalar.is_none());
        assert!(jpe.is_jsonpath() && !jpe.is_json() && !jpe.is_jsonb() && jpe.scalarless_builtin());
        assert_eq!(jpe.inline_scalarless(), Some(InlineKind::JsonPath));
        assert_eq!(jpe.class(), LayoutClass::Varbytes);
        assert!(!jpe.comparable() && !jpe.custom_key());
        assert_eq!((jpe.category, jpe.preferred), (b'U', false));
        assert!(Arc::ptr_eq(&preloaded_named("jsonpath").unwrap().0, &jpe.0));
        assert!(ScalarType::from_name("jsonpath").is_none());
        assert_eq!(jpe.carrier(), ScalarType::CarrierVarbytes);
        let jpt = Type::of_entry(jpe);
        assert!(jpt.is_host() && jpt.is_jsonpath() && !jpt.is_json() && !jpt.equatable());
        assert!(!jpt.is_text_like() && !jpt.is_bytea() && !jpt.is_collatable());
        assert_eq!(Type::builtin_named("jsonpath"), Some(jpt));
        let jpsig = registry.sig_type("jsonpath").unwrap();
        assert_eq!(jpsig, SigType::of_entry(jpe));
        assert!(jpsig.scalarless_builtin().is_some_and(|e| e.is_jsonpath()));
        assert!(jpe.session_input.is_some() && jpe.cast_identity_bare);
        for e in [json_entry(), jsonb_entry()] {
            assert!(
                e.session_input.is_none() && !e.cast_identity_bare,
                "{}",
                e.name
            );
        }
        for e in [json_entry(), jsonb_entry(), jsonpath_entry()] {
            assert!(!e.select_literal_adapts(), "{}", e.name);
        }
        assert!(uuid_entry().select_literal_adapts() && bytea_entry().select_literal_adapts());
        assert_eq!(
            parse_host_in(jpe, "$.a", None).unwrap(),
            Value::JsonPath(r#"$."a""#.to_string())
        );
        let err = stored_host_value(jpe, vec![0xff]).unwrap_err();
        assert_eq!(err.code(), "XX001");
        assert_eq!(err.message(), "non-UTF-8 jsonpath value");
        for body in ["$[".to_string(), format!("${}", " + 1".repeat(257))] {
            let err = stored_host_value(jpe, body.into_bytes()).unwrap_err();
            assert_eq!(err.code(), "XX001");
            assert_eq!(err.message(), "invalid stored jsonpath value");
        }
        // A host may claim jsonb's class (§7 step 6c item 6d), and varbytes.
        assert!(crate::layout::class_info(LayoutClass::Jsonb).host);
        assert_eq!(
            crate::layout::host_class_of_code(jsonb_entry().layout.code),
            Some(LayoutClass::Jsonb)
        );
        assert_eq!(
            crate::layout::host_class_of_code(json_entry().layout.code),
            Some(LayoutClass::Varbytes)
        );
        // json's input is json_in: well-formedness checked, the text kept verbatim (json.md §4).
        let out = json_entry().string_output.as_ref().unwrap();
        for text in [r#" {"b":1, "a" : [1, 2.50], "b": 2} "#, r#""\u0000""#, "[]"] {
            let v = parse_host(json_entry(), text).unwrap();
            match &v {
                Value::Json(x) => assert_eq!(x, text, "json input {text:?}"),
                v => panic!("json input {text:?}: {v:?}"),
            }
            assert_eq!(v.render(), text, "json input {text:?}");
            assert_eq!(out(text), text, "json output {text:?}");
            assert_eq!(v.host_type_name(), None, "json input {text:?}");
        }
        let err = parse_host(json_entry(), "{bad").unwrap_err();
        assert_eq!(err.code(), "22P02");
        assert_eq!(err.message(), "invalid input syntax for type json");
        assert_eq!(err.detail(), Some(r#"Token "bad" is invalid."#));
        // jsonb's input is jsonb_in (the canonicalized node tree), its output jsonb_out (json.md
        // §2, §6.2).
        let out = jsonb_entry().jsonb_output.as_ref().unwrap();
        for (text, want) in [
            (
                r#" {"b":1, "a" : [1, 2.50], "b": 2} "#,
                r#"{"a": [1, 2.50], "b": 2}"#,
            ),
            (r#""s""#, r#""s""#),
            ("[]", "[]"),
        ] {
            let v = parse_host(jsonb_entry(), text).unwrap();
            match &v {
                Value::Jsonb(n) => assert_eq!(out(n), want, "jsonb input {text:?}"),
                v => panic!("jsonb input {text:?}: {v:?}"),
            }
            assert_eq!(v.render(), want, "jsonb input {text:?}");
            assert_eq!(v.host_type_name(), None, "jsonb input {text:?}");
        }
        let err = parse_host(jsonb_entry(), "{bad").unwrap_err();
        assert_eq!(err.code(), "22P02");
        assert_eq!(err.message(), "invalid input syntax for type json");
        let err = parse_host(jsonb_entry(), r#""\u0000""#).unwrap_err();
        assert_eq!(err.code(), "22P05");
        // Both inputs gate the nesting depth (json.md §6.4): 256 levels pass, 257 are 54001.
        for e in [json_entry(), jsonb_entry()] {
            let nested = |d: usize| format!("{}{}", "[".repeat(d), "]".repeat(d));
            assert!(
                parse_host(e, &nested(256)).is_ok(),
                "{} at depth 256",
                e.name
            );
            let err = parse_host(e, &nested(257)).unwrap_err();
            assert_eq!(err.code(), "54001", "{} at depth 257", e.name);
        }
        // jsonpath's input is the compiler (jsonpath_in), its output the canonical text
        // (jsonpath.md §2).
        let out = jsonpath_entry().string_output.as_ref().unwrap();
        for (text, want) in [
            ("$.a", r#"$."a""#),
            ("lax $.a[*]", r#"$."a"[*]"#),
            ("strict $", "strict $"),
        ] {
            let v = parse_host(jsonpath_entry(), text).unwrap();
            match &v {
                Value::JsonPath(x) => assert_eq!(out(x), want, "jsonpath input {text:?}"),
                v => panic!("jsonpath input {text:?}: {v:?}"),
            }
            assert_eq!(v.render(), want, "jsonpath input {text:?}");
            assert_eq!(v.host_type_name(), None, "jsonpath input {text:?}");
        }
        let err = parse_host(jsonpath_entry(), "$.a ? (").unwrap_err();
        assert_eq!(err.code(), "42601");
        assert_eq!(err.message(), "invalid jsonpath: unexpected end of input");
        let err = parse_host(jsonpath_entry(), "").unwrap_err();
        assert_eq!(err.code(), "22P02");
        assert_eq!(
            err.message(),
            r#"invalid input syntax for type jsonpath: """#
        );
        // json is never jsonb, text or bytea, nor jsonpath json, though json, jsonpath, text and
        // bytea share a class; only bytea is held as a body.
        let entry = |n: &str| {
            preloaded_named(n)
                .or_else(|| ScalarType::from_name(n).and_then(preloaded_of_scalar))
                .unwrap_or_else(|| panic!("{n} has no entry"))
        };
        for (a, b) in [
            ("json", "jsonb"),
            ("json", "text"),
            ("json", "bytea"),
            ("json", "jsonpath"),
            ("jsonpath", "text"),
        ] {
            assert_ne!(Type::builtin_named(a), Type::builtin_named(b), "{a} {b}");
            assert_ne!(
                registry.sig_type(a).unwrap(),
                registry.sig_type(b).unwrap(),
                "{a} {b}"
            );
            assert!(!Arc::ptr_eq(&entry(a).0, &entry(b).0), "{a} {b}");
        }
        // After 7j every built-in scalar is a preloaded type, each its own entry held inline; only
        // uuid and bytea, which have no scalar member, are held as bodies.
        for s in ScalarType::all() {
            let e = preloaded_of_scalar(s).unwrap_or_else(|| panic!("{s:?} has no entry"));
            assert_eq!(e.family_scalar(), Some(s), "{s:?}");
            assert_eq!(e.name, s.canonical_name(), "{s:?}");
            assert_eq!(e.inline_scalar(), Some(s), "{s:?}");
            assert_eq!(e.comparable(), s.has_equality(), "{s:?}");
        }
    }

    /// Every built-in type names its own codec, and its process-wide entry takes the codec's class
    /// (builtin-registration.md §3.6 item 1). Mirrors impl/go TestEngineCodecsBound.
    #[test]
    fn builtin_types_name_their_codecs() {
        for t in builtin_types() {
            let c = t
                .codec
                .as_deref()
                .and_then(crate::engine_codec::engine_codec_named)
                .unwrap_or_else(|| panic!("built-in type {} names no codec", t.name));
            assert_eq!(
                c.row.builtin, t.name,
                "codec {} is not {}'s",
                c.row.name, t.name
            );
            let e = t.interned.as_ref().expect("a process-wide entry");
            assert!(e.name == t.name && e.preloaded() && e.component_id.is_empty());
            assert_eq!((c.row.class, usize::from(c.row.param)), (t.class, t.width));
            assert_eq!(e.class(), c.row.class, "{}", t.name);
            // A built-in with no scalar member (uuid, bytea) is found by its name alone
            // (builtin-registration.md §3.6 item 5).
            let found = match ScalarType::from_name(&t.name) {
                Some(s) => preloaded_of_scalar(s).unwrap(),
                None => scalarless_builtin_named(&t.name).unwrap(),
            };
            assert!(Arc::ptr_eq(&found.0, &e.0), "{}", t.name);
        }
    }

    /// register_builtins registers the role types first, then the others, each in scalars.toml
    /// order, and every builder (and every Environment it builds) holds the same process-wide
    /// entries, apart from the host types the name lookups search. Mirrors impl/go
    /// TestBuiltinTypesRegisteredRoleFirst.
    #[test]
    fn builtin_types_registered_role_first() {
        let (r1, r2) = (
            crate::extension::ExtensionRegistry::with_builtins(),
            crate::extension::ExtensionRegistry::with_builtins(),
        );
        assert_eq!(r1.hosts.builtins.len(), builtin_types().len());
        assert!(r1.hosts.types.is_empty());
        let names: Vec<&str> = r1.hosts.builtins.iter().map(|e| e.name.as_str()).collect();
        assert_eq!(
            names,
            [
                "i16",
                "i32",
                "i64",
                "boolean",
                "text",
                "bpchar",
                "decimal",
                "f32",
                "f64",
                "bytea",
                "uuid",
                "timestamp",
                "timestamptz",
                "interval",
                "date",
                "time",
                "json",
                "jsonb",
                "jsonpath",
            ]
        );
        for (a, b) in r1.hosts.builtins.iter().zip(r2.hosts.builtins.iter()) {
            assert!(
                Arc::ptr_eq(&a.0, &b.0),
                "built-in {} is not one entry",
                a.name
            );
        }
        let env = crate::Environment::builder().build();
        let again = env.to_builder().build();
        for e in [&env, &again] {
            let hosts = &e.functions().hosts;
            assert!(hosts.types.is_empty());
            assert!(
                hosts
                    .builtins
                    .iter()
                    .zip(r1.hosts.builtins.iter())
                    .all(|(a, b)| Arc::ptr_eq(&a.0, &b.0))
                    && hosts.builtins.len() == r1.hosts.builtins.len()
            );
        }
        assert!(Arc::ptr_eq(
            &env.functions().hosts.builtins,
            &again.functions().hosts.builtins
        ));
    }

    /// A host type naming a codec: an unknown one is 42883, one not offered 0A000; a built-in's
    /// name is 42710 and the reserved component 22023 for a host; a GiST opclass on a built-in is
    /// 42501. Mirrors impl/go TestHostCodecTypeRegistration.
    #[test]
    fn host_codec_type_registration() {
        let mut r = crate::extension::ExtensionRegistry::with_builtins();
        let code = |res: Result<()>| res.unwrap_err().code().to_string();
        let mut reg = |t: HostType| code(r.hosts.register_type(t));
        assert_eq!(
            reg(HostType::new_codec("nodate", "test/x", "nope_io")),
            "42883"
        );
        assert_eq!(
            reg(HostType::new_codec("mytext", "test/x", "text_io")),
            "0A000"
        );
        assert_eq!(
            reg(HostType::new_codec("myjson", "test/x", "json_io")),
            "0A000"
        );
        assert_eq!(
            reg(HostType::new_codec("date", "test/x", "date_io")),
            "42710"
        );
        assert_eq!(
            reg(HostType::new_codec("jsonb", "test/x", "bytea_io")),
            "42710"
        );
        assert_eq!(reg(HostType::new_codec("isodate", "", "date_io")), "22023");
        let op = HostGistOpclass {
            predicate_bounds: Vec::new(),
            ordering: Vec::new(),
            component_id: String::new(),
            version: 0,
            name: "u".into(),
            operators: Vec::new(),
            leaf_key: None,
            union: None,
            canonical_union: false,
            consistent: None,
        };
        assert_eq!(code(r.register_gist_opclass("uuid", op, false)), "42501");
        r.hosts
            .register_type(HostType::new_codec("isodate", "test/x", "date_io"))
            .unwrap();
        let e = r.hosts.host_type("isodate").unwrap();
        assert_eq!(e.class(), LayoutClass::Int32);
        assert!(!e.preloaded() && e.component_id == "test/x");
        let v = (e.int_input.as_ref().unwrap())("2024-02-29").unwrap();
        assert_eq!((e.int_output.as_ref().unwrap())(v), "2024-02-29");
        let iso = HostType::new_codec("isodate", "test/x", "date_io");
        assert_eq!(iso.handle().int_value(0).as_host_int(), Some(0));
        r.hosts
            .register_type(HostType::new_codec("rawbytes", "test/x", "bytea_io"))
            .unwrap();
        let e = r.hosts.host_type("rawbytes").unwrap();
        assert_eq!(e.class(), LayoutClass::Varbytes);
        let body = (e.input.as_ref().unwrap())("\\x0aff").unwrap();
        assert_eq!(body, [0x0a, 0xff]);
        assert_eq!((e.output.as_ref().unwrap())(&body), "\\x0aff");
    }
}

impl std::fmt::Debug for HostGistPredicate {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostGistPredicate")
            .field("name", &self.name)
            .finish_non_exhaustive()
    }
}

impl std::fmt::Debug for HostGistOrder {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostGistOrder")
            .field("symbol", &self.symbol)
            .finish_non_exhaustive()
    }
}

impl std::fmt::Debug for HostGistOpclass {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostGistOpclass")
            .field("name", &self.name)
            .finish_non_exhaustive()
    }
}

impl std::fmt::Debug for HostGinOpclass {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("HostGinOpclass")
            .field("name", &self.name)
            .finish_non_exhaustive()
    }
}
