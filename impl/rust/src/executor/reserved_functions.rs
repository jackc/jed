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
/// its members, an exact slot its own type.
pub(crate) fn entry_admits_exactly(e: &HostFunction, tys: &[ResolvedType]) -> bool {
    if e.arg_types.len() != tys.len() {
        return false;
    }
    let exactly = |sig: &SigType, t: &ResolvedType| {
        !matches!(t, ResolvedType::Null) && sig_of_resolved(t).as_ref() == Some(sig)
    };
    match &e.generic {
        None => std::iter::zip(&e.arg_types, tys).all(|(sig, t)| exactly(sig, t)),
        Some(g) => std::iter::zip(&g.slots, tys).all(|(sl, t)| {
            if sl.kind == GenSlotKind::Family {
                family_matches(sl.family, t)
            } else {
                exactly(&sl.sig, t)
            }
        }),
    }
}

/// The catalog family reserved function `e`'s slot `i` stands for: a family slot's family, an exact
/// slot's type's.
fn slot_family_name(e: &HostFunction, i: usize) -> Option<&'static str> {
    if let Some(g) = &e.generic
        && g.slots[i].kind == GenSlotKind::Family
    {
        return Some(g.slots[i].family);
    }
    arg_family(&resolved_type_of(e.arg_types[i].scalar()))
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
        GenResultRule::Poly(_) => unreachable!("no reserved registration is polymorphic"),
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
    let result = reserved_result(e, &tys);
    let k = e
        .ekernel
        .expect("a reserved function names an engine kernel");
    let node = bind_reserved_kernel(scope, k, rargs, &tys, result, params)?;
    Ok((node, resolved_type_of(result)))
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
    if let Some(k) = host_exact_sig_match(&sig_of, &form_indexes(&forms), &tys) {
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
