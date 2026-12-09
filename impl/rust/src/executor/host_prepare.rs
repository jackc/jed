//! Prepare hooks (spec/design/builtin-registration.md §3.2 item 4; extensibility.md §4.2.8):
//! PostgreSQL's `fn_extra`, made deterministic. A host function may register a hook that runs once
//! when a call of it is resolved, with the call's resolved types and its constant arguments, and
//! returns an opaque state the kernel reads on every call ([`HostContext::prepared`]) — a pattern
//! compiled once, a path parsed once. The hook is the function's own code under the function's
//! facts:
//!
//! - it runs at resolve, once per statement execution (a statement that calls one is never served
//!   from the plan cache), so its state is never shared between statements;
//! - its charges are counted while it runs and charged to the statement's meter once, when the call
//!   is first evaluated (the precompiled regular expression's rule, regex.md §5); a call never
//!   evaluated charges nothing;
//! - its error is the call's error where execution first reaches the call, never at resolve: a raise
//!   is never folded or hoisted (D7), and a call no row reaches raises nothing, as PostgreSQL's
//!   `fn_extra` set up on a function's first call;
//! - folding and EXPLAIN are unchanged: a folded call charges its prepare to the fold, and a call
//!   whose prepare failed is left as written, failing where it runs.
//!
//! Mirrors impl/go/host_prepare.go.

use super::*;
use crate::extension::coerce_sig_arg;
use std::sync::Arc;
use std::sync::atomic::AtomicBool;

/// Finish host call node `r` of a call or operator whose arguments are `args` as written: its input
/// collation, then its prepare hook ([`prepare_host_call`]), which may read it.
pub(crate) fn complete_host_call<'e>(
    scope: &Scope,
    params: &mut ParamTypes,
    r: &mut RExpr,
    args: impl ExactSizeIterator<Item = &'e Expr>,
) -> Result<()> {
    note_host_input_collation(scope, r, args)?;
    prepare_host_call(scope, params, r);
    Ok(())
}

/// Run host call node `r`'s prepare hook, when its function has one (resolve's last step for a call
/// or operator, after its input collation is recorded): it marks the statement uncacheable (the
/// prepared state and the one-shot charge are this execution's) and attempt-unsafe (a discarded lane
/// attempt could not give the one-shot charge back), collects the constant arguments, and runs the
/// hook under a meter counting its charges, recording its state or error. Its own never-inlined
/// frame: it is on the recursive resolve path.
#[inline(never)]
pub(crate) fn prepare_host_call(scope: &Scope, params: &mut ParamTypes, r: &mut RExpr) {
    let RExpr::HostFunc {
        id,
        args,
        coll,
        generic,
        info,
        ..
    } = r
    else {
        return;
    };
    let reg = host_registry(scope);
    let f = reg.function(*id);
    let Some(hook) = &f.prepare else {
        return;
    };
    if info.as_ref().is_some_and(|i| i.prep.is_some()) {
        return;
    }
    params.uncacheable = true;
    params.attempt_unsafe = true;
    let db = scope.catalog;
    let arg_types: &[SigType] = match generic {
        Some(g) => &g.args,
        None => &f.arg_types,
    };
    let consts: Vec<Option<Value>> = args
        .iter()
        .enumerate()
        .map(|(i, a)| {
            let v = const_arg_value(a)?;
            // The value as the kernel receives it: converted to its slot's type.
            Some(match arg_types.get(i) {
                Some(t) => coerce_sig_arg(t, v),
                None => v,
            })
        })
        .collect();
    let mut call = match info.take() {
        Some(i) => *i,
        None => HostCallInfo {
            types: f
                .static_types
                .clone()
                .expect("a concrete function's types are described at registration"),
            variadic: false,
            prep: None,
        },
    };
    let mut m = prepare_meter(db);
    let outcome = {
        let view = HostCallView {
            types: Some(&call.types),
            variadic: call.variadic,
            prepared: None,
        };
        let mut ctx = HostContext::for_prepare(f, db, &mut m, coll.as_deref(), view, &consts);
        let out = hook(&mut ctx);
        match (out, ctx.unreported()) {
            (Ok(_), Some(e)) => Err(e),
            (out, _) => out,
        }
    };
    let units = m.accrued;
    let (state, err) = match outcome {
        Ok(s) => (s.map(Arc::from), None),
        Err(e) => (None, Some(e)),
    };
    call.prep = Some(Arc::new(HostPrepared {
        state,
        err,
        units,
        charged: AtomicBool::new(false),
    }));
    *info = Some(Box::new(call));
}

/// A call argument's value when its resolved node is a constant: a literal, NULL, a constant array,
/// range, enum or host value, or an omitted parameter's default (the call node holds it as one).
/// `None` for anything computed per row.
fn const_arg_value(a: &RExpr) -> Option<Value> {
    match a {
        RExpr::ConstArray(arr) => Some(Value::Array((**arr).clone())),
        _ => rexpr_const_to_value(a).ok(),
    }
}

/// The meter a prepare hook charges at resolve: unattached to the session's totals (the units reach
/// the statement's meter at the call's first evaluation), with the session's cancellation and a
/// ceiling the statement's own — `max_cost`, or the lifetime budget's remainder when smaller — so a
/// hook that charges without end stops part-way. Its units then trip the statement's own ceiling
/// where they are charged.
fn prepare_meter(db: &Engine) -> Meter {
    let sess = &db.session;
    let mut limit = sess.max_cost;
    if sess.lifetime_max_cost > 0 {
        let rest = (sess.lifetime_max_cost - sess.lifetime_total.get()).max(1);
        if limit <= 0 || rest < limit {
            limit = rest;
        }
    }
    Meter::unattached(limit, sess.cancel.clone())
}
