//! Typed statement parameters and streaming results.
use crate::api::Transaction;
use crate::decimal::Decimal;
use crate::error::{EngineError, Result, SqlState};
use crate::shared::{Database, Session};
use crate::value::Value;
use crate::{Interval, PreparedStatement};
use std::sync::Arc;

// ───────────────────────────── ToValue (native → Value) ─────────────────────────────

/// Convert a native Rust value into a bind parameter [`Value`] (rusqlite's `ToSql`). Implemented
/// for the integer/float primitives, `bool`, string and byte slices, [`Decimal`], `Option<T>` (the
/// nullable binder), and `Value`/`&Value` themselves (the identity, so a raw `&[Value]` is still a
/// [`Params`]).
pub trait ToValue {
    /// Produce the bind value. Fallible only for the lossy conversions (a `u64`/`usize` past
    /// `i64::MAX` is `22003`); the common cases never fail.
    fn to_value(&self) -> Result<Value>;
}

impl ToValue for Value {
    fn to_value(&self) -> Result<Value> {
        Ok(self.clone())
    }
}

impl ToValue for bool {
    fn to_value(&self) -> Result<Value> {
        Ok(Value::Bool(*self))
    }
}

/// Signed integers all widen losslessly into the engine's uniform `i64` representation.
macro_rules! to_value_signed {
    ($($t:ty),*) => {$(
        impl ToValue for $t {
            fn to_value(&self) -> Result<Value> {
                Ok(Value::Int(i64::from(*self)))
            }
        }
    )*};
}
to_value_signed!(i8, i16, i32, i64);

/// Small unsigned integers widen losslessly; `u64`/`usize` are range-checked against `i64::MAX`.
macro_rules! to_value_unsigned_small {
    ($($t:ty),*) => {$(
        impl ToValue for $t {
            fn to_value(&self) -> Result<Value> {
                Ok(Value::Int(i64::from(*self)))
            }
        }
    )*};
}
to_value_unsigned_small!(u8, u16, u32);

impl ToValue for u64 {
    fn to_value(&self) -> Result<Value> {
        i64::try_from(*self).map(Value::Int).map_err(|_| {
            EngineError::new(
                SqlState::NumericValueOutOfRange,
                "u64 value exceeds i64 range",
            )
        })
    }
}

impl ToValue for usize {
    fn to_value(&self) -> Result<Value> {
        i64::try_from(*self).map(Value::Int).map_err(|_| {
            EngineError::new(
                SqlState::NumericValueOutOfRange,
                "usize value exceeds i64 range",
            )
        })
    }
}

impl ToValue for f32 {
    fn to_value(&self) -> Result<Value> {
        Ok(Value::Float32(*self))
    }
}

impl ToValue for f64 {
    fn to_value(&self) -> Result<Value> {
        Ok(Value::Float64(*self))
    }
}

impl ToValue for str {
    fn to_value(&self) -> Result<Value> {
        Ok(Value::Text(self.to_string()))
    }
}

impl ToValue for String {
    fn to_value(&self) -> Result<Value> {
        Ok(Value::Text(self.clone()))
    }
}

impl ToValue for [u8] {
    fn to_value(&self) -> Result<Value> {
        Ok(Value::Bytea(self.to_vec()))
    }
}

impl ToValue for Vec<u8> {
    fn to_value(&self) -> Result<Value> {
        Ok(Value::Bytea(self.clone()))
    }
}

impl ToValue for Decimal {
    fn to_value(&self) -> Result<Value> {
        Ok(Value::Decimal(self.clone()))
    }
}

/// `Some(x)` binds `x`; `None` binds SQL NULL — the nullable binder (rusqlite's `Option` impl).
impl<T: ToValue> ToValue for Option<T> {
    fn to_value(&self) -> Result<Value> {
        match self {
            Some(v) => v.to_value(),
            None => Ok(Value::Null),
        }
    }
}

/// A list bound as one array parameter (`id = ANY($1)` — spec/design/api.md §5): `Array(vec![1, 2])`
/// binds the one-dimensional array of its converted elements. A newtype, because a bare `Vec<T>` is a
/// *set* of parameters and `Vec<u8>` binds as `bytea`.
#[derive(Clone, Debug, PartialEq)]
pub struct Array<T>(pub Vec<T>);

impl<T: ToValue> ToValue for Array<T> {
    fn to_value(&self) -> Result<Value> {
        let elements = self
            .0
            .iter()
            .map(ToValue::to_value)
            .collect::<Result<_>>()?;
        Ok(Value::Array(crate::value::ArrayVal::one_dim(elements)))
    }
}

// ───────────────────────────── Params (a set of binds) ─────────────────────────────

/// A set of bind parameters in positional order. Use `()`, a tuple (up to
/// twelve parameters), a vector, an array, or a borrowed slice of values.
pub trait Params {
    /// Lower the parameter set into the engine's `Vec<Value>` (the order is `$1, $2, …`).
    fn into_values(self) -> Result<Vec<Value>>;

    /// Borrow raw parameters directly where possible.
    fn with_values<R>(self, f: impl FnOnce(&[Value]) -> Result<R>) -> Result<R>
    where
        Self: Sized,
    {
        f(&self.into_values()?)
    }
}

/// `()` is the empty parameter set — the rusqlite spelling of "no binds".
impl Params for () {
    fn into_values(self) -> Result<Vec<Value>> {
        Ok(Vec::new())
    }
}

/// Heterogeneous tuple parameter sets, `(A,)` through 12-arity. Each element is a distinct
/// [`ToValue`] type, so `(1_i32, "ada", true)` lowers to `[Int, Text, Bool]` in `$1, $2, $3` order.
macro_rules! params_tuple {
    ($($name:ident $idx:tt),+) => {
        impl<$($name: ToValue),+> Params for ($($name,)+) {
            fn into_values(self) -> Result<Vec<Value>> {
                Ok(vec![$(self.$idx.to_value()?),+])
            }
        }
    };
}
params_tuple!(A 0);
params_tuple!(A 0, B 1);
params_tuple!(A 0, B 1, C 2);
params_tuple!(A 0, B 1, C 2, D 3);
params_tuple!(A 0, B 1, C 2, D 3, E 4);
params_tuple!(A 0, B 1, C 2, D 3, E 4, F 5);
params_tuple!(A 0, B 1, C 2, D 3, E 4, F 5, G 6);
params_tuple!(A 0, B 1, C 2, D 3, E 4, F 5, G 6, H 7);
params_tuple!(A 0, B 1, C 2, D 3, E 4, F 5, G 6, H 7, I 8);
params_tuple!(A 0, B 1, C 2, D 3, E 4, F 5, G 6, H 7, I 8, J 9);
params_tuple!(A 0, B 1, C 2, D 3, E 4, F 5, G 6, H 7, I 8, J 9, K 10);
params_tuple!(A 0, B 1, C 2, D 3, E 4, F 5, G 6, H 7, I 8, J 9, K 10, L 11);

impl<T: ToValue, const N: usize> Params for [T; N] {
    fn into_values(self) -> Result<Vec<Value>> {
        self.iter().map(ToValue::to_value).collect()
    }
}

impl<T: ToValue> Params for Vec<T> {
    fn into_values(self) -> Result<Vec<Value>> {
        self.iter().map(ToValue::to_value).collect()
    }
}

impl Params for &[Value] {
    fn into_values(self) -> Result<Vec<Value>> {
        Ok(self.to_vec())
    }
    fn with_values<R>(self, f: impl FnOnce(&[Value]) -> Result<R>) -> Result<R> {
        f(self)
    }
}
impl<const N: usize> Params for &[Value; N] {
    fn into_values(self) -> Result<Vec<Value>> {
        Ok(self.to_vec())
    }
    fn with_values<R>(self, f: impl FnOnce(&[Value]) -> Result<R>) -> Result<R> {
        f(self)
    }
}
impl Params for &Vec<Value> {
    fn into_values(self) -> Result<Vec<Value>> {
        Ok(self.clone())
    }
    fn with_values<R>(self, f: impl FnOnce(&[Value]) -> Result<R>) -> Result<R> {
        f(self)
    }
}

/// Bind an iterator of native values, including a borrowed slice.
pub fn params_from_iter<I: IntoIterator<Item: ToValue>>(items: I) -> impl Params {
    struct IterParams<I>(I);
    impl<I: IntoIterator<Item: ToValue>> Params for IterParams<I> {
        fn into_values(self) -> Result<Vec<Value>> {
            self.0.into_iter().map(|v| v.to_value()).collect()
        }
    }
    IterParams(items)
}

impl<T: ?Sized + ToValue> ToValue for &T {
    fn to_value(&self) -> Result<Value> {
        T::to_value(self)
    }
}
impl<T: ?Sized + ToValue + ToOwned> ToValue for std::borrow::Cow<'_, T> {
    fn to_value(&self) -> Result<Value> {
        self.as_ref().to_value()
    }
}

// ───────────────────────────── FromValue (Value → native) ─────────────────────────────

/// Convert one column [`Value`] into a native Rust value (rusqlite's `FromSql`). A bare scalar `T`
/// rejects SQL NULL with `22004`; wrap it in `Option<T>` to accept NULL (`None`). A width-narrowing
/// integer read (`get::<i32>` of a value past `i32::MAX`) is `22003`; a family mismatch is `42804`.
pub trait FromValue: Sized {
    /// Read `v` as `Self`, or fail with the SQLSTATE above.
    fn from_value(v: &Value) -> Result<Self>;
}

fn mismatch(v: &Value, want: &str) -> EngineError {
    EngineError::new(
        SqlState::DatatypeMismatch,
        format!("cannot read {} as {want}", value_kind(v)),
    )
}

/// A short label for a [`Value`]'s kind, for `FromValue` error messages.
fn value_kind(v: &Value) -> &'static str {
    match v {
        Value::Null => "NULL",
        Value::Int(_) => "integer",
        Value::Bool(_) => "boolean",
        Value::Float32(_) => "f32",
        Value::Float64(_) => "f64",
        Value::Text(_) => "text",
        Value::Bpchar(_) => "bpchar",
        Value::Decimal(_) => "decimal",
        Value::Bytea(_) => "bytea",
        Value::Uuid(_) => "uuid",
        Value::Timestamp(_) => "timestamp",
        Value::Timestamptz(_) => "timestamptz",
        Value::Date(_) => "date",
        Value::Time(_) => "time",
        Value::Interval(_) => "interval",
        Value::Composite(_) => "composite",
        Value::Array(_) => "array",
        Value::Range(_) => "range",
        Value::Json(_) => "json",
        Value::Jsonb(_) => "jsonb",
        Value::JsonPath(_) => "jsonpath",
        Value::Enum(_) => "enum",
        Value::Host(_) => "host",
        Value::Unfetched(_) => "unfetched",
    }
}

fn want_int(v: &Value) -> Result<i64> {
    match v {
        Value::Int(n) => Ok(*n),
        Value::Null => Err(EngineError::new(
            SqlState::NullValueNotAllowed,
            "NULL read into a non-Option integer target (use Option<T>)",
        )),
        _ => Err(mismatch(v, "integer")),
    }
}

impl FromValue for i64 {
    fn from_value(v: &Value) -> Result<i64> {
        want_int(v)
    }
}

/// Narrowing integer reads range-check against the target width (`22003` on overflow).
macro_rules! from_value_narrow_int {
    ($($t:ty),*) => {$(
        impl FromValue for $t {
            fn from_value(v: &Value) -> Result<$t> {
                let n = want_int(v)?;
                <$t>::try_from(n).map_err(|_| {
                    EngineError::new(
                        SqlState::NumericValueOutOfRange,
                        format!("integer {n} out of range for {}", stringify!($t)),
                    )
                })
            }
        }
    )*};
}
from_value_narrow_int!(i8, i16, i32, u8, u16, u32, u64, usize);

impl FromValue for bool {
    fn from_value(v: &Value) -> Result<bool> {
        match v {
            Value::Bool(b) => Ok(*b),
            Value::Null => Err(EngineError::new(
                SqlState::NullValueNotAllowed,
                "NULL read into a non-Option bool target (use Option<bool>)",
            )),
            _ => Err(mismatch(v, "bool")),
        }
    }
}

impl FromValue for String {
    fn from_value(v: &Value) -> Result<String> {
        match v {
            // A bpchar reads as its padded string (spec/design/bpchar.md §2).
            Value::Text(s) | Value::Bpchar(s) => Ok(s.clone()),
            // An enum reads as its label (spec/design/api.md §11.2).
            Value::Enum(e) => Ok(e.label.clone()),
            // A host value reads as its type's output (host-types.md §3).
            Value::Host(h) => Ok(h.output()),
            Value::Null => Err(EngineError::new(
                SqlState::NullValueNotAllowed,
                "NULL read into a non-Option String target (use Option<String>)",
            )),
            _ => Err(mismatch(v, "String")),
        }
    }
}

impl FromValue for f64 {
    fn from_value(v: &Value) -> Result<f64> {
        match v {
            Value::Float64(f) => Ok(*f),
            Value::Float32(f) => Ok(f64::from(*f)),
            Value::Int(n) => Ok(*n as f64),
            Value::Null => Err(EngineError::new(
                SqlState::NullValueNotAllowed,
                "NULL read into a non-Option f64 target (use Option<f64>)",
            )),
            _ => Err(mismatch(v, "f64")),
        }
    }
}

impl FromValue for f32 {
    fn from_value(v: &Value) -> Result<f32> {
        match v {
            Value::Float32(f) => Ok(*f),
            Value::Float64(f) => Ok(*f as f32),
            Value::Null => Err(EngineError::new(
                SqlState::NullValueNotAllowed,
                "NULL read into a non-Option f32 target (use Option<f32>)",
            )),
            _ => Err(mismatch(v, "f32")),
        }
    }
}

impl FromValue for Vec<u8> {
    fn from_value(v: &Value) -> Result<Vec<u8>> {
        match v {
            Value::Bytea(b) => Ok(b.clone()),
            Value::Uuid(u) => Ok(u.to_vec()),
            Value::Null => Err(EngineError::new(
                SqlState::NullValueNotAllowed,
                "NULL read into a non-Option Vec<u8> target (use Option<Vec<u8>>)",
            )),
            _ => Err(mismatch(v, "Vec<u8>")),
        }
    }
}

impl FromValue for Decimal {
    fn from_value(v: &Value) -> Result<Decimal> {
        match v {
            Value::Decimal(d) => Ok(d.clone()),
            Value::Null => Err(EngineError::new(
                SqlState::NullValueNotAllowed,
                "NULL read into a non-Option Decimal target (use Option<Decimal>)",
            )),
            _ => Err(mismatch(v, "Decimal")),
        }
    }
}

/// The full-fidelity escape hatch: read the column as the raw engine [`Value`] (never fails, NULL
/// included).
impl FromValue for Value {
    fn from_value(v: &Value) -> Result<Value> {
        Ok(v.clone())
    }
}

/// The nullable target: SQL NULL is `None`, anything else `Some(T::from_value(..))`. This is the
/// only way to read a column that may be NULL into a native type.
impl<T: FromValue> FromValue for Option<T> {
    fn from_value(v: &Value) -> Result<Option<T>> {
        match v {
            Value::Null => Ok(None),
            _ => Ok(Some(T::from_value(v)?)),
        }
    }
}

// ───────────────────────────── Row (one typed result row) ─────────────────────────────

impl ToValue for Interval {
    fn to_value(&self) -> Result<Value> {
        Ok(Value::Interval(*self))
    }
}
impl FromValue for Interval {
    fn from_value(v: &Value) -> Result<Self> {
        match v {
            Value::Interval(x) => Ok(*x),
            Value::Null => Err(EngineError::new(
                SqlState::NullValueNotAllowed,
                "use Option<T> for NULL",
            )),
            _ => Err(mismatch(v, "Interval")),
        }
    }
}
impl ToValue for [u8; 16] {
    fn to_value(&self) -> Result<Value> {
        Ok(Value::Uuid(*self))
    }
}
impl FromValue for [u8; 16] {
    fn from_value(v: &Value) -> Result<Self> {
        match v {
            Value::Uuid(x) => Ok(*x),
            Value::Null => Err(EngineError::new(
                SqlState::NullValueNotAllowed,
                "use Option<T> for NULL",
            )),
            _ => Err(mismatch(v, "Uuid")),
        }
    }
}

impl<T: FromValue> FromValue for Array<T> {
    fn from_value(v: &Value) -> Result<Self> {
        match v {
            Value::Array(a) if a.dims.is_empty() || (a.dims.len() == 1 && a.lbounds == [1]) => a
                .elements
                .iter()
                .map(T::from_value)
                .collect::<Result<_>>()
                .map(Array),
            Value::Null => Err(EngineError::new(
                SqlState::NullValueNotAllowed,
                "use Option<T> for NULL",
            )),
            _ => Err(mismatch(v, "one-dimensional array with lower bound 1")),
        }
    }
}

macro_rules! value_from {
    ($ty:ty, $variant:ident) => {
        impl From<$ty> for Value {
            fn from(v: $ty) -> Self {
                Self::$variant(v.into())
            }
        }
    };
}
value_from!(i8, Int);
value_from!(i16, Int);
value_from!(i32, Int);
value_from!(i64, Int);
value_from!(u8, Int);
value_from!(u16, Int);
value_from!(u32, Int);
value_from!(String, Text);
value_from!(&str, Text);
value_from!(f32, Float32);
value_from!(f64, Float64);
value_from!(bool, Bool);
value_from!(Vec<u8>, Bytea);
value_from!(&[u8], Bytea);
value_from!(Decimal, Decimal);
value_from!(Interval, Interval);
value_from!(crate::ArrayVal, Array);
value_from!(crate::RangeVal, Range);

value_from!([u8; 16], Uuid);

/// SQL text or a borrowed prepared statement.
pub trait Statement: sealed::Input {}
impl Statement for &str {}
impl Statement for &String {}
impl Statement for &PreparedStatement {}

mod sealed {
    use super::*;
    pub trait Input {
        fn statement(&self) -> StatementRef<'_>;
    }
    impl Input for &str {
        fn statement(&self) -> StatementRef<'_> {
            StatementRef::Sql(self)
        }
    }
    impl Input for &String {
        fn statement(&self) -> StatementRef<'_> {
            StatementRef::Sql(self)
        }
    }
    impl Input for &PreparedStatement {
        fn statement(&self) -> StatementRef<'_> {
            StatementRef::Prepared(self)
        }
    }
}

#[derive(Debug)]
pub enum StatementRef<'a> {
    Sql(&'a str),
    Prepared(&'a PreparedStatement),
}

/// A zero-based index or an exact output column name.
pub trait ColumnIndex {
    /// Resolve the index against the output names.
    fn index(self, names: &[String]) -> Result<usize>;
}
impl ColumnIndex for usize {
    fn index(self, _: &[String]) -> Result<usize> {
        Ok(self)
    }
}
impl ColumnIndex for &str {
    fn index(self, names: &[String]) -> Result<usize> {
        names.iter().position(|c| c == self).ok_or_else(|| {
            EngineError::new(
                SqlState::UndefinedColumn,
                format!("no column named {self:?}"),
            )
        })
    }
}
impl ColumnIndex for &String {
    fn index(self, names: &[String]) -> Result<usize> {
        self.as_str().index(names)
    }
}

/// One owned result row. Column names are shared across the result.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Row {
    pub(crate) names: Arc<[String]>,
    pub(crate) values: Vec<Value>,
}

impl Row {
    /// Read a column by zero-based index or name. Use `Option<T>` for nullable values.
    pub fn get<T: FromValue>(&self, column: impl ColumnIndex) -> Result<T> {
        T::from_value(self.value(column)?)
    }
    /// Borrow a raw column value. Missing columns report `42703`.
    pub fn value(&self, column: impl ColumnIndex) -> Result<&Value> {
        let idx = column.index(&self.names)?;
        self.values.get(idx).ok_or_else(|| {
            EngineError::new(
                SqlState::UndefinedColumn,
                format!(
                    "column index {idx} out of range (row has {} columns)",
                    self.values.len()
                ),
            )
        })
    }
    /// Take the raw values without copying.
    pub fn into_values(self) -> Vec<Value> {
        self.values
    }
    /// Output names in column order.
    pub fn column_names(&self) -> &[String] {
        &self.names
    }
}

impl std::ops::Deref for Row {
    type Target = [Value];
    fn deref(&self) -> &[Value] {
        &self.values
    }
}
impl IntoIterator for Row {
    type Item = Value;
    type IntoIter = std::vec::IntoIter<Value>;
    fn into_iter(self) -> Self::IntoIter {
        self.values.into_iter()
    }
}
impl<'a> IntoIterator for &'a Row {
    type Item = &'a Value;
    type IntoIter = std::slice::Iter<'a, Value>;
    fn into_iter(self) -> Self::IntoIter {
        self.values.iter()
    }
}

macro_rules! ergonomic_methods {
    ($($mutability:tt)?) => {
        /// Execute a statement to completion, discarding rows. Returns zero for
        /// statements without an affected-row count.
        pub fn execute(& $($mutability)? self, sql: impl Statement, params: impl Params) -> Result<u64> {
            crate::api::drain_affected(self.query(sql, params)?)
        }

        /// Collect mapped rows, charging each input row to query memory.
        /// Mapping stops on the first error. For streaming, iterate `query` directly.
        pub fn query_map<T>(& $($mutability)? self, sql: impl Statement, params: impl Params,
            mut f: impl FnMut(&Row) -> Result<T>) -> Result<Vec<T>> {
            let mut rows = self.query(sql, params)?;
            let mut out = Vec::new();
            while let Some(row) = rows.next() {
                let row = row?;
                rows.admit_collected(&row)?;
                out.push(f(&row)?);
            }
            Ok(out)
        }

        /// Map the first row, returning `None` if empty. Later rows are never pulled.
        pub fn query_row<T>(& $($mutability)? self, sql: impl Statement, params: impl Params,
            f: impl FnOnce(&Row) -> Result<T>) -> Result<Option<T>> {
            self.query(sql, params)?.next().map(|row| f(&row?)).transpose()
        }
    };
}
impl Database {
    ergonomic_methods!();
}
impl Session {
    ergonomic_methods!(mut);
}
impl Transaction<'_> {
    ergonomic_methods!(mut);
}

#[cfg(test)]
impl PartialEq<Vec<Value>> for Row {
    fn eq(&self, other: &Vec<Value>) -> bool {
        self.values == *other
    }
}
#[cfg(test)]
impl<const N: usize> PartialEq<[Value; N]> for Row {
    fn eq(&self, other: &[Value; N]) -> bool {
        self.values == *other
    }
}
