//! The reserved component's scalar functions resolved through the host signature matcher
//! (builtin-registration.md §7 step 6c item 3). Every catalog.toml function row an engine kernel
//! implements is registered once per process through the public `register_function`, naming its
//! kernel (`RESERVED_FUNCTION_ROWS`, [`ReservedTier::function_registrations`]); a call of one of
//! those names is matched by the same passes as a host function's — the exact signature, the
//! argument-coercion pass and the bare-string-literal retry — with the reserved registrations as
//! the earliest tier (D1). A chosen reserved registration binds its kernel's built-in node, adopting
//! its arguments as jed's functions always have ([`bind_reserved_call`]). Mirrors
//! impl/go/reserved_functions.go.

use super::*;
use crate::extension::{HostFunction, Volatility};

/// A reserved registration as one of its call forms reaches it (builtin-registration.md §7 step 6c
/// item 4): the registration (`decl`), with its argument types and generic signature in the call's
/// argument order — the registration's own for a form passing the arguments as declared, else the
/// form's (a VARIADIC spread, a default, named notation).
#[derive(Clone, Copy)]
pub(crate) struct ReservedView<'a> {
    pub(crate) decl: &'a HostFunction,
    pub(crate) arg_types: &'a [SigType],
    pub(crate) generic: Option<&'a GenericSig>,
}

impl<'a> ReservedView<'a> {
    /// The view of reserved form `form`; `None` for a host function's form.
    pub(crate) fn of(form: &'a HostCallForm) -> Option<Self> {
        form.entry.map(|decl| ReservedView {
            decl,
            arg_types: &form.arg_types,
            generic: form.generic.as_deref(),
        })
    }

    /// The view of registration `decl` as declared.
    pub(crate) fn decl(decl: &'a HostFunction) -> Self {
        ReservedView {
            decl,
            arg_types: &decl.arg_types,
            generic: decl.generic.as_deref(),
        }
    }
}

/// The first reserved form whose every slot is its argument's type as written, a family slot any
/// member's: the exact step of the matcher over the reserved tier, which precedes every host form's
/// (a tie goes to the earliest tier, D1 item 2).
pub(crate) fn reserved_exact_form(forms: &[HostCallForm], tys: &[ResolvedType]) -> Option<usize> {
    forms
        .iter()
        .position(|f| ReservedView::of(f).is_some_and(|v| entry_admits_exactly(v, tys)))
}

/// Whether registration view `v`'s slots each admit the type of `tys` at no conversion: a family
/// slot any of its members, an exact slot its own type, a fixed container slot (`jsonb_set`'s
/// `text[]` path) its own type, a polymorphic slot a typed argument of its kind, the slots binding
/// one type variable ([`match_poly`]; `lower(anyrange)`, builtin-registration.md §7 step 6c item
/// 4). An `"any"` slot binds no type variable: each of its arguments is of its own type.
pub(crate) fn entry_admits_exactly(v: ReservedView, tys: &[ResolvedType]) -> bool {
    if v.arg_types.len() != tys.len() {
        return false;
    }
    let exactly = |sig: &SigType, t: &ResolvedType| {
        !matches!(t, ResolvedType::Null) && sig_of_resolved(t).as_ref() == Some(sig)
    };
    let Some(g) = v.generic else {
        return std::iter::zip(v.arg_types, tys).all(|(sig, t)| exactly(sig, t));
    };
    let mut poly = 0;
    for (sl, t) in std::iter::zip(&g.slots, tys) {
        let admits = if sl.kind == GenSlotKind::Family {
            family_matches(sl.family, t)
        } else if sl.polymorphic() {
            if sl.kind != GenSlotKind::Any {
                poly += 1;
            }
            poly_slot_admits(sl.kind, t)
        } else if let Some(ct) = &sl.ctype {
            ct == t
        } else {
            exactly(&sl.sig, t)
        };
        if !admits {
            return false;
        }
    }
    poly < 2 || match_poly(&entry_families(v), tys).is_some()
}

/// Whether registration view `v` has a polymorphic slot binding a type variable (`"any"` binds
/// none: each of its arguments is of its own type).
fn has_poly_slot(v: ReservedView) -> bool {
    v.generic.is_some_and(|g| {
        g.slots
            .iter()
            .any(|sl| sl.polymorphic() && sl.kind != GenSlotKind::Any)
    })
}

/// Whether a typed argument of type `t` is of a polymorphic slot's kind: a range for anyrange, an
/// array for anyarray, an enum for anyenum, any type for anyelement.
fn poly_slot_admits(k: GenSlotKind, t: &ResolvedType) -> bool {
    match k {
        GenSlotKind::AnyRange => matches!(t, ResolvedType::Range(_)),
        GenSlotKind::AnyArray | GenSlotKind::AnyCompatibleArray => {
            matches!(t, ResolvedType::Array(_))
        }
        GenSlotKind::AnyEnum => matches!(t, ResolvedType::Enum(_)),
        _ => !matches!(t, ResolvedType::Null),
    }
}

/// Registration view `v`'s slots as catalog families ([`match_poly`]'s spelling): a polymorphic
/// slot's pseudo-type, another slot's family ("" for none).
fn entry_families(v: ReservedView) -> Vec<&'static str> {
    let g = v.generic.expect("a polymorphic registration is generic");
    g.slots
        .iter()
        .enumerate()
        .map(|(i, sl)| {
            if sl.polymorphic() {
                polymorphic_slot_name(sl.kind)
            } else {
                slot_catalog_name(v, i).unwrap_or("")
            }
        })
        .collect()
}

/// The catalog slot registration view `v`'s slot `i` stands for: a family slot's family, an exact
/// slot's type's ([`sig_catalog_slot`]: a role type's group, a non-role type's name); `None` for a
/// polymorphic or container slot, which an unknown argument does not adopt a type of.
fn slot_catalog_name(v: ReservedView, i: usize) -> Option<&'static str> {
    if let Some(g) = v.generic {
        let sl = &g.slots[i];
        // A generic registration's exact slot carries its type itself (its `arg_types` entry is a
        // placeholder).
        return match sl.kind {
            GenSlotKind::Family => Some(sl.family),
            GenSlotKind::Exact if sl.ctype.is_none() => sig_catalog_slot(&sl.sig),
            _ => None,
        };
    }
    sig_catalog_slot(&v.arg_types[i])
}

/// Bind registration view `v`'s polymorphic slots over the call's arguments (`args`, resolved to
/// `rargs` of types `tys`, both rewritten) as the polymorphic built-ins always have (functions.md
/// §9.1): the typed arguments bind the type variable ([`match_poly`]); an unknown one — a bare NULL,
/// an untyped `$N` or a bare string literal a slot does not take as text (`range_merge(r,
/// '[1,2)')`) — then adopts the bound type, and with none bound the call is 42804
/// ([`poly_unknown_elem`]); an anyenum slot with nothing bound is 42883, as PostgreSQL's
/// `enum_first(unknown)`. An anycompatible argument converts to the common type. Returns the
/// element type (builtin-registration.md §7 step 6c item 4).
#[allow(clippy::too_many_arguments)]
fn settle_reserved_poly(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    v: ReservedView,
    rargs: &mut [RExpr],
    tys: &mut [ResolvedType],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<ResolvedType> {
    let g = v.generic.expect("a polymorphic registration is generic");
    if let Some(elem) = single_poly_elem(g, tys) {
        return Ok(elem);
    }
    adapt_poly_constants(scope, args, g, rargs, tys, agg, params)?;
    let fams = entry_families(v);
    let mut literal = vec![false; tys.len()];
    for (i, sl) in g.slots.iter().enumerate() {
        if !sl.polymorphic()
            || matches!(tys[i], ResolvedType::Null)
            || poly_slot_admits(sl.kind, &tys[i])
        {
            continue;
        }
        if matches!(args[i], Expr::Literal(Literal::Text(_), _)) {
            literal[i] = true;
            tys[i] = ResolvedType::Null;
        }
    }
    // The polymorphic slots alone bind the type variable; a family slot's unknown argument adopts
    // its family afterwards (bind_reserved_call).
    let (pfams, ptys): (Vec<&str>, Vec<ResolvedType>) = std::iter::zip(&g.slots, &fams)
        .zip(tys.iter())
        .filter(|((sl, _), _)| sl.polymorphic())
        .map(|((_, f), t)| (*f, t.clone()))
        .unzip();
    let elem = match_poly(&pfams, &ptys).ok_or_else(|| no_func_overload(name))?;
    if elem.is_none() && g.slots.iter().any(|sl| sl.kind == GenSlotKind::AnyEnum) {
        // No argument names an enum: as PostgreSQL's enum_first(unknown), no function matches.
        return Err(no_func_overload(name));
    }
    let elem = poly_unknown_elem(scope, args, &fams, elem, rargs, tys, params)?
        .expect("an element type once the unknowns are settled");
    for (i, sl) in g.slots.iter().enumerate() {
        if !literal[i] {
            continue;
        }
        let Expr::Literal(Literal::Text(text), pos) = &args[i] else {
            unreachable!("a marked argument is a bare string literal")
        };
        if sl.kind == GenSlotKind::AnyEnum {
            // A label beside an enum argument reads as that enum (enum.md §6).
            let ResolvedType::Enum(et) = &elem else {
                unreachable!("an anyenum slot binds an enum")
            };
            rargs[i] = RExpr::ConstEnum(et.parse(text).map_err(|e| e.with_position(pos.0))?);
            tys[i] = elem.clone();
            continue;
        }
        let bound = match sl.kind {
            GenSlotKind::AnyRange => ResolvedType::Range(Box::new(elem.clone())),
            GenSlotKind::AnyArray | GenSlotKind::AnyCompatibleArray => {
                ResolvedType::Array(Box::new(elem.clone()))
            }
            _ => return Err(no_func_overload(name)),
        };
        let Some((r, t)) = adopt_container_param(scope, &args[i], &bound, params)? else {
            return Err(no_func_overload(name));
        };
        rargs[i] = r;
        tys[i] = t;
    }
    // An anycompatible argument converts to the common type (array_append(i64[], 2.5) is a
    // decimal[]), as the polymorphic built-ins always have (array-functions.md §2.1).
    for (i, slot) in fams.iter().enumerate() {
        let r = std::mem::replace(&mut rargs[i], RExpr::ConstNull);
        rargs[i] = coerce_compatible_arg(r, &tys[i], slot, &elem);
    }
    Ok(elem)
}

/// The element type of a call whose one polymorphic slot's argument is typed and of the slot's
/// kind (`lower(r)`, `array_length(a, 1)`): what [`settle_reserved_poly`] binds, with no unknown to
/// settle, no other constant to adapt and no common type to convert to. `None` otherwise.
fn single_poly_elem(g: &GenericSig, tys: &[ResolvedType]) -> Option<ResolvedType> {
    let mut slots = g
        .slots
        .iter()
        .enumerate()
        .filter(|(_, sl)| sl.polymorphic());
    let (i, sl) = slots.next()?;
    if slots.next().is_some() || !poly_slot_admits(sl.kind, &tys[i]) {
        return None;
    }
    Some(match (sl.kind, &tys[i]) {
        (GenSlotKind::AnyRange, ResolvedType::Range(e))
        | (GenSlotKind::AnyArray | GenSlotKind::AnyCompatibleArray, ResolvedType::Array(e)) => {
            (**e).clone()
        }
        (_, t) => t.clone(),
    })
}

/// Re-resolve the constants in reserved function `g`'s element and array slots (a numeric literal,
/// an `ARRAY[…]` of them) at the element type of its first array argument, as the polymorphic
/// built-ins always have (array-functions.md §2.1): `array_append(f64[], 2)` appends a float,
/// `array_cat(f64[], ARRAY[1, 2])` concatenates floats. A bare `$N` or string literal keeps its own
/// adoption ([`settle_reserved_poly`]).
fn adapt_poly_constants(
    scope: &Scope,
    args: &[Expr],
    g: &GenericSig,
    rargs: &mut [RExpr],
    tys: &mut [ResolvedType],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<()> {
    let array =
        |k: GenSlotKind| matches!(k, GenSlotKind::AnyArray | GenSlotKind::AnyCompatibleArray);
    let Some(i) = g
        .slots
        .iter()
        .zip(tys.iter())
        .position(|(sl, t)| array(sl.kind) && matches!(t, ResolvedType::Array(_)))
    else {
        return Ok(());
    };
    let ResolvedType::Array(e) = &tys[i] else {
        unreachable!()
    };
    let Some(hint) = elem_scalar_hint(e) else {
        return Ok(());
    };
    for (i, sl) in g.slots.iter().enumerate() {
        let element = matches!(
            sl.kind,
            GenSlotKind::AnyElement | GenSlotKind::AnyCompatible
        );
        let a = &args[i];
        if !(element || array(sl.kind))
            || matches!(a, Expr::Param(_, _) | Expr::Literal(Literal::Text(_), _))
            || !hint_sensitive(a)
        {
            continue;
        }
        let (r, t) = resolve(scope, a, Some(hint), agg, params)?;
        rargs[i] = r;
        tys[i] = t;
    }
    Ok(())
}

/// The result type registration view `v` decides over argument types `tys` (in its call order): its
/// fixed type (a scalar member's, or a scalarless built-in's entry: builtin-registration.md §3.6
/// item 5), or its rule's (promoted, same_as_input) over the arguments.
pub(crate) fn reserved_result(v: ReservedView, tys: &[ResolvedType]) -> ResolvedType {
    let Some(g) = v.generic else {
        return builtin_sig_resolved(&v.decl.result);
    };
    match &g.rule {
        GenResultRule::Promoted => {
            let i = g
                .slots
                .iter()
                .position(|sl| sl.kind == GenSlotKind::Family)
                .expect("a promoted result has a family slot");
            resolved_type_of(resolved_scalar_type(&tys[i]))
        }
        GenResultRule::SameAs(i) => resolved_type_of(resolved_scalar_type(&tys[*i])),
        GenResultRule::Fixed(sl) => builtin_sig_resolved(&sl.sig),
        GenResultRule::Poly(_) => unreachable!("a polymorphic result is bind_reserved_call's"),
    }
}

/// Bind a call through reserved form `form` to its registration's kernel's built-in node, over the
/// resolved arguments `rargs` of types `tys` (in the call's order, after the matcher's
/// conversions). An unknown-typed argument first adopts its slot's family (functions.md §9.1): a
/// bare `$N`, or a bare string literal marked in `literals`, is resolved again with that family's
/// type (recording a `$N`'s type, input-converting a literal); a bare NULL stays a NULL node of that
/// type. A fixed container slot (`jsonb_set`'s `text[]` path) is adopted through the container's
/// input, a bare NULL a NULL of it. The kernel's binder then builds the node at the argument types
/// and the result type the registration's rule decides, as the registration's kernel computes it
/// (builtin-registration.md §7 step 6c item 3). A form that is not its registration's parameters as
/// written (a VARIADIC spread, a default, named notation) has its arguments laid back out in
/// declared order for the kernel ([`layout_reserved_args`]); a VARIADIC `"any"` parameter given the
/// VARIADIC keyword (the form's) must be passed an array (42804).
#[allow(clippy::too_many_arguments)]
#[inline(never)]
pub(crate) fn bind_reserved_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    form: &HostCallForm,
    rargs: Vec<RExpr>,
    tys: Vec<ResolvedType>,
    literals: Option<&[bool]>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let c = settle_reserved_call(scope, name, args, form, rargs, tys, literals, agg, params)?;
    let node = bind_reserved_kernel(
        scope, c.kernel, c.args, &c.tys, c.result, c.variadic, params,
    )?;
    Ok((node, c.rt))
}

/// A reserved registration's call settled for its kernel ([`settle_reserved_call`]): the kernel,
/// the arguments in declared order and their types, the result scalar the binder reads (`None` for a
/// polymorphic or container result), whether the VARIADIC keyword passed the array, and the call's
/// result type.
pub(crate) struct SettledCall {
    pub(crate) kernel: &'static crate::kernels_gen::EngineKernelRow,
    pub(crate) args: Vec<RExpr>,
    pub(crate) tys: Vec<ResolvedType>,
    pub(crate) result: Option<ScalarType>,
    pub(crate) variadic: bool,
    pub(crate) rt: ResolvedType,
}

/// [`bind_reserved_call`] up to its kernel's binder: the unknown arguments adopted, the statement's
/// flags noted from the registration's volatility, the result type decided and the arguments laid
/// out in declared order — the kernel call to bind. A set-returning registration's call binds its
/// set kernel from it (host_srf.rs, `bind_reserved_set`).
#[allow(clippy::too_many_arguments)]
#[inline(never)]
pub(crate) fn settle_reserved_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    form: &HostCallForm,
    mut rargs: Vec<RExpr>,
    mut tys: Vec<ResolvedType>,
    literals: Option<&[bool]>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<SettledCall> {
    let v = ReservedView::of(form).expect("a reserved form");
    let e = v.decl;
    let variadic = form.keyword;
    if variadic && e.variadic_any && !matches!(tys.last(), Some(ResolvedType::Array(_))) {
        return Err(variadic_not_array());
    }
    let elem = if has_poly_slot(v) {
        // The polymorphic binding reads the arguments' nodes (adapt_poly_constants,
        // poly_unknown_elem).
        materialize_literals(args, &mut rargs);
        Some(settle_reserved_poly(
            scope, name, args, v, &mut rargs, &mut tys, agg, params,
        )?)
    } else {
        None
    };
    for i in 0..tys.len() {
        let literal = literals.is_some_and(|l| l[i]);
        if !matches!(tys[i], ResolvedType::Null) && !literal {
            continue;
        }
        if let Some(ct) = v.generic.and_then(|g| g.slots[i].ctype.as_ref()) {
            // A fixed container slot: a bare $N or string literal adopts its type through the
            // container's input, a bare NULL is a NULL of it.
            if (literal || matches!(args[i], Expr::Param(_, _)))
                && let Some((r, t)) = adopt_container_param(scope, &args[i], ct, params)?
            {
                rargs[i] = r;
                tys[i] = t;
                continue;
            }
            tys[i] = ct.clone();
            continue;
        }
        let Some(st) = slot_catalog_name(v, i).and_then(slot_param_type) else {
            continue;
        };
        if literal || matches!(args[i], Expr::Param(_, _)) {
            let (r, rt) = resolve_under(scope, &args[i], &st, agg, params)?;
            rargs[i] = r;
            tys[i] = rt;
        } else {
            tys[i] = st;
        }
    }
    // A bare literal no slot read by its own input above is the constant it is as written
    // (resolve_matched_args held it unresolved).
    materialize_literals(args, &mut rargs);
    // date_part('epoch', …) is immutable even over a timestamptz (index-dependencies.md), the
    // constant field refining the row's volatility without erasing either child's dependencies.
    let epoch = name == "date_part"
        && matches!(rargs.first(), Some(RExpr::ConstText(f)) if f.eq_ignore_ascii_case("epoch"));
    params.nonimmutable |= e.volatility != Volatility::Immutable && !epoch;
    params.attempt_unsafe |= e.volatility == Volatility::Volatile;
    let k = e
        .ekernel
        .expect("a reserved function names an engine kernel");
    // The result: a polymorphic one is the type its slots bind (lower(anyrange) → the element
    // type), a fixed container one the registration's own type (string_to_array → text[],
    // i32range(lo, hi) → i32range), another its type or its rule's over the call-order arguments.
    let (result, rt) = match v.generic.map(|g| &g.rule) {
        Some(GenResultRule::Poly(kind)) => {
            let rt = poly_result_type(polymorphic_slot_name(*kind), &elem)?;
            (kernel_result_scalar(&rt), rt)
        }
        Some(GenResultRule::Fixed(sl)) if sl.ctype.is_some() => {
            (None, sl.ctype.clone().expect("a container result"))
        }
        _ => {
            // A scalarless built-in result (uuid, bytea) is its entry; the kernel node carries its
            // class carrier (builtin-registration.md §3.6 item 5).
            let rt = reserved_result(v, &tys);
            (kernel_result_scalar(&rt), rt)
        }
    };
    if !form.identity() {
        (rargs, tys) = layout_reserved_args(e, form, rargs, tys);
    }
    Ok(SettledCall {
        kernel: k,
        args: rargs,
        tys,
        result,
        variadic,
        rt,
    })
}

/// Lay a non-identity form's call-order arguments (`rargs`, of types `tys`) back out in its
/// registration `decl`'s declared parameter order: a named argument at its parameter, an omitted
/// parameter's default as a constant of its type. A VARIADIC `"any"` spread is already its
/// parameters' order, each spread argument its own (extensibility.md §4.2.8).
fn layout_reserved_args(
    decl: &HostFunction,
    form: &HostCallForm,
    rargs: Vec<RExpr>,
    tys: Vec<ResolvedType>,
) -> (Vec<RExpr>, Vec<ResolvedType>) {
    if form.nvargs > 0 {
        assert!(
            decl.variadic_any,
            "BUG: reserved function {} spreads into a VARIADIC array",
            decl.name
        );
        return (rargs, tys);
    }
    let arity = decl.arg_types.len();
    let mut out: Vec<Option<RExpr>> = (0..arity).map(|_| None).collect();
    let mut otys: Vec<ResolvedType> = vec![ResolvedType::Null; arity];
    for (k, (r, t)) in rargs.into_iter().zip(tys).enumerate() {
        let p = form.param_of(k);
        out[p] = Some(r);
        otys[p] = t;
    }
    let slots = signature_slots(decl);
    let first = arity - decl.defaults.len();
    let out = out
        .into_iter()
        .enumerate()
        .map(|(p, a)| {
            a.unwrap_or_else(|| {
                let sl = &slots[p];
                otys[p] = match &sl.ctype {
                    Some(ct) => ct.clone(),
                    None => builtin_sig_resolved(&sl.sig),
                };
                value_to_rexpr(&decl.defaults[p - first])
            })
        })
        .collect();
    (out, otys)
}

/// Resolve a scalar function call of resolved arguments `rargs`, of types `tys`, through the host
/// signature matcher over the reserved registrations of its name and the host functions' forms
/// (builtin-registration.md §7 step 6c item 3; extensibility.md §4.2), in the call's notation
/// (`arg_names` each argument's name, `None` when positional; `variadic` the VARIADIC keyword on
/// the last; §4.2.7): a reserved registration matching exactly — every argument its slot's type, a
/// family slot's member — then a host signature matching exactly; then the argument-coercion pass
/// over every candidate, a tie going to the earliest tier (D1 item 2), the reserved registrations
/// first; then, with no candidate, the retry with the bare string literals unknown-typed, the
/// earliest tier with a candidate deciding (D1 item 3). No candidate is 42883. Its own
/// never-inlined frame: it is reached on the recursive path of nested function calls
/// (spec/design/cost.md §7.1).
#[allow(clippy::too_many_arguments)]
#[inline(never)]
pub(crate) fn match_scalar_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    variadic: bool,
    mut rargs: Vec<RExpr>,
    tys: Vec<ResolvedType>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let registry = scope.catalog.host_registry();
    let reserved = registry
        .reserved_tier()
        .call_forms(name, tys.len(), arg_names, variadic);
    if let Some(k) = reserved_exact_form(&reserved, &tys) {
        return bind_reserved_call(
            scope,
            name,
            args,
            &reserved[k],
            rargs,
            tys,
            None,
            agg,
            params,
        );
    }
    // A host function with defaults or a variadic parameter takes the call in the form its notation
    // gives it (extensibility.md §4.2.7).
    let host = call_forms(registry, name, tys.len(), arg_names, variadic);
    let sig_of = |k: usize| host[k].arg_types.as_ref();
    if !host.is_empty()
        && let Some(k) = host_exact_sig_match(&sig_of, &form_indexes(&host), &tys)
    {
        materialize_literals(args, &mut rargs);
        return finish_host_call(scope, name, &host[k], rargs, None, false, params);
    }
    // The candidates, the reserved forms first: either list alone as it is, with no copy.
    let both: Vec<HostCallForm>;
    let forms: &[HostCallForm] = if host.is_empty() {
        &reserved
    } else if reserved.is_empty() {
        &host
    } else {
        both = reserved.iter().cloned().chain(host).collect();
        &both
    };
    // No signature matches as written: the cheapest implicit argument coercions select among the
    // reserved and host overloads (arg-coercion.md §4) — sqrt(2) takes sqrt(decimal), sin(1)
    // sin(float), a host f(i64) an i32 argument.
    if let Some(r) = resolve_coerced_call_with(
        scope, name, args, forms, false, &mut rargs, &tys, agg, params,
    )? {
        return Ok(r);
    }
    // No overload takes the bare string literals as text, so retry with them unknown-typed, as
    // PostgreSQL types them (functions.md §9.1): sha256('abc') reads 'abc' as bytea input.
    if let Some(literals) = bare_string_literals(args)
        && let Some(r) = resolve_host_literal_call(
            scope, name, args, forms, rargs, &tys, &literals, false, agg, params,
        )?
    {
        return Ok(r);
    }
    Err(no_func_overload(name))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::engine_kernel::volatility_name;

    /// Every argument type tuple of function row `o`: the cross product of its slots' member types
    /// (`slot_members`: a role group's, or the one non-role type a slot names).
    fn row_tuples(o: &OperatorDesc) -> Vec<Vec<ResolvedType>> {
        let mut out: Vec<Vec<ResolvedType>> = vec![Vec::new()];
        for fam in o.arg_families {
            let mut next = Vec::new();
            for prefix in &out {
                for st in slot_members(fam) {
                    let mut t = prefix.clone();
                    t.push(builtin_sig_resolved(&st));
                    next.push(t);
                }
            }
            out = next;
        }
        out
    }

    // The reserved component's scalar function registrations (RESERVED_FUNCTION_ROWS,
    // builtin-registration.md §7 step 6c item 3): every argument type tuple of every function row an
    // engine kernel implements is admitted by exactly one registration of the row's name and arity,
    // which names the row's kernel at that tuple, has the row's facts and returns the row's result;
    // and every registration names an engine kernel. Mirrors impl/go TestReservedFunctionEntries.
    #[test]
    fn reserved_function_entries() {
        let tier = crate::reserved_tier::builtin_tier();
        let entries = tier.function_registrations();
        assert!(!entries.is_empty(), "no reserved function registrations");
        for e in entries {
            assert!(
                e.ekernel.is_some() && e.component_id.is_none(),
                "reserved function {}: kernel {:?}, component {:?}",
                e.name,
                e.ekernel.map(|k| k.name),
                e.component_id
            );
        }
        let mut tuples = 0;
        for &o in &tier.operators {
            if o.kind != "function" || tier.row_kernels(o).is_empty() {
                continue;
            }
            for tys in row_tuples(o) {
                tuples += 1;
                let names = || {
                    tys.iter()
                        .map(ResolvedType::type_name)
                        .collect::<Vec<_>>()
                        .join(", ")
                };
                let rk = tier
                    .kernel_at(o, &tys)
                    .unwrap_or_else(|| panic!("{}({}): no row kernel", o.name, names()));
                let found: Vec<&HostFunction> = entries
                    .iter()
                    .filter(|e| {
                        e.name == o.name && entry_admits_exactly(ReservedView::decl(e), &tys)
                    })
                    .map(|e| &**e)
                    .collect();
                assert_eq!(
                    found.len(),
                    1,
                    "{}({}): {} reserved registrations admit it",
                    o.name,
                    names(),
                    found.len()
                );
                let e = found[0];
                let k = e.ekernel.expect("a kernel");
                assert!(
                    k.name == rk.kernel.name,
                    "{}({}): registration names {}, the row binds {}",
                    o.name,
                    names(),
                    k.name,
                    rk.kernel.name
                );
                assert!(
                    volatility_name(e.volatility) == o.volatility
                        && e.strict == (o.null == "propagates"),
                    "{}({}): registration facts ({}, strict {}) differ from the row's ({}, {})",
                    o.name,
                    names(),
                    volatility_name(e.volatility),
                    e.strict,
                    o.volatility,
                    o.null
                );
                if let Some(GenResultRule::Fixed(sl)) = e.generic.as_ref().map(|g| &g.rule)
                    && sl.ctype.is_some()
                {
                    // A fixed container result (string_to_array → text[]) is the row's.
                    assert_eq!(sl.name(), o.result, "{}({}): result", o.name, names());
                    continue;
                }
                // A scalarless built-in result (uuid) is its entry.
                let want = match crate::host_type::scalarless_builtin_named(o.result) {
                    Some(be) => ResolvedType::Host(be.clone()),
                    None => resolved_type_of(scalar_result_type(o.result, &tys)),
                };
                let got = reserved_result(ReservedView::decl(e), &tys);
                assert!(
                    got == want,
                    "{}({}): result {} want {}",
                    o.name,
                    names(),
                    got.type_name(),
                    want.type_name()
                );
            }
        }
        assert!(tuples > 0, "no function row tuples checked");
    }
}
