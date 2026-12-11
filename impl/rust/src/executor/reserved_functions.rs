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

/// The first reserved form whose every slot is its argument's type as written, a family slot any
/// member's: the exact step of the matcher over the reserved tier, which precedes every host form's
/// (a tie goes to the earliest tier, D1 item 2).
pub(crate) fn reserved_exact_form(forms: &[HostCallForm], tys: &[ResolvedType]) -> Option<usize> {
    forms
        .iter()
        .position(|f| f.entry.is_some_and(|e| entry_admits_exactly(e, tys)))
}

/// Whether function `e`'s slots each admit the type of `tys` at no conversion: a family slot any of
/// its members, an exact slot its own type, a polymorphic slot a typed argument of its kind, the
/// slots binding one type variable ([`match_poly`]; `lower(anyrange)`, builtin-registration.md §7
/// step 6c item 4).
pub(crate) fn entry_admits_exactly(e: &HostFunction, tys: &[ResolvedType]) -> bool {
    if e.arg_types.len() != tys.len() {
        return false;
    }
    let exactly = |sig: &SigType, t: &ResolvedType| {
        !matches!(t, ResolvedType::Null) && sig_of_resolved(t).as_ref() == Some(sig)
    };
    let Some(g) = &e.generic else {
        return std::iter::zip(&e.arg_types, tys).all(|(sig, t)| exactly(sig, t));
    };
    let mut poly = 0;
    for (sl, t) in std::iter::zip(&g.slots, tys) {
        let admits = if sl.kind == GenSlotKind::Family {
            family_matches(sl.family, t)
        } else if sl.polymorphic() {
            poly += 1;
            poly_slot_admits(sl.kind, t)
        } else {
            exactly(&sl.sig, t)
        };
        if !admits {
            return false;
        }
    }
    poly < 2 || match_poly(&entry_families(e), tys).is_some()
}

/// Whether reserved function `e` has a polymorphic slot.
fn has_poly_slot(e: &HostFunction) -> bool {
    e.generic
        .as_ref()
        .is_some_and(|g| g.slots.iter().any(GenSlot::polymorphic))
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

/// Reserved function `e`'s slots as catalog families ([`match_poly`]'s spelling): a polymorphic
/// slot's pseudo-type, another slot's family ("" for none).
fn entry_families(e: &HostFunction) -> Vec<&'static str> {
    let g = e
        .generic
        .as_ref()
        .expect("a polymorphic registration is generic");
    g.slots
        .iter()
        .enumerate()
        .map(|(i, sl)| {
            if sl.polymorphic() {
                polymorphic_slot_name(sl.kind)
            } else {
                slot_family_name(e, i).unwrap_or("")
            }
        })
        .collect()
}

/// The catalog family reserved function `e`'s slot `i` stands for: a family slot's family, an exact
/// slot's type's; `None` for a polymorphic slot, which an unknown argument does not adopt a family
/// of.
fn slot_family_name(e: &HostFunction, i: usize) -> Option<&'static str> {
    if let Some(g) = &e.generic {
        match g.slots[i].kind {
            GenSlotKind::Family => return Some(g.slots[i].family),
            GenSlotKind::Exact => {}
            _ => return None,
        }
    }
    arg_family(&resolved_type_of(e.arg_types[i].scalar()))
}

/// Bind reserved function `e`'s polymorphic slots over the call's arguments (`args`, resolved to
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
    e: &HostFunction,
    rargs: &mut [RExpr],
    tys: &mut [ResolvedType],
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<ResolvedType> {
    let g = e
        .generic
        .as_ref()
        .expect("a polymorphic registration is generic");
    if let Some(elem) = single_poly_elem(g, tys) {
        return Ok(elem);
    }
    adapt_poly_constants(scope, args, g, rargs, tys, agg, params)?;
    let fams = entry_families(e);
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

/// The result type reserved function `e` decides over argument types `tys`: its fixed type, or its
/// rule's (promoted, same_as_input) over the arguments.
pub(crate) fn reserved_result(e: &HostFunction, tys: &[ResolvedType]) -> ScalarType {
    let Some(g) = &e.generic else {
        return e.result.scalar();
    };
    match &g.rule {
        GenResultRule::Promoted => {
            let i = g
                .slots
                .iter()
                .position(|sl| sl.kind == GenSlotKind::Family)
                .expect("a promoted result has a family slot");
            resolved_scalar_type(&tys[i])
        }
        GenResultRule::SameAs(i) => resolved_scalar_type(&tys[*i]),
        GenResultRule::Fixed(sl) => sl.sig.scalar(),
        GenResultRule::Poly(_) => unreachable!("a polymorphic result is bind_reserved_call's"),
    }
}

/// Bind a call of reserved function `e` to its kernel's built-in node, over the resolved arguments
/// `rargs` of types `tys` (after the matcher's conversions). An unknown-typed argument first adopts
/// its slot's family (functions.md §9.1): a bare `$N`, or a bare string literal marked in
/// `literals`, is resolved again with that family's type (recording a `$N`'s type,
/// input-converting a literal); a bare NULL stays a NULL node of that type. The kernel's binder then
/// builds the node at the argument types and the result type `e`'s rule decides, as the
/// registration's kernel computes it (builtin-registration.md §7 step 6c item 3).
#[allow(clippy::too_many_arguments)]
#[inline(never)]
pub(crate) fn bind_reserved_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    e: &HostFunction,
    mut rargs: Vec<RExpr>,
    mut tys: Vec<ResolvedType>,
    literals: Option<&[bool]>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let elem = if has_poly_slot(e) {
        Some(settle_reserved_poly(
            scope, name, args, e, &mut rargs, &mut tys, agg, params,
        )?)
    } else {
        None
    };
    for i in 0..tys.len() {
        let literal = literals.is_some_and(|l| l[i]);
        if !matches!(tys[i], ResolvedType::Null) && !literal {
            continue;
        }
        let Some(st) = slot_family_name(e, i).and_then(family_param_type) else {
            continue;
        };
        if literal || matches!(args[i], Expr::Param(_, _)) {
            let (r, rt) = resolve(scope, &args[i], Some(st), agg, params)?;
            rargs[i] = r;
            tys[i] = rt;
        } else {
            tys[i] = resolved_type_of(st);
        }
    }
    // date_part('epoch', …) is immutable even over a timestamptz (index-dependencies.md), the
    // constant field refining the row's volatility without erasing either child's dependencies.
    let epoch = name == "date_part"
        && matches!(rargs.first(), Some(RExpr::ConstText(f)) if f.eq_ignore_ascii_case("epoch"));
    params.nonimmutable |= e.volatility != Volatility::Immutable && !epoch;
    params.attempt_unsafe |= e.volatility == Volatility::Volatile;
    let k = e
        .ekernel
        .expect("a reserved function names an engine kernel");
    match e.generic.as_ref().map(|g| &g.rule) {
        // A polymorphic result is the type its slots bind (lower(anyrange) → the element type).
        Some(GenResultRule::Poly(kind)) => {
            let rt = poly_result_type(polymorphic_slot_name(*kind), &elem)?;
            let st = resolved_to_scalar(&rt);
            let node = bind_reserved_kernel(scope, k, rargs, &tys, st, params)?;
            Ok((node, rt))
        }
        // A fixed container result (string_to_array → text[]) is the registration's own type.
        Some(GenResultRule::Fixed(sl)) if sl.ctype.is_some() => {
            let rt = sl.ctype.clone().expect("a container result");
            let node = bind_reserved_kernel(scope, k, rargs, &tys, None, params)?;
            Ok((node, rt))
        }
        _ => {
            let result = reserved_result(e, &tys);
            let node = bind_reserved_kernel(scope, k, rargs, &tys, Some(result), params)?;
            Ok((node, resolved_type_of(result)))
        }
    }
}

/// Resolve a scalar function call of resolved arguments `rargs`, of types `tys`, through the host
/// signature matcher over the reserved registrations of its name and the host functions' forms
/// (builtin-registration.md §7 step 6c item 3; extensibility.md §4.2): a reserved registration
/// matching exactly — every argument its slot's type, a family slot's member — then a host signature
/// matching exactly; then the argument-coercion pass over every candidate, a tie going to the
/// earliest tier (D1 item 2), the reserved registrations first; then, with no candidate, the retry
/// with the bare string literals unknown-typed, the earliest tier with a candidate deciding (D1 item
/// 3). No candidate is 42883. Its own never-inlined frame: it is reached on the recursive path of
/// nested function calls (spec/design/cost.md §7.1).
#[allow(clippy::too_many_arguments)]
#[inline(never)]
pub(crate) fn match_scalar_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    mut rargs: Vec<RExpr>,
    tys: Vec<ResolvedType>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let registry = scope.catalog.host_registry();
    let reserved = registry.reserved_tier().function_forms(name, tys.len());
    if let Some(k) = reserved_exact_form(reserved, &tys) {
        let e = reserved[k].entry.expect("a reserved form");
        return bind_reserved_call(scope, name, args, e, rargs, tys, None, agg, params);
    }
    // A host function with defaults or a variadic parameter takes the call in the form its notation
    // gives it (extensibility.md §4.2.7).
    let mut forms = call_forms(registry, name, tys.len(), None, false);
    let sig_of = |k: usize| forms[k].arg_types.as_ref();
    if !forms.is_empty()
        && let Some(k) = host_exact_sig_match(&sig_of, &form_indexes(&forms), &tys)
    {
        return finish_host_call(scope, name, &forms[k], rargs, None, false, params);
    }
    if !reserved.is_empty() {
        let host = std::mem::take(&mut forms);
        forms.reserve(reserved.len() + host.len());
        forms.extend(reserved.iter().cloned());
        forms.extend(host);
    }
    // No signature matches as written: the cheapest implicit argument coercions select among the
    // reserved and host overloads (arg-coercion.md §4) — sqrt(2) takes sqrt(decimal), sin(1)
    // sin(float), a host f(i64) an i32 argument.
    if let Some(r) = resolve_coerced_call_with(
        scope, name, args, &forms, false, &mut rargs, &tys, agg, params,
    )? {
        return Ok(r);
    }
    // No overload takes the bare string literals as text, so retry with them unknown-typed, as
    // PostgreSQL types them (functions.md §9.1): sha256('abc') reads 'abc' as bytea input.
    if let Some(literals) = bare_string_literals(args)
        && let Some(r) = resolve_host_literal_call(
            scope, name, args, &forms, rargs, &tys, &literals, false, agg, params,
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

    /// Every argument type tuple of function row `o`: the cross product of its families' member
    /// types.
    fn row_tuples(o: &OperatorDesc) -> Vec<Vec<ResolvedType>> {
        let mut out: Vec<Vec<ResolvedType>> = vec![Vec::new()];
        for fam in o.arg_families {
            let mut next = Vec::new();
            for prefix in &out {
                for st in family_members(fam).0 {
                    let mut t = prefix.clone();
                    t.push(resolved_type_of(st));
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
                    .filter(|e| e.name == o.name && entry_admits_exactly(e, &tys))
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
                assert_eq!(
                    reserved_result(e, &tys),
                    scalar_result_type(o.result, &tys),
                    "{}({}): result",
                    o.name,
                    names()
                );
            }
        }
        assert!(tuples > 0, "no function row tuples checked");
    }
}
