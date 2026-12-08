//! Host-call matching over host types (spec/design/host-types.md §6.2) and host-operator resolution
//! (spec/design/extensibility.md §4.2.2).

use super::*;
use crate::cast_registry::is_builtin_cast_sig;
use crate::extension::ExtensionRegistry;
use crate::host_type::{CastContext, HostCastEntry, HostGistEntry};

/// The statement's frozen host registry.
pub(crate) fn host_registry<'a>(scope: &Scope<'a>) -> &'a ExtensionRegistry {
    scope.catalog.session.env.functions()
}

/// A resolved type as a host signature type, the type a registry entry (a host function's parameter
/// or result, a cast's source or target) names: every preloaded type, the json types included
/// (host-types.md §2.2), and every host type. `None` for a container, NULL or any type no host
/// signature can name (an enum, a composite). The json types are mapped here, not by
/// `resolved_to_scalar`, whose callers read a scalar for rules the json types take no part in.
pub(crate) fn sig_of_resolved(t: &ResolvedType) -> Option<SigType> {
    match t {
        ResolvedType::Host(h) => Some(SigType::of_entry(h)),
        ResolvedType::Json => Some(SigType::Scalar(ScalarType::Json)),
        ResolvedType::Jsonb => Some(SigType::Scalar(ScalarType::Jsonb)),
        ResolvedType::JsonPath => Some(SigType::Scalar(ScalarType::JsonPath)),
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

/// A signature type as a storage type.
pub(crate) fn sig_col_type(registry: &ExtensionRegistry, t: &SigType) -> ColType {
    match t {
        SigType::Scalar(s) => ColType::of_scalar(*s),
        SigType::Host(_) => ColType::Host(HostUse::of(registry.sig_entry(t).expect("a host type"))),
    }
}

/// The call node of host function `id`: a function call named `label`, or (`op`) a host operator
/// spelled `label`.
pub(crate) fn host_call_node(
    registry: &ExtensionRegistry,
    id: usize,
    label: &str,
    args: Vec<RExpr>,
    op: bool,
) -> (RExpr, ResolvedType) {
    let f = registry.function(id);
    let op_right = if op && f.arg_types.len() == 2 {
        Some(Box::new(f.arg_types[1].clone()))
    } else {
        None
    };
    (
        RExpr::HostFunc {
            id,
            name: label.to_string(),
            args,
            result: f.result.clone(),
            op_right,
        },
        sig_resolved(registry, &f.result),
    )
}

/// `arg` wrapped in the registered cast's function call.
pub(crate) fn host_cast_node(registry: &ExtensionRegistry, c: &HostCastEntry, arg: RExpr) -> RExpr {
    let name = registry.function(c.func).name.clone();
    host_call_node(registry, c.func, &name, vec![arg], false).0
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

/// A bare string literal read as a host type's input (a host-type constant).
pub(crate) fn host_literal_const(e: &HostEntry, arg: &Expr) -> Result<RExpr> {
    let Expr::Literal(Literal::Text(s), _) = arg else {
        unreachable!("a host literal constant reads a bare string literal")
    };
    let v =
        crate::host_type::parse_host(e, s).map_err(|err| err.with_position(arg.location().0))?;
    Ok(RExpr::ConstHost(v))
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
        if slot.is_host() {
            let e = registry.sig_entry(slot).expect("a host type");
            *r = host_literal_const(&e, arg)?;
            return Ok(ResolvedType::Host(e));
        }
        let (node, t) = resolve(scope, arg, Some(slot.scalar()), agg, params)?;
        *r = node;
        return Ok(t);
    }
    adopt_unknown_arg(scope, arg, sig_col_type(registry, slot), r, params)
}

/// Resolve `lhs SYMBOL rhs` against the host operators registered for the symbol, as host functions
/// are matched (extensibility.md §4.2.2 step 2). `Ok(None)` when none matches. Its own never-inlined
/// frame: `resolve_binary` is on the recursive path of an operator chain (spec/design/cost.md §7.1).
#[inline(never)]
fn resolve_host_operator(
    scope: &Scope,
    op: BinaryOp,
    lhs: &Expr,
    rhs: &Expr,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    let registry = host_registry(scope);
    let sym = binary_op_symbol(op);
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
    if let Some(id) = host_exact_match(registry, &ids, &tys) {
        params.attempt_unsafe = true;
        return Ok(Some(host_call_node(registry, id, sym, rargs, true)));
    }
    // PostgreSQL's operator rule: an unknown-typed operand (a bare string literal, NULL or $N) is
    // first assumed to have the other operand's type, and an exact match on that wins before any
    // implicit coercion is considered — PostgreSQL's exact-match step (host-types.md §6.2).
    let literals = bare_string_literals(&args);
    let is_lit = |i: usize| literals.as_ref().is_some_and(|l| l[i]);
    for i in 0..2 {
        let lit = is_lit(i);
        if !lit && !matches!(tys[i], ResolvedType::Null) {
            continue;
        }
        let Some(known) = sig_of_resolved(&tys[1 - i]) else {
            continue;
        };
        if is_lit(1 - i) || matches!(tys[1 - i], ResolvedType::Null) {
            continue;
        }
        let pair = [known.clone(), known.clone()];
        for &id in &ids {
            if registry.function(id).arg_types != pair {
                continue;
            }
            let t = adopt_host_slot(scope, &args[i], lit, &known, &mut rargs[i], agg, params)?;
            tys[i] = t;
            params.attempt_unsafe = true;
            return Ok(Some(host_call_node(registry, id, sym, rargs, true)));
        }
    }
    if let Some(r) =
        resolve_coerced_host_call(scope, sym, &args, &ids, &mut rargs, &tys, true, agg, params)?
    {
        return Ok(Some(r));
    }
    if let Some(literals) = literals {
        return resolve_host_literal_call(
            scope, sym, &args, &ids, rargs, &tys, &literals, true, agg, params,
        );
    }
    Ok(None)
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
/// host operators registered, the host operators (extensibility.md §4.2.2). An operand of a host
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
        return resolve_builtin_binary(scope, op, lhs, rhs, agg, params);
    }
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
    // Each attempt that falls through is discarded and the next resolves the operands again, so
    // what it collected is dropped first.
    let m = mark_probe(agg, params);
    let mut builtin_err = None;
    if !host_operand {
        match resolve_builtin_binary(scope, op, lhs, rhs, agg, params) {
            Err(err) if is_operator_mismatch(&err) => builtin_err = Some(err),
            r => return r,
        }
        rewind_probe(agg, params, &m);
    }
    if let Some(r) = resolve_host_operator(scope, op, lhs, rhs, agg, params)? {
        return Ok(r);
    }
    rewind_probe(agg, params, &m);
    match builtin_err {
        Some(err) => Err(err),
        None => resolve_builtin_binary(scope, op, lhs, rhs, agg, params),
    }
}

/// Whether a built-in resolution error says the operand types do not fit the operator (so a host
/// operator may still match), not that an operand itself is wrong.
fn is_operator_mismatch(err: &EngineError) -> bool {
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
    BinaryOp::StrictlyLeftEq,
    BinaryOp::StrictlyRightEq,
];

/// Whether the built-in resolution of the binary operator spelled `symbol` accepts operands of
/// types `left` and `right` (extensibility.md §4.2.2: a registration it would always shadow is
/// 42723). It runs the built-in resolution over two typed NULLs.
pub(crate) fn builtin_operator_accepts(symbol: &str, left: &SigType, right: &SigType) -> bool {
    let Some(op) = BINARY_OPS
        .iter()
        .copied()
        .find(|op| binary_op_symbol(*op) == symbol)
    else {
        return false;
    };
    if left.is_host() || right.is_host() {
        // The built-ins accept a host operand only in `||` beside text (host-types.md §3).
        if op != BinaryOp::Concat {
            return false;
        }
        let other = if left.is_host() { right } else { left };
        return !other.is_host() && other.scalar().is_text_like();
    }
    let typed = |t: &SigType| Expr::Cast {
        inner: Box::new(Expr::Literal(Literal::Null, SrcPos::NONE)),
        type_name: t.canonical_name(),
        type_mod: None,
        pos: SrcPos::NONE,
        cast_pos: SrcPos::NONE,
        type_pos: SrcPos::NONE,
        noop: Default::default(),
    };
    let engine = Engine::new();
    let scope = Scope::empty(&engine);
    resolve_builtin_binary(
        &scope,
        op,
        &typed(left),
        &typed(right),
        &mut AggCtx::Forbidden,
        &mut ParamTypes::default(),
    )
    .is_ok()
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
    // A registered cast between two built-in types (layout-classes.md §13.9 item 5).
    if let Some(r) =
        resolve_builtin_registered_cast(scope, inner, type_name, type_mod, agg, params)?
    {
        return Ok(Some(r));
    }
    let registry = host_registry(scope);
    // The preloaded types first, then the registered ones (host-types.md §2.2). A bytea target keeps
    // its intrinsic casts (the text ⇄ bytea I/O casts and uuid → bytea, layout-classes.md §13.7):
    // the built-in cast resolution takes it.
    if let Some(h) = registry.hosts.named(type_name).filter(|h| !h.is_bytea()) {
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
        let (node, t) = resolve_cast_to_host(scope, registry, h, inner, agg, params)?;
        return Ok(Some((
            host_typmod_node(node, h, htm, derive_typmod(scope, inner), false),
            t,
        )));
    }
    // A host operand to a non-host target: a registered cast, else the I/O cast to text, else the
    // built-in cast resolution reports it exactly as for a built-in island source (layout-classes.md
    // §13.1): a target that names its accepted sources is 42804, any other 0A000.
    if registry.hosts.types.is_empty()
        || is_adaptable_operand(inner)
        || matches!(inner, Expr::Param(..))
    {
        return Ok(None);
    }
    if type_name.ends_with("[]") {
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
        params.attempt_unsafe = true;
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

/// The registered cast from `from` to `to` when both are built-in types and the cast registry's
/// entry for the pair is registered and applies in `ctx`; `None` otherwise. A registered entry
/// between built-in types exists only for a pair with no preloaded one (host-types.md §5.2), so the
/// built-in resolution, which admits exactly the preloaded entries, never reaches it.
pub(crate) fn registered_builtin_cast<'a>(
    registry: &'a ExtensionRegistry,
    from: &ResolvedType,
    to: &ResolvedType,
    ctx: CastContext,
) -> Option<&'a HostCastEntry> {
    if !registry.hosts.casts_between_builtins() {
        return None;
    }
    let src = sig_of_resolved(from)?;
    let dst = sig_of_resolved(to)?;
    if !is_builtin_cast_sig(&src) || !is_builtin_cast_sig(&dst) || src == dst {
        return None;
    }
    let e = registry.hosts.lookup_cast(&src, &dst)?;
    if e.preloaded() || !e.applies_in(ctx) {
        return None;
    }
    e.host
}

/// Resolve `CAST(inner AS type_name)` between two built-in types by a registered cast of the pair
/// (layout-classes.md §13.9 item 5): the cast function's call, then the typmod step for a modified
/// target. `Ok(None)` leaves the cast to the built-in resolution, which admits the preloaded
/// entries. It runs only when the environment registers a cast between built-in types into the
/// target, and then resolves the operand as the built-in resolution would (an untyped literal or
/// parameter, and a bare NULL, keep the built-in path), rewinding everything the probe changed when
/// no registered entry applies ([`ProbeMark`]).
pub(crate) fn resolve_builtin_registered_cast(
    scope: &Scope,
    inner: &Expr,
    type_name: &str,
    type_mod: &Option<TypeMod>,
    agg: &mut AggCtx,
    params: &mut ParamTypes,
) -> Result<Option<(RExpr, ResolvedType)>> {
    let registry = host_registry(scope);
    if !registry.hosts.casts_between_builtins()
        || is_adaptable_operand(inner)
        || matches!(inner, Expr::Literal(Literal::Null, _))
        || type_name.ends_with("[]")
    {
        return Ok(None);
    }
    match ScalarType::from_name(type_name) {
        Some(t) if registry.hosts.casts_builtin_into(t) => {}
        _ => return Ok(None),
    }
    let Ok((target, tm)) = resolve_type_and_typmod(type_name, type_mod) else {
        return Ok(None);
    };
    // The operand's context is the built-in resolution's: a boolean target types its operand as i32.
    let ctx = target.is_bool().then_some(ScalarType::Int32);
    let m = mark_probe(agg, params);
    let (rinner, ity) = resolve(scope, inner, ctx, agg, params)?;
    let to = resolved_type_of(target);
    let Some(hc) = registered_builtin_cast(registry, &ity, &to, CastContext::Explicit) else {
        rewind_probe(agg, params, &m);
        return Ok(None);
    };
    params.attempt_unsafe = true;
    let node = registered_cast_typmod(host_cast_node(registry, hc, rinner), target, tm, params)?;
    Ok(Some((node, to)))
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
        });
    }
    Ok(node)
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
            return Ok((host_literal_const(h, inner)?, target));
        }
        Expr::Literal(Literal::Null, _) => return Ok((RExpr::ConstNull, target)),
        Expr::Param(n1, _) => {
            let ct = ColType::Host(HostUse::of(h.clone()));
            return resolve_param_node(scope, *n1, Some(ct), target, params);
        }
        _ => {}
    }
    let (rinner, ity) = resolve(scope, inner, None, agg, params)?;
    match &ity {
        ResolvedType::Null => return Ok((rinner, target)),
        ResolvedType::Host(src) if src.name == h.name => return Ok((rinner, target)),
        _ => {}
    }
    if let Some(src) = sig_of_resolved(&ity)
        && let Some(hc) = registry.hosts.cast(&src, &SigType::of_entry(h))
    {
        params.attempt_unsafe = true;
        return Ok((host_cast_node(registry, hc, rinner), target));
    }
    if matches!(ity, ResolvedType::Text | ResolvedType::Bpchar) {
        return Ok((
            RExpr::CompositeCast {
                inner: Box::new(rinner),
                to: Some(ColType::Host(HostUse::of(h.clone()))),
                trap: TrapClass::May,
            },
            target,
        ));
    }
    if ity.is_bytea() && h.is_uuid() {
        // bytea → uuid, jed's intrinsic cast bound to the preloaded type (host-types.md §2.2,
        // types.md §14): the 16 raw bytes, 22P02 on another length.
        return Ok((
            RExpr::Cast {
                inner: Box::new(rinner),
                target: ScalarType::Uuid,
                typmod: None,
                varchar_len: None,
                trap: TrapClass::May,
                temporal: None,
            },
            target,
        ));
    }
    if matches!(ity, ResolvedType::Enum(_)) {
        return Err(enum_cast_error(&ity, &h.name));
    }
    // No cast to the host type: jed's forbidden-cast 42804, as for a built-in target
    // (layout-classes.md §13.1).
    Err(type_error(format!(
        "cannot cast {} to {}",
        ity.type_name(),
        h.name
    )))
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
    let (Some(src), Some(dst)) = (sig_of_resolved(from), sig_of_resolved(to)) else {
        return Err(node);
    };
    match registry.hosts.cast(&src, &dst) {
        Some(c) if c.context != CastContext::Explicit => Ok(host_cast_node(registry, c, node)),
        _ => Err(node),
    }
}

/// Convert `node`, a host-typed value — or a built-in value of a pair with a registered cast between
/// two built-in types (layout-classes.md §13.9) — stored into a built-in scalar target (a column, a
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
        // A built-in value stores through a registered cast between two built-in types
        // (layout-classes.md §13.9 item 5), which exists only for a pair the built-in gate refuses.
        let registry = host_registry(scope);
        match registered_builtin_cast(registry, &ty, &to, CastContext::Assignment) {
            Some(hc) => host_cast_node(registry, hc, node),
            None => return (node, ty),
        }
    };
    if let Some(p) = params {
        p.attempt_unsafe = true;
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
            params.attempt_unsafe = true;
            (host_cast_node(registry, to_r, rl), rt.clone(), rr, rt)
        }
        (None, Some(to_l)) => {
            params.attempt_unsafe = true;
            (rl, lt.clone(), host_cast_node(registry, to_l, rr), lt)
        }
        (None, None) => (rl, lt, rr, rt),
    }
}

/// The implicit cast reconciling a comparison of a left operand of type `lt` with a right operand
/// (or element) of type `rt` (host-types.md §5.2): the first casts the left operand to `rt` when
/// only that direction is implicit, the second casts the right to `lt` when only the reverse is.
/// Both `None` when the types are equal, involve no host type, or neither or both directions are
/// implicit.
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
            params.attempt_unsafe = true;
            let elem = (**elem).clone();
            (host_cast_node(registry, to_r, rl), elem, ra, at)
        }
        (None, Some(to_l)) => {
            params.attempt_unsafe = true;
            // The cast's target is the left operand's type, a built-in one (label → text) or a
            // host one.
            let node = RExpr::ArrayCast {
                inner: Box::new(ra),
                to_elem: Some(sig_col_type(registry, &to_l.target)),
                typmod: None,
                host: Some(HostElemCast::Call(to_l.func)),
                unify: false,
            };
            let at = ResolvedType::Array(Box::new(lt.clone()));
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
) -> (RExpr, ResolvedType, ResolvedType, Option<usize>) {
    match host_comparison_casts(scope, &lt, &elem) {
        (Some(to_r), _) => {
            params.attempt_unsafe = true;
            let node = host_cast_node(host_registry(scope), to_r, rl);
            (node, elem.clone(), elem, None)
        }
        (None, Some(to_l)) => {
            params.attempt_unsafe = true;
            (rl, lt.clone(), lt, Some(to_l.func))
        }
        (None, None) => (rl, lt, elem, None),
    }
}

/// Convert the values a membership subquery's body produced to the left operand's type by the
/// implicit cast reconciling them ([`reconcile_host_membership`]: `elem_cast`), in place, prefetching
/// the run in chunks (extensibility.md §4.2.1), returning the cost to charge: the cast function's
/// declared cost per non-NULL value, charged by the caller once every value converted. A conversion
/// that raises returns the error, charging nothing (host-types.md §5.2). No conversion costs nothing.
pub(crate) fn convert_membership_values(
    registry: &ExtensionRegistry,
    elem_cast: Option<usize>,
    vals: &mut [Value],
) -> Result<i64> {
    let Some(id) = elem_cast else {
        return Ok(0);
    };
    let hf = registry.function(id);
    let mut run = HostValueRun::new(registry, id);
    let mut cost = 0;
    for k in 0..vals.len() {
        if matches!(vals[k], Value::Null) {
            continue;
        }
        cost += hf.cost;
        let v = std::mem::replace(&mut vals[k], Value::Null);
        // The summed cost is charged by the caller, so nothing here can abort mid-run: the run is
        // unmetered.
        let out = run.call(k, vals.len(), v, |j| vals[j].clone(), None)?;
        vals[k] = out;
    }
    Ok(cost)
}

/// The registered assignment-or-implicit cast storing a value of type `from` into a slot of type
/// `to`, when they differ and at least one is a host type or the pair is two built-in types with a
/// registered cast.
pub(crate) fn host_store_cast(
    registry: &ExtensionRegistry,
    from: &ResolvedType,
    to: &ResolvedType,
) -> Option<HostCastEntry> {
    if !matches!(from, ResolvedType::Host(_)) && !matches!(to, ResolvedType::Host(_)) {
        // Two built-in types store through a registered cast of the pair (layout-classes.md §13.9
        // item 5), which exists only for a pair the built-in gate refuses.
        return registered_builtin_cast(registry, from, to, CastContext::Assignment).cloned();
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
    registry: &ExtensionRegistry,
    casts: &[(usize, HostCastEntry)],
    rows: &mut [Vec<Value>],
    m: &mut Meter,
) -> Result<()> {
    for (pos, c) in casts {
        let pos = *pos;
        let hf = registry.function(c.func);
        let mut run = HostValueRun::new(registry, c.func);
        for k in 0..rows.len() {
            if matches!(rows[k][pos], Value::Null) {
                continue;
            }
            m.charge(hf.cost);
            m.checkpoint()?;
            let v = std::mem::replace(&mut rows[k][pos], Value::Null);
            let out = run.call(k, rows.len(), v, |j| rows[j][pos].clone(), Some(m))?;
            rows[k][pos] = out;
        }
    }
    Ok(())
}

/// Complete an element-wise array cast with a host element on either side: a registered cast of
/// the element pair (any context — this is an explicit cast), else `text[] → H[]` by the input or
/// `H[] → text[]` by the output, else 42804 (host-types.md §5). A cast through a registered cast's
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
        params.attempt_unsafe = true;
        return Ok(node(Some(HostElemCast::Call(c.func))));
    }
    match (from, elem_col) {
        // text / bpchar → host: the type's input per element (a bpchar element read padded, as by
        // every built-in input cast — bpchar.md §6).
        (ResolvedType::Text | ResolvedType::Bpchar, ColType::Host(_)) => {
            Ok(node(Some(HostElemCast::Input)))
        }
        // host → text / bpchar: the type's output per element, as the scalar element cast renders.
        (ResolvedType::Host(_), ColType::Scalar(s)) if s.is_text_like() => {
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
        _ => Err(type_error(format!(
            "cannot cast {}[] to {}[]",
            from.type_name(),
            to.type_name()
        ))),
    }
}

/// The first WHERE AND-chain conjunct a host GiST opclass on `col_global` accelerates
/// (host-types.md §7.2): a host operator call `col SYMBOL Q` whose (symbol, right type) the opclass
/// lists, with the column on the left and `Q` a constant. Returns `Q` and the symbol.
pub(crate) fn gist_host_match<'e>(
    filter: Option<&'e RExpr>,
    col_global: usize,
    g: &HostGistEntry,
) -> Option<(&'e RExpr, &'e str)> {
    match filter? {
        RExpr::And(l, r) => gist_host_match(Some(l), col_global, g)
            .or_else(|| gist_host_match(Some(r), col_global, g)),
        RExpr::HostFunc {
            name,
            args,
            op_right: Some(right),
            ..
        } if args.len() == 2
            && is_column(&args[0], col_global)
            && rexpr_is_constant(&args[1])
            && g.accelerates(name, right) =>
        {
            Some((&args[1], name.as_str()))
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
    reg: &ExtensionRegistry,
    id: usize,
    a: ArrayVal,
    m: &mut Meter,
) -> Result<Value> {
    let hf = reg.function(id);
    let mut run = HostValueRun::new(reg, id);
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
        elements.push(run.call(k, n, el, |j| src[j].clone(), Some(m))?);
    }
    Ok(Value::Array(ArrayVal {
        dims: a.dims,
        lbounds: a.lbounds,
        elements,
    }))
}
