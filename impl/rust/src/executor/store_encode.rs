//! Value storage coercion — coercing a Value to a column's declared type before it is written (mirrors
//! part of impl/go store_encode.go): the AssignPlan re-check and store_value with its container helpers
//! (store_range/store_array/store_composite) and the coerce/materialize-insert-value path.

use super::*;

impl AssignPlan {
    /// Type-check + coerce a candidate value against this column — the same store path INSERT
    /// uses (NULL into NOT NULL → 23502; an integer outside range → 22003; an integer into a
    /// decimal column widens and coerces to the typmod; a decimal into a decimal column rounds
    /// to its scale; a boolean into a boolean column is accepted as-is; a range/array re-coerces
    /// its elements). The resolver already proved the value's family is assignable (never
    /// decimal→int implicitly).
    pub(crate) fn check(&self, v: Value, iz: &InputZone) -> Result<Value> {
        match &self.col_type {
            Some(ct) => coerce_for_store(v, ct, self.typmod, self.not_null, &self.name, iz),
            None => store_value(v, self.target, self.typmod, self.not_null, &self.name, iz),
        }
    }
}

/// An `ON UPDATE CASCADE` value — of the referenced column's type — prepared for a referencing
/// column of another comparable type (constraints.md §6.6): PostgreSQL's assignment cast. A decimal
/// rounds half away from zero into an integer column and a `f64` rounds to nearest into a `f32`
/// column, each `22003` out of range; integers and `f32` values pass to [`store_value`], which
/// range-checks or widens them. A same-type value passes unchanged.
pub(crate) fn fk_cascade_value(v: Value, target: ScalarType) -> Result<Value> {
    match v {
        Value::Decimal(d) if target.is_integer() => match d.to_i64_round() {
            Some(n) if target.in_range(n) => Ok(Value::Int(n)),
            _ => Err(overflow(target)),
        },
        Value::Float64(f) if target.is_float32() => cast_from_float(f, target, None),
        v => Ok(v),
    }
}

/// Coerce a value into a column for storage (shared by INSERT and UPDATE). NULL honours NOT
/// NULL (23502); an integer into an integer column is range-checked (22003); an integer into
/// a decimal column widens (int→decimal) then coerces to the typmod; a decimal into a decimal
/// column coerces to the typmod (rounds to scale, precision-checks → 22003); a cross-family
/// value (decimal→int, text→int, etc.) is a 42804 (decimal→int is explicit-CAST only).
pub(crate) fn store_value(
    v: Value,
    col_ty: ScalarType,
    tm: Typmod,
    not_null: bool,
    col_name: &str,
    // The session input context: no scalar member's input reads it (a zone-reading type is its
    // entry, `store_host`'s — builtin-registration.md §3.6 item 5).
    _iz: &InputZone,
) -> Result<Value> {
    let typmod = tm.decimal;
    let varchar_len = tm.varchar_len;
    match v {
        Value::Null => {
            if not_null {
                return Err(EngineError::not_null_violation(col_name));
            }
            Ok(Value::Null)
        }
        Value::Int(n) => {
            if col_ty.is_integer() {
                if col_ty.in_range(n) {
                    Ok(Value::Int(n))
                } else {
                    Err(overflow(col_ty))
                }
            } else if col_ty.is_decimal() {
                Ok(Value::Decimal(coerce_decimal(
                    Decimal::from_i64(n),
                    typmod,
                )?))
            } else if col_ty.is_float() {
                // An integer stores into a float column or parameter by its implicit cast
                // (spec/design/float.md §6): the nearest binary32 / binary64.
                Ok(int_to_float(n, col_ty))
            } else {
                Err(type_error(format!(
                    "cannot store an integer value in {} column {col_name}",
                    col_ty.canonical_name()
                )))
            }
        }
        Value::Decimal(d) => {
            if col_ty.is_decimal() {
                Ok(Value::Decimal(coerce_decimal(d, typmod)?))
            } else if col_ty.is_float() {
                // A decimal stores into a float column or parameter by its implicit cast (at the
                // width, ties-to-even — float.md §6); a value beyond the width's range, or a non-zero
                // one that rounds to zero, traps 22003.
                decimal_to_float(&d, col_ty)
            } else {
                Err(type_error(format!(
                    "cannot store a decimal value in {} column {col_name}",
                    col_ty.canonical_name()
                )))
            }
        }
        // A bpchar value (spec/design/bpchar.md §3/§6): into a bpchar column it takes the char(n)
        // assignment rule; into a text / varchar column it is stripped (the implicit bpchar → text
        // cast), then the varchar rule applies. Any other column is 42804.
        Value::Bpchar(s) => {
            if col_ty.is_bpchar() {
                Ok(Value::Bpchar(coerce_bpchar_store(
                    s,
                    varchar_len,
                    col_name,
                )?))
            } else if col_ty.is_text() {
                let s = crate::value::bpchar_trim(&s).to_string();
                Ok(Value::Text(coerce_varchar_store(s, varchar_len, col_name)?))
            } else {
                Err(type_error(format!(
                    "cannot store a bpchar value in {} column {col_name}",
                    col_ty.canonical_name()
                )))
            }
        }
        Value::Text(s) => {
            if col_ty.is_text() {
                // A `varchar(n)` column enforces its length on store (assignment semantics):
                // over-length traps 22001, unless the excess is all spaces (truncate) — §15.
                Ok(Value::Text(coerce_varchar_store(s, varchar_len, col_name)?))
            } else if col_ty.is_bpchar() {
                // text → bpchar keeps the value; a char(n) column pads it (bpchar.md §3).
                Ok(Value::Bpchar(coerce_bpchar_store(
                    s,
                    varchar_len,
                    col_name,
                )?))
            } else if col_ty.is_interval() {
                // A string literal adapts to an interval column (spec/design/interval.md);
                // malformed input traps 22007, an out-of-range field 22008. A qualified column
                // reads it under its qualifier and cuts it (§6.1).
                Ok(Value::Interval(interval::parse_interval_typmod(
                    &s,
                    tm.temporal,
                )?))
            } else if col_ty.is_float32() {
                // A string literal adapts to a float column via float's input parse (the float8in
                // spellings — sign/digits/e-notation/Infinity/NaN; spec/design/float.md §4).
                // Malformed input traps 22P02, out of range 22003. So `INSERT ... VALUES ('NaN')`
                // works (a bare decimal literal cannot spell NaN/Infinity).
                Ok(Value::Float32(parse_f32_literal(&s)?))
            } else if col_ty.is_float64() {
                Ok(Value::Float64(parse_f64_literal(&s)?))
            } else {
                Err(type_error(format!(
                    "cannot store a text value in {} column {col_name}",
                    col_ty.canonical_name()
                )))
            }
        }
        Value::Bytea(b) => {
            // A raw body stores into the varbytes class's carrier as is (a bytea column is its
            // entry's, stored on the host path).
            if col_ty.is_varbytes_carrier() {
                Ok(Value::Bytea(b))
            } else {
                Err(type_error(format!(
                    "cannot store a bytea value in {} column {col_name}",
                    col_ty.canonical_name()
                )))
            }
        }
        Value::Timestamp(_) => Err(type_error(format!(
            "cannot store a timestamp value in {} column {col_name}",
            col_ty.canonical_name()
        ))),
        Value::Timestamptz(_) => Err(type_error(format!(
            "cannot store a timestamptz value in {} column {col_name}",
            col_ty.canonical_name()
        ))),
        Value::Date(_) => Err(type_error(format!(
            "cannot store a date value in {} column {col_name}",
            col_ty.canonical_name()
        ))),
        Value::Time(_) => Err(type_error(format!(
            "cannot store a time value in {} column {col_name}",
            col_ty.canonical_name()
        ))),
        Value::Interval(iv) => {
            if col_ty.is_interval() {
                Ok(Value::Interval(adjust_interval_typmod(iv, tm.temporal)?))
            } else {
                Err(type_error(format!(
                    "cannot store an interval value in {} column {col_name}",
                    col_ty.canonical_name()
                )))
            }
        }
        Value::Bool(b) => {
            if col_ty.is_bool() {
                Ok(Value::Bool(b))
            } else {
                Err(type_error(format!(
                    "cannot store a boolean value in {} column {col_name}",
                    col_ty.canonical_name()
                )))
            }
        }
        // A f32 stores into a f32 column verbatim, or WIDENS losslessly into a f64
        // column (the implicit f32 → f64 cast, spec/types/casts.toml). Other targets 42804.
        Value::Float32(f) => {
            if col_ty.is_float32() {
                Ok(Value::Float32(f))
            } else if col_ty.is_float64() {
                Ok(Value::Float64(f as f64))
            } else {
                Err(type_error(format!(
                    "cannot store a f32 value in {} column {col_name}",
                    col_ty.canonical_name()
                )))
            }
        }
        // A f64 stores into a f64 column verbatim, or into a f32 column through PostgreSQL's
        // assignment cast (nearest binary32; 22003 beyond the range or on underflow — float.md §6).
        // Any other target 42804.
        Value::Float64(f) => {
            if col_ty.is_float64() {
                Ok(Value::Float64(f))
            } else if col_ty.is_float32() {
                crate::executor::arith::cast_from_float(f, col_ty, None)
            } else {
                Err(type_error(format!(
                    "cannot store a f64 value in {} column {col_name}",
                    col_ty.canonical_name()
                )))
            }
        }
        // A composite value into a scalar column is a type mismatch (a composite column routes
        // through `coerce_for_store`/`store_composite`, never the scalar `store_value` — composite.md §4).
        Value::Composite(_) => Err(type_error(format!(
            "cannot store a record value in {} column {col_name}",
            col_ty.canonical_name()
        ))),
        Value::Array(_) => Err(type_error(format!(
            "cannot store an array value in {} column {col_name}",
            col_ty.canonical_name()
        ))),
        // Range columns are not storable yet (R2); this scalar-store path is reached only for a
        // scalar column, so a range value here is a 42804 type mismatch (never a stored range).
        Value::Range(_) => Err(type_error(format!(
            "cannot store a range value in {} column {col_name}",
            col_ty.canonical_name()
        ))),
        // A jsonpath value stores into a jsonpath column (store_inline).
        Value::JsonPath(_) => Err(type_error(format!(
            "cannot store a jsonpath value in {} column {col_name}",
            col_ty.canonical_name()
        ))),
        // An enum never assigns to a scalar column: enum → text is an explicit cast (enum.md §2).
        Value::Enum(_) => Err(type_error(format!(
            "cannot store an enum value in {} column {col_name}",
            col_ty.canonical_name()
        ))),
        // A host value (the preloaded uuid's inline value among them — host-types.md §2.2) assigns
        // only through a registered assignment cast, applied at resolve.
        Value::Host(_) | Value::Uuid(_) => Err(type_error(format!(
            "cannot store {} value in {} column {col_name}",
            stored_value_noun(&v),
            col_ty.canonical_name()
        ))),
        // A json value stores into a json column (store_inline); json → jsonb remains
        // explicit-only.
        Value::Json(_) => Err(type_error(format!(
            "cannot store a json value in {} column {col_name}",
            col_ty.canonical_name()
        ))),
        // A jsonb value stores into a jsonb column (store_inline).
        Value::Jsonb(_) => Err(type_error(format!(
            "cannot store a jsonb value in {} column {col_name}",
            col_ty.canonical_name()
        ))),
        // Poisoned (large-values.md §14): a stored value is an evaluated expression result.
        Value::Unfetched(_) => panic!("BUG: unfetched large value escaped the storage layer"),
    }
}

/// Coerce a value into a column for storage, handling **composite** columns (the recursive,
/// field-by-field coercion) as well as scalars (delegating to [`store_value`]). The column's
/// resolved [`ColType`] decides: a scalar column type-checks/range-checks the value as before; a
/// composite column requires a `Value::Composite` of matching arity, coercing each field to its
/// declared field type (recursing for nested composites) — spec/design/composite.md §4.
pub(crate) fn coerce_for_store(
    v: Value,
    ty: &ColType,
    tm: Typmod,
    not_null: bool,
    col_name: &str,
    iz: &InputZone,
) -> Result<Value> {
    match ty {
        ColType::Scalar(s) => store_value(v, *s, tm, not_null, col_name, iz),
        // The fixed-width stored form is a decimal column; `tm` carries its `numeric(p,s)`.
        ColType::FixedDecimal { .. } => {
            store_value(v, ScalarType::Decimal, tm, not_null, col_name, iz)
        }
        ColType::Composite { name, fields } => {
            store_composite(v, name, fields, not_null, col_name, iz)
        }
        ColType::Array(elem) => {
            if let (Value::Text(s), ColType::Host(h)) = (&v, elem.as_ref())
                && h.entry.has_typmod_input()
            {
                // An array literal of a host element with a typmod input (materialize_insert_value):
                // each element read under the declared typmod, in place of its input and
                // typmod_apply (host-types.md §2.5); with no typmod declared, read and stored as any
                // array literal.
                if tm.host.is_none() {
                    let a = coerce_string_to_array(s, elem, iz)?;
                    return store_array(a, elem, tm, not_null, col_name, iz);
                }
                return coerce_string_to_array_under(s, elem, tm.host, iz);
            }
            store_array(v, elem, tm, not_null, col_name, iz)
        }
        ColType::Range(elem) => store_range(v, elem, not_null, col_name, iz),
        ColType::Enum(t) => store_enum(v, t, not_null, col_name),
        ColType::Host(u) => {
            if let Value::Text(s) = &v
                && let Some(input) = u.entry.typmod_input
                && tm != Typmod::NONE
                && u.entry.unavailable.is_none()
            {
                // A string read under the declared typmod (an interval under its qualifier,
                // interval.md §6.1), not read and then cut.
                return input(s, &tm);
            }
            if let (Value::Text(s), Some(htm), true) = (&v, tm.host, u.entry.has_typmod_input()) {
                // A host type's typmod input reads the string under the declared typmod, in place of
                // its input and the store's typmod_apply (host-types.md §2.5), charged as that call.
                iz.note_host_apply();
                return crate::host_type::read_typmod_input(&u.entry, s, htm, Some(iz), None);
            }
            let v = store_host(v, &u.entry, not_null, col_name, Some(iz))?;
            // A declared typmod (host-types.md §2.5): the store's typmod_apply, explicit false; a
            // built-in's is its codec's rule (`time(p)` rounds, time.md §4).
            let v = store_host_typmod(v, &u.entry, tm.host, iz)?;
            let v = u.entry.apply_inline_typmod(v, &tm)?;
            if u.entry.class_rule.is_some() {
                // Its result must fit the class the use stores in (layout-classes.md §13.7 7i
                // item 5).
                u.check(&v)?;
            }
            Ok(v)
        }
    }
}

/// Coerce a value into a host-type column (spec/design/host-types.md §3): NULL honours NOT NULL
/// (23502); a host value of the column's type is taken; a text value — a bound parameter — is read
/// by the type's input (22P02); any other value, another host type's included, is the built-in
/// store mismatch 42804 (layout-classes.md §13.1). An unavailable type is XX002 (§9). `iz` is the
/// session input context a text value is read in (its casing table and time zone; `None`: the ASCII
/// table, UTC).
pub(crate) fn store_host(
    v: Value,
    e: &HostEntry,
    not_null: bool,
    col_name: &str,
    iz: Option<&InputZone>,
) -> Result<Value> {
    if e.unavailable.is_some() {
        return Err(e.unavailable_err());
    }
    if let Some(k) = e.inline_scalarless() {
        return store_inline(v, e, k, not_null, col_name, iz);
    }
    match v {
        Value::Null => {
            if not_null {
                return Err(EngineError::not_null_violation(col_name));
            }
            Ok(Value::Null)
        }
        Value::Host(ref h) if h.type_name() == e.name => crate::host_type::bind_host(v, e),
        // The preloaded uuid's and bytea's inline values (host-types.md §2.2).
        Value::Uuid(_) if e.is_uuid() => Ok(v),
        Value::Bytea(_) if e.is_bytea() => Ok(v),
        // A STABLE input reads the store's session (host-types.md §5.1).
        Value::Text(s) => crate::host_type::parse_host_in(e, &s, iz),
        _ => Err(type_error(format!(
            "cannot store {} value in {} column {col_name}",
            stored_value_noun(&v),
            e.name
        ))),
    }
}

/// [`store_host`] for a built-in type with no scalar member whose values are inline (`json`, `jsonb`,
/// `jsonpath`: builtin-registration.md §3.6 item 5): NULL honours NOT NULL (23502); a value of its
/// inline kind is taken; a text value (a bound parameter, an adapted literal) is read by its input
/// in the session (`parse_host_in`: jsonpath's compile reads its casing table, jsonpath.md §1;
/// 22P02); a value of a type with a casts.toml assignment cast into it (`jsonb → json`, json.md
/// §6.1, admitted at resolve by `inline_assignable`) is converted by that I/O cast, its text read by
/// the input; any other value is the store mismatch 42804.
fn store_inline(
    v: Value,
    e: &HostEntry,
    k: crate::host_type::InlineKind,
    not_null: bool,
    col_name: &str,
    iz: Option<&InputZone>,
) -> Result<Value> {
    if k.holds(&v) {
        return Ok(v);
    }
    let source = match &v {
        Value::Null => {
            if not_null {
                return Err(EngineError::not_null_violation(col_name));
            }
            return Ok(Value::Null);
        }
        Value::Text(s) => return crate::host_type::parse_host_in(e, s, iz),
        Value::Jsonb(_) => Some(SigType::of_entry(crate::host_type::jsonb_entry())),
        Value::Bpchar(_) => Some(SigType::Scalar(ScalarType::Bpchar)),
        Value::JsonPath(_) => Some(SigType::of_entry(crate::host_type::jsonpath_entry())),
        _ => None,
    };
    if let Some(src) = source
        && crate::cast_registry::preloaded_cast(&src, &SigType::of_entry(e))
            .is_some_and(|c| c.applies_in(crate::host_type::CastContext::Assignment))
    {
        let text = match &v {
            // jsonb_out's canonical text is well-formed json.
            Value::Jsonb(n) if k == crate::host_type::InlineKind::Json => {
                return Ok(k.string_value(json::jsonb_out(n)));
            }
            Value::Jsonb(n) => json::jsonb_out(n),
            Value::Bpchar(s) | Value::JsonPath(s) => s.clone(),
            _ => unreachable!("an inline source"),
        };
        return crate::host_type::parse_host_in(e, &text, iz);
    }
    Err(type_error(format!(
        "cannot store {} value in {} column {col_name}",
        stored_value_noun(&v),
        e.name
    )))
}

/// A scalar value's type named in a store mismatch, as `store_value`'s arms name it ("an integer",
/// "a uuid"), so a host column reports a mismatch as a built-in column does (layout-classes.md
/// §13.1).
fn stored_value_noun(v: &Value) -> String {
    let noun = match v {
        Value::Int(_) => "an integer",
        Value::Decimal(_) => "a decimal",
        Value::Bpchar(_) => "a bpchar",
        Value::Text(_) => "a text",
        Value::Bytea(_) => "a bytea",
        Value::Uuid(_) => "a uuid",
        Value::Timestamp(_) => "a timestamp",
        Value::Timestamptz(_) => "a timestamptz",
        Value::Date(_) => "a date",
        Value::Time(_) => "a time",
        Value::Interval(_) => "an interval",
        Value::Float32(_) => "a f32",
        Value::Float64(_) => "a f64",
        Value::Json(_) => "a json",
        Value::Jsonb(_) => "a jsonb",
        Value::JsonPath(_) => "a jsonpath",
        Value::Enum(_) => "an enum",
        Value::Host(h) => return format!("a {}", h.type_name()),
        Value::Bool(_) => "a boolean",
        _ => "a non-scalar",
    };
    noun.to_string()
}

/// `jsonpath_in` (jsonpath.md §1, §2): text compiled to a path and kept as the path's canonical
/// text; a malformed path is `42601`. It is the input of every jsonpath value that does not come
/// from a compiled literal or cast — a string assigned to a jsonpath column or parameter, and a
/// host's value. `casing` is the session's casing table (`None`: the ASCII table, as the type-level
/// input).
pub(crate) fn jsonpath_in(
    text: &str,
    casing: Option<&crate::collation::PropertyTable>,
) -> Result<String> {
    Ok(crate::jsonpath::JsonPath::compile(text, casing)?.render())
}

/// Read every `json`, `jsonb` and `jsonpath` value in a supplied parameter (at any depth of an
/// array or composite) through its type's input, as a string literal assigned to the type is
/// (api.md §5): a json value's text is checked by `json_in` (`22P02`), a jsonb value is rebuilt by
/// `jsonb_in` from its text, and a jsonpath value is compiled by `jsonpath_in` and replaced by its
/// canonical text (`42601`). So no malformed json, non-canonical jsonb or non-canonical jsonpath
/// from the host is ever evaluated or stored. Any other value is returned as is.
pub(crate) fn read_host_json_param(
    v: Value,
    casing: Option<&crate::collation::PropertyTable>,
) -> Result<Value> {
    match v {
        Value::Json(_) | Value::JsonPath(_) => read_host_json_value(v, casing),
        Value::Jsonb(n) => Ok(Value::Jsonb(json::jsonb_in(&json::jsonb_out(&n))?)),
        Value::Array(mut a) => {
            for e in &mut a.elements {
                if holds_json(e) {
                    *e = read_host_json_param(std::mem::replace(e, Value::Null), casing)?;
                }
            }
            Ok(Value::Array(a))
        }
        Value::Composite(mut fields) => {
            for f in &mut fields {
                if holds_json(f) {
                    *f = read_host_json_param(std::mem::replace(f, Value::Null), casing)?;
                }
            }
            Ok(Value::Composite(fields))
        }
        // A range's bounds are never json values: no range type over one exists.
        v => Ok(v),
    }
}

/// Whether a value is, or a container holding at any depth, a `json`, `jsonb` or `jsonpath` value
/// ([`read_host_json_param`]'s work).
fn holds_json(v: &Value) -> bool {
    match v {
        Value::Json(_) | Value::Jsonb(_) | Value::JsonPath(_) => true,
        Value::Array(a) => a.elements.iter().any(holds_json),
        Value::Composite(fields) => fields.iter().any(holds_json),
        _ => false,
    }
}

/// Read a `json` or `jsonpath` value from the host — a bind parameter or a host function's result —
/// through its type's input (api.md §5, extensibility.md §4.2): `json_in` checks a json value's
/// text (`22P02` with its texts) and keeps it verbatim; `jsonpath_in` compiles a jsonpath value and
/// replaces it by its canonical text (`42601` for a malformed path, jsonpath.md §1). Any other value
/// is returned as is.
pub(crate) fn read_host_json_value(
    v: Value,
    casing: Option<&crate::collation::PropertyTable>,
) -> Result<Value> {
    match v {
        Value::Json(s) => {
            json::validate_json(&s)?;
            Ok(Value::Json(s))
        }
        Value::JsonPath(s) => {
            let canonical = jsonpath_in(&s, casing)?;
            Ok(Value::JsonPath(if canonical == s { s } else { canonical }))
        }
        v => Ok(v),
    }
}

/// Coerce a value into an **enum** column (spec/design/enum.md §2): NULL honours NOT NULL (23502);
/// an enum value of the column's type is mapped to the type's shared label entry (a value the
/// resolver typed for this enum always names one); a text value — a bound parameter, PostgreSQL's
/// text-format parameter — is read by `enum_in` (22P02 for no such label); any other value is a
/// 42804.
pub(crate) fn store_enum(
    v: Value,
    t: &crate::enum_type::EnumType,
    not_null: bool,
    col_name: &str,
) -> Result<Value> {
    match v {
        Value::Null => {
            if not_null {
                return Err(EngineError::not_null_violation(col_name));
            }
            Ok(Value::Null)
        }
        Value::Enum(e) => match t.by_key(&e.sort_key) {
            Some(entry) if entry.label == e.label => Ok(Value::Enum(std::sync::Arc::clone(entry))),
            _ => Err(type_error(format!(
                "cannot store a value of another enum type in enum column {col_name} (type {})",
                t.name
            ))),
        },
        Value::Text(s) => Ok(Value::Enum(t.parse(&s)?)),
        _ => Err(type_error(format!(
            "cannot store a non-enum value in enum column {col_name} (type {})",
            t.name
        ))),
    }
}

/// Coerce a value into a **range** column (spec/design/ranges.md §4): NULL honours NOT NULL
/// (23502); a `Value::Range` is already canonical + element-typed by the resolver (the literal/cast
/// path canonicalized it), so each present bound is re-coerced to the element type as a belt-and-
/// suspenders identity (an unconstrained scalar coercion — no typmod, NULL-tolerant) and the value
/// passes through; any other value is a 42804.
pub(crate) fn store_range(
    v: Value,
    elem: &ColType,
    not_null: bool,
    col_name: &str,
    iz: &InputZone,
) -> Result<Value> {
    match v {
        Value::Null => {
            if not_null {
                return Err(EngineError::not_null_violation(col_name));
            }
            Ok(Value::Null)
        }
        Value::Range(rv) => {
            if rv.empty {
                return Ok(Value::Range(rv));
            }
            // Coerce each finite bound to the element type (identity for an already-typed bound;
            // an infinite bound is None and skipped). Bounds are never NULL here — a None bound is
            // infinite, not NULL — so the element store is never NOT NULL.
            let coerce = |b: Option<Box<Value>>| -> Result<Option<Box<Value>>> {
                match b {
                    None => Ok(None),
                    Some(val) => Ok(Some(Box::new(coerce_for_store(
                        *val,
                        elem,
                        Typmod::NONE,
                        false,
                        col_name,
                        iz,
                    )?))),
                }
            };
            Ok(Value::Range(RangeVal {
                empty: false,
                lower: coerce(rv.lower)?,
                upper: coerce(rv.upper)?,
                lower_inc: rv.lower_inc,
                upper_inc: rv.upper_inc,
            }))
        }
        _ => Err(type_error(format!(
            "cannot store a non-range value in range column {col_name}"
        ))),
    }
}

/// Coerce a value into an **array** column (spec/design/array.md §4): NULL honours NOT NULL
/// (23502); a `Value::Array` coerces each element to the declared element type and the array's
/// element typmod `tm` (array.md §13 — the assignment rule) via [`coerce_for_store`] (a NULL element
/// is allowed — array elements are nullable, so the element store is never NOT NULL); any other
/// value is a 42804.
pub(crate) fn store_array(
    v: Value,
    elem: &ColType,
    tm: Typmod,
    not_null: bool,
    col_name: &str,
    iz: &InputZone,
) -> Result<Value> {
    match v {
        Value::Null => {
            if not_null {
                return Err(EngineError::not_null_violation(col_name));
            }
            Ok(Value::Null)
        }
        Value::Array(arr) => {
            let mut out = Vec::with_capacity(arr.elements.len());
            for val in arr.elements {
                // Elements are nullable (not_null = false) and take the array's element typmod.
                out.push(coerce_for_store(val, elem, tm, false, col_name, iz)?);
            }
            Ok(Value::Array(ArrayVal {
                dims: arr.dims,
                lbounds: arr.lbounds,
                elements: out,
            }))
        }
        _ => Err(type_error(format!(
            "cannot store a non-array value in array column {col_name}"
        ))),
    }
}

/// Coerce a value into a **composite** column (spec/design/composite.md §4): NULL honours NOT NULL
/// (23502); a `Value::Composite` must have exactly the declared field count (42804) and each field
/// is coerced to its declared field type via [`coerce_for_store`] (recursing); any other value is a
/// 42804. A NULL field of a NOT NULL composite field traps 23502.
pub(crate) fn store_composite(
    v: Value,
    type_name: &str,
    fields: &[ColField],
    not_null: bool,
    col_name: &str,
    iz: &InputZone,
) -> Result<Value> {
    match v {
        Value::Null => {
            if not_null {
                return Err(EngineError::not_null_violation(col_name));
            }
            Ok(Value::Null)
        }
        Value::Composite(vals) => {
            if vals.len() != fields.len() {
                return Err(type_error(format!(
                    "row has {} fields but composite type {type_name} has {}",
                    vals.len(),
                    fields.len()
                ))
                .no_hint());
            }
            let mut out = Vec::with_capacity(vals.len());
            for (val, f) in vals.into_iter().zip(fields.iter()) {
                out.push(coerce_for_store(
                    val,
                    &f.ty,
                    Typmod::of_col_field(f),
                    f.not_null,
                    &f.name,
                    iz,
                )?);
            }
            Ok(Value::Composite(out))
        }
        _ => Err(type_error(format!(
            "cannot store a non-record value in composite column {col_name} (type {type_name})"
        ))),
    }
}

/// Round a timestamp / timestamptz to a `timestamp(p)` typmod (timestamp.md §8); no typmod (or no
/// precision) passes it through.
pub(crate) fn adjust_timestamp_typmod(m: i64, tm: Option<TemporalTypmod>) -> Result<i64> {
    match tm.and_then(|t| t.precision) {
        Some(p) => crate::timestamp::adjust_timestamp_for_typmod(m, p),
        None => Ok(m),
    }
}

/// Round a time to a `time(p)` typmod (time.md §4); no typmod (or no precision) passes it through.
pub(crate) fn adjust_time_typmod(t: i64, tm: Option<TemporalTypmod>) -> i64 {
    match tm.and_then(|t| t.precision) {
        Some(p) => crate::time::adjust_time_for_typmod(t, p),
        None => t,
    }
}

/// Cut an interval to its qualifier and precision typmod (interval.md §6.1); no typmod passes it
/// through.
pub(crate) fn adjust_interval_typmod(iv: Interval, tm: Option<TemporalTypmod>) -> Result<Interval> {
    match tm {
        Some(t) => interval::adjust_interval_for_typmod(iv, t),
        None => Ok(iv),
    }
}

/// Coerce a decimal into a column's typmod: round to the declared scale and precision-check
/// (22003) for `numeric(p,s)`; for an unconstrained `numeric` column just cap-check
/// (spec/design/decimal.md §2).
pub(crate) fn coerce_decimal(d: Decimal, typmod: Option<DecimalTypmod>) -> Result<Decimal> {
    match typmod {
        Some(t) => d.coerce_to_typmod(u32::from(t.precision), i32::from(t.scale)),
        None => d.check_cap(),
    }
}

/// Apply an array's element typmod to every non-NULL element under the **explicit-cast** rule
/// (spec/design/array.md §13): a decimal rounds to `numeric(p,s)` (22003 past `p`), a text cuts to
/// `varchar(n)` code points (never 22001), a timestamp rounds and an interval is cut and rounded.
/// The shape and NULL elements are kept; a non-array value (NULL) passes through.
pub(crate) fn cast_array_typmod(v: Value, tm: Typmod) -> Result<Value> {
    if tm == Typmod::NONE {
        return Ok(v);
    }
    let Value::Array(a) = v else {
        return Ok(v);
    };
    let mut elements = Vec::with_capacity(a.elements.len());
    for e in a.elements {
        elements.push(match e {
            Value::Decimal(d) if tm.decimal.is_some() => {
                Value::Decimal(coerce_decimal(d, tm.decimal)?)
            }
            Value::Text(s) => match tm.varchar_len {
                Some(n) => Value::Text(truncate_to_chars(&s, n as usize)),
                None => Value::Text(s),
            },
            // A char(n) element pads or cuts to n (bpchar.md §3, explicit rule).
            Value::Bpchar(s) => match tm.varchar_len {
                Some(n) => Value::Bpchar(bpchar_cast_to_len(&s, n as usize)),
                None => Value::Bpchar(s),
            },
            Value::Timestamp(m) => Value::Timestamp(adjust_timestamp_typmod(m, tm.temporal)?),
            Value::Timestamptz(m) => Value::Timestamptz(adjust_timestamp_typmod(m, tm.temporal)?),
            Value::Interval(iv) => Value::Interval(adjust_interval_typmod(iv, tm.temporal)?),
            Value::Time(t) => Value::Time(adjust_time_typmod(t, tm.temporal)),
            other => other,
        });
    }
    Ok(Value::Array(ArrayVal {
        dims: a.dims,
        lbounds: a.lbounds,
        elements,
    }))
}

/// Truncate a text value to at most `n` code points (the explicit `varchar(n)` cast rule —
/// spec/design/types.md §15). Cuts on a code-point boundary, never mid-byte; a string already
/// within `n` is returned unchanged.
pub(crate) fn truncate_to_chars(s: &str, n: usize) -> String {
    match s.char_indices().nth(n) {
        Some((byte_idx, _)) => s[..byte_idx].to_string(),
        None => s.to_string(),
    }
}

/// Pad or cut a bpchar value to exactly `n` code points — the explicit `::char(n)` cast rule
/// (spec/design/bpchar.md §3): a shorter value gains trailing spaces, a longer one is cut.
pub(crate) fn bpchar_cast_to_len(s: &str, n: usize) -> String {
    match s.char_indices().nth(n) {
        Some((byte_idx, _)) => s[..byte_idx].to_string(),
        None => pad_to_chars(s, n),
    }
}

/// `s` followed by spaces up to `n` code points (unchanged when it already has `n` or more).
fn pad_to_chars(s: &str, n: usize) -> String {
    let len = s.chars().count();
    if len >= n {
        return s.to_string();
    }
    let mut out = String::with_capacity(s.len() + (n - len));
    out.push_str(s);
    out.extend(std::iter::repeat_n(' ', n - len));
    out
}

/// Coerce a value into a `char(n)` column/field for STORAGE — the assignment rule (bpchar.md §3):
/// shorter than `n` pads with spaces; longer traps `22001` unless every excess code point is a
/// space, then it is cut to `n`. `None` (an unbounded `bpchar`) stores the value unchanged.
pub(crate) fn coerce_bpchar_store(s: String, len: Option<u32>, col_name: &str) -> Result<String> {
    let Some(n) = len else {
        return Ok(s);
    };
    let n = n as usize;
    let Some((cut, _)) = s.char_indices().nth(n) else {
        return Ok(pad_to_chars(&s, n));
    };
    if s[cut..].chars().all(|c| c == ' ') {
        Ok(s[..cut].to_string())
    } else {
        Err(EngineError::new(
            SqlState::StringDataRightTruncation,
            format!("value too long for type character({n}) in column {col_name}"),
        )
        .with_data_type(format!("bpchar({n})"))
        .with_column(col_name))
    }
}

/// Coerce a text value into a `varchar(n)` column/field for STORAGE (the assignment rule —
/// spec/design/types.md §15): a value longer than `n` code points traps `22001`, UNLESS every
/// excess code point is a space (U+0020), in which case it is silently truncated to `n` (the
/// SQL-standard trailing-space exception PostgreSQL implements). `varchar_len` of `None` (an
/// unbounded `text` column) passes the value through unchanged.
pub(crate) fn coerce_varchar_store(
    s: String,
    varchar_len: Option<u32>,
    col_name: &str,
) -> Result<String> {
    let Some(n) = varchar_len else {
        return Ok(s);
    };
    let n = n as usize;
    // Find the byte offset of the (n+1)-th code point, if any; if there is none the value
    // fits within `n` and is stored verbatim.
    let Some((cut, _)) = s.char_indices().nth(n) else {
        return Ok(s);
    };
    if s[cut..].chars().all(|c| c == ' ') {
        Ok(s[..cut].to_string())
    } else {
        Err(EngineError::new(
            SqlState::StringDataRightTruncation,
            format!("value too long for type varchar({n}) in column {col_name}"),
        )
        .with_data_type(format!("varchar({n})"))
        .with_column(col_name))
    }
}

/// Wrap a parsed literal as a runtime value (the type-check/coercion is `store_value`).
pub(crate) fn literal_to_value(lit: &Literal) -> Value {
    match lit {
        Literal::Null => Value::Null,
        Literal::Int(n) => Value::Int(*n),
        Literal::Bool(b) => Value::Bool(*b),
        Literal::Text(s) => Value::Text(s.clone()),
        Literal::Decimal(d) => Value::Decimal(d.clone()),
    }
}

/// Wrap a literal as a runtime value for a given target column type — like [`literal_to_value`],
/// but an integer or decimal literal ADAPTS to a float column (decimal/int → float at the column's
/// width, nearest, round-ties-to-even — spec/design/float.md §4), so `INSERT INTO t(f) VALUES (1.5)`
/// and a `DEFAULT 1.5` on a float column land as floats. An out-of-range magnitude traps 22003 at
/// resolve. Every other literal/target pair falls through unchanged (store_value then type-checks).
pub(crate) fn literal_to_value_for(lit: &Literal, col_ty: ScalarType) -> Result<Value> {
    if col_ty.is_float() {
        match lit {
            Literal::Int(n) => return Ok(int_to_float(*n, col_ty)),
            Literal::Decimal(d) => return decimal_to_float(d, col_ty),
            _ => {}
        }
    }
    Ok(literal_to_value(lit))
}

/// Materialize one INSERT VALUES slot into a `Value` against the column's resolved `ColType`
/// (spec/design/composite.md §1/§4): a scalar slot is a literal (adapted to the type) or a bound
/// `$N`; a composite slot is a `ROW(…)` whose fields recurse against the composite's field types,
/// or a bound `$N`. The result is then fully coerced/range-checked by `coerce_for_store`. `DEFAULT`
/// is handled by the caller at the top level (it is not a valid field inside a `ROW(…)`).
pub(crate) fn materialize_insert_value(
    iv: &InsertValue,
    ty: &ColType,
    bound: &[Value],
    iz: &InputZone,
) -> Result<Value> {
    match ty {
        ColType::Scalar(_) | ColType::FixedDecimal { .. } | ColType::Host(_) => {
            match (ty.scalar(), iv) {
                (s, InsertValue::Lit(lit, _)) => literal_to_value_for(lit, s),
                (_, InsertValue::Param(nn)) => Ok(bound[(*nn as usize) - 1].clone()),
                (s, InsertValue::Row(_)) => Err(type_error(format!(
                    "cannot assign a record value to a {} field",
                    s.canonical_name()
                ))),
                (s, InsertValue::Array(_)) => Err(type_error(format!(
                    "cannot assign an array value to a {} field",
                    s.canonical_name()
                ))),
                (_, InsertValue::Default) => Err(EngineError::new(
                    SqlState::SyntaxError,
                    "DEFAULT is not allowed inside ROW(...)",
                )),
                // Only a top-level slot is a general expression; the caller evaluates it.
                (_, InsertValue::Expr(_)) => {
                    unreachable!("a VALUES expression slot is evaluated by the caller")
                }
            }
        }
        ColType::Composite { name, fields } => match iv {
            InsertValue::Row(field_ivs) => {
                if field_ivs.len() != fields.len() {
                    // PostgreSQL's 42846 "cannot cast type record to T" (composite.md §12).
                    return Err(EngineError::new(
                        SqlState::CannotCoerce,
                        format!(
                            "ROW has {} fields but composite type {name} has {}",
                            field_ivs.len(),
                            fields.len()
                        ),
                    )
                    .no_hint());
                }
                let mut vals = Vec::with_capacity(fields.len());
                for (fiv, f) in field_ivs.iter().zip(fields.iter()) {
                    vals.push(materialize_insert_value(fiv, &f.ty, bound, iz)?);
                }
                Ok(Value::Composite(vals))
            }
            InsertValue::Param(nn) => Ok(bound[(*nn as usize) - 1].clone()),
            // A bare NULL adapts to the composite as its whole-value NULL, and a bare string
            // literal adapts via record_in — the same unknown-literal-adapts-to-context rule the
            // array/range arms and the scalar slots follow (spec/design/composite.md §8).
            InsertValue::Lit(Literal::Null, _) => Ok(Value::Null),
            InsertValue::Lit(Literal::Text(s), _) => coerce_record_text(s, name, fields, iz),
            InsertValue::Lit(_, _) => Err(type_error(format!(
                "cannot assign a scalar value to composite column (type {name})"
            ))),
            InsertValue::Array(_) => Err(type_error(format!(
                "cannot assign an array value to composite column (type {name})"
            ))),
            InsertValue::Default => Err(EngineError::new(
                SqlState::SyntaxError,
                "DEFAULT is not allowed inside ROW(...)",
            )),
            // Only a top-level slot is a general expression; the caller evaluates it.
            InsertValue::Expr(_) => {
                unreachable!("a VALUES expression slot is evaluated by the caller")
            }
        },
        // An enum slot (spec/design/enum.md §2): a string literal adapts through `enum_in`, a bare
        // NULL is the enum's NULL, a bound `$N` passes to the column coercion.
        ColType::Enum(t) => match iv {
            InsertValue::Param(nn) => Ok(bound[(*nn as usize) - 1].clone()),
            InsertValue::Lit(Literal::Null, _) => Ok(Value::Null),
            InsertValue::Lit(Literal::Text(s), _) => Ok(Value::Enum(t.parse(s)?)),
            InsertValue::Lit(_, _) | InsertValue::Row(_) => Err(type_error(format!(
                "cannot assign a non-enum value to enum column (type {})",
                t.name
            ))),
            InsertValue::Array(_) => Err(type_error(format!(
                "cannot assign an array value to enum column (type {})",
                t.name
            ))),
            InsertValue::Default => Err(EngineError::new(
                SqlState::SyntaxError,
                "DEFAULT is not allowed inside ROW(...)",
            )),
            InsertValue::Expr(_) => {
                unreachable!("a VALUES expression slot is evaluated by the caller")
            }
        },
        ColType::Array(elem) => match iv {
            // ARRAY[e, …]: a nested constructor (an element is itself `ARRAY[…]`) stacks the
            // sub-arrays into a higher dimension (mirrors the evaluator's `build_nested_array`,
            // spec/design/array.md §4); otherwise each element materializes against the element type
            // into a flat 1-D array. A scalar mixed with an array sub-element errors 42804 (the
            // scalar materialized against the array type), matching PG.
            InsertValue::Array(elem_ivs) => {
                if elem_ivs.iter().any(|e| matches!(e, InsertValue::Array(_))) {
                    let mut subs = Vec::with_capacity(elem_ivs.len());
                    for eiv in elem_ivs {
                        subs.push(materialize_insert_value(eiv, ty, bound, iz)?);
                    }
                    build_nested_array(subs)
                } else {
                    let mut vals = Vec::with_capacity(elem_ivs.len());
                    for eiv in elem_ivs {
                        vals.push(materialize_insert_value(eiv, elem, bound, iz)?);
                    }
                    Ok(Value::Array(ArrayVal::one_dim(vals)))
                }
            }
            // A bare string literal adapts to the array context via `array_in` (the same
            // string-adapts-to-context rule bytea/uuid use — types.md §6; spec/design/array.md §7).
            // A host element with a typmod input is read under the column's typmod, by
            // `coerce_for_store`, which has it.
            InsertValue::Lit(Literal::Text(s), _) => match elem.as_ref() {
                ColType::Host(h) if h.entry.has_typmod_input() => Ok(Value::Text(s.clone())),
                _ => coerce_string_to_array(s, elem, iz),
            },
            InsertValue::Lit(Literal::Null, _) => Ok(Value::Null),
            InsertValue::Param(nn) => Ok(bound[(*nn as usize) - 1].clone()),
            InsertValue::Lit(_, _) => Err(type_error(
                "cannot assign a scalar value to an array column".to_string(),
            )),
            InsertValue::Row(_) => Err(type_error(
                "cannot assign a record value to an array column".to_string(),
            )),
            InsertValue::Default => Err(EngineError::new(
                SqlState::SyntaxError,
                "DEFAULT is not allowed inside ARRAY[...]",
            )),
            // Only a top-level slot is a general expression; the caller evaluates it.
            InsertValue::Expr(_) => {
                unreachable!("a VALUES expression slot is evaluated by the caller")
            }
        },
        ColType::Range(elem) => {
            // The descriptor (for canonicalization) is re-derived from the column's element type
            // (spec/design/ranges.md §3/§4).
            let desc = crate::range::RangeElem::of_col(elem)
                .expect("a range column's element always has a range type")
                .desc();
            match iv {
                // A bare string literal adapts to the range context via `range_in` (the same
                // string-adapts-to-context rule array/bytea/uuid use — spec/design/ranges.md §5).
                InsertValue::Lit(Literal::Text(s), _) => {
                    Ok(Value::Range(coerce_string_to_range(s, desc, iz)?))
                }
                InsertValue::Lit(Literal::Null, _) => Ok(Value::Null),
                InsertValue::Param(nn) => Ok(bound[(*nn as usize) - 1].clone()),
                InsertValue::Lit(_, _) => Err(type_error(
                    "cannot assign a scalar value to a range column".to_string(),
                )),
                InsertValue::Array(_) => Err(type_error(
                    "cannot assign an array value to a range column".to_string(),
                )),
                InsertValue::Row(_) => Err(type_error(
                    "cannot assign a record value to a range column".to_string(),
                )),
                InsertValue::Default => Err(EngineError::new(
                    SqlState::SyntaxError,
                    "DEFAULT is not allowed inside ROW(...)",
                )),
                // Only a top-level slot is a general expression; the caller evaluates it.
                InsertValue::Expr(_) => {
                    unreachable!("a VALUES expression slot is evaluated by the caller")
                }
            }
        }
    }
}

/// Parse a text array literal into a `Value::Array` against the element `ColType` via `array_in`
/// (spec/design/array.md §7): each token is coerced to the element type (an unquoted `NULL` token
/// → NULL element). A malformed literal is `22P02`. Used by INSERT (a bare string adapting to an
/// array column) and by the runtime string-literal → array cast.
/// Cast one **non-null array element** value to the target element scalar — the eval kernel of the
/// element-wise `array → other-element-array` cast (spec/design/array.md §7). It runs the *same*
/// per-value conversions the scalar `RExpr::Cast` node does, for the pairs [`scalar_pair_castable`]
/// admits at resolve (numeric↔numeric, text→numeric/bool/uuid, bool↔i32, any scalar→text,
/// uuid↔bytea); an array element has no `numeric(p,s)` typmod (an array type takes no modifier), so
/// every decimal target is the unconstrained form. Overflow traps `22003`, a malformed text element
/// `22P02` — per element, exactly like the scalar cast. The resolver gate guarantees only the
/// admitted `(source, target)` pairs reach here, so the value/target combinations are exhaustive.
/// An intrinsic cast between the `bytes(n)` and `varbytes` classes' preloaded types (`uuid` ⇄
/// `bytea`, jed casts PostgreSQL lacks; casts.toml, types.md §14) into target `h`: the source's raw
/// bytes, exactly `n` of them into `bytes(n)`; any other length traps `22P02` (the wrong-width
/// body — no PG code to match).
pub(crate) fn cast_between_byte_classes(
    v: Value,
    h: &crate::host_type::HostEntry,
) -> Result<Value> {
    let body = match v {
        Value::Bytea(b) => b,
        Value::Uuid(u) => u.to_vec(),
        _ => unreachable!("a byte-class cast operand is a uuid or bytea (resolver-gated)"),
    };
    if let Some(n) = h.layout.bytes_width()
        && body.len() != n
    {
        return Err(EngineError::new(
            SqlState::InvalidTextRepresentation,
            format!(
                "invalid length for type {}: {} bytes (expected {n})",
                h.name,
                body.len()
            ),
        ));
    }
    Ok(crate::host_type::host_value_of(h, body))
}

/// A cast into a built-in type with no scalar member whose values are inline (`json`,
/// builtin-registration.md §3.6 item 5): casts.toml's casts into it (`text`, `bpchar`, `jsonb →
/// json`) are PostgreSQL's I/O casts (json.md §6.1), the source's text read by the type's input
/// (22P02 on malformed text): text validates and keeps its bytes, a bpchar is read as its padded
/// string, jsonb renders its canonical form — a growth kernel, escapes can expand strings (cost.md
/// §8.1), charged unless the operand is `constant`. A codec with a session input reads the text by
/// it under the session's casing table `casing`, metered (text → jsonpath compiles per row, charged
/// as `jsonpath_compile`, jsonpath.md §7; 42601 malformed). A value of the type itself is the
/// identity.
pub(crate) fn cast_into_entry(
    v: Value,
    h: &crate::host_type::HostEntry,
    constant: bool,
    casing: Option<&crate::collation::PropertyTable>,
    m: &mut Meter,
) -> Result<Value> {
    if h.value_kind.is_some_and(|k| k.holds(&v)) {
        return Ok(v);
    }
    if let (Some(input), Some(k)) = (h.session_input, h.value_kind) {
        let (Value::Text(s) | Value::Bpchar(s)) = v else {
            unreachable!("resolver admits only casts.toml's casts into an inline entry")
        };
        return Ok(k.string_value(input(&s, casing, Some(m))?));
    }
    match v {
        // text, bpchar or json into jsonb (or text, bpchar into json): the entry's input, unmetered
        // (json.md §6.1).
        Value::Text(s) | Value::Bpchar(s) | Value::Json(s) => crate::host_type::parse_host(h, &s),
        Value::Jsonb(n) => {
            // jsonb_out's canonical text is well-formed json, so the input's check is skipped.
            let out = crate::host_type::InlineKind::Json.string_value(json::jsonb_out(&n));
            if !constant {
                charge_output(m, &out)?;
            }
            Ok(out)
        }
        _ => unreachable!("resolver admits only casts.toml's casts into an inline entry"),
    }
}

pub(crate) fn cast_array_element(
    v: Value,
    target: ScalarType,
    env: &EvalEnv,
    m: &mut Meter,
) -> Result<Value> {
    // A bpchar element (bpchar.md §6): to text strips, to bpchar keeps, to any other type reads
    // its padded string.
    let v = match v {
        Value::Bpchar(s) if target.is_text() => Value::Text(crate::value::bpchar_trim(&s).into()),
        Value::Bpchar(s) if !target.is_bpchar() => Value::Text(s),
        v => v,
    };
    match v {
        v if target.is_text() => Ok(Value::Text(scalar_to_text(v, env, m)?)),
        v if target.is_bpchar() => Ok(Value::Bpchar(scalar_to_text(v, env, m)?)),
        Value::Int(n) => {
            if target.is_bool() {
                Ok(Value::Bool(n != 0))
            } else if target.is_decimal() {
                Ok(Value::Decimal(Decimal::from_i64(n)))
            } else if target.is_float() {
                Ok(int_to_float(n, target))
            } else if target.in_range(n) {
                Ok(Value::Int(n))
            } else {
                Err(overflow(target))
            }
        }
        Value::Decimal(d) => {
            if target.is_decimal() {
                Ok(Value::Decimal(d))
            } else if target.is_float() {
                decimal_to_float(&d, target)
            } else {
                let v = d.to_i64_round().ok_or_else(|| overflow(target))?;
                if target.in_range(v) {
                    Ok(Value::Int(v))
                } else {
                    Err(overflow(target))
                }
            }
        }
        Value::Float32(f) => cast_from_float(f as f64, target, None),
        Value::Float64(f) => cast_from_float(f, target, None),
        Value::Bool(b) => {
            if target.is_bool() {
                Ok(Value::Bool(b))
            } else {
                Ok(Value::Int(i64::from(b)))
            }
        }
        Value::Text(s) if target.is_bool() => Ok(Value::Bool(parse_bool_literal(&s)?)),
        Value::Text(s) if target.is_decimal() => Ok(Value::Decimal(parse_decimal_literal(&s)?)),
        Value::Text(s) if target == ScalarType::Float32 => {
            Ok(Value::Float32(parse_f32_literal(&s)?))
        }
        Value::Text(s) if target.is_float() => Ok(Value::Float64(parse_f64_literal(&s)?)),
        Value::Text(s) => Ok(Value::Int(parse_int_literal(&s, target)?)),
        _ => unreachable!("resolver admits only the scalar_pair_castable element pairs (§7)"),
    }
}

/// Render one non-null scalar as text — the `* → text` cast (spec/types/casts.toml, types.md §5).
/// Every type uses its own output form, the same text a result cell renders (`Value::render`),
/// except `timestamptz`, which renders in the SESSION zone (timezones.md §9.5) and charges the
/// `timezone` unit for a finite instant (±infinity consult no zone). Shared by the scalar cast and
/// the element-wise `T[] → text[]` cast.
pub(crate) fn scalar_to_text(v: Value, env: &EvalEnv, m: &mut Meter) -> Result<String> {
    use crate::timestamp::{NEG_INFINITY, POS_INFINITY};
    match v {
        Value::Text(s) | Value::Bpchar(s) | Value::Json(s) | Value::JsonPath(s) => Ok(s),
        Value::Timestamptz(mc) => {
            if mc != NEG_INFINITY && mc != POS_INFINITY {
                m.charge(COSTS.timezone);
                m.guard()?;
            }
            crate::timestamp::render_timestamptz_in(mc, &env.exec.session.time_zone)
        }
        // A host type naming timestamptz_io renders as timestamptz does (builtin-registration.md
        // §7 step 6c item 6c).
        Value::Host(h) if h.ty.zone_output => {
            let mc = h.as_int().unwrap_or_default();
            if mc != NEG_INFINITY && mc != POS_INFINITY {
                m.charge(COSTS.timezone);
                m.guard()?;
            }
            crate::timestamp::render_timestamptz_in(mc, &env.exec.session.time_zone)
        }
        v => Ok(v.render()),
    }
}

/// Whether jed admits an element-wise `array → other-element-array` cast from source element scalar
/// `from` to target element scalar `to` (spec/design/array.md §7). Mirrors the scalar cast matrix
/// (spec/types/casts.toml) for the pairs an array element can take: numeric↔numeric, text→numeric/
/// boolean, boolean⇄i32, any scalar→text. A host element (uuid included) is
/// `resolve_host_array_cast`'s (host-types.md §5). The identity (`from == to`) is handled by the
/// caller (it needs no cast node). A pair outside this set is rejected `0A000` at resolve.
pub(crate) fn scalar_pair_castable(from: ScalarType, to: ScalarType) -> bool {
    let numeric = |t: ScalarType| t.is_integer() || t.is_decimal() || t.is_float();
    if numeric(from) && numeric(to) {
        return true; // numeric ↔ numeric (int/decimal/float in any combination)
    }
    if from.is_text_like() && (numeric(to) || to.is_bool()) {
        return true; // text / bpchar → numeric / boolean (the runtime text cast slices)
    }
    if from.is_bool() && to == ScalarType::Int32 {
        return true; // boolean → i32 (the boolean cast slice — i32 only)
    }
    if from == ScalarType::Int32 && to.is_bool() {
        return true; // i32 → boolean
    }
    if to.is_text_like() {
        // any scalar → text / bpchar (each type's output form — the scalar text cast; bpchar.md §6)
        return true;
    }
    false
}

pub(crate) fn coerce_string_to_array(s: &str, elem: &ColType, iz: &InputZone) -> Result<Value> {
    coerce_string_to_array_under(s, elem, None, iz)
}

/// [`coerce_string_to_array`] with a host element read under the host typmod `tm` (`None`: none)
/// by its type's typmod input, when it has one (host-types.md §2.5), in place of its input and
/// `typmod_apply`.
pub(crate) fn coerce_string_to_array_under(
    s: &str,
    elem: &ColType,
    tm: Option<i32>,
    iz: &InputZone,
) -> Result<Value> {
    // Each element converts as it is read (spec/design/error-fields.md §9.9.2): a NULL token is a
    // NULL element; a scalar goes through the string-literal coercion, a composite through
    // record_in (array-of-composite, spec/design/array.md §12 AC1).
    let typmod_input = match (tm, elem) {
        (Some(tm), ColType::Host(h)) if h.entry.has_typmod_input() => Some((&h.entry, tm)),
        _ => None,
    };
    read_array_values(s, &mut |t| match typmod_input {
        Some((e, tm)) => crate::host_type::read_typmod_input(e, &t, tm, Some(iz), None),
        None => coerce_array_element_text(&t, elem, iz),
    })
}

fn read_array_values(s: &str, convert: &mut dyn FnMut(String) -> Result<Value>) -> Result<Value> {
    let parsed = crate::value::parse_array_literal(s, &mut |tok| match tok {
        Some(t) => convert(t),
        None => Ok(Value::Null),
    })?;
    Ok(Value::Array(ArrayVal {
        dims: parsed.dims,
        lbounds: parsed.lbounds,
        elements: parsed.elements,
    }))
}

/// A character field read by record_in takes its declared length at input (composite.md §8).
/// Check each array element as it is read, before a later malformed token can mask its error.
pub(crate) fn read_record_character(
    text: String,
    ty: &ColType,
    tm: Typmod,
    name: &str,
    iz: &InputZone,
) -> Result<Value> {
    let read = |s, ty| coerce_for_store(Value::Text(s), ty, tm, false, name, iz);
    match ty {
        ColType::Array(elem) => read_array_values(&text, &mut |s| read(s, elem)),
        _ => read(text, ty),
    }
}

/// Coerce one array-element text token to a `Value` against the element `ColType` (the `array_in`
/// per-element step, spec/design/array.md §7): a scalar via the same string-literal coercion the
/// scalar typed-literal path uses; a **composite** element via `record_in` (recursive — the
/// array-of-composite quoting nests, §12 AC1 / §7). Self-contained over the resolved `ColType`, so
/// no catalog re-walk (the [`ColType`] design intent). A nested-array element token would recurse,
/// but array-of-array is not a jed type, so it is unreachable in v1.
pub(crate) fn coerce_array_element_text(
    tok: &str,
    elem: &ColType,
    iz: &InputZone,
) -> Result<Value> {
    match elem {
        ColType::Scalar(s) => {
            let (node, _) = coerce_string_literal(tok, *s, Typmod::NONE, iz)?;
            rexpr_const_to_value(&node)
        }
        ColType::Composite { name, fields } => coerce_record_text(tok, name, fields, iz),
        ColType::Enum(t) => Ok(Value::Enum(t.parse(tok)?)),
        ColType::Host(e) => crate::host_type::parse_host_in(&e.entry, tok, Some(iz)),
        ColType::Array(inner) => coerce_string_to_array(tok, inner, iz),
        // A range element token is unreachable: array-of-range is not a storable jed type (R2),
        // so an array element ColType is never a range.
        ColType::Range(_) => {
            unreachable!("array-of-range is not a storable type (ranges.md §2)")
        }
        ColType::FixedDecimal { .. } => {
            unreachable!("the fixed-width decimal form is a table column's, never an element's")
        }
    }
}

/// `record_in` over a self-contained composite `ColType` (the inverse of `record_out`): the token is
/// the composite's own `(f1,f2,…)` text, tokenized by the shared `value::parse_record_tokens` and
/// recursively coerced per field. Mirrors [`coerce_string_to_composite`] but produces a `Value`
/// directly and walks `ColType` (so it needs no `Engine`). A bad shape / field count is `22P02`.
pub(crate) fn coerce_record_text(
    text: &str,
    name: &str,
    fields: &[crate::catalog::ColField],
    iz: &InputZone,
) -> Result<Value> {
    let malformed = || {
        EngineError::new(
            SqlState::InvalidTextRepresentation,
            format!("malformed record literal: \"{text}\" for type {name}"),
        )
    };
    let tokens = crate::value::parse_record_tokens(text).ok_or_else(malformed)?;
    if tokens.len() != fields.len() {
        return Err(malformed());
    }
    let mut vals = Vec::with_capacity(tokens.len());
    for (tok, f) in tokens.into_iter().zip(fields.iter()) {
        match tok {
            None => vals.push(Value::Null),
            Some(s) if f.varchar_len.is_some() => vals.push(read_record_character(
                s,
                &f.ty,
                Typmod::of_col_field(f),
                &f.name,
                iz,
            )?),
            Some(s) => vals.push(match &f.ty {
                ColType::Scalar(sc) => {
                    let (node, _) = coerce_string_literal(&s, *sc, Typmod::of_col_field(f), iz)?;
                    rexpr_const_to_value(&node)?
                }
                ColType::Composite {
                    name: n2,
                    fields: f2,
                } => coerce_record_text(&s, n2, f2, iz)?,
                ColType::Enum(t) => Value::Enum(t.parse(&s)?),
                // A built-in's token is read under the field's typmod (an interval's qualifier,
                // interval.md §6.1), as its scalar's was.
                ColType::Host(e) => crate::host_type::read_under_typmod(
                    &e.entry,
                    &s,
                    &Typmod::of_col_field(f),
                    Some(iz),
                )?,
                ColType::Array(inner) => cast_array_typmod(
                    coerce_string_to_array(&s, inner, iz)?,
                    Typmod::of_col_field(f),
                )?,
                ColType::FixedDecimal { .. } => {
                    unreachable!(
                        "the fixed-width decimal form is a table column's, never a field's"
                    )
                }
                // A range-typed field: the token is a range text literal (`range_in`).
                ColType::Range(elem) => {
                    let desc = crate::range::RangeElem::of_col(elem)
                        .expect("a range field's element always has a range type")
                        .desc();
                    Value::Range(coerce_string_to_range(&s, desc, iz)?)
                }
            }),
        }
    }
    Ok(Value::Composite(vals))
}

/// Extract the `Value` from a constant `RExpr` (the const nodes `coerce_string_literal` produces).
pub(crate) fn rexpr_const_to_value(node: &RExpr) -> Result<Value> {
    Ok(match node {
        RExpr::ConstNull => Value::Null,
        RExpr::ConstInt(n) => Value::Int(*n),
        RExpr::ConstBool(b) => Value::Bool(*b),
        RExpr::ConstText(s) => Value::Text(s.clone()),
        RExpr::ConstBpchar(s) => Value::Bpchar(s.clone()),
        RExpr::ConstDecimal(d) => Value::Decimal(d.clone()),
        RExpr::ConstFloat32(f) => Value::Float32(*f),
        RExpr::ConstFloat64(f) => Value::Float64(*f),
        RExpr::ConstEnum(e) => Value::Enum(std::sync::Arc::clone(e)),
        RExpr::ConstHost(v) => v.clone(),
        RExpr::ConstTimestamp(m) => Value::Timestamp(*m),
        RExpr::ConstTimestamptz(m) => Value::Timestamptz(*m),
        RExpr::ConstDate(d) => Value::Date(*d),
        RExpr::ConstTime(t) => Value::Time(*t),
        RExpr::ConstInterval(iv) => Value::Interval(*iv),
        RExpr::ConstJson(s) => Value::Json(s.clone()),
        RExpr::ConstJsonPath(s) => Value::JsonPath(s.clone()),
        RExpr::ConstJsonb(n) => Value::Jsonb((**n).clone()),
        RExpr::ConstRange(range) => Value::Range((**range).clone()),
        _ => return Err(type_error("non-constant array element literal".to_string())),
    })
}
