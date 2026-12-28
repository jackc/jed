//! Parameter-sensitive ("custom") planning (spec/design/estimator.md §6.1).
//!
//! Planning runs inside a **frame** that says what the estimator may know about each `$N`:
//!
//! - **Probe**: the values are not bound yet. A parameter is a plan-time literal of unknown value:
//!   the estimator follows its literal path, and the first read of a parameter's *value* records
//!   that the statement is parameter-sensitive and takes the generic (unbound) estimate. A NULL test
//!   of a parameter answers "not NULL" and records that the plan assumed so.
//! - **Custom**: the bound values, as the constants a literal of each parameter's resolved type would
//!   resolve to. Every estimator read sees the value, so the plan is the custom plan.
//!
//! A probe plan that recorded nothing never consulted a value, so it is the custom plan for every
//! non-NULL binding (and for NULL ones too when no NULL test fired). Each plan→bind boundary plans in
//! a probe frame, binds, and plans again in a custom frame only when the probe was not value-blind.
//! Frames are thread-local and strictly nested; planning never crosses threads.

use super::*;
use std::cell::RefCell;

enum Frame {
    Probe {
        sensitive: bool,
        null_read: bool,
        statistics: StatisticsScratch,
        /// Every type a `$N` was given during this frame (the EXPLAIN typing pass reads it).
        types: Vec<Option<ColType>>,
    },
    Custom {
        values: Vec<Value>,
        reuse: Observation,
        statistics: StatisticsScratch,
        /// A restarted statement adopts this frame at its own `begin` instead of probing again.
        adopt: bool,
    },
}

thread_local! {
    static FRAMES: RefCell<Vec<Frame>> = const { RefCell::new(Vec::new()) };
}

/// Only scale immutable facts here. Parameter reads and catalog lookups
/// happen outside the frame borrow. A nested plan owns its own scratch.
pub(super) fn with_statistics<T>(f: impl FnOnce(Option<&mut StatisticsScratch>) -> T) -> T {
    FRAMES.with(|frames| {
        let mut frames = frames.borrow_mut();
        f(frames.last_mut().map(|frame| match frame {
            Frame::Probe { statistics, .. } | Frame::Custom { statistics, .. } => statistics,
        }))
    })
}

/// Check this before logical rewrites. A value read during resolution
/// (e.g. a LIMIT parameter) requires resolving again for each custom miss.
pub(super) fn probe_value_blind() -> bool {
    FRAMES.with(|frames| {
        matches!(
            frames.borrow().last(),
            Some(Frame::Probe {
                sensitive: false,
                null_read: false,
                ..
            })
        )
    })
}

/// A parameterized plan request needs a bound inventory. Keep the probe
/// for parameter types and relation signatures, then use the custom memo.
pub(super) fn defer_replay_probe() -> bool {
    FRAMES.with(|frames| match frames.borrow_mut().last_mut() {
        Some(Frame::Probe { sensitive, .. }) => {
            *sensitive = true;
            true
        }
        _ => false,
    })
}

/// An exact read marks the probe sensitive and restricts custom reuse to
/// the same binding. Inspect the value in place, including for array lengths.
fn read_param<T>(i: usize, read: impl FnOnce(&Value) -> Option<T>) -> Option<T> {
    FRAMES.with(|frames| match frames.borrow_mut().last_mut()? {
        Frame::Probe { sensitive, .. } => {
            *sensitive = true;
            None
        }
        Frame::Custom { values, reuse, .. } => {
            *reuse = Observation::Exact;
            read(values.get(i)?)
        }
    })
}

/// The plan-time constant of a bound parameter, when it has a literal form.
pub(crate) fn param_value(i: usize) -> Option<RExpr> {
    read_param(i, value_const)
}

/// The binding itself for a read such as a LIMIT or OFFSET count.
pub(crate) fn param_bound_value(i: usize) -> Option<Value> {
    read_param(i, |value| Some(value.clone()))
}

pub(super) fn param_array_len(i: usize) -> Option<i64> {
    read_param(i, |value| match value {
        Value::Array(a) => Some(a.elements.len() as i64),
        Value::Null => Some(0),
        _ => None,
    })
}

/// Every bound value of the current custom frame, for a plan-time build that reads parameters only
/// after [`param_value`] confirmed each is available (the estimator's readable key-set intervals,
/// estimator.md §8.1). Empty outside a custom frame.
pub(crate) fn custom_param_values() -> Vec<Value> {
    FRAMES.with(|frames| match frames.borrow_mut().last_mut() {
        Some(Frame::Custom { values, reuse, .. }) => {
            *reuse = Observation::Exact;
            values.clone()
        }
        _ => Vec::new(),
    })
}

/// Whether bound parameter `i` is NULL. An unbound parameter is assumed non-NULL; a probe frame
/// records the assumption so a NULL binding is planned again with its value.
pub(crate) fn param_is_null(i: usize) -> bool {
    FRAMES.with(|frames| match frames.borrow_mut().last_mut() {
        Some(Frame::Probe { null_read, .. }) => {
            *null_read = true;
            false
        }
        Some(Frame::Custom { values, .. }) => matches!(values.get(i), Some(Value::Null)),
        None => false,
    })
}

/// Record the type a probe frame's resolution gave `$(idx0+1)` (`ParamTypes::note`; `None` = no
/// context here, which still makes the slot exist).
pub(crate) fn note_type(idx0: usize, ty: Option<ColType>) {
    FRAMES.with(|frames| {
        if let Some(Frame::Probe { types, .. }) = frames.borrow_mut().last_mut() {
            if idx0 >= types.len() {
                types.resize(idx0 + 1, None);
            }
            if let Some(ty) = ty {
                types[idx0] = Some(match types[idx0].take() {
                    Some(old) => unify_param_type(old, ty.clone(), idx0).unwrap_or(ty),
                    None => ty,
                });
            }
        }
    })
}

/// A probe frame's observations at a point in resolution ([`frame_mark`]): what a speculative
/// resolution that is then discarded may have changed in the innermost frame.
#[derive(Clone)]
pub(crate) struct FrameMark {
    sensitive: bool,
    null_read: bool,
    types: Vec<Option<ColType>>,
}

/// The innermost frame's observations, when it is a probe frame (a custom frame observes nothing).
pub(crate) fn frame_mark() -> Option<FrameMark> {
    FRAMES.with(|frames| match frames.borrow().last() {
        Some(Frame::Probe {
            sensitive,
            null_read,
            types,
            ..
        }) => Some(FrameMark {
            sensitive: *sensitive,
            null_read: *null_read,
            types: types.clone(),
        }),
        _ => None,
    })
}

/// Restore the innermost probe frame's observations to `m` ([`frame_mark`]).
pub(crate) fn frame_rewind(m: &FrameMark) {
    FRAMES.with(|frames| {
        if let Some(Frame::Probe {
            sensitive,
            null_read,
            types,
            ..
        }) = frames.borrow_mut().last_mut()
        {
            *sensitive = m.sensitive;
            *null_read = m.null_read;
            types.clone_from(&m.types);
        }
    })
}

/// The constant a literal of a bound value's type resolves to — `None` for a value with no literal
/// form (a composite), which then keeps the generic estimate.
pub(crate) fn value_const(v: &Value) -> Option<RExpr> {
    Some(match v {
        Value::Null => RExpr::ConstNull,
        Value::Int(n) => RExpr::ConstInt(*n, None),
        Value::Bool(b) => RExpr::ConstBool(*b),
        Value::Float32(f) => RExpr::ConstFloat32(*f),
        Value::Float64(f) => RExpr::ConstFloat64(*f),
        Value::Text(s) => RExpr::ConstText(s.clone()),
        Value::Bpchar(s) => RExpr::ConstBpchar(s.clone()),
        Value::Decimal(d) => RExpr::ConstDecimal(d.clone()),
        Value::Bytea(_) | Value::Uuid(_) => RExpr::ConstHost(v.clone()),
        Value::Timestamp(m) => RExpr::ConstTimestamp(*m),
        Value::Timestamptz(m) => RExpr::ConstTimestamptz(*m),
        Value::Date(d) => RExpr::ConstDate(*d),
        Value::Interval(iv) => RExpr::ConstInterval(*iv),
        Value::Array(a) => RExpr::ConstArray(Box::new(a.clone())),
        Value::Range(r) => RExpr::ConstRange(Box::new(r.clone())),
        Value::Json(s) => RExpr::ConstJson(s.clone()),
        Value::Jsonb(n) => RExpr::ConstJsonb(Box::new(n.clone())),
        Value::JsonPath(s) => RExpr::ConstJsonPath(s.clone()),
        Value::Enum(e) => RExpr::ConstEnum(std::sync::Arc::clone(e)),
        Value::Host(_) => RExpr::ConstHost(v.clone()),
        _ => return None,
    })
}

fn custom_frame(bound: &[Value], adopt: bool) -> Frame {
    Frame::Custom {
        values: bound.to_vec(),
        reuse: Observation::Exact,
        statistics: StatisticsScratch::default(),
        adopt,
    }
}

/// One plan→bind boundary's frame. Dropping it pops the frame it pushed.
pub(crate) struct Planning {
    depth: usize,
}

/// Open a boundary: adopt a restart's pending custom frame, else push a probe frame.
pub(crate) fn begin() -> Planning {
    FRAMES.with(|frames| {
        let mut frames = frames.borrow_mut();
        if let Some(Frame::Custom { adopt, .. }) = frames.last_mut()
            && *adopt
        {
            *adopt = false;
            return Planning { depth: 0 };
        }
        frames.push(Frame::Probe {
            sensitive: false,
            null_read: false,
            types: Vec::new(),
            statistics: StatisticsScratch::default(),
        });
        Planning {
            depth: frames.len(),
        }
    })
}

impl Planning {
    /// Whether this boundary's probe consulted a value: the plan read a parameter's value, or
    /// assumed a parameter non-NULL that `bound` binds to NULL. False for an adopted custom frame.
    pub(crate) fn needs_custom(&self, bound: &[Value]) -> bool {
        if self.depth == 0 {
            return false;
        }
        FRAMES.with(|frames| match &frames.borrow()[self.depth - 1] {
            Frame::Probe {
                sensitive,
                null_read,
                ..
            } => *sensitive || (*null_read && bound.iter().any(|v| matches!(v, Value::Null))),
            Frame::Custom { .. } => false,
        })
    }

    /// The probe's two observations, `(read a value, assumed a parameter non-NULL)` — what a
    /// prepared statement's cache entry keeps (`(false, false)` once custom).
    pub(crate) fn probe_facts(&self) -> (bool, bool) {
        if self.depth == 0 {
            return (false, false);
        }
        FRAMES.with(|frames| match &frames.borrow()[self.depth - 1] {
            Frame::Probe {
                sensitive,
                null_read,
                ..
            } => (*sensitive, *null_read),
            Frame::Custom { .. } => (false, false),
        })
    }

    /// Switch this boundary to a custom frame over `bound`, returning whether the probe plan must
    /// be planned again ([`Self::needs_custom`]). Planning after the call sees the values.
    pub(crate) fn bind(&mut self, bound: &[Value]) -> bool {
        let again = self.needs_custom(bound);
        if self.depth != 0 {
            FRAMES.with(|frames| frames.borrow_mut()[self.depth - 1] = custom_frame(bound, false));
        }
        again
    }

    /// Whether this boundary is still probing (it did not adopt a restart's custom frame).
    pub(crate) fn probing(&self) -> bool {
        self.depth != 0
            && FRAMES.with(|frames| matches!(frames.borrow()[self.depth - 1], Frame::Probe { .. }))
    }

    /// The parameter types the probe frame saw (`None` for a parameter never typed).
    pub(crate) fn probe_types(&self) -> Vec<Option<ColType>> {
        if self.depth == 0 {
            return Vec::new();
        }
        FRAMES.with(|frames| match &frames.borrow()[self.depth - 1] {
            Frame::Probe { types, .. } => types.clone(),
            Frame::Custom { .. } => Vec::new(),
        })
    }
}

impl Drop for Planning {
    fn drop(&mut self) {
        if self.depth != 0 {
            FRAMES.with(|frames| {
                let mut frames = frames.borrow_mut();
                debug_assert_eq!(frames.len(), self.depth, "plan frames are strictly nested");
                frames.truncate(self.depth - 1);
            });
        }
    }
}

/// Run `f` (a restarted statement) under a custom frame over `bound` that its own [`begin`] adopts.
pub(crate) fn restart<T>(bound: &[Value], f: impl FnOnce() -> T) -> T {
    FRAMES.with(|frames| frames.borrow_mut().push(custom_frame(bound, true)));
    struct Pop;
    impl Drop for Pop {
        fn drop(&mut self) {
            FRAMES.with(|frames| {
                frames.borrow_mut().pop();
            });
        }
    }
    let _pop = Pop;
    f()
}

/// Run `f` with the bound values visible to the estimator (planning that happens after binding,
/// with no probe of its own — an UPDATE/DELETE target scan).
pub(crate) fn with_values<T>(bound: &[Value], f: impl FnOnce() -> T) -> T {
    restart(bound, || {
        FRAMES.with(|frames| {
            if let Some(Frame::Custom { adopt, .. }) = frames.borrow_mut().last_mut() {
                *adopt = false;
            }
        });
        f()
    })
}

// Only a prepared custom-plan miss records a proof. Every raw value
// read permanently switches this frame back to exact binding reuse.
enum Observation {
    Pending,
    Frequency(PlanReuse),
    Exact,
}

/// One bounded MCV or GIN term list. Absence is a distinct class (§6.1).
pub(crate) struct PlanReuse {
    ty: ScalarType,
    entries: Vec<(i64, i64)>,
    rows: Option<i64>,
}

impl PlanReuse {
    pub(crate) fn matches(&self, bound: &[Value]) -> bool {
        let [Value::Int(n)] = bound else { return false };
        (self.ty.min()..=self.ty.max()).contains(n)
            && self.entries.iter().find(|(k, _)| k == n).map(|e| e.1) == self.rows
    }
}

/// A read that uses only the frequency of a single integer parameter.
/// Unsupported reads fall through to the ordinary exact value path.
pub(crate) fn frequency_param<'a>(
    i: usize,
    ty: ScalarType,
    entries: impl Iterator<Item = (&'a [u8], i64)>,
) -> Option<Value> {
    if i != 0 || !ty.is_integer() {
        return None;
    }
    FRAMES.with(|frames| {
        let mut frames = frames.borrow_mut();
        let Frame::Custom { values, reuse, .. } = frames.last_mut()? else {
            return None;
        };
        let [Value::Int(n)] = values.as_slice() else {
            return None;
        };
        if matches!(reuse, Observation::Exact) || !(ty.min()..=ty.max()).contains(n) {
            return None;
        }
        let mut decoded = Vec::with_capacity(entries.size_hint().0);
        for (key, rows) in entries {
            if key.len() != ty.width_bytes() {
                return None;
            }
            decoded.push((crate::encoding::decode_int(ty, key), rows));
        }
        match reuse {
            Observation::Pending => {
                let rows = decoded.iter().find(|(k, _)| k == n).map(|e| e.1);
                *reuse = Observation::Frequency(PlanReuse {
                    ty,
                    entries: decoded,
                    rows,
                });
            }
            Observation::Frequency(r) if r.ty == ty && r.entries == decoded => {}
            _ => *reuse = Observation::Exact,
        }
        Some(Value::Int(*n))
    })
}

pub(crate) fn plan_for_memo<T>(bound: &[Value], f: impl FnOnce() -> T) -> (T, Option<PlanReuse>) {
    with_values(bound, || {
        FRAMES.with(|frames| {
            if let Some(Frame::Custom { reuse, .. }) = frames.borrow_mut().last_mut() {
                *reuse = Observation::Pending;
            }
        });
        let result = f();
        let proof = FRAMES.with(|frames| {
            let mut frames = frames.borrow_mut();
            let Frame::Custom { reuse, .. } = frames.last_mut()? else {
                return None;
            };
            match std::mem::replace(reuse, Observation::Exact) {
                Observation::Frequency(r) => Some(r),
                _ => None,
            }
        });
        (result, proof)
    })
}

/// How many custom plans a parameter-sensitive prepared statement remembers (estimator.md §6.1:
/// any bounded policy; the memo is invisible).
pub(crate) const MEMO_CAPACITY: usize = 8;

/// The exact identity of a binding for the custom-plan memo (estimator.md §6.1): the `Debug`
/// rendering distinguishes every bit of every value (a float's sign and NaN, a decimal's scale).
pub(crate) fn memo_key(bound: &[Value]) -> String {
    format!("{bound:?}")
}

/// The statement-wide parameter state of a WITH whose parts are data-modifying (writable-cte.md,
/// api.md §5). Each part (a data-modifying CTE or the primary) resolves and binds on its own, so the
/// WITH runs them twice: a typing pass, in which a part merges the types it inferred into `typing`
/// and stops at its bind point, then — once the whole statement is bound — the execution, in which
/// each part takes the statement's values instead of binding its own.
enum StmtParams {
    Typing { types: ParamTypes, reached: bool },
    Bound(Vec<Value>),
}

thread_local! {
    static STMT_PARAMS: RefCell<Vec<StmtParams>> = const { RefCell::new(Vec::new()) };
}

/// Pops the state [`begin_part_typing`] / [`begin_part_binding`] pushed.
pub(crate) struct StmtParamsGuard(());

impl Drop for StmtParamsGuard {
    fn drop(&mut self) {
        STMT_PARAMS.with(|s| s.borrow_mut().pop());
    }
}

/// Starts a WITH's typing pass, collecting into `types` (the statement's collection so far).
pub(crate) fn begin_part_typing(types: ParamTypes) -> StmtParamsGuard {
    STMT_PARAMS.with(|s| {
        s.borrow_mut().push(StmtParams::Typing {
            types,
            reached: false,
        })
    });
    StmtParamsGuard(())
}

/// Whether the part just typed reached its bind point (and so stopped there); resets the flag.
pub(crate) fn take_part_reached() -> bool {
    STMT_PARAMS.with(|s| match s.borrow_mut().last_mut() {
        Some(StmtParams::Typing { reached, .. }) => std::mem::take(reached),
        _ => false,
    })
}

/// Ends a typing pass, returning the statement's collection.
pub(crate) fn end_part_typing(guard: StmtParamsGuard) -> ParamTypes {
    let types = STMT_PARAMS.with(|s| match s.borrow_mut().last_mut() {
        Some(StmtParams::Typing { types, .. }) => std::mem::take(types),
        _ => unreachable!("a typing pass is open"),
    });
    drop(guard);
    types
}

/// Makes every data-modifying part of the WITH take the statement's bound values.
pub(crate) fn begin_part_binding(bound: Vec<Value>) -> StmtParamsGuard {
    STMT_PARAMS.with(|s| s.borrow_mut().push(StmtParams::Bound(bound)));
    StmtParamsGuard(())
}

/// A part's bind point under a statement-wide state: in the typing pass it merges `ptypes` and
/// returns an error that stops the part (the pass reads [`take_part_reached`], not the error); in
/// the execution it returns the statement's bound values. `None` outside any such state.
pub(crate) fn take_part_params(ptypes: &ParamTypes) -> Option<Result<Vec<Value>>> {
    STMT_PARAMS.with(|s| match s.borrow_mut().last_mut() {
        None => None,
        Some(StmtParams::Bound(bound)) => Some(Ok(bound.clone())),
        Some(StmtParams::Typing { types, reached }) => {
            for (i, t) in ptypes.types.iter().enumerate() {
                if let Err(e) = types.note_col(i, t.clone()) {
                    return Some(Err(e));
                }
            }
            types.uncacheable |= ptypes.uncacheable;
            *reached = true;
            // Never leaves the typing pass, which reads `reached`.
            Some(Err(EngineError::new(
                SqlState::FeatureNotSupported,
                "statement part typed",
            )))
        }
    })
}

/// Whether a statement-wide parameter state is open (a part's plan then leaves binding to it).
pub(crate) fn part_params_active() -> bool {
    STMT_PARAMS.with(|s| !s.borrow().is_empty())
}

/// A typing pass discards its write plans. Reserve inline expansions for the real plans.
pub(crate) fn part_typing() -> bool {
    STMT_PARAMS.with(|s| matches!(s.borrow().last(), Some(StmtParams::Typing { .. })))
}

/// Finalizes and binds the parameters a statement resolved into `ptypes` — or, for a part of a WITH
/// with data-modifying parts, defers to the statement-wide state ([`take_part_params`]).
pub(crate) fn bind_part_params(
    params: &[Value],
    ptypes: ParamTypes,
    iz: &InputZone,
) -> Result<Vec<Value>> {
    if let Some(r) = take_part_params(&ptypes) {
        return r;
    }
    bind_params(params, &ptypes.finalize()?, iz)
}
