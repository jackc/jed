//! The planner's safe-conjunct gate (spec/design/planner.md §3.5) and the widened set-operation arm
//! rewrite (§3.6). Which casts and functions cannot trap is catalog data (functions.md §15):
//! casts.toml and catalog.toml classify them, and the codegen emits `NON_TRAPPING_CASTS` and the
//! operators' `traps` / `preserves_equality` fields. A host function, operator or registered cast
//! declares the same two facts on its function (`HostFunction::traps` / `preserves_equality`;
//! builtin-registration.md §3.3 item 1, D2), recorded on its call node at resolve. This module only
//! reads that data.

use super::*;
use std::collections::HashMap;
use std::sync::OnceLock;

/// The trap classification of a cast or function (functions.md §15).
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(crate) enum TrapClass {
    /// The node may raise an error (the default, for anything unclassified).
    #[default]
    May,
    /// The node raises nothing, and equal arguments give equal results.
    None,
    /// The node raises nothing, but may separate equal arguments (a decimal or float render:
    /// 1.5 = 1.50, -0 = 0).
    NoneLossy,
}

impl TrapClass {
    fn of(preserves_equality: bool) -> TrapClass {
        if preserves_equality {
            TrapClass::None
        } else {
            TrapClass::NoneLossy
        }
    }
}

/// The casts.toml name of a scalar resolved type (`None` for anything else).
fn resolved_scalar_name(t: &ResolvedType) -> Option<&'static str> {
    Some(match t {
        ResolvedType::Int(s) | ResolvedType::Float(s) => s.canonical_name(),
        ResolvedType::Decimal => "decimal",
        ResolvedType::Bool => "boolean",
        ResolvedType::Text => "text",
        ResolvedType::Bpchar => "bpchar",
        // A preloaded type's catalog name (uuid, time — host-types.md §2.2); a host-registered type
        // has no casts.toml row.
        ResolvedType::Host(h) if h.preloaded() => {
            return crate::host_type::preloaded_named(&h.name).map(|e| e.name.as_str());
        }
        _ => return None,
    })
}

/// Classify a cast from a value of type `from` to `target` (casts.toml). A `numeric(p,s)` typmod can
/// overflow, so such a cast may trap whatever its row says.
pub(crate) fn cast_trap_class(
    from: &ResolvedType,
    target: ScalarType,
    typmod: Option<&DecimalTypmod>,
) -> TrapClass {
    if typmod.is_some() {
        return TrapClass::May;
    }
    if let ResolvedType::Host(h) = from
        && !h.preloaded()
        && matches!(target, ScalarType::Text | ScalarType::Bpchar)
    {
        // A host type's output cannot fail and renders equal values equally (host-types.md §2),
        // so its text casts classify as a preloaded type's do (layout-classes.md §13.1).
        return TrapClass::None;
    }
    let Some(name) = resolved_scalar_name(from) else {
        return TrapClass::May;
    };
    let to = target.canonical_name();
    crate::operators::NON_TRAPPING_CASTS
        .iter()
        .find(|c| c.from == name && c.to == to)
        .map_or(TrapClass::May, |c| TrapClass::of(c.preserves_equality))
}

/// A host function's declared trap classification (builtin-registration.md §3.3 item 1): `May`
/// unless it declares `traps = false` (the default may trap), then by its declared
/// `preserves_equality`. A volatile function is `May` whatever it declares: moving a call changes
/// how many times it runs, and a built-in classified `traps = false` is immutable by definition
/// (functions.md §15). Its use as a host operator or registered cast is the same call node.
pub(crate) fn host_trap_class(f: &crate::extension::HostFunction) -> TrapClass {
    if f.traps || f.volatility == crate::extension::Volatility::Volatile {
        return TrapClass::May;
    }
    TrapClass::of(f.preserves_equality)
}

/// Each catalog function name's (name-level) trap classification, read once from the process-wide
/// built-in registry (builtin-registration.md §2).
fn function_traps() -> &'static HashMap<&'static str, TrapClass> {
    static TABLE: OnceLock<HashMap<&'static str, TrapClass>> = OnceLock::new();
    TABLE.get_or_init(|| {
        let mut m: HashMap<&'static str, TrapClass> = HashMap::new();
        for op in &builtin_tier().operators {
            if op.kind != "function" {
                continue;
            }
            let mut c = if op.traps {
                TrapClass::May
            } else {
                TrapClass::of(op.preserves_equality)
            };
            // verify.rb forbids disagreeing overloads; stay conservative regardless.
            if m.get(op.name).is_some_and(|prev| *prev != c) {
                c = TrapClass::May;
            }
            m.insert(op.name, c);
        }
        m
    })
}

/// The trap classification of a built-in function call node, looked up by its catalog name (the
/// classification is name-level). Any other node is `May`.
fn function_trap_class(e: &RExpr) -> TrapClass {
    let name = match e {
        RExpr::ScalarFunc { func, .. } => explain_scalar_func(*func),
        RExpr::Casing { upper: true, .. } => "upper",
        RExpr::Casing { upper: false, .. } => "lower",
        _ => return TrapClass::May,
    };
    function_traps()
        .get(name)
        .copied()
        .unwrap_or(TrapClass::May)
}

/// A value node's own trap classification, ignoring its children: `None` for a column, parameter,
/// or literal; the cast's recorded class; a function's catalog class; a host call's declared class,
/// recorded at resolve.
fn node_trap_class(e: &RExpr) -> TrapClass {
    match e {
        RExpr::Column(_) | RExpr::Param(_) => TrapClass::None,
        // A composite cast records `None` only for host → text (resolve_func.rs `cast_to_text`);
        // every other one is `May`.
        RExpr::Cast { trap, .. }
        | RExpr::CompositeCast { trap, .. }
        | RExpr::HostFunc { trap, .. } => *trap,
        RExpr::RegexFunc {
            func: RegexFunc::Like,
            args,
            program,
            ..
        } if regex_like_proven(args, program.is_some()) => TrapClass::None,
        RExpr::ScalarFunc {
            func: ScalarFunc::Substr,
            args,
            ..
        } if substring_length_proven(args) => TrapClass::None,
        RExpr::ScalarFunc { .. } | RExpr::Casing { .. } => function_trap_class(e),
        // Integer `/` and `%` trap only on a zero divisor (22012) and on `MIN / -1` (22003): a
        // plan-time divisor outside {0, −1} (or NULL, which yields NULL) proves neither can happen.
        RExpr::Arith {
            op: ArithOp::Div | ArithOp::Mod,
            rhs,
            result,
            ..
        } if result.is_integer() && integer_divisor_proven(rhs) => TrapClass::None,
        _ if estimator_literal(e) => TrapClass::None,
        _ => TrapClass::May,
    }
}

/// Whether a value expression can raise no error (planner.md §3.5): a column, literal, or
/// parameter, or a classified cast or function call over non-trapping arguments.
pub(crate) fn non_trapping(e: &RExpr) -> bool {
    node_trap_class(e) != TrapClass::May
        && estimator_expression_children(e)
            .into_iter()
            .all(non_trapping)
}

/// Whether a pushdown-safe conjunct contains a cast or function — built-in or host — that may give
/// different results for equal values (`NoneLossy`), which keeps it out of bodies that match rows
/// (planner.md §3.2).
pub(crate) fn conjunct_lossy(e: &RExpr) -> bool {
    (matches!(
        e,
        RExpr::Cast { .. }
            | RExpr::ScalarFunc { .. }
            | RExpr::Casing { .. }
            | RExpr::HostFunc { .. }
    ) && node_trap_class(e) == TrapClass::NoneLossy)
        || estimator_expression_children(e)
            .into_iter()
            .any(conjunct_lossy)
}

/// The plan-time LIKE pattern proof (planner.md §3.5): the pattern is a plan-time literal (a
/// literal, or a parameter read through the custom-plan frame) that is NULL or text whose escape
/// characters all pair, so the matcher can never raise 22025.
pub(crate) fn like_pattern_proven(p: &RExpr) -> bool {
    if !estimator_literal(p) {
        return false;
    }
    if estimator_is_null(p) {
        return true;
    }
    estimator_value(p)
        .is_some_and(|v| matches!(v.as_ref(), RExpr::ConstText(s) if like_pattern_well_formed(s)))
}

/// Whether every `\` in a LIKE pattern, read left to right in pairs, is followed by another
/// character — the only condition under which `like_match` raises 22025.
fn like_pattern_well_formed(pattern: &str) -> bool {
    let mut chars = pattern.chars();
    while let Some(c) = chars.next() {
        if c == '\\' && chars.next().is_none() {
            return false;
        }
    }
    true
}

/// The plan-time integer divisor proof (planner.md §3.5): the divisor is a plan-time literal (read
/// through the custom-plan frame for a parameter) that is NULL or an integer outside {0, −1}.
fn integer_divisor_proven(d: &RExpr) -> bool {
    if !estimator_literal(d) {
        return false;
    }
    if estimator_is_null(d) {
        return true;
    }
    estimator_value(d)
        .is_some_and(|v| matches!(v.as_ref(), RExpr::ConstInt(n, _) if *n != 0 && *n != -1))
}

/// Both the text and bytea windows trap only on a negative length.
fn substring_length_proven(args: &[RExpr]) -> bool {
    args.len() == 2
        || estimator_value(&args[2]).is_some_and(|v| match v.as_ref() {
            RExpr::ConstNull => true,
            RExpr::ConstInt(n, _) => *n >= 0,
            _ => false,
        })
}

/// regexp_like is strict. Its only accepted flag is i (including repeats), and
/// the case-insensitive proof needs a program compiled under the actual Environment.
fn regex_like_proven(args: &[RExpr], precompiled: bool) -> bool {
    let p = &args[1];
    let mut insensitive = false;
    if let Some(flags) = args.get(2) {
        let Some(f) = estimator_value(flags) else {
            return false;
        };
        if matches!(f.as_ref(), RExpr::ConstNull) || estimator_is_null(p) {
            return true;
        }
        let RExpr::ConstText(s) = f.as_ref() else {
            return false;
        };
        if !s.bytes().all(|c| c == b'i') {
            return false;
        }
        insensitive = !s.is_empty();
    }
    regex_pattern_proven(precompiled, p, insensitive, false)
}

/// SIMILAR TO with a bound pattern or ESCAPE retains its translation call.
/// Only literal operands qualify. Check both the translation and the dot-all
/// program without replacing either operation in the execution tree.
fn similar_translation_proven(args: &[RExpr]) -> bool {
    let Some(p) = estimator_value(&args[0]) else {
        return false;
    };
    let escape = args.get(1).and_then(estimator_value);
    let e = match escape.as_deref() {
        None if args.len() == 1 => None,
        Some(RExpr::ConstNull) => return true,
        Some(RExpr::ConstText(s)) => Some(s.as_str()),
        _ => return false,
    };
    match p.as_ref() {
        RExpr::ConstNull => true,
        RExpr::ConstText(s) => crate::regex::similar_to_escape(s, e)
            .and_then(|translated| crate::regex::compile_similar(&translated))
            .is_ok(),
        _ => false,
    }
}

/// The plan-time regex pattern proof (planner.md §3.5): a match traps only when its pattern fails
/// to compile (2201B, 54001). A constant pattern was compiled at resolve (`precompiled`); a
/// case-sensitive parameter pattern is compiled from its value read through the custom-plan frame;
/// a NULL pattern yields NULL without compiling. A `~*` parameter pattern is never proven (its
/// case fold reads the Environment's casing table, which can change which patterns compile).
pub(crate) fn regex_pattern_proven(
    precompiled: bool,
    p: &RExpr,
    insensitive: bool,
    similar: bool,
) -> bool {
    if precompiled {
        return matches!(p, RExpr::ConstText(_));
    }
    if similar
        && let RExpr::ScalarFunc {
            func: ScalarFunc::SimilarToEscape,
            args,
            ..
        } = p
    {
        return similar_translation_proven(args);
    }
    if !estimator_literal(p) {
        return false;
    }
    if estimator_is_null(p) {
        return true;
    }
    if insensitive {
        return false;
    }
    estimator_value(p).is_some_and(|v| match v.as_ref() {
        RExpr::ConstText(s) if similar => crate::regex::compile_similar(s).is_ok(),
        RExpr::ConstText(s) => crate::regex::compile(s).is_ok(),
        _ => false,
    })
}

/// How a set-operation arm column of type `leaf` reaches the unified output type `want`
/// (planner.md §3.6): `Some(None)` with no value change, `Some(Some(target))` through a widening
/// cast to `target`, `None` not at all.
pub(crate) fn arm_widening(leaf: &ResolvedType, want: &ResolvedType) -> Option<Option<ScalarType>> {
    if value_noop_widening(leaf, want) {
        return Some(None);
    }
    match (leaf, want) {
        (ResolvedType::Int(_), ResolvedType::Decimal) => Some(Some(ScalarType::Decimal)),
        (ResolvedType::Float(ScalarType::Float32), ResolvedType::Float(ScalarType::Float64)) => {
            Some(Some(ScalarType::Float64))
        }
        _ => None,
    }
}

/// Whether the set operation's conversion from `leaf` to `want` leaves every value unchanged: the
/// same type, integer widths (alone or inside arrays and anonymous records), or a NULL-typed column.
fn value_noop_widening(leaf: &ResolvedType, want: &ResolvedType) -> bool {
    match (leaf, want) {
        _ if leaf == want => true,
        (ResolvedType::Null, _) | (ResolvedType::Int(_), ResolvedType::Int(_)) => true,
        (ResolvedType::Array(l), ResolvedType::Array(w)) => value_noop_widening(l, w),
        (ResolvedType::Composite(l), ResolvedType::Composite(w))
            if l.name.is_none() && w.name.is_none() =>
        {
            l.fields.len() == w.fields.len()
                && l.fields
                    .iter()
                    .zip(&w.fields)
                    .all(|((_, lt), (_, wt))| value_noop_widening(lt, wt))
        }
        _ => false,
    }
}

/// Whether a body never matches rows by value (planner.md §3.2): every SELECT is ungrouped with no
/// DISTINCT and no window function, combined only by UNION ALL. A lossy conjunct may move only into
/// such a body.
pub(crate) fn non_matching_body(q: &QueryPlan) -> bool {
    match q {
        QueryPlan::Select(b) => !b.is_agg && !b.distinct && b.distinct_on == 0 && !b.has_window,
        QueryPlan::SetOp(so) => {
            so.op == SetOpKind::Union
                && so.all
                && non_matching_body(&so.lhs)
                && non_matching_body(&so.rhs)
        }
        _ => false,
    }
}

/// Declared planner facts on host functions (builtin-registration.md §3.3 item 1, D2; planner.md
/// §3.2, §3.5): the registration API's defaults and setters, and the class the planner reads —
/// host-API surface the corpus cannot express (its test extensions register only immutable
/// functions; types/host_planner_facts_jed.test covers the rest). The public half is
/// tests/host_planner_facts.rs. Mirrors impl/go/host_planner_facts_test.go.
#[cfg(test)]
mod host_planner_facts_tests {
    use super::*;
    use crate::extension::{HostFunction, Volatility};
    use crate::value::Value;

    fn shapes() -> Vec<(&'static str, HostFunction)> {
        let i64 = || vec![ScalarType::Int64];
        vec![
            (
                "row",
                HostFunction::new(
                    "f",
                    i64(),
                    ScalarType::Int64,
                    Box::new(|_ctx, a: &[Value]| -> crate::Result<Value> { Ok(a[0].clone()) }),
                ),
            ),
            (
                "batch",
                HostFunction::batched(
                    "f",
                    i64(),
                    ScalarType::Int64,
                    Box::new(
                        |_ctx: &mut crate::HostContext<'_>,
                         a: &[Vec<Value>],
                         out: &mut Vec<Value>|
                         -> crate::Result<()> {
                            out.extend(a[0].iter().cloned());
                            Ok(())
                        },
                    ),
                ),
            ),
            (
                "lane",
                HostFunction::lanes(
                    "f",
                    i64(),
                    ScalarType::Int64,
                    Box::new(
                        |_: &mut crate::HostContext<'_>,
                         _: &[crate::extension::Lane<'_>],
                         _: &mut _| Ok(()),
                    ),
                ),
            ),
        ]
    }

    #[test]
    fn defaults_and_setters() {
        for (name, f) in shapes() {
            assert!(
                f.traps && !f.preserves_equality,
                "{name}: defaults traps={} preserves_equality={}, want true/false",
                f.traps,
                f.preserves_equality
            );
            let f = f.traps(false);
            assert!(!f.traps, "{name}: traps(false) must set the field");
            let f = f.preserves_equality(true);
            assert!(
                f.preserves_equality,
                "{name}: preserves_equality(true) must set the field"
            );
            let f = f.traps(true).preserves_equality(false);
            assert!(
                f.traps && !f.preserves_equality,
                "{name}: the setters must restore the defaults"
            );
            let env = crate::Environment::builder()
                .register_function(f.traps(false).preserves_equality(true))
                .unwrap_or_else(|e| panic!("{name}: register: {}", e.message))
                .build();
            let e = env.functions().function(0);
            assert!(
                !e.traps && e.preserves_equality,
                "{name}: the registered entry must carry the declarations"
            );
        }
    }

    #[test]
    fn host_trap_class_table() {
        for (traps, preserves, vol, want) in [
            (true, false, Volatility::Immutable, TrapClass::May),
            // preserves_equality is read only with traps = false.
            (true, true, Volatility::Immutable, TrapClass::May),
            (false, false, Volatility::Immutable, TrapClass::NoneLossy),
            (false, true, Volatility::Immutable, TrapClass::None),
            (false, true, Volatility::Stable, TrapClass::None),
            // A volatile function never moves.
            (false, true, Volatility::Volatile, TrapClass::May),
        ] {
            let (_, f) = shapes().remove(0);
            let f = f.traps(traps).preserves_equality(preserves).volatility(vol);
            assert_eq!(
                host_trap_class(&f),
                want,
                "traps={traps} preserves={preserves} volatility={vol:?}"
            );
        }
    }
}
