//! The reserved component's set-returning functions resolved through the host signature matcher
//! (builtin-registration.md §7 step 6c item 4). Every catalog.toml `[[set_returning]]` row a set
//! kernel implements is registered once per process through the public `register_function` as a
//! SETOF or TABLE function naming its kernel (`RESERVED_SET_FUNCTION_ROWS`,
//! [`ReservedTier::set_registrations`](crate::reserved_tier::ReservedTier::set_registrations)); a
//! FROM-clause call of one of those names is matched with the host set-returning functions of its
//! name by the passes a scalar call's are ([`match_scalar_call`]), the reserved registrations as the
//! earliest tier (D1), and a chosen reserved registration binds its kernel's row source — the plan
//! the engine's own producer runs, so its rows, cost, estimate and EXPLAIN are the built-in's.
//! Mirrors impl/go/reserved_set_functions.go.

use super::*;
use crate::extension::HostFunction;
use std::sync::Arc;

/// How a set kernel builds its row source over a call's settled arguments.
#[derive(Clone, Copy, Debug)]
pub(crate) enum SetBinder {
    /// The producer `kind` reads the call's arguments as they are.
    Rows(SrfKind),
    /// One [`RExpr::RegexFunc`] node over the arguments (the flags at the index; a constant pattern
    /// compiled once, regex.md §8c), whose matches or pieces the producer `kind` emits.
    Regex(RegexFunc, Option<usize>, SrfKind),
}

/// Every set kernel of kernels.toml by name and its binder. A test checks the two agree.
pub(crate) const SET_KERNEL_BINDERS: &[(&str, SetBinder)] = &[
    (
        "regexp_matches",
        SetBinder::Regex(RegexFunc::Matches, None, SrfKind::RegexpMatches),
    ),
    (
        "regexp_matches_flags",
        SetBinder::Regex(RegexFunc::Matches, Some(2), SrfKind::RegexpMatches),
    ),
    (
        "regexp_split_to_table",
        SetBinder::Regex(RegexFunc::SplitToTable, None, SrfKind::RegexpSplitToTable),
    ),
    (
        "regexp_split_to_table_flags",
        SetBinder::Regex(
            RegexFunc::SplitToTable,
            Some(2),
            SrfKind::RegexpSplitToTable,
        ),
    ),
    (
        "jsonb_array_elements",
        SetBinder::Rows(SrfKind::JsonbArrayElements),
    ),
    (
        "jsonb_array_elements_text",
        SetBinder::Rows(SrfKind::JsonbArrayElementsText),
    ),
    (
        "json_array_elements",
        SetBinder::Rows(SrfKind::JsonArrayElements),
    ),
    (
        "json_array_elements_text",
        SetBinder::Rows(SrfKind::JsonArrayElementsText),
    ),
    (
        "jsonb_object_keys",
        SetBinder::Rows(SrfKind::JsonbObjectKeys),
    ),
    ("json_object_keys", SetBinder::Rows(SrfKind::JsonObjectKeys)),
    ("jsonb_each", SetBinder::Rows(SrfKind::JsonbEach)),
    ("jsonb_each_text", SetBinder::Rows(SrfKind::JsonbEachText)),
    ("json_each", SetBinder::Rows(SrfKind::JsonEach)),
    ("json_each_text", SetBinder::Rows(SrfKind::JsonEachText)),
    ("jsonb_path_query", SetBinder::Rows(SrfKind::JsonbPathQuery)),
    (
        "jsonb_path_query_tz",
        SetBinder::Rows(SrfKind::JsonbPathQuery),
    ),
];

/// The binder of the set kernel named `name`, `None` for any other kernel.
pub(crate) fn set_kernel_binder(name: &str) -> Option<SetBinder> {
    SET_KERNEL_BINDERS
        .iter()
        .find(|(n, _)| *n == name)
        .map(|(_, b)| *b)
}

/// A FROM-clause call's match among the set-returning functions of its name: the chosen registration
/// (its output, `f.set`), the call's result type, and its row source.
pub(crate) struct SetCall {
    pub(crate) f: Arc<HostFunction>,
    pub(crate) rt: ResolvedType,
    pub(crate) row: SetRow,
}

/// A set-returning call's row source: a host function's call node, which the host stream runs, or a
/// reserved registration's built-in producer over its arguments.
pub(crate) enum SetRow {
    Host(RExpr),
    Reserved(SrfKind, Vec<RExpr>),
}

/// Resolve a set-returning call through the host signature matcher over the reserved set-returning
/// registrations of its name and the host ones: a reserved registration matching exactly, then a host
/// signature matching exactly, then the argument-coercion pass over every candidate (a tie going to
/// the earliest tier, D1 item 2), then the retry with the bare string literals unknown-typed.
/// `Ok(None)` when no candidate takes the call. Its own never-inlined frame.
#[inline(never)]
pub(crate) fn resolve_set_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    params: &mut ParamTypes,
) -> Result<Option<SetCall>> {
    let registry = host_registry(scope);
    let reserved = registry
        .reserved_tier()
        .set_call_forms(name, args.len(), arg_names);
    let host = call_forms_of(
        registry,
        name,
        args.len(),
        arg_names,
        false,
        FuncKind::SetReturning,
    );
    if reserved.is_empty() && host.is_empty() {
        return Ok(None);
    }
    let agg = &mut AggCtx::Forbidden;
    let mut rargs = Vec::with_capacity(args.len());
    let mut tys = Vec::with_capacity(args.len());
    for a in args {
        let (r, t) = resolve_arg(scope, a, None, agg, params)?;
        rargs.push(r);
        tys.push(t);
    }
    if let Some(k) = reserved_exact_form(&reserved, &tys) {
        return bind_reserved_set(
            scope,
            name,
            args,
            &reserved[k],
            rargs,
            tys,
            None,
            agg,
            params,
        )
        .map(Some);
    }
    let host_call = |form: &HostCallForm,
                     call: Option<GenericCall>,
                     rargs: Vec<RExpr>,
                     params: &mut ParamTypes|
     -> Result<Option<SetCall>> {
        let (r, rt) = finish_host_call(scope, name, form, rargs, call, false, params)?;
        let f = Arc::clone(host_func_arc(registry, &r));
        Ok(Some(SetCall {
            f,
            rt,
            row: SetRow::Host(r),
        }))
    };
    let sig_of_host = |k: usize| host[k].arg_types.as_ref();
    if !host.is_empty()
        && let Some(k) = host_exact_sig_match(&sig_of_host, &form_indexes(&host), &tys)
    {
        return host_call(&host[k], None, rargs, params);
    }
    // The candidates, the reserved forms first: either list alone as it is, with no copy.
    let both: Vec<HostCallForm>;
    let forms: &[HostCallForm] = if host.is_empty() {
        &reserved
    } else if reserved.is_empty() {
        &host
    } else {
        both = reserved
            .iter()
            .cloned()
            .chain(host.iter().cloned())
            .collect();
        &both
    };
    let ids = form_indexes(forms);
    let sig_of = |k: usize| forms[k].arg_types.as_ref();
    let gen_of = |k: usize| forms[k].generic.as_deref();
    let tf = |k: usize| forms[k].tier;
    let tier_of: Option<&dyn Fn(usize) -> usize> = forms_tiered(forms).then_some(&tf);
    let rf = |k: usize| forms[k].entry;
    let res_of: Option<&ReservedOf> = forms_reserved(forms).then_some(&rf);
    if let Some((chosen, ctys)) = match_coerced(
        scope, name, args, &ids, &sig_of, &gen_of, res_of, false, &mut rargs, &tys, agg, params,
        tier_of,
    )? {
        let rargs = std::mem::take(&mut rargs);
        params.operator_cost = i64::from(chosen.score);
        let k = chosen.host;
        if forms[k].entry.is_some() {
            return bind_reserved_set(scope, name, args, &forms[k], rargs, ctys, None, agg, params)
                .map(Some);
        }
        return host_call(&forms[k], chosen.call, rargs, params);
    }
    let Some(literals) = bare_string_literals(args) else {
        return Ok(None);
    };
    let Some((k, call)) = match_host_literal(
        scope, name, args, &ids, &sig_of, &gen_of, res_of, &mut rargs, &tys, &literals, false, agg,
        params, tier_of,
    )?
    else {
        return Ok(None);
    };
    if forms[k].entry.is_some() {
        return bind_reserved_set(
            scope,
            name,
            args,
            &forms[k],
            rargs,
            tys,
            Some(&literals),
            agg,
            params,
        )
        .map(Some);
    }
    host_call(&forms[k], call, rargs, params)
}

/// Bind a call of a reserved set-returning registration (`form`) to its set kernel's row source, its
/// arguments adopted and laid out as [`bind_reserved_call`]'s are.
#[allow(clippy::too_many_arguments)]
fn bind_reserved_set(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    form: &HostCallForm,
    rargs: Vec<RExpr>,
    tys: Vec<ResolvedType>,
    literals: Option<&[bool]>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<SetCall> {
    let c = settle_reserved_call(scope, name, args, form, rargs, tys, literals, agg, params)?;
    let (kind, rargs) =
        match set_kernel_binder(c.kernel.name).expect("every set kernel has a binder") {
            SetBinder::Rows(kind) => (kind, c.args),
            SetBinder::Regex(func, flags, kind) => {
                let (node, _) = regex_func_node(scope, func, flags, c.args, params)?;
                (kind, vec![node])
            }
        };
    let f = Arc::clone(&host_registry(scope).reserved_tier().set_registrations()[form.id]);
    Ok(SetCall {
        f,
        rt: c.rt,
        row: SetRow::Reserved(kind, rargs),
    })
}

/// Whether function `f` has a parameter of a collatable type, whose call's result takes its input
/// collation (collation.md §1): a concrete slot of one, or a family or polymorphic slot, which the
/// call decides. A function with none returns its type's default collation, as PostgreSQL's does.
pub(crate) fn collatable_param(f: &HostFunction) -> bool {
    signature_slots(f).iter().any(|sl| {
        sl.polymorphic()
            || sl.kind == GenSlotKind::Family
            || match &sl.ctype {
                Some(t) => t.collatable(),
                None => sl.sig.collatable(),
            }
    })
}

/// The 42883 of a named set-returning call no registration takes: [`named_call_no_match`]'s, a
/// parameter name of the name's reserved registrations counting as a host function's does.
pub(crate) fn named_set_call_no_match(
    reg: &crate::extension::ExtensionRegistry,
    name: &str,
    names: Option<&[Option<String>]>,
) -> EngineError {
    let reserved = reg.reserved_tier().set_registrations();
    for n in names.unwrap_or(&[]).iter().flatten() {
        let has = |f: &HostFunction| {
            f.name == name
                && f.param_names
                    .as_ref()
                    .is_some_and(|ps| ps.iter().any(|pn| !pn.is_empty() && pn == n))
        };
        let found = reserved.iter().any(|f| has(f))
            || reg
                .functions_named(name)
                .iter()
                .any(|&id| has(reg.function(id)));
        if !found {
            return EngineError::new(
                SqlState::UndefinedFunction,
                format!("function {name} has no parameter named \"{n}\""),
            )
            .hinted(error_hint::FUNCTION_NO_MATCH);
        }
    }
    no_func_overload(name)
}
