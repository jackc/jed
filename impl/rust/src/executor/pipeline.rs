//! Pull a chain of inline SELECTs into a window or aggregate (cost.md §3).
use super::explain_exec::{select_actual_rel_node, select_actual_root_node};
use super::*;
mod chain;
pub(super) use chain::indexed;
pub(crate) use chain::{GroupOutput, common, direct};
mod fixed;
pub(super) use chain::{Word, WordProjection, integer_tag};
pub(super) use fixed::{DECIMAL_GROUP_BOUND, IntegerSum, checked_integer};
mod owned;
mod positions;
pub(super) mod resident;
pub(crate) use positions::window_positions;
mod predicate;
pub(super) mod selection;
pub(crate) use owned::CteBuffer;
/// Logical columns at a producer boundary. Slots are borrowed, and
/// the position vector orders just the survivors of this window. Each
/// fixed-width slot preserves its unconverted bits and separate validity.
/// An unrequested logical column has no slot, including on a slow suffix.
#[derive(Clone, Copy)]
enum BoundSlot {
    Word(usize),
    Payload(usize),
}

// Only payload slots need access to the producer. Keep its descriptor
// once per window, outside the column view passed through the fold.
#[derive(Clone, Copy)]
enum PayloadSource<'a> {
    Leaf(&'a crate::pmap::Node, usize),
    Owned(&'a chain::Mixed, &'a owned::Block, usize),
    Joined(resident::Window<'a>),
}

#[derive(Clone, Copy)]
pub(super) struct BoundColumns<'a> {
    columns: &'a [&'a [Option<i64>]],
    slots: &'a [Option<BoundSlot>],
    payload: Option<&'a PayloadSource<'a>>,
    pub rows: &'a [u8],
    pub types: &'a [ColType],
}

impl BoundColumns<'_> {
    #[inline]
    pub fn get(self, c: usize, i: usize) -> Option<i64> {
        let BoundSlot::Word(slot) = self.slots[c]? else {
            return None;
        };
        self.columns[slot][self.rows[i] as usize]
    }

    pub fn present(self, c: usize, i: usize) -> bool {
        let row = self.rows[i] as usize;
        match self.slots[c] {
            Some(BoundSlot::Payload(c)) => match *self.payload.unwrap() {
                PayloadSource::Joined(_) => self.columns[c][row].is_some(),
                PayloadSource::Leaf(node, start) => !node.col_is_null(start + row, c),
                PayloadSource::Owned(_, block, _) => block[c][row].is_some(),
            },
            Some(BoundSlot::Word(slot)) => self.columns[slot][row].is_some(),
            None => false,
        }
    }

    pub fn decimal(self, c: usize, i: usize) -> Result<Option<Decimal>> {
        let Some(BoundSlot::Payload(source)) = self.slots[c] else {
            unreachable!("bound decimal slot")
        };
        if let PayloadSource::Owned(m, _, b) = *self.payload.unwrap() {
            return Ok(m.decimal(source, b, self.rows[i] as usize));
        }
        Ok(match self.value(c, i)? {
            Value::Decimal(d) => Some(d),
            _ => None,
        })
    }

    pub fn value(self, c: usize, i: usize) -> Result<Value> {
        if let Some(BoundSlot::Payload(source)) = self.slots[c] {
            let row = self.rows[i] as usize;
            return match *self.payload.unwrap() {
                PayloadSource::Joined(window) => Ok(window.value(source, row, &self.types[c])),
                PayloadSource::Leaf(node, start) => node.col_at_resolved(start + row, source),
                PayloadSource::Owned(m, block, b) => Ok(m.value(source, b, row, &block[source])),
            };
        }
        Ok(match self.get(c, i) {
            None => Value::Null,
            Some(x) => match &self.types[c] {
                ColType::Host(h) => crate::host_type::host_int_value_of(&h.entry, x),
                ty => Word::bind(ty).map_or(Value::Int(x), |w| w.value(x)),
            },
        })
    }
}

const INTEGER_BATCH: usize = 256;

// A single reader with a finite LIMIT can pull behind a MATERIALIZED
// pushdown fence (cte.md §3). No other reader may need to rewind it.
pub(super) fn single_reader_limit(primary: CtePrimary, name: &str, plan: &QueryPlan) -> bool {
    let (CtePrimary::Body(CteBody::Query(q)), QueryPlan::Select(body)) = (primary, plan) else {
        return false;
    };
    let QueryExpr::Select(s) = q else {
        return false;
    };
    s.from
        .as_ref()
        .is_some_and(|t| is_plain_relation(t) && t.name == name && !t.lateral)
        && s.limit.is_some()
        && !s.distinct
        && s.order_by.is_empty()
        && s.joins.is_empty()
        && s.group_by.is_empty()
        && s.having.is_none()
        && !body.is_agg
        && simple(body)
        && body.phys.rel_bounds.len() == 1
        && scan_base(body)
        && count_self_refs_query(q, name) == 1
}

fn scan_base(body: &SelectPlan) -> bool {
    let base = &body.rels[0];
    base.derived.is_none()
        && base.srf.is_none()
        && base.cte.is_none()
        && (body.order.is_empty() || body.phys.pk_ordered)
        && matches!(body.phys.rel_bounds[0], None | Some(ScanBound::Pk(_)))
}

fn simple(plan: &SelectPlan) -> bool {
    plan.rels.len() == 1
        && plan.joins.is_empty()
        && !plan.has_window
        && !plan.distinct
        && plan.distinct_on == 0
        && plan.phys.nearest.is_none()
        && !plan.where_contradiction()
        && plan.filter.get().is_none_or(discard_safe)
        && (plan.is_agg || plan.projections.iter().all(discard_safe))
        && !calls_host_function(plan)
}

fn aggregate_eligible(plan: &SelectPlan, body: &SelectPlan) -> bool {
    plan.group_sets.len() == 1
        && plan.group_sets[0].key_cols == plan.group_keys
        && plan.group_sets[0].slot_src.len() == plan.group_keys.len()
        && plan.group_keys.iter().enumerate().all(|(i, &col)| {
            if plan.group_sets[0].slot_src[i] != Some(i) {
                return false;
            }
            if let Some(t) = body.column_types.get(col) {
                return group_lane_result(t);
            }
            let j = col - body.column_types.len();
            plan.group_expr_types.get(j).is_some_and(group_lane_result)
                && discard_safe(&plan.group_exprs[j])
        })
        && plan.grouping_specs.is_empty()
        && !plan.agg_specs.is_empty()
        && plan.agg_specs.iter().all(direct_fold_spec)
}

// The cursor owns positions, never references into its caller's plan.
// Rebind the borrowed plans once per aggregate drive or external pull.
#[derive(Default)]
struct Stage {
    scanned: usize,
    kept: usize,
    emitted: usize,
    skip: i64,
    left: Option<i64>,
    cost: i64,
    filter_cost: i64,
}
struct Producer<'a> {
    plan: &'a SelectPlan,
    frame: Option<usize>,
    filter: Option<FilterChain<'a>>,
}

fn producers(mut plan: &SelectPlan) -> Vec<Producer<'_>> {
    let mut inputs = Vec::new();
    let mut frame = None;
    while let Some(QueryPlan::Select(body)) = plan.rels[0].derived.as_deref() {
        frame = plan.rels[0].cte.or(frame);
        let filter = if body.rels[0].derived.is_some() {
            body.post_join_filter()
        } else {
            None
        };
        inputs.push(Producer {
            plan: body,
            frame,
            filter,
        });
        plan = body;
    }
    inputs.reverse();
    inputs
}

#[derive(Default)]
pub(crate) struct Pipeline {
    scan: Option<crate::storage::StoreScan>,
    window: Option<chain::Window>,
    typed_prefix: usize,
    row: Row,
    input: Row,
    stages: Vec<Stage>,
    scratch: Row,
    skip: i64,
    left: i64,
    scan_cost: i64,
    filter_cost: i64,
    producer_cost: i64,
    consumer_filter: i64,
    consumer_kept: usize,
}

fn pipeline_child<'a>(parent: &'a SelectPlan, ctes: CteCtx) -> Option<&'a SelectPlan> {
    let rel = &parent.rels[0];
    let Some(QueryPlan::Select(body)) = rel.derived.as_deref() else {
        return None;
    };
    if rel.lateral
        || rel
            .cte
            .is_some_and(|i| ctes.modes[i] != CteMode::Inline || ctes.bindings[i].refs.get() != 1)
        || parent.pushed_filter(0).is_some()
        || body.is_agg
        || !simple(body)
    {
        return None;
    }
    Some(body)
}

impl ActualCostProfile {
    // A producer in a fused pipeline still has its own query frame.
    fn block(
        &mut self,
        plan: &SelectPlan,
        scan: i64,
        filter: i64,
        total: i64,
        (scanned, kept, emitted): (usize, usize, usize),
    ) {
        let root = select_actual_root_node(plan);
        let leaf = select_actual_rel_node(&plan.rels[0]);
        if root != leaf {
            self.record(leaf, scan).scan(scanned);
        }
        if plan.has_post_join_filter() && root != "Filter" {
            self.record_parent("Filter".into(), scan + filter)
                .rows(scanned, kept);
        }
        self.record_parent(root, total).emitted(emitted);
    }
}

impl Pipeline {
    pub(crate) fn open(
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Option<Box<Self>>> {
        if plan.rels.len() != 1
            || (!plan.is_agg && (plan.limit.is_none() || !plan.order.is_empty()))
        {
            return Ok(None);
        }
        let mut parent = plan;
        loop {
            let Some(body) = pipeline_child(parent, env.ctes) else {
                return Ok(None);
            };
            let base = &body.rels[0];
            if base.derived.is_none() {
                if !scan_base(body) {
                    return Ok(None);
                }
                break;
            }
            if !body.order.is_empty() {
                return Ok(None);
            }
            parent = body;
        }
        let inputs = producers(plan);
        if !simple(plan) || (plan.is_agg && !aggregate_eligible(plan, inputs.last().unwrap().plan))
        {
            return Ok(None);
        }
        let mut pipe = Box::new(Self {
            left: plan.limit.unwrap_or(0),
            skip: plan.offset.unwrap_or(0),
            stages: inputs
                .iter()
                .map(|input| Stage {
                    skip: input.plan.offset.unwrap_or(0),
                    left: input.plan.limit,
                    ..Stage::default()
                })
                .collect(),
            ..Self::default()
        });
        if plan.is_agg || pipe.left > 0 {
            for (stage, input) in pipe.stages.iter_mut().zip(&inputs).rev() {
                let start = meter.accrued;
                env.exec
                    .run_block_bound_inits(input.plan, env.params, env.ctes, meter)?;
                stage.cost = meter.accrued - start;
            }
            let start = meter.accrued;
            let body = inputs[0].plan;
            let base = &body.rels[0];
            let outer = inputs[0].frame.map_or(env.outer, |i| env.ctes.outers[i]);
            let bound = match &body.phys.rel_bounds[0] {
                Some(ScanBound::Pk(bp)) => build_key_bound(bp, env.params, outer, &[]),
                _ => Some(KeyBound::unbounded()),
            };
            if let Some(bound) = bound {
                let store = env.exec.store_scoped(base.db.as_deref(), &base.table_name);
                let (pages, slabs) = store.overlap_scan_units(&bound, &body.rel_masks[0])?;
                meter.charge_fetch_block(pages, slabs, store.point_fetches(&bound));
                pipe.scan = Some(store.store_scan(bound, body.phys.pk_reverse));
                if !plan.is_agg {
                    pipe.window = chain::Window::bind(&inputs, plan, store.col_types());
                }
            }
            pipe.scan_cost = pipe.stages[0].cost + meter.accrued - start;
            pipe.producer_cost = pipe.scan_cost;
        }
        Ok(Some(pipe))
    }

    fn next_input(
        &mut self,
        inputs: &[Producer<'_>],
        env: &EvalEnv,
        filter: Option<&FilterChain<'_>>,
        meter: &mut Meter,
    ) -> Result<bool> {
        let Some(scan) = &mut self.scan else {
            return Ok(false);
        };
        let body = inputs[0].plan;
        let inner = EvalEnv {
            outer: inputs[0].frame.map_or(env.outer, |i| env.ctes.outers[i]),
            ..*env
        };
        let (leaf, stages) = self.stages.split_first_mut().unwrap();
        'pull: while leaf.left != Some(0) && stages.iter().all(|s| s.left != Some(0)) {
            if !scan.next_row_into(&mut self.row)? {
                break;
            }
            let start = meter.accrued;
            meter.checkpoint()?;
            meter.charge(COSTS.storage_row_read);
            scan.resolve_columns(&mut self.row, &body.rel_masks[0])?;
            self.scan_cost += COSTS.storage_row_read;
            let pass = match body.filter.get() {
                Some(f) => f.eval_filter(&self.row, &inner, meter)?,
                None => true,
            };
            self.filter_cost += meter.accrued - start - COSTS.storage_row_read;
            leaf.scanned += 1;
            leaf.kept += usize::from(pass);
            if !pass || leaf.skip > 0 {
                if pass {
                    leaf.skip -= 1;
                }
                self.producer_cost += meter.accrued - start;
                continue;
            }
            if let Some(n) = &mut leaf.left {
                *n -= 1;
            }
            project_into(body, &self.row, &inner, meter, &mut self.input)?;
            leaf.emitted += 1;
            self.producer_cost += meter.accrued - start;
            for (stage, input) in stages.iter_mut().zip(&inputs[1..]) {
                stage.scanned += 1;
                let local = EvalEnv {
                    outer: input.frame.map_or(env.outer, |i| env.ctes.outers[i]),
                    ..*env
                };
                if let Some(f) = &input.filter {
                    let start = meter.accrued;
                    let keep = f.eval_filter(&self.input, &local, meter)?;
                    stage.filter_cost += meter.accrued - start;
                    if !keep {
                        continue 'pull;
                    }
                }
                stage.kept += 1;
                if stage.skip > 0 {
                    stage.skip -= 1;
                    continue 'pull;
                }
                if let Some(left) = &mut stage.left {
                    *left -= 1;
                }
                let start = meter.accrued;
                meter.checkpoint()?;
                project_into(input.plan, &self.input, &local, meter, &mut self.scratch)?;
                stage.emitted += 1;
                std::mem::swap(&mut self.input, &mut self.scratch);
                stage.cost += meter.accrued - start;
            }
            if let Some(f) = filter {
                let before = meter.accrued;
                let keep = f.eval_filter(&self.input, env, meter)?;
                self.consumer_filter += meter.accrued - before;
                if !keep {
                    continue;
                }
            }
            self.consumer_kept += 1;
            return Ok(true);
        }
        Ok(false)
    }

    pub(crate) fn next(
        &mut self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Option<Row>> {
        if let Some(mut window) = self.window.take() {
            let pull = window.next(self, meter)?;
            if let chain::Pull::Emit(row) = pull {
                self.window = Some(window);
                return Ok(Some(row));
            }
            self.typed_prefix = self.stages[0].scanned;
            env.exec
                .observe_path("project/typed", self.typed_prefix as i64, 0, -1);
            if matches!(pull, chain::Pull::End) {
                self.window = Some(window);
                return Ok(None);
            }
            // Only the current position was declined. Continue with the
            // committed producer and consumer windows, including OFFSETs.
            env.exec.observe_path("fallback/project", -1, -1, -1);
            window.resume(&mut self.stages, &mut self.skip, &mut self.left);
            self.window = None;
        }
        let inputs = producers(plan);
        let filter = plan.post_join_filter();
        while self.left > 0 && self.next_input(&inputs, env, filter.as_ref(), meter)? {
            if self.skip > 0 {
                self.skip -= 1;
                continue;
            }
            self.left -= 1;
            meter.checkpoint()?;
            let mut output = Vec::with_capacity(plan.projections.len());
            project_into(plan, &self.input, env, meter, &mut output)?;
            return Ok(Some(output));
        }
        if env.exec.paths.is_some() {
            let rows = (self.stages[0].scanned - self.typed_prefix) as i64;
            env.exec.observe_path("scan/stream", rows, rows, -1);
            env.exec.observe_path("project/row", rows, -1, -1);
        }
        Ok(None)
    }

    pub(crate) fn aggregate(
        &mut self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Emitter> {
        let inputs = producers(plan);
        if let Some(em) = outline(|| chain::inline(plan, &inputs, env, meter))? {
            return Ok(em);
        }
        if !plan.group_keys.is_empty() {
            let mut table = super::exec_scan::GroupTable::new(env.exec, plan, meter);
            let filter = plan.post_join_filter();
            let mut keys = Vec::with_capacity(plan.group_keys.len());
            while self.next_input(&inputs, env, filter.as_ref(), meter)? {
                meter.checkpoint()?;
                keys.clear();
                for &col in &plan.group_keys {
                    keys.push(if col < self.input.len() {
                        self.input[col].clone()
                    } else {
                        plan.group_exprs[col - self.input.len()].eval(&self.input, env, meter)?
                    });
                }
                table.fold(
                    &mut keys,
                    None,
                    meter,
                    |_, _, _| Ok(false),
                    |i, m| {
                        if let Some(filter) = &plan.agg_specs[i].filter
                            && !filter.eval(&self.input, env, m)?.is_true()
                        {
                            return Ok(None);
                        }
                        m.charge(COSTS.aggregate_accumulate);
                        match &plan.agg_specs[i].operand {
                            None => Ok(Some(Value::Null)),
                            Some(expr) => expr.eval(&self.input, env, m).map(Some),
                        }
                    },
                )?;
            }
            env.exec.observe_row_fold(true, self.consumer_kept);
            if let Some(profile) = env.exec.explain_actual.borrow_mut().as_mut() {
                self.record(plan, profile);
            }
            return env
                .exec
                .emit_lane_groups(plan, table.finish(meter)?, env, meter);
        }
        let mut charge = meter.state_charge();
        if charge.active() {
            charge.reserve(meter, crate::memsize::entry_bytes(&[]))?;
        }
        let mut accs: Vec<_> = plan
            .agg_specs
            .iter()
            .map(|s| Acc::from_spec(s, &env.exec.session.time_zone))
            .collect();
        let filter = plan.post_join_filter();
        if let [input] = inputs.as_slice()
            && plan.agg_specs.iter().all(vectorized_spec_eligible)
        {
            self.fold_integers(plan, input.plan, filter.as_ref(), meter, &mut accs)?;
        }
        while self.next_input(&inputs, env, filter.as_ref(), meter)? {
            meter.checkpoint()?;
            for (a, spec) in accs.iter_mut().zip(&plan.agg_specs) {
                if let Some(filter) = &spec.filter
                    && !filter.eval(&self.input, env, meter)?.is_true()
                {
                    continue;
                }
                meter.charge(COSTS.aggregate_accumulate);
                let v = match &spec.operand {
                    None => Value::Null,
                    Some(e) => e.eval(&self.input, env, meter)?,
                };
                a.fold(v, meter)?;
            }
        }
        env.exec
            .observe_path("aggregate/column", self.consumer_kept as i64, -1, -1);
        if let Some(profile) = env.exec.explain_actual.borrow_mut().as_mut() {
            self.record(plan, profile);
        }
        let group = accs
            .into_iter()
            .map(|a| a.finalize(None))
            .collect::<Result<Row>>()?;
        charge.release_all();
        meter.admit_row(&group)?;
        env.exec.order_aggregate_rows(plan, vec![group], env, meter)
    }

    pub(crate) fn record(&self, plan: &SelectPlan, profile: &mut ActualCostProfile) {
        let inputs = producers(plan);
        for _ in &inputs {
            profile.begin_frame();
        }
        let mut total = self.scan_cost;
        for (i, (input, stage)) in inputs.iter().zip(&self.stages).enumerate() {
            let body = input.plan;
            let scan = total;
            let filter = if i == 0 {
                self.filter_cost
            } else {
                stage.filter_cost
            };
            total = if i == 0 {
                self.producer_cost
            } else {
                total + filter + stage.cost
            };
            profile.block(
                body,
                scan,
                filter,
                total,
                (stage.scanned, stage.kept, stage.emitted),
            );
            profile.end_frame();
        }
        let scanned = self.stages.last().map_or(0, |stage| stage.emitted);
        profile
            .record(select_actual_rel_node(&plan.rels[0]), total)
            .scan(scanned);
        if plan.has_post_join_filter() {
            profile
                .record_parent("Filter".into(), total + self.consumer_filter)
                .rows(scanned, self.consumer_kept);
        }
    }
}

fn project_into(
    plan: &SelectPlan,
    row: &Row,
    env: &EvalEnv,
    meter: &mut Meter,
    out: &mut Row,
) -> Result<()> {
    meter.charge(COSTS.row_produced);
    out.clear();
    for p in &plan.projections {
        out.push(p.eval(row, env, meter)?);
    }
    Ok(())
}

// Bind once, outside the leaf loop. Only built-in integer slots and literals
// have the exact representation and fixed expression costs used here.
#[derive(Clone, Copy)]
pub(super) enum IntegerInput {
    Column(usize, ScalarType),
    Literal(i64),
}

// A power-of-two cache indexed by the top bits of a product can use
// all 64 key bits, even for regularly strided IDs. Always verify the
// original word before accepting a hit.
#[inline]
pub(super) fn integer_bucket(word: i64, buckets: usize) -> usize {
    debug_assert!(buckets.is_power_of_two() && buckets > 1);
    ((word as u64).wrapping_mul(0x9e37_79b9_7f4a_7c15) >> (64 - buckets.ilog2())) as usize
}

// Binding has already authorized the operation. Read an integer operand
// at its stored width, which can differ from a kernel's result width.
// A codec with a stored-range check must still use the validating reader.
pub(super) fn integer_slot(ty: &ColType) -> Option<ScalarType> {
    match ty {
        ColType::Scalar(t) if t.is_integer() => Some(*t),
        ColType::Host(h)
            if h.is_int()
                && !h.entry.preloaded()
                && h.entry.comparable()
                && !h.entry.custom_key()
                && h.entry.stored_valid.is_none()
                && h.entry.stored_range.is_none() =>
        {
            Some(h.carrier())
        }
        _ => None,
    }
}

// Physical reads use the stored carrier. Consumers still bind their
// own operations and output widths against the logical SQL type.
pub(super) fn word_carrier(ty: &ColType) -> Option<ScalarType> {
    match ty {
        ColType::Scalar(t) if t.is_float() || t.is_bool() => Some(*t),
        _ => integer_slot(ty),
    }
}

impl IntegerInput {
    pub(super) fn bind(expr: &RExpr, types: &[ColType]) -> Option<Self> {
        match expr {
            RExpr::Column(i) => Some(Self::Column(*i, integer_slot(types.get(*i)?)?)),
            RExpr::ConstHost(v) => Some(Self::Literal(engine_kernel::kernel_int_arg(v)?)),
            RExpr::ConstInt(n, _) => Some(Self::Literal(*n)),
            _ => None,
        }
    }

    pub(super) fn read(self, node: &crate::pmap::Node, i: usize) -> Option<i64> {
        match self {
            Self::Column(c, ty) => node.integer_at(i, c, ty),
            Self::Literal(n) => Some(n),
        }
    }
}

#[derive(Clone, Copy)]
pub(super) struct IntegerPredicate {
    op: CmpOp,
    rhs: i64,
}

impl IntegerPredicate {
    pub(super) fn new(op: CmpOp, rhs: i64) -> Self {
        Self { op, rhs }
    }

    pub(super) fn bound_column(expr: &RExpr, params: &[Value]) -> Option<(usize, Self)> {
        if let RExpr::Compare {
            op,
            lhs,
            rhs,
            collation: None,
            ..
        } = expr
            && let RExpr::Column(c) = **lhs
            && let RExpr::Param(i) = **rhs
            && let Some(rhs) = engine_kernel::kernel_int_arg(params.get(i)?)
        {
            return Some((c, Self { op: *op, rhs }));
        }
        Self::bind(expr)
    }

    pub(super) fn bind(expr: &RExpr) -> Option<(usize, Self)> {
        let (RExpr::Column(c), test) = Self::comparison(expr)? else {
            return None;
        };
        Some((*c, test))
    }

    pub(super) fn comparison(expr: &RExpr) -> Option<(&RExpr, Self)> {
        let RExpr::Compare {
            op,
            lhs,
            rhs,
            collation: None,
            ..
        } = expr
        else {
            return None;
        };
        let rhs = match &**rhs {
            RExpr::ConstInt(n, _) => *n,
            RExpr::ConstHost(v) => engine_kernel::kernel_int_arg(v)?,
            _ => return None,
        };
        Some((lhs, Self { op: *op, rhs }))
    }

    // In the sign-flipped i32 slot domain every comparison is one
    // wrapping unsigned interval. None means the interval is empty.
    pub(super) fn word_range(&self) -> Option<(u32, u32)> {
        let Ok(x) = i32::try_from(self.rhs) else {
            return self.passes(Some(0)).then_some((0, u32::MAX));
        };
        let k = (x as u32) ^ (1 << 31);
        let top = u32::MAX;
        Some(match self.op {
            CmpOp::Eq => (k, 0),
            CmpOp::Ne => (k.wrapping_add(1), top - 1),
            CmpOp::Lt => (0, k.checked_sub(1)?),
            CmpOp::Le => (0, k),
            CmpOp::Gt => (k.checked_add(1)?, top - k - 1),
            CmpOp::Ge => (k, top - k),
        })
    }

    pub(super) fn passes(&self, x: Option<i64>) -> bool {
        x.is_some_and(|x| match self.op {
            CmpOp::Eq => x == self.rhs,
            CmpOp::Ne => x != self.rhs,
            CmpOp::Lt => x < self.rhs,
            CmpOp::Le => x <= self.rhs,
            CmpOp::Gt => x > self.rhs,
            CmpOp::Ge => x >= self.rhs,
        })
    }

    pub(super) fn cost(&self) -> i64 {
        operator_cost(self.op.op_name())
    }
}

pub(super) struct IntegerProjection {
    left: IntegerInput,
    arithmetic: Option<(ArithOp, IntegerInput, ScalarType)>,
}

impl IntegerProjection {
    fn operation(expr: &RExpr) -> Option<(&RExpr, ArithOp, &RExpr, ScalarType)> {
        match expr {
            RExpr::Arith {
                op,
                lhs,
                rhs,
                result,
                ..
            } if result.is_integer()
                && (matches!(op, ArithOp::Add | ArithOp::Sub | ArithOp::Mul)
                    || matches!((op, &**rhs), (ArithOp::Div | ArithOp::Mod, RExpr::ConstInt(n, _)) if *n != 0 && *n != -1)) =>
            {
                Some((lhs, *op, rhs, *result))
            }
            _ => None,
        }
    }

    pub(super) fn bind(expr: &RExpr, types: &[ColType]) -> Option<Self> {
        let (left, arithmetic) = match Self::operation(expr) {
            Some((lhs, op, rhs, result)) => {
                (lhs, Some((op, IntegerInput::bind(rhs, types)?, result)))
            }
            None => (expr, None),
        };
        Some(Self {
            left: IntegerInput::bind(left, types)?,
            arithmetic,
        })
    }

    pub(super) fn cost(&self) -> i64 {
        self.arithmetic
            .map_or(0, |(op, ..)| operator_cost(op.op_name()))
    }

    // SQL NULL is a value. An error asks the ordered evaluator to report the trap.
    pub(super) fn read(
        &self,
        node: &crate::pmap::Node,
        i: usize,
    ) -> std::result::Result<Option<i64>, ()> {
        self.eval(|input| input.read(node, i))
    }

    // Keep the source reader visible in the per-slot projection loop.
    #[inline(always)]
    pub(super) fn eval(
        &self,
        read: impl Fn(IntegerInput) -> Option<i64>,
    ) -> std::result::Result<Option<i64>, ()> {
        let x = read(self.left);
        let (Some(x), Some((op, right, ty))) = (x, self.arithmetic) else {
            return Ok(x);
        };
        let Some(y) = read(right) else {
            return Ok(None);
        };
        fixed::checked_integer(op, ty, x, y).map(Some)
    }
}

impl Pipeline {
    fn fold_integers(
        &mut self,
        plan: &SelectPlan,
        body: &SelectPlan,
        filter: Option<&FilterChain<'_>>,
        meter: &mut Meter,
        accs: &mut [Acc],
    ) -> Result<()> {
        let Some(scan) = &mut self.scan else {
            return Ok(());
        };
        let [expr] = body.projections.as_slice() else {
            return Ok(());
        };
        if body.limit.is_some()
            || body.offset.is_some()
            || body.phys.pk_reverse
            || !accs.iter().zip(&plan.agg_specs).all(|(a, spec)| {
                matches!(
                    (a, &spec.operand),
                    (Acc::CountStar(_), None)
                        | (Acc::Count(_) | Acc::SumInt { .. }, Some(RExpr::Column(0)))
                )
            })
        {
            return Ok(());
        }
        let types = scan.col_types();
        let source = match body.filter.get() {
            None => None,
            Some(f) => {
                let Some((c, test)) = IntegerPredicate::bind(f) else {
                    return Ok(());
                };
                let Some(t) = types.get(c).and_then(integer_slot) else {
                    return Ok(());
                };
                Some((IntegerInput::Column(c, t), test))
            }
        };
        let residual = match filter {
            None => None,
            Some(f) => {
                let [test] = f.conjuncts.as_slice() else {
                    return Ok(());
                };
                let Some((0, test)) = IntegerPredicate::bind(test) else {
                    return Ok(());
                };
                Some(test)
            }
        };
        let Some(projection) = IntegerProjection::bind(expr, types) else {
            return Ok(());
        };
        let filter_unit = source.as_ref().map_or(0, |(_, test)| test.cost());
        let residual_unit = residual.as_ref().map_or(0, IntegerPredicate::cost);
        let project_unit = COSTS.row_produced + projection.cost();
        let fold_unit = COSTS.aggregate_accumulate * accs.len() as i64;
        let mut values = Vec::with_capacity(INTEGER_BATCH);
        scan.fold_prefix(INTEGER_BATCH, &mut |node, span| {
            meter.checkpoint()?;
            let scanned = span.len() as i64;
            let mut projected = 0;
            values.clear();
            for i in span {
                if source
                    .as_ref()
                    .is_some_and(|(input, f)| !f.passes(input.read(node, i)))
                {
                    continue;
                }
                projected += 1;
                let Ok(value) = projection.read(node, i) else {
                    return Ok(false);
                };
                if residual.as_ref().is_none_or(|f| f.passes(value)) {
                    values.push(value);
                }
            }
            let scan_cost = scanned * COSTS.storage_row_read;
            let filter_cost = scanned * filter_unit;
            let producer = scan_cost + filter_cost + projected * project_unit;
            let consumer = projected * residual_unit;
            let rows = values.len() as i64;
            let total = producer + consumer + rows * fold_unit;
            if meter.pending_trips(total) {
                return Ok(false);
            }
            // All SUMs have the same input. Check every prefix before committing
            // any accumulator, including counts that precede SUM in the plan.
            let mut sum = accs.iter().find_map(|a| match a {
                Acc::SumInt { sum, .. } => Some(*sum),
                _ => None,
            });
            let mut count = 0;
            for &v in values.iter().flatten() {
                count += 1;
                if let Some(s) = &mut sum {
                    let Some(next) = s.checked_add(v) else {
                        return Ok(false);
                    };
                    *s = next;
                }
            }
            meter.charge(total);
            self.scan_cost += scan_cost;
            self.filter_cost += filter_cost;
            self.producer_cost += producer;
            self.consumer_filter += consumer;
            for a in &mut *accs {
                match a {
                    Acc::CountStar(n) => *n += rows,
                    Acc::Count(n) => *n += count,
                    Acc::SumInt { sum: s, seen } => {
                        *s = sum.unwrap();
                        *seen |= count > 0;
                    }
                    _ => unreachable!(),
                }
            }
            Ok(true)
        })
    }
}

fn integer_types(plan: &SelectPlan) -> Option<Vec<ColType>> {
    plan.column_types
        .iter()
        .map(|t| match t {
            ResolvedType::Int(t) => Some(ColType::Scalar(*t)),
            _ => None,
        })
        .collect()
}
