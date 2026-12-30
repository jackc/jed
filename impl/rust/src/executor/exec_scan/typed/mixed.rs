//! Independent inputs to the same whole or grouped fold. Each operand
//! sees a compact projection of the scan window. Only WHERE controls
//! group admission. Retain source offsets until the last transition so
//! spill, strict NULLs and an ordered fallback can use the same answers.

use super::*;
use expressions::{ROWS, SLOTS};
use pipeline::{Word, WordProjection};
use span_filter::FoldFilter;
use std::ops::Range;

struct Filter {
    test: FoldFilter,
    keep: Box<[bool; ROWS]>,
    batch: Option<HostBatch>,
}

enum Operand {
    Star,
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
    ) -> Option<Self> {
        if !plan.group_exprs.is_empty() || plan.agg_specs.len() > SLOTS {
            return None;
        }
        let db = env.exec;
        let keys = Keys::bind(&plan.group_keys, types)?;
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
            let operand = if let Some(e) = &spec.operand {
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
        let log = env.exec.paths.as_deref();
        let n = span.len();
        for input in &mut self.inputs {
            input.next = 0;
            let (selected, calls) = match &mut input.filter {
                Some(f) => {
                    let bits = &mut f.keep[..n];
                    if f.test.select(node, span.clone(), bits, log).is_none() {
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
                        calls.set_leaf_row(
                            first,
                            node,
                            span.clone(),
                            Some(bits),
                            env,
                            meter,
                            false,
                        );
                        if !calls.covers_window(first, n) {
                            return false;
                        }
                    }
                    (Some(&bits[..]), f.batch.as_ref())
                }
                None => (keep, batch),
            };
            let result = match &mut input.operand {
                Operand::Star => continue,
                Operand::Integer(program) => program.prepare(
                    node,
                    span.clone(),
                    selected,
                    log,
                    calls.map(|b| (b, env.exec)),
                ),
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
                    expr.window(
                        node,
                        span.start,
                        selected,
                        &mut values[..count],
                        |id, dst| calls.ok_or(())?.read_numeric(id, env.exec, selected, dst),
                    )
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
        mut table: Option<&mut GroupTable>,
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
        // Advance one scan position at a time. A variable-width exact
        // numerator can force handover after any complete group row.
        for (offset, i) in span.enumerate() {
            progress.read += 1;
            if keep.is_some_and(|bits| !bits[offset]) {
                continue;
            }
            progress.kept += 1;
            let mut rejected = false;
            let group = if let Some(groups) = table.as_deref_mut() {
                self.keys
                    .as_mut()
                    .unwrap()
                    .group(groups, node, i, offset, meter, &mut rejected)?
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
                && (rejected || groups.resident > self.budget)
            {
                groups.handover()?;
                break;
            }
        }
        Ok(())
    }
}
