//! Fold a packed scan or owned integer blocks through transient SELECT slots.
use super::*;
use crate::costs::{MEMORY_ENTRY, MEMORY_ROW, MEMORY_VALUE};
use std::collections::{HashMap, hash_map::Entry};

#[derive(Clone, Copy)]
enum Source<'a> {
    Leaf(&'a crate::pmap::Node, usize),
    Block(&'a [Vec<Option<i64>>], usize),
    Slots(&'a [Option<i64>]),
}
impl Source<'_> {
    fn read(self, input: IntegerInput) -> Option<i64> {
        let c = match input {
            IntegerInput::Column(c, _) => c,
            IntegerInput::Literal(n) => return Some(n),
        };
        match self {
            Self::Leaf(node, i) => input.read(node, i),
            Self::Block(cols, i) => cols[c][i],
            Self::Slots(slots) => slots[c],
        }
    }
}

struct Test(IntegerProjection, IntegerPredicate);

impl Test {
    fn bind(plan: &SelectPlan, types: &[ColType], leaf: bool) -> Option<Option<Self>> {
        // Only the leaf evaluates the full WHERE. A higher stage may
        // already have pushed some or all of its tests into its child.
        let expr = if leaf {
            let Some(expr) = plan.filter.get() else {
                return Some(None);
            };
            expr
        } else {
            let Some(filter) = plan.post_join_filter() else {
                return Some(None);
            };
            let [expr] = filter.conjuncts.as_slice() else {
                return None;
            };
            *expr
        };
        let (lhs, cmp) = IntegerPredicate::comparison(expr)?;
        Some(Some(Self(IntegerProjection::bind(lhs, types)?, cmp)))
    }
    fn passes(&self, row: Source, pending: &mut i64) -> std::result::Result<bool, ()> {
        *pending += self.0.cost() + self.1.cost();
        Ok(self.1.passes(self.0.eval(|x| row.read(x))?))
    }
}

struct Project {
    test: Option<Test>,
    skip: i64,
    left: i64,
    matches: i64,
    count: i64,
    unit: i64,
    exprs: Vec<IntegerProjection>,
    slots: Vec<Option<i64>>,
}

impl Project {
    fn bind(plan: &SelectPlan, types: &[ColType], leaf: bool) -> Option<Self> {
        let exprs = plan
            .projections
            .iter()
            .map(|e| IntegerProjection::bind(e, types))
            .collect::<Option<Vec<_>>>()?;
        Some(Self {
            test: Test::bind(plan, types, leaf)?,
            skip: plan.offset.unwrap_or_default(),
            left: plan.limit.unwrap_or(i64::MAX),
            matches: 0,
            count: 0,
            unit: COSTS.row_produced + exprs.iter().map(IntegerProjection::cost).sum::<i64>(),
            slots: vec![None; exprs.len()],
            exprs,
        })
    }
}

#[derive(Clone, Copy)]
enum Fold {
    Star,
    Count(usize),
    Sum(usize),
    Min(usize),
    Max(usize),
}
impl Fold {
    fn bind(spec: &AggSpec) -> Option<Self> {
        if !vectorized_spec_eligible(spec) {
            return None;
        }
        match (&spec.plan, &spec.operand) {
            (AggPlan::CountStar, None) => Some(Self::Star),
            (AggPlan::Count, Some(RExpr::Column(c))) => Some(Self::Count(*c)),
            (AggPlan::SumInt, Some(RExpr::Column(c))) => Some(Self::Sum(*c)),
            (AggPlan::Min, Some(RExpr::Column(c))) => Some(Self::Min(*c)),
            (AggPlan::Max, Some(RExpr::Column(c))) => Some(Self::Max(*c)),
            _ => None,
        }
    }
}

struct Group {
    key: Option<i64>,
    values: Vec<Option<i64>>,
}

// Logical resident phases. An owned reader has an eager input and, when
// bounded, separate filtered, creation-order and output spools (memory.md §6).
struct Budget {
    work: Option<i64>,
    reference: i64,
    original: i64,
    input_width: i64,
    state: i64,
    output: i64,
    held: i64,
}
impl Budget {
    fn admit(&mut self, meter: &Meter, bytes: i64) -> bool {
        if bytes <= self.held {
            return true;
        }
        if !meter.query.try_reserve(bytes - self.held) {
            return false;
        }
        self.held = bytes;
        true
    }
    fn groups(&mut self, meter: &Meter, n: i64) -> bool {
        let state = n * self.state;
        if self.work.is_some_and(|w| state > w) {
            return false;
        }
        self.admit(meter, state)
    }
    fn reader(&mut self, meter: &Meter, stage: Option<&Project>, kept: i64, n: i64) -> bool {
        let input = match stage {
            Some(s) => {
                let size = s.count * self.input_width;
                if !self.admit(meter, s.matches * self.reference + size) {
                    return false;
                }
                size
            }
            None => self.original,
        };
        let filtered = kept * self.input_width;
        let output = n * self.output;
        let state = n * self.state;
        if let Some(w) = self.work {
            input <= w
                && output <= w
                && self.admit(meter, input + filtered)
                && self.admit(
                    meter,
                    filtered + state + n * (MEMORY_ROW + MEMORY_VALUE) + output,
                )
        } else {
            // The eager fold replaces one fixed-size entry at a time.
            self.admit(meter, filtered + state.max(output))
        }
    }
}

struct Chain {
    stages: Vec<Project>,
    test: Option<Test>,
    key: Option<usize>,
    folds: Vec<Fold>,
    index: HashMap<Option<i64>, usize>,
    groups: Vec<Group>,
    budget: Budget,
    kept: i64,
    done: bool,
}

impl Chain {
    fn bind(
        plan: &SelectPlan,
        producers: &[&SelectPlan],
        types: &[ColType],
        db: &Engine,
        data: Option<&owned::IntegerBlocks>,
    ) -> Option<Self> {
        if plan.group_keys.len() > 1
            || !plan.group_exprs.is_empty()
            || plan.agg_specs.is_empty()
            || db.explain_actual.borrow().is_some()
        {
            return None;
        }
        let folds = plan
            .agg_specs
            .iter()
            .map(Fold::bind)
            .collect::<Option<Vec<_>>>()?;
        let mut stages = Vec::new();
        let mut projected = None;
        for p in producers {
            stages.push(Project::bind(
                p,
                projected.as_deref().unwrap_or(types),
                data.is_none() && projected.is_none(),
            )?);
            projected = Some(integer_types(p)?);
        }
        let schema = projected.as_deref().unwrap_or(types);
        let test = Test::bind(plan, schema, false)?;
        let key = plan.group_keys.first().copied();
        let width = plan.group_keys.len();
        let work = (key.is_some() && db.blocking_spill_eligible(plan))
            .then_some(db.session.work_mem as i64);
        let state = if work.is_some() {
            blocking_spill::lane_group_base_bytes(&plan.agg_specs, &db.session.time_zone, width)
        } else {
            MEMORY_ENTRY + width as i64 * MEMORY_VALUE
        };
        let budget = Budget {
            work,
            state,
            held: 0,
            reference: data.map_or(0, |d| d.row_bytes),
            original: data.map_or(0, |d| d.row_bytes * d.len as i64),
            input_width: MEMORY_ROW + schema.len() as i64 * MEMORY_VALUE,
            output: MEMORY_ROW + (width + folds.len()) as i64 * MEMORY_VALUE,
        };
        Some(Self {
            stages,
            test,
            key,
            folds,
            index: HashMap::new(),
            groups: Vec::new(),
            budget,
            kept: 0,
            done: false,
        })
    }

    fn create(
        groups: &mut Vec<Group>,
        folds: &[Fold],
        budget: &mut Budget,
        key: Option<i64>,
        meter: &Meter,
    ) -> std::result::Result<usize, ()> {
        let at = groups.len();
        if !budget.groups(meter, at as i64 + 1) {
            return Err(());
        }
        let values = folds
            .iter()
            .map(|op| matches!(op, Fold::Star | Fold::Count(_)).then_some(0))
            .collect();
        groups.push(Group { key, values });
        Ok(at)
    }

    fn push<'a>(
        &'a mut self,
        mut row: Source<'a>,
        pending: &mut i64,
        meter: &Meter,
    ) -> std::result::Result<(), ()> {
        // A materialized reader must still filter after its LIMIT is filled.
        for stage in &mut self.stages {
            if let Some(f) = &stage.test
                && !f.passes(row, pending)?
            {
                return Ok(());
            }
            stage.matches += 1;
            if stage.skip > 0 {
                stage.skip -= 1;
                return Ok(());
            }
            if stage.left == 0 {
                return Ok(());
            }
            stage.left -= 1;
            self.done |= stage.left == 0;
            stage.count += 1;
            *pending += stage.unit;
            for (slot, expr) in stage.slots.iter_mut().zip(&stage.exprs) {
                *slot = expr.eval(|x| row.read(x))?;
            }
            row = Source::Slots(&stage.slots);
        }
        if let Some(test) = &self.test
            && !test.passes(row, pending)?
        {
            return Ok(());
        }
        self.kept += 1;
        let get = |c: usize| match row {
            Source::Slots(cols) => cols[c],
            Source::Block(cols, i) => cols[c][i],
            Source::Leaf(..) => unreachable!(),
        };
        let at = if let Some(c) = self.key {
            let key = get(c);
            match self.index.entry(key) {
                Entry::Occupied(e) => *e.get(),
                Entry::Vacant(e) => {
                    let at =
                        Self::create(&mut self.groups, &self.folds, &mut self.budget, key, meter)?;
                    e.insert(at);
                    at
                }
            }
        } else {
            0
        };
        *pending += self.folds.len() as i64 * COSTS.aggregate_accumulate;
        for (state, op) in self.groups[at].values.iter_mut().zip(&self.folds) {
            match *op {
                Fold::Star => *state = Some(state.unwrap() + 1),
                Fold::Count(c) => *state = Some(state.unwrap() + i64::from(get(c).is_some())),
                Fold::Sum(c) => {
                    if let Some(v) = get(c) {
                        *state = Some(state.unwrap_or(0).checked_add(v).ok_or(())?)
                    }
                }
                Fold::Min(c) => {
                    if let Some(v) = get(c) {
                        *state = Some(state.unwrap_or(v).min(v))
                    }
                }
                Fold::Max(c) => {
                    if let Some(v) = get(c) {
                        *state = Some(state.unwrap_or(v).max(v))
                    }
                }
            }
        }
        Ok(())
    }

    fn finish(self, plan: &SelectPlan, env: &EvalEnv, meter: &mut Meter) -> Result<Emitter> {
        meter.release_query(self.budget.held);
        let mut rows = Vec::new();
        let mut spool = self.budget.work.map(|_| env.exec.blocking_group_spool());
        for g in self.groups {
            meter.poll()?;
            let mut row = Vec::with_capacity(plan.group_keys.len() + g.values.len());
            if self.key.is_some() {
                row.push(g.key.map_or(Value::Null, Value::Int))
            }
            row.extend(
                g.values
                    .into_iter()
                    .map(|v| v.map_or(Value::Null, Value::Int)),
            );
            if let Some(out) = &mut spool {
                out.push(row)?
            } else {
                rows.push(row)
            }
        }
        let result = spool.map_or(
            exec_scan::LaneGroups::Rows(rows),
            exec_scan::LaneGroups::Spool,
        );
        env.exec.emit_lane_groups(plan, result, env, meter)
    }
}

// The original pull cursor is untouched until we know that the entire pure
// fold fits. A declined attempt resumes there, including the ordinary handover.
pub(super) fn inline(
    plan: &SelectPlan,
    inputs: &[Producer],
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Option<Emitter>> {
    let base = inputs[0].plan;
    if base.phys.pk_reverse
        || base.phys.rel_bounds[0].is_some()
        || inputs.iter().any(|p| p.plan.limit == Some(0))
    {
        return Ok(None);
    }
    let rel = &base.rels[0];
    let store = env.exec.store_scoped(rel.db.as_deref(), &rel.table_name);
    let plans: Vec<_> = inputs.iter().map(|p| p.plan).collect();
    let Some(mut fold) = Chain::bind(plan, &plans, store.col_types(), env.exec, None) else {
        return Ok(None);
    };
    let mark = meter.mark();
    if fold.key.is_none()
        && Chain::create(&mut fold.groups, &fold.folds, &mut fold.budget, None, meter).is_err()
    {
        return Ok(None);
    }
    let mut scan = store.store_scan(KeyBound::unbounded(), false);
    let mut declined = false;
    scan.fold_prefix(INTEGER_BATCH, &mut |node, span| {
        meter.poll()?;
        let mut scanned = 0;
        let mut pending = 0;
        for i in span {
            scanned += 1;
            if fold
                .push(Source::Leaf(node, i), &mut pending, meter)
                .is_err()
            {
                declined = true;
                return Ok(false);
            }
            if fold.done {
                break;
            }
        }
        pending += COSTS.storage_row_read * scanned;
        if meter.pending_trips(pending) {
            declined = true;
            return Ok(false);
        }
        meter.charge(pending);
        Ok(!fold.done)
    })?;
    if declined {
        meter.rewind(mark);
        return Ok(None);
    }
    fold.finish(plan, env, meter).map(Some)
}

pub(super) fn materialized(
    plan: &SelectPlan,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Option<Emitter>> {
    let rel = &plan.rels[0];
    if rel.cte.is_none() && rel.derived.is_none() {
        return Ok(None);
    }
    let stage = if rel.derived.is_some() {
        let Some(p) = pipeline_child(plan, env.ctes) else {
            return Ok(None);
        };
        if !p.order.is_empty() || p.pushed_filter(0).is_some() {
            return Ok(None);
        }
        Some(p)
    } else {
        None
    };
    let Some(ci) = stage.unwrap_or(plan).rels[0].cte else {
        return Ok(None);
    };
    let CteBuffer::Integers(data) = env.ctes.buffers[ci] else {
        return Ok(None);
    };
    if !simple(plan)
        || plan.pushed_filter(0).is_some()
        || plan.group_sets.len() != 1
        || plan.group_sets[0].key_cols != plan.group_keys
        || plan.group_sets[0].slot_src != [Some(0)]
        || !plan.grouping_specs.is_empty()
    {
        return Ok(None);
    }
    let Some(mut fold) = Chain::bind(plan, stage.as_slice(), &data.types, env.exec, Some(data))
    else {
        return Ok(None);
    };
    let mark = meter.mark();
    let scan = COSTS.cte_scan_row * data.len as i64;
    if meter.pending_trips(scan) || !fold.budget.admit(meter, fold.budget.original) {
        return Ok(None);
    }
    meter.charge(scan);
    for block in &data.blocks {
        meter.poll()?;
        let mut pending = 0;
        for i in 0..block[0].len() {
            if fold
                .push(Source::Block(block, i), &mut pending, meter)
                .is_err()
            {
                meter.rewind(mark);
                return Ok(None);
            }
        }
        if meter.pending_trips(pending)
            || !fold.budget.reader(
                meter,
                fold.stages.first(),
                fold.kept,
                fold.groups.len() as i64,
            )
        {
            meter.rewind(mark);
            return Ok(None);
        }
        meter.charge(pending);
    }
    fold.finish(plan, env, meter).map(Some)
}
