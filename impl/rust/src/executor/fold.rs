//! Plan-time constant folding (spec/design/planner.md §3.7). A resolved expression's maximal closed
//! subtrees — an admitted interior node whose every operand is already a constant — are evaluated
//! once, when the expression is resolved, and replaced by the constant they produce. The boolean
//! connectives additionally drop a constant operand whose value cannot change the result.
//!
//! The pass is results-identical and never raises: an evaluation that fails (an error, the fold
//! meter's ceiling) leaves its subtree as written, so the error still surfaces only where execution
//! reaches it. It reads no row, parameter, session setting, clock, entropy, or catalog state: the
//! admitted node kinds and value domain below exclude every kernel that could.

use super::*;

/// Bounds one fold attempt's evaluation work (planner.md §3.7). An attempt that reaches it leaves its
/// subtree unfolded.
const FOLD_COST_LIMIT: i64 = 10000;

/// Fold `e` in place.
pub(crate) fn fold_constants(engine: &Engine, e: &mut RExpr) {
    fold_children(engine, e);
    if matches!(e, RExpr::InList(_)) {
        fold_in_list(engine, e);
        return;
    }
    fold_node(engine, e);
}

/// Fold `e` itself, its children already folded.
fn fold_node(engine: &Engine, e: &mut RExpr) {
    if !fold_admitted(engine, e) {
        return;
    }
    if fold_operands_constant(e) {
        let rng = engine.session.statement_rng();
        let env = EvalEnv {
            exec: engine,
            params: &[],
            outer: &[],
            rng: &rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        let mut meter = Meter::with_limit(FOLD_COST_LIMIT);
        // A prepared host call charges its prepare at its first evaluation (host_prepare.rs): a
        // fold that leaves the call as written gives that first evaluation back to execution.
        let prep = match e {
            RExpr::HostFunc { info: Some(i), .. } => i.prep.clone(),
            _ => None,
        };
        let charged = prep.as_ref().is_some_and(|p| p.charged());
        if let Ok(v) = e.eval(&[], &env, &mut meter) {
            if !fold_reserved_scalar(&meter) && fold_value_in_domain(&v) && fold_size_ok(e, &v) {
                *e = match value_to_rexpr(&v) {
                    RExpr::ConstInt(n, _) => RExpr::ConstInt(n, folded_int_type(e)),
                    constant => constant,
                };
                return;
            }
        }
        if let Some(p) = prep {
            p.set_charged(charged);
        }
    }
    fold_connective(e);
    prune_arms(e);
}

/// The type of an integer constant `e` folds to, where the node or its operands carry it. CASE,
/// COALESCE and GREATEST / LEAST take the widest of their operands'.
fn folded_int_type(e: &RExpr) -> Option<ScalarType> {
    let widest = |operands: &mut dyn Iterator<Item = &RExpr>| {
        operands
            .filter_map(|o| match o {
                RExpr::ConstInt(_, ty) => *ty,
                _ => None,
            })
            .max_by_key(|ty| ty.rank())
    };
    match e {
        RExpr::Cast { target, .. } => Some(*target),
        RExpr::Neg { result, .. }
        | RExpr::Arith { result, .. }
        | RExpr::ScalarFunc { result, .. } => Some(*result),
        RExpr::Case { arms, els, .. } => {
            widest(&mut arms.iter().map(|(_, r)| r).chain(std::iter::once(&**els)))
        }
        RExpr::Coalesce { args, .. } | RExpr::GreatestLeast { args, .. } => {
            widest(&mut args.iter())
        }
        _ => None,
    }
}

/// Fold every child of `e` (bottom-up). A subquery body is resolved — and folded — by its own
/// planning; only its IN operand is walked here.
fn fold_children(engine: &Engine, e: &mut RExpr) {
    match e {
        RExpr::Subquery { lhs, .. } | RExpr::InitPlan { lhs, .. } => {
            if let Some(l) = lhs {
                fold_constants(engine, l);
            }
        }
        RExpr::Cast { inner, .. }
        | RExpr::ArrayCast { inner, .. }
        | RExpr::CompositeCast { inner, .. }
        | RExpr::RowFloat { inner, .. }
        | RExpr::DomainCoerce { inner, .. }
        | RExpr::AssignCoerce { inner, .. }
        | RExpr::HostTypmod { inner, .. } => fold_constants(engine, inner),
        RExpr::Neg { operand, .. } => fold_constants(engine, operand),
        RExpr::Not(x, _) => fold_constants(engine, x),
        RExpr::Casing { arg, .. } => fold_constants(engine, arg),
        RExpr::AtTimeZone { zone, value, .. } => {
            fold_constants(engine, zone);
            fold_constants(engine, value);
        }
        RExpr::DateTrunc {
            unit, value, zone, ..
        } => {
            fold_constants(engine, unit);
            fold_constants(engine, value);
            if let Some(z) = zone {
                fold_constants(engine, z);
            }
        }
        RExpr::Extract { value, .. } => fold_constants(engine, value),
        RExpr::DateConvert { inner, .. } => fold_constants(engine, inner),
        RExpr::Arith { lhs, rhs, .. }
        | RExpr::Compare { lhs, rhs, .. }
        | RExpr::Distinct { lhs, rhs, .. }
        | RExpr::Like { lhs, rhs, .. }
        | RExpr::Regex { lhs, rhs, .. } => {
            fold_constants(engine, lhs);
            fold_constants(engine, rhs);
        }
        RExpr::And(l, r, _) | RExpr::Or(l, r, _) => {
            fold_constants(engine, l);
            fold_constants(engine, r);
        }
        RExpr::InList(operands) => {
            for o in operands {
                fold_constants(engine, o);
            }
        }
        RExpr::JsonGet { base, arg, .. }
        | RExpr::JsonHasKey { base, arg, .. }
        | RExpr::JsonDelete { base, arg, .. } => {
            fold_constants(engine, base);
            fold_constants(engine, arg);
        }
        RExpr::JsonContains { a, b } | RExpr::JsonConcat { a, b } => {
            fold_constants(engine, a);
            fold_constants(engine, b);
        }
        RExpr::IsNull { operand, .. }
        | RExpr::IsJson { operand, .. }
        | RExpr::IsBoolean { operand, .. }
        | RExpr::JsonCtor { operand, .. } => fold_constants(engine, operand),
        RExpr::Case { arms, els, .. } => {
            for (c, res) in arms {
                fold_constants(engine, c);
                fold_constants(engine, res);
            }
            fold_constants(engine, els);
        }
        RExpr::Coalesce { args, .. }
        | RExpr::GreatestLeast { args, .. }
        | RExpr::NullIf { args, .. }
        | RExpr::ScalarFunc { args, .. }
        | RExpr::EnumFunc { args, .. }
        | RExpr::HostFunc { args, .. }
        | RExpr::ArrayFunc { args, .. }
        | RExpr::RangeFunc { args, .. }
        | RExpr::RegexFunc { args, .. }
        | RExpr::RangeCtor { args, .. }
        | RExpr::RangeOp { args, .. }
        | RExpr::RangeSetOp { args, .. }
        | RExpr::Variadic { args, .. }
        | RExpr::JsonBuild { args, .. }
        | RExpr::JsonSetInsert { args, .. }
        | RExpr::JsonObjectFromArrays { args, .. }
        | RExpr::JsonImage { args, .. }
        | RExpr::JsonPathFn { args, .. } => {
            for a in args {
                fold_constants(engine, a);
            }
        }
        RExpr::JsonSqlFn {
            ctx,
            path,
            passing,
            on_empty_default,
            on_error_default,
            ..
        } => {
            fold_constants(engine, ctx);
            fold_constants(engine, path);
            for p in passing
                .iter_mut()
                .chain(on_empty_default.iter_mut().map(|d| &mut **d))
                .chain(on_error_default.iter_mut().map(|d| &mut **d))
            {
                fold_constants(engine, p);
            }
        }
        RExpr::Row(fields) | RExpr::Array { elems: fields, .. } => {
            for f in fields {
                fold_constants(engine, f);
            }
        }
        RExpr::Field { base, .. } => fold_constants(engine, base),
        RExpr::Subscript {
            base, subscripts, ..
        } => {
            fold_constants(engine, base);
            for s in subscripts {
                match s {
                    RSubscript::Index(i) => fold_constants(engine, i),
                    RSubscript::Slice { lower, upper } => {
                        if let Some(l) = lower {
                            fold_constants(engine, l);
                        }
                        if let Some(u) = upper {
                            fold_constants(engine, u);
                        }
                    }
                }
            }
        }
        RExpr::InValues { lhs, .. } => fold_constants(engine, lhs),
        RExpr::Quantified { lhs, array, .. }
        | RExpr::WidthBucketArray {
            operand: lhs,
            thresholds: array,
            ..
        } => {
            fold_constants(engine, lhs);
            fold_constants(engine, array);
        }
        RExpr::Column(_)
        | RExpr::OuterColumn { .. }
        | RExpr::Param(_)
        | RExpr::ConstInt(..)
        | RExpr::ConstBool(_)
        | RExpr::ConstText(_)
        | RExpr::ConstBpchar(_)
        | RExpr::ConstDecimal(_)
        | RExpr::ConstFloat32(_)
        | RExpr::ConstFloat64(_)
        | RExpr::ConstEnum(_)
        | RExpr::ConstHost(_)
        | RExpr::ConstJson(_)
        | RExpr::ConstJsonPath(_)
        | RExpr::ConstJsonb(_)
        | RExpr::ConstTimestamp(_)
        | RExpr::ConstTimestamptz(_)
        | RExpr::ConstTime(_)
        | RExpr::ConstDate(_)
        | RExpr::ConstInterval(_)
        | RExpr::ConstArray(_)
        | RExpr::ConstRange(_)
        | RExpr::DateClock { .. }
        | RExpr::ConstNull => {}
    }
}

/// Fold an `InList` (its operands already folded) exactly as its left-deep OR chain folds bottom-up
/// (cost.md §7f). While the folded prefix is a single operand, the next chain node `prefix OR o` is
/// folded as an `Or` is — evaluated when both are constants, else reduced by [`fold_connective`].
/// Once the prefix is a chain it is no constant, so a node only drops a FALSE right operand. A list
/// left with one operand becomes it.
fn fold_in_list(engine: &Engine, e: &mut RExpr) {
    let RExpr::InList(operands) = e else {
        return;
    };
    let mut rest = std::mem::take(operands).into_iter();
    let mut acc: Vec<RExpr> = rest.next().into_iter().collect();
    for r in rest {
        if acc.len() == 1 {
            let l = acc.pop().expect("one operand");
            let mut node = RExpr::Or(Box::new(l), Box::new(r), None);
            fold_node(engine, &mut node);
            match node {
                RExpr::Or(l, r, _) => {
                    acc.push(*l);
                    acc.push(*r);
                }
                other => acc.push(other),
            }
        } else if !matches!(r, RExpr::ConstBool(false)) {
            acc.push(r);
        }
    }
    *e = if acc.len() == 1 {
        acc.pop().expect("one operand")
    } else {
        RExpr::InList(acc)
    };
}

/// Drop a constant operand of AND/OR that cannot change the value (planner.md §3.7): a left operand
/// that decides the connective replaces it (the right operand is never evaluated, at run time
/// either); a left operand that does not decide it leaves the right operand; a right operand that
/// is the identity leaves the left. Each is exact under three-valued logic.
fn fold_connective(e: &mut RExpr) {
    let (decides, l, r) = match e {
        RExpr::And(l, r, _) => (false, l, r), // FALSE decides AND
        RExpr::Or(l, r, _) => (true, l, r),   // TRUE decides OR
        _ => return,
    };
    if let RExpr::ConstBool(b) = **l {
        *e = if b == decides {
            RExpr::ConstBool(decides)
        } else {
            std::mem::replace(&mut **r, RExpr::ConstNull)
        };
        return;
    }
    if let RExpr::ConstBool(b) = **r {
        if b != decides {
            *e = std::mem::replace(&mut **l, RExpr::ConstNull);
        }
    }
}

/// Prune a CASE's or COALESCE's constant arms (planner.md §3.7), its operands already folded. CASE
/// drops each arm whose condition is a constant FALSE or NULL; the first arm whose condition is a
/// constant TRUE ends it, its result becoming the ELSE. COALESCE drops each constant NULL argument;
/// the first non-NULL constant ends it. A CASE left with no arm becomes its ELSE, a COALESCE left
/// with one argument becomes it and with none becomes NULL. A node whose type is decimal is left as
/// written: it widens integer results, which its bare result would not.
fn prune_arms(e: &mut RExpr) {
    match e {
        RExpr::Case {
            arms,
            els,
            coerce_decimal: false,
        } => {
            let mut kept: Vec<(RExpr, RExpr)> = Vec::with_capacity(arms.len());
            for (cond, res) in std::mem::take(arms) {
                match cond {
                    RExpr::ConstBool(false) | RExpr::ConstNull => {}
                    RExpr::ConstBool(true) => {
                        **els = res;
                        break;
                    }
                    _ => kept.push((cond, res)),
                }
            }
            if kept.is_empty() {
                *e = std::mem::replace(&mut **els, RExpr::ConstNull);
            } else {
                *arms = kept;
            }
        }
        RExpr::Coalesce {
            args,
            coerce_decimal: false,
        } => {
            let mut kept: Vec<RExpr> = Vec::with_capacity(args.len());
            for a in std::mem::take(args) {
                if matches!(a, RExpr::ConstNull) {
                    continue;
                }
                let last = fold_constant(&a);
                kept.push(a);
                if last {
                    break;
                }
            }
            *e = match kept.len() {
                0 => RExpr::ConstNull,
                1 => kept.pop().expect("one argument"),
                _ => RExpr::Coalesce {
                    args: kept,
                    coerce_decimal: false,
                },
            };
        }
        _ => {}
    }
}

/// The admitted interior node set (planner.md §3.7).
fn fold_admitted(engine: &Engine, e: &RExpr) -> bool {
    // A host function, host operator or registered host cast whose function is declared immutable
    // (planner.md §3.7, layout-classes.md §4), and a host type's I/O casts.
    if let RExpr::HostFunc { .. } = e {
        // A set-returning or window function's call is never a value (host_srf.rs, host_window.rs).
        let f = e.host_entry(engine.host_registry());
        return f.volatility == crate::extension::Volatility::Immutable && f.scalar();
    }
    if matches!(e, RExpr::CompositeCast { .. }) {
        return host_io_cast(e);
    }
    // A host type's typmod coercion: typmod_apply is pure (host-types.md §2.5), and so is a typmod
    // input unless it reads the session (§5.1).
    if let RExpr::HostTypmod { entry, .. } = e {
        return !entry.typmod_reads_session();
    }
    matches!(
        e,
        RExpr::Cast { .. }
            | RExpr::Neg { .. }
            | RExpr::Not(_, _)
            | RExpr::Arith { .. }
            | RExpr::Compare { .. }
            | RExpr::And(..)
            | RExpr::Or(..)
            | RExpr::IsNull { .. }
            | RExpr::Distinct { .. }
            | RExpr::Case { .. }
            | RExpr::Coalesce { .. }
            | RExpr::GreatestLeast { .. }
            | RExpr::Array { .. }
            | RExpr::Like { .. }
            | RExpr::Casing { .. }
    ) || fold_immutable_call(e)
}

/// Whether `e` is a built-in function call whose registration is immutable (builtin-registration.md
/// D7), recorded at resolve; an array operator's `ArrayFunc` never is.
fn fold_immutable_call(e: &RExpr) -> bool {
    match e {
        RExpr::ScalarFunc { immutable, .. }
        | RExpr::ArrayFunc { immutable, .. }
        | RExpr::Variadic { immutable, .. }
        | RExpr::WidthBucketArray { immutable, .. }
        | RExpr::DateTrunc { immutable, .. } => *immutable,
        _ => false,
    }
}

/// Whether `e` is a host type's I/O cast (host-types.md §5.1): text → host runs the type's input,
/// host → text its output; both immutable.
fn host_io_cast(e: &RExpr) -> bool {
    match e {
        // text → host runs the input, STABLE when it reads the session (host-types.md §5.1).
        RExpr::CompositeCast { to: Some(to), .. } => {
            matches!(to, ColType::Host(h) if !h.entry.stable_input())
        }
        RExpr::CompositeCast {
            inner, to: None, ..
        } => matches!(**inner, RExpr::ConstHost(_)),
        _ => false,
    }
}

/// Whether a fold evaluation reserved against the scalar-byte allowance (memory.md §3,
/// `max_scalar_bytes`): an amplifying kernel (`repeat`, `lpad`, `replace`, a decimal
/// transcendental, …). Such an evaluation is not folded: the allowance is a session setting, so its
/// `54P04` must surface where execution reaches the call, under the session that runs it
/// (planner.md §3.7).
fn fold_reserved_scalar(meter: &Meter) -> bool {
    meter.scalar_bytes.get() > 0
}

/// The output-size bound on a folded function call (planner.md §3.7): its value's payload is at
/// most [`FOLD_MAX_CALL_BYTES`], so folding never puts a large constructed value into the plan. It
/// bounds a built-in call (`||` included), and a host call or I/O cast (host code; a host value's
/// payload is its body).
fn fold_size_ok(e: &RExpr, v: &Value) -> bool {
    !matches!(
        e,
        RExpr::ScalarFunc { .. }
            | RExpr::Casing { .. }
            | RExpr::ArrayFunc { .. }
            | RExpr::Variadic { .. }
            | RExpr::WidthBucketArray { .. }
            | RExpr::DateTrunc { .. }
            | RExpr::HostFunc { .. }
            | RExpr::CompositeCast { .. }
            | RExpr::HostTypmod { .. }
    ) || crate::memsize::payload_bytes(v) <= FOLD_MAX_CALL_BYTES
}

/// The largest folded function-call value (planner.md §3.7), in payload bytes.
const FOLD_MAX_CALL_BYTES: i64 = 1024;

/// Whether every operand of an admitted node is a constant in the fold value domain.
fn fold_operands_constant(e: &RExpr) -> bool {
    match e {
        // Comparing or subtracting two resolved instants reads only their UTC microseconds.
        // Keep every other use of timestamptz outside the fold domain (planner.md §3.7).
        RExpr::Arith {
            op: ArithOp::Sub,
            lhs,
            rhs,
            ..
        }
        | RExpr::Compare { lhs, rhs, .. }
        | RExpr::Distinct { lhs, rhs, .. }
            if matches!(
                (&**lhs, &**rhs),
                (RExpr::ConstTimestamptz(_), RExpr::ConstTimestamptz(_))
            ) =>
        {
            true
        }
        // Text → date / timestamp / interval parses the clock-relative specials (date.md §6).
        RExpr::Cast {
            inner,
            target,
            to_entry,
            ..
        } => {
            fold_constant(inner)
                && !(matches!(**inner, RExpr::ConstText(_) | RExpr::ConstBpchar(_))
                    && (target.is_interval()
                        || to_entry.as_ref().is_some_and(|h| h.is_timestamp())))
        }
        RExpr::Neg { operand, .. } | RExpr::IsNull { operand, .. } => fold_constant(operand),
        RExpr::Not(x, _) => fold_constant(x),
        RExpr::Arith { lhs, rhs, .. }
        | RExpr::Compare { lhs, rhs, .. }
        | RExpr::Distinct { lhs, rhs, .. } => fold_constant(lhs) && fold_constant(rhs),
        RExpr::And(l, r, _) | RExpr::Or(l, r, _) => fold_constant(l) && fold_constant(r),
        RExpr::Case { arms, els, .. } => {
            arms.iter()
                .all(|(c, res)| fold_constant(c) && fold_constant(res))
                && fold_constant(els)
        }
        RExpr::Coalesce { args, .. } | RExpr::GreatestLeast { args, .. } => {
            args.iter().all(fold_constant)
        }
        RExpr::Array { elems, .. } => elems.iter().all(fold_constant),
        RExpr::Like { lhs, rhs, .. } => fold_constant(lhs) && fold_constant(rhs),
        RExpr::ScalarFunc { args, .. }
        | RExpr::HostFunc { args, .. }
        | RExpr::ArrayFunc { args, .. }
        | RExpr::Variadic { args, .. } => args.iter().all(fold_constant),
        RExpr::WidthBucketArray {
            operand,
            thresholds,
            ..
        } => fold_constant(operand) && fold_constant(thresholds),
        RExpr::DateTrunc {
            unit, value, zone, ..
        } => {
            fold_constant(unit) && fold_constant(value) && zone.as_deref().is_none_or(fold_constant)
        }
        RExpr::Casing { arg, .. } => fold_constant(arg),
        RExpr::CompositeCast { inner, .. } | RExpr::HostTypmod { inner, .. } => {
            fold_constant(inner)
        }
        _ => false,
    }
}

/// Whether `e` is a constant node in the fold value domain.
fn fold_constant(e: &RExpr) -> bool {
    match e {
        RExpr::ConstNull
        | RExpr::ConstInt(..)
        | RExpr::ConstBool(_)
        | RExpr::ConstText(_)
        | RExpr::ConstBpchar(_)
        | RExpr::ConstDecimal(_)
        | RExpr::ConstFloat32(_)
        | RExpr::ConstFloat64(_)
        | RExpr::ConstDate(_)
        | RExpr::ConstTimestamp(_)
        | RExpr::ConstInterval(_) => true,
        // A constant of a host type naming timestamptz_io is out, as a timestamptz constant is.
        RExpr::ConstHost(v) => !matches!(v, Value::Host(h) if h.ty.zone_output),
        RExpr::ConstArray(a) => fold_array_in_domain(&a.elements),
        _ => false,
    }
}

/// The fold value domain (planner.md §3.7): NULL, the integers, decimal, f32/f64, boolean, text,
/// bytea, uuid, date, timestamp, interval, a host value, and arrays of those. `timestamptz` is out: nearly every
/// operation over it reads the session time zone. So is a value of a host type naming
/// `timestamptz_io`, whose render reads the zone as timestamptz's does (STABLE;
/// builtin-registration.md §7 step 6c item 6c).
fn fold_value_in_domain(v: &Value) -> bool {
    match v {
        Value::Null
        | Value::Int(_)
        | Value::Bool(_)
        | Value::Text(_)
        | Value::Decimal(_)
        | Value::Bytea(_)
        | Value::Uuid(_)
        | Value::Float32(_)
        | Value::Float64(_)
        | Value::Date(_)
        | Value::Timestamp(_)
        | Value::Interval(_) => true,
        Value::Host(h) => !h.ty.zone_output,
        Value::Array(a) => fold_array_in_domain(&a.elements),
        _ => false,
    }
}

fn fold_array_in_domain(elements: &[Value]) -> bool {
    elements
        .iter()
        .all(|el| !matches!(el, Value::Array(_)) && fold_value_in_domain(el))
}
