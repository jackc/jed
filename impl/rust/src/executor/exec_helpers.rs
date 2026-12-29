//! Streaming cursor RowStream impls plus SELECT-execution helper free functions (mirrors parts of
//! impl/go exec_scan.go/exec_emit.go): the LaneSrc/StreamingScan/BufferedScan/DeferredResult cursor
//! adapters, the whole-relation aggregate fast path, outer-reference/touched-column analysis, and
//! GROUPING SETS/ROLLUP/CUBE expansion.

use super::*;

impl LaneSrc<'_> {
    #[inline]
    pub(crate) fn at(&self, j: usize, col: usize) -> &Value {
        match self {
            LaneSrc::Rows(rows) => &rows[j][col],
        }
    }

    /// Survivor `j`'s whole row.
    #[inline]
    pub(crate) fn row(&self, j: usize) -> &[Value] {
        match self {
            LaneSrc::Rows(rows) => &rows[j],
        }
    }
}

/// Survivor `j`'s operand for `spec` on the row-fed vectorized fold: its bare column (`oc`), nothing
/// for `COUNT(*)`, or its expression evaluated over the survivor's row (charging its operators, as
/// the row path does per survivor).
#[inline]
fn lane_operand(
    spec: &AggSpec,
    oc: Option<usize>,
    src: &LaneSrc,
    j: usize,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Value> {
    match (oc, &spec.operand) {
        (Some(c), _) => Ok(src.at(j, c).clone()),
        (None, Some(e)) => e.eval(src.row(j), env, meter),
        (None, None) => Ok(Value::Null), // COUNT(*) folds no value
    }
}

/// Fold one WHOLE-TABLE grand-total group over `nsurv` survivors from `src`, returning the finalized
/// aggregate results `[agg_0, …]` (the synthetic row for a `()` group — no key columns). It builds one
/// [`Acc`] per spec and folds each survivor's operand value through the shared [`Acc::fold`] (identical
/// acc state, hence [`Acc::finalize`], to the scalar path), charging `aggregate_accumulate` once per
/// (survivor × spec) in bulk — the identical total to the scalar loop (which charges per row × spec),
/// and cost-safe because the caller gates to the unmetered lane (no per-row guard to preserve).
pub(crate) fn fold_agg_whole(
    specs: &[AggSpec],
    src: &LaneSrc,
    nsurv: usize,
    zone: &crate::timezone::ZoneRef,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Vec<Value>> {
    let mut accs: Vec<Acc> = specs.iter().map(|s| Acc::from_spec(s, zone)).collect();
    // The whole-table group's entry (memory.md §6.2), returned once the group is finalized.
    let mut charge = meter.state_charge();
    if charge.active() {
        charge.reserve(meter, crate::memsize::entry_bytes(&[]))?;
    }
    for (si, spec) in specs.iter().enumerate() {
        meter.charge(COSTS.aggregate_accumulate * nsurv as i64);
        let oc = operand_col(spec);
        // Whole-row fallback folds one operand at a time.
        let host = HostBatch::for_expr_iter(spec.operand.iter(), env.exec.host_registry());
        let fold_env = EvalEnv {
            host_batch: host.as_ref(),
            ..*env
        };
        for j in 0..nsurv {
            if j & 255 == 0 {
                meter.checkpoint()?;
            }
            if let Some(batch) = &host {
                batch.set_row_with(j, nsurv.min(j + 256), &|k| src.row(k), env, meter);
            }
            let v = lane_operand(spec, oc, src, j, &fold_env, meter)?;
            accs[si].fold(v, meter)?;
        }
    }
    // No host aggregate takes the columnar lane.
    let out = accs.into_iter().map(|a| a.finalize(None)).collect();
    charge.release_all();
    out
}

/// A direct fold retains whole Values, including a host key's type, sign of
/// zero and decimal display scale. Its index uses the carrier's equality.
pub(crate) fn direct_host_group_key(entry: &crate::host_type::HostEntry) -> bool {
    use crate::layout_gen::LayoutClass;
    entry.comparable()
        && !entry.custom_key()
        && matches!(
            entry.class(),
            LayoutClass::Bytes
                | LayoutClass::Varbytes
                | LayoutClass::Bool
                | LayoutClass::Float32
                | LayoutClass::Float64
                | LayoutClass::Decimal
        )
}

/// Packed byte grouping additionally needs an available stored body.
pub(crate) fn stored_byte_key(ty: &ColType) -> Option<&crate::host_type::HostUse> {
    use crate::layout_gen::LayoutClass;
    match ty {
        ColType::Host(t)
            if matches!(t.class(), LayoutClass::Bytes | LayoutClass::Varbytes)
                && t.entry.comparable()
                && !t.entry.custom_key() =>
        {
            Some(t)
        }
        _ => None,
    }
}

/// One key type per grouping lane. Canonical bits fold signed zeros and NaNs
/// for lookup. The group itself holds the first surviving value (memory.md §5.4).
#[inline]
pub(crate) fn group_lane_key(v: &Value) -> Option<i64> {
    match v {
        Value::Bool(b) => Some(i64::from(*b)),
        Value::Int(k) | Value::Time(k) | Value::Timestamp(k) | Value::Timestamptz(k) => Some(*k),
        Value::Date(d) => Some(i64::from(*d)),
        Value::Float32(f) => Some(i64::from(crate::value::canon_f32_bits(*f))),
        Value::Float64(f) => Some(crate::value::canon_f64_bits(*f) as i64),
        Value::Host(h) => h.as_int(),
        _ => None,
    }
}

// One index holds the key type of this grouping lane. Text equality is
// exact under every collation. Only the group owns the key body.
#[derive(Default)]
pub(crate) struct LaneGroupIndex {
    tuples: RowIndex,
    words: HashMap<i64, usize>,
    null: Option<usize>,
}

pub(crate) enum NewGroup {
    Null,
    Word(i64),
    Hashed(u64),
}

impl LaneGroupIndex {
    pub(super) fn word(&self, key: i64) -> Option<usize> {
        self.words.get(&key).copied()
    }

    pub(crate) fn get(
        &self,
        keys: &[Value],
        groups: &[(Row, Vec<Acc>)],
    ) -> std::result::Result<usize, NewGroup> {
        if let [key] = keys {
            if matches!(key, Value::Null) {
                return self.null.ok_or(NewGroup::Null);
            }
            if let Value::Text(s) = key {
                return self
                    .tuples
                    .probe_text(s, |at| groups[at].0[0] == *key)
                    .map_err(NewGroup::Hashed);
            }
            if let Some(k) = group_lane_key(key) {
                return self.word(k).ok_or(NewGroup::Word(k));
            }
        }
        let hash = self.tuples.hash(keys.iter());
        self.tuples
            .find(hash, |i| groups[i].0 == keys)
            .ok_or(NewGroup::Hashed(hash))
    }

    pub(crate) fn insert(&mut self, key: NewGroup, group: usize) {
        match key {
            NewGroup::Null => self.null = Some(group),
            NewGroup::Word(k) => {
                self.words.insert(k, group);
            }
            NewGroup::Hashed(hash) => self.tuples.insert(hash, group),
        }
    }
}

/// Fold survivors in first-appearance order with positional NULL equality.
/// Charge each survivor and aggregate once, as in the scalar loop.
pub(crate) fn group_by_lane_key(
    plan: &SelectPlan,
    src: &LaneSrc,
    nsurv: usize,
    zone: &crate::timezone::ZoneRef,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<pipeline::GroupOutput> {
    let specs = &plan.agg_specs;
    let key_cols = &plan.group_keys;
    let width = plan.rel_masks[0].len();
    let mut tuple = Row::with_capacity(key_cols.len());
    let mut groups: Vec<(Row, Vec<Acc>)> = Vec::new();
    let mut index = LaneGroupIndex::default();
    // The group table's entries (memory.md §6.2): all groups are finalized before any group row is
    // admitted, so the whole table is returned after the last finalize.
    let mut charge = meter.state_charge();

    let host = HostBatch::for_fold(plan, env);
    let fold_env = EvalEnv {
        host_batch: host.as_ref(),
        ..*env
    };
    meter.charge(COSTS.aggregate_accumulate * nsurv as i64 * specs.len() as i64);
    for j in 0..nsurv {
        if j & 255 == 0 {
            meter.checkpoint()?;
        }
        if let Some(batch) = &host {
            batch.set_row_with(j, nsurv.min(j + 256), &|k| src.row(k), env, meter);
        }
        // An expression key is evaluated over the survivor's row before its operands (memory.md §5.4).
        let keys = if key_cols.len() == 1 && key_cols[0] < width {
            std::slice::from_ref(src.at(j, key_cols[0]))
        } else {
            tuple.clear();
            for &c in key_cols {
                if c < width {
                    tuple.push(src.at(j, c).clone());
                } else {
                    tuple.push(plan.group_exprs[c - width].eval(src.row(j), &fold_env, meter)?);
                }
            }
            tuple.as_slice()
        };
        charge_hash_keys(meter, keys)?;
        let gi = match index.get(keys, &groups) {
            Ok(g) => g,
            Err(key) => {
                if charge.active() {
                    charge.reserve(meter, crate::memsize::entry_bytes(keys))?;
                }
                let g = groups.len();
                index.insert(key, g);
                groups.push((
                    keys.to_vec(),
                    specs.iter().map(|s| Acc::from_spec(s, zone)).collect(),
                ));
                g
            }
        };
        let accs = &mut groups[gi].1;
        for (si, spec) in specs.iter().enumerate() {
            let v = lane_operand(spec, operand_col(spec), src, j, &fold_env, meter)?;
            accs[si].fold(v, meter)?;
        }
    }

    let out = pipeline::GroupOutput::finalize(groups, plan, meter)?;
    charge.release_all();
    Ok(out)
}

#[derive(Default)]
pub(crate) struct PreparedCache {
    /// Immutable per-statement diagnostic constraints. Empty for ordinary prepared statements.
    pub(crate) request: Box<[PlanStep]>,
    pub(crate) ast_read: bool,
    pub(crate) scan: std::cell::RefCell<Option<CachedPlan>>,
    pub(crate) with: WithSlot,
}

pub(crate) type WithSlot = std::rc::Rc<std::cell::RefCell<Option<std::rc::Rc<CachedWith>>>>;
pub(crate) struct WithFill {
    pub(crate) slot: WithSlot,
    pub(crate) core: std::sync::Weak<crate::shared::Shared>,
}
pub(crate) struct CachedWith {
    pub(crate) plan: WithPlan,
    pub(crate) inputs: Vec<EstimatorInputSignature>,
    pub(crate) core: std::sync::Weak<crate::shared::Shared>,
}

// A single expanded CTE supplies every persistent input to the consumer.
pub(crate) fn expanded_input(plan: &QueryPlan) -> Option<&SelectPlan> {
    let QueryPlan::Select(body) = plan else {
        return None;
    };
    let [rel] = body.rels.as_slice() else {
        return None;
    };
    if rel.cte != Some(0) {
        return None;
    }
    let QueryPlan::Select(producer) = rel.derived.as_deref()? else {
        return None;
    };
    Some(producer)
}

pub(crate) struct MemoPlan {
    pub(crate) key: String,
    pub(crate) plan: std::rc::Rc<SelectPlan>,
    pub(crate) reuse: Option<plan_params::PlanReuse>,
}

/// A prepared statement's memoized scan plan (spec/design/api.md §2.4): the resolved [`SelectPlan`]
/// (shared `Rc`, so a cache hit rebuilds the cursor around the SAME plan allocation and re-plans
/// nothing) plus the finalized `$N` param types, stamped with the shared-core identity and each base
/// relation's ordered exact estimator-input tuple (database identity, catalog generation,
/// normalized name, revision). A hit compares every field and therefore also rejects temp shadows
/// and replaced attachments. Filled only for a reusable plan read from committed state
/// ([`Engine::try_scan_query`]). The plan
/// is `!Send` (it holds a regex `Cell`), so a `PreparedStatement` carrying one is `!Send` too — a
/// non-regression, the whole query/cursor path is already thread-affine.
pub(crate) struct CachedPlan {
    pub(crate) captured: Option<std::rc::Rc<[crate::PlanNode]>>,
    // Fields are private to the executor: api.rs / shared.rs only name the type (to hold the
    // `RefCell<Option<CachedPlan>>` cache and thread it), never touch the fields — which keeps the
    // more-private `SelectPlan` out of a pub(crate) field.
    //
    // `core` is a `Weak` so a statement outliving its `Database` does not keep the core's storage
    // alive — and the weak count keeps the allocation address from being reused, so the `ptr_eq`
    // identity check cannot alias a later database (no ABA).
    pub(crate) core: std::sync::Weak<crate::shared::Shared>,
    pub(crate) inputs: Vec<EstimatorInputSignature>,
    pub(crate) plan: std::rc::Rc<SelectPlan>,
    pub(crate) param_types: Vec<ColType>,
    pub(crate) param_labels: Vec<String>,
    pub(crate) metadata: ResultMetadata,
    /// The probe plan read a parameter's value (estimator.md §6.1): `plan` is then not reused —
    /// each execution takes its custom plan, from `memo` on an exact or proven equivalent binding.
    pub(crate) sensitive: bool,
    /// The probe plan assumed a parameter non-NULL: a binding with a NULL takes its custom plan.
    pub(crate) null_read: bool,
    /// Custom plans with optional frequency proofs ([`plan_params::memo_key`]), oldest first, at most
    /// [`plan_params::MEMO_CAPACITY`].
    pub(crate) memo: std::cell::RefCell<Vec<MemoPlan>>,
}

#[derive(Clone)]
pub(crate) struct ResultMetadata {
    pub(crate) column_names: std::sync::Arc<[String]>,
    pub(crate) column_types: std::rc::Rc<[String]>,
}

impl ResultMetadata {
    pub(crate) fn from_plan(plan: &SelectPlan) -> Self {
        Self {
            column_names: std::sync::Arc::from(plan.column_names.clone()),
            column_types: std::rc::Rc::from(type_names(&plan.column_types)),
        }
    }
}

/// One exact relation-scoped estimator-input signature entry (estimator.md §6). The database and
/// revision fields are opaque `Arc` equality tokens, not hashes, so validation is collision-free.
pub(crate) struct EstimatorInputSignature {
    /// Retain the original lookup domain for inner probes and outer tables alike.
    pub(crate) scope: Option<String>,
    pub(crate) database: std::sync::Arc<EstimatorDatabaseIdentity>,
    pub(crate) cat_gen: u64,
    pub(crate) table: String,
    pub(crate) revision: std::sync::Arc<EstimatorRevision>,
}

/// The lazy pull pipeline behind a streaming [`Rows`](crate::Rows) cursor (spec/design/streaming.md
/// §3/§4, S3): [`exec_streaming_scan`](Engine::exec_streaming_scan)'s per-row loop turned inside out
/// so the CALLER pulls each row. It owns a frozen snapshot [`Engine`] (eval's `exec`, so the cursor
/// is self-contained and outlives the handle — streaming.md §5), a pull B-tree
/// [`StoreScan`](crate::storage::StoreScan) over that snapshot (the scan pin), the resolved + folded
/// plan, bound params, its statement's one entropy cell (captured at open, so a later statement
/// never moves its clock — entropy.md §5), and its own cost [`Meter`]. Each
/// [`next_row`](crate::cursor::RowStream::next_row) runs scan → resolve touched columns → `WHERE` →
/// project for ONE output row, accruing the identical cost units at the identical sites as the eager
/// path — so a fully-drained streaming query observes the same rows + total cost (streaming.md §6),
/// while a caller that stops early reads (and charges) less.
pub(crate) enum StreamingFeed {
    Range(crate::storage::StoreScan),
    Point(crate::storage::PointStoreScan),
}

impl StreamingFeed {
    fn next_row(&mut self) -> Result<Option<Row>> {
        match self {
            StreamingFeed::Range(scan) => scan.next_row(),
            StreamingFeed::Point(scan) => scan.next_row(),
        }
    }

    /// [`next_row`](Self::next_row) into a recycled read-ahead row (extensibility.md §4.2.1).
    fn next_row_into(&mut self, out: &mut Row) -> Result<bool> {
        match self {
            StreamingFeed::Range(scan) => scan.next_row_into(out),
            StreamingFeed::Point(scan) => Ok(match scan.next_row()? {
                Some(row) => {
                    *out = row;
                    true
                }
                None => false,
            }),
        }
    }

    fn resolve_columns(&self, row: &mut Row, mask: &[bool]) -> Result<()> {
        match self {
            StreamingFeed::Range(scan) => scan.resolve_columns(row, mask),
            StreamingFeed::Point(scan) => scan.resolve_columns(row, mask),
        }
    }
}

pub(crate) struct StreamingScan {
    pub(crate) rejected: i64,
    pub(crate) duplicates: i64,
    pub(crate) access_cost: i64,
    pub(crate) filter_cost: i64,
    pub(crate) engine: Engine,
    /// The resolved plan, shared (`Rc`) so a prepared statement's plan cache and this cursor hold the
    /// same allocation — a cache hit rebinds params + rebuilds the cursor but re-plans nothing
    /// (spec/design/api.md §2.4). Read-only during iteration (the fold ran before wrapping).
    pub(crate) plan: std::rc::Rc<SelectPlan>,
    pub(crate) params: Vec<Value>,
    pub(crate) rng: std::rc::Rc<crate::seam::StmtRng>,
    pub(crate) scan: StreamingFeed,
    pub(crate) meter: Meter,
    pub(crate) offset: i64,
    pub(crate) limit: Option<i64>,
    pub(crate) distinct: bool,
    /// The DISTINCT set, and DISTINCT ON's last kept key (planner.md §4).
    pub(crate) seen: StreamDedup,
    /// Survivors past the filter+dedup so far (the `OFFSET` runs against this), like
    /// `exec_streaming_scan`'s `passed`.
    pub(crate) passed: i64,
    /// Output rows produced so far (the `LIMIT` short-circuit runs against this).
    pub(crate) produced: i64,
    /// Set once the scan is exhausted, the `LIMIT` window is filled, or the bound is empty —
    /// after which `next_row` short-circuits without faulting another leaf.
    pub(crate) done: bool,
    /// The read-ahead window, when the `WHERE` or projection has an eligible host call
    /// (extensibility.md §4.2.1 "In-hand and pulled sites").
    pub(crate) ahead: Option<ReadAhead>,
}

impl crate::cursor::RowStream for StreamingScan {
    fn paths(&self) -> &[crate::ExecutionPath] {
        self.engine.execution_paths()
    }

    fn finish_plan(&mut self, plan: &mut Option<std::rc::Rc<[crate::PlanNode]>>) {
        // Every candidate either failed the filter, was a duplicate, or
        // advanced passed (including OFFSET). No extra counter on a hit.
        let kept = self.passed + self.duplicates;
        let visited = kept + self.rejected;
        if self.engine.paths.is_some() {
            let label = match self.scan {
                StreamingFeed::Point(_) => "scan/point",
                StreamingFeed::Range(_) => "scan/stream",
            };
            self.engine.observe_path(label, visited, visited, -1);
            if self.plan.filter.is_some() {
                self.engine.observe_path("filter/row", visited, 0, 0);
            }
        }
        let Some(plan) = plan else { return };
        let scan_cost = self.access_cost + visited * COSTS.storage_row_read;
        let nodes = std::rc::Rc::make_mut(plan);
        let last = nodes.len().saturating_sub(1);
        for (i, op) in nodes.iter_mut().enumerate() {
            op.loops = Some(1);
            if i == last {
                op.input_rows = u64::try_from(visited).ok();
                op.actual_rows = u64::try_from(visited).ok();
            } else if op.node == "Filter" {
                op.input_rows = u64::try_from(visited).ok();
                op.actual_rows = u64::try_from(kept).ok();
            } else if op.node == "Distinct" {
                op.actual_rows = u64::try_from(self.passed).ok();
            }
            op.actual_cost = if i == 0 {
                self.meter.accrued
            } else if op.node == "Distinct" && self.distinct {
                self.meter.accrued - self.produced * COSTS.row_produced
            } else if i == last {
                scan_cost
            } else {
                scan_cost + self.filter_cost
            };
        }
    }
    fn next_row(&mut self) -> Result<Option<Vec<Value>>> {
        if self.done {
            return Ok(None);
        }
        // The LIMIT short-circuit: once the window is full, stop WITHOUT pulling another row — so no
        // further leaf is faulted (the streaming early-exit win; cost.md §3 "LIMIT short-circuit").
        if let Some(l) = self.limit
            && self.produced >= l
        {
            self.done = true;
            self.seen.release(); // the scan ended (memory.md §6.2)
            return Ok(None);
        }
        let env = EvalEnv {
            exec: &self.engine,
            params: &self.params,
            outer: &[],
            rng: &self.rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        let mask = self.plan.body_mask();
        loop {
            // The next row: pulled directly, or handed out from the read-ahead window (whose pull
            // charges nothing and defers a storage error to this same point — §4.2.1).
            let mut pulled;
            let (row, ahead): (&Row, Option<(&ReadAhead, usize)>) = match &mut self.ahead {
                Some(ra) => {
                    let remaining = self
                        .limit
                        .map(|l| self.offset.saturating_add(l) - self.passed);
                    let cap = || read_ahead_cap(&self.meter, COSTS.storage_row_read, remaining);
                    let Some(i) = ra.next(cap, |out| self.scan.next_row_into(out))? else {
                        self.done = true;
                        self.seen.release(); // the scan ended (memory.md §6.2)
                        return Ok(None);
                    };
                    self.meter.checkpoint()?; // enforce the cost ceiling / cancellation per scanned row
                    self.meter.charge(COSTS.storage_row_read);
                    if TableStore::needs_resolution(&ra.rows[i], mask) {
                        self.scan.resolve_columns(&mut ra.rows[i], mask)?;
                    }
                    let ra: &ReadAhead = ra;
                    (&ra.rows[i], Some((ra, i)))
                }
                None => {
                    pulled = match self.scan.next_row()? {
                        Some(row) => row,
                        None => {
                            self.done = true;
                            self.seen.release(); // the scan ended (memory.md §6.2)
                            return Ok(None);
                        }
                    };
                    self.meter.checkpoint()?; // enforce the cost ceiling / cancellation per scanned row
                    self.meter.charge(COSTS.storage_row_read);
                    // Materialize the touched columns left unfetched by the lazy load
                    // (large-values.md §14); the chain reads were already metered in the up-front
                    // block (cost.md §3).
                    if TableStore::needs_resolution(&pulled, mask) {
                        self.scan.resolve_columns(&mut pulled, mask)?;
                    }
                    (&pulled, None)
                }
            };
            let filter_env = EvalEnv {
                host_batch: ahead.and_then(|(ra, _)| ra.filter.as_ref()),
                ..env
            };
            let project_env = EvalEnv {
                host_batch: ahead.and_then(|(ra, _)| ra.project.as_ref()),
                ..env
            };
            if let Some(f) = self.plan.filter.get() {
                let before = self.meter.accrued;
                if let Some((ra, i)) = ahead
                    && let Some(b) = &ra.filter
                {
                    ra.set_row(b, i, &env, &self.meter);
                }
                let keep = f.eval_filter(row, &filter_env, &mut self.meter)?;
                self.filter_cost += self.meter.accrued - before;
                if !keep {
                    self.rejected += 1;
                    continue;
                }
            }
            // The projection's prefetch is made current just before each projection evaluation.
            let set_project_row = |meter: &Meter| {
                if let Some((ra, i)) = ahead
                    && let Some(b) = &ra.project
                {
                    ra.set_row(b, i, &env, meter);
                }
            };
            // DISTINCT ON over the scan's own order (planner.md §4): a row of the previous kept row's
            // key run is dropped unprojected, as after the sort (grammar.md §11.1).
            if self.plan.distinct_on > 0
                && !self
                    .seen
                    .on_new_run(row, &self.plan.order[..self.plan.distinct_on])
            {
                self.duplicates += 1;
                continue;
            }
            if self.distinct {
                // DISTINCT (cost.md §3): project EVERY scanned filtered row (the dedup key, charged
                // even for a duplicate — the §3 asymmetry), drop a value already seen, then OFFSET/LIMIT
                // window the survivors — exactly `exec_streaming_scan`.
                set_project_row(&self.meter);
                let mut projected = Vec::with_capacity(self.plan.projections.len());
                for p in &self.plan.projections {
                    projected.push(p.eval(row, &project_env, &mut self.meter)?);
                }
                charge_hash_keys(&mut self.meter, &projected)?;
                let inserted = self.seen.seen.insert(&projected);
                if !self.meter.cost_first(inserted)? {
                    self.duplicates += 1;
                    continue;
                }
                self.passed += 1;
                if self.passed <= self.offset {
                    continue;
                }
                self.meter.charge(COSTS.row_produced);
                self.produced += 1;
                return Ok(Some(projected));
            }
            self.passed += 1;
            if self.passed <= self.offset {
                continue;
            }
            self.meter.charge(COSTS.row_produced);
            set_project_row(&self.meter);
            let mut projected = Vec::with_capacity(self.plan.projections.len());
            for p in &self.plan.projections {
                projected.push(p.eval(row, &project_env, &mut self.meter)?);
            }
            self.produced += 1;
            return Ok(Some(projected));
        }
    }

    fn cost(&self) -> i64 {
        self.meter.accrued
    }

    fn query_account(&self) -> crate::cost::QueryAccount {
        self.meter.query.clone()
    }

    fn guard_cost(&self) -> Result<()> {
        self.meter.guard()
    }

    fn close(&mut self) {
        // The pinned snapshot is owned by `self.engine` / `self.scan` and released on `Drop`; mark
        // done so any further `next_row` is a no-op (streaming.md §5, idempotent).
        self.done = true;
        self.seen.release(); // the scan ended (memory.md §6.2)
        self.plan.release_existence_sets();
    }
}

/// The lazy **buffered** pull pipeline behind a `query()` [`Rows`](crate::Rows) cursor for a plan with
/// a blocking operator (spec/design/streaming.md §4, S4) — the generalization of `SortedRows::next()`
/// to every blocking shape. It owns a frozen snapshot [`Engine`] (eval's `exec`, so the cursor is
/// self-contained and outlives the handle — streaming.md §5), the resolved + folded plan, bound
/// params, its statement's one entropy cell (captured at open — entropy.md §5), its own cost
/// [`Meter`], and the lazy emission `state`. On its
/// FIRST [`next_row`](crate::cursor::RowStream::next_row) it runs the blocking part
/// ([`exec_select_emit`](Engine::exec_select_emit)) to completion into an [`Emitter`] — buffering the
/// input (correctly: a sort/group/dedup/join must see it all) and charging the scan/sort/group/dedup
/// cost — then yields its buffer **one row at a time**: a `Project` row is projected (and charges
/// `row_produced` + projection) on emission, a `Sorted` row is pulled from the [`SortedRows`] iterator
/// and projected (the streaming-sort output, streaming.md §4/§7), an `Identity`/`Final` row is handed
/// out (already projected). So peak *output* memory is one row, a caller's early exit skips the
/// projection of the rows it never pulls, and a fully-drained query observes the same rows + total cost
/// as the eager path (streaming.md §6).
pub(crate) struct BufferedScan {
    pub(crate) engine: Engine,
    /// The resolved plan, shared (`Rc`) with a prepared statement's plan cache (see [`StreamingScan`]).
    pub(crate) plan: std::rc::Rc<SelectPlan>,
    pub(crate) params: Vec<Value>,
    pub(crate) rng: std::rc::Rc<crate::seam::StmtRng>,
    pub(crate) meter: Meter,
    pub(crate) state: BufState,
}

/// The lazy emission state of a [`BufferedScan`] (spec/design/streaming.md §4).
pub(crate) enum BufState {
    Pipeline(Box<pipeline::Pipeline>),
    Spool {
        rows: crate::spill_buffer::SpoolReader,
        remaining: usize,
        mode: EmitMode,
        charged: bool,
        /// The projection's read-ahead window (extensibility.md §4.2.1), if a call in it is eligible.
        ahead: Option<ReadAhead>,
    },
    /// The blocking part has not run yet — the first `next_row` runs it (streaming.md §4).
    Pending,
    /// The general blocking buffer, windowed to `[idx, end)`. Each emission charges `row_produced`;
    /// `project` rows additionally evaluate the projection list (`Identity` rows are pre-projected).
    Buffer {
        rows: Vec<Vec<Value>>,
        idx: usize,
        end: usize,
        project: bool,
        /// The projection's host-function batch prefetch (extensibility.md §4.2.1), if any call
        /// in it is eligible.
        batch: Option<HostBatch>,
    },
    /// A fully-formed result from a special input-streaming path (already projected AND charged) —
    /// emission just hands the rows out.
    Final {
        iter: std::vec::IntoIter<Vec<Value>>,
    },
    /// The streaming sort's lazy output: the [`SortedRows`] pull iterator (positioned past the
    /// `OFFSET`) and `remaining` windowed rows still to emit. Each `next_row` pulls the next sorted
    /// row, charges `row_produced`, and projects it — so the output `Vec` is never built and an early
    /// exit skips the rows it never pulls (streaming.md §4/§7).
    Sorted {
        sorted: crate::spill::SortedRows,
        remaining: usize,
        /// The projection's read-ahead window (extensibility.md §4.2.1), if a call in it is eligible.
        ahead: Option<ReadAhead>,
    },
    /// A streamed set-returning host call's lazy output (host_srf.rs): each `next_row` pulls the
    /// call's next row through the WHERE and past the OFFSET, charges `row_produced`, and projects
    /// it; `remaining` is what the LIMIT still admits.
    HostSet {
        stream: Box<HostSetStream>,
        remaining: usize,
        emitted: usize,
        /// The projection's read-ahead window (extensibility.md §4.2.1), if a call in it is eligible.
        ahead: Option<ReadAhead>,
    },
    /// The columnar projection fast path's lazy state (packed-leaf.md §11 Tracks A2–A4): the pre-gathered
    /// dense lanes of the surviving records + the projection's column indices, windowed to `[idx, end)`.
    /// Each emission gathers output row `j` from the lanes and charges `row_produced` — an early exit
    /// skips the rows it never pulls.
    Columnar {
        cols: Vec<Vec<Value>>,
        proj_cols: Vec<usize>,
        idx: usize,
        end: usize,
        /// The lanes' query-memory charge (memory.md §6.5), returned at exhaustion or close.
        charge: crate::cost::StateCharge,
    },
    /// The buffer is exhausted (or the cursor was closed) — every further `next_row` is `None`.
    Done,
}

impl crate::cursor::RowStream for BufferedScan {
    fn paths(&self) -> &[crate::ExecutionPath] {
        self.engine.execution_paths()
    }

    fn finish_plan(&mut self, plan: &mut Option<std::rc::Rc<[crate::PlanNode]>>) {
        if let Some(mut p) = self.engine.explain_actual.take() {
            if let BufState::Pipeline(pipe) = &self.state {
                pipe.record(&self.plan, &mut p);
            }
            p.finish(plan, self.meter.accrued);
        }
    }
    fn next_row(&mut self) -> Result<Option<Vec<Value>>> {
        // Run the blocking part on the FIRST pull (streaming.md §4 — `Buffered` runs the blocking part
        // then yields its buffer lazily). A mid-blocking cost abort / cancellation / trap surfaces HERE
        // (during iteration), not at `query()` time (streaming.md §6). Disjoint-field borrows: the
        // emit reads `self.engine`/`self.plan`/`self.params`/`self.rng` and writes `self.meter`, all
        // distinct from `self.state` it then assigns.
        if matches!(self.state, BufState::Pending) {
            let emitter = self.engine.exec_select_emit(
                self.plan.as_ref(),
                &[],
                &self.params,
                CteCtx::empty(),
                &self.rng,
                &mut self.meter,
            )?;
            self.state = match emitter {
                Emitter::Pipeline(pipe) => BufState::Pipeline(pipe),
                Emitter::Spool {
                    rows,
                    remaining,
                    mode,
                    charged,
                } => BufState::Spool {
                    rows,
                    remaining,
                    mode,
                    charged,
                    ahead: match mode {
                        EmitMode::Project => ReadAhead::for_site(
                            None,
                            &self.plan.projections,
                            self.engine.host_registry(),
                        ),
                        EmitMode::MoveColumns | EmitMode::Identity => None,
                    },
                },
                Emitter::Buffer {
                    rows,
                    start,
                    end,
                    mode,
                } => BufState::Buffer {
                    rows,
                    idx: start,
                    end,
                    project: !matches!(mode, EmitMode::Identity),
                    batch: match mode {
                        EmitMode::Project | EmitMode::MoveColumns => HostBatch::for_exprs(
                            &self.plan.projections,
                            self.engine.host_registry(),
                        ),
                        EmitMode::Identity => None,
                    },
                },
                Emitter::Final { rows } => BufState::Final {
                    iter: rows.into_iter(),
                },
                Emitter::Sorted { sorted, remaining } => BufState::Sorted {
                    sorted,
                    remaining,
                    ahead: ReadAhead::for_site(
                        None,
                        &self.plan.projections,
                        self.engine.host_registry(),
                    ),
                },
                Emitter::HostSet { stream, remaining } => BufState::HostSet {
                    stream,
                    remaining,
                    emitted: 0,
                    ahead: ReadAhead::for_site(
                        None,
                        &self.plan.projections,
                        self.engine.host_registry(),
                    ),
                },
                Emitter::Columnar {
                    cols,
                    proj_cols,
                    start,
                    end,
                    charge,
                } => BufState::Columnar {
                    cols,
                    proj_cols,
                    idx: start,
                    end,
                    charge,
                },
            };
        }
        match &mut self.state {
            BufState::Pipeline(pipe) => {
                let env = EvalEnv {
                    exec: &self.engine,
                    params: &self.params,
                    outer: &[],
                    rng: &self.rng,
                    ctes: CteCtx::empty(),
                    host_batch: None,
                };
                pipe.next(&self.plan, &env, &mut self.meter)
            }
            BufState::Spool {
                rows,
                remaining,
                mode,
                charged,
                ahead,
            } => {
                if *remaining == 0 {
                    self.state = BufState::Done;
                    return Ok(None);
                }
                if !matches!(mode, EmitMode::Project) {
                    let row = rows.next()?.expect("spool cardinality");
                    *remaining -= 1;
                    if !*charged {
                        self.meter.checkpoint()?;
                        self.meter.charge(COSTS.row_produced);
                    }
                    if matches!(mode, EmitMode::MoveColumns) {
                        self.meter.guard()?;
                    }
                    return Ok(Some(row));
                }
                // The next spooled row: pulled directly, or from the read-ahead window (§4.2.1).
                let pulled;
                let (row, at): (&Row, Option<(&ReadAhead, usize)>) = match ahead {
                    Some(ra) => {
                        let cap = || {
                            read_ahead_cap(&self.meter, COSTS.row_produced, Some(*remaining as i64))
                        };
                        let i = ra
                            .next_owned(cap, || rows.next())?
                            .expect("spool cardinality");
                        let ra: &ReadAhead = ra;
                        (&ra.rows[i], Some((ra, i)))
                    }
                    None => {
                        pulled = rows.next()?.expect("spool cardinality");
                        (&pulled, None)
                    }
                };
                *remaining -= 1;
                if !*charged {
                    self.meter.checkpoint()?;
                    self.meter.charge(COSTS.row_produced);
                }
                let base = EvalEnv {
                    exec: &self.engine,
                    params: &self.params,
                    outer: &[],
                    rng: &self.rng,
                    ctes: CteCtx::empty(),
                    host_batch: None,
                };
                let env = match at {
                    Some((ra, i)) => {
                        if let Some(b) = &ra.project {
                            ra.set_row(b, i, &base, &self.meter);
                        }
                        EvalEnv {
                            host_batch: ra.project.as_ref(),
                            ..base
                        }
                    }
                    None => base,
                };
                Ok(Some(
                    self.plan
                        .projections
                        .iter()
                        .map(|p| p.eval(row, &env, &mut self.meter))
                        .collect::<Result<Row>>()?,
                ))
            }
            BufState::Done => Ok(None),
            BufState::Pending => unreachable!("the blocking part ran above"),
            // Already projected + charged — hand the next row out (no further cost); it leaves engine
            // ownership, so its query-memory charge is released (memory.md §5.3).
            BufState::Final { iter } => {
                let row = iter.next();
                if let Some(r) = &row {
                    self.meter.release_row(r);
                }
                Ok(row)
            }
            // The streaming sort's lazy output: pull the next windowed row, charge `row_produced`,
            // and project it (streaming.md §4/§7). Disjoint-field borrows: `sorted`/`remaining` come
            // from `self.state`, distinct from `self.meter`/`self.engine`/`self.plan`/`self.rng`/
            // `self.params` the projection reads.
            BufState::Sorted {
                sorted,
                remaining,
                ahead,
            } => {
                if *remaining == 0 {
                    // Exhausted: the sort state's charge is returned (memory.md §6.4).
                    sorted.release();
                    return Ok(None);
                }
                // The next sorted row: pulled directly, or from the read-ahead window — the pull
                // is unmetered and the sort's charge is returned only at the end, so reading ahead
                // moves no charge (extensibility.md §4.2.1).
                let pulled;
                let (row, at): (&Row, Option<(&ReadAhead, usize)>) = match ahead {
                    Some(ra) => {
                        let cap = || {
                            read_ahead_cap(&self.meter, COSTS.row_produced, Some(*remaining as i64))
                        };
                        let i = ra
                            .next_owned(cap, || sorted.next())?
                            .expect("the sorter yields exactly the windowed rows");
                        let ra: &ReadAhead = ra;
                        (&ra.rows[i], Some((ra, i)))
                    }
                    None => {
                        pulled = sorted
                            .next()?
                            .expect("the sorter yields exactly the windowed rows");
                        (&pulled, None)
                    }
                };
                *remaining -= 1;
                self.meter.checkpoint()?; // enforce the cost ceiling / cancellation per produced row
                self.meter.charge(COSTS.row_produced);
                let base = EvalEnv {
                    exec: &self.engine,
                    params: &self.params,
                    outer: &[],
                    rng: &self.rng,
                    ctes: CteCtx::empty(),
                    host_batch: None,
                };
                let env = match at {
                    Some((ra, i)) => {
                        if let Some(b) = &ra.project {
                            ra.set_row(b, i, &base, &self.meter);
                        }
                        EvalEnv {
                            host_batch: ra.project.as_ref(),
                            ..base
                        }
                    }
                    None => base,
                };
                let mut out = Vec::with_capacity(self.plan.projections.len());
                for p in &self.plan.projections {
                    out.push(p.eval(row, &env, &mut self.meter)?);
                }
                Ok(Some(out))
            }
            BufState::HostSet {
                stream,
                remaining,
                emitted,
                ahead,
            } => {
                let base = EvalEnv {
                    exec: &self.engine,
                    params: &self.params,
                    outer: &[],
                    rng: &self.rng,
                    ctes: CteCtx::empty(),
                    host_batch: None,
                };
                let plan: &SelectPlan = &self.plan;
                let meter = &mut self.meter;
                let pulled;
                let next = if *emitted >= *remaining {
                    None
                } else {
                    match ahead {
                        Some(ra) => {
                            let cap = read_ahead_cap(
                                meter,
                                COSTS.row_produced,
                                Some(window_left(*remaining, *emitted)),
                            );
                            ra.next_owned(|| cap, || stream.next(plan, &base, meter))?
                                .map(|i| {
                                    let ra: &ReadAhead = ra;
                                    (&ra.rows[i], Some((ra, i)))
                                })
                        }
                        None => match stream.next(plan, &base, meter)? {
                            Some(r) => {
                                pulled = r;
                                Some((&pulled, None))
                            }
                            None => None,
                        },
                    }
                };
                let Some((row, at)) = next else {
                    // Exhausted, or the LIMIT is filled: the stream is closed.
                    stream.close(&self.engine, plan);
                    return Ok(None);
                };
                *emitted += 1;
                meter.checkpoint()?; // enforce the cost ceiling / cancellation per produced row
                meter.charge(COSTS.row_produced);
                let env = match at {
                    Some((ra, i)) => {
                        if let Some(b) = &ra.project {
                            ra.set_row(b, i, &base, meter);
                        }
                        EvalEnv {
                            host_batch: ra.project.as_ref(),
                            ..base
                        }
                    }
                    None => base,
                };
                let mut out = Vec::with_capacity(plan.projections.len());
                for p in &plan.projections {
                    out.push(p.eval(row, &env, meter)?);
                }
                Ok(Some(out))
            }
            BufState::Buffer {
                rows,
                idx,
                end,
                project,
                batch,
            } => {
                if *idx >= *end {
                    return Ok(None);
                }
                let i = *idx;
                *idx += 1;
                let project = *project;
                self.meter.checkpoint()?; // enforce the cost ceiling / cancellation per produced row
                self.meter.charge(COSTS.row_produced);
                if project {
                    let base = EvalEnv {
                        exec: &self.engine,
                        params: &self.params,
                        outer: &[],
                        rng: &self.rng,
                        ctes: CteCtx::empty(),
                        host_batch: None,
                    };
                    if let Some(b) = batch {
                        b.set_row(i, rows, *end, &base, &self.meter);
                    }
                    let env = EvalEnv {
                        host_batch: batch.as_ref(),
                        ..base
                    };
                    let mut out = Vec::with_capacity(self.plan.projections.len());
                    for p in &self.plan.projections {
                        out.push(p.eval(&rows[i], &env, &mut self.meter)?);
                    }
                    Ok(Some(out))
                } else {
                    let row = std::mem::take(&mut rows[i]);
                    self.meter.release_row(&row);
                    Ok(Some(row))
                }
            }
            // Columnar projection (packed-leaf.md §11 Tracks A2–A4): gather this row from the dense lanes —
            // a bare-column projection with no full-width row — charging only row_produced (a bare column
            // ref is a zero-cost slot read).
            BufState::Columnar {
                cols,
                proj_cols,
                idx,
                end,
                ..
            } => {
                if *idx >= *end {
                    // Exhausted: the lanes' charge is returned with them (memory.md §6.5).
                    self.state = BufState::Done;
                    return Ok(None);
                }
                let j = *idx;
                *idx += 1;
                self.meter.checkpoint()?; // enforce the cost ceiling / cancellation per produced row
                self.meter.charge(COSTS.row_produced);
                // The row path evaluates each bare-column projection here, whose evaluator entry
                // guards the ceiling after the row's charge; this emission must stop at the same row
                // (cost.md §6.1). A no-op with no ceiling.
                self.meter.guard()?;
                Ok(Some(take_columnar_row(cols, proj_cols, j)))
            }
        }
    }

    fn cost(&self) -> i64 {
        self.meter.accrued
    }

    fn query_account(&self) -> crate::cost::QueryAccount {
        self.meter.query.clone()
    }

    fn guard_cost(&self) -> Result<()> {
        self.meter.guard()
    }

    fn close(&mut self) {
        // The pinned snapshot is owned by `self.engine` and released on `Drop`; mark done so any
        // further `next_row` is a no-op (streaming.md §5, idempotent).
        self.state = BufState::Done;
        self.plan.release_existence_sets();
    }
}

/// A top-level set operation / pure-query `WITH` deferred to a lazy cursor (spec/design/streaming.md
/// §4/§7). Its output is already projected + charged, so there is no per-row projection to defer — the
/// cursor's only job is to run the whole query on the FIRST pull and yield the result one row at a
/// time. Owned by a [`DeferredResult`]; run via the eager `run_set_op` / `run_with` verbatim so the
/// rows + cost match `execute()` exactly (§6).
pub(crate) enum DeferredQuery {
    SetOp(SetOp),
    With(WithQuery, Option<WithFill>),
    CachedWith(std::rc::Rc<CachedWith>),
}

/// The lazy **deferred** pull pipeline behind a `query()` [`Rows`](crate::Rows) cursor for a top-level
/// set operation / pure-query `WITH` (spec/design/streaming.md §7). It owns a frozen snapshot
/// [`Engine`] (§5), the owned query AST, and the bound params; on its FIRST
/// [`next_row`](crate::cursor::RowStream::next_row) it runs the whole `run_set_op` / `run_with` to
/// completion (so a cost abort / cancellation / trap surfaces *during iteration*, not at `query()` —
/// §6), records the accrued cost, and yields the materialized result **one row at a time**. The input
/// is still buffered (a set op dedups / a `WITH` materializes — it must), so the win here is only
/// lazy-yield: the work is deferred to the first pull and the result rows are handed out incrementally
/// rather than wrapped in an eager `Outcome`. Under full drain the rows + total cost are byte-identical
/// to the eager path (it drives the SAME `run_*`, §6).
pub(crate) struct DeferredResult {
    pub(crate) captured: Option<std::rc::Rc<[crate::PlanNode]>>,
    pub(crate) engine: Engine,
    /// The query to run, taken on the first pull (`None` afterwards).
    pub(crate) query: Option<DeferredQuery>,
    pub(crate) params: Vec<Value>,
    pub(crate) state: DeferredState,
    /// The accrued cost — 0 until the first pull runs the query, then `SelectResult::cost` (final).
    pub(crate) cost: i64,
}

/// The lazy emission state of a [`DeferredResult`] (spec/design/streaming.md §7).
pub(crate) enum DeferredState {
    /// The query has not run yet — the first `next_row` runs it (streaming.md §7).
    Pending,
    /// The materialized result, walked one row at a time.
    Yielding(std::vec::IntoIter<Vec<Value>>),
    /// Exhausted (or the cursor was closed) — every further `next_row` is `None`.
    Done,
}

impl crate::cursor::RowStream for DeferredResult {
    fn paths(&self) -> &[crate::ExecutionPath] {
        self.engine.execution_paths()
    }

    fn finish_plan(&mut self, plan: &mut Option<std::rc::Rc<[crate::PlanNode]>>) {
        if let Some(p) = self.engine.explain_actual.take() {
            *plan = self.captured.take();
            p.finish(plan, self.cost);
        }
    }
    fn deferred_plan(&self) -> &[crate::PlanNode] {
        self.captured.as_deref().unwrap_or_default()
    }

    fn next_row(&mut self) -> Result<Option<Vec<Value>>> {
        // Run the whole set op / WITH on the FIRST pull (streaming.md §7), reusing the eager
        // `run_set_op` / `run_with` verbatim so the rows + cost match `execute()` exactly. A mid-run
        // cost abort / cancellation / arithmetic trap surfaces HERE (during iteration), not at
        // `query()` (streaming.md §6). `query.take()` releases its borrow before the `&self.engine`
        // run, so the later `self.cost`/`self.state` writes do not alias.
        if let Some(query) = self.query.take() {
            let capture = self
                .engine
                .session
                .capture_plan
                .then_some(&mut self.captured);
            let r = match query {
                DeferredQuery::SetOp(so) => self.engine.run_query_expr(
                    QueryExpr::SetOp(Box::new(so)),
                    &self.params,
                    capture,
                )?,
                DeferredQuery::With(wq, fill) => {
                    self.engine
                        .run_with_deferred(wq, &self.params, fill, capture)?
                }
                DeferredQuery::CachedWith(hit) => {
                    if let Some(dest) = capture {
                        *dest = self.engine.capture_with(&hit.plan);
                    }
                    self.engine
                        .exec_with_plan(&hit.plan, &[], &[], CteCtx::empty())?
                }
            };
            self.cost = r.cost;
            self.state = DeferredState::Yielding(r.rows.into_iter());
        }
        match &mut self.state {
            DeferredState::Yielding(iter) => {
                let row = iter.next();
                if let Some(r) = &row {
                    self.engine.session.query_account().release_row(r);
                }
                Ok(row)
            }
            DeferredState::Pending | DeferredState::Done => Ok(None),
        }
    }

    fn cost(&self) -> i64 {
        self.cost
    }

    fn query_account(&self) -> crate::cost::QueryAccount {
        self.engine.session.query_account()
    }

    fn guard_cost(&self) -> Result<()> {
        match self.engine.session.finished_cost_guard(self.cost) {
            Some(e) => Err(e),
            None => Ok(()),
        }
    }

    fn close(&mut self) {
        // The frozen snapshot is owned by `self.engine` and released on `Drop`; drop any pending query
        // + unread rows so a further `next_row` is a no-op (streaming.md §5, idempotent).
        self.query = None;
        self.state = DeferredState::Done;
    }
}

/// The value one subquery body row contributes (§26): its single column, or — for a ROW-VALUED
/// subquery — all of its columns packaged as one anonymous composite.
pub(crate) fn subquery_row_value(mut row: Vec<Value>, row_valued: bool) -> Value {
    if row_valued {
        Value::Composite(row)
    } else {
        row.swap_remove(0)
    }
}

/// Build the constant `RExpr` for a folded uncorrelated-subquery value (§26). The static type
/// was settled at resolve, so a NULL value here is just `ConstNull`.
pub(crate) fn value_to_rexpr(v: &Value) -> RExpr {
    match v {
        Value::Null => RExpr::ConstNull,
        Value::Int(n) => RExpr::ConstInt(*n, None),
        Value::Bool(b) => RExpr::ConstBool(*b),
        Value::Text(s) => RExpr::ConstText(s.clone()),
        Value::Bpchar(s) => RExpr::ConstBpchar(s.clone()),
        Value::Decimal(d) => RExpr::ConstDecimal(d.clone()),
        Value::Float32(f) => RExpr::ConstFloat32(*f),
        Value::Float64(f) => RExpr::ConstFloat64(*f),
        Value::Bytea(_) | Value::Uuid(_) => RExpr::ConstHost(v.clone()),
        Value::Timestamp(m) => RExpr::ConstTimestamp(*m),
        Value::Timestamptz(m) => RExpr::ConstTimestamptz(*m),
        Value::Date(d) => RExpr::ConstDate(*d),
        Value::Time(t) => RExpr::ConstTime(*t),
        Value::Interval(iv) => RExpr::ConstInterval(*iv),
        // A folded composite constant: fold each field and wrap in a ROW node so eval rebuilds the
        // `Value::Composite` (spec/design/composite.md).
        Value::Composite(fields) => RExpr::Row(fields.iter().map(value_to_rexpr).collect()),
        // A folded array constant — preserve its full shape (dims/lbounds) in a const node.
        Value::Array(arr) => RExpr::ConstArray(Box::new(arr.clone())),
        Value::Range(r) => RExpr::ConstRange(Box::new(r.clone())),
        Value::Json(s) => RExpr::ConstJson(s.clone()),
        Value::JsonPath(s) => RExpr::ConstJsonPath(s.clone()),
        Value::Jsonb(n) => RExpr::ConstJsonb(Box::new(n.clone())),
        Value::Enum(e) => RExpr::ConstEnum(std::sync::Arc::clone(e)),
        Value::Host(_) => RExpr::ConstHost(v.clone()),
        // Poisoned (large-values.md §14): a folded subquery's projections are resolved values.
        Value::Unfetched(_) => panic!("BUG: unfetched large value escaped the storage layer"),
    }
}

/// Whether a resolved plan references any scope STRICTLY OUTSIDE itself — i.e. it is correlated
/// (spec/design/grammar.md §26). `depth` is how many nested-subquery frames we have descended
/// INTO this plan (0 = the plan's own clauses); an `OuterColumn { level }` points above this
/// plan iff `level > depth`. The `fold_uncorrelated` pass calls this with `depth = 0` on a
/// subquery's sub-plan to decide whether to fold it (uncorrelated) or leave it (correlated).
pub(crate) fn query_plan_references_outer(plan: &QueryPlan, depth: usize) -> bool {
    match plan {
        QueryPlan::Select(sp) => select_plan_references_outer(sp, depth),
        QueryPlan::SetOp(sop) => {
            query_plan_references_outer(&sop.lhs, depth)
                || query_plan_references_outer(&sop.rhs, depth)
        }
        // A VALUES body's values may correlate to an enclosing query level (§42), as may a
        // subquery inside one.
        QueryPlan::Values(vp) => vp
            .rows
            .iter()
            .flatten()
            .any(|e| rexpr_references_outer(e, depth)),
        // A nested `WITH` adds no correlation frame: its body and its CTE bodies are planned
        // against the same enclosing scope, so each is walked at this depth (spec/design/cte.md §7).
        QueryPlan::With(wp) => {
            query_plan_references_outer(&wp.body, depth)
                || wp
                    .binding_plans()
                    .any(|p| query_plan_references_outer(p, depth))
        }
    }
}

pub(crate) fn select_plan_references_outer(sp: &SelectPlan, depth: usize) -> bool {
    sp.joins.iter().any(|j| {
        j.on.as_ref()
            .is_some_and(|on| rexpr_references_outer(on, depth))
    }) || sp
        .filter
        .get()
        .is_some_and(|f| rexpr_references_outer(f, depth))
        || sp
            .having
            .as_ref()
            .is_some_and(|h| rexpr_references_outer(h, depth))
        // Every expression an aggregate evaluates — its operand, FILTER, in-aggregate ORDER BY
        // keys, an ordered-set fraction, and a hypothetical-set aggregate's direct args and
        // WITHIN GROUP keys — may carry a correlated reference.
        || sp.agg_specs.iter().any(|s| {
            s.operand
                .as_ref()
                .is_some_and(|op| rexpr_references_outer(op, depth))
                || s.filter
                    .as_ref()
                    .is_some_and(|f| rexpr_references_outer(f, depth))
                || s.order.as_ref().is_some_and(|o| {
                    o.keys.iter().any(|k| rexpr_references_outer(k, depth))
                })
                || s.osa
                    .as_ref()
                    .and_then(|o| o.frac.as_ref())
                    .is_some_and(|f| rexpr_references_outer(f, depth))
                || s.direct.iter().any(|e| rexpr_references_outer(e, depth))
                || s.hypo.as_ref().is_some_and(|h| {
                    h.args
                        .iter()
                        .chain(h.keys.iter())
                        .any(|e| rexpr_references_outer(e, depth))
                })
        })
        // A window function's arguments (`lag(x, 1, outer.col)`) and a window aggregate's FILTER.
        || sp.window_specs.iter().any(|w| {
            w.args.iter().any(|a| rexpr_references_outer(a, depth))
                || w.filter
                    .as_ref()
                    .is_some_and(|f| rexpr_references_outer(f, depth))
        })
        || sp
            .projections
            .iter()
            .any(|p| rexpr_references_outer(p, depth))
        // A materialized ORDER BY expression may itself carry a correlated reference
        // (query.order_by_correlated): a subquery whose ONLY outer reference is in its ORDER BY is
        // still correlated and must re-execute per outer row (else its OuterColumn reads an empty
        // outer-row environment).
        || sp
            .order_exprs
            .iter()
            .any(|oe| rexpr_references_outer(oe, depth))
        // A materialized GROUP BY key may likewise be (or contain) an enclosing-query column
        // (query.group_by_correlated): a subquery correlated only through its GROUP BY re-executes
        // per outer row.
        || sp
            .group_exprs
            .iter()
            .any(|ge| rexpr_references_outer(ge, depth))
        // A set-returning relation's arguments may carry a correlated reference (an implicitly-
        // lateral SRF arg sees params / outer / an earlier sibling — functions.md §10, grammar.md
        // §44), which makes the enclosing query correlated, so it must NOT be folded once.
        || sp.rels.iter().any(|r| {
            r.srf
                .as_ref()
                .is_some_and(|srf| srf.args.iter().any(|a| rexpr_references_outer(a, depth)))
        })
        // A derived table's body may reference this query's outer: a LATERAL body is one frame
        // deeper (spec/design/grammar.md §44), a non-LATERAL body is planned against the enclosing
        // scope and so shares this frame (§42). Either way the enclosing item is correctly flagged
        // correlated.
        || sp.rels.iter().any(|r| {
            r.derived
                .as_ref()
                .is_some_and(|d| query_plan_references_outer(d, depth + r.derived_body_frame()))
        })
}

pub(crate) fn rexpr_references_outer(e: &RExpr, depth: usize) -> bool {
    match e {
        RExpr::OuterColumn { level, .. } => *level > depth,
        // A nested subquery's own clauses are one frame deeper; its IN lhs is at this frame.
        RExpr::Subquery { plan, lhs, .. } => {
            lhs.as_ref()
                .is_some_and(|l| rexpr_references_outer(l, depth))
                || query_plan_references_outer(plan, depth + 1)
        }
        RExpr::InValues { lhs, .. } => rexpr_references_outer(lhs, depth),
        // An uncorrelated subquery references nothing outside itself; only its IN lhs can.
        RExpr::InitPlan { lhs, .. } => lhs
            .as_ref()
            .is_some_and(|l| rexpr_references_outer(l, depth)),
        RExpr::Quantified { lhs, array, .. }
        | RExpr::WidthBucketArray {
            operand: lhs,
            thresholds: array,
            ..
        } => {
            rexpr_references_outer(lhs, depth) || rexpr_references_outer(array, depth)
        }
        RExpr::Cast { inner, .. } | RExpr::ArrayCast { inner, .. } | RExpr::CompositeCast { inner, .. } | RExpr::RowFloat { inner, .. } | RExpr::DomainCoerce { inner, .. } | RExpr::AssignCoerce { inner, .. } | RExpr::HostTypmod { inner, .. } => {
            rexpr_references_outer(inner, depth)
        }
        RExpr::Neg { operand, .. } => rexpr_references_outer(operand, depth),
        RExpr::Not(x, _) => rexpr_references_outer(x, depth),
        RExpr::Casing { arg, .. } => rexpr_references_outer(arg, depth),
        RExpr::AtTimeZone { zone, value, .. } => {
            rexpr_references_outer(zone, depth) || rexpr_references_outer(value, depth)
        }
        RExpr::DateTrunc {
            unit, value, zone, ..
        } => {
            rexpr_references_outer(unit, depth)
                || rexpr_references_outer(value, depth)
                || zone
                    .as_ref()
                    .is_some_and(|z| rexpr_references_outer(z, depth))
        }
        RExpr::Extract { value, .. } => rexpr_references_outer(value, depth),
        RExpr::DateConvert { inner, .. } => rexpr_references_outer(inner, depth),
        RExpr::Arith { lhs, rhs, .. }
        | RExpr::Compare { lhs, rhs, .. }
        | RExpr::Distinct { lhs, rhs, .. }
        | RExpr::Like { lhs, rhs, .. }
        | RExpr::Regex { lhs, rhs, .. } => {
            rexpr_references_outer(lhs, depth) || rexpr_references_outer(rhs, depth)
        }
        RExpr::JsonGet { base, arg, .. }
        | RExpr::JsonHasKey { base, arg, .. }
        | RExpr::JsonDelete { base, arg, .. } => {
            rexpr_references_outer(base, depth) || rexpr_references_outer(arg, depth)
        }
        RExpr::JsonContains { a, b } | RExpr::JsonConcat { a, b } => {
            rexpr_references_outer(a, depth) || rexpr_references_outer(b, depth)
        }
        RExpr::And(l, r, _) | RExpr::Or(l, r, _) => {
            rexpr_references_outer(l, depth) || rexpr_references_outer(r, depth)
        }
        RExpr::InList(operands) => operands.iter().any(|o| rexpr_references_outer(o, depth)),
        RExpr::IsNull { operand, .. }
        | RExpr::IsJson { operand, .. }
        | RExpr::IsBoolean { operand, .. }
        | RExpr::JsonCtor { operand, .. } => rexpr_references_outer(operand, depth),
        RExpr::Case { arms, els, .. } => {
            arms.iter()
                .any(|(c, r)| rexpr_references_outer(c, depth) || rexpr_references_outer(r, depth))
                || rexpr_references_outer(els, depth)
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
        | RExpr::JsonPathFn { args, .. } => args.iter().any(|a| rexpr_references_outer(a, depth)),
        RExpr::JsonSqlFn {
            ctx,
            path,
            passing,
            on_empty_default,
            on_error_default,
            ..
        } => {
            rexpr_references_outer(ctx, depth)
                || rexpr_references_outer(path, depth)
                || passing
                    .iter()
                    .chain(on_empty_default.as_deref())
                    .chain(on_error_default.as_deref())
                    .any(|p| rexpr_references_outer(p, depth))
        }
        RExpr::Row(fields) | RExpr::Array { elems: fields, .. } => {
            fields.iter().any(|f| rexpr_references_outer(f, depth))
        }
        RExpr::Field { base, .. } => rexpr_references_outer(base, depth),
        RExpr::Subscript {
            base, subscripts, ..
        } => {
            rexpr_references_outer(base, depth)
                || subscripts
                    .iter()
                    .flat_map(subscript_bounds)
                    .any(|e| rexpr_references_outer(e, depth))
        }
        RExpr::Column(_)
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
        | RExpr::ConstJsonPath(_)
        | RExpr::ConstJson(_)
        | RExpr::ConstJsonb(_)
        | RExpr::ConstTimestamp(_)
        | RExpr::ConstTimestamptz(_)
        | RExpr::ConstTime(_)
        | RExpr::ConstDate(_)
        | RExpr::ConstInterval(_)
        | RExpr::ConstArray(_)
        | RExpr::ConstRange(_)
        // A DateClock leaf references no outer column.
        | RExpr::DateClock { .. }
        | RExpr::ConstNull => false,
    }
}

/// The bound expressions of one resolved subscript spec (an index, or a slice's present
/// lower/upper bounds) — for the RExpr tree walkers.
pub(crate) fn subscript_bounds(s: &RSubscript) -> Vec<&RExpr> {
    match s {
        RSubscript::Index(i) => vec![i],
        RSubscript::Slice { lower, upper } => lower
            .iter()
            .chain(upper.iter())
            .map(|b| b.as_ref())
            .collect(),
    }
}

/// Collect the combined-row columns an expression **statically references** — the touched set
/// (cost.md §3 "The touched set"; large-values.md §14). Depth bookkeeping mirrors
/// `rexpr_references_outer`: walking the target plan's own clauses is depth 0 (a `Column`
/// touches); inside a nested subquery a `Column` indexes the subquery's own row (ignored) and an
/// `OuterColumn { level == depth }` is a correlated reference back into the target scope
/// (touches). Purely syntactic — a never-taken CASE branch still touches — so the set is
/// deterministic and cross-core identical (a §8 contract).
pub(crate) fn collect_touched(e: &RExpr, depth: usize, touched: &mut [bool]) {
    collect_touched_mode(e, depth, touched, DirectReads::All);
}

#[derive(Clone, Copy)]
enum DirectReads<'a> {
    All,
    None,
    Bodies(&'a dyn Fn(usize, Option<ScalarFunc>) -> bool),
}

pub(super) fn collect_body_reads(
    e: &RExpr,
    depth: usize,
    touched: &mut [bool],
    metadata: impl Fn(usize, Option<ScalarFunc>) -> bool,
) {
    collect_touched_mode(e, depth, touched, DirectReads::Bodies(&metadata));
}

/// The columns of the target scope (depth 0) that a nested subquery reads: [`collect_touched`]
/// without the scope's own direct column references. A correlated subquery reads such an outer
/// value into its own scan bounds without evaluating it, so an eager-lane buffer treats it as a key
/// column (spec/design/large-values.md §16; impl/go `markNestedReads`).
pub(crate) fn collect_nested_reads(e: &RExpr, touched: &mut [bool]) {
    collect_touched_mode(e, 0, touched, DirectReads::None);
}

/// Nested reads always retain their full input. At depth zero a built-in
/// can consume a direct column's metadata in place (large-values.md §20).
fn collect_touched_mode(e: &RExpr, depth: usize, touched: &mut [bool], direct: DirectReads<'_>) {
    if depth == 0
        && let DirectReads::Bodies(metadata) = direct
    {
        match e {
            RExpr::ScalarFunc { func, args, .. }
                if let [RExpr::Column(c)] = args.as_slice()
                    && metadata(*c, Some(*func)) =>
            {
                return;
            }
            RExpr::IsNull { operand, .. }
                if let RExpr::Column(c) = operand.as_ref()
                    && metadata(*c, None) =>
            {
                return;
            }
            _ => {}
        }
    }
    match e {
        RExpr::Column(i) => {
            // A `Column` index beyond the real columns is a SYNTHETIC slot (an aggregate or window
            // result, spec/design/window.md §5.1), not a table column — it touches no stored data,
            // so the bound check skips it rather than panicking.
            if !matches!(direct, DirectReads::None) && depth == 0 && *i < touched.len() {
                touched[*i] = true;
            }
        }
        RExpr::OuterColumn { level, index } => {
            // A correlated reference into the scope we are collecting for (its frame is `depth` levels
            // up). The index is a slot in that target scope's combined row; bounds-checked like the
            // Column case. Callers collect at the depth matching the reference's level — a correlated
            // subquery at its nesting depth, a LATERAL SRF arg at depth 1 (its sibling frame).
            if *level == depth && depth > 0 && *index < touched.len() {
                touched[*index] = true;
            }
        }
        RExpr::Subquery { plan, lhs, .. } => {
            if let Some(l) = lhs {
                collect_touched_mode(l, depth, touched, direct);
            }
            collect_touched_plan(plan, depth + 1, touched);
        }
        RExpr::InValues { lhs, .. } => collect_touched_mode(lhs, depth, touched, direct),
        RExpr::InitPlan { slot, lhs } => {
            if let Some(l) = lhs {
                collect_touched_mode(l, depth, touched, direct);
            }
            collect_touched_plan(&slot.plan, depth + 1, touched);
        }
        RExpr::Quantified { lhs, array, .. }
        | RExpr::WidthBucketArray {
            operand: lhs,
            thresholds: array,
            ..
        } => {
            collect_touched_mode(lhs, depth, touched, direct);
            collect_touched_mode(array, depth, touched, direct);
        }
        RExpr::Cast { inner, .. } | RExpr::ArrayCast { inner, .. } | RExpr::CompositeCast { inner, .. } | RExpr::RowFloat { inner, .. } | RExpr::DomainCoerce { inner, .. } | RExpr::AssignCoerce { inner, .. } | RExpr::HostTypmod { inner, .. } => {
            collect_touched_mode(inner, depth, touched, direct)
        }
        RExpr::Neg { operand, .. } => collect_touched_mode(operand, depth, touched, direct),
        RExpr::Not(x, _) => collect_touched_mode(x, depth, touched, direct),
        RExpr::Casing { arg, .. } => collect_touched_mode(arg, depth, touched, direct),
        RExpr::AtTimeZone { zone, value, .. } => {
            collect_touched_mode(zone, depth, touched, direct);
            collect_touched_mode(value, depth, touched, direct);
        }
        RExpr::DateTrunc {
            unit, value, zone, ..
        } => {
            collect_touched_mode(unit, depth, touched, direct);
            collect_touched_mode(value, depth, touched, direct);
            if let Some(z) = zone {
                collect_touched_mode(z, depth, touched, direct);
            }
        }
        RExpr::Extract { value, .. } => collect_touched_mode(value, depth, touched, direct),
        RExpr::DateConvert { inner, .. } => collect_touched_mode(inner, depth, touched, direct),
        RExpr::Arith { lhs, rhs, .. }
        | RExpr::Compare { lhs, rhs, .. }
        | RExpr::Distinct { lhs, rhs, .. }
        | RExpr::Like { lhs, rhs, .. }
        | RExpr::Regex { lhs, rhs, .. } => {
            collect_touched_mode(lhs, depth, touched, direct);
            collect_touched_mode(rhs, depth, touched, direct);
        }
        RExpr::JsonGet { base, arg, .. }
        | RExpr::JsonHasKey { base, arg, .. }
        | RExpr::JsonDelete { base, arg, .. } => {
            collect_touched_mode(base, depth, touched, direct);
            collect_touched_mode(arg, depth, touched, direct);
        }
        RExpr::JsonContains { a, b } | RExpr::JsonConcat { a, b } => {
            collect_touched_mode(a, depth, touched, direct);
            collect_touched_mode(b, depth, touched, direct);
        }
        RExpr::And(l, r, _) | RExpr::Or(l, r, _) => {
            collect_touched_mode(l, depth, touched, direct);
            collect_touched_mode(r, depth, touched, direct);
        }
        RExpr::InList(operands) => {
            for o in operands {
                collect_touched_mode(o, depth, touched, direct);
            }
        }
        RExpr::IsNull { operand, .. }
        | RExpr::IsJson { operand, .. }
        | RExpr::IsBoolean { operand, .. }
        | RExpr::JsonCtor { operand, .. } => collect_touched_mode(operand, depth, touched, direct),
        RExpr::Case { arms, els, .. } => {
            for (c, r) in arms {
                collect_touched_mode(c, depth, touched, direct);
                collect_touched_mode(r, depth, touched, direct);
            }
            collect_touched_mode(els, depth, touched, direct);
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
                collect_touched_mode(a, depth, touched, direct);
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
            collect_touched_mode(ctx, depth, touched, direct);
            collect_touched_mode(path, depth, touched, direct);
            for p in passing
                .iter()
                .chain(on_empty_default.as_deref())
                .chain(on_error_default.as_deref())
            {
                collect_touched_mode(p, depth, touched, direct);
            }
        }
        RExpr::Row(fields) | RExpr::Array { elems: fields, .. } => {
            for f in fields {
                collect_touched_mode(f, depth, touched, direct);
            }
        }
        RExpr::Field { base, .. } => collect_touched_mode(base, depth, touched, direct),
        RExpr::Subscript {
            base, subscripts, ..
        } => {
            collect_touched_mode(base, depth, touched, direct);
            for e in subscripts.iter().flat_map(subscript_bounds) {
                collect_touched_mode(e, depth, touched, direct);
            }
        }
        RExpr::Param(_)
        | RExpr::ConstInt(..)
        | RExpr::ConstBool(_)
        | RExpr::ConstText(_)
        | RExpr::ConstBpchar(_)
        | RExpr::ConstDecimal(_)
        | RExpr::ConstFloat32(_)
        | RExpr::ConstFloat64(_)
        | RExpr::ConstEnum(_)
        | RExpr::ConstHost(_)
        | RExpr::ConstJsonPath(_)
        | RExpr::ConstJson(_)
        | RExpr::ConstJsonb(_)
        | RExpr::ConstTimestamp(_)
        | RExpr::ConstTimestamptz(_)
        | RExpr::ConstTime(_)
        | RExpr::ConstDate(_)
        | RExpr::ConstInterval(_)
        | RExpr::ConstArray(_)
        | RExpr::ConstRange(_)
        // A DateClock leaf touches no stored column.
        | RExpr::DateClock { .. }
        | RExpr::ConstNull => {}
    }
}

/// The number of grouping sets a single GROUP BY term expands to, saturating well below `usize::MAX`
/// so a huge `CUBE` cannot overflow the product before the `MAX_GROUPING_SETS` limit check.
pub(crate) fn group_item_set_count(item: &GroupItem) -> usize {
    match item {
        GroupItem::Set(_) => 1,
        GroupItem::Rollup(groups) => groups.len() + 1,
        // CUBE of n column groups is 2ⁿ; clamp the exponent so the shift can't overflow.
        GroupItem::Cube(groups) => {
            if groups.len() >= 20 {
                usize::MAX >> 1
            } else {
                1usize << groups.len()
            }
        }
        GroupItem::GroupingSets(elems) => elems
            .iter()
            .map(group_item_set_count)
            .fold(0usize, |a, c| a.saturating_add(c)),
    }
}

/// Expand a single GROUP BY term into its list of grouping sets, each a list of column `Expr`s
/// (`ROLLUP`/`CUBE`/`GROUPING SETS` and nesting — spec/design/aggregates.md §12). The per-set column
/// order is the textual order; the set order is deterministic and identical across cores (tests
/// compare the row multiset with `rowsort`).
pub(crate) fn expand_group_item(item: &GroupItem) -> Vec<Vec<&Expr>> {
    match item {
        GroupItem::Set(cols) => vec![cols.iter().collect()],
        // ROLLUP(g1..gn): the prefixes longest-first down to the empty set — n+1 sets.
        GroupItem::Rollup(groups) => (0..=groups.len())
            .rev()
            .map(|k| groups[..k].iter().flatten().collect())
            .collect(),
        // CUBE(g1..gn): every subset of the column groups — 2ⁿ sets (bit i = include group i).
        GroupItem::Cube(groups) => (0..(1usize << groups.len()))
            .map(|mask| {
                let mut s: Vec<&Expr> = Vec::new();
                for (i, g) in groups.iter().enumerate() {
                    if mask & (1usize << i) != 0 {
                        s.extend(g.iter());
                    }
                }
                s
            })
            .collect(),
        // GROUPING SETS(e1..en): the concatenation of each element's expansion.
        GroupItem::GroupingSets(elems) => elems.iter().flat_map(expand_group_item).collect(),
    }
}

/// Expand a whole GROUP BY clause into its grouping sets: the cross-product of the top-level terms'
/// expansions (`GROUP BY a, ROLLUP(b,c)` → `{(a,b,c),(a,b),(a)}`). An empty clause yields one empty
/// set (the whole-table grand total). Aborts `54001` if the expansion exceeds `MAX_GROUPING_SETS`.
pub(crate) fn expand_group_by(items: &[GroupItem]) -> Result<Vec<Vec<&Expr>>> {
    let mut total: usize = 1;
    for it in items {
        total = total.saturating_mul(group_item_set_count(it));
    }
    if total > MAX_GROUPING_SETS {
        return Err(EngineError::new(
            SqlState::StatementTooComplex,
            format!("too many grouping sets (the limit is {MAX_GROUPING_SETS})"),
        ));
    }
    let mut acc: Vec<Vec<&Expr>> = vec![Vec::new()];
    for it in items {
        let exp = expand_group_item(it);
        let mut next: Vec<Vec<&Expr>> = Vec::with_capacity(acc.len() * exp.len().max(1));
        for a in &acc {
            for s in &exp {
                let mut combined = a.clone();
                combined.extend(s.iter().copied());
                next.push(combined);
            }
        }
        acc = next;
    }
    Ok(acc)
}

/// The resolution of one `GROUP BY` grouping term (aggregates.md §15): either an input COLUMN at a
/// flat row index, or a key to materialize: its resolved node, type, identity and collation derivation
/// (`None` for a non-collatable type).
pub(crate) enum GroupKeyResolved {
    Column(usize),
    Expr {
        node: RExpr,
        ty: ResolvedType,
        key: GroupKey,
        deriv: Deriv,
    },
}

/// Output row `j` of a columnar emission (packed-leaf.md §11 Tracks A2–A4), gathered from the dense
/// lanes. Each emission reads row `j` once, so a lane value moves out on its last use in `proj_cols`
/// rather than being cloned beside the lane; only a column projected more than once is cloned. The
/// lanes' query-memory charge is a held total, so moving values out changes no charge.
pub(crate) fn take_columnar_row(cols: &mut [Vec<Value>], proj_cols: &[usize], j: usize) -> Row {
    let mut out = Vec::with_capacity(proj_cols.len());
    for (k, &c) in proj_cols.iter().enumerate() {
        if proj_cols[k + 1..].contains(&c) {
            out.push(cols[c][j].clone());
        } else {
            out.push(std::mem::replace(&mut cols[c][j], Value::Null));
        }
    }
    out
}
