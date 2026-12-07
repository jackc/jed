//! Host type modifiers (spec/design/host-types.md §2.5, layout-classes.md §13.5; mirrors impl/go
//! host_typmod.go). A type registered [`with_typmod`](crate::HostType::with_typmod) /
//! [`with_int_typmod`](crate::HostType::with_int_typmod) takes PostgreSQL's typmod: `bounded(3)`
//! runs `typmod_in` over the written modifiers to an `i32`, which a declared use records in its
//! type ([`HostTypeRef::typmod`](crate::host_type::HostTypeRef), persisted in the descriptor, §8)
//! and an expression carries in its [`Typmod::host`]. `typmod_apply` coerces a value to it where
//! PostgreSQL applies a length coercion: a store into a column, field, domain base or array element
//! declared with it (explicit false), and an explicit cast or typed literal naming it (explicit
//! true, the [`RExpr::HostTypmod`] node). Comparison, unification and matching ignore it.

use super::*;
use crate::host_type::{HostTypeEntry, HostTypmodApplyFn};
pub(crate) use crate::host_type::{host_typmod_name, host_typmod_of};

/// `ty` with its host type (or an array's host element) carrying typmod `tm`. A `None` `tm`, or a
/// type with no host leaf (or a preloaded one), returns `ty` unchanged.
pub(crate) fn with_host_typmod(ty: Type, tm: Option<i32>) -> Type {
    let Some(tm) = tm else {
        return ty;
    };
    match ty {
        Type::Array(elem) => Type::Array(Box::new(with_host_typmod(*elem, Some(tm)))),
        Type::Host(mut h) if !h.preloaded() => {
            h.typmod = Some(tm);
            Type::Host(h)
        }
        other => other,
    }
}

/// Read the type modifier `tm` written after host type `e`'s name (host-types.md §2.5): `None` for
/// none; `0A000` when `e` takes none (§2, as on a built-in type that takes none); else `typmod_in`
/// over the modifiers, its error raised as is, and a negative typmod `22023`. A modifier already
/// read (`tm.host_typmod`, a resolved type spelled back) is taken as is.
pub(crate) fn host_typmod_in(e: &HostTypeEntry, tm: &Option<TypeMod>) -> Result<Option<i32>> {
    let Some(tm) = tm else {
        return Ok(None);
    };
    let Some(fns) = &e.typmod else {
        return Err(EngineError::new(
            SqlState::FeatureNotSupported,
            format!("a type modifier is not supported for type {}", e.name),
        ));
    };
    if let Some(h) = tm.host_typmod {
        return Ok(Some(h));
    }
    let mods: Vec<i64> = tm.precision.into_iter().chain(tm.scale).collect();
    let v = (fns.input)(&mods)?;
    if v < 0 {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!("typmod_in for type {} returned a negative typmod", e.name),
        ));
    }
    Ok(Some(v))
}

/// A declared host type `ut` (a `user_type` result) written with modifier `tm`: `ut` carrying its
/// typmod. `Ok(None)` when `ut` is no (registered, non-preloaded) host type, leaving the caller its
/// own rule for a modifier on a database type.
pub(crate) fn host_decl_type(ut: &Type, tm: &Option<TypeMod>) -> Result<Option<Type>> {
    let Type::Host(h) = ut else {
        return Ok(None);
    };
    let Some(e) = &h.entry else {
        return Ok(None);
    };
    if e.preloaded() {
        return Ok(None);
    }
    let htm = host_typmod_in(e, tm)?;
    Ok(Some(with_host_typmod(ut.clone(), htm)))
}

/// Resolve the element of a declaration `elem[]` written with modifier `tm` (array.md §13): a host
/// element that registers a typmod takes it into its type; any other element's typmod is
/// [`array_element_typmod`]'s.
pub(crate) fn decl_array_elem(elem: Type, tm: &Option<TypeMod>) -> Result<(Type, Typmod)> {
    if tm.is_some()
        && let Type::Host(h) = &elem
        && let Some(e) = &h.entry
        && e.has_typmod()
    {
        let htm = host_typmod_in(e, tm)?;
        return Ok((with_host_typmod(elem, htm), Typmod::NONE));
    }
    let etm = array_element_typmod(&elem, tm)?;
    Ok((elem, etm))
}

/// Coerce `v`, a value of host type `e` (or NULL), to typmod `tm` by `typmod_apply`
/// (host-types.md §2.5). Its error is raised as a host function's is; a result its class cannot
/// hold is the class's error (`22003` for an integer, `22000` for a `bytes(n)` of the wrong width).
pub(crate) fn apply_host_typmod(e: &HostEntry, v: Value, tm: i32, explicit: bool) -> Result<Value> {
    let Value::Host(h) = &v else {
        return Ok(v);
    };
    if e.unavailable.is_some() {
        return Err(e.unavailable_err());
    }
    let Some(fns) = &e.typmod else {
        return Ok(v);
    };
    match &fns.apply {
        HostTypmodApplyFn::Int(apply) => {
            let n = apply(h.as_int().unwrap_or_default(), tm, explicit)?;
            e.check_int(n)?;
            Ok(crate::host_type::host_int_value_of(e, n))
        }
        HostTypmodApplyFn::Bytes(apply) => {
            let body = apply(h.bytes().unwrap_or_default(), tm, explicit)?;
            e.check_bytes(body.len())?;
            Ok(crate::host_type::host_value_of(e, body))
        }
    }
}

/// Wrap `node`, a value of host type `e` (or an array of one when `array`), in the explicit
/// coercion to typmod `tm` (a cast or typed literal naming `e(m)`, host-types.md §2.5) — unless the
/// expression already has that typmod (`have`, its [`derive_typmod`]), which PostgreSQL does not
/// re-apply, or is a constant NULL.
pub(crate) fn host_typmod_node(
    node: RExpr,
    e: &HostEntry,
    tm: Option<i32>,
    have: Typmod,
    array: bool,
) -> RExpr {
    let Some(tm) = tm else {
        return node;
    };
    if matches!(node, RExpr::ConstNull) || have.host == Some(tm) {
        return node;
    }
    RExpr::HostTypmod {
        inner: Box::new(node),
        entry: e.clone(),
        array,
        typmod: tm,
        explicit: true,
    }
}

/// Evaluate an [`RExpr::HostTypmod`] node's coercion of `v`: one `operator_eval` per `typmod_apply`
/// call — per non-NULL element of an array (cost.md §3, host-types.md §2.5).
pub(crate) fn eval_host_typmod(
    e: &HostEntry,
    tm: i32,
    explicit: bool,
    v: Value,
    m: &mut Meter,
) -> Result<Value> {
    match v {
        Value::Null => Ok(Value::Null),
        Value::Array(a) => {
            let mut out = Vec::with_capacity(a.elements.len());
            for el in a.elements {
                if matches!(el, Value::Null) {
                    out.push(el);
                    continue;
                }
                m.charge(COSTS.operator_eval);
                out.push(apply_host_typmod(e, el, tm, explicit)?);
            }
            Ok(Value::Array(crate::value::ArrayVal {
                dims: a.dims,
                lbounds: a.lbounds,
                elements: out,
            }))
        }
        v => {
            m.charge(COSTS.operator_eval);
            apply_host_typmod(e, v, tm, explicit)
        }
    }
}

/// Apply a declared typmod to a value stored into a host column, field, domain base or array
/// element (explicit false), recording the call on `iz` for the store's meter.
pub(crate) fn store_host_typmod(
    v: Value,
    e: &HostEntry,
    tm: Option<i32>,
    iz: &InputZone,
) -> Result<Value> {
    let Some(tm) = tm else {
        return Ok(v);
    };
    if !matches!(v, Value::Host(_)) {
        return Ok(v);
    }
    iz.note_host_apply();
    apply_host_typmod(e, v, tm, false)
}

/// Charge `m` one `operator_eval` per host `typmod_apply` call a store made through `iz`
/// (host-types.md §2.5).
pub(crate) fn charge_host_applies(iz: &InputZone, m: &mut Meter) {
    for _ in 0..iz.take_host_applies() {
        m.charge(COSTS.operator_eval);
    }
}

impl Engine {
    /// Run a store `f` under `meter` (host-types.md §2.5): each host `typmod_apply` call it makes
    /// charges one `operator_eval`, whether or not the store succeeds — Go's `meteredInputZone`.
    pub(crate) fn metered_store<T>(
        &self,
        meter: &mut Meter,
        f: impl FnOnce(&InputZone) -> Result<T>,
    ) -> Result<T> {
        let iz = self.input_zone();
        let out = f(&iz);
        charge_host_applies(&iz, meter);
        out
    }
}
