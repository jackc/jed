//! Host-call matching over host types (spec/design/host-types.md §6.2) and host-operator resolution
//! (spec/design/extensibility.md §4.2.2).

use super::host_unify::casts_host_to_builtin;
use super::*;
use crate::extension::ExtensionRegistry;
use crate::host_type::{CastContext, HostCastEntry, HostGistEntry};

/// Record the selected catalog signature before a kernel can erase it from the plan. An
/// operator depends on its implementation separately. Nested view traces are suspended.
pub(crate) fn note_view_call(
    scope: &Scope,
    params: &mut ParamTypes,
    registry: &ExtensionRegistry,
    id: usize,
    name: &str,
    op: bool,
) {
    let Some(calls) = &mut params.view_calls else {
        return;
    };
    if !scope.catalog.view_tracing() {
        return;
    }
    if op {
        if let Some(d) = registry
            .hosts
            .operator_of(name, id)
            .and_then(|o| o.def.as_ref())
        {
            calls.push(format!("operator {}", d.key()));
        }
    } else if let Some(d) = &registry.function(id).def {
        calls.push(format!("function {}", d.key()));
    }
}

/// The statement's frozen host registry.
pub(crate) fn host_registry<'a>(scope: &Scope<'a>) -> &'a ExtensionRegistry {
    // The database's function definitions follow the preloaded functions (executor/funcdef.rs).
    scope
        .bindings
        .unwrap_or_else(|| scope.catalog.host_registry())
}

/// The reserved tier of the statement's registry (builtin-registration.md §7 step 6a).
pub(crate) fn reserved_of(scope: &Scope) -> &'static ReservedTier {
    host_registry(scope).reserved_tier()
}

/// A resolved type as a host signature type, the type a registry entry (a host function's parameter
/// or result, a cast's source or target) names: every preloaded type, the json types included
/// (host-types.md §2.2), and every host type. `None` for a container, NULL or any type no host
/// signature can name (an enum, a composite). The json types are mapped here, not by
/// `resolved_to_scalar`, whose callers read a scalar for rules the json types take no part in.
pub(crate) fn sig_of_resolved(t: &ResolvedType) -> Option<SigType> {
    match t {
        ResolvedType::Host(h) => Some(SigType::of_entry(h)),
        _ => resolved_to_scalar(t).map(SigType::Scalar),
    }
}

/// A signature type as a resolved expression type.
pub(crate) fn sig_resolved(registry: &ExtensionRegistry, t: &SigType) -> ResolvedType {
    match t {
        SigType::Scalar(s) => resolved_type_of(*s),
        SigType::Host(_) => ResolvedType::Host(registry.sig_entry(t).expect("a host type")),
    }
}

/// A built-in type's signature type (a scalar member's, or a scalarless built-in's entry:
/// builtin-registration.md §3.6 item 5) as a resolved type. Any other signature type (a host type's,
/// a generic slot's placeholder) reads as its class carrier's, which names no family.
pub(crate) fn builtin_sig_resolved(t: &SigType) -> ResolvedType {
    match t.scalarless_builtin() {
        Some(e) => ResolvedType::Host(e.clone()),
        None if t.scalar().is_carrier() => ResolvedType::Null,
        None => resolved_type_of(t.scalar()),
    }
}

/// The scalar a kernel node over result type `rt` carries: its scalar member, or a scalarless
/// built-in's class carrier (the node's raw result, builtin-registration.md §3.6 item 5); `None` for
/// any other type.
pub(crate) fn kernel_result_scalar(rt: &ResolvedType) -> Option<ScalarType> {
    match rt {
        ResolvedType::Host(e) if e.scalarless_builtin() => Some(e.layout.carrier()),
        _ => super::host_signature::scalar_of_resolved(rt),
    }
}

/// A signature type as a storage type.
pub(crate) fn sig_col_type(registry: &ExtensionRegistry, t: &SigType) -> ColType {
    match t {
        SigType::Scalar(s) => ColType::of_scalar(*s),
        SigType::Host(_) => ColType::Host(HostUse::of(registry.sig_entry(t).expect("a host type"))),
    }
}

/// A registered scalar can have several uses in one stored expression.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum HostCallRole {
    Named,
    Operator,
    Cast,
}

/// The call node of host function `id`. A function naming an engine kernel binds to the kernel's built-in node
/// ([`engine_kernel_call_node`]).
pub(crate) fn host_call_node(
    registry: &ExtensionRegistry,
    id: usize,
    label: &str,
    args: Vec<RExpr>,
    role: HostCallRole,
) -> (RExpr, ResolvedType) {
    let f = registry.function(id);
    if f.ekernel.is_some() {
        // A function naming an engine kernel is the built-in node that runs the kernel.
        return engine_kernel_call_node(registry, id, label, args, role);
    }
    if f.generic.is_some() {
        // A generic function matched exactly has only concrete scalar argument slots, so its rule
        // is a fixed (container) type or the type of one of them (extensibility.md §4.2.6).
        let call = GenericCall {
            args: f.arg_types.clone(),
            ctys: f
                .arg_types
                .iter()
                .map(|t| sig_resolved(registry, t))
                .collect(),
            result: exact_generic_result(registry, f),
        };
        return generic_host_call_node(registry, id, label, args, call, role);
    }
    let op = if role == HostCallRole::Operator {
        Some(host_operator_entry(registry, label, id))
    } else {
        None
    };
    (
        RExpr::HostFunc {
            id,
            name: label.into(),
            args,
            result: f.result.clone(),
            op,
            volatile: f.volatility == crate::extension::Volatility::Volatile,
            cost: f.cost,
            trap: host_trap_class(f),
            strict: f.strict || role == HostCallRole::Cast,
            cast: role == HostCallRole::Cast,
            coll: None,
            generic: None,
            call_sigs: None,
            info: None,
            def: f
                .def
                .as_ref()
                .map(|_| std::sync::Arc::clone(registry.function_arc(id))),
        },
        sig_resolved(registry, &f.result),
    )
}

/// The registered host operator `label` whose function is `id`, whose facts the planner reads; one
/// with none when the call was reached without its registry entry. Its own never-inlined frame: a
/// host call node is built on the recursive path of an operator chain (spec/design/cost.md §7.1).
#[inline(never)]
pub(crate) fn host_operator_entry(
    registry: &ExtensionRegistry,
    label: &str,
    id: usize,
) -> Box<crate::host_type::HostOperatorEntry> {
    let entry = registry.hosts.operator_of(label, id).cloned();
    Box::new(entry.unwrap_or_else(|| {
        let f = registry.function(id);
        let prefix = f.arg_types.len() == 1;
        let slots = signature_slots(f);
        crate::host_type::HostOperatorEntry {
            symbol: label.to_string(),
            left: if prefix {
                GenSlot::exact(no_sig())
            } else {
                slots[0].clone()
            },
            right: slots[slots.len() - 1].clone(),
            func: id,
            commutator: None,
            negator: None,
            selectivity: crate::host_type::Selectivity::Opaque,
            prefix,
            def: None,
            component: 0,
            reserved: false,
            closed: false,
        }
    }))
}

/// Record, on the statement being resolved, what a call of host function `id` implies for a lane
/// attempt: a volatile function's effect cannot be taken back by a discarded attempt, so a subquery
/// body that calls one is not attempt-safe (cost.md §6.1); a non-volatile one is, as a non-volatile
/// built-in is (builtin-registration.md §3.3 item 4).
pub(crate) fn note_host_call(params: &mut ParamTypes, registry: &ExtensionRegistry, id: usize) {
    let f = registry.function(id);
    if f.volatility == crate::extension::Volatility::Volatile {
        params.attempt_unsafe = true;
    }
    if f.def.is_some() && f.volatility != crate::extension::Volatility::Immutable {
        // A database's function is a built-in's peer: one not immutable keeps its call out of an
        // index or generation expression by PostgreSQL's rule (42P17), where a preloaded host
        // function's own rule speaks (collect_host_deps).
        params.nonimmutable = true;
    }
}

/// `arg` wrapped in the registered cast's function call, which is strict whatever the function
/// declares (`HostFunction::strict`).
pub(crate) fn host_cast_node(registry: &ExtensionRegistry, c: &HostCastEntry, arg: RExpr) -> RExpr {
    let f = registry.function(c.func);
    // A cast computed directly by a kernel is labeled by the kernel's name (its entry has none).
    let name = match f.ekernel {
        Some(k) if f.cast_kernel => k.name.to_string(),
        _ => f.name.clone(),
    };
    match (&c.src_rt, &c.dst_rt) {
        // A database's catalog cast (CREATE CAST over a catalog type, builtin-registration.md
        // D12b): its function's call over the pair's types.
        (Some(src), Some(dst)) => {
            generic_host_call_node(
                registry,
                c.func,
                &name,
                vec![arg],
                GenericCall {
                    args: f.arg_types.clone(),
                    ctys: vec![src.clone()],
                    result: dst.clone(),
                },
                HostCallRole::Cast,
            )
            .0
        }
        _ => host_call_node(registry, c.func, &name, vec![arg], HostCallRole::Cast).0,
    }
}

/// The first host candidate whose declared types equal the argument types exactly.
pub(crate) fn host_exact_match(
    registry: &ExtensionRegistry,
    ids: &[usize],
    tys: &[ResolvedType],
) -> Option<usize> {
    host_exact_sig_match(&|id| registry.function(id).arg_types.as_slice(), ids, tys)
}

/// [`host_exact_match`] over candidates whose argument types `sig_of` reads (a host function's or a
/// host aggregate's — extensibility.md §4.2.3).
pub(crate) fn host_exact_sig_match<'r>(
    sig_of: &dyn Fn(usize) -> &'r [SigType],
    ids: &[usize],
    tys: &[ResolvedType],
) -> Option<usize> {
    let sigs: Vec<SigType> = tys.iter().map(sig_of_resolved).collect::<Option<_>>()?;
    ids.iter()
        .copied()
        .find(|&id| sig_of(id) == sigs.as_slice())
}

/// A bare string literal read as a host type's input (a host-type constant), in `scope`'s session
/// ([`crate::host_type::parse_host_in`]). A literal naming the transaction clock (`date`'s
/// `'today'`) is its STABLE clock node ([`host_clock_literal`]), which flags `params` (when given)
/// non-immutable.
pub(crate) fn host_literal_const(
    scope: &Scope,
    e: &HostEntry,
    arg: &Expr,
    params: Option<&mut ParamTypes>,
) -> Result<RExpr> {
    let Expr::Literal(Literal::Text(s), _) = arg else {
        unreachable!("a host literal constant reads a bare string literal")
    };
    let mut params = params;
    if let Some(node) = host_clock_literal(e, s, params.as_deref_mut()) {
        return Ok(node);
    }
    let iz = session_zone(scope, e);
    let v = crate::host_type::parse_host_in(e, s, iz.as_ref())
        .map_err(|err| err.with_position(arg.location().0))?;
    note_session_zone(params, iz.as_ref());
    // A scalarless inline built-in's value (json's, jsonpath's) is the constant of its inline kind.
    Ok(value_to_rexpr(&v))
}

/// The node of a literal of `e` that names the transaction clock (its codec's clock literal:
/// `date`'s `'today'`, `'now'`, `'tomorrow'`, `'yesterday'`, date.md §6) — the STABLE
/// [`RExpr::DateClock`] node, computed at evaluation and never folded, which flags the plan
/// non-immutable (42P17 in an index expression; PostgreSQL folds the literal at parse, a documented
/// divergence) — or the constant of `'epoch'`; `None` for any other literal or type.
pub(crate) fn host_clock_literal(
    e: &HostEntry,
    text: &str,
    params: Option<&mut ParamTypes>,
) -> Option<RExpr> {
    let (offset_days, epoch) = (e.clock_literal?)(text)?;
    if epoch {
        return Some(RExpr::ConstDate(0));
    }
    if let Some(p) = params {
        p.nonimmutable = true;
    }
    Some(RExpr::DateClock { offset_days })
}

/// The constant node of a typed literal, a sibling's literal or a composite literal's field a host
/// type's input read: its value held as read ([`RExpr::ConstHost`]), but a jsonpath's, which is the
/// compiled path's constant ([`RExpr::ConstJsonPath`]) every path argument reads.
pub(crate) fn host_const_node(v: Value) -> RExpr {
    match v {
        Value::JsonPath(s) => RExpr::ConstJsonPath(s),
        Value::Date(d) => RExpr::ConstDate(d),
        Value::Timestamp(m) => RExpr::ConstTimestamp(m),
        Value::Timestamptz(m) => RExpr::ConstTimestamptz(m),
        Value::Time(t) => RExpr::ConstTime(t),
        Value::Interval(iv) => RExpr::ConstInterval(iv),
        v => RExpr::ConstHost(v),
    }
}

/// The session input context for a literal read of `e` in `scope` (its casing table and time zone),
/// `None` when `e`'s input reads no session (only a codec with a session or a zone input reads it:
/// jsonpath's, timestamptz's, builtin-registration.md §3.6 item 5). A caller notes the zone consult
/// it records ([`note_session_zone`]).
pub(crate) fn session_zone<'s>(scope: &'s Scope, e: &HostEntry) -> Option<InputZone<'s>> {
    e.reads_session().then(|| scope.catalog.input_zone())
}

/// Record a literal read's zone consult in `params` ([`ParamTypes::note_input_zone`]): an
/// offset-less timestamptz read in the session zone keeps the plan uncacheable and non-immutable
/// (timezones.md §9.3).
pub(crate) fn note_session_zone(params: Option<&mut ParamTypes>, iz: Option<&InputZone>) {
    if let (Some(params), Some(iz)) = (params, iz) {
        params.note_input_zone(iz);
    }
}

/// Resolve `e` with built-in type entry `h` (one with no scalar member: json, builtin-registration.md
/// §3.6 item 5) as its context: an unknown-typed operand adopts the type as the host path adopts it
/// — a bare string literal read by its input, a bare `$N` typed as it — and any other operand
/// resolves with no context.
pub(crate) fn resolve_adopting_entry(
    scope: &Scope,
    e: &Expr,
    h: &HostEntry,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    match e {
        Expr::Literal(Literal::Text(_), _) => Ok((
            host_literal_const(scope, h, e, Some(params))?,
            ResolvedType::Host(h.clone()),
        )),
        Expr::Param(n1, _) => resolve_param_node(
            scope,
            *n1,
            Some(ColType::Host(HostUse::of(h.clone()))),
            ResolvedType::Host(h.clone()),
            params,
        ),
        _ => resolve(scope, e, None, agg, params),
    }
}

/// Type an unknown-typed argument (a bare string literal when `literal`, else a bare `$N` or NULL)
/// as `slot`.
pub(crate) fn adopt_host_slot(
    scope: &Scope,
    arg: &Expr,
    literal: bool,
    slot: &SigType,
    r: &mut RExpr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<ResolvedType> {
    let registry = host_registry(scope);
    if literal {
        // A host type's, or a built-in with no scalar member's (uuid, bytea), input.
        if matches!(slot, SigType::Host(_)) {
            let e = registry.sig_entry(slot).expect("a host type");
            *r = host_literal_const(scope, &e, arg, Some(params))?;
            return Ok(ResolvedType::Host(e));
        }
        let (node, t) = resolve(scope, arg, Some(slot.scalar()), agg, params)?;
        *r = node;
        return Ok(t);
    }
    adopt_unknown_arg(scope, arg, sig_col_type(registry, slot), r, params)
}

/// Record host call node `r`'s input collation (`HostContext::collation`, extensibility.md §4.2.4):
/// the derivation its collatable arguments (`args`, as written) combine to, as a built-in call's
/// (collation.md §1). An explicit conflict is the derivation's own error; two implicit collations
/// are recorded indeterminate, an error only when the kernel reads it (PostgreSQL's rule for a
/// function's input collation). Its own never-inlined frame: it is on the recursive resolve path.
#[inline(never)]
pub(crate) fn note_host_input_collation<'e>(
    scope: &Scope,
    r: &mut RExpr,
    args: impl ExactSizeIterator<Item = &'e Expr>,
) -> Result<()> {
    let RExpr::HostFunc {
        id,
        coll,
        call_sigs,
        generic,
        ..
    } = r
    else {
        return Ok(());
    };
    let f = host_registry(scope).function(*id);
    // A call reached through its notation derives over its arguments as written (extensibility.md
    // §4.2.7); a generic call over its per-call types.
    let sigs: &[SigType] = match (call_sigs, generic) {
        (Some(s), _) => &s.sigs,
        (None, Some(g)) => &g.args,
        (None, None) => &f.arg_types,
    };
    if args.len() != sigs.len() {
        return Ok(());
    }
    *coll = host_input_collation(scope, sigs, args)?.map(Box::new);
    Ok(())
}

/// The input collation a host call's collatable arguments (`args`, as written, of types `sigs`)
/// derive, `None` when none is collatable ([`note_host_input_collation`]; a host aggregate's call
/// too).
pub(crate) fn host_input_collation<'e>(
    scope: &Scope,
    sigs: &[SigType],
    args: impl Iterator<Item = &'e Expr>,
) -> Result<Option<HostInputColl>> {
    let mut collatable = false;
    let mut d = Deriv::None;
    for (a, t) in args.zip(sigs) {
        if !t.collatable() {
            continue;
        }
        collatable = true;
        d = combine_deriv(d, derive_collation(scope, a)?)?;
    }
    if !collatable {
        return Ok(None);
    }
    Ok(Some(match d {
        Deriv::Indeterminate(_) | Deriv::Conflicted => HostInputColl::Indeterminate,
        Deriv::Implicit(name, _) | Deriv::Explicit(name, _) => HostInputColl::Named(name),
        Deriv::None => HostInputColl::Named("C".to_string()),
    }))
}

/// Resolve `lhs SYMBOL rhs` against the host operators registered for the symbol, as host functions
/// are matched (extensibility.md §4.2.2 step 2), recording the call's input collation. `Ok(None)`
/// when none matches. Its own never-inlined frame: `resolve_binary` is on the recursive path of an
/// operator chain (spec/design/cost.md §7.1).
#[inline(never)]
fn resolve_host_operator(
    scope: &Scope,
    sym: &str,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    let Some((mut r, t)) = resolve_host_operator_call(scope, sym, lhs, rhs, agg, params)? else {
        return Ok(None);
    };
    complete_host_call(scope, params, &mut r, [lhs, rhs].into_iter())?;
    Ok(Some((r, t)))
}

/// [`resolve_host_operator`] before the call's input collation is recorded.
#[inline(never)]
fn resolve_host_operator_call(
    scope: &Scope,
    sym: &str,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    let registry = host_registry(scope);
    let ids: Vec<usize> = registry.hosts.operators_for(sym).map(|o| o.func).collect();
    if ids.is_empty() {
        return Ok(None);
    }
    let args = [lhs.clone(), rhs.clone()];
    let mut rargs = Vec::with_capacity(2);
    let mut tys = Vec::with_capacity(2);
    for a in &args {
        let (r, t) = resolve_arg(scope, a, None, agg, params)?;
        rargs.push(r);
        tys.push(t);
    }
    // Check the written types before adopting literals or applying casts.
    if crate::operators::HOST_PREDICATE_OPERATORS.contains(&sym)
        && !tys.iter().any(super::host_unify::is_host_registered)
    {
        return Ok(None);
    }
    params.operator_cost = 0;
    if let Some(id) = host_exact_match(registry, &ids, &tys) {
        note_host_call(params, registry, id);
        note_view_call(scope, params, registry, id, sym, true);
        let rargs = coerce_domain_arg_list(scope, registry.function(id), rargs, params)?;
        return Ok(Some(host_call_node(
            registry,
            id,
            sym,
            rargs,
            HostCallRole::Operator,
        )));
    }
    // PostgreSQL's operator rule: an unknown-typed operand (a bare string literal, NULL or $N) is
    // first assumed to have the other operand's type, and an exact match on that wins before any
    // implicit coercion is considered — PostgreSQL's exact-match step (host-types.md §6.2).
    let literals = bare_string_literals(&args);
    let unknown =
        |i: usize| literals.as_ref().is_some_and(|l| l[i]) || matches!(tys[i], ResolvedType::Null);
    let same_type = if unknown(0) != unknown(1) {
        let known = GenSlot::of_resolved(if unknown(0) { &tys[1] } else { &tys[0] });
        registry
            .hosts
            .operators_for(sym)
            .find(|o| o.left == known && o.right == known)
    } else {
        None
    };
    // Let ordinary function binding adopt the unknown in that operator's
    // exact slot, including array literals and array-valued parameters.
    let forms = match same_type {
        Some(o) => operator_forms(registry, std::iter::once(o)),
        None => operator_forms(registry, registry.hosts.operators_for(sym)),
    };
    if let Some(r) = resolve_coerced_call_with(
        scope, sym, &args, &forms, true, &mut rargs, &tys, agg, params,
    )? {
        return Ok(Some(r));
    }
    if let Some(literals) = literals {
        let r = resolve_host_literal_call(
            scope, sym, &args, &forms, rargs, &tys, &literals, true, agg, params,
        );
        // The unknown-argument pass: no cost to rank (OPERATOR_UNKNOWN_PASS).
        params.operator_cost = if same_type.is_some() {
            0
        } else {
            OPERATOR_UNKNOWN_PASS
        };
        return r;
    }
    Ok(None)
}

/// Resolve a prefix operator over the prefix operators of `sym` (a host's
/// `HostOperator::prefix`, builtin-registration.md §3.4 item 2, then a database's CREATE OPERATOR
/// without LEFTARG, D12 item 7) as a one-argument call of their functions: an exact
/// match, then implicit coercion, then an unknown-typed operand's adoption (PostgreSQL's
/// oper_select_candidate over the prefix candidates). `Ok(None)` when none applies.
#[inline(never)]
pub(crate) fn resolve_host_prefix_operator(
    scope: &Scope,
    sym: &str,
    operand: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    let registry = host_registry(scope);
    let ids: Vec<usize> = registry
        .hosts
        .prefix_operators_for(sym)
        .map(|o| o.func)
        .collect();
    let args = [operand.clone()];
    let (r0, t0) = resolve_arg(scope, operand, None, agg, params)?;
    let mut rargs = vec![r0];
    let tys = vec![t0];
    let found = if let Some(id) = host_exact_match(registry, &ids, &tys) {
        note_host_call(params, registry, id);
        note_view_call(scope, params, registry, id, sym, true);
        let rargs = coerce_domain_arg_list(scope, registry.function(id), rargs, params)?;
        Some(host_call_node(
            registry,
            id,
            sym,
            rargs,
            HostCallRole::Operator,
        ))
    } else {
        let forms = operator_forms(registry, registry.hosts.prefix_operators_for(sym));
        match resolve_coerced_call_with(
            scope, sym, &args, &forms, true, &mut rargs, &tys, agg, params,
        )? {
            Some(r) => Some(r),
            None => match bare_string_literals(&args) {
                Some(literals) => resolve_host_literal_call(
                    scope, sym, &args, &forms, rargs, &tys, &literals, true, agg, params,
                )?,
                None => None,
            },
        }
    };
    let Some((mut r, t)) = found else {
        return Ok(None);
    };
    complete_host_call(scope, params, &mut r, [operand].into_iter())?;
    Ok(Some((r, t)))
}

/// Resolve a generic operator (spec/design/grammar.md §4): no built-in operator uses its symbol (a
/// built-in prefix one is `resolve_builtin_prefix`'s), so it is matched against the host operators
/// registered for the symbol as extensibility.md §4.2.2 step 2 matches them, and is otherwise
/// `42883`. The operands resolve first, so an operand's own error stands. Its own
/// never-inlined frame: it is on the recursive path of an operator chain (spec/design/cost.md §7.1).
#[inline(never)]
pub(crate) fn resolve_generic_operator(
    scope: &Scope,
    symbol: &str,
    lhs: Option<&Expr>,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let Some(lhs) = lhs else {
        if host_registry(scope)
            .hosts
            .prefix_operators_for(symbol)
            .next()
            .is_some()
        {
            let m = mark_probe(agg, params);
            if let Some(r) = resolve_host_prefix_operator(scope, symbol, rhs, agg, params)? {
                return Ok(r);
            }
            rewind_probe(agg, params, &m);
        }
        let (_, t) = resolve(scope, rhs, None, agg, params)?;
        return Err(EngineError::new(
            SqlState::UndefinedFunction,
            format!("operator does not exist: {symbol} {}", t.type_name()),
        ));
    };
    if host_registry(scope)
        .hosts
        .operators_for(symbol)
        .next()
        .is_some()
    {
        let m = mark_probe(agg, params);
        if let Some(r) = resolve_host_operator(scope, symbol, lhs, rhs, agg, params)? {
            return Ok(r);
        }
        rewind_probe(agg, params, &m);
    }
    let (_, lt) = resolve(scope, lhs, None, agg, params)?;
    let (_, rt) = resolve(scope, rhs, None, agg, params)?;
    Err(EngineError::new(
        SqlState::UndefinedFunction,
        format!(
            "operator does not exist: {} {symbol} {}",
            lt.type_name(),
            rt.type_name()
        ),
    ))
}

/// Whether a host may bind `op`.
fn overloadable_operator(op: BinaryOp) -> bool {
    !matches!(
        op,
        BinaryOp::Eq
            | BinaryOp::Ne
            | BinaryOp::Lt
            | BinaryOp::Gt
            | BinaryOp::Le
            | BinaryOp::Ge
            | BinaryOp::And
            | BinaryOp::Or
    )
}

/// Resolve a binary operator: the built-in resolution first, then, for an overloadable symbol with
/// host operators registered, the host operators, then the built-in resolution over the host
/// operands converted through their implicit casts (extensibility.md §4.2.2). An operand of a host
/// type skips straight to the host operators, since the built-ins accept none (except `||` beside
/// text, which they keep when no host operator matches).
pub(crate) fn resolve_binary(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let registry = host_registry(scope);
    if !overloadable_operator(op)
        || registry
            .hosts
            .operators_for(binary_op_symbol(op))
            .next()
            .is_none()
    {
        return resolve_builtin_binary_step(scope, op, lhs, rhs, agg, params);
    }
    resolve_binary_with_host_operators(scope, op, lhs, rhs, agg, params)
}

/// Rank plain `~` only once per node and scope. A nested match may be
/// resolved repeatedly while probing its parent's operands. Rebind the
/// winning form each time so parameters and aggregates stay in their context.
#[inline(never)]
pub(crate) fn resolve_infix_tilde(
    scope: &Scope,
    expr: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let Expr::Regex { lhs, rhs, pos, .. } = expr else {
        unreachable!("plain infix ~ is parsed as a regex");
    };
    let key = pos.0;
    let host = scope
        .host_probes
        .borrow()
        .infix_tildes
        .get(&key)
        .and_then(|bucket| {
            bucket
                .iter()
                .find(|(e, _)| e == expr)
                .map(|(_, host)| *host)
        });
    match host {
        Some(true) => resolve_generic_operator(scope, "~", Some(lhs), rhs, agg, params),
        Some(false) => resolve_builtin_binary_step(scope, BinaryOp::Tilde, lhs, rhs, agg, params),
        None => {
            let result = resolve_binary(scope, BinaryOp::Tilde, lhs, rhs, agg, params)?;
            let host = !matches!(result.0, RExpr::Regex { .. });
            scope
                .host_probes
                .borrow_mut()
                .infix_tildes
                .entry(key)
                .or_default()
                .push((expr.clone(), host));
            Ok(result)
        }
    }
}

/// [`resolve_binary`] for a symbol with host operators registered. Its own never-inlined frame, so
/// an operator chain over symbols without host operators does not pay for the probes on its
/// recursive path (spec/design/cost.md §7.1).
#[inline(never)]
fn resolve_binary_with_host_operators(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let mut host_operand = false;
    for e in [lhs, rhs] {
        if is_adaptable_operand(e) {
            continue;
        }
        // A probe of the operand's type: whichever path resolves the operator resolves the operand
        // again, so what the probe collected is dropped.
        let m = mark_probe(agg, params);
        let probed = resolve(scope, e, None, agg, params);
        rewind_probe(agg, params, &m);
        let (_, t) = probed?;
        // A preloaded type (bytea, uuid) is a built-in type: the built-in operators take it first
        // (extensibility.md §4.2.2, layout-classes.md §13.7).
        if super::host_unify::is_host_registered(&t) {
            host_operand = true;
        }
    }
    // The reserved operators and the host operators of the symbol are ranked together (D1 items
    // 2–3, builtin-registration.md §7 step 6c item 3): an exact match first, the reserved one before
    // a host one; then the coercion pass's cheapest candidate, a tie going to the reserved tier;
    // then the unknown-argument pass tier by tier. Each attempt that falls through is discarded and
    // the next resolves the operands again, so what it collected is dropped first; a ranked loser
    // is resolved again only when it wins.
    let sym = binary_op_symbol(op);
    let m = mark_probe(agg, params);
    if !host_operand {
        // The reserved operators over the operands as written.
        let builtin = resolve_builtin_binary(scope, op, lhs, rhs, agg, params);
        if let Err(e) = &builtin
            && !is_operator_mismatch(e)
        {
            return builtin;
        }
        let builtin_cost = builtin_operator_cost(op, params);
        if builtin.is_ok() && builtin_cost == 0 {
            return builtin;
        }
        rewind_probe(agg, params, &m);
        let host = resolve_host_operator(scope, sym, lhs, rhs, agg, params);
        let host_cost = params.operator_cost;
        match (builtin, host) {
            // Only the host operators take the operands.
            (Err(_), Err(e)) => return Err(e),
            (Err(_), Ok(Some(r))) => return Ok(r),
            (Err(e), Ok(None)) => return Err(e),
            // A strictly cheaper host operator (D1 item 2).
            (Ok(_), Ok(Some(r)))
                if host_cost != OPERATOR_UNKNOWN_PASS && host_cost < builtin_cost =>
            {
                return Ok(r);
            }
            _ => {}
        }
        rewind_probe(agg, params, &m);
        return resolve_builtin_binary(scope, op, lhs, rhs, agg, params);
    }
    // A host operand: the host operators over it as written, and the reserved operators over it
    // converted through its implicit cast (extensibility.md §4.2.2 step 3), ranked together.
    let host = resolve_host_operator(scope, sym, lhs, rhs, agg, params)?;
    let host_cost = params.operator_cost;
    let host = match host {
        Some(r) if host_cost == 0 => return Ok(r),
        h => h,
    };
    rewind_probe(agg, params, &m);
    params.host_cast_cost = 0;
    let builtin = resolve_builtin_binary_step(scope, op, lhs, rhs, agg, params);
    let builtin_cost = builtin_operator_cost(op, params) + params.host_cast_cost;
    if host.is_none() {
        return builtin;
    }
    match &builtin {
        Err(e) if !is_operator_mismatch(e) => return builtin,
        Err(_) => {}
        // The reserved tier decides an unknown-argument call first (D1 item 3), and takes a tie.
        Ok(_) if host_cost == OPERATOR_UNKNOWN_PASS || builtin_cost <= host_cost => {
            return builtin;
        }
        Ok(_) => {}
    }
    rewind_probe(agg, params, &m);
    match resolve_host_operator(scope, sym, lhs, rhs, agg, params)? {
        Some(r) => Ok(r),
        None => builtin,
    }
}

/// The coercion cost of the reserved operator the built-in resolution of `op` just chose (with a
/// host operand's conversion, `retry_with_host_operands`): the matcher's, for the symbols it chooses
/// among by cost; 0 for one an operand type alone selects (`||`, containment) or a comparison (D8).
fn builtin_operator_cost(op: BinaryOp, params: &ParamTypes) -> i64 {
    match op {
        BinaryOp::Add
        | BinaryOp::Sub
        | BinaryOp::Mul
        | BinaryOp::Div
        | BinaryOp::Mod
        | BinaryOp::BitAnd
        | BinaryOp::BitOr
        | BinaryOp::BitXor
        | BinaryOp::StrictlyLeft
        | BinaryOp::StrictlyRight => params.operator_cost,
        _ => 0,
    }
}

/// The built-in resolution of a binary operator followed, when that declines, by
/// extensibility.md §4.2.2's step 3 ([`host_operand_step`]). A comparison keeps host-types.md §5.2's
/// own rule. With no implicit host → built-in cast registered it is the built-in resolution alone,
/// adding no frame to an operator chain's recursive path (spec/design/cost.md §7.1).
pub(crate) fn resolve_builtin_binary_step(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if !overloadable_operator(op) || !casts_host_to_builtin(host_registry(scope)) {
        let r = resolve_builtin_binary(scope, op, lhs, rhs, agg, params);
        // The operands as written: no conversion, whatever a nested operator's left.
        params.host_cast_cost = 0;
        return r;
    }
    resolve_builtin_binary_converting(scope, op, lhs, rhs, agg, params)
}

#[inline(never)]
fn resolve_builtin_binary_converting(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let sym = binary_op_symbol(op);
    host_operand_step(
        scope,
        OperandStepForm::Binary(op),
        &[lhs, rhs],
        &row_families(reserved_of(scope).symbol_rows(sym), &|o| {
            o.kind != "function" && o.arity == 2
        }),
        &|ops, agg, params| match ops {
            None => {
                // The operands as written: no conversion, whatever a nested operator's left.
                let r = resolve_builtin_binary(scope, op, lhs, rhs, agg, params);
                params.host_cast_cost = 0;
                r
            }
            Some(o) => resolve_builtin_binary(scope, op, &o[0], &o[1], agg, params),
        },
        agg,
        params,
    )
}

/// The form of a built-in operator node, or resolver-routed function call, whose outcome
/// [`host_operand_step`] memoizes (`HostProbes::operand_steps`), with its operands.
#[derive(Clone, PartialEq, Eq, Debug)]
pub(crate) enum OperandStepForm {
    Binary(BinaryOp),
    Like {
        insensitive: bool,
    },
    Regex {
        insensitive: bool,
        similar: bool,
    },
    /// A call of a resolver-routed built-in function (a scalar one, or a set-returning one in FROM)
    /// of this name.
    Call(String),
}

/// A built-in operator's (or resolver-routed function's) resolution over its operands: as written
/// (`None`), or the given operands, some converted.
pub(crate) type OperandResolver<'a> =
    dyn Fn(Option<&[Expr]>, &mut AggCtx, &mut ParamTypes) -> Result<(RExpr, ResolvedType)> + 'a;

/// The family of a built-in operator's operand or a resolver-routed function's argument at a
/// position (host-types.md §5.2): the built-in families a host value there may convert into, or
/// `known` false for every built-in type.
pub(crate) type SlotFamilies<'a> = dyn Fn(usize) -> (Vec<&'static str>, bool) + 'a;

/// The slot family read from the catalog rows of `rows` that `keep` selects
/// ([`operator_families`]).
pub(crate) fn row_families<'a>(
    rows: &'a [&'static OperatorDesc],
    keep: &'a dyn Fn(&OperatorDesc) -> bool,
) -> impl Fn(usize) -> (Vec<&'static str>, bool) + 'a {
    move |pos| operator_families(rows, keep, pos)
}

/// Resolve a built-in operator by `resolve_with` over its operands as written, then, when that
/// declines them ([`operands_decline`]), by extensibility.md §4.2.2's step 3
/// ([`retry_with_host_operands`]), raising the first error when that fails too. `families` is the
/// family of each operand position ([`row_families`] over the operator's catalog rows). The
/// operator node's outcome is memoized per scope (`HostProbes::operand_steps`, keyed by `form` and
/// the operands), so a later resolution of the node takes the path the first took without resolving
/// its operands for the other — nesting stays quadratic, not exponential.
#[allow(clippy::too_many_arguments)]
pub(crate) fn host_operand_step(
    scope: &Scope,
    form: OperandStepForm,
    operands: &[&Expr],
    families: &SlotFamilies,
    resolve_with: &OperandResolver,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if !casts_host_to_builtin(host_registry(scope)) || operands.is_empty() {
        return resolve_with(None, agg, params);
    }
    let key = operands[0].location().0;
    let seen = scope
        .host_probes
        .borrow()
        .operand_steps
        .get(&key)
        .and_then(|bucket| {
            bucket
                .iter()
                .find(|(f, ops, _)| {
                    *f == form
                        && ops.len() == operands.len()
                        && ops.iter().zip(operands).all(|(a, b)| a == *b)
                })
                .map(|e| e.2)
        });
    match seen {
        Some(false) => return resolve_with(None, agg, params),
        Some(true) => {
            // The operands as written declined before: step 3 directly.
            if let Some(r) =
                retry_with_host_operands(scope, operands, families, resolve_with, agg, params)
            {
                return Ok(r);
            }
            return resolve_with(None, agg, params);
        }
        None => {}
    }
    let m = mark_probe(agg, params);
    let err = match resolve_with(None, agg, params) {
        Err(err) if operands_decline(&err, operands) => err,
        r => return r,
    };
    rewind_probe(agg, params, &m);
    let r = retry_with_host_operands(scope, operands, families, resolve_with, agg, params);
    scope
        .host_probes
        .borrow_mut()
        .operand_steps
        .entry(key)
        .or_default()
        .push((
            form,
            operands.iter().map(|e| (*e).clone()).collect(),
            r.is_some(),
        ));
    r.ok_or(err)
}

/// Whether `err`, from a built-in operator's resolution over its operands as written, declines them
/// (extensibility.md §4.2.2 step 1): an operator mismatch, or a bare string literal operand the
/// other operand's type does not read (22P02) — the literal is the other operand's type only as
/// written, and is read as the converted type's when step 3 converts it, as PostgreSQL reads an
/// unknown literal as the operator's chosen type (host-types.md §5.2).
fn operands_decline(err: &EngineError, operands: &[&Expr]) -> bool {
    if is_operator_mismatch(err) {
        return true;
    }
    err.state == SqlState::InvalidTextRepresentation
        && operands
            .iter()
            .any(|a| matches!(a, Expr::Literal(Literal::Text(_), _)))
}

/// Run a built-in operator's resolution once more (`resolve_with`) over its operands, each operand
/// of a host-registered type written as a `CAST` through the registered implicit cast into its
/// family (host-types.md §5.2 "A built-in operator's operand"): extensibility.md §4.2.2 step 3.
/// `families(pos)` is the family of the operand at `pos`. `None` when no operand converts or the
/// resolution still fails, with what the attempt collected dropped: the caller raises its step-1
/// error.
fn retry_with_host_operands(
    scope: &Scope,
    operands: &[&Expr],
    families: &SlotFamilies,
    resolve_with: &OperandResolver,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Option<(RExpr, ResolvedType)> {
    let registry = host_registry(scope);
    let mut ops: Vec<Option<Expr>> = vec![None; operands.len()];
    let mut cast_cost = 0;
    for (i, a) in operands.iter().enumerate() {
        if is_adaptable_operand(a) || matches!(a, Expr::Literal(Literal::Null, _)) {
            continue;
        }
        // The operand itself fails to resolve: so would the retry.
        let t = super::host_unify::probe_host_arg(scope, a, agg, params)?;
        let (fams, known) = families(i);
        let Some(c) = host_families_cast(registry, &t, &fams, known) else {
            continue;
        };
        ops[i] = Some(super::host_unify::host_cast_expr(a, c));
        cast_cost += i64::from(c.cost);
    }
    if ops.iter().all(Option::is_none) {
        return None;
    }
    let converted: Vec<Expr> = ops
        .into_iter()
        .zip(operands)
        .map(|(c, a)| c.unwrap_or_else(|| (*a).clone()))
        .collect();
    let m = mark_probe(agg, params);
    match resolve_with(Some(&converted), agg, params) {
        Ok(r) => {
            // The conversion's cost joins the operator's, for resolve_binary's ranking (D1 item 2).
            params.host_cast_cost = cast_cost;
            Some(r)
        }
        Err(_) => {
            rewind_probe(agg, params, &m);
            None
        }
    }
}

/// Resolve a call of a resolver-routed built-in function (`args` after `host_slot_args`) by
/// `dispatch`: over the arguments as written (`None`; its dedicated resolver, then the host
/// functions of the name — [`resolve_host_overloaded_call`](super::resolve_host_overloaded_call)),
/// then, when that declines them, once more by the resolver alone with each host argument converted
/// through its one implicit cast into a built-in type (`Some`): host-types.md §5.2 "A
/// resolver-routed function's argument" — the order of a built-in operator's steps
/// (extensibility.md §4.2.2). Such a function has no catalog rows to name a family, so every
/// built-in type is one; the first error stands when the retry fails too. Its own never-inlined
/// frame, off the recursive path of a call without host casts registered (spec/design/cost.md
/// §7.1).
#[inline(never)]
pub(crate) fn resolve_hand_routed_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    dispatch: &OperandResolver,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let operands: Vec<&Expr> = args.iter().collect();
    host_operand_step(
        scope,
        OperandStepForm::Call(name.to_string()),
        &operands,
        &any_builtin_family,
        dispatch,
        agg,
        params,
    )
}

/// Match a call against the host functions of its name alone, as [`resolve_scalar_func`] matches
/// its host half (extensibility.md §4.2): an exact signature, the argument-coercion pass, then the
/// bare-string-literal retry, over the forms the call's notation gives them (named arguments,
/// defaults, VARIADIC; extensibility.md §4.2.7). It serves a name a dedicated resolver owns once
/// that resolver declines the call ([`resolve_host_overloaded_call`](super::resolve_host_overloaded_call)),
/// and a call only a host function can take (named notation or the VARIADIC keyword where no
/// built-in row takes it, [`resolve_host_only_call`]). `None` when none matches, and for `*`.
#[inline(never)]
#[allow(clippy::too_many_arguments)]
pub(crate) fn resolve_host_function_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    star: bool,
    variadic: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    if star {
        return Ok(None);
    }
    check_named_call(arg_names, variadic)?;
    let registry = host_registry(scope);
    let forms = call_forms(registry, name, args.len(), arg_names, variadic);
    if forms.is_empty() {
        return Ok(None);
    }
    let mut rargs = Vec::with_capacity(args.len());
    let mut tys = Vec::with_capacity(args.len());
    for a in args {
        let (r, t) = resolve_arg(scope, a, None, agg, params)?;
        rargs.push(r);
        tys.push(t);
    }
    let sig_of = |k: usize| forms[k].arg_types.as_ref();
    if let Some(k) = host_exact_sig_match(&sig_of, &form_indexes(&forms), &tys) {
        return finish_host_call(scope, name, &forms[k], rargs, None, false, params).map(Some);
    }
    if let Some(r) = resolve_coerced_call_with(
        scope, name, args, &forms, false, &mut rargs, &tys, agg, params,
    )? {
        return Ok(Some(r));
    }
    if let Some(literals) = bare_string_literals(args) {
        return resolve_host_literal_call(
            scope, name, args, &forms, rargs, &tys, &literals, false, agg, params,
        );
    }
    Ok(None)
}

/// Resolve a call only host functions can take — named notation on a name whose built-in rows have
/// no parameter names, or the VARIADIC keyword on a name with no built-in variadic function —
/// against the host functions of its name (extensibility.md §4.2.7). No match is 42883, naming an
/// argument no function of the name has as a parameter when there is one.
#[inline(never)]
#[allow(clippy::too_many_arguments)]
pub(crate) fn resolve_host_only_call(
    scope: &Scope,
    name: &str,
    args: &[Expr],
    arg_names: Option<&[Option<String>]>,
    star: bool,
    variadic: bool,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if let Some(r) =
        resolve_host_function_call(scope, name, args, arg_names, star, variadic, agg, params)?
    {
        return Ok(r);
    }
    if star {
        return Err(EngineError::new(
            SqlState::SyntaxError,
            "* is only valid as the argument of COUNT",
        ));
    }
    Err(named_call_no_match(host_registry(scope), name, arg_names))
}

/// The slot family of a resolver-routed function's argument: every built-in type.
pub(crate) fn any_builtin_family(_: usize) -> (Vec<&'static str>, bool) {
    (Vec::new(), false)
}

/// The slot family of a set-returning function's argument: the families of its `[[set_returning]]`
/// rows at the position (a polymorphic slot taking none), or every built-in type when no row covers
/// it.
pub(crate) fn set_returning_families<'a>(
    tier: &'a ReservedTier,
    name: &'a str,
) -> impl Fn(usize) -> (Vec<&'static str>, bool) + 'a {
    let rows = tier.set_returning_rows(name);
    move |pos| {
        let mut fams = Vec::new();
        let mut known = false;
        for r in rows {
            if pos >= r.arg_families.len() {
                continue;
            }
            known = true;
            let f = r.arg_families[pos];
            if !polymorphic_family(f) && !fams.contains(&f) {
                fams.push(f);
            }
        }
        (fams, known)
    }
}

/// The family of an operator's operand at position `pos` (host-types.md §5.2): the families of the
/// slots at `pos` of the catalog rows of `rows` that `keep` selects, a polymorphic slot
/// (anyelement, anyarray, anyrange, …) taking no conversion. `known` is false when the catalog has
/// no row for the operator (the JSON operators): every built-in type is then its family.
pub(crate) fn operator_families(
    rows: &[&'static OperatorDesc],
    keep: &dyn Fn(&OperatorDesc) -> bool,
    pos: usize,
) -> (Vec<&'static str>, bool) {
    let mut fams = Vec::new();
    let mut known = false;
    for o in rows {
        if !keep(o) || pos >= o.arg_families.len() {
            continue;
        }
        known = true;
        let f = o.arg_families[pos];
        if !polymorphic_family(f) && !fams.contains(&f) {
            fams.push(f);
        }
    }
    (fams, known)
}

/// Whether a catalog slot family is polymorphic ("any", "anyelement", "anyarray", "anycompatible",
/// "anyrange", …).
pub(crate) fn polymorphic_family(f: &str) -> bool {
    f.starts_with("any")
}

/// The registered implicit cast converting a value of type `t` into one of the built-in families
/// `fams` (host-types.md §5.2): the one implicit cast from `t` whose target is a member type of one
/// of them, or, with `known` false, any built-in type. `None` when `t` is not host-registered, or no
/// cast, or more than one, reaches them.
pub(crate) fn host_families_cast<'r>(
    registry: &'r ExtensionRegistry,
    t: &ResolvedType,
    fams: &[&str],
    known: bool,
) -> Option<&'r HostCastEntry> {
    let ResolvedType::Host(h) = t else {
        return None;
    };
    if h.preloaded() {
        return None;
    }
    let src = SigType::of_entry(h);
    let mut found: Option<&HostCastEntry> = None;
    for c in &registry.hosts.casts {
        if c.context != CastContext::Implicit || c.source != src || c.target.is_host() {
            continue;
        }
        if known {
            let target = c.target_type(registry);
            if !fams.iter().any(|f| slot_matches(f, &target)) {
                continue;
            }
        }
        if found.is_some() {
            return None;
        }
        found = Some(c);
    }
    found
}

/// Whether a built-in resolution error says the operand types do not fit the operator (so a host
/// operator may still match), not that an operand itself is wrong.
pub(crate) fn is_operator_mismatch(err: &EngineError) -> bool {
    matches!(
        err.state,
        SqlState::UndefinedFunction | SqlState::DatatypeMismatch | SqlState::AmbiguousFunction
    )
}

/// Every binary operator, for mapping a symbol back to its operator.
const BINARY_OPS: &[BinaryOp] = &[
    BinaryOp::Add,
    BinaryOp::Sub,
    BinaryOp::Mul,
    BinaryOp::Div,
    BinaryOp::Mod,
    BinaryOp::Concat,
    BinaryOp::Contains,
    BinaryOp::ContainedBy,
    BinaryOp::Overlaps,
    BinaryOp::StrictlyLeft,
    BinaryOp::StrictlyRight,
    BinaryOp::NotExtendRight,
    BinaryOp::NotExtendLeft,
    BinaryOp::Adjacent,
    BinaryOp::JsonGet,
    BinaryOp::JsonGetText,
    BinaryOp::JsonGetPath,
    BinaryOp::JsonGetPathText,
    BinaryOp::JsonHasKey,
    BinaryOp::JsonHasAnyKey,
    BinaryOp::JsonHasAllKeys,
    BinaryOp::JsonDeletePath,
    BinaryOp::JsonPathExists,
    BinaryOp::JsonPathMatch,
    BinaryOp::Tilde,
    BinaryOp::BitAnd,
    BinaryOp::BitOr,
    BinaryOp::BitXor,
];

/// Whether the built-in resolution of the binary operator spelled `symbol` accepts operands of
/// types `left` and `right` (extensibility.md §4.2.2: a registration it would always shadow is
/// 42723). It runs the built-in resolution over two typed NULLs.
pub(crate) fn builtin_operator_accepts(
    registry: Option<&ExtensionRegistry>,
    symbol: &str,
    left: &GenSlot,
    right: &GenSlot,
) -> bool {
    let Some(op) = BINARY_OPS
        .iter()
        .copied()
        .find(|op| binary_op_symbol(*op) == symbol)
    else {
        return false;
    };
    if left.concrete_scalar()
        && right.concrete_scalar()
        && (left.sig.is_host() || right.sig.is_host())
    {
        // Among scalar pairs the built-ins accept a host operand only in `||` beside text.
        if op != BinaryOp::Concat {
            return false;
        }
        let other = if left.sig.is_host() {
            &right.sig
        } else {
            &left.sig
        };
        return !other.is_host() && other.scalar().is_text_like();
    }
    let typed = |t: &GenSlot| Expr::Cast {
        inner: Box::new(Expr::Literal(Literal::Null, SrcPos::NONE)),
        type_name: t.name(),
        type_mod: None,
        pos: SrcPos::NONE,
        cast_pos: SrcPos::NONE,
        type_pos: SrcPos::NONE,
        noop: Default::default(),
    };
    let mut engine = Engine::new();
    if let Some(reg) = registry
        && !reg.hosts.types.is_empty()
    {
        engine.set_environment(crate::Environment::with_host_types(&reg.hosts));
    }
    resolve_builtin_binary(
        &Scope::empty(&engine),
        op,
        &typed(left),
        &typed(right),
        &mut AggCtx::Forbidden,
        &mut ParamTypes::default(),
    )
    .is_ok()
}

/// Resolve CAST(x AS T) by a database's catalog cast of the pair (a CREATE CAST whose source or
/// target is an enum, composite or table row type, an array or a range, builtin-registration.md
/// D12b): the cast function's call. As in PostgreSQL, a database cast of the pair wins over jed's
/// own (an I/O cast, an element-wise array cast). `Ok(None)` leaves the cast to the other
/// resolutions: an untyped literal, NULL or parameter operand (read by the target's input, not
/// cast), a target with a modifier or a domain target, or no catalog cast of the pair, rewinding
/// what the probe collected.
fn resolve_catalog_cast(
    scope: &Scope,
    inner: &Expr,
    type_name: &str,
    type_mod: &Option<TypeMod>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    let registry = host_registry(scope);
    if registry.hosts.catalog_casts.is_empty()
        || is_adaptable_operand(inner)
        || matches!(inner, Expr::Param(..))
        || type_mod.is_some()
    {
        return Ok(None);
    }
    let snap = scope.catalog.read_snap();
    let Ok(sp) = snap.func_type_spelling(type_name, false) else {
        return Ok(None);
    };
    let Some(t) = snap.def_type_of(&sp) else {
        return Ok(None);
    };
    if t.b.domain.is_some() {
        return Ok(None);
    }
    let target = t.rt().clone();
    if !registry
        .hosts
        .catalog_casts
        .iter()
        .any(|c| c.dst_rt.as_ref() == Some(&target))
    {
        return Ok(None);
    }
    let Some(source) = super::host_unify::probe_host_arg(scope, inner, agg, params) else {
        return Ok(None);
    };
    let Some(cc) = registry
        .hosts
        .catalog_cast(&source, &target, CastContext::Explicit)
    else {
        return Ok(None);
    };
    let (rinner, _) = resolve(scope, inner, None, agg, params)?;
    note_host_call(params, registry, cc.func);
    Ok(Some((host_cast_node(registry, cc, rinner), target)))
}

/// Resolve a CAST whose target or operand is a host type (host-types.md §5): `Ok(None)` leaves
/// every other cast to the built-in resolution. A registered cast of the pair wins over the I/O
/// casts.
pub(crate) fn resolve_host_cast(
    scope: &Scope,
    inner: &Expr,
    type_name: &str,
    type_mod: &Option<TypeMod>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    // A database's cast over a catalog type (CREATE CAST, builtin-registration.md D12b).
    if let Some(r) = resolve_catalog_cast(scope, inner, type_name, type_mod, agg, params)? {
        return Ok(Some(r));
    }
    let registry = host_registry(scope);
    // The preloaded types first, then the registered ones (host-types.md §2.2).
    if let Some(h) = registry.hosts.named(type_name) {
        if h.is_time() {
            return resolve_cast_to_time(scope, registry, h, inner, type_mod, agg, params)
                .map(Some);
        }
        if h.is_timestamp() {
            // A cast into timestamp (timestamp.md §3, timezones.md §9.3), its typmod the codec's.
            return resolve_cast_to_timestamp(scope, registry, h, inner, type_mod, agg, params)
                .map(Some);
        }
        if h.is_timestamptz() {
            // A cast into timestamptz (timestamp.md §3, timezones.md §9.3), its typmod the codec's.
            return resolve_cast_to_timestamptz(scope, registry, h, inner, type_mod, agg, params)
                .map(Some);
        }
        if h.is_date() {
            // A cast into date (date.md §6).
            return resolve_cast_to_date(scope, registry, h, inner, type_mod, agg, params)
                .map(Some);
        }
        if h.is_interval() {
            // A cast into interval (interval.md §6), its typmod the codec's.
            return resolve_cast_to_interval(scope, registry, h, inner, type_mod, agg, params)
                .map(Some);
        }
        if type_mod.is_none() {
            return resolve_cast_to_host(scope, registry, h, inner, agg, params).map(Some);
        }
        if h.preloaded() || !h.has_typmod() {
            return Err(EngineError::new(
                SqlState::FeatureNotSupported,
                format!("a type modifier is not supported for type {}", h.name),
            ));
        }
        // A target written with a typmod (host-types.md §2.5): the cast, then typmod_apply under
        // the explicit rule — unless the operand already has that typmod.
        let htm = host_typmod_in(h, type_mod)?;
        if let (Some(tm), true) = (htm, h.has_typmod_input()) {
            // A type with a typmod input reads text under the typmod in place of the I/O cast and
            // typmod_apply (host-types.md §2.5, builtin-registration.md §7 step 6c item 6c).
            if let Some(r) = resolve_typmod_input_cast(scope, h, tm, inner, agg, params)? {
                return Ok(Some(r));
            }
        }
        let (node, t) = resolve_cast_to_host(scope, registry, h, inner, agg, params)?;
        return Ok(Some((
            host_typmod_node(node, h, htm, derive_typmod(scope, inner), false),
            t,
        )));
    }
    // A host operand to a non-host target: a registered cast, else the I/O cast to text, else the
    // built-in cast resolution reports it exactly as for a built-in island source (layout-classes.md
    // §13.1): no cast, 42846.
    if registry.hosts.types.is_empty()
        || is_adaptable_operand(inner)
        || matches!(inner, Expr::Param(..))
    {
        return Ok(None);
    }
    if type_name.ends_with("[]") {
        return Ok(None);
    }
    // Reuse the source type across nested probes. The chosen cast still
    // resolves its input for bindings and any error from the real pass.
    if super::host_unify::probe_host_arg(scope, inner, agg, params)
        .is_some_and(|t| !matches!(t, ResolvedType::Host(_)))
    {
        return Ok(None);
    }
    let m = mark_probe(agg, params);
    let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
    let ResolvedType::Host(src) = &ity else {
        // Not a host operand: the built-in cast resolves it again, so drop what this probe collected.
        rewind_probe(agg, params, &m);
        return Ok(None);
    };
    let (target, tm) = resolve_type_and_typmod(type_name, type_mod)?;
    if let Some(hc) = registry
        .hosts
        .cast(&SigType::of_entry(src), &SigType::Scalar(target))
    {
        note_host_call(params, registry, hc.func);
        // A target with a type modifier coerces the cast function's result to it, as the built-in
        // cast to that modifier does (host-types.md §5.2): PostgreSQL's length-coercion step.
        let node =
            registered_cast_typmod(host_cast_node(registry, hc, rinner), target, tm, params)?;
        return Ok(Some((node, resolved_type_of(target))));
    }
    if target.is_bpchar() {
        let node = cast_to_bpchar(rinner, ity.clone(), tm.varchar_len, params)?;
        return Ok(Some((node, ResolvedType::Bpchar)));
    }
    if target.is_text() {
        let node = cast_to_text(rinner, ity.clone(), target, tm.varchar_len, params)?;
        return Ok(Some((node, ResolvedType::Text)));
    }
    rewind_probe(agg, params, &m);
    Ok(None)
}

/// Resolve a cast of text to host type `h` written with typmod `tm`, `h` having a typmod input
/// (host-types.md §2.5): a string literal is read under the typmod at resolve — a constant, in the
/// session when the input reads one, its consult noted — and runtime text (text or bpchar) is one
/// [`RExpr::HostTypmod`] node reading it under the typmod at evaluation, STABLE when the input reads
/// the session. `None` for any other operand, which takes the I/O cast and `typmod_apply`.
fn resolve_typmod_input_cast(
    scope: &Scope,
    h: &HostEntry,
    tm: i32,
    inner: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    let target = ResolvedType::Host(h.clone());
    if let Expr::Literal(Literal::Text(text), pos) = inner {
        let iz = h.typmod_reads_session().then(|| scope.catalog.input_zone());
        let v = crate::host_type::read_typmod_input(h, text, tm, iz.as_ref(), None)
            .map_err(|err| err.with_position(pos.0))?;
        note_session_zone(Some(params), iz.as_ref());
        return Ok(Some((RExpr::ConstHost(v), target)));
    }
    if matches!(inner, Expr::Literal(..) | Expr::Param(..)) || is_adaptable_operand(inner) {
        return Ok(None);
    }
    let m = mark_probe(agg, params);
    let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
    if !matches!(ity, ResolvedType::Text | ResolvedType::Bpchar) {
        rewind_probe(agg, params, &m);
        return Ok(None);
    }
    params.nonimmutable |= h.typmod_reads_session();
    Ok(Some((host_typmod_input_node(rinner, h, tm), target)))
}

/// Coerce a registered cast's result `node` to a built-in target's type modifier, as the built-in
/// cast to that modifier does (host-types.md §5.2): PostgreSQL's length-coercion step.
pub(crate) fn registered_cast_typmod(
    node: RExpr,
    target: ScalarType,
    tm: Typmod,
    params: &mut ParamTypes,
) -> Result<RExpr> {
    if target.is_text_like() && tm.varchar_len.is_some() {
        return if target.is_bpchar() {
            cast_to_bpchar(node, ResolvedType::Text, tm.varchar_len, params)
        } else {
            cast_to_text(node, ResolvedType::Text, target, tm.varchar_len, params)
        };
    }
    if target.is_decimal() && tm.decimal.is_some() {
        // numeric(p,s) rounds and checks the precision (22003), the decimal identity cast.
        return Ok(RExpr::Cast {
            inner: Box::new(node),
            target,
            typmod: tm.decimal,
            varchar_len: None,
            trap: cast_trap_class(&resolved_type_of(target), target, tm.decimal.as_ref()),
            temporal: None,
            kreg: None,
            to_entry: None,
        });
    }
    if tm.temporal.is_some() {
        // timestamp(p) / timestamptz(p) / time(p) / a qualified interval rounds or cuts the value,
        // as the built-in cast's scaling Cast does.
        return Ok(RExpr::Cast {
            inner: Box::new(node),
            target,
            typmod: None,
            varchar_len: None,
            trap: TrapClass::May,
            temporal: tm.temporal,
            kreg: None,
            to_entry: None,
        });
    }
    Ok(node)
}

/// Resolve a cast into `time` (`h`), a built-in with no scalar member (builtin-registration.md §3.6
/// item 5; time.md §7): a string literal is read by its input (a `time(p)` target rounds the
/// constant); runtime text / bpchar parses per row (STABLE — 42P17 in an index expression, like
/// PostgreSQL's time_in); timestamp / interval take their time of day (immutable); timestamptz does
/// so in the session zone (stable); a time operand is the identity (a `time(p)` target rounds it).
/// `$1::time` declares the parameter as time; a NULL adapts. A host type's registered cast into time
/// applies, then the typmod (host-types.md §5.2). Any other source has no cast (42846).
fn resolve_cast_to_time(
    scope: &Scope,
    registry: &ExtensionRegistry,
    h: &HostEntry,
    inner: &Expr,
    type_mod: &Option<TypeMod>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let tm = match type_mod {
        Some(tm) => h.decl_typmod_of(tm)?,
        None => Typmod::NONE,
    };
    let target = ResolvedType::Host(h.clone());
    // A `time(p)` target rounds the converted value: a scaling cast into the entry, over its class
    // carrier.
    let scale = |node: RExpr| match tm.temporal {
        Some(t) => RExpr::Cast {
            inner: Box::new(node),
            target: h.layout.carrier(),
            typmod: None,
            varchar_len: None,
            trap: TrapClass::May,
            temporal: Some(t),
            kreg: None,
            to_entry: Some(h.clone()),
        },
        None => node,
    };
    match inner {
        Expr::Literal(Literal::Text(s), pos) => {
            // The literal's input error points at the literal (error-fields.md §10.2).
            let v = crate::host_type::parse_host_in(h, s, None)
                .and_then(|v| h.apply_inline_typmod(v, &tm))
                .map_err(|e| e.with_position(pos.0))?;
            return Ok((value_to_rexpr(&v), target));
        }
        Expr::Param(n1, _) => {
            let ct = ColType::Host(HostUse::of(h.clone()));
            let (node, t) = resolve_param_node(scope, *n1, Some(ct), target, params)?;
            return Ok((scale(node), t));
        }
        _ => {}
    }
    let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
    if let ResolvedType::Host(src) = &ity
        && src.name != h.name
        && let Some(sig) = sig_of_resolved(&ity)
        && let Some(hc) = registry.hosts.cast(&sig, &SigType::of_entry(h))
    {
        note_host_call(params, registry, hc.func);
        return Ok((scale(host_cast_node(registry, hc, rinner)), target));
    }
    match &ity {
        ResolvedType::Null => Ok((rinner, target)),
        t if t.is_time() => Ok((scale(rinner), target)),
        t if matches!(t, ResolvedType::Text | ResolvedType::Bpchar)
            || t.is_timestamptz()
            || t.is_timestamp()
            || t.is_interval() =>
        {
            params.nonimmutable |=
                matches!(ity, ResolvedType::Text | ResolvedType::Bpchar) || ity.is_timestamptz();
            Ok((
                scale(RExpr::DateConvert {
                    inner: Box::new(rinner),
                    to: DateTarget::Time,
                }),
                target,
            ))
        }
        _ => Err(cast_missing_error(&ity, &h.name)),
    }
}

/// Resolve a cast into `timestamp` (`h`), a built-in with no scalar member (builtin-registration.md
/// §3.6 item 5; timestamp.md §3, timezones.md §9.3): a string literal is read by its input (a
/// `timestamp(p)` target rounds the constant); runtime text / bpchar parses per row (STABLE — 42P17
/// in an index expression, like PostgreSQL's timestamp_in); a date is its midnight (immutable); a
/// timestamptz its wall clock in the session zone (stable); a timestamp operand is the identity (a
/// `timestamp(p)` target rounds it). `$1::timestamp` declares the parameter as timestamp; a NULL
/// adapts. A host type's registered cast into timestamp applies, then the typmod (host-types.md
/// §5.2). Any other source has no cast (42846).
fn resolve_cast_to_timestamp(
    scope: &Scope,
    registry: &ExtensionRegistry,
    h: &HostEntry,
    inner: &Expr,
    type_mod: &Option<TypeMod>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let tm = match type_mod {
        Some(tm) => h.decl_typmod_of(tm)?,
        None => Typmod::NONE,
    };
    let target = ResolvedType::Host(h.clone());
    // A `timestamp(p)` target rounds the converted value (timestamp.md §8): a scaling cast into the
    // entry, over its class carrier.
    let scale = |node: RExpr| match tm.temporal {
        Some(t) => RExpr::Cast {
            inner: Box::new(node),
            target: h.layout.carrier(),
            typmod: None,
            varchar_len: None,
            trap: TrapClass::May,
            temporal: Some(t),
            kreg: None,
            to_entry: Some(h.clone()),
        },
        None => node,
    };
    match inner {
        Expr::Literal(Literal::Text(s), pos) => {
            // The literal's input error points at the literal (error-fields.md §10.2).
            let v = crate::host_type::parse_host_in(h, s, None)
                .and_then(|v| h.apply_inline_typmod(v, &tm))
                .map_err(|e| e.with_position(pos.0))?;
            return Ok((value_to_rexpr(&v), target));
        }
        Expr::Param(n1, _) => {
            let ct = ColType::Host(HostUse::of(h.clone()));
            let (node, t) = resolve_param_node(scope, *n1, Some(ct), target, params)?;
            return Ok((scale(node), t));
        }
        _ => {}
    }
    let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
    if let ResolvedType::Host(src) = &ity
        && src.name != h.name
        && let Some(sig) = sig_of_resolved(&ity)
        && let Some(hc) = registry.hosts.cast(&sig, &SigType::of_entry(h))
    {
        note_host_call(params, registry, hc.func);
        return Ok((scale(host_cast_node(registry, hc, rinner)), target));
    }
    match &ity {
        ResolvedType::Null => Ok((rinner, target)),
        t if t.is_timestamp() => Ok((scale(rinner), target)),
        t if matches!(t, ResolvedType::Text | ResolvedType::Bpchar)
            || t.is_timestamptz()
            || t.is_date() =>
        {
            // A cross-family or runtime-text conversion (timezones.md §9.3): text parses per row
            // (STABLE, as PostgreSQL's timestamp_in), timestamptz reads the session zone.
            params.nonimmutable |=
                matches!(ity, ResolvedType::Text | ResolvedType::Bpchar) || ity.is_timestamptz();
            Ok((
                scale(RExpr::DateConvert {
                    inner: Box::new(rinner),
                    to: DateTarget::Timestamp,
                }),
                target,
            ))
        }
        _ => Err(cast_missing_error(&ity, &h.name)),
    }
}

/// Resolve a cast into `timestamptz` (`h`), a built-in with no scalar member
/// (builtin-registration.md §3.6 item 5; timestamp.md §3, timezones.md §9.3): a string literal is
/// read by its session-zone input (an offset-less one in the session zone, which makes the plan
/// uncacheable and non-immutable — [`ParamTypes::note_input_zone`]; a `timestamptz(p)` target rounds
/// the constant); runtime text / bpchar parses per row in the session zone (STABLE — 42P17 in an
/// index expression, like PostgreSQL's timestamptz_in); a date or a timestamp reads its wall clock in
/// the session zone (stable); a timestamptz operand is the identity (a `timestamptz(p)` target
/// rounds it). `$1::timestamptz` declares the parameter as timestamptz; a NULL adapts. A host type's
/// registered cast into timestamptz applies, then the typmod (host-types.md §5.2). Any other source
/// has no cast (42846).
fn resolve_cast_to_timestamptz(
    scope: &Scope,
    registry: &ExtensionRegistry,
    h: &HostEntry,
    inner: &Expr,
    type_mod: &Option<TypeMod>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let tm = match type_mod {
        Some(tm) => h.decl_typmod_of(tm)?,
        None => Typmod::NONE,
    };
    let target = ResolvedType::Host(h.clone());
    // A `timestamptz(p)` target rounds the converted value (timestamp.md §8): a scaling cast into
    // the entry, over its class carrier.
    let scale = |node: RExpr| match tm.temporal {
        Some(t) => RExpr::Cast {
            inner: Box::new(node),
            target: h.layout.carrier(),
            typmod: None,
            varchar_len: None,
            trap: TrapClass::May,
            temporal: Some(t),
            kreg: None,
            to_entry: Some(h.clone()),
        },
        None => node,
    };
    match inner {
        Expr::Literal(Literal::Text(s), pos) => {
            // The literal's input error points at the literal (error-fields.md §10.2).
            let iz = scope.catalog.input_zone();
            let v = crate::host_type::parse_host_in(h, s, Some(&iz))
                .and_then(|v| h.apply_inline_typmod(v, &tm));
            params.note_input_zone(&iz);
            let v = v.map_err(|e| e.with_position(pos.0))?;
            return Ok((value_to_rexpr(&v), target));
        }
        Expr::Param(n1, _) => {
            let ct = ColType::Host(HostUse::of(h.clone()));
            let (node, t) = resolve_param_node(scope, *n1, Some(ct), target, params)?;
            return Ok((scale(node), t));
        }
        _ => {}
    }
    let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
    if let ResolvedType::Host(src) = &ity
        && src.name != h.name
        && let Some(sig) = sig_of_resolved(&ity)
        && let Some(hc) = registry.hosts.cast(&sig, &SigType::of_entry(h))
    {
        note_host_call(params, registry, hc.func);
        return Ok((scale(host_cast_node(registry, hc, rinner)), target));
    }
    match &ity {
        ResolvedType::Null => Ok((rinner, target)),
        t if t.is_timestamptz() => Ok((scale(rinner), target)),
        t if matches!(t, ResolvedType::Text | ResolvedType::Bpchar)
            || t.is_timestamp()
            || t.is_date() =>
        {
            // A cross-family or runtime-text conversion (timezones.md §9.3): each reads the
            // session zone.
            params.nonimmutable = true;
            Ok((
                scale(RExpr::DateConvert {
                    inner: Box::new(rinner),
                    to: DateTarget::Timestamptz,
                }),
                target,
            ))
        }
        _ => Err(cast_missing_error(&ity, &h.name)),
    }
}

/// Resolve a cast into `date` (`h`), a built-in with no scalar member (builtin-registration.md §3.6
/// item 5; date.md §6, types.md §5): a string literal is read by its input, a clock-relative one
/// (`'today'`, `'now'`, …) the STABLE clock node; runtime text / bpchar parses per row (STABLE —
/// 42P17 in an index expression, like PostgreSQL's date_in); a timestamp takes its day (immutable),
/// a timestamptz its day in the session zone (stable). A date operand is the identity, with no node;
/// `$1::date` declares the parameter as date; a NULL adapts. A host type's registered cast into date
/// applies (host-types.md §5.2). Any other source has no cast (42846). date takes no typmod
/// (0A000).
fn resolve_cast_to_date(
    scope: &Scope,
    registry: &ExtensionRegistry,
    h: &HostEntry,
    inner: &Expr,
    type_mod: &Option<TypeMod>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    if let Some(tm) = type_mod {
        h.decl_typmod_of(tm)?;
    }
    let target = ResolvedType::Host(h.clone());
    match inner {
        Expr::Literal(Literal::Text(s), pos) => {
            if let Some(node) = host_clock_literal(h, s, Some(params)) {
                return Ok((node, target));
            }
            // The literal's input error points at the literal (error-fields.md §10.2).
            let v =
                crate::host_type::parse_host_in(h, s, None).map_err(|e| e.with_position(pos.0))?;
            return Ok((value_to_rexpr(&v), target));
        }
        Expr::Param(n1, _) => {
            let ct = ColType::Host(HostUse::of(h.clone()));
            return resolve_param_node(scope, *n1, Some(ct), target, params);
        }
        _ => {}
    }
    let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
    if let ResolvedType::Host(src) = &ity
        && src.name != h.name
        && let Some(sig) = sig_of_resolved(&ity)
        && let Some(hc) = registry.hosts.cast(&sig, &SigType::of_entry(h))
    {
        note_host_call(params, registry, hc.func);
        return Ok((host_cast_node(registry, hc, rinner), target));
    }
    match &ity {
        ResolvedType::Null => Ok((rinner, target)),
        t if t.is_date() => Ok((rinner, target)),
        t if matches!(t, ResolvedType::Text | ResolvedType::Bpchar)
            || t.is_timestamptz()
            || t.is_timestamp() =>
        {
            params.nonimmutable |=
                matches!(ity, ResolvedType::Text | ResolvedType::Bpchar) || ity.is_timestamptz();
            Ok((
                RExpr::DateConvert {
                    inner: Box::new(rinner),
                    to: DateTarget::Date,
                },
                target,
            ))
        }
        _ => Err(cast_missing_error(&ity, &h.name)),
    }
}

/// Resolve a cast into `interval` (`h`), a built-in with no scalar member (builtin-registration.md
/// §3.6 item 5; interval.md §6, types.md §5): a string literal is read under the target's qualifier
/// (interval.md §6.1); runtime text / bpchar parses the per-row string with the literal's own
/// `parse_interval` (22007/22008 per row), then cuts it to the qualifier — STABLE, like PostgreSQL's
/// interval_in, so it flags the plan non-immutable (42P17 in an index expression); a time is the span
/// since midnight (time.md §7). An interval operand is the identity (a qualified target cuts it);
/// `$1::interval` declares the parameter as interval; a NULL adapts. A host type's registered cast
/// into interval applies, then the typmod (host-types.md §5.2). Any other source has no cast
/// (42846).
fn resolve_cast_to_interval(
    scope: &Scope,
    registry: &ExtensionRegistry,
    h: &HostEntry,
    inner: &Expr,
    type_mod: &Option<TypeMod>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let tm = match type_mod {
        Some(tm) => h.decl_typmod_of(tm)?,
        None => Typmod::NONE,
    };
    let target = ResolvedType::Host(h.clone());
    let carrier = h.layout.carrier();
    // A qualified or precise target cuts the converted value — PostgreSQL's interval_scale
    // (interval.md §6.1): a non-literal operand gets a scaling Cast over its conversion, at the
    // class carrier, as the evaluator's interval arms read it.
    let scale = |node: RExpr| match tm.temporal {
        Some(t) => RExpr::Cast {
            inner: Box::new(node),
            target: carrier,
            typmod: None,
            varchar_len: None,
            trap: TrapClass::May,
            temporal: Some(t),
            kreg: None,
            to_entry: None,
        },
        None => node,
    };
    match inner {
        Expr::Literal(Literal::Text(s), pos) => {
            // Read under the qualifier (interval.md §6.1); the literal's input error points at the
            // literal (error-fields.md §10.2).
            let v = crate::host_type::read_under_typmod(h, s, &tm, None)
                .map_err(|e| e.with_position(pos.0))?;
            return Ok((value_to_rexpr(&v), target));
        }
        Expr::Param(n1, _) => {
            let ct = ColType::Host(HostUse::of(h.clone()));
            let (node, t) = resolve_param_node(scope, *n1, Some(ct), target, params)?;
            return Ok((scale(node), t));
        }
        _ => {}
    }
    let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
    if let ResolvedType::Host(src) = &ity
        && src.name != h.name
        && let Some(sig) = sig_of_resolved(&ity)
        && let Some(hc) = registry.hosts.cast(&sig, &SigType::of_entry(h))
    {
        note_host_call(params, registry, hc.func);
        return Ok((scale(host_cast_node(registry, hc, rinner)), target));
    }
    match &ity {
        ResolvedType::Null => Ok((rinner, target)),
        t if t.is_interval() => Ok((scale(rinner), target)),
        // time → interval: the span since midnight (time.md §7), then any qualifier/precision cut.
        t if t.is_time() => Ok((
            scale(RExpr::DateConvert {
                inner: Box::new(rinner),
                to: DateTarget::Interval,
            }),
            target,
        )),
        // A qualified target cuts the parsed text (interval.md §6.1), so the one Cast both parses
        // and scales.
        ResolvedType::Text | ResolvedType::Bpchar => {
            params.nonimmutable = true;
            Ok((
                RExpr::Cast {
                    inner: Box::new(rinner),
                    target: carrier,
                    typmod: None,
                    varchar_len: None,
                    trap: TrapClass::May,
                    temporal: tm.temporal,
                    kreg: None,
                    to_entry: None,
                },
                target,
            ))
        }
        _ => Err(cast_missing_error(&ity, &h.name)),
    }
}

/// Resolve a cast of `inner` to host type `h` (host-types.md §5): a registered cast of the pair
/// wins over the I/O casts.
fn resolve_cast_to_host(
    scope: &Scope,
    registry: &ExtensionRegistry,
    h: &HostEntry,
    inner: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<(RExpr, ResolvedType)> {
    let target = ResolvedType::Host(h.clone());
    match inner {
        Expr::Literal(Literal::Text(_), _) => {
            return Ok((host_literal_const(scope, h, inner, Some(params))?, target));
        }
        Expr::Literal(Literal::Null, _) => return Ok((RExpr::ConstNull, target)),
        Expr::Param(n1, _) => {
            let ct = ColType::Host(HostUse::of(h.clone()));
            return resolve_param_node(scope, *n1, Some(ct), target, params);
        }
        _ => {}
    }
    let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
    if h.inline_scalarless().is_some() {
        return resolve_cast_to_inline_entry(registry, h, rinner, ity, target);
    }
    match &ity {
        ResolvedType::Null => return Ok((rinner, target)),
        ResolvedType::Host(src) if src.name == h.name => return Ok((rinner, target)),
        _ => {}
    }
    if let Some(src) = sig_of_resolved(&ity)
        && let Some(hc) = registry.hosts.cast(&src, &SigType::of_entry(h))
    {
        note_host_call(params, registry, hc.func);
        return Ok((host_cast_node(registry, hc, rinner), target));
    }
    if matches!(ity, ResolvedType::Text | ResolvedType::Bpchar) {
        // The I/O cast runs the input, STABLE when it reads the session (host-types.md §5.1).
        params.nonimmutable |= h.stable_input();
        return Ok((
            RExpr::CompositeCast {
                inner: Box::new(rinner),
                to: Some(ColType::Host(HostUse::of(h.clone()))),
                trap: TrapClass::May,
            },
            target,
        ));
    }
    if let (ResolvedType::Host(_), Some(src)) = (&ity, sig_of_resolved(&ity))
        && h.preloaded()
        && registry
            .hosts
            .lookup_cast(&src, &SigType::of_entry(h))
            .is_some_and(|c| c.preloaded())
    {
        // A preloaded cast between the bytes(n) and varbytes classes' preloaded types (uuid ⇄
        // bytea, jed's intrinsic casts, host-types.md §2.2, types.md §14): the raw bytes, 22P02 on
        // another length into bytes(n) (cast_between_byte_classes). The target is its entry (it
        // has no scalar member): the node carries it as `to_entry`, over the class carrier.
        return Ok((
            RExpr::Cast {
                inner: Box::new(rinner),
                target: h.layout.carrier(),
                typmod: None,
                varchar_len: None,
                trap: TrapClass::May,
                temporal: None,
                kreg: None,
                to_entry: Some(h.clone()),
            },
            target,
        ));
    }
    // No cast to the host type: 42846, as PostgreSQL and as for a built-in target
    // (builtin-registration.md §7 step 6c item 6, 6a; an integer to bytea is PostgreSQL 18's cast,
    // a deferral).
    Err(cast_missing_error(&ity, &h.name))
}

/// [`resolve_cast_to_host`] into a built-in type with no scalar member whose values are inline
/// (`json`, `jsonb`, `jsonpath`: builtin-registration.md §3.6 item 5): casts.toml's casts into it
/// (`text`, `bpchar`, `jsonb → json`) are I/O casts (`cast_into_entry`, json.md §6.1; a codec's
/// session input compiles a jsonpath per row, metered), and the identity cast keeps its node (its
/// cost), as a scalar's did, unless the codec's is bare (jsonpath's, as PostgreSQL's: no node);
/// any other source has no cast (42846, as PostgreSQL).
fn resolve_cast_to_inline_entry(
    registry: &ExtensionRegistry,
    h: &HostEntry,
    rinner: RExpr,
    ity: ResolvedType,
    target: ResolvedType,
) -> Result<(RExpr, ResolvedType)> {
    let node = |rinner: RExpr| RExpr::Cast {
        inner: Box::new(rinner),
        target: h.layout.carrier(),
        typmod: None,
        varchar_len: None,
        trap: TrapClass::May,
        temporal: None,
        kreg: None,
        to_entry: Some(h.clone()),
    };
    match &ity {
        ResolvedType::Null => return Ok((rinner, target)),
        ResolvedType::Host(src) if src.name == h.name && h.cast_identity_bare => {
            return Ok((rinner, target));
        }
        ResolvedType::Host(src) if src.name == h.name => return Ok((node(rinner), target)),
        _ => {}
    }
    if let Some(src) = sig_of_resolved(&ity)
        && registry
            .hosts
            .lookup_cast(&src, &SigType::of_entry(h))
            .is_some_and(|c| c.preloaded())
    {
        return Ok((node(rinner), target));
    }
    Err(cast_missing_error(&ity, &h.name))
}

/// `node` (of type `from`) converted to the assignment target `to` by a registered assignment or
/// implicit cast (host-types.md §5.2); `None` when none applies.
pub(crate) fn host_assign_cast(
    scope: &Scope,
    node: RExpr,
    from: &ResolvedType,
    to: &ResolvedType,
) -> std::result::Result<RExpr, RExpr> {
    let registry = host_registry(scope);
    if let Some(c) = registry
        .hosts
        .catalog_cast(from, to, CastContext::Assignment)
    {
        return Ok(host_cast_node(registry, c, node));
    }
    let (Some(src), Some(dst)) = (sig_of_resolved(from), sig_of_resolved(to)) else {
        return Err(node);
    };
    match registry.hosts.cast(&src, &dst) {
        Some(c) if c.context != CastContext::Explicit => Ok(host_cast_node(registry, c, node)),
        _ => Err(node),
    }
}

/// Convert `node`, a host-typed value — or a catalog type's value with a database's catalog cast
/// (D12b) — stored into a built-in scalar target (a column, a
/// composite field, or a domain over that type) by a registered assignment or implicit cast
/// (host-types.md §5.2). The store then coerces the cast's result to the target's type modifier, as
/// it does any assigned value of that type. Returns `node` and `ty` unchanged when no such cast is
/// registered: the caller's assignment gate then raises its 42804, as it does for an explicit-only
/// cast. The cast runs host code, so the statement is not attempt-safe (cost.md §6.1).
pub(crate) fn host_assign_to_scalar(
    scope: &Scope,
    node: RExpr,
    ty: ResolvedType,
    target: ScalarType,
    params: Option<&mut ParamTypes>,
) -> (RExpr, ResolvedType) {
    let to = resolved_type_of(target);
    let cast = if matches!(ty, ResolvedType::Host(_)) {
        match host_assign_cast(scope, node, &ty, &to) {
            Ok(cast) => cast,
            Err(node) => return (node, ty),
        }
    } else {
        // A catalog type's value stores through a database's catalog cast (D12b).
        let registry = host_registry(scope);
        let hc = registry
            .hosts
            .catalog_cast(&ty, &to, CastContext::Assignment);
        match hc {
            Some(hc) => host_cast_node(registry, hc, node),
            None => return (node, ty),
        }
    };
    if let (Some(p), RExpr::HostFunc { id, .. }) = (params, &cast) {
        note_host_call(p, host_registry(scope), *id);
    }
    (cast, to)
}

/// Apply a registered implicit cast between the operands of a comparison whose types differ and
/// include a host type (host-types.md §5.2): S → T when only that direction is implicit, T → S when
/// only the reverse is. With neither or both, the operands are returned unchanged and
/// `classify_comparable` rejects them (42883). A reconciling cast runs host code, so the statement
/// is not attempt-safe (cost.md §6.1).
pub(crate) fn reconcile_host_comparison(
    scope: &Scope,
    rl: RExpr,
    lt: ResolvedType,
    rr: RExpr,
    rt: ResolvedType,
    params: &mut ParamTypes,
) -> (RExpr, ResolvedType, RExpr, ResolvedType) {
    let registry = host_registry(scope);
    match host_comparison_casts(scope, &lt, &rt) {
        (Some(to_r), _) => {
            note_host_call(params, registry, to_r.func);
            (
                host_cast_node(registry, to_r, rl),
                to_r.target_type(registry),
                rr,
                rt,
            )
        }
        (None, Some(to_l)) => {
            note_host_call(params, registry, to_l.func);
            let t = to_l.target_type(registry);
            (rl, lt, host_cast_node(registry, to_l, rr), t)
        }
        (None, None) => (rl, lt, rr, rt),
    }
}

/// The implicit cast reconciling a comparison of a left operand of type `lt` with a right operand
/// (or element) of type `rt` (host-types.md §5.2): the first casts the left operand to `rt` when
/// only that direction is implicit, the second casts the right to `lt` when only the reverse is.
/// With neither, a host operand beside an integer converts through its one implicit cast into the
/// integer family, whose widths then compare (`amt_col = 5` through amt → i64, as PostgreSQL's
/// int84eq): the first or second then targets that integer type. Both `None` when the types are
/// equal, involve no host type, or no rule applies.
pub(crate) fn host_comparison_casts<'a>(
    scope: &Scope<'a>,
    lt: &ResolvedType,
    rt: &ResolvedType,
) -> (Option<&'a HostCastEntry>, Option<&'a HostCastEntry>) {
    if !matches!(lt, ResolvedType::Host(_)) && !matches!(rt, ResolvedType::Host(_)) {
        return (None, None);
    }
    let registry = host_registry(scope);
    let (Some(ls), Some(rs)) = (sig_of_resolved(lt), sig_of_resolved(rt)) else {
        return (None, None);
    };
    if ls == rs {
        return (None, None);
    }
    match (
        registry.hosts.implicit_cast(&ls, &rs),
        registry.hosts.implicit_cast(&rs, &ls),
    ) {
        (Some(r), None) => (Some(r), None),
        (None, Some(l)) => (None, Some(l)),
        (None, None)
            if matches!(lt, ResolvedType::Host(_)) && matches!(rt, ResolvedType::Int(_)) =>
        {
            (host_families_cast(registry, lt, &["integer"], true), None)
        }
        (None, None)
            if matches!(rt, ResolvedType::Host(_)) && matches!(lt, ResolvedType::Int(_)) =>
        {
            (None, host_families_cast(registry, rt, &["integer"], true))
        }
        _ => (None, None),
    }
}

/// [`reconcile_host_comparison`] for `lhs op ANY/ALL (array)`, whose right type is the array's
/// element type (host-types.md §5.2): the left operand is cast to the element type, or every element
/// of the array to the left operand's type (an element-wise array cast).
pub(crate) fn reconcile_host_array_comparison(
    scope: &Scope,
    rl: RExpr,
    lt: ResolvedType,
    ra: RExpr,
    at: ResolvedType,
    params: &mut ParamTypes,
) -> (RExpr, ResolvedType, RExpr, ResolvedType) {
    let ResolvedType::Array(elem) = &at else {
        return (rl, lt, ra, at);
    };
    let registry = host_registry(scope);
    match host_comparison_casts(scope, &lt, elem) {
        (Some(to_r), _) => {
            note_host_call(params, registry, to_r.func);
            let t = to_r.target_type(registry);
            (host_cast_node(registry, to_r, rl), t, ra, at)
        }
        (None, Some(to_l)) => {
            note_host_call(params, registry, to_l.func);
            // The cast's target is the left operand's type, a built-in one (label → text) or a
            // host one, or the integer type a host element reaches beside an integer left operand.
            let node = RExpr::ArrayCast {
                inner: Box::new(ra),
                to_elem: Some(sig_col_type(registry, &to_l.target)),
                typmod: None,
                host: Some(HostElemCast::Call(to_l.func)),
                unify: false,
            };
            let at = ResolvedType::Array(Box::new(to_l.target_type(registry)));
            (rl, lt, node, at)
        }
        (None, None) => (rl, lt, ra, at),
    }
}

/// [`reconcile_host_comparison`] for `lhs IN (subquery)` and `lhs op ANY/ALL (subquery)`, whose
/// right type is the body's single column `elem` (host-types.md §5.2): the left operand is cast to
/// `elem`, or (`Some(fn)`) every value the body produces is converted by the cast function `fn` to
/// the left operand's type, as an element-wise array cast converts each element. Returns the left
/// operand, its type, the element type the comparison then sees, and the conversion.
pub(crate) fn reconcile_host_membership(
    scope: &Scope,
    rl: RExpr,
    lt: ResolvedType,
    elem: ResolvedType,
    params: &mut ParamTypes,
) -> (RExpr, ResolvedType, ResolvedType, Option<ElemCast>) {
    match host_comparison_casts(scope, &lt, &elem) {
        (Some(to_r), _) => {
            note_host_call(params, host_registry(scope), to_r.func);
            let t = to_r.target_type(host_registry(scope));
            let node = host_cast_node(host_registry(scope), to_r, rl);
            (node, t, elem, None)
        }
        (None, Some(to_l)) => {
            note_host_call(params, host_registry(scope), to_l.func);
            let t = to_l.target_type(host_registry(scope));
            (rl, lt, t, Some(ElemCast::Host(to_l.func)))
        }
        (None, None) => (rl, lt, elem, None),
    }
}

/// Convert the values a membership subquery's body produced to the left operand's type by the
/// implicit cast reconciling them ([`reconcile_host_membership`]: `elem_cast`), in place, prefetching
/// the run in chunks (extensibility.md §4.2.1), returning the cost to charge: the cast function's
/// declared cost and size-scaled cost per non-NULL value, and what its kernel charges through its
/// context, charged by the caller once every value converted. A conversion that raises returns the
/// error, charging nothing (host-types.md §5.2). No conversion costs nothing.
pub(crate) fn convert_membership_values(
    exec: &Engine,
    elem_cast: Option<&ElemCast>,
    vals: &mut [Value],
) -> Result<i64> {
    let id = match elem_cast {
        None => return Ok(0),
        Some(ElemCast::Float(conv)) => {
            // An integer or decimal value (or row field) beside a float, by its implicit cast to
            // f64 (float.md §6), inside the node, charged nothing.
            for v in vals.iter_mut() {
                let x = std::mem::replace(v, Value::Null);
                *v = conv.apply(x)?;
            }
            return Ok(0);
        }
        Some(ElemCast::Host(id)) => *id,
    };
    let hf = exec.host_registry().function(id);
    let mut run = HostValueRun::new(exec, id);
    // The summed cost is charged by the caller, so nothing here can abort mid-run: the run's meter
    // has no ceiling, and a kernel's own charges accrue into it.
    let mut m = exec.session.scratch_meter();
    for k in 0..vals.len() {
        if matches!(vals[k], Value::Null) {
            continue;
        }
        m.charge(hf.cost);
        m.charge(hf.size_charge(&vals[k..k + 1]));
        let v = std::mem::replace(&mut vals[k], Value::Null);
        let out = run.call(k, vals.len(), v, |j| vals[j].clone(), &mut m, false)?;
        vals[k] = out;
    }
    Ok(m.accrued)
}

/// Whether a value of type `from` is assignable to `to`, a built-in type with no scalar member whose
/// values are inline (json), by a casts.toml assignment or implicit cast (`jsonb → json`, json.md
/// §6.1): the value is assigned as is and the store converts it (`store_inline`), unmetered, as the
/// store converts any assigned value.
pub(crate) fn inline_assignable(from: &ResolvedType, to: &ResolvedType) -> bool {
    let ResolvedType::Host(h) = to else {
        return false;
    };
    if h.inline_scalarless().is_none() {
        return false;
    }
    sig_of_resolved(from).is_some_and(|src| {
        crate::cast_registry::preloaded_cast(&src, &SigType::of_entry(h))
            .is_some_and(|c| c.applies_in(crate::host_type::CastContext::Assignment))
    })
}

/// The registered assignment-or-implicit cast storing a value of type `from` into a slot of type
/// `to`, when they differ and at least one is a host type.
pub(crate) fn host_store_cast(
    registry: &ExtensionRegistry,
    from: &ResolvedType,
    to: &ResolvedType,
) -> Option<HostCastEntry> {
    if !matches!(from, ResolvedType::Host(_)) && !matches!(to, ResolvedType::Host(_)) {
        return None; // no host registers a cast between two built-in types (D1)
    }
    let src = sig_of_resolved(from)?;
    let dst = sig_of_resolved(to)?;
    if src == dst {
        return None;
    }
    registry
        .hosts
        .cast(&src, &dst)
        .filter(|c| c.context != CastContext::Explicit)
        .cloned()
}

/// Run each column's cast function over the materialized source rows, charging the function's
/// declared cost per non-NULL value, as a call would. The rows are in hand, so each column's run
/// prefetches in chunks (extensibility.md §4.2.1 "per-value cast loops").
pub(crate) fn apply_host_store_casts(
    exec: &Engine,
    casts: &[(usize, HostCastEntry)],
    rows: &mut [Vec<Value>],
    m: &mut Meter,
) -> Result<()> {
    for (pos, c) in casts {
        let pos = *pos;
        let hf = exec.host_registry().function(c.func);
        let mut run = HostValueRun::new(exec, c.func);
        for k in 0..rows.len() {
            if matches!(rows[k][pos], Value::Null) {
                continue;
            }
            m.charge(hf.cost);
            m.checkpoint()?;
            hf.charge_size(m, &rows[k][pos..pos + 1])?;
            let v = std::mem::replace(&mut rows[k][pos], Value::Null);
            let out = run.call(k, rows.len(), v, |j| rows[j][pos].clone(), m, true)?;
            rows[k][pos] = out;
        }
    }
    Ok(())
}

/// Complete an element-wise array cast with a host element on either side: a registered cast of
/// the element pair (any context — this is an explicit cast), else `text[] → H[]` by the input or
/// `H[] → text[]` by the output, else no cast, 42846 (host-types.md §5). A cast through a registered cast's
/// function calls it on every element, so the statement is not attempt-safe (cost.md §6.1), as for
/// the scalar cast (host-types.md §5.2).
pub(crate) fn resolve_host_array_cast(
    scope: &Scope,
    from: &ResolvedType,
    elem_col: &ColType,
    to: &ResolvedType,
    inner: RExpr,
    typmod: Option<Box<Typmod>>,
    params: &mut ParamTypes,
) -> Result<RExpr> {
    let registry = host_registry(scope);
    let node = |mode| RExpr::ArrayCast {
        inner: Box::new(inner),
        to_elem: Some(elem_col.clone()),
        typmod,
        host: mode,
        unify: false,
    };
    if let (Some(src), Some(dst)) = (sig_of_resolved(from), sig_of_resolved(to))
        && let Some(c) = registry.hosts.cast(&src, &dst)
    {
        note_host_call(params, registry, c.func);
        return Ok(node(Some(HostElemCast::Call(c.func))));
    }
    match (from, elem_col) {
        // text / bpchar → host: the type's input per element (a bpchar element read padded, as by
        // every built-in input cast — bpchar.md §6).
        (ResolvedType::Text | ResolvedType::Bpchar, ColType::Host(h)) => {
            // A STABLE input reads the session (host-types.md §5.1).
            params.nonimmutable |= h.entry.stable_input();
            Ok(node(Some(HostElemCast::Input)))
        }
        // host → text / bpchar: the type's output per element, as the scalar element cast renders —
        // in the session zone for a type naming timestamptz_io, STABLE then.
        (ResolvedType::Host(_), ColType::Scalar(s)) if s.is_text_like() => {
            params.nonimmutable |= from.renders_in_zone();
            Ok(node(Some(HostElemCast::Output)))
        }
        // bytea ⇄ uuid, jed's intrinsic casts bound to the preloaded type (host-types.md §2.2): the
        // scalar element cast.
        (ResolvedType::Host(b), ColType::Host(h)) if b.is_bytea() && h.entry.is_uuid() => {
            Ok(node(None))
        }
        (ResolvedType::Host(h), ColType::Host(b)) if h.is_uuid() && b.entry.is_bytea() => {
            Ok(node(None))
        }
        _ => Err(cast_missing_error(
            &ResolvedType::Array(Box::new(from.clone())),
            &format!("{}[]", to.type_name()),
        )),
    }
}

// Range overlap and containment on already typed ranges are total. Preserve
// multicolumn host/range plans when both operands are safe.
fn gist_conjunct_safe(e: &RExpr) -> bool {
    match e {
        RExpr::And(l, r, None) => gist_conjunct_safe(l) && gist_conjunct_safe(r),
        RExpr::RangeOp {
            op: RangeOp::Overlaps | RangeOp::Contains | RangeOp::ContainedBy,
            args,
            ..
        } => args.iter().all(gist_range_operand_safe),
        _ => pushdown_safe(e),
    }
}

fn gist_range_operand_safe(e: &RExpr) -> bool {
    let RExpr::RangeCtor { elem, args } = e else {
        return non_trapping(e);
    };
    // Text bounds can read the session zone. Check other literal constructors
    // for invalid flags, reversed bounds and overflow without raising at plan time.
    let mut vals = Vec::with_capacity(args.len());
    for (i, a) in args.iter().enumerate() {
        if i < 2 && matches!(a, RExpr::ConstText(_) | RExpr::ConstBpchar(_)) {
            return false;
        }
        let Ok(v) = rexpr_const_to_value(a) else {
            return false;
        };
        vals.push(v);
    }
    let zone = crate::timezone::ZoneRef::Fixed(0);
    eval_range_ctor(*elem, &vals, &InputZone::new(&zone)).is_ok()
}

/// The first safe conjunct this key's selected host GiST class accelerates (§7.2).
pub(crate) fn gist_host_match<'e>(
    filter: &'e RExpr,
    key: &GistKey,
    g: &'e HostGistEntry,
    siblings: Option<&[(usize, usize)]>,
) -> Option<GistOperand<'e>> {
    // The sibling inventory requires a probe that varies with the outer row.
    let sibling = |q: &RExpr| siblings.is_some_and(|ranges| gist_sibling_column(q, ranges));
    let operator_arg = |q: &RExpr| match siblings {
        Some(_) => sibling(q),
        None => rexpr_is_constant(q),
    };
    // Registration checked the exact overload's strictness, volatility and signature.
    // Both callback and engine-kernel calls must match the uncast key (§7.2.1).
    let predicate = |id: usize, args: Vec<&'e RExpr>| {
        for (indexed, arg) in args.iter().enumerate() {
            if let Some(prepare) = g.predicates.get(&(id, indexed))
                && key.matches(arg)
                && args
                    .iter()
                    .enumerate()
                    .all(|(i, q)| i == indexed || estimator_literal(q) || sibling(q))
                && (siblings.is_none()
                    || args
                        .iter()
                        .enumerate()
                        .any(|(i, q)| i != indexed && sibling(q)))
            {
                return Some(GistOperand::Predicate {
                    function: id,
                    args,
                    indexed,
                    prepare,
                });
            }
        }
        None
    };
    // A registered kernel retains its function identity even when lowered to an
    // equality or AND node. Never treat that node as a native operator here.
    if let Some(k) = filter.kreg() {
        if k.role == HostCallRole::Operator || k.def {
            return None;
        }
        return predicate(k.func, kernel_args(filter));
    }
    match filter {
        RExpr::And(l, r, _) => {
            // Either sibling can run on a row omitted by the probe, including a NULL key.
            if gist_conjunct_safe(r)
                && let Some(m) = gist_host_match(l, key, g, siblings)
            {
                return Some(m);
            }
            if gist_conjunct_safe(l) {
                return gist_host_match(r, key, g, siblings);
            }
            None
        }
        RExpr::HostFunc {
            id,
            args,
            op: None,
            def: None,
            strict: true,
            volatile: false,
            ..
        } => predicate(*id, args.iter().collect()),
        // The type's own `=`, when the opclass lists it (builtin-registration.md §7 step 7d): a
        // comparison resolved to this type's equality.
        RExpr::Compare {
            op: CmpOp::Eq,
            lhs,
            rhs,
            ..
        } if g.lists_equal() => {
            if key.matches(lhs) && operator_arg(rhs) {
                return Some(GistOperand::Operator {
                    query: rhs,
                    symbol: "=",
                    slot: None,
                });
            }
            if key.matches(rhs) && operator_arg(lhs) {
                return Some(GistOperand::Operator {
                    query: lhs,
                    symbol: "=",
                    slot: None,
                });
            }
            None
        }
        // GiST skips NULL keys and probes, and can skip calls on rejected rows.
        // Check the actual call even when using its commutator's strategy.
        RExpr::HostFunc {
            name,
            args,
            op: Some(op),
            strict: true,
            volatile: false,
            ..
        } if args.len() == 2 => {
            if key.matches(&args[0]) && operator_arg(&args[1]) && g.accelerates(name, &op.right) {
                return Some(GistOperand::Operator {
                    query: &args[1],
                    symbol: name,
                    slot: Some(&op.right.sig),
                });
            }
            // The commutator of `Q SYMBOL col` is registered over (col's type, Q's type), so the
            // opclass is asked for it with Q's type as its right operand.
            match &op.commutator {
                Some(c)
                    if key.matches(&args[1])
                        && operator_arg(&args[0])
                        && g.accelerates(c, &op.left) =>
                {
                    Some(GistOperand::Operator {
                        query: &args[0],
                        symbol: c,
                        slot: Some(&op.left.sig),
                    })
                }
                _ => None,
            }
        }
        _ => None,
    }
}

/// The XX002 of expanding (`*`, `t.*`) a column whose type is or contains an unavailable host type
/// (host-types.md §9).
pub(crate) fn star_column_available(scope: &Scope, ty: &Type) -> Result<()> {
    match unavailable_host(ty, &scope.catalog.read_snap()) {
        Some(e) => Err(e.unavailable_err()),
        None => Ok(()),
    }
}

/// The first unavailable host type `ty` is or contains (an array element, a composite field,
/// transitively).
pub(crate) fn unavailable_host(ty: &Type, snap: &Snapshot) -> Option<HostEntry> {
    match ty {
        Type::Host(h) => match &h.entry {
            Some(e) if e.unavailable.is_none() => None,
            Some(e) => Some(e.clone()),
            None => Some(h.entry_or_placeholder()),
        },
        Type::Array(e) => unavailable_host(e, snap),
        Type::Composite(r) => snap
            .composite_type(&r.name)
            .and_then(|ct| ct.fields.iter().find_map(|f| unavailable_host(&f.ty, snap))),
        _ => None,
    }
}

/// The XX002 of a statement on a table with a column whose type is or contains an unavailable host
/// type (host-types.md §9).
pub(crate) fn unavailable_host_column(snap: &Snapshot, t: &crate::catalog::Table) -> Result<()> {
    for c in &t.columns {
        if let Some(e) = unavailable_host(&c.ty, snap) {
            return Err(e.unavailable_err());
        }
    }
    Ok(())
}

/// The XX002 of an ALTER TABLE on a table with a column of an unavailable host type
/// (host-types.md §9), or `Ok`: the one ALTER allowed there drops such columns and nothing else.
pub(crate) fn alter_host_gate(
    snap: &Snapshot,
    t: &crate::catalog::Table,
    at: &crate::ast::AlterTable,
) -> Result<()> {
    let Err(err) = unavailable_host_column(snap, t) else {
        return Ok(());
    };
    let crate::ast::AlterTableAction::Actions(edits) = &at.action else {
        return Err(err);
    };
    if edits.is_empty() {
        return Err(err);
    }
    for edit in edits {
        let crate::ast::AlterTableEdit::DropColumn { name, .. } = edit else {
            return Err(err);
        };
        let drops_unavailable = t
            .columns
            .iter()
            .any(|c| &c.name == name && unavailable_host(&c.ty, snap).is_some());
        if !drops_unavailable {
            return Err(err);
        }
    }
    Ok(())
}

/// Convert every present element of the array `a` by the cast function `id`, each charged the
/// function's declared cost before its call (host-types.md §5.2); a NULL element stays NULL and the
/// dimensions and bounds are kept. The elements are in hand, so the run prefetches them in chunks
/// (extensibility.md §4.2.1 "per-value cast loops").
pub(crate) fn host_call_elements(
    exec: &Engine,
    id: usize,
    a: ArrayVal,
    m: &mut Meter,
) -> Result<Value> {
    let hf = exec.host_registry().function(id);
    let mut run = HostValueRun::new(exec, id);
    // Each element is moved out as it is converted; the run reads only the elements after it.
    let mut src = a.elements;
    let n = src.len();
    let mut elements = Vec::with_capacity(n);
    for k in 0..n {
        let el = std::mem::replace(&mut src[k], Value::Null);
        if matches!(el, Value::Null) {
            elements.push(el);
            continue;
        }
        m.charge(hf.cost);
        m.checkpoint()?;
        hf.charge_size(m, std::slice::from_ref(&el))?;
        elements.push(run.call(k, n, el, |j| src[j].clone(), m, true)?);
    }
    Ok(Value::Array(ArrayVal {
        dims: a.dims,
        lbounds: a.lbounds,
        elements,
    }))
}

/// Registration rules of builtin-registration.md §7 step 0 the corpus and the public API cannot
/// reach (CLAUDE.md §7): jed's own function kinds are disjoint (D10), and a host call is a plan-time
/// constant by its volatility (§3.3 item 2). The public half is tests/host_registration.rs. Mirrors
/// impl/go/host_registration_test.go.
#[cfg(test)]
mod registration_tests {
    use super::*;
    use crate::extension::{HostFunction, Volatility};

    /// jed's own catalog gives no name two kinds (D10), and every name a built-in data list holds
    /// has a kind.
    #[test]
    fn builtin_func_kinds_disjoint() {
        let tier = builtin_tier();
        let mut names: BTreeSet<String> = BTreeSet::new();
        names.extend(
            tier.aggregates
                .iter()
                .map(|a| a.surface.to_ascii_lowercase()),
        );
        names.extend(tier.windows.iter().map(|w| w.surface.to_ascii_lowercase()));
        names.extend(tier.set_returning.iter().map(|d| d.name.to_string()));
        names.extend(
            tier.operators
                .iter()
                .filter(|o| o.kind == "function")
                .map(|o| o.name.to_string()),
        );
        names.extend(tier.hand_resolved.iter().map(|n| n.to_string()));
        for n in &names {
            let kinds = [
                tier.is_window_only_name(n),
                tier.is_aggregate_name(n),
                tier.is_set_returning_name(n),
                tier.is_scalar_func(n),
            ]
            .iter()
            .filter(|k| **k)
            .count();
            assert!(kinds <= 1, "built-in name {n} has {kinds} kinds");
            assert!(tier.kind(n).is_some(), "built-in name {n} has no kind");
        }
        for n in tier.hand_resolved_set_names() {
            assert_eq!(
                tier.kind(n),
                Some(FuncKind::SetReturning),
                "{n}: want set-returning"
            );
        }
    }

    /// The generated catalog rows are `register_catalog_rows`'s input alone; every other reader asks
    /// a registry's reserved tier (builtin-registration.md §7 step 6a).
    #[test]
    fn catalog_rows_read_only_through_registry() {
        let rows = [
            "CATALOG_OPERATOR_ROWS",
            "CATALOG_AGGREGATE_ROWS",
            "CATALOG_SET_RETURNING_ROWS",
            "CATALOG_WINDOW_ROWS",
        ];
        let src = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut stack = vec![src.clone()];
        let mut files = 0;
        while let Some(dir) = stack.pop() {
            for entry in std::fs::read_dir(&dir).expect("read src") {
                let path = entry.expect("dir entry").path();
                if path.is_dir() {
                    stack.push(path);
                    continue;
                }
                if path.extension().is_none_or(|e| e != "rs") || path == src.join("operators.rs") {
                    continue;
                }
                files += 1;
                let text = std::fs::read_to_string(&path).expect("read source");
                // This test names the arrays itself, spelled apart.
                let text = if path.ends_with("executor/host_resolve.rs") {
                    text.replace("\"CATALOG_", "")
                } else {
                    text
                };
                for name in rows {
                    assert!(
                        !text.contains(name),
                        "{} reads {name}; resolution reads the registry's reserved tier",
                        path.display()
                    );
                }
            }
        }
        assert!(files > 100, "scanned only {files} source files");
        // Every environment registers the one process-wide tier.
        let env = crate::Environment::default();
        assert!(
            std::ptr::eq(env.functions().reserved_tier(), builtin_tier()),
            "an environment's reserved tier is not the process-wide one"
        );
    }

    /// A host call of constant arguments is a plan-time constant unless declared volatile — the
    /// built-in rule (only a volatile built-in is excluded), so a stable host call is one too
    /// (builtin-registration.md §3.3 item 2).
    #[test]
    fn host_call_plan_time_constant_by_volatility() {
        for (v, want) in [
            (Volatility::Immutable, true),
            (Volatility::Stable, true),
            (Volatility::Volatile, false),
        ] {
            let f = HostFunction::new(
                "hf",
                vec![ScalarType::Int64],
                ScalarType::Int64,
                Box::new(|_ctx, args: &[Value]| Ok(args[0].clone())),
            )
            .volatility(v);
            let env = crate::Environment::builder()
                .register_function(f)
                .expect("register hf")
                .build();
            let reg = env.functions();
            let (call, _) =
                host_call_node(reg, 0, "hf", vec![RExpr::Param(0)], HostCallRole::Named);
            assert_eq!(
                rexpr_is_constant(&call),
                want,
                "volatility {v:?} over a parameter"
            );
            let (col, _) =
                host_call_node(reg, 0, "hf", vec![RExpr::Column(0)], HostCallRole::Named);
            assert!(
                !rexpr_is_constant(&col),
                "volatility {v:?} over a column: constant, want not"
            );
        }
    }
}
