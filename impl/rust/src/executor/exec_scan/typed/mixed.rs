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

enum Mask {
    Fixed(FoldFilter),
    Comparison(Box<expressions::Comparison>),
    Decimal(span_filter::DecimalTest, Box<[i64; ROWS]>),
}

struct Filter {
    test: Mask,
    keep: Box<[bool; ROWS]>,
    batch: Option<HostBatch>,
}

enum Operand {
    Star,
    Present(usize),
    Decimal(usize),
    Extremum(usize),
    Integer(Program),
    Case(Box<expressions::Case>),
    Float(WordProjection, Box<[Option<i64>]>),
}

struct Input {
    filter: Option<Filter>,
    distinct: bool,
    operand: Operand,
    // Prices are per reached position. Integer expressions additionally
    // track their own per-position units, including COALESCE.
    filter_units: i64,
    float_units: i64,
    next: usize,
}

pub(in crate::executor::exec_scan) struct MixedWindow {
    keys: Option<Keys>,
    expressions: Vec<Program>,
    key_units: i64,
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
        projected: bool,
    ) -> Option<Self> {
        if (!projected && !plan.group_exprs.is_empty()) || plan.agg_specs.len() > SLOTS {
            return None;
        }
        let db = env.exec;
        let mut expressions = Vec::new();
        let mut key_types = Vec::new();
        let mut key_units = 0i64;
        if !plan.group_exprs.is_empty() {
            key_types.extend_from_slice(types);
            for (e, ty) in plan.group_exprs.iter().zip(&plan.group_expr_types) {
                let ResolvedType::Int(ty) = ty else {
                    return None;
                };
                let program = Program::computed(e, types, env.params)?;
                key_types.push(ColType::Scalar(*ty));
                key_units = key_units.checked_add(program.bound)?;
                expressions.push(program);
            }
        }
        let keys = Keys::bind_source(
            &plan.group_keys,
            if expressions.is_empty() {
                types
            } else {
                &key_types
            },
            projected,
        )?;
        let mut units = if keys.is_some() {
            COSTS.state_entry + key_units
        } else {
            0
        };
        let mut inputs = Vec::new();
        let mut tags = Vec::new();
        let mut space = SLOTS;
        for e in &expressions {
            space = space.checked_sub(e.slots())?;
        }
        // Joined inputs use logical ordinals across all relations.
        let joined = (plan.rel_masks.len() > 1).then(|| plan.rel_masks.concat());
        for (si, spec) in plan.agg_specs.iter().enumerate() {
            let filter = if let Some(f) = &spec.filter {
                let mask = joined.as_deref().unwrap_or(&plan.rel_masks[0]);
                let test = LaneFilter::compile(f, types, mask, env);
                Some(Filter {
                    test: if projected && let Some(d) = span_filter::DecimalTest::bind(f, types) {
                        Mask::Decimal(d, Box::new([0; ROWS]))
                    } else if let Some(fixed) = FoldFilter::bind(&test, types, env.params) {
                        Mask::Fixed(fixed)
                    } else if projected {
                        let cmp = expressions::Comparison::bind(f, types, env.params)?;
                        space = space.checked_sub(cmp.slots())?;
                        Mask::Comparison(Box::new(cmp))
                    } else {
                        return None;
                    },
                    keep: Box::new([false; ROWS]),
                    batch: HostBatch::bind_exprs(
                        spec.operand.iter(),
                        db.host_registry(),
                        projected.then_some((types, env.params)),
                    ),
                })
            } else {
                None
            };
            let filter_units = match filter.as_ref().map(|f| &f.test) {
                Some(Mask::Fixed(t)) => t.cost(),
                Some(Mask::Comparison(t)) => t.cost,
                Some(Mask::Decimal(..)) => {
                    units = units.checked_add(
                        COSTS.operator_eval + COSTS.decimal_work * pipeline::DECIMAL_GROUP_BOUND,
                    )?;
                    0
                }
                None => 0,
            };
            units = units.checked_add(filter_units)?;
            let calls = filter.as_ref().map_or(batch, |f| f.batch.as_ref());
            let mut float_units = 0;
            let operand = if let Some(RExpr::Column(c)) = &spec.operand
                && matches!(spec.plan, AggPlan::Count)
                && (projected || pipeline::word_carrier(types.get(*c)?).is_some())
            {
                Operand::Present(*c)
            } else if projected
                && let Some(RExpr::Column(c)) = &spec.operand
                && matches!(spec.plan, AggPlan::SumDecimal | AggPlan::Avg)
                && matches!(
                    &types[*c],
                    ColType::FixedDecimal { .. } | ColType::Scalar(ScalarType::Decimal)
                )
            {
                units =
                    units.checked_add((pipeline::DECIMAL_GROUP_BOUND - 1) * COSTS.decimal_work)?;
                Operand::Decimal(*c)
            } else if projected
                && let Some(RExpr::Column(c)) = &spec.operand
                && matches!(spec.plan, AggPlan::Min | AggPlan::Max)
                && (matches!(&types[*c], ColType::FixedDecimal { .. })
                    || matches!(&types[*c], ColType::Scalar(t) if t.is_text() || t.is_decimal()))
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
                    if projected && matches!(e, RExpr::Case { .. }) {
                        let case = expressions::Case::bind(e, types, env.params)?;
                        space = space.checked_sub(case.slots())?;
                        units = units.checked_add(case.bound)?;
                        if matches!(spec.plan, AggPlan::SumDecimal | AggPlan::Avg) {
                            units = units.checked_add(9 * COSTS.decimal_work)?;
                        }
                        Operand::Case(Box::new(case))
                    } else {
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
                }
            } else {
                Operand::Star
            };
            if spec.distinct {
                units = units.checked_add(COSTS.state_entry)?;
            }
            inputs.push(Input {
                filter,
                distinct: spec.distinct,
                operand,
                filter_units,
                float_units,
                next: 0,
            });
        }
        Some(Self {
            keys,
            expressions,
            key_units,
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
        if let Source::Projected(cols) = source {
            for expression in &mut self.expressions {
                if expression.prepare_projected(cols, None, None).is_err() {
                    return false;
                }
            }
        }
        for input in &mut self.inputs {
            input.next = 0;
            let (selected, calls) = match &mut input.filter {
                Some(f) => {
                    let bits = &mut f.keep[..n];
                    let selected = match (&mut f.test, source) {
                        (Mask::Fixed(t), Source::Leaf(node, start)) => {
                            t.select(node, start..start + n, bits, log)
                        }
                        (Mask::Fixed(t), Source::Projected(cols)) => t.select_projected(cols, bits),
                        (Mask::Comparison(t), Source::Projected(cols)) => {
                            t.select(cols, keep, bits).ok()
                        }
                        (Mask::Decimal(t, units), Source::Projected(cols)) => {
                            for (i, bit) in bits.iter_mut().enumerate() {
                                let Ok(value) = cols.decimal(t.col, i) else {
                                    return false;
                                };
                                units[i] = 0;
                                *bit = t.passes(value, &mut units[i]);
                            }
                            Some(())
                        }
                        _ => return false,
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
                Operand::Case(case) => {
                    let Source::Projected(cols) = source else {
                        unreachable!("projected case")
                    };
                    case.prepare(cols, selected)
                }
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
            |_, _, _, _| {},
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
        mut resident: impl FnMut(usize, i64, i64, usize),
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
                            progress.work += self.key_units;
                            keys.projected(
                                groups,
                                cols,
                                &self.expressions,
                                offset,
                                meter,
                                &mut rejected,
                            )?
                        }
                    }
                } else {
                    0
                };
            for (si, input) in self.inputs.iter_mut().enumerate() {
                progress.work += input.filter_units;
                if let Some(Filter {
                    test: Mask::Decimal(_, work),
                    ..
                }) = &input.filter
                {
                    progress.work += work[offset];
                }
                if input.filter.as_ref().is_some_and(|f| !f.keep[offset]) {
                    progress.skipped += 1;
                    continue;
                }
                if input.distinct {
                    let (Operand::Present(c), Source::Projected(cols)) = (&input.operand, source)
                    else {
                        unreachable!("integer distinct input")
                    };
                    let Some(word) = cols.get(*c, offset) else {
                        continue;
                    };
                    let state = table.as_deref_mut().unwrap().distinct.as_mut().unwrap();
                    if !state.first(group, si, word, meter) {
                        continue;
                    }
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
                        acc.fold(cols.value(*c, offset)?, meter)?;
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
                        let Some(value) = cols.decimal(*c, offset)? else {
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
                    Operand::Integer(_) | Operand::Case(_) => {
                        let v = match &input.operand {
                            Operand::Integer(program) => program.read(0, pos, &mut progress.work),
                            Operand::Case(case) => case.read(offset, &mut progress.work),
                            _ => unreachable!(),
                        };
                        if let Some(v) = v {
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
                resident(
                    groups.groups.len(),
                    groups.resident,
                    groups.key_payload,
                    groups.distinct.as_ref().map_or(0, |set| set.keys.len()),
                );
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
        let mut distinct = false;
        for spec in &plan.agg_specs {
            if direct_fold_spec(spec) {
                continue;
            }
            if sealed
                && spec.distinct
                && spec.plan == AggPlan::Count
                && let Some(RExpr::Column(c)) = &spec.operand
                && pipeline::integer_slot(types.get(*c)?).is_some()
                && spec.order.is_none()
                && spec.osa.is_none()
                && spec.hypo.is_none()
                && spec.filter.as_ref().is_none_or(discard_safe)
            {
                distinct = true;
            } else {
                return None;
            }
        }
        let host = HostBatch::bind_fold(plan, env, Some(types));
        let window = MixedWindow::bind(plan, types, host.as_ref(), env, true)?;
        let mut table = GroupTable::new(env.exec, plan, meter);
        if distinct {
            table.distinct = Some(Box::default());
        }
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

    pub fn membership_entries(&self) -> usize {
        self.table.distinct.as_ref().map_or(0, |set| set.keys.len())
    }

    pub fn consume(
        &mut self,
        input: BoundColumns<'_>,
        env: &EvalEnv,
        meter: &mut Meter,
        mut pending: i64,
        through: impl Fn(usize, usize) -> i64,
        mut resident: impl FnMut(usize, i64, i64, usize),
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
            for c in 0..input.types.len() {
                row.push(input.value(c, j)?);
            }
            keys.clear();
            for &c in &plan.group_keys {
                keys.push(if c < row.len() {
                    row[c].clone()
                } else {
                    plan.group_exprs[c - row.len()].eval(&row, env, meter)?
                });
            }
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
                    self.membership_entries(),
                );
            }
        }
        meter.charge(pending);
        Ok(())
    }
}
