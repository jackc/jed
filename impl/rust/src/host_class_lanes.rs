//! Host types of the float32, float64, decimal, interval and jsonb layout classes
//! (spec/design/builtin-registration.md §7 step 6c item 6d, decision C1; host-types.md §2.1;
//! mirrors impl/go host_class_lanes.go). A type of one of these classes is stored, keyed, compared,
//! hashed, metered and analyzed exactly as the built-in type of its class is (`f32`, `f64`,
//! `decimal`, `interval`, `jsonb`), and its input, output and kernels see the class's lane value: an
//! `f64` (a float32-class value rounds to binary32 where it enters), a [`Decimal`], an [`Interval`]
//! or a [`JsonNode`]. It is never the built-in type of its class: it takes no part in that type's
//! functions, operators, casts or literal rules.
//!
//! Inside the engine a value of these classes is a [`Value::Host`] whose representation holds its
//! class's built-in value (its carrier, [`HostRepr::carried`]): a float or an interval inline, a
//! decimal or a jsonb tree boxed. Every byte rule — the codec, the key, comparison, hashing,
//! statistics — reads the carrier exactly as it reads the built-in type's.

use std::sync::Arc;

use crate::decimal::Decimal;
use crate::error::{EngineError, Result};
use crate::host_type::{
    HostEntry, HostRepr, HostType, HostTypeEntry, HostTypeHandle, HostTypmod, HostTypmodApplyFn,
    HostValue,
};
use crate::interval::Interval;
use crate::json::JsonNode;
use crate::layout_gen::LayoutClass;
use crate::sqlstate::SqlState;
use crate::value::Value;

/// The layout class of a float host type: the width its values are stored in
/// (spec/design/host-types.md §2.1).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum HostFloatClass {
    /// IEEE 754 binary64 values in eight bytes, as `f64`'s.
    Float64,
    /// IEEE 754 binary32 values in four bytes, as `f32`'s: a value rounds to the nearest binary32
    /// where it enters the engine.
    Float32,
}

/// A carried class's input over its class's built-in carrier value ([`Value::Float64`] or
/// [`Value::Float32`], [`Value::Decimal`], [`Value::Interval`], [`Value::Jsonb`]).
pub(crate) type ClassInput = Arc<dyn Fn(&str) -> Result<Value> + Send + Sync>;

/// A carried class's output over its class's built-in carrier value.
pub(crate) type ClassOutput = Arc<dyn Fn(&Value) -> String + Send + Sync>;

/// A carried class's `typmod_apply` over its class's built-in carrier value.
pub(crate) type ClassTypmodApply = Arc<dyn Fn(Value, i32, bool) -> Result<Value> + Send + Sync>;

/// A carried class's codec typmod input (interval_io's: text read under the precision).
pub(crate) type ClassTypmodInput = Arc<dyn Fn(&str, i32) -> Result<Value> + Send + Sync>;

/// An integer-class type's stored-range check ([`HostType::with_stored_range`], A-3).
pub(crate) type HostStoredRange = Arc<dyn Fn(i64) -> bool + Send + Sync>;

/// The lane a carried class's typmod is registered in.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum ClassLane {
    Float,
    Decimal,
    Interval,
    Jsonb,
}

impl ClassLane {
    /// The lane's name, as [`lane_of_class`] names a class's.
    fn name(self) -> &'static str {
        match self {
            ClassLane::Float => "float",
            ClassLane::Decimal => "decimal",
            ClassLane::Interval => "interval",
            ClassLane::Jsonb => "jsonb",
        }
    }
}

/// A host type of a carried class with no callbacks yet.
fn carried_type(name: String, component_id: String, class: LayoutClass) -> HostType {
    HostType {
        name,
        component_id,
        version: 0,
        class,
        width: 0,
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
        codec: None,
        builtin: None,
        interned: None,
        class_input: None,
        class_output: None,
        stored_range: None,
    }
}

/// The built-in value of a float class holding `f`: an `f32` of `f` rounded to binary32 when `f32`,
/// else an `f64`.
fn float_carrier(f: f64, f32: bool) -> Value {
    if f32 {
        Value::Float32(f as f32)
    } else {
        Value::Float64(f)
    }
}

/// A float carrier's value, widened.
fn carrier_f64(c: &Value) -> f64 {
    match c {
        Value::Float32(f) => f64::from(*f),
        Value::Float64(f) => *f,
        _ => 0.0,
    }
}

impl HostType {
    /// A host type whose values are floats of the given class (builtin-registration.md §7 step 6c
    /// item 6d; spec/design/host-types.md §2.1). Its values are stored, keyed, indexed and compared
    /// as `f64` (or `f32`) values are — PostgreSQL's total order, `-0` equal to `+0`, one NaN, above
    /// every other value — but it is not `f64`: no arithmetic, function or cast of `f64` applies to
    /// it. Build values with [`HostTypeHandle::float_value`] or [`Value::host_float`] and read them
    /// with [`Value::as_host_float`].
    pub fn new_float(
        name: impl Into<String>,
        component_id: impl Into<String>,
        class: HostFloatClass,
        input: impl Fn(&str) -> Result<f64> + Send + Sync + 'static,
        output: impl Fn(f64) -> String + Send + Sync + 'static,
    ) -> Self {
        let f32 = class == HostFloatClass::Float32;
        let lc = if f32 {
            LayoutClass::Float32
        } else {
            LayoutClass::Float64
        };
        let mut t = carried_type(name.into(), component_id.into(), lc);
        t.class_input = Some(Arc::new(move |text: &str| {
            Ok(float_carrier(input(text)?, f32))
        }));
        t.class_output = Some(Arc::new(move |c: &Value| output(carrier_f64(c))));
        t
    }

    /// A host type whose values are decimals (the decimal class): stored, keyed, indexed and
    /// compared as `decimal` values are (`1.5` equals `1.50`), but not `decimal`. A value beyond the
    /// decimal class's limits is `22003`. Build values with [`HostTypeHandle::decimal_value`] or
    /// [`Value::host_decimal`] and read them with [`Value::as_host_decimal`].
    pub fn new_decimal(
        name: impl Into<String>,
        component_id: impl Into<String>,
        input: impl Fn(&str) -> Result<Decimal> + Send + Sync + 'static,
        output: impl Fn(&Decimal) -> String + Send + Sync + 'static,
    ) -> Self {
        let mut t = carried_type(name.into(), component_id.into(), LayoutClass::Decimal);
        t.class_input = Some(Arc::new(move |text: &str| Ok(Value::Decimal(input(text)?))));
        t.class_output = Some(Arc::new(move |c: &Value| match c {
            Value::Decimal(d) => output(d),
            _ => String::new(),
        }));
        t
    }

    /// A host type whose values are intervals (the interval class): stored, keyed, indexed and
    /// compared as `interval` values are (`'1 day'` equals `'24 hours'`), but not `interval`. Build
    /// values with [`HostTypeHandle::interval_value`] or [`Value::host_interval`] and read them with
    /// [`Value::as_host_interval`].
    pub fn new_interval(
        name: impl Into<String>,
        component_id: impl Into<String>,
        input: impl Fn(&str) -> Result<Interval> + Send + Sync + 'static,
        output: impl Fn(&Interval) -> String + Send + Sync + 'static,
    ) -> Self {
        let mut t = carried_type(name.into(), component_id.into(), LayoutClass::Interval);
        t.class_input = Some(Arc::new(move |text: &str| {
            Ok(Value::Interval(input(text)?))
        }));
        t.class_output = Some(Arc::new(move |c: &Value| match c {
            Value::Interval(iv) => output(iv),
            _ => String::new(),
        }));
        t
    }

    /// A host type whose values are jsonb documents (the jsonb class): stored and compared as
    /// `jsonb` values are, but not `jsonb` — no `jsonb` operator, function or cast applies to it, and
    /// it is not a key (SQLSTATE `0A000`, as `jsonb` is not) nor a GIN column. Its input should
    /// return a canonical tree (object keys sorted and unique), as `jsonb_in` does. Build values
    /// with [`HostTypeHandle::jsonb_value`] or [`Value::host_jsonb`] and read them with
    /// [`Value::as_host_jsonb`].
    pub fn new_jsonb(
        name: impl Into<String>,
        component_id: impl Into<String>,
        input: impl Fn(&str) -> Result<JsonNode> + Send + Sync + 'static,
        output: impl Fn(&JsonNode) -> String + Send + Sync + 'static,
    ) -> Self {
        let mut t = carried_type(name.into(), component_id.into(), LayoutClass::Jsonb);
        t.class_input = Some(Arc::new(move |text: &str| Ok(Value::Jsonb(input(text)?))));
        t.class_output = Some(Arc::new(move |c: &Value| match c {
            Value::Jsonb(n) => output(n),
            _ => String::new(),
        }));
        t
    }

    /// The type modifier of a carried class, its apply over the class's carrier.
    fn with_class_typmod(
        mut self,
        input: impl Fn(&[i64]) -> Result<i32> + Send + Sync + 'static,
        output: impl Fn(i32) -> String + Send + Sync + 'static,
        lane: ClassLane,
        apply: ClassTypmodApply,
    ) -> Self {
        self.typmod = Some(HostTypmod {
            input: crate::host_type::HostTypmodReader::Integer(Arc::new(input)),
            output: Arc::new(output),
            apply: HostTypmodApplyFn::Class(lane, apply),
        });
        self
    }

    /// [`HostType::with_typmod`] for a float-class type, whose `apply` takes and returns the value.
    /// Registration rejects it on another class (SQLSTATE `22023`).
    pub fn with_float_typmod(
        self,
        input: impl Fn(&[i64]) -> Result<i32> + Send + Sync + 'static,
        output: impl Fn(i32) -> String + Send + Sync + 'static,
        apply: impl Fn(f64, i32, bool) -> Result<f64> + Send + Sync + 'static,
    ) -> Self {
        let f32 = self.class == LayoutClass::Float32;
        let apply: ClassTypmodApply = Arc::new(move |c: Value, tm, explicit| {
            Ok(float_carrier(apply(carrier_f64(&c), tm, explicit)?, f32))
        });
        self.with_class_typmod(input, output, ClassLane::Float, apply)
    }

    /// [`HostType::with_typmod`] for a decimal-class type. Registration rejects it on another
    /// class (SQLSTATE `22023`).
    pub fn with_decimal_typmod(
        self,
        input: impl Fn(&[i64]) -> Result<i32> + Send + Sync + 'static,
        output: impl Fn(i32) -> String + Send + Sync + 'static,
        apply: impl Fn(Decimal, i32, bool) -> Result<Decimal> + Send + Sync + 'static,
    ) -> Self {
        let apply: ClassTypmodApply = Arc::new(move |c: Value, tm, explicit| match c {
            Value::Decimal(d) => Ok(Value::Decimal(apply(d, tm, explicit)?)),
            c => Ok(c),
        });
        self.with_class_typmod(input, output, ClassLane::Decimal, apply)
    }

    /// [`HostType::with_typmod`] for an interval-class type. Registration rejects it on another
    /// class (SQLSTATE `22023`).
    pub fn with_interval_typmod(
        self,
        input: impl Fn(&[i64]) -> Result<i32> + Send + Sync + 'static,
        output: impl Fn(i32) -> String + Send + Sync + 'static,
        apply: impl Fn(Interval, i32, bool) -> Result<Interval> + Send + Sync + 'static,
    ) -> Self {
        let apply: ClassTypmodApply = Arc::new(move |c: Value, tm, explicit| match c {
            Value::Interval(iv) => Ok(Value::Interval(apply(iv, tm, explicit)?)),
            c => Ok(c),
        });
        self.with_class_typmod(input, output, ClassLane::Interval, apply)
    }

    /// [`HostType::with_typmod`] for a jsonb-class type. Registration rejects it on another class
    /// (SQLSTATE `22023`).
    pub fn with_jsonb_typmod(
        self,
        input: impl Fn(&[i64]) -> Result<i32> + Send + Sync + 'static,
        output: impl Fn(i32) -> String + Send + Sync + 'static,
        apply: impl Fn(JsonNode, i32, bool) -> Result<JsonNode> + Send + Sync + 'static,
    ) -> Self {
        let apply: ClassTypmodApply = Arc::new(move |c: Value, tm, explicit| match c {
            Value::Jsonb(n) => Ok(Value::Jsonb(apply(n, tm, explicit)?)),
            c => Ok(c),
        });
        self.with_class_typmod(input, output, ClassLane::Jsonb, apply)
    }

    /// Give an integer-class type a stored-range check (builtin-registration.md §7 step 6c item 6d,
    /// A-3), as `time`'s 0 … 24:00:00 is `time_io`'s: a value decoded from storage that `valid`
    /// rejects is SQLSTATE `XX001` (a corrupt file), never a value. It must be a pure function of
    /// the value and accept every value the type's input and kernels produce. Registration rejects
    /// it on another class, and beside a codec that brings its own (SQLSTATE `22023`).
    pub fn with_stored_range(
        mut self,
        valid: impl Fn(i64) -> bool + Send + Sync + 'static,
    ) -> Self {
        self.stored_range = Some(Arc::new(valid));
        self
    }

    /// `register_type`'s check of a float, decimal, interval or jsonb class type (§7 step 6c item
    /// 6d): no form a carried class does not take — a session or typmod-aware input, or a class rule
    /// (the class rule stays the integer and bytes lanes') — each SQLSTATE `22023`.
    pub(crate) fn check_class_lanes(&self) -> Result<()> {
        let c = crate::layout::class_info(self.class).name;
        let err = |what: String| {
            Err(EngineError::new(
                SqlState::InvalidParameterValue,
                format!("host type {}: {what}", self.name),
            ))
        };
        if self.session_read.is_some() {
            return err(format!("a {c} class takes no session input"));
        }
        if self.typmod_read.is_some() {
            return err(format!("a {c} class takes no typmod input"));
        }
        if self.class_rule.is_some() {
            return err("a class rule needs an integer or bytes class".to_string());
        }
        Ok(())
    }
}

impl HostTypeHandle {
    /// A value of this float-class type (builtin-registration.md §7 step 6c item 6d). It resolves
    /// nothing per call and allocates nothing; a float32-class value rounds to binary32 where the
    /// engine receives it.
    pub fn float_value(&self, f: f64) -> Value {
        host_repr_value(&self.entry, HostRepr::F64(f))
    }

    /// A value of this decimal-class type. It resolves nothing per call; a value beyond the decimal
    /// class's limits is `22003` where the engine receives it.
    pub fn decimal_value(&self, d: Decimal) -> Value {
        host_repr_value(&self.entry, HostRepr::Boxed(Box::new(Value::Decimal(d))))
    }

    /// A value of this interval-class type. It resolves nothing per call and allocates nothing.
    pub fn interval_value(&self, iv: Interval) -> Value {
        host_repr_value(&self.entry, HostRepr::Interval(iv))
    }

    /// A value of this jsonb-class type from a canonical tree (object keys sorted and unique, as
    /// `jsonb_in` returns one). It resolves nothing per call.
    pub fn jsonb_value(&self, n: JsonNode) -> Value {
        host_repr_value(&self.entry, HostRepr::Boxed(Box::new(Value::Jsonb(n))))
    }
}

impl Value {
    /// A value of the float-class host type named `type_name` (builtin-registration.md §7 step 6c
    /// item 6d), to return from a host function or bind as a parameter.
    pub fn host_float(type_name: &str, f: f64) -> Value {
        host_repr_value(
            &crate::host_type::name_only_entry(type_name),
            HostRepr::F64(f),
        )
    }

    /// A value of the decimal-class host type named `type_name`.
    pub fn host_decimal(type_name: &str, d: Decimal) -> Value {
        host_repr_value(
            &crate::host_type::name_only_entry(type_name),
            HostRepr::Boxed(Box::new(Value::Decimal(d))),
        )
    }

    /// A value of the interval-class host type named `type_name`.
    pub fn host_interval(type_name: &str, iv: Interval) -> Value {
        host_repr_value(
            &crate::host_type::name_only_entry(type_name),
            HostRepr::Interval(iv),
        )
    }

    /// A value of the jsonb-class host type named `type_name`, from a canonical tree.
    pub fn host_jsonb(type_name: &str, n: JsonNode) -> Value {
        host_repr_value(
            &crate::host_type::name_only_entry(type_name),
            HostRepr::Boxed(Box::new(Value::Jsonb(n))),
        )
    }

    /// The value of a float-class host value, widened (`None` for any other value, an `f64`
    /// included).
    pub fn as_host_float(&self) -> Option<f64> {
        match self {
            Value::Host(h) => h.as_float(),
            _ => None,
        }
    }

    /// The value of a decimal-class host value (`None` for any other value, a `decimal` included).
    pub fn as_host_decimal(&self) -> Option<&Decimal> {
        match self {
            Value::Host(h) => h.as_decimal(),
            _ => None,
        }
    }

    /// The value of an interval-class host value (`None` for any other value).
    pub fn as_host_interval(&self) -> Option<Interval> {
        match self {
            Value::Host(h) => h.as_interval(),
            _ => None,
        }
    }

    /// The value of a jsonb-class host value (`None` for any other value).
    pub fn as_host_jsonb(&self) -> Option<&JsonNode> {
        match self {
            Value::Host(h) => h.as_jsonb(),
            _ => None,
        }
    }
}

/// A host value of entry `e` in form `repr`.
fn host_repr_value(e: &HostEntry, repr: HostRepr) -> Value {
    Value::Host(HostValue {
        ty: e.clone(),
        repr,
    })
}

/// Whether layout class `c`'s host values are held in its class's built-in form
/// ([`HostRepr::carried`]): the float32, float64, decimal, interval and jsonb classes.
#[inline]
pub(crate) fn carried_class(c: LayoutClass) -> bool {
    matches!(
        c,
        LayoutClass::Float32
            | LayoutClass::Float64
            | LayoutClass::Decimal
            | LayoutClass::Interval
            | LayoutClass::Jsonb
    )
}

impl HostTypeEntry {
    /// Whether this is a host type of a float, decimal, interval or jsonb class whose values are
    /// [`Value::Host`] carrying its class's built-in value: every one but a built-in's own entry,
    /// whose values keep their inline kind.
    #[inline]
    pub(crate) fn carries_class(&self) -> bool {
        !self.is_preloaded && self.value_kind.is_none() && carried_class(self.class())
    }
}

/// The value of host type `e` (of a float, decimal, interval or jsonb class) whose carrier is `c`,
/// the built-in value of `e`'s class; NULL (and any value of another kind) stays as it is. It
/// takes `c`'s payload without a copy.
pub(crate) fn host_class_value_of(e: &HostEntry, c: Value) -> Value {
    let repr = match c {
        Value::Float32(f) => HostRepr::F32(f),
        Value::Float64(f) => HostRepr::F64(f),
        Value::Interval(iv) => HostRepr::Interval(iv),
        c @ (Value::Decimal(_) | Value::Jsonb(_)) => HostRepr::Boxed(Box::new(c)),
        other => return other,
    };
    host_repr_value(e, repr)
}

/// Whether a value built in form `r` is a value of class `c`'s form (host-types.md §2.1): a float
/// of a float class, an interval of the interval class, a decimal of the decimal class, a jsonb
/// tree of the jsonb class.
pub(crate) fn repr_fits_class(r: &HostRepr, c: LayoutClass) -> bool {
    match r {
        HostRepr::F32(_) | HostRepr::F64(_) => {
            matches!(c, LayoutClass::Float32 | LayoutClass::Float64)
        }
        HostRepr::Interval(_) => c == LayoutClass::Interval,
        HostRepr::Boxed(v) => matches!(
            (&**v, c),
            (Value::Decimal(_), LayoutClass::Decimal) | (Value::Jsonb(_), LayoutClass::Jsonb)
        ),
        _ => false,
    }
}

/// Re-form a carried value built for type `e` (its form already checked, [`repr_fits_class`]) into
/// `e`'s class: a float32 class rounds its float to binary32, and a decimal is checked against the
/// decimal class's limits (`22003`).
pub(crate) fn bind_carried(h: HostValue, e: &HostEntry) -> Result<Value> {
    let repr = match (h.repr, e.class()) {
        (HostRepr::F64(f), LayoutClass::Float32) => HostRepr::F32(f as f32),
        (HostRepr::F32(f), LayoutClass::Float64) => HostRepr::F64(f64::from(f)),
        (HostRepr::Boxed(v), LayoutClass::Decimal) => match *v {
            Value::Decimal(d) => HostRepr::Boxed(Box::new(Value::Decimal(d.check_cap()?))),
            v => HostRepr::Boxed(Box::new(v)),
        },
        (r, _) => r,
    };
    Ok(host_repr_value(e, repr))
}

/// The form a value of carried class `c` is built in (host-types.md §2.1): "a float", "a decimal",
/// "an interval", "a jsonb value".
pub(crate) fn class_form(c: LayoutClass) -> &'static str {
    match c {
        LayoutClass::Float32 | LayoutClass::Float64 => "a float",
        LayoutClass::Decimal => "a decimal",
        LayoutClass::Interval => "an interval",
        _ => "a jsonb value",
    }
}

/// The lane a type of class `c` registers its typmod in: "int", "bool", "bytes", or a carried
/// class's ("float", "decimal", "interval", "jsonb").
pub(crate) fn lane_of_class(c: LayoutClass) -> &'static str {
    match c {
        LayoutClass::Bool => "bool",
        LayoutClass::Float32 | LayoutClass::Float64 => "float",
        LayoutClass::Decimal => "decimal",
        LayoutClass::Interval => "interval",
        LayoutClass::Jsonb => "jsonb",
        c if crate::layout::class_info(c).integer => "int",
        _ => "bytes",
    }
}

/// The lane a typmod's apply was registered in.
pub(crate) fn lane_of_apply(a: &HostTypmodApplyFn) -> &'static str {
    match a {
        HostTypmodApplyFn::Bytes(_) => "bytes",
        HostTypmodApplyFn::Int(_) => "int",
        HostTypmodApplyFn::Class(lane, _) => lane.name(),
    }
}

/// `register_type`'s `22023` for a typmod registered in another lane's form than its class's: the
/// class's lane and the builder it takes its typmod with.
pub(crate) fn wrong_lane_typmod(name: &str, lane: &str) -> EngineError {
    let (phrase, form) = match lane {
        "int" => ("an integer class", "with_int_typmod"),
        "float" => ("a float class", "with_float_typmod"),
        "decimal" => ("a decimal class", "with_decimal_typmod"),
        "interval" => ("an interval class", "with_interval_typmod"),
        "jsonb" => ("a jsonb class", "with_jsonb_typmod"),
        _ => ("a bytes class", "with_typmod"),
    };
    EngineError::new(
        SqlState::InvalidParameterValue,
        format!("host type {name}: {phrase} takes its typmod with {form}"),
    )
}

/// `typmod_apply` of a carried class's value `h` under typmod `tm` (host-types.md §2.5): the apply
/// over its class's built-in value, the result re-formed into `e`'s class ([`bind_carried`]).
pub(crate) fn apply_class_typmod(
    e: &HostEntry,
    apply: &ClassTypmodApply,
    h: &HostValue,
    tm: i32,
    explicit: bool,
) -> Result<Value> {
    let Some(c) = h.carried() else {
        // A value of another form was refused where it was bound (22000).
        return Ok(Value::Host(h.clone()));
    };
    let r = apply(c.into_owned(), tm, explicit)?;
    match host_class_value_of(e, r) {
        Value::Host(h) => bind_carried(h, e),
        v => Ok(v),
    }
}
