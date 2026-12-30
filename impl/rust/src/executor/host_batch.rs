//! Host-function batch prefetch (spec/design/extensibility.md §4.2.1) — speculative batch, scalar
//! replay. An evaluation site that holds a chunk of rows asks [`HostBatch::set_row`] to call each
//! eligible host function ONCE over the chunk's argument columns, then replays its ordinary
//! row-at-a-time evaluation with the batch installed on the [`EvalEnv`]. The evaluator or direct fold
//! accounts for each row (in bounded groups where possible), and evaluates its arguments and
//! short-circuits NULL for any row the batch cannot answer; for a prefetched row it takes the kernel's
//! outcome from the cache, skipping the argument evaluation that would charge nothing, raise nothing,
//! and not short-circuit. So rows, cost, abort points, and errors are identical to batch-of-one by
//! construction.
//!
//! A site that holds its rows (the `Buffer` emitter) prefetches from them directly. A site that PULLS
//! its rows (the streaming scan, the streaming sort / spool) first fills a [`ReadAhead`] window from
//! its source — pulling is not a metered event there, and a source error is deferred to the row where
//! the batch-of-one pull would have raised it (§4.2.1 "In-hand and pulled sites").

use super::*;
use std::cell::{Cell, OnceCell, RefCell};

mod arithmetic;
mod reduce;
pub(super) use arithmetic::{ArithmeticFold, FoldWindow};
pub(super) use reduce::integers;

/// The largest chunk a site prefetches (extensibility.md §4.2.1).
pub(crate) const HOST_BATCH_ROWS: usize = 1024;

/// A direct aggregate can read a column straight from the current leaf.
/// Keep the same prefetch contract for that source and for held rows.
#[derive(Clone, Copy)]
enum BatchSource<'a, 'r> {
    Held(&'a dyn Fn(usize) -> &'r [Value]),
    Projected(pipeline::BoundColumns<'a>, Option<&'a [bool]>),
    Leaf(&'a crate::pmap::Node, usize, &'a Selection<'a>),
}

/// One refill may contain different strict argument sets. Only the
/// WHERE mask is shared, and only for this leaf range. Apply each
/// site's budget cap and its own NULLs before enumerating positions.
struct Selection<'a> {
    keep: Option<&'a [bool]>,
    mask: OnceCell<[u64; 4]>,
}

impl Selection<'_> {
    fn gather(
        &self,
        slot: &Slot,
        leaf: &crate::format::PackedLeaf,
        first: usize,
        n: usize,
        members: &mut Vec<usize>,
    ) {
        members.clear();
        if slot.strict && n <= 256 {
            let mut absent = [0u64; 4];
            let fixed = slot.args.iter().all(|arg| {
                let RExpr::Column(c) = arg else { return true };
                let Some(nulls) = leaf.fixed_nulls(*c, first..first + n) else {
                    return false;
                };
                for (word, bits) in absent.iter_mut().zip(nulls) {
                    *word |= bits;
                }
                true
            });
            if fixed {
                if self.keep.is_none() && absent == [0; 4] {
                    members.extend(0..n);
                } else {
                    self.intersect(n, absent, members);
                }
                return;
            }
        }
        if let Some(keep) = self.keep {
            members.extend((0..n).filter(|&k| keep[k]));
        } else {
            members.extend(0..n);
        }
        // Non-strict calls receive the selected positions and preserve
        // the independent NULL masks filled by the lane reader.
        if slot.strict {
            for arg in &slot.args {
                if let RExpr::Column(c) = arg {
                    members.retain(|&k| !leaf.is_null(*c, first + k));
                }
            }
        }
    }

    fn intersect(&self, n: usize, absent: [u64; 4], members: &mut Vec<usize>) {
        let mut active = pipeline::selection::prefix(n);
        if let Some(keep) = self.keep {
            let selected = self.mask.get_or_init(|| {
                let mut mask = [0; 4];
                for (word, flags) in mask.iter_mut().zip(keep.chunks(64)) {
                    let (bytes, tail) = flags.as_chunks::<8>();
                    // Collect the low bit of each 0/1 byte into the high
                    // byte of the product, earliest position first.
                    for (i, group) in bytes.iter().enumerate() {
                        let x = u64::from_le_bytes(group.map(u8::from));
                        *word |= (x.wrapping_mul(0x0102_0408_1020_4080) >> 56) << (8 * i);
                    }
                    for (i, &flag) in tail.iter().enumerate() {
                        *word |= u64::from(flag) << (8 * bytes.len() + i);
                    }
                }
                mask
            });
            for (word, bits) in active.iter_mut().zip(selected) {
                *word &= bits;
            }
        }
        for (word, bits) in active.iter_mut().zip(absent) {
            *word &= !bits;
        }
        let mut rows = [0; 256];
        let len = pipeline::selection::positions(active, &mut rows);
        members.extend(rows[..len].iter().copied().map(usize::from));
    }
}

/// The largest read-ahead window a pulled site fills (extensibility.md §4.2.1): the window keeps its
/// rows alive only to batch, so it stays small — still 64× fewer kernel crossings. A storage-scan
/// window decodes each refill into its spent rows, so it allocates no rows in steady state.
pub(crate) const READ_AHEAD_ROWS: usize = 64;

/// One eligible call node's prefetched outcomes over the site's current chunk.
struct ComputedArg {
    arg: usize,
    ty: ScalarType,
    program: RefCell<exec_scan::IntegerProgram>,
}

struct Slot {
    /// The call node's identity (its address in the plan the site evaluates) — compared, never
    /// dereferenced. A node outside this site's expression list (a subquery's) never matches.
    node: usize,
    /// The function's registry id and a copy of its (trivially evaluable) argument nodes, so a
    /// prefetch can evaluate them without reaching back into the plan.
    id: usize,
    /// The function's entry when it is a database's definition (`RExpr::HostFunc`'s `def`).
    def: Option<std::sync::Arc<crate::extension::HostFunction>>,
    args: Vec<RExpr>,
    // Bound only at a projected input site. These replace the indicated
    // argument leaves with checked, selected integer expression results.
    computed: Vec<ComputedArg>,
    argument_cost: i64,
    /// The call node's NULL handling and input collation (extensibility.md §4.2.4).
    strict: bool,
    coll: Option<HostInputColl>,
    /// The call's types, VARIADIC-keyword flag and prepared state (extensibility.md §4.2.8), as
    /// its kernel's context reads them; `None` for a concrete call with none of its own.
    info: Option<HostCallInfo>,
    /// The call's argument types, to which the kernel's arguments are converted: the function's
    /// declared types, or a generic call's per-call types (extensibility.md §4.2.6).
    arg_types: Vec<SigType>,
    /// The site row index of `outcomes[0]`.
    base: Cell<usize>,
    /// How many chunk rows the prefetch settled: the whole chunk, or through the row the kernel
    /// reported failing. A row at or past `base + valid` starts a new chunk.
    valid: Cell<usize>,
    /// From a chunk position to its compacted output index. Unselected,
    /// skipped and consumed positions have no result.
    positions: RefCell<Vec<usize>>,
    /// Number of compact inputs for a direct lane invocation, including
    /// an empty gather whose output scratch may still hold older results.
    typed_rows: Cell<Option<usize>>,
    /// Earlier call with the same ordered inputs. Only a completed
    /// packed gather in this same refill is eligible to lend its lanes.
    input_owner: Option<usize>,
    gathered: Cell<usize>,
    /// A stronger proof than input sharing. Only an unmodified call
    /// to the very same registered function can reuse a result.
    plain_call: bool,
    result_owner: Option<usize>,
    /// Until the first consuming read, a complete packed answer and
    /// its position map belong to the earlier slot, both read-only.
    borrowed: Cell<bool>,
    /// The chunk row the kernel reported failing, with its error. Taken on replay.
    error: RefCell<Option<(usize, EngineError)>>,
    /// The argument columns and result storage handed to the kernel, reused from chunk to chunk
    /// (emptied after each call, so they keep only their capacity).
    cols: RefCell<Vec<Vec<Value>>>,
    /// The chunk position of each compacted row, shared by both gathers.
    members: RefCell<Vec<usize>>,
    out: RefCell<Vec<Value>>,
    /// A lane kernel's argument and output lanes, reused from chunk to chunk as `cols` is.
    lanes: RefCell<crate::extension::LaneScratch>,
    /// Per chunk row: its size-scaled argument charge (`HostFunction::size_charge`), measured when
    /// the function declares one, so replay charges it without re-evaluating the arguments.
    sizes: RefCell<Vec<i64>>,
    /// Set once a prefetch's kernel used its context in a way that must happen at replay's point (a
    /// charge, a reservation, a failure — extensibility.md §4.2.4 "Speculation"): the chunk is
    /// discarded and every later row of the site calls the kernel batch-of-one.
    disabled: Cell<bool>,
}

/// The prefetched host-function outcomes of one evaluation site (extensibility.md §4.2.1).
pub(crate) struct HostBatch {
    /// The site's current row index, set by [`HostBatch::set_row`] before each row's evaluation.
    row: Cell<usize>,
    slots: Vec<Slot>,
}

impl Slot {
    fn offset(&self, row: usize) -> Option<usize> {
        let i = row.checked_sub(self.base.get())?;
        (i < self.valid.get() && !self.disabled.get()).then_some(i)
    }

    #[inline]
    fn value(&self, hf: &crate::extension::HostFunction, j: usize) -> Result<Value> {
        if self.typed_rows.get().is_some() {
            hf.lane_result(&mut self.lanes.borrow_mut(), j)
        } else {
            Ok(std::mem::replace(
                &mut self.out.borrow_mut()[j],
                Value::Null,
            ))
        }
    }

    // The grouped and mixed folds still probe once per selected input.
    // Keep the carrier and its optional consuming closure in the caller.
    #[inline(always)]
    fn probe_scalar<T>(
        &self,
        hf: &crate::extension::HostFunction,
        i: usize,
        probe: impl FnOnce(crate::extension::LaneScalar) -> Option<T>,
    ) -> Option<T> {
        if self.typed_rows.get().is_none() {
            return None;
        }
        let mut positions = self.positions.borrow_mut();
        let j = positions[i];
        if j == usize::MAX {
            return None;
        }
        let value = self.lanes.borrow().scalar(hf.lane.as_ref().unwrap(), j)?;
        let hit = probe(value)?;
        positions[i] = usize::MAX;
        #[cfg(test)]
        FOLDED_ROWS.set(FOLDED_ROWS.get() + 1);
        Some(hit)
    }

    /// Charge a prefetched call at its expression position.
    #[inline]
    fn settle(
        &self,
        hf: &crate::extension::HostFunction,
        i: usize,
        meter: &mut Meter,
    ) -> Result<()> {
        meter.charge_checkpoint(hf.cost)?;
        meter.charge(self.argument_cost);
        let size = if hf.per_byte > 0 {
            self.sizes.borrow().get(i).copied().unwrap_or(0)
        } else {
            0
        };
        super::eval::settle_prefetch(hf, self.info.as_ref(), size, meter)
    }
}

/// Whether `e` is free and cannot raise, so a prefetch may evaluate it without a meter: a column or
/// outer-column reference, a parameter, or a scalar constant.
fn trivially_evaluable(e: &RExpr) -> bool {
    matches!(
        e,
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
            | RExpr::ConstJsonb(_)
            | RExpr::ConstJsonPath(_)
            | RExpr::ConstTimestamp(_)
            | RExpr::ConstTimestamptz(_)
            | RExpr::ConstDate(_)
            | RExpr::ConstInterval(_)
            | RExpr::ConstNull
    )
}

/// A copy of a trivially evaluable node (`RExpr` is not `Clone`; these leaves are).
fn clone_trivial(e: &RExpr) -> RExpr {
    match e {
        RExpr::Column(i) => RExpr::Column(*i),
        RExpr::OuterColumn { level, index } => RExpr::OuterColumn {
            level: *level,
            index: *index,
        },
        RExpr::Param(i) => RExpr::Param(*i),
        RExpr::ConstInt(v, ty) => RExpr::ConstInt(*v, *ty),
        RExpr::ConstBool(v) => RExpr::ConstBool(*v),
        RExpr::ConstText(v) => RExpr::ConstText(v.clone()),
        RExpr::ConstBpchar(v) => RExpr::ConstBpchar(v.clone()),
        RExpr::ConstEnum(v) => RExpr::ConstEnum(v.clone()),
        RExpr::ConstDecimal(v) => RExpr::ConstDecimal(v.clone()),
        RExpr::ConstFloat32(v) => RExpr::ConstFloat32(*v),
        RExpr::ConstFloat64(v) => RExpr::ConstFloat64(*v),
        // A host constant (the preloaded uuid's among them — host-types.md §2.2).
        RExpr::ConstHost(v) => RExpr::ConstHost(v.clone()),
        RExpr::ConstJson(v) => RExpr::ConstJson(v.clone()),
        RExpr::ConstJsonb(v) => RExpr::ConstJsonb(v.clone()),
        RExpr::ConstJsonPath(v) => RExpr::ConstJsonPath(v.clone()),
        RExpr::ConstTimestamp(v) => RExpr::ConstTimestamp(*v),
        RExpr::ConstTimestamptz(v) => RExpr::ConstTimestamptz(*v),
        RExpr::ConstDate(v) => RExpr::ConstDate(*v),
        RExpr::ConstInterval(v) => RExpr::ConstInterval(*v),
        RExpr::ConstNull => RExpr::ConstNull,
        _ => unreachable!("only trivially evaluable arguments are copied"),
    }
}

/// Whether a column argument's stored value is still unfetched (a deferred large value,
/// large-values.md §14): resolving it is engine I/O that can raise, so the prefetch leaves that row
/// to replay (extensibility.md §4.2.1 rule 2).
fn unfetched(a: &RExpr, row: &[Value], env: &EvalEnv) -> bool {
    match a {
        RExpr::Column(i) => matches!(row[*i], Value::Unfetched(_)),
        RExpr::OuterColumn { level, index } => {
            matches!(
                env.outer[env.outer.len() - level][*index],
                Value::Unfetched(_)
            )
        }
        _ => false,
    }
}

/// Collect the eligible call nodes reachable from `e` (extensibility.md §4.2.1): a batch- or
/// lane-kernel, non-`volatile` host call with at least one argument. Its inputs
/// must be trivial or supplied by checked column programs. It is reached
/// only through nodes that evaluate every operand (a cast, unary minus, NOT, IS [NOT] NULL,
/// arithmetic, comparison).
fn collect(
    e: &RExpr,
    ext: &crate::extension::ExtensionRegistry,
    out: &mut Vec<Slot>,
    projected: Option<(&[ColType], &[Value])>,
) {
    match e {
        RExpr::HostFunc {
            id,
            args,
            op,
            cast,
            call_sigs,
            strict,
            coll,
            generic,
            info,
            def,
            ..
        } => {
            // The projected gather reads word slots. Payload arguments
            // (including text and fixed bytes) need the packed leaf
            // gather or ordinary values. They are not missing words.
            if let Some((types,_)) = projected && args.iter().any(|a| {
                matches!(a,RExpr::Column(c) if types.get(*c).and_then(pipeline::word_carrier).is_none())
            }) {return;}
            let hf = e.host_entry(ext);
            // A zero-argument call is never prefetched: its kernel receives no columns, so it could
            // not learn the batch's row count. A call whose prepare failed fails at its first call,
            // which replay reaches.
            let prepare_failed = info
                .as_ref()
                .and_then(|i| i.prep.as_ref())
                .is_some_and(|p| p.err.is_some());
            if hf.batchable()
                && !args.is_empty()
                && !prepare_failed
                && (args.iter().all(trivially_evaluable)
                    || projected.is_some() && hf.lane.is_some())
            {
                let mut computed = Vec::new();
                let mut argument_cost = 0i64;
                for (arg, e) in args.iter().enumerate() {
                    if trivially_evaluable(e) {
                        continue;
                    }
                    let ty = match e {
                        RExpr::Arith { result, .. } | RExpr::Neg { result, .. } => *result,
                        RExpr::Cast { target, .. } => *target,
                        _ => return,
                    };
                    let (types, params) = projected.unwrap();
                    let Some(program) = exec_scan::IntegerProgram::computed(e, types, params)
                    else {
                        return;
                    };
                    let Some(units) = argument_cost.checked_add(program.bound) else {
                        return;
                    };
                    argument_cost = units;
                    computed.push(ComputedArg {
                        arg,
                        ty,
                        program: RefCell::new(program),
                    });
                }
                out.push(Slot {
                    node: e as *const RExpr as usize,
                    id: *id,
                    def: def.clone(),
                    args: args
                        .iter()
                        .map(|e| {
                            if trivially_evaluable(e) {
                                clone_trivial(e)
                            } else {
                                RExpr::ConstNull
                            }
                        })
                        .collect(),
                    computed,
                    argument_cost,
                    strict: *strict,
                    coll: coll.as_deref().cloned(),
                    info: info.as_deref().cloned(),
                    arg_types: generic
                        .as_deref()
                        .map_or_else(|| hf.arg_types.clone(), |g| g.args.clone()),
                    base: Cell::new(0),
                    valid: Cell::new(0),
                    positions: RefCell::new(Vec::new()),
                    typed_rows: Cell::new(None),
                    input_owner: None,
                    gathered: Cell::new(0),
                    plain_call: !*cast
                        && op.is_none()
                        && generic.is_none()
                        && call_sigs.is_none()
                        && info.is_none(),
                    result_owner: None,
                    borrowed: Cell::new(false),
                    error: RefCell::new(None),
                    cols: RefCell::new(args.iter().map(|_| Vec::new()).collect()),
                    members: RefCell::new(Vec::new()),
                    out: RefCell::new(Vec::new()),
                    lanes: RefCell::new(crate::extension::LaneScratch::new()),
                    sizes: RefCell::new(Vec::new()),
                    disabled: Cell::new(false),
                });
            }
        }
        RExpr::Cast { inner, .. } => collect(inner, ext, out, projected),
        RExpr::Neg { operand, .. } | RExpr::IsNull { operand, .. } => {
            collect(operand, ext, out, projected)
        }
        RExpr::Not(operand, _) => collect(operand, ext, out, projected),
        RExpr::Arith { lhs, rhs, .. } | RExpr::Compare { lhs, rhs, .. } => {
            collect(lhs, ext, out, projected);
            collect(rhs, ext, out, projected);
        }
        _ => {}
    }
}

// Preserve argument order, source identity and literal representation.
// In particular the bits of two zero or NaN literals can be different.
#[derive(PartialEq, Eq, Hash)]
enum Input<'a> {
    Column(usize),
    Param(usize),
    Integer(i64, Option<ScalarType>),
    Single(u32),
    Double(u64),
    Bool(bool),
    Text(&'a str),
    Null,
}

impl<'a> Input<'a> {
    fn bind(arg: &'a RExpr) -> Option<Self> {
        Some(match arg {
            RExpr::Column(i) => Self::Column(*i),
            RExpr::Param(i) => Self::Param(*i),
            RExpr::ConstInt(n, ty) => Self::Integer(*n, *ty),
            RExpr::ConstFloat32(x) => Self::Single(x.to_bits()),
            RExpr::ConstFloat64(x) => Self::Double(x.to_bits()),
            RExpr::ConstBool(b) => Self::Bool(*b),
            RExpr::ConstText(s) => Self::Text(s),
            RExpr::ConstNull => Self::Null,
            _ => return None,
        })
    }
}

impl HostBatch {
    pub(crate) fn for_fold(plan: &SelectPlan, env: &EvalEnv) -> Option<Self> {
        Self::bind_fold(plan, env, None)
    }

    pub(super) fn bind_fold(
        plan: &SelectPlan,
        env: &EvalEnv,
        types: Option<&[ColType]>,
    ) -> Option<Self> {
        let registry = env.exec.host_registry();
        // A filtered operand owns a separate selection and batch. Its
        // slots cannot borrow arguments or answers from another mask.
        let mut batch = Self::bind_exprs(
            plan.group_exprs.iter().chain(
                plan.agg_specs
                    .iter()
                    .filter(|s| s.filter.is_none())
                    .filter_map(|s| s.operand.as_ref()),
            ),
            registry,
            types.map(|t| (t, env.params)),
        )?;
        if batch.slots.len() > 1 {
            // Bind once, even for nonadjacent occurrences. Equal size
            // rates permit reuse of the input sizes, never their debit.
            let mut owners = std::collections::HashMap::new();
            let mut results = std::collections::HashMap::new();
            for (i, slot) in batch.slots.iter_mut().enumerate() {
                let hf = slot
                    .def
                    .as_deref()
                    .unwrap_or_else(|| registry.function(slot.id));
                if !slot.computed.is_empty() {
                    continue;
                }
                let Some(sig) = &hf.lane else { continue };
                let Some(args) = slot
                    .args
                    .iter()
                    .map(Input::bind)
                    .collect::<Option<Vec<_>>>()
                else {
                    continue;
                };
                let key = (args, &slot.arg_types, &sig.args, slot.strict, hf.per_byte);
                let first = *owners.entry(key).or_insert(i);
                if first != i {
                    slot.input_owner = Some(first);
                }
                // Lane registrations have concrete signatures. The
                // bound entry fixes the result type and the input key
                // above fixes the argument types, order and strictness.
                // Exclude call-specific bindings and dynamic prices.
                if slot.plain_call
                    && hf.volatility == crate::Volatility::Immutable
                    && hf.prepare.is_none()
                    && hf.per_byte == 0
                    && sig.reusable_float()
                {
                    let key = (first, slot.id, std::ptr::from_ref(hf), &slot.coll);
                    let owner = *results.entry(key).or_insert(i);
                    if owner != i {
                        slot.result_owner = Some(owner);
                    }
                }
            }
        }
        Some(batch)
    }

    /// The batch for a site that evaluates every expression of `exprs` once per row, or `None` when
    /// no call in them is eligible (§4.2.1).
    pub(crate) fn for_exprs(
        exprs: &[RExpr],
        ext: &crate::extension::ExtensionRegistry,
    ) -> Option<Self> {
        HostBatch::for_expr_iter(exprs.iter(), ext)
    }

    /// [`for_exprs`](Self::for_exprs) over expressions held apart (assignment sources, aggregate
    /// operands).
    pub(crate) fn for_expr_iter<'e>(
        exprs: impl Iterator<Item = &'e RExpr>,
        ext: &crate::extension::ExtensionRegistry,
    ) -> Option<Self> {
        Self::bind_exprs(exprs, ext, None)
    }

    pub(super) fn bind_exprs<'e>(
        exprs: impl Iterator<Item = &'e RExpr>,
        ext: &crate::extension::ExtensionRegistry,
        projected: Option<(&[ColType], &[Value])>,
    ) -> Option<Self> {
        let mut slots = Vec::new();
        for e in exprs {
            collect(e, ext, &mut slots, projected);
        }
        (!slots.is_empty()).then(|| HostBatch {
            row: Cell::new(0),
            slots,
        })
    }

    /// Make row `i` of the site current. When a slot's chunk does not settle it, prefetch a new chunk
    /// starting at `i` over `rows[i..end]` (at most [`HOST_BATCH_ROWS`] rows, further capped by the
    /// meter's headroom).
    pub(crate) fn set_row(&self, i: usize, rows: &[Row], end: usize, env: &EvalEnv, meter: &Meter) {
        self.set_row_with(i, end, &|k| &rows[k], env, meter);
    }

    /// [`set_row`](Self::set_row) over rows the site holds in another shape: `row_at(k)` is site row
    /// `k`, read only for `k` in `i..end` and only during this call.
    pub(crate) fn set_row_with<'r>(
        &self,
        i: usize,
        end: usize,
        row_at: &dyn Fn(usize) -> &'r [Value],
        env: &EvalEnv,
        meter: &Meter,
    ) {
        self.set_source_row(i, end, BatchSource::Held(row_at), env, meter, false);
    }

    /// Use scan-wide ordinals so a new leaf cannot hit a previous leaf's
    /// slots. The range ends at the leaf or the next aggregate checkpoint.
    pub(crate) fn set_leaf_row(
        &self,
        visited: usize,
        node: &crate::pmap::Node,
        range: std::ops::Range<usize>,
        selected: Option<&[bool]>,
        env: &EvalEnv,
        meter: &Meter,
        read_only: bool,
    ) {
        self.set_source_row(
            visited,
            visited + range.len(),
            BatchSource::Leaf(
                node,
                range.start,
                &Selection {
                    keep: selected,
                    mask: OnceCell::new(),
                },
            ),
            env,
            meter,
            read_only,
        );
    }

    pub(super) fn set_projected(
        &self,
        cols: pipeline::BoundColumns<'_>,
        selected: Option<&[bool]>,
        env: &EvalEnv,
        meter: &Meter,
    ) -> bool {
        let n = cols.rows.len();
        self.set_source_row(
            0,
            n,
            BatchSource::Projected(cols, selected),
            env,
            meter,
            false,
        );
        self.covers_window(0, n)
    }

    /// No slot can require another prefetch before the window ends.
    /// Strict NULLs and suppressed arguments are checked at consumption.
    pub(super) fn covers_window(&self, start: usize, len: usize) -> bool {
        self.slots.iter().all(|slot| {
            slot.offset(start)
                .is_some_and(|at| slot.valid.get() - at >= len)
        })
    }

    pub(super) fn advance(&self, row: usize) {
        self.row.set(row);
    }

    fn set_source_row(
        &self,
        i: usize,
        end: usize,
        source: BatchSource,
        env: &EvalEnv,
        meter: &Meter,
        read_only: bool,
    ) {
        self.row.set(i);
        for slot in &self.slots {
            // A retained outcome, even at the same ordinal, says
            // nothing about this leaf or the current selection.
            slot.gathered.set(0);
            if slot.disabled.get() {
                continue;
            }
            let base = slot.base.get();
            if i < base || i >= base + slot.valid.get() {
                prefetch(slot, &self.slots, i, source, end, env, meter);
            }
            if !read_only && slot.borrowed.get() {
                // A declined fold or a spill resumes at the same row
                // or a suffix of this window. Detach before any reader
                // can consume positions. Both slots cover exactly the
                // same range, so neither can have refilled by itself.
                let owner = &self.slots[slot.result_owner.unwrap()];
                debug_assert_eq!(slot.base.get(), owner.base.get());
                debug_assert_eq!(slot.valid.get(), owner.valid.get());
                if slot.typed_rows.get() != Some(0) {
                    #[cfg(test)]
                    DETACHED.set(DETACHED.get() + 1);
                    let hf = slot
                        .def
                        .as_deref()
                        .unwrap_or_else(|| env.exec.host_registry().function(slot.id));
                    slot.lanes.borrow_mut().copy_float_result(
                        hf.lane.as_ref().expect("floating-point result"),
                        &owner.lanes.borrow(),
                    );
                }
                slot.positions
                    .borrow_mut()
                    .clone_from(&owner.positions.borrow());
                slot.borrowed.set(false);
            }
        }
    }

    /// The batch keeping only the slots whose call `keep` accepts, judged by the call's (trivially
    /// evaluable) arguments; `None` when no slot is left.
    pub(crate) fn keep_slots(mut self, keep: impl Fn(&[RExpr]) -> bool) -> Option<Self> {
        self.slots.retain(|slot| keep(&slot.args));
        (!self.slots.is_empty()).then_some(self)
    }

    /// Forget every chunk — the site's row indexes restart (a new read-ahead window, grouping set,
    /// or row window).
    pub(crate) fn reset(&self) {
        for slot in &self.slots {
            slot.valid.set(0);
            slot.positions.borrow_mut().clear();
            slot.out.borrow_mut().clear();
            slot.error.replace(None);
        }
    }

    fn slot(&self, node: &RExpr) -> Option<&Slot> {
        let addr = node as *const RExpr as usize;
        self.slots.iter().find(|s| s.node == addr)
    }

    fn current(&self, node: &RExpr) -> Option<(&Slot, usize)> {
        let slot = self.slot(node)?;
        Some((slot, slot.offset(self.row.get())?))
    }

    /// Only the exact root call can omit filling its input columns.
    pub(crate) fn answered(&self, node: &RExpr) -> bool {
        self.current(node)
            .is_some_and(|(slot, i)| slot.positions.borrow()[i] != usize::MAX)
    }

    /// Consume a fixed scalar at its aggregate, when the lane's form
    /// proves the result would pass the usual result checks. Other
    /// consumers use `take`, including groups that have spilled.
    #[inline]
    pub(super) fn fold_lane(
        &self,
        expr: &RExpr,
        acc: &mut Acc,
        db: &Engine,
        meter: &mut Meter,
        window: &mut FoldWindow,
        si: usize,
    ) -> Result<bool> {
        if !acc.accepts_scalar() {
            return Ok(false);
        }
        let value = if let Some(pending) = &mut window.pending {
            // The window covers the current row. Both slot and function
            // are bound once, including in a multi-aggregate fold.
            let (slot, hf) = window.direct[si].expect("bound direct call");
            let i = self.row.get() - slot.base.get();
            let Some(value) = slot.probe_scalar(hf, i, Some) else {
                return Ok(false);
            };
            *pending += hf.cost;
            meter.poll()?;
            value
        } else {
            let Some(value) = self.take_scalar(expr, db, meter, Some)? else {
                return Ok(false);
            };
            value
        };
        acc.fold_scalar(value, meter, window.pending.as_mut())?;
        Ok(true)
    }

    /// Probe a scalar without committing to the shortcut. For example,
    /// an existing integer group needs only the carrier, but a new group
    /// must retain the full typed value. Only a successful probe spends
    /// the prefetched outcome and settles the host call.
    pub(super) fn take_scalar<T>(
        &self,
        expr: &RExpr,
        db: &Engine,
        meter: &mut Meter,
        probe: impl FnOnce(crate::extension::LaneScalar) -> Option<T>,
    ) -> Result<Option<T>> {
        let Some((slot, i)) = self.current(expr) else {
            return Ok(None);
        };
        let hf = expr.host_entry(db.host_registry());
        let Some(hit) = slot.probe_scalar(hf, i, probe) else {
            return Ok(None);
        };
        slot.settle(hf, i, meter)?;
        Ok(Some(hit))
    }

    /// Move a boxed result once, or materialize just the requested typed
    /// result when a key, enclosing expression or spill needs a Value.
    #[inline(always)]
    pub(crate) fn take(
        &self,
        node: &RExpr,
        hf: &crate::extension::HostFunction,
    ) -> Option<(Result<Value>, i64, i64)> {
        let (slot, i) = self.current(node)?;
        let size = || slot.sizes.borrow().get(i).copied().unwrap_or(0);
        let j = std::mem::replace(&mut slot.positions.borrow_mut()[i], usize::MAX);
        if j != usize::MAX {
            return Some((slot.value(hf, j), size(), slot.argument_cost));
        }
        let mut error = slot.error.borrow_mut();
        match &*error {
            Some((row, _)) if *row == i => error
                .take()
                .map(|(_, e)| (Err(e), size(), slot.argument_cost)),
            _ => None,
        }
    }
}

/// Prefetch one slot's chunk starting at site row `start`. The kernel
/// runs under a speculative context whose cancellation check reads `meter`; a call that uses the
/// context otherwise disables the slot (`Slot::disabled`).
fn prefetch(
    slot: &Slot,
    slots: &[Slot],
    start: usize,
    source: BatchSource,
    end: usize,
    env: &EvalEnv,
    meter: &Meter,
) {
    let headroom = meter.headroom();
    let hf = match &slot.def {
        Some(d) => d.as_ref(),
        None => env.exec.session.env.functions().function(slot.id),
    };
    let mut n = (end - start).min(HOST_BATCH_ROWS);
    // Include the fixed work of any computed arguments in the bound.
    let units = hf.cost.saturating_add(slot.argument_cost);
    if let Some(h) = headroom
        && units > 0
    {
        n = n.min((h.max(0) / units) as usize + 1);
    }
    slot.base.set(start);
    slot.valid.set(n);
    slot.error.replace(None);
    slot.borrowed.set(false);
    // Earlier slots have either filled from this exact range and
    // selection or cleared their gather marker. A complete immutable
    // result can seed another slot, including after a different
    // function borrowed the same arguments. Never copy an error,
    // an abandoned invocation or stale scratch from an empty gather.
    if let Some(id) = slot.result_owner {
        let s = &slots[id];
        if n != 0
            && s.gathered.get() == n
            && s.valid.get() == n
            && s.error.borrow().is_none()
            && meter.poll().is_ok()
        {
            slot.typed_rows.set(s.typed_rows.get());
            slot.borrowed.set(true);
            return;
        }
    }
    // Different declared costs can cap otherwise identical refills at
    // different lengths. The full input remains valid even if the
    // owner's kernel answered only a prefix.
    let shared = slot
        .input_owner
        .map(|j| &slots[j])
        .filter(|s| n != 0 && s.gathered.get() == n);
    let direct = if let Some(s) = shared {
        if hf.per_byte > 0 {
            slot.sizes.borrow_mut().clone_from(&s.sizes.borrow());
        }
        true
    } else {
        let mut members = slot.members.borrow_mut();
        // The boxed gather builds its own position list in source
        // order. Skip the lane selection entirely for boxed kernels.
        let packed = hf.lane.is_some()
            && match source {
                BatchSource::Leaf(node, first, selected) => {
                    node.packed.as_ref().is_some_and(|leaf| {
                        selected.gather(slot, leaf, first, n, &mut members);
                        gather_lanes(slot, hf, source, n, env, &mut members).is_some()
                    })
                }
                BatchSource::Projected(cols, keep) => {
                    members.clear();
                    members.extend((0..n).filter(|&i| {
                        keep.is_none_or(|bits| bits[i]) && (!slot.strict || slot.args.iter().all(|arg| {
                            !matches!(arg, RExpr::Column(c) if cols.get(*c, i).is_none())
                        }))
                    }));
                    gather_lanes(slot, hf, source, n, env, &mut members).is_some()
                }
                BatchSource::Held(_) => false,
            };
        if !packed {
            if matches!(source, BatchSource::Projected(..)) {
                // A projected fold already has an ordered evaluator.
                // Leave this slot unanswered when a bound argument fails.
                slot.valid.set(0);
                return;
            }
            gather_values(slot, source, start, n, env, hf.per_byte, &mut members);
        }
        packed
    };
    if direct {
        slot.gathered.set(n);
    }
    let members = shared.unwrap_or(slot).members.borrow();
    slot.typed_rows.set(direct.then_some(members.len()));
    let mut positions = slot.positions.borrow_mut();
    let mut out = slot.out.borrow_mut();
    out.clear();
    if members.is_empty() {
        positions.clear();
        positions.resize(n, usize::MAX);
        return;
    }
    let call = HostCallView::of(hf, slot.info.as_ref());
    let mut ctx = HostContext::speculative(
        hf,
        env.exec,
        Some(env.rng),
        Some(meter),
        slot.coll.as_ref(),
        call,
    );
    let (answered, error) = if direct {
        #[cfg(test)]
        PACKED_ROWS.set(PACKED_ROWS.get() + members.len());
        let borrowed = shared.map(|s| s.lanes.borrow());
        #[cfg(test)]
        if borrowed.is_some() {
            SHARED_ROWS.set(SHARED_ROWS.get() + members.len());
        }
        hf.invoke_lanes(
            &mut ctx,
            members.len(),
            &mut slot.lanes.borrow_mut(),
            borrowed.as_deref(),
        )
    } else {
        let mut cols = slot.cols.borrow_mut();
        let error = hf.call_batch_into(
            &mut ctx,
            &cols,
            members.len(),
            &mut out,
            &mut slot.lanes.borrow_mut(),
            &slot.arg_types,
        );
        for col in cols.iter_mut() {
            col.clear();
        }
        (out.len(), error)
    };
    if ctx.abandoned() {
        // The kernel charged, reserved or failed through its context: those must happen at
        // replay's point, so the chunk is dropped and the site calls the kernel row by row.
        out.clear();
        slot.disabled.set(true);
        slot.valid.set(0);
        return;
    }
    if let Some(s) = shared
        && error.is_none()
        && s.valid.get() == n
        && s.error.borrow().is_none()
    {
        // Both callbacks answered all compact positions. Each consumer
        // still removes entries independently during ordered evaluation.
        positions.clone_from(&s.positions.borrow());
    } else {
        positions.clear();
        positions.resize(n, usize::MAX);
        for (j, &k) in members[..answered].iter().enumerate() {
            positions[k] = j;
        }
    }
    if let Some(e) = error {
        // The chunk settles through the failing row; a later row starts a new chunk.
        let failed = members[answered];
        slot.error.replace(Some((failed, e)));
        slot.valid.set(failed + 1);
    }
}

/// Try the entire window before invoking host code. If any column needs
/// ordinary decoding, the value gather replaces the partial selection and
/// charges, skipping deferred or failed rows exactly as on a held source.
fn gather_lanes(
    slot: &Slot,
    hf: &crate::extension::HostFunction,
    source: BatchSource,
    n: usize,
    env: &EvalEnv,
    members: &mut Vec<usize>,
) -> Option<()> {
    let sig = hf.lane.as_ref()?;
    let mut sizes = slot.sizes.borrow_mut();
    sizes.clear();
    if hf.per_byte > 0 {
        sizes.resize(n, 0);
    }
    // Check all selected argument expressions before strict NULL
    // compaction. On an arithmetic fault no invocation was submitted,
    // and the ordinary suffix evaluator will reach the first error.
    let mut positions = [0u8; HOST_BATCH_ROWS];
    if !slot.computed.is_empty() {
        let BatchSource::Projected(input, keep) = source else {
            return None;
        };
        if let Some(keep) = keep {
            let mut selected = 0;
            for (j, &yes) in keep.iter().enumerate() {
                positions[j] = selected;
                selected = selected.wrapping_add(u8::from(yes));
            }
        } else {
            positions = std::array::from_fn(|i| i as u8);
        }
        for arg in &slot.computed {
            let mut program = arg.program.borrow_mut();
            program.prepare_projected(input, keep, None).ok()?;
            if slot.strict {
                members.retain(|&i| program.read(0, positions[i] as usize, &mut 0).is_some());
            }
        }
    }
    let mut lanes = slot.lanes.borrow_mut();
    for (j, ((lane, form), arg)) in lanes.inputs(sig).zip(&slot.args).enumerate() {
        if let Some(c) = slot.computed.iter().find(|c| c.arg == j) {
            let program = c.program.borrow();
            lane.fill_words(
                form,
                c.ty,
                members
                    .iter()
                    .map(|&i| program.read(0, positions[i] as usize, &mut 0)),
            )?;
        } else if let RExpr::Column(c) = arg {
            match source {
                BatchSource::Leaf(node, first, _) => lane.fill_packed(
                    form,
                    node.packed.as_ref()?,
                    *c,
                    first..first + n,
                    members,
                    slot.strict,
                )?,
                BatchSource::Projected(cols, _) => lane.fill_words(
                    form,
                    cols.types[*c].scalar(),
                    members.iter().map(|&i| cols.get(*c, i)),
                )?,
                BatchSource::Held(_) => unreachable!(),
            }
        } else {
            // All other trivial arguments are invariant over this window.
            if unfetched(arg, &[], env) {
                return None;
            }
            let value = arg.eval(&[], env, &mut Meter::with_limit(0)).ok()?;
            if slot.strict && matches!(value, Value::Null) {
                members.clear();
                return Some(());
            }
            lane.fill(form, std::iter::repeat_n(&value, members.len()));
        }
        if hf.per_byte > 0 {
            lane.add_sizes(form, members, &mut sizes, hf.per_byte);
        }
    }
    Some(())
}

fn gather_values(
    slot: &Slot,
    source: BatchSource,
    start: usize,
    n: usize,
    env: &EvalEnv,
    rate: i64,
    members: &mut Vec<usize>,
) {
    // Gather the argument columns over the chunk rows whose arguments are all fetched, and non-NULL
    // for a strict call, evaluating straight into the columns (a rejected row's partial values are
    // truncated away); `members` maps each batch row back to its chunk row.
    let mut cols = slot.cols.borrow_mut();
    members.clear();
    let mut sizes = slot.sizes.borrow_mut();
    sizes.clear();
    if rate > 0 {
        sizes.resize(n, 0);
    }
    let mut scratch = Meter::with_limit(0);
    'rows: for k in 0..n {
        let row = match source {
            BatchSource::Held(at) => at(start + k),
            BatchSource::Leaf(_, _, selected) if selected.keep.is_some_and(|bits| !bits[k]) => {
                continue;
            }
            BatchSource::Leaf(..) => &[],
            BatchSource::Projected(..) => unreachable!(),
        };
        let len = members.len();
        for (j, a) in slot.args.iter().enumerate() {
            // A plain inline span is already resident. A read requiring
            // decompression or overflow pages, or a failed decode, waits
            // until ordinary evaluation reaches the surviving row.
            let v = match (source, a) {
                (BatchSource::Leaf(node, first, _), RExpr::Column(c)) => {
                    match node.col_at(first + k, *c) {
                        Ok(Value::Unfetched(u)) if !u.is_large_form() => {
                            crate::format::resolve_unfetched_self(&u).ok()
                        }
                        Ok(Value::Unfetched(_)) | Err(_) => None,
                        Ok(v) => Some(v),
                    }
                }
                _ if unfetched(a, row, env) => None,
                _ => a.eval(row, env, &mut scratch).ok(),
            };
            match v {
                Some(v) if !(slot.strict && matches!(v, Value::Null)) => cols[j].push(v),
                _ => {
                    for col in &mut cols[..j] {
                        col.truncate(len);
                    }
                    continue 'rows;
                }
            }
        }
        if rate > 0 {
            let bytes = cols.iter().fold(0i64, |acc, col| {
                acc.saturating_add(crate::memsize::payload_bytes(&col[len]))
            });
            sizes[k] = rate.saturating_mul(bytes);
        }
        members.push(k);
    }
}

/// An in-hand site's window of evaluation rows built from rows it holds in another shape
/// (extensibility.md §4.2.1): RETURNING's `[base | other]` rows, MERGE's source rows placed in the
/// `[target | source]` layout. Its batch prefetches from the window, which is rebuilt (and the batch
/// reset) whenever the site's row leaves it. Owned by one site; never shared.
pub(crate) struct RowWindow {
    /// The site row index of `rows[0]`.
    base: usize,
    rows: Vec<Row>,
}

impl RowWindow {
    pub(crate) fn new() -> Self {
        RowWindow {
            base: 0,
            rows: Vec::new(),
        }
    }

    /// Make site row `i` (of `n`) current for `batch`, rebuilding the window from `i` (at most
    /// [`HOST_BATCH_ROWS`] rows, each made by `build`) when `i` is outside it, and prefetching as
    /// needed. Returns the window's row `i`.
    pub(crate) fn set_row(
        &mut self,
        batch: &HostBatch,
        i: usize,
        n: usize,
        build: impl Fn(usize) -> Row,
        env: &EvalEnv,
        meter: &Meter,
    ) -> &Row {
        if i < self.base || i >= self.base + self.rows.len() {
            self.base = i;
            self.rows.clear();
            self.rows.extend((i..n.min(i + HOST_BATCH_ROWS)).map(build));
            batch.reset();
        }
        batch.set_row(i - self.base, &self.rows, self.rows.len(), env, meter);
        &self.rows[i - self.base]
    }
}

/// The prefetch of one registered cast's function over a run of values in hand — a per-value cast
/// loop (extensibility.md §4.2.1): the loop replays its per-value charge, guard and result check
/// unchanged and takes each value's kernel outcome from the run's current chunk. A single-row kernel
/// or a volatile function is never prefetched: each value is then a batch-of-one call, as is every
/// value after a prefetch whose kernel used its context (extensibility.md §4.2.4 "Speculation").
/// Owned by one loop; never shared.
pub(crate) struct HostValueRun<'r> {
    exec: &'r Engine,
    registry: &'r crate::extension::ExtensionRegistry,
    id: usize,
    batchable: bool,
    /// The chunk's first value, and how many values it settled (all of them, or through the value
    /// the kernel reported failing).
    base: usize,
    valid: usize,
    /// Each chunk value's batch row, `None` for a NULL value.
    member: Vec<Option<usize>>,
    /// The argument column and the kernel's results (taken on replay), reused from chunk to chunk.
    col: Vec<Vec<Value>>,
    out: Vec<Value>,
    /// A lane kernel's argument and output lanes, reused from chunk to chunk as `col` is.
    lanes: crate::extension::LaneScratch,
    /// The error of batch row `out.len()`, when the kernel reported one.
    error: Option<EngineError>,
}

impl<'r> HostValueRun<'r> {
    /// A run of host function `id` (a registered cast's), whose kernels' contexts read the session
    /// of `exec`.
    pub(crate) fn new(exec: &'r Engine, id: usize) -> Self {
        let registry = exec.host_registry();
        HostValueRun {
            exec,
            registry,
            id,
            batchable: registry.function(id).batchable(),
            base: 0,
            valid: 0,
            member: Vec::new(),
            col: vec![Vec::new()],
            out: Vec::new(),
            lanes: crate::extension::LaneScratch::new(),
            error: None,
        }
    }

    /// A batch-of-one call of the function for value `v` under a context on `meter`, its result
    /// checked.
    fn call_one(&self, v: Value, meter: &mut Meter) -> Result<Value> {
        let hf = self.registry.function(self.id);
        if hf.ekernel.is_some() {
            return self.call_engine_kernel(v);
        }
        let mut one = [v];
        let call = HostCallView::of(hf, None);
        let mut ctx = HostContext::for_func(hf, Some(self.exec), None, Some(meter), None, call);
        let out = hf.call_one(&mut ctx, &mut one, &hf.arg_types)?;
        self.registry.checked_result(self.id, out)
    }

    /// The function's engine kernel over value `v` (a cast's function naming an engine kernel, or
    /// one computed directly by a kernel, builtin-registration.md §3.5 item 3): its built-in arm,
    /// on a scratch meter, since the loop has charged the function's cost (the kernel's).
    #[inline(never)]
    fn call_engine_kernel(&self, v: Value) -> Result<Value> {
        let hf = self.registry.function(self.id);
        let host_result = if hf.result.is_host() {
            self.registry.sig_entry(&hf.result)
        } else {
            None
        };
        let mut scratch = self.exec.session.scratch_meter();
        crate::executor::engine_kernel_values(
            hf,
            self.id,
            host_result,
            vec![v],
            self.exec.session.env.property(),
            &mut scratch,
        )
    }

    /// The function's checked result for value `k` (`v`, non-NULL, moved out of the run by the
    /// loop) of a run of `n` values, where `at(j)` reads value `j` (`j > k`; a NULL is skipped). The
    /// loop passes its meter, whose headroom caps a chunk at the values it could pay the declared
    /// cost for, plus the one that trips it, when `capped` is set; the kernel's context charges it
    /// either way.
    pub(crate) fn call(
        &mut self,
        k: usize,
        n: usize,
        v: Value,
        at: impl Fn(usize) -> Value,
        meter: &mut Meter,
        capped: bool,
    ) -> Result<Value> {
        if !self.batchable {
            return self.call_one(v, meter);
        }
        let mut v = Some(v);
        if k < self.base || k >= self.base + self.valid {
            let first = v.take().expect("not yet moved");
            if let Some(first) = self.prefetch(k, n, first, &at, meter, capped) {
                // The prefetch was abandoned: this value and every later one is a batch-of-one
                // call.
                return self.call_one(first, meter);
            }
        }
        match self.member[k - self.base] {
            Some(m) if m < self.out.len() => {
                let out = std::mem::replace(&mut self.out[m], Value::Null);
                self.registry.checked_result(self.id, out)
            }
            Some(m) if m == self.out.len() && self.error.is_some() => {
                Err(self.error.take().expect("checked above"))
            }
            // Unreachable for a non-NULL value inside the settled chunk (a chunk prefetched at `k`
            // always answers it); answer it alone to be safe.
            _ => self.call_one(v.unwrap_or_else(|| at(k)), meter),
        }
    }

    /// Call the kernel once over the non-NULL values of the chunk starting at value `start` (`v`),
    /// under a speculative context. A call that uses the context abandons the prefetch instead: the
    /// run is then no longer batchable, and `v` is handed back for its own call.
    fn prefetch(
        &mut self,
        start: usize,
        n: usize,
        v: Value,
        at: &impl Fn(usize) -> Value,
        meter: &Meter,
        capped: bool,
    ) -> Option<Value> {
        let hf = self.registry.function(self.id);
        let mut size = (n - start).min(HOST_BATCH_ROWS);
        if capped
            && let Some(h) = meter.headroom()
            && hf.cost > 0
        {
            size = size.min((h.max(0) / hf.cost) as usize + 1);
        }
        self.base = start;
        self.valid = size;
        self.error = None;
        self.out.clear();
        self.member.clear();
        let col = &mut self.col[0];
        col.clear();
        self.member.push(Some(0));
        col.push(v);
        for j in start + 1..start + size {
            let x = at(j);
            if matches!(x, Value::Null) {
                self.member.push(None);
                continue;
            }
            self.member.push(Some(col.len()));
            col.push(x);
        }
        let rows = col.len();
        let call = HostCallView::of(hf, None);
        let mut ctx = HostContext::speculative(hf, self.exec, None, Some(meter), None, call);
        self.error = hf.call_batch_into(
            &mut ctx,
            &self.col,
            rows,
            &mut self.out,
            &mut self.lanes,
            &hf.arg_types,
        );
        if ctx.abandoned() {
            self.batchable = false;
            self.error = None;
            self.out.clear();
            self.valid = 0;
            return Some(std::mem::take(&mut self.col[0]).swap_remove(0));
        }
        self.col[0].clear();
        if self.error.is_some() {
            let failed = self.out.len();
            if let Some(k) = self.member.iter().position(|m| *m == Some(failed)) {
                self.valid = k + 1;
            }
        }
        None
    }
}

/// A pulled site's read-ahead window (extensibility.md §4.2.1 "In-hand and pulled sites"): rows read
/// ahead of replay from a source whose pull is not a metered event, plus the site's batches over
/// them. The site hands rows out one at a time with [`ReadAhead::next`] and evaluates each through its
/// unchanged per-row pipeline.
pub(crate) struct ReadAhead {
    /// The current window, in source order.
    pub(crate) rows: Vec<Row>,
    /// The window index of the next row to hand out.
    pos: usize,
    /// A source error met while filling the window — raised once every row read before it has been
    /// handed out (exactly where the batch-of-one pull would have raised it), dropped if replay
    /// stops first.
    deferred: Option<EngineError>,
    /// The source reported its end.
    ended: bool,
    /// The site's `WHERE` prefetch, if its predicate has an eligible call.
    pub(crate) filter: Option<HostBatch>,
    /// The site's projection prefetch, if a projection item has an eligible call.
    pub(crate) project: Option<HostBatch>,
}

impl ReadAhead {
    /// The window for a site evaluating `filter` (if any) and `project` per row, or `None` when
    /// neither has an eligible call — the site then pulls row by row as before.
    pub(crate) fn for_site(
        filter: Option<&RExpr>,
        project: &[RExpr],
        ext: &crate::extension::ExtensionRegistry,
    ) -> Option<Self> {
        let filter = filter.and_then(|f| HostBatch::for_exprs(std::slice::from_ref(f), ext));
        let project = HostBatch::for_exprs(project, ext);
        (filter.is_some() || project.is_some()).then(|| ReadAhead {
            rows: Vec::new(),
            pos: 0,
            deferred: None,
            ended: false,
            filter,
            project,
        })
    }

    /// Point the window at a new source (the next interval of an interval-set scan). The spent
    /// window's rows are kept, to be overwritten by the next fill.
    pub(crate) fn restart(&mut self) {
        self.pos = self.rows.len();
        self.deferred = None;
        self.ended = false;
    }

    /// The window index of the next source row, refilling the window with up to `cap()` rows from
    /// `pull` once it is spent (`cap` is asked only then); `None` at the source's end; or the deferred
    /// source error once every row read before it has been handed out. `pull` decodes the next source
    /// row into the buffer it is handed — a spent window row, so a steady-state refill allocates no
    /// rows — and reports `false` at the source's end.
    pub(crate) fn next(
        &mut self,
        cap: impl FnOnce() -> usize,
        mut pull: impl FnMut(&mut Row) -> Result<bool>,
    ) -> Result<Option<usize>> {
        if self.pos == self.rows.len() {
            if let Some(e) = self.deferred.take() {
                return Err(e);
            }
            if self.ended {
                return Ok(None);
            }
            self.pos = 0;
            for b in [&self.filter, &self.project].into_iter().flatten() {
                b.reset();
            }
            let cap = cap().max(1);
            let mut filled = 0;
            while filled < cap {
                if filled == self.rows.len() {
                    self.rows.push(Row::new());
                }
                match pull(&mut self.rows[filled]) {
                    Ok(true) => filled += 1,
                    Ok(false) => {
                        self.ended = true;
                        break;
                    }
                    Err(e) => {
                        self.deferred = Some(e);
                        break;
                    }
                }
            }
            // Drop the rows past this fill (a short fill, or the slot a failed pull left partial) so
            // the window holds exactly the rows it hands out — no stale row pins a page block.
            self.rows.truncate(filled);
            if filled == 0 {
                return match self.deferred.take() {
                    Some(e) => Err(e),
                    None => Ok(None),
                };
            }
        }
        self.pos += 1;
        Ok(Some(self.pos - 1))
    }

    /// [`next`](Self::next) over a source that hands out owned rows (the sort / spool emitters): each
    /// pulled row replaces a spent window row.
    pub(crate) fn next_owned(
        &mut self,
        cap: impl FnOnce() -> usize,
        mut pull: impl FnMut() -> Result<Option<Row>>,
    ) -> Result<Option<usize>> {
        self.next(cap, |out| {
            Ok(match pull()? {
                Some(row) => {
                    *out = row;
                    true
                }
                None => false,
            })
        })
    }

    /// Make window row `i` current for `batch` (one of this window's), prefetching from it if needed.
    pub(crate) fn set_row(&self, batch: &HostBatch, i: usize, env: &EvalEnv, meter: &Meter) {
        batch.set_row(i, &self.rows, self.rows.len(), env, meter);
    }
}

/// The read-ahead window size (extensibility.md §4.2.1): at most [`READ_AHEAD_ROWS`]; on a metered
/// handle at most the rows the remaining budget could pay `unit` (the per-row charge replay makes
/// first) for, plus the one that trips it; and at most `remaining`, the rows the site can still emit.
pub(crate) fn read_ahead_cap(meter: &Meter, unit: i64, remaining: Option<i64>) -> usize {
    let mut n = READ_AHEAD_ROWS;
    if let Some(r) = remaining {
        n = n.min(r.max(1) as usize);
    }
    if let Some(h) = meter.headroom()
        && unit > 0
    {
        n = n.min((h.max(0) / unit) as usize + 1);
    }
    n
}

#[cfg(test)]
thread_local! {
    // The public lane ABI intentionally hides the gather used by a call.
    static PACKED_ROWS: Cell<usize> = const { Cell::new(0) };
    static SHARED_ROWS: Cell<usize> = const { Cell::new(0) };
    static FOLDED_ROWS: Cell<usize> = const { Cell::new(0) };
    pub(super) static COMPACT_ROWS: Cell<usize> = const { Cell::new(0) };
    static DETACHED: Cell<usize> = const { Cell::new(0) };
}

#[test]
fn strict_masks_respect_each_calls_range_and_positions() {
    for byte in 0..=255u8 {
        let keep: [bool; 256] =
            std::array::from_fn(|i| byte.rotate_left((i / 8) as u32) & (1 << (i % 8)) != 0);
        for len in [7, 8, 9, 63, 64, 65, 129, 191, 255, 256] {
            let selection = Selection {
                keep: Some(&keep[..len]),
                mask: OnceCell::new(),
            };
            // The first site may have less budget than the second.
            for (n, pattern) in [
                (len / 2, 0xaaaa_aaaa_aaaa_aaaa),
                (len, 0x5555_5555_5555_5555),
                (len, 0),
            ] {
                let mut members = Vec::new();
                selection.intersect(n, [pattern; 4], &mut members);
                let expected = (0..n).filter(|&i| keep[i] && pattern & (1 << (i % 64)) == 0);
                assert!(
                    members.into_iter().eq(expected),
                    "mask {byte}, window {len}, cap {n}"
                );
            }
        }
    }
}

#[test]
fn packed_lane_inputs_reach_the_kernel() {
    use crate::{Database, Environment, HostFunction, OpenOptions, Outcome, Volatility};
    let path = std::env::temp_dir().join(format!("{}-jed-leaf-lanes.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    {
        let mut db = Database::create(&path, Default::default())
            .unwrap()
            .session(Default::default())
            .unwrap();
        db.execute(
            "CREATE TABLE t (id i64 PRIMARY KEY, a i16, b f32, c bool, d text, e uuid)",
            &[],
        )
        .unwrap();
        db.execute(
            "INSERT INTO t VALUES
            (1, -32768, '-0', true, 'é', '11111111-1111-1111-1111-111111111111'),
            (2, NULL, NULL, NULL, NULL, NULL),
            (3, 32767, '1.25', false, '', '33333333-3333-3333-3333-333333333333')",
            &[],
        )
        .unwrap();
    }
    for (strict, per_byte) in [(false, 7), (true, 7), (true, 0)] {
        let f = HostFunction::lanes(
            "packed_input",
            vec!["i64", "i64", "f64", "bool", "text", "uuid", "text"],
            "i64",
            Box::new(move |ctx, a, out| {
                let ids = a[0].as_i64();
                for (i, &id) in ids.iter().enumerate() {
                    let k = (id - 1) as usize;
                    assert!(id != 2 || !strict);
                    assert_eq!(a[1].as_i64()[i], [-32768, 0, 32767][k]);
                    assert_eq!(
                        a[2].as_f64()[i].to_bits(),
                        [-0.0f64, 0.0, 1.25][k].to_bits()
                    );
                    assert_eq!(a[3].as_bool()[i], id == 1);
                    assert_eq!(a[4].row(i), ["é", "", ""][k].as_bytes());
                    assert_eq!(a[5].row(i), &[[0x11; 16], [0; 16], [0x33; 16]][k]);
                    assert_eq!(a[6].row(i), b"tag");
                    for j in 1..=5 {
                        assert_eq!(ctx.lane_nulls(j).is_some_and(|mask| mask[i]), id == 2);
                    }
                    out.as_i64()[i] = id;
                }
                Ok(())
            }),
        )
        .volatility(Volatility::Immutable)
        .strict(strict)
        .size_cost(per_byte);
        let environment = Environment::builder().register_function(f).unwrap().build();
        let mut db = Database::open_with_options(
            &path,
            OpenOptions {
                environment,
                ..Default::default()
            },
        )
        .unwrap()
        .session(Default::default())
        .unwrap();
        db.set_max_cost(crate::Limit::At(100_000)).unwrap();
        db.set_lifetime_max_cost(crate::Limit::At(200_000)).unwrap();
        arithmetic::FOLD_DEBITS.set(0);
        PACKED_ROWS.set(0);
        FOLDED_ROWS.set(0);
        let Outcome::Query { rows, .. } = db
            .query_outcome(
                "SELECT count(packed_input(id,a,b,c,d,e,$1)) FROM t",
                &[Value::Text("tag".into())],
            )
            .unwrap()
        else {
            unreachable!()
        };
        let n = if strict { 2 } else { 3 };
        assert_eq!(rows, vec![vec![Value::Int(n)]]);
        assert_eq!(PACKED_ROWS.get(), n as usize);
        assert_eq!(FOLDED_ROWS.get(), n as usize);
        // With a fixed price the strict NULL on row two ends the
        // first run. Row three can still use its prefetched result.
        assert_eq!(
            arithmetic::FOLD_DEBITS.get(),
            if per_byte == 0 { 2 } else { 0 }
        );
        // The second consumer can borrow input lanes (including the
        // f32 -> f64 conversion and NULL masks) despite a size charge.
        SHARED_ROWS.set(0);
        let Outcome::Query { rows, .. } = db
            .query_outcome(
                "SELECT count(packed_input(id,a,b,c,d,e,$1)),
                 min(packed_input(id,a,b,c,d,e,$1)) FROM t",
                &[Value::Text("tag".into())],
            )
            .unwrap()
        else {
            unreachable!()
        };
        assert_eq!(rows, vec![vec![Value::Int(n), Value::Int(1)]]);
        assert_eq!(SHARED_ROWS.get(), n as usize);
    }
    let _ = std::fs::remove_file(&path);
    let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
}

#[test]
fn packed_float_results_are_shared_only_after_success() {
    use crate::{Database, Environment, HostFunction, LaneError, OpenOptions, Volatility};
    thread_local! {
        static SUBMITTED: Cell<usize> = const { Cell::new(0) };
    }
    let path = std::env::temp_dir().join(format!("{}-jed-float-reuse.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    {
        let mut db = Database::create(&path, Default::default())
            .unwrap()
            .session(Default::default())
            .unwrap();
        db.execute(
            "CREATE TABLE t(id i32 PRIMARY KEY, k i32, a i32, b i32, c i32)",
            &[],
        )
        .unwrap();
        db.execute(
            "INSERT INTO t SELECT g,g%5,CASE WHEN g%3<>0 THEN g END,
                    CASE WHEN g%2<>0 THEN g END, CASE WHEN g%2=0 THEN g END
                    FROM generate_series(1,600) g",
            &[],
        )
        .unwrap();
    }
    let mut builder = Environment::builder();
    builder = builder
        .register_function(
            HostFunction::lanes(
                "lane_pair",
                vec!["i32", "i32"],
                "f64",
                Box::new(|_, args, out| {
                    let left = args[0].as_i32();
                    assert_eq!(left, args[1].as_i32());
                    SUBMITTED.set(SUBMITTED.get() + left.len());
                    for (dst, &id) in out.as_f64().iter_mut().zip(left) {
                        *dst = f64::from(id);
                    }
                    Ok(())
                }),
            )
            .volatility(Volatility::Immutable),
        )
        .unwrap();
    for name in [
        "wide", "narrower", "negated", "steady", "priced", "prepared", "charging", "stopped",
    ] {
        let single = name == "narrower";
        let mut f = HostFunction::lanes(
            name,
            vec!["i32"],
            if single { "f32" } else { "f64" },
            Box::new(move |ctx, args, out| {
                let ids = args[0].as_i32();
                SUBMITTED.set(SUBMITTED.get() + ids.len());
                if name == "charging" {
                    ctx.charge(2).map_err(|e| LaneError::new(0, e))?;
                }
                for (i, &id) in ids.iter().enumerate() {
                    if name == "stopped" && id == 11 {
                        return Err(LaneError::new(
                            i,
                            EngineError::new(SqlState::CostLimitExceeded, "prefix"),
                        ));
                    }
                    if single {
                        out.as_f32()[i] = id as f32;
                    } else {
                        out.as_f64()[i] = f64::from(if name == "negated" { -id } else { id });
                    }
                }
                Ok(())
            }),
        )
        .cost(7)
        .volatility(if name == "steady" {
            Volatility::Stable
        } else {
            Volatility::Immutable
        });
        f = match name {
            "priced" => f.size_cost(1),
            "prepared" => f.prepare(Box::new(|_| Ok(None))),
            _ => f,
        };
        builder = builder.register_function(f).unwrap();
    }
    let mut db = Database::open_with_options(
        &path,
        OpenOptions {
            environment: builder.build(),
            ..Default::default()
        },
    )
    .unwrap()
    .session(crate::SessionOptions {
        max_cost: crate::Limit::At(100_000),
        lifetime_max_cost: crate::Limit::At(1_000_000),
        ..Default::default()
    })
    .unwrap();
    // Over several refills, 160 strict survivors of a and 120 of b.
    // The negative function takes the same inputs but has its own
    // consumer pair. The stable control must pay exactly the same.
    for group in ["", " GROUP BY k ORDER BY k"] {
        let mut control = None;
        for (name, repeats) in [("steady", 2), ("wide", 1), ("narrower", 1)] {
            SUBMITTED.set(0);
            COMPACT_ROWS.set(0);
            DETACHED.set(0);
            let sql = format!(
                "SELECT count({name}(a)),min(negated(a)),sum({name}(b))::i64,max({name}(a))::i64,
                 max(negated(a)),count({name}(b)) FROM t WHERE k<2{group}"
            );
            let mut q = db.query(&sql, &[]).unwrap();
            let rows = q.by_ref().collect::<Result<Vec<_>>>().unwrap();
            let result = (rows, q.stats().actual_cost);
            assert_eq!(
                SUBMITTED.get(),
                repeats * (160 + 120) + 160,
                "{name} {group}"
            );
            if !group.is_empty() {
                assert_eq!(COMPACT_ROWS.get(), 4 * 160 + 2 * 120);
                assert_eq!(DETACHED.get(), 0);
            }
            if let Some(previous) = &control {
                assert_eq!(previous, &result);
            } else {
                control = Some(result);
            }
        }
    }
    // The first argument has a shared NULL pattern, while the other
    // two split the remaining survivors evenly between disjoint lanes.
    SUBMITTED.set(0);
    COMPACT_ROWS.set(0);
    DETACHED.set(0);
    let rows = db
        .query(
            "SELECT k,count(lane_pair(a,b)),count(lane_pair(a,c)),
                       sum(lane_pair(a,b)),sum(lane_pair(a,c))
                       FROM t WHERE k<2 GROUP BY k ORDER BY k",
            &[],
        )
        .unwrap()
        .collect::<Result<Vec<_>>>()
        .unwrap();
    for k in 0..2 {
        let sum = |parity| {
            (1..=600)
                .filter(|&g| g % 5 == k && g % 3 != 0 && g % 2 == parity)
                .sum::<i64>()
        };
        assert_eq!(
            rows[k as usize],
            vec![
                Value::Int(k),
                Value::Int(40),
                Value::Int(40),
                Value::Float64(sum(1) as f64),
                Value::Float64(sum(0) as f64)
            ]
        );
    }
    assert_eq!(SUBMITTED.get(), 160);
    assert_eq!(COMPACT_ROWS.get(), 320);
    assert_eq!(DETACHED.get(), 0);
    // Force a handoff inside the first checked window. The suffix
    // resumes with private positions but no additional kernel calls.
    let sql = "SELECT k,count(wide(a)),sum(wide(a)),count(wide(b)),max(wide(b))
               FROM t WHERE k<2 GROUP BY k ORDER BY k";
    let resident = db
        .query(sql, &[])
        .unwrap()
        .collect::<Result<Vec<_>>>()
        .unwrap();
    let budget = db.work_mem();
    db.set_work_mem(crate::Limit::At(64)).unwrap();
    SUBMITTED.set(0);
    COMPACT_ROWS.set(0);
    DETACHED.set(0);
    let spilled = db
        .query(sql, &[])
        .unwrap()
        .collect::<Result<Vec<_>>>()
        .unwrap();
    assert_eq!(spilled, resident);
    assert_eq!(SUBMITTED.get(), 160 + 120);
    assert!((1..(2 * (160 + 120))).contains(&COMPACT_ROWS.get()));
    assert!(DETACHED.get() > 0);
    db.set_work_mem(budget).unwrap();
    // Equal-sized masks for the same call cover different source
    // positions. No rejected argument may be submitted, even if a group
    // spills halfway through an already prefetched leaf.
    let sql = "SELECT k,count(*),sum(wide(a)) FILTER (WHERE k=0),
                      sum(wide(a)) FILTER (WHERE k=1),count(wide(a)) FILTER (WHERE k>=3)
               FROM t WHERE k<3 GROUP BY k ORDER BY k";
    let mut previous = None;
    for memory in [budget, crate::Limit::At(64)] {
        db.set_work_mem(memory).unwrap();
        SUBMITTED.set(0);
        PACKED_ROWS.set(0);
        let mut q = db.query(sql, &[]).unwrap();
        let rows = q.by_ref().collect::<Result<Vec<_>>>().unwrap();
        assert_eq!(SUBMITTED.get(), 160);
        if memory == budget {
            assert_eq!(PACKED_ROWS.get(), 160);
        } else {
            assert!(PACKED_ROWS.get() > 0);
        }
        for k in 0..3 {
            let sum = (1..=600).filter(|&i| i % 5 == k && i % 3 != 0).sum::<i64>();
            let total = Value::Float64(sum as f64);
            assert_eq!(
                rows[k as usize],
                vec![
                    Value::Int(k),
                    Value::Int(120),
                    if k == 0 { total.clone() } else { Value::Null },
                    if k == 1 { total } else { Value::Null },
                    Value::Int(0)
                ]
            );
        }
        let result = (rows, q.stats().actual_cost);
        if let Some(resident) = &previous {
            assert_eq!(resident, &result);
        } else {
            previous = Some(result);
        }
    }
    db.set_work_mem(budget).unwrap();
    // A size-scaled price or prepare hook excludes sharing. A context
    // charge abandons both speculative calls and runs both scalarly.
    for name in ["priced", "prepared", "charging"] {
        SUBMITTED.set(0);
        let sql = format!("SELECT count({name}(a)),max({name}(a)) FROM t WHERE k<2");
        let rows = db
            .query(&sql, &[])
            .unwrap()
            .collect::<Result<Vec<_>>>()
            .unwrap();
        assert_eq!(rows, vec![vec![Value::Int(160), Value::Float64(596.0)]]);
        if name == "charging" {
            assert!(SUBMITTED.get() > 320);
        } else {
            assert_eq!(SUBMITTED.get(), 320, "{name}");
        }
    }
    // A failed prefix is not a reusable answer. Both sites execute
    // independently and ordinary replay raises the first error.
    SUBMITTED.set(0);
    SHARED_ROWS.set(0);
    let Err(e) = db.query_outcome(
        "SELECT count(stopped(a)),max(stopped(a)) FROM t WHERE k<2",
        &[],
    ) else {
        panic!("expected prefix failure");
    };
    assert_eq!(e.message(), "prefix");
    assert!(SHARED_ROWS.get() >= 4);
    assert_eq!(SUBMITTED.get(), 2 * SHARED_ROWS.get());
    drop(db);
    let _ = std::fs::remove_file(&path);
    let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
}

#[test]
fn selected_rows_reach_fold_callbacks() {
    use crate::{Database, Environment, HostFunction, LaneError, OpenOptions, Outcome, Volatility};
    thread_local! {
        static SUBMITTED: Cell<usize> = const { Cell::new(0) };
        static LARGEST: Cell<usize> = const { Cell::new(0) };
        static LAST: Cell<i32> = const { Cell::new(0) };
    }
    let path = std::env::temp_dir().join(format!("{}-jed-fold-calls.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    {
        let mut db = Database::create(&path, Default::default())
            .unwrap()
            .session(Default::default())
            .unwrap();
        db.execute(
            "CREATE TABLE t(id i32 PRIMARY KEY, k i32, keep bool, v i32, z i32)",
            &[],
        )
        .unwrap();
        db.execute(
            "INSERT INTO t SELECT g, g%5, g%5<2, CASE WHEN g%3<>0 THEN g END,
              CASE WHEN g%5<2 THEN g END FROM generate_series(1,600) g",
            &[],
        )
        .unwrap();
    }
    let builder = Environment::builder();
    let builder = builder
        .register_function(
            HostFunction::lanes(
                "lane_probe",
                vec!["i32", "i32", "bool"],
                "i32",
                Box::new(|ctx, a, out| {
                    SUBMITTED.set(SUBMITTED.get() + a[0].len());
                    LARGEST.set(LARGEST.get().max(a[0].len()));
                    for (i, &id) in a[0].as_i32().iter().enumerate() {
                        assert!(id % 5 < 2, "WHERE rejected {id}");
                        let missing = ctx.lane_nulls(1).is_some_and(|m| m[i]);
                        assert_eq!(missing, id % 3 == 0);
                        if id == 11 && a[2].as_bool()[i] {
                            return Err(LaneError::new(
                                i,
                                EngineError::new(SqlState::DataException, "selected failure"),
                            ));
                        }
                        out.as_i32()[i] = if missing { 0 } else { 1 };
                    }
                    Ok(())
                }),
            )
            .strict(false)
            .volatility(Volatility::Immutable),
        )
        .unwrap();
    let builder = builder
        .register_function(
            HostFunction::lanes(
                "lane_other",
                vec!["i32", "i32", "bool"],
                "i64",
                Box::new(|ctx, a, out| {
                    SUBMITTED.set(SUBMITTED.get() + a[0].len());
                    for (i, &id) in a[0].as_i32().iter().enumerate() {
                        let missing = ctx.lane_nulls(1).is_some_and(|m| m[i]);
                        assert_eq!(missing, id % 3 == 0);
                        if id == 11 && a[2].as_bool()[i] {
                            return Err(LaneError::new(
                                i,
                                EngineError::new(SqlState::CostLimitExceeded, "lane stop"),
                            ));
                        }
                        out.as_i64()[i] = if missing { 0 } else { 2 };
                    }
                    Ok(())
                }),
            )
            .strict(false)
            .volatility(Volatility::Immutable),
        )
        .unwrap();
    let builder = builder
        .register_function(
            HostFunction::lanes(
                "lane_wide",
                vec!["i32"],
                "i64",
                Box::new(|_, a, out| {
                    assert!(a[0].as_i32().iter().all(|id| id % 3 != 0));
                    out.as_i64().fill(i64::MAX);
                    Ok(())
                }),
            )
            .volatility(Volatility::Immutable),
        )
        .unwrap();
    let builder = builder
        .register_function(
            HostFunction::batched(
                "batch_probe",
                vec!["i32"],
                "i32",
                Box::new(|_, a, out| {
                    for v in &a[0] {
                        assert!(matches!(v, Value::Int(id) if id % 5 < 2));
                        out.push(Value::Int(1));
                    }
                    Ok(())
                }),
            )
            .volatility(Volatility::Immutable),
        )
        .unwrap();
    let builder = builder
        .register_function(
            HostFunction::lanes(
                "lane_mixed",
                vec!["i32", "f32", "f64", "bool", "bool"],
                "f64",
                Box::new(|ctx, a, out| {
                    let n = a[0].len();
                    assert!((1..=256).contains(&n));
                    LARGEST.set(LARGEST.get().max(n));
                    for (i, &id) in a[0].as_i32().iter().enumerate() {
                        assert!(id > LAST.replace(id), "row {id} replayed");
                        assert!(id % 5 < 2, "FILTER rejected {id}");
                        SUBMITTED.set(SUBMITTED.get() + 1);
                        let null = |c| ctx.lane_nulls(c).is_some_and(|m| m[i]);
                        assert_eq!(null(1), id % 3 == 0);
                        assert_eq!(null(2), id % 7 == 0);
                        assert_eq!(null(3), id % 4 == 0);
                        if !null(1) {
                            assert_eq!(a[1].as_f32()[i], id as f32);
                        }
                        if !null(2) {
                            assert_eq!(a[2].as_f64()[i], -f64::from(id));
                        }
                        if !null(3) {
                            assert_eq!(a[3].as_bool()[i], id % 2 == 0);
                        }
                        if id == 11 && a[4].as_bool()[i] {
                            return Err(LaneError::new(
                                i,
                                EngineError::new(SqlState::DataException, "mixed failure"),
                            ));
                        }
                        out.as_f64()[i] = 1.0;
                    }
                    Ok(())
                }),
            )
            .strict(false)
            .volatility(Volatility::Immutable),
        )
        .unwrap();
    let mut db = Database::open_with_options(
        &path,
        OpenOptions {
            environment: builder.build(),
            ..Default::default()
        },
    )
    .unwrap()
    .session(crate::SessionOptions {
        capture_paths: true,
        capture_plan: true,
        max_cost: crate::Limit::At(100_000),
        lifetime_max_cost: crate::Limit::At(1_000_000),
        ..Default::default()
    })
    .unwrap();
    for predicate in ["k<2", "keep", "z IS NOT NULL"] {
        // The non-strict lane has 240 answers, the strict one only
        // 160. The physical path must account for all 600 inputs once.
        FOLDED_ROWS.set(0);
        SHARED_ROWS.set(0);
        let sql = format!(
            "SELECT count(lane_probe(id,v,false)),sum(lane_probe(id,v,false)),
             min(lane_probe(id,v,false)),max(lane_probe(id,v,false)),sum(lane_wide(v))
             FROM t WHERE {predicate}"
        );
        let mut q = db.query(&sql, &[]).unwrap();
        let rows = q.by_ref().collect::<Result<Vec<_>>>().unwrap();
        assert_eq!(
            rows[0][..4],
            [
                Value::Int(240),
                Value::Int(160),
                Value::Int(0),
                Value::Int(1)
            ]
        );
        assert_eq!(
            rows[0][4],
            Value::Decimal(Decimal::from_unscaled_i128(160 * i128::from(i64::MAX), 0))
        );
        assert_eq!(FOLDED_ROWS.get(), 240 * 4 + 160);
        assert_eq!(SHARED_ROWS.get(), 240 * 3);
        let stats = q.stats();
        assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
        assert!(
            stats.paths.iter().any(|p| p.path == "aggregate/typed"
                && p.rows == Some(600)
                && p.materialized_rows == Some(0)),
            "{:?}",
            stats.paths
        );
        assert!(!stats.paths.iter().any(|p| p.path == "aggregate/column"));

        // Groups share the parent's scan selection, but use different
        // compact positions for each operand. A strict hole on the
        // left never changes the row read from the integer column.
        for (group, path) in [
            ("", "aggregate/typed"),
            (" GROUP BY k ORDER BY k", "group/typed"),
        ] {
            FOLDED_ROWS.set(0);
            let sql = format!(
                "SELECT count(lane_probe(id,v,false)),sum(lane_wide(v)-k)
                 FROM t WHERE {predicate}{group}"
            );
            let mut q = db.query(&sql, &[]).unwrap();
            let rows = q.by_ref().collect::<Result<Vec<_>>>().unwrap();
            let m = i128::from(i64::MAX);
            let row = |count, sum| {
                vec![
                    Value::Int(count),
                    Value::Decimal(Decimal::from_unscaled_i128(sum, 0)),
                ]
            };
            let expected = if group.is_empty() {
                vec![row(240, 160 * m - 80)]
            } else {
                vec![row(120, 80 * m), row(120, 80 * m - 80)]
            };
            assert_eq!(rows, expected);
            assert_eq!(FOLDED_ROWS.get(), 240 + 160);
            let stats = q.stats();
            assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
            assert!(
                stats.paths.iter().any(|p| p.path == path
                    && p.rows == Some(600)
                    && p.materialized_rows == Some(0)),
                "{:?}",
                stats.paths
            );
        }

        arithmetic::FOLD_DEBITS.set(0);
        PACKED_ROWS.set(0);
        FOLDED_ROWS.set(0);
        let sql = format!(
            "SELECT sum(lane_probe(id,v,false)),sum(batch_probe(id)+1) FROM t WHERE {predicate} GROUP BY k"
        );
        let Outcome::Query { rows, .. } = db.query_outcome(&sql, &[]).unwrap() else {
            unreachable!()
        };
        assert_eq!(rows, vec![vec![Value::Int(80), Value::Int(240)]; 2]);
        assert_eq!(PACKED_ROWS.get(), 240);
        assert_eq!(FOLDED_ROWS.get(), 240);
        // Both operands share the same debit per leaf/checkpoint
        // window. The reduced output alone cannot prove batching.
        assert!((3..240).contains(&arithmetic::FOLD_DEBITS.get()));
    }
    // Two interleaved argument sets. Each sees its own strict holes,
    // and the second non-strict function produces a different result.
    SHARED_ROWS.set(0);
    PACKED_ROWS.set(0);
    let mut q = db
        .query(
            "SELECT count(lane_wide(v)),count(lane_probe(id,v,false)),
          sum(lane_wide(v)-k),max(lane_other(id,v,false)),min(lane_wide(v))
         FROM t WHERE keep GROUP BY k ORDER BY k",
            &[],
        )
        .unwrap();
    let rows = q.by_ref().collect::<Result<Vec<_>>>().unwrap();
    for (k, row) in rows.iter().enumerate() {
        assert_eq!(
            row,
            &vec![
                Value::Int(80),
                Value::Int(120),
                Value::Decimal(Decimal::from_unscaled_i128(
                    80 * (i128::from(i64::MAX) - k as i128),
                    0
                )),
                Value::Int(2),
                Value::Int(i64::MAX),
            ]
        );
    }
    assert_eq!(rows.len(), 2);
    assert_eq!(SHARED_ROWS.get(), 2 * 160 + 240);
    assert_eq!(PACKED_ROWS.get(), 3 * 160 + 2 * 240);
    assert!(
        q.stats().paths.iter().any(|p| p.path == "group/typed"
            && p.rows == Some(600)
            && p.materialized_rows == Some(0))
    );
    drop(q);
    // Both kernels fail on the fifth selected input. The first error
    // stops execution, so a separate SQL error retry cannot obscure a
    // repeated call. Both kernels still receive the same full gather.
    PACKED_ROWS.set(0);
    SHARED_ROWS.set(0);
    SUBMITTED.set(0);
    let Err(e) = db.query_outcome(
        "SELECT count(lane_other(id,v,true)),max(lane_probe(id,v,true)) FROM t WHERE keep",
        &[],
    ) else {
        panic!("expected prefix failure")
    };
    assert_eq!(e.code(), "54P01");
    assert_eq!(e.message(), "lane stop");
    assert!(SHARED_ROWS.get() >= 5);
    assert_eq!(PACKED_ROWS.get(), 2 * SHARED_ROWS.get());
    assert_eq!(SUBMITTED.get(), PACKED_ROWS.get());
    // A callback on the right of a NULL input must still be consumed.
    // The second expression mixes checked boxed and typed siblings.
    for groups in ["", " GROUP BY k"] {
        FOLDED_ROWS.set(0);
        let sql = format!(
            "SELECT count(v + lane_probe(id,v,false)),
              sum((lane_probe(id,v,false) + k) - (batch_probe(id) * k))
             FROM t WHERE keep{groups}"
        );
        let Outcome::Query { rows, .. } = db.query_outcome(&sql, &[]).unwrap() else {
            unreachable!()
        };
        let n = if groups.is_empty() { 160 } else { 80 };
        assert_eq!(rows, vec![vec![Value::Int(n); 2]; 160 / n as usize]);
        assert_eq!(FOLDED_ROWS.get(), 480);
    }
    // Row one fails before the right sibling. A prefetched result on
    // that side must not enter the fixed expression's failure debit.
    let mut prefix_cost = None;
    for rhs in ["1", "batch_probe(id)"] {
        arithmetic::FOLD_DEBITS.set(0);
        FOLDED_ROWS.set(0);
        let before = db.lifetime_cost();
        let sql = format!("SELECT sum(lane_probe(id,v,false) / (k-1) + {rhs}) FROM t WHERE keep");
        let Err(err) = db.query_outcome(&sql, &[]) else {
            panic!("expected division by zero")
        };
        assert_eq!(err.code(), "22012");
        assert_eq!(FOLDED_ROWS.get(), 1);
        assert_eq!(arithmetic::FOLD_DEBITS.get(), 1);
        let charged = db.lifetime_cost() - before;
        assert_eq!(*prefix_cost.get_or_insert(charged), charged);
    }
    FOLDED_ROWS.set(0);
    let Outcome::Query { rows, .. } = db
        .query_outcome(
            "SELECT count(*) FROM t WHERE keep GROUP BY lane_probe(id,v,false) ORDER BY count(*)",
            &[],
        )
        .unwrap()
    else {
        unreachable!()
    };
    assert_eq!(rows, vec![vec![Value::Int(80)], vec![Value::Int(160)]]);
    assert_eq!(FOLDED_ROWS.get(), 240 - 2); // two first representatives owned by the table
    FOLDED_ROWS.set(0);
    let Err(e) = db.query_outcome("SELECT sum(lane_probe(id,v,true)) FROM t WHERE k<2", &[]) else {
        panic!("expected prefix failure")
    };
    assert_eq!(e.message(), "selected failure");
    assert_eq!(FOLDED_ROWS.get(), 4); // rows 1, 5, 6, 10
    // A plan profile alone cannot distinguish a real typed gather from
    // calling a one-row kernel in a loop. Verify the submitted positions
    // and width, including the suffix handed to a spilling group table.
    db.set_max_query_memory_bytes(crate::Limit::At(8 << 20))
        .unwrap();
    db.execute(
        "CREATE TABLE m(id i32 PRIMARY KEY, k i32, x f32, y f64, b bool)",
        &[],
    )
    .unwrap();
    db.execute(
        "INSERT INTO m SELECT g, g%5, CASE WHEN g%3<>0 THEN g::f32 END,
        CASE WHEN g%7<>0 THEN -g::f64 END, CASE WHEN g%4<>0 THEN g%2=0 END
        FROM generate_series(1,600) g",
        &[],
    )
    .unwrap();
    // Interleaved NULLs, repeated aliases and two keys exercise both the
    // compact lane and the ordered suffix after a callback failure.
    for (cte, input) in [
        (
            "",
            "(SELECT y,x,id,b,k,x AS duplicate FROM m WHERE k>=0 LIMIT 600) d",
        ),
        (
            "WITH c AS MATERIALIZED (SELECT b,k,id,y,x FROM m WHERE k>=0)",
            "(SELECT y,x,id,b,k,x AS duplicate FROM c WHERE k<5) d",
        ),
    ] {
        for fail in [false, true] {
            LAST.set(0);
            LARGEST.set(0);
            SUBMITTED.set(0);
            let sql = format!(
                "{cte} SELECT sum(lane_mixed(id,duplicate,y,b,{fail})) FILTER (WHERE k<2),
                count(x) FROM {input} GROUP BY k,b"
            );
            let result = db.query_outcome(&sql, &[]);
            if fail {
                let Err(e) = result else {
                    panic!("missing mixed failure")
                };
                assert_eq!(e.message(), "mixed failure");
                assert_eq!(LAST.get(), 11);
            } else {
                let Outcome::Query { rows, .. } = result.unwrap() else {
                    unreachable!()
                };
                assert_eq!(rows.len(), 15);
                assert_eq!(SUBMITTED.get(), 240, "{sql}");
            }
            assert!(LARGEST.get() > 1, "{sql}");
        }
    }
    for (cte, input, spill) in [
        ("", "(SELECT v,id,k FROM t WHERE k>=0 LIMIT 600) d", false),
        (
            "WITH d AS MATERIALIZED (SELECT v,id,k FROM t WHERE k>=0)",
            "d",
            false,
        ),
        ("", "(SELECT v,id,k FROM t WHERE k>=0 LIMIT 600) d", true),
    ] {
        if spill {
            db.set_work_mem(crate::Limit::At(64)).unwrap();
        }
        for tail in ["", " GROUP BY k ORDER BY k"] {
            SUBMITTED.set(0);
            LARGEST.set(0);
            let sql = format!(
                "{cte} SELECT sum(lane_probe(id,v,false)+1) FILTER (WHERE k<2),
                    count(*) FILTER (WHERE k>=2) FROM {input}{tail}"
            );
            let Outcome::Query { rows, .. } = db.query_outcome(&sql, &[]).unwrap() else {
                unreachable!()
            };
            assert_eq!(SUBMITTED.get(), 240, "{sql}");
            assert!(LARGEST.get() > 1, "{sql}");
            if tail.is_empty() {
                assert_eq!(rows, vec![vec![Value::Int(400), Value::Int(360)]]);
            } else {
                assert_eq!(rows.len(), 5);
                assert_eq!(rows[..2], vec![vec![Value::Int(200), Value::Int(0)]; 2]);
                assert_eq!(rows[2..], vec![vec![Value::Null, Value::Int(120)]; 3]);
            }
        }
    }
    drop(db);
    let _ = std::fs::remove_file(&path);
    let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
}
