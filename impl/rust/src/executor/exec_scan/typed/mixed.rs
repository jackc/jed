//! Independent inputs to the same whole or grouped fold. Each operand
//! sees a compact projection of the scan window. Only WHERE controls
//! group admission. Retain source offsets until the last transition so
//! spill, strict NULLs and an ordered fallback can use the same answers.

use super::*;
use expressions::{ROWS, SLOTS};
use pipeline::{BoundColumns, Word, WordProjection};

#[derive(Clone, Copy)]
enum Source<'a> {
    Leaf(&'a Node, usize),
    Projected(BoundColumns<'a>),
}

use span_filter::FoldFilter;
use std::ops::Range;

struct Filter {
    test: FoldFilter,
    keep: Box<[bool; ROWS]>,
    batch: Option<HostBatch>,
}

enum Operand {
    Star,
    Present(usize),
    Decimal(usize),
    Extremum(usize),
    Integer(Program),
    Float(WordProjection, Box<[Option<i64>]>),
}

struct Input {
    filter: Option<Filter>,
    operand: Operand,
    // Prices are per reached position. Integer expressions additionally
    // track their own per-position units, including COALESCE.
    filter_units: i64,
    float_units: i64,
    next: usize,
}

pub(in crate::executor::exec_scan) struct MixedWindow {
    keys: Option<Keys>,
    budget: i64,
    inputs: Vec<Input>,
    tags: Vec<Option<HostEntry>>,
    pub(in crate::executor::exec_scan) charges: FoldWindow<'static>,
}

impl MixedWindow {
    pub(in crate::executor::exec_scan) fn bind(
        plan: &SelectPlan,
        types: &[ColType],
        batch: Option<&HostBatch>,
        env: &EvalEnv,
        sealed: bool,
    ) -> Option<Self> {
        if !plan.group_exprs.is_empty() || plan.agg_specs.len() > SLOTS {
            return None;
        }
        let db = env.exec;
        let keys = Keys::bind_source(&plan.group_keys, types, sealed)?;
        let mut units = if keys.is_some() { COSTS.state_entry } else { 0 };
        let mut inputs = Vec::new();
        let mut tags = Vec::new();
        let mut space = SLOTS;
        for (si, spec) in plan.agg_specs.iter().enumerate() {
            let filter = if let Some(f) = &spec.filter {
                let test = LaneFilter::compile(f, types, &plan.rel_masks[0], env);
                Some(Filter {
                    test: FoldFilter::bind(&test, types, env.params)?,
                    keep: Box::new([false; ROWS]),
                    batch: HostBatch::for_expr_iter(spec.operand.iter(), db.host_registry()),
                })
            } else {
                None
            };
            let filter_units = filter.as_ref().map_or(0, |f| f.test.cost());
            units = units.checked_add(filter_units)?;
            let calls = filter.as_ref().map_or(batch, |f| f.batch.as_ref());
            let mut float_units = 0;
            let operand = if let Some(RExpr::Column(c)) = &spec.operand
                && matches!(spec.plan, AggPlan::Count)
                && (sealed || pipeline::word_carrier(types.get(*c)?).is_some())
            {
                Operand::Present(*c)
            } else if sealed
                && let Some(RExpr::Column(c)) = &spec.operand
                && matches!(spec.plan, AggPlan::SumDecimal | AggPlan::Avg)
                && matches!(&types[*c], ColType::Scalar(t) if t.is_decimal())
            {
                units =
                    units.checked_add((pipeline::DECIMAL_GROUP_BOUND - 1) * COSTS.decimal_work)?;
                Operand::Decimal(*c)
            } else if sealed
                && let Some(RExpr::Column(c)) = &spec.operand
                && matches!(spec.plan, AggPlan::Min | AggPlan::Max)
                && matches!(&types[*c], ColType::Scalar(t) if t.is_text() || t.is_decimal())
            {
                Operand::Extremum(*c)
            } else if let Some(e) = &spec.operand {
                let word = WordProjection::bind_with(e, types, |item| {
                    let (slot, ty) = calls?.numeric_input(item, db, &mut float_units)?;
                    Some((slot, Word::bind(&ColType::Scalar(ty))?))
                });
                if let Some(expr) = word {
                    if expr.ty == Word::Boolean || expr.nodes() > SLOTS {
                        return None;
                    }
                    space = space.checked_sub(1)?;
                    float_units = float_units.checked_add(expr.cost())?;
                    units = units.checked_add(float_units)?;
                    Operand::Float(expr, vec![None; ROWS].into_boxed_slice())
                } else {
                    float_units = 0;
                    if matches!(spec.plan, AggPlan::Min | AggPlan::Max)
                        && let Some(tag) = pipeline::integer_tag(e, types)
                    {
                        if !tag.comparable() || tag.custom_key() {
                            return None;
                        }
                        tags.resize(si + 1, None);
                        tags[si] = Some(tag.clone());
                    }
                    let program = Program::compile(
                        std::slice::from_ref(spec),
                        types,
                        env.params,
                        false,
                        calls.map(|b| (b, db)),
                    )?;
                    space = space.checked_sub(program.slots())?;
                    units = units.checked_add(program.bound)?;
                    Operand::Integer(program)
                }
            } else {
                Operand::Star
            };
            inputs.push(Input {
                filter,
                operand,
                filter_units,
                float_units,
                next: 0,
            });
        }
        Some(Self {
            keys,
            budget: i64::try_from(db.session.work_mem).unwrap_or(i64::MAX),
            inputs,
            tags,
            charges: FoldWindow::fixed(units),
        })
    }

    /// An incomplete prefetch, checked arithmetic fault or mid-window
    /// spill leaves every answered position available to ordered evaluation.
    pub(in crate::executor::exec_scan) fn batch(
        &self,
        si: usize,
        row: usize,
    ) -> Option<&HostBatch> {
        let batch = self.inputs[si].filter.as_ref()?.batch.as_ref()?;
        batch.advance(row);
        Some(batch)
    }

    pub(in crate::executor::exec_scan) fn prepare(
        &mut self,
        node: &Node,
        span: Range<usize>,
        first: usize,
        keep: Option<&[bool]>,
        batch: Option<&HostBatch>,
        env: &EvalEnv,
        meter: &Meter,
    ) -> bool {
        self.prepare_source(
            Source::Leaf(node, span.start),
            span.len(),
            first,
            keep,
            batch,
            env,
            meter,
        )
    }

    fn prepare_source(
        &mut self,
        source: Source,
        n: usize,
        first: usize,
        keep: Option<&[bool]>,
        batch: Option<&HostBatch>,
        env: &EvalEnv,
        meter: &Meter,
    ) -> bool {
        let log = env.exec.paths.as_deref();
        for input in &mut self.inputs {
            input.next = 0;
            let (selected, calls) = match &mut input.filter {
                Some(f) => {
                    let bits = &mut f.keep[..n];
                    let selected = match source {
                        Source::Leaf(node, start) => {
                            f.test.select(node, start..start + n, bits, log)
                        }
                        Source::Projected(cols) => f.test.select_projected(cols, bits),
                    };
                    if selected.is_none() {
                        return false;
                    }
                    if let Some(where_bits) = keep {
                        for (bit, &pass) in bits.iter_mut().zip(where_bits) {
                            *bit &= pass;
                        }
                    }
                    if !bits.contains(&true) {
                        continue;
                    }
                    if let Some(calls) = &f.batch {
                        let covered = match source {
                            Source::Leaf(node, start) => {
                                calls.set_leaf_row(
                                    first,
                                    node,
                                    start..start + n,
                                    Some(bits),
                                    env,
                                    meter,
                                    false,
                                );
                                calls.covers_window(first, n)
                            }
                            Source::Projected(cols) => {
                                calls.set_projected(cols, Some(bits), env, meter)
                            }
                        };
                        if !covered {
                            return false;
                        }
                    }
                    (Some(&bits[..]), f.batch.as_ref())
                }
                None => (keep, batch),
            };
            let result = match &mut input.operand {
                Operand::Star
                | Operand::Present(_)
                | Operand::Decimal(_)
                | Operand::Extremum(_) => continue,
                Operand::Integer(program) => {
                    let slots = calls.map(|b| (b, env.exec));
                    match source {
                        Source::Leaf(node, start) => {
                            program.prepare(node, start..start + n, selected, log, slots)
                        }
                        Source::Projected(cols) => program.prepare_projected(cols, selected, slots),
                    }
                }
                Operand::Float(expr, values) => {
                    let mut positions = [0; ROWS];
                    let mut count = n;
                    let selected = selected.map(|bits| {
                        count = 0;
                        for (offset, &bit) in bits.iter().enumerate() {
                            positions[count] = offset as u8;
                            count += usize::from(bit);
                        }
                        &positions[..count]
                    });
                    let call = |id, dst: &mut [Option<i64>]| {
                        calls.ok_or(())?.read_numeric(id, env.exec, selected, dst)
                    };
                    let dst = &mut values[..count];
                    match source {
                        Source::Leaf(node, start) => expr.window(node, start, selected, dst, call),
                        Source::Projected(cols) => expr.projected(cols, selected, dst, call),
                    }
                }
            };
            if result.is_err() {
                return false;
            }
        }
        true
    }

    pub(in crate::executor::exec_scan) fn fold(
        &mut self,
        node: &Node,
        span: Range<usize>,
        keep: Option<&[bool]>,
        table: Option<&mut GroupTable>,
        whole: &mut [Acc],
        meter: &mut Meter,
        progress: &mut Progress,
    ) -> Result<()> {
        if let Some(groups) = table.as_deref() {
            self.keys
                .as_mut()
                .unwrap()
                .decode(node, span.clone(), groups);
        }
        self.consume(
            Source::Leaf(node, span.start),
            span.len(),
            keep,
            table,
            whole,
            meter,
            progress,
            |_, _, _| {},
        )
    }

    fn consume(
        &mut self,
        source: Source,
        n: usize,
        keep: Option<&[bool]>,
        mut table: Option<&mut GroupTable>,
        whole: &mut [Acc],
        meter: &mut Meter,
        progress: &mut Progress,
        mut resident: impl FnMut(usize, i64, i64),
    ) -> Result<()> {
        // Advance one scan position at a time. A variable-width exact
        // numerator can force handover after any complete group row.
        for offset in 0..n {
            progress.read += 1;
            if keep.is_some_and(|bits| !bits[offset]) {
                continue;
            }
            progress.kept += 1;
            let mut rejected = false;
            let group =
                if let (Some(groups), Some(keys)) = (table.as_deref_mut(), self.keys.as_mut()) {
                    match source {
                        Source::Leaf(node, start) => {
                            keys.group(groups, node, start + offset, offset, meter, &mut rejected)?
                        }
                        Source::Projected(cols) => {
                            keys.projected(groups, cols, offset, meter, &mut rejected)?
                        }
                    }
                } else {
                    0
                };
            for (si, input) in self.inputs.iter_mut().enumerate() {
                progress.work += input.filter_units;
                if input.filter.as_ref().is_some_and(|f| !f.keep[offset]) {
                    progress.skipped += 1;
                    continue;
                }
                let acc = match table.as_deref_mut() {
                    Some(groups) => &mut groups.groups[group].1[si],
                    None => &mut whole[si],
                };
                let pos = input.next;
                input.next += 1;
                match &input.operand {
                    Operand::Star => {
                        let Acc::CountStar(n) = acc else {
                            unreachable!("count star")
                        };
                        *n += 1;
                    }
                    Operand::Present(c) => {
                        let Acc::Count(n) = acc else {
                            unreachable!("count column")
                        };
                        let present = match source {
                            Source::Leaf(node, start) => !node.col_is_null(start + offset, *c),
                            Source::Projected(cols) => cols.present(*c, offset),
                        };
                        *n += i64::from(present);
                    }
                    Operand::Extremum(c) => {
                        let Source::Projected(cols) = source else {
                            unreachable!("owned extremum input")
                        };
                        if !cols.present(*c, offset) {
                            continue;
                        }
                        // Use the ordinary comparison, collation, and
                        // winner replacement rules on this one operand.
                        let before = blocking_spill::acc_variable_bytes(acc);
                        acc.fold(cols.value(*c, offset), meter)?;
                        let delta = blocking_spill::acc_variable_bytes(acc) - before;
                        if delta != 0
                            && let Some(groups) = table.as_deref_mut()
                            && groups.bounded
                        {
                            groups.resize(delta, &mut rejected);
                        }
                    }
                    Operand::Decimal(c) => {
                        let Source::Projected(cols) = source else {
                            unreachable!("owned decimal input")
                        };
                        let Some(value) = cols.decimal(*c, offset) else {
                            continue;
                        };
                        let sum = match acc {
                            Acc::SumDecimal { sum, seen } => {
                                *seen = true;
                                sum
                            }
                            Acc::Avg { sum, count } => {
                                *count += 1;
                                sum
                            }
                            _ => unreachable!("bound decimal transition"),
                        };
                        let before = sum.codec_group_count();
                        aggregate::add_decimal(sum, value, meter, Some(&mut progress.work))?;
                        let delta = sum.codec_group_count() as i64 - before as i64;
                        if delta != 0
                            && let Some(groups) = table.as_deref_mut()
                            && groups.bounded
                        {
                            groups
                                .resize(delta * crate::costs::MEMORY_DECIMAL_GROUP, &mut rejected);
                        }
                    }
                    Operand::Integer(program) => {
                        if let Some(v) = program.read(0, pos, &mut progress.work) {
                            let delta =
                                transition(acc, v, &mut progress.work, None, &self.tags, si)?;
                            if delta != 0
                                && let Some(groups) = table.as_deref_mut()
                                && groups.bounded
                            {
                                groups.resize(delta, &mut rejected);
                            }
                        }
                    }
                    Operand::Float(expr, values) => {
                        progress.work += input.float_units;
                        let Some(bits) = values[pos] else { continue };
                        match acc {
                            Acc::FloatFold { width, state, .. } => {
                                state.add(*width, expr.ty.float(bits))
                            }
                            Acc::Count(n) => *n += 1,
                            Acc::MinMax { .. } => acc.fold(expr.ty.value(bits), meter)?,
                            _ => unreachable!("floating input"),
                        }
                    }
                }
            }
            if let Some(groups) = table.as_deref_mut()
                && groups.bounded
            {
                resident(groups.groups.len(), groups.resident, groups.key_payload);
                if rejected || groups.resident > self.budget {
                    groups.handover()?;
                    break;
                }
            }
        }
        Ok(())
    }
}

/// A projection boundary owns the same aggregate inputs, transition
/// state and ordered spill handover as a scan. No references to a
/// producer's slots survive a call to consume.
pub(in crate::executor) struct ProjectedFold<'a> {
    window: MixedWindow,
    host: Option<HostBatch>,
    table: GroupTable<'a>,
    pub ordered: usize,
}

impl<'a> ProjectedFold<'a> {
    pub fn bind(
        plan: &'a SelectPlan,
        types: &[ColType],
        env: &EvalEnv<'a>,
        meter: &Meter,
        sealed: bool,
    ) -> Option<Self> {
        if !plan.agg_specs.iter().all(direct_fold_spec) {
            return None;
        }
        let host = HostBatch::for_fold(plan, env);
        let window = MixedWindow::bind(plan, types, host.as_ref(), env, sealed)?;
        let mut table = GroupTable::new(env.exec, plan, meter);
        if sealed {
            // The eager reader accounts for all overlapping structures,
            // including this one, at the ordinary logical boundaries.
            table.charge = crate::cost::StateCharge::default();
        } else if plan.group_keys.is_empty() {
            table.bounded = false;
        }
        Some(Self {
            window,
            host,
            table,
            ordered: 0,
        })
    }

    pub fn start(&mut self, meter: &mut Meter) -> Result<()> {
        if self.table.plan.group_keys.is_empty() {
            self.table.group(&mut Row::new(), meter, &mut false)?;
        }
        Ok(())
    }

    pub fn groups(&self) -> i64 {
        self.table.groups.len() as i64
    }

    pub fn key_payload(&self) -> i64 {
        self.table.key_payload
    }

    pub fn finish(self, meter: &mut Meter) -> Result<LaneGroups> {
        self.table.finish(meter)
    }

    pub fn consume(
        &mut self,
        input: BoundColumns<'_>,
        env: &EvalEnv,
        meter: &mut Meter,
        mut pending: i64,
        through: impl Fn(usize, usize) -> i64,
        mut resident: impl FnMut(usize, i64, i64),
    ) -> Result<()> {
        let n = input.rows.len();
        if n == 0 {
            meter.charge(pending);
            return Ok(());
        }
        // Position zero starts a fresh window, even for an input that
        // will have no selected rows or fail before its kernel runs.
        if let Some(host) = &self.host {
            host.reset();
        }
        for i in &self.window.inputs {
            if let Some(host) = i.filter.as_ref().and_then(|f| f.batch.as_ref()) {
                host.reset();
            }
        }
        let plan = self.table.plan;
        let charges = plan.agg_specs.len() as i64 * COSTS.aggregate_accumulate;
        let mut p = Progress::default();
        let extra = charges + (pending + n as i64 - 1) / n as i64;
        if self.table.spilled.is_none()
            && self.window.charges.admits(n, extra, meter)
            && self
                .host
                .as_ref()
                .is_none_or(|h| h.set_projected(input, None, env, meter))
            && self.window.prepare_source(
                Source::Projected(input),
                n,
                0,
                None,
                self.host.as_ref(),
                env,
                meter,
            )
        {
            let result = self.window.consume(
                Source::Projected(input),
                n,
                None,
                Some(&mut self.table),
                &mut [],
                meter,
                &mut p,
                &mut resident,
            );
            let work = p.work + charges * p.kept as i64 - p.skipped * COSTS.aggregate_accumulate;
            if result.is_ok() && p.read == n {
                meter.charge(work + pending);
                return Ok(());
            }
            let prefix = if pending == 0 { 0 } else { through(0, p.read) };
            meter.charge(work + prefix);
            pending -= prefix;
            result?;
        }
        // A checked error, incomplete answer or spill leaves a suffix.
        // Use the original typed callback answers in expression order.
        self.ordered += n - p.read;
        let mut row = Row::with_capacity(input.types.len());
        let mut keys = Row::with_capacity(plan.group_keys.len());
        for j in p.read..n {
            if pending != 0 {
                let units = through(j, j + 1);
                meter.charge(units);
                pending -= units;
            }
            meter.checkpoint()?;
            row.clear();
            row.extend((0..input.types.len()).map(|c| input.value(c, j)));
            keys.clear();
            keys.extend(plan.group_keys.iter().map(|&c| row[c].clone()));
            if let Some(host) = &self.host {
                host.advance(j);
            }
            self.table.fold(
                &mut keys,
                None,
                meter,
                |_, _, _| Ok(false),
                |si, m| {
                    let spec = &plan.agg_specs[si];
                    if let Some(f) = &spec.filter
                        && !f.eval(&row, env, m)?.is_true()
                    {
                        return Ok(None);
                    }
                    m.charge(COSTS.aggregate_accumulate);
                    let host_batch = if spec.filter.is_some() {
                        self.window.batch(si, j)
                    } else {
                        self.host.as_ref()
                    };
                    let v = match &spec.operand {
                        Some(e) => e.eval(&row, &EvalEnv { host_batch, ..*env }, m)?,
                        None => Value::Null,
                    };
                    Ok(Some(v))
                },
            )?;
            if self.table.bounded {
                resident(
                    self.table.groups.len(),
                    self.table.resident,
                    self.table.key_payload,
                );
            }
        }
        meter.charge(pending);
        Ok(())
    }
}
