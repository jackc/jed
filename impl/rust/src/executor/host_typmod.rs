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
use crate::host_type::{HostTypeEntry, HostTypmodApplyFn, HostTypmodReader};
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
            if let Some(e) = h.entry.as_ref().filter(|e| e.class_rule.is_some())
                && let Some(layout) = e.use_layout(Some(tm))
            {
                // The use stores in its typmod's class (layout-classes.md §13.7 7i item 3): the
                // descriptor records it, and every byte rule reads it from the reference.
                // `host_typmod_in` checked the rule.
                h.layout = layout;
            }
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
    let v = match &fns.input {
        HostTypmodReader::Integer(input) => {
            if tm.identifiers.is_some() {
                return Err(EngineError::new(
                    SqlState::SyntaxError,
                    "expected an integer type modifier",
                ));
            }
            let mods: Vec<i64> = tm.precision.into_iter().chain(tm.scale).collect();
            input(&mods)?
        }
        HostTypmodReader::Text(input) => input(&tm.modifier_text(false))?,
    };
    if v < 0 {
        return Err(EngineError::new(
            SqlState::InvalidParameterValue,
            format!("typmod_in for type {} returned a negative typmod", e.name),
        ));
    }
    // The class rule runs where typmod_in does, and its result is checked there (layout-classes.md
    // §13.7 7i item 2).
    e.check_class_rule(v)?;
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
        // A float, decimal, interval or jsonb class's typmod_apply, over its class's built-in value
        // (builtin-registration.md §7 step 6c item 6d); a decimal result is checked against its
        // class's limits.
        HostTypmodApplyFn::Class(_, apply) => {
            crate::host_class_lanes::apply_class_typmod(e, apply, h, tm, explicit)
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

/// The cast of text `node` to host type `e` written with typmod `tm` when `e` has a typmod input
/// (host-types.md §2.5): one [`RExpr::HostTypmod`] node over the text, which its typmod input reads
/// ([`eval_host_typmod`]), in place of the I/O cast and `typmod_apply`.
pub(crate) fn host_typmod_input_node(node: RExpr, e: &HostEntry, tm: i32) -> RExpr {
    RExpr::HostTypmod {
        inner: Box::new(node),
        entry: e.clone(),
        array: false,
        typmod: tm,
        explicit: true,
    }
}

/// Evaluate an [`RExpr::HostTypmod`] node's coercion of `v`: one `operator_eval` per `typmod_apply`
/// call — per non-NULL element of an array (cost.md §3, host-types.md §2.5). Text (a
/// [`host_typmod_input_node`]'s operand) is read by the type's typmod input under the typmod, in the
/// session of `iz` when the input reads one, charged two `operator_eval`: the I/O cast and the
/// typmod call it replaces.
pub(crate) fn eval_host_typmod(
    e: &HostEntry,
    tm: i32,
    explicit: bool,
    v: Value,
    iz: Option<&InputZone>,
    m: &mut Meter,
) -> Result<Value> {
    match v {
        Value::Null => Ok(Value::Null),
        Value::Text(s) | Value::Bpchar(s) => {
            m.charge(2 * COSTS.operator_eval);
            let iz = iz.filter(|_| e.typmod_reads_session());
            crate::host_type::read_typmod_input(e, &s, tm, iz, Some(m))
        }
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

/// Charge `m` one `operator_eval` per host `typmod_apply` call or typmod-input read a store made
/// through `iz` (host-types.md §2.5), and what a session-reading input it ran charged (§5.1).
pub(crate) fn charge_host_applies(iz: &InputZone, m: &mut Meter) {
    for _ in 0..iz.take_host_applies() {
        m.charge(COSTS.operator_eval);
    }
    let units = iz.take_host_charges();
    if units > 0 {
        m.charge(units);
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

/// A key column's host use when a class rule makes the class it stores in differ from its type's
/// registered class (layout-classes.md §13.7 7i item 6). A probe value of the type — a constant, a
/// parameter, an outer or sibling row's column — is keyed into the use's class, and one the class
/// cannot hold matches nothing or moves its bound ([`HostKeyUse::probe`]). `None` for every other
/// key column ([`host_key_use`]), whose probes key by the value's own class as before.
#[derive(Clone, Copy, Debug)]
pub(crate) struct HostKeyUse {
    layout: crate::host_type::HostLayout,
}

/// What a probe of a [`HostKeyUse`] keys to.
pub(crate) enum HostProbe {
    /// The key in the use's class and the term's inclusivity there.
    Key(Vec<u8>, bool),
    /// No value of the class satisfies the term.
    Empty,
    /// Every value of the class satisfies the term, so it bounds nothing.
    Drop,
}

/// The key use of a bare host column of type `ty`: `None` unless its use's recorded class differs
/// from its bound type's registered class.
pub(crate) fn host_key_use(ty: &Type) -> Option<HostKeyUse> {
    let Type::Host(h) = ty else {
        return None;
    };
    let e = h.entry.as_ref()?;
    if e.unavailable.is_some()
        || (h.layout.code == e.layout.code && h.layout.width == e.layout.width)
    {
        return None;
    }
    Some(HostKeyUse { layout: h.layout })
}

impl HostKeyUse {
    /// Key `v`, a non-NULL value of the column's type, as the source of a bound term `col op v`
    /// (layout-classes.md §13.7 7i item 6). A value the class holds keeps `op`'s own inclusivity.
    /// For an integer class, an equality outside the range, a lower bound above it and an upper
    /// bound below it are empty; a lower bound below it and an upper bound above it drop. For
    /// `bytes(n)`, an equality of another length is empty, and a bound `b` of another length moves
    /// whatever its inclusivity: a lower bound shorter than `n` to `b ‖ 0x00…` inclusive, a longer one
    /// to `b[:n]` exclusive; an upper bound shorter than `n` to `b ‖ 0x00…` exclusive, a longer one
    /// to `b[:n]` inclusive. Each keeps exactly the rows the value comparison keeps.
    pub(crate) fn probe(&self, v: &crate::host_type::HostValue, op: CmpOp) -> HostProbe {
        let inc = matches!(op, CmpOp::Eq | CmpOp::Ge | CmpOp::Le);
        let lower = matches!(op, CmpOp::Gt | CmpOp::Ge);
        if let Some(n) = v.as_int() {
            let carrier = self.layout.carrier();
            if carrier.in_range(n) {
                return HostProbe::Key(crate::encoding::encode_int(carrier, n), inc);
            }
            let above = n > 0;
            return match op {
                CmpOp::Eq => HostProbe::Empty,
                _ if lower == above => HostProbe::Empty,
                _ => HostProbe::Drop,
            };
        }
        let b = v.bytes().unwrap_or_default();
        match self.layout.bytes_width() {
            Some(w) if b.len() == w => HostProbe::Key(b.to_vec(), inc),
            Some(_) if op == CmpOp::Eq => HostProbe::Empty,
            Some(w) if b.len() < w => {
                let mut key = b.to_vec();
                key.resize(w, 0);
                HostProbe::Key(key, lower)
            }
            Some(w) => HostProbe::Key(b[..w].to_vec(), !lower),
            // varbytes: every value fits, keyed as a varbytes body.
            None => HostProbe::Key(crate::encoding::encode_terminated(b), inc),
        }
    }

    /// Whether the use's class holds `v`, a non-NULL value of the column's type: the only probe
    /// values an equality-only key (a GIN element, the scalar `=` GiST opclass) can match.
    pub(crate) fn fits(&self, v: &crate::host_type::HostValue) -> bool {
        self.layout.holds(v)
    }
}
