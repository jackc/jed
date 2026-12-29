//! Packed arithmetic over prefetched floating-point outputs. Complete
//! the checked expressions before mutating any whole or grouped state.

use super::*;
use expressions::{ROWS, SLOTS};
use pipeline::{Word, WordProjection};

struct Input {
    expr: WordProjection,
    values: Box<[Option<i64>]>,
}

pub(in crate::executor::exec_scan) struct FloatWindow<'a> {
    batch: &'a HostBatch,
    db: &'a Engine,
    inputs: Vec<Input>,
    keys: Option<Keys>,
    price: i64,
    budget: i64,
    pub(in crate::executor::exec_scan) charges: FoldWindow<'a>,
}

impl<'a> FloatWindow<'a> {
    pub(in crate::executor::exec_scan) fn bind(
        plan: &SelectPlan,
        types: &[ColType],
        keys: &[usize],
        batch: &'a HostBatch,
        db: &'a Engine,
    ) -> Option<Self> {
        // Each output keeps one slot. Arithmetic reuses one additional
        // scratch column for the right-hand operand of every step.
        if !plan.group_exprs.is_empty() || plan.agg_specs.len() >= SLOTS {
            return None;
        }
        let mut inputs = Vec::new();
        let mut price = 0i64;
        for s in &plan.agg_specs {
            if !matches!(
                s.plan,
                AggPlan::Count
                    | AggPlan::Min
                    | AggPlan::Max
                    | AggPlan::SumFloat(_)
                    | AggPlan::AvgFloat(_)
            ) {
                return None;
            }
            let expr = WordProjection::bind_with(s.operand.as_ref()?, types, |e| {
                batch.float_input(e, db, &mut price)
            })?;
            if expr.ty == Word::Boolean || expr.nodes() > SLOTS {
                return None;
            }
            price = price.checked_add(expr.cost())?;
            inputs.push(Input {
                expr,
                values: vec![None; ROWS].into_boxed_slice(),
            });
        }
        let keys = Keys::bind(keys, types)?;
        let bound = if keys.is_some() {
            price.checked_add(COSTS.state_entry)?
        } else {
            price
        };
        let budget = i64::try_from(db.session.work_mem).unwrap_or(i64::MAX);
        Some(Self {
            batch,
            db,
            budget,
            inputs,
            keys,
            price,
            charges: FoldWindow::fixed(bound),
        })
    }

    pub(in crate::executor::exec_scan) fn prepare(
        &mut self,
        node: &Node,
        start: usize,
        first: usize,
        keep: Option<&[bool]>,
        kept: usize,
    ) -> bool {
        let mut rows = [0u8; ROWS];
        let selected = keep.map(|bits| {
            let mut n = 0;
            for (i, &bit) in bits.iter().enumerate() {
                rows[n] = i as u8;
                n += usize::from(bit);
            }
            &rows[..n]
        });
        self.inputs.iter_mut().all(|input| {
            input
                .expr
                .window(
                    node,
                    start,
                    selected,
                    &mut input.values[..kept],
                    |id, values| self.batch.read_floats(id, self.db, first, selected, values),
                )
                .is_ok()
        })
    }

    pub(in crate::executor::exec_scan) fn fold(
        &mut self,
        node: &Node,
        span: std::ops::Range<usize>,
        keep: Option<&[bool]>,
        kept: usize,
        table: Option<&mut GroupTable>,
        whole: &mut [Acc],
        meter: &mut Meter,
        progress: &mut Progress,
    ) -> Result<()> {
        if let Some(groups) = table {
            let keys = self.keys.as_mut().expect("stored group key");
            for (offset, i) in span.enumerate() {
                progress.read += 1;
                if keep.is_some_and(|bits| !bits[offset]) {
                    continue;
                }
                let mut rejected = false;
                let g = keys.group(groups, node, i, meter, &mut rejected)?;
                let j = progress.kept;
                progress.kept += 1;
                progress.work += self.price;
                for (input, acc) in self.inputs.iter().zip(&mut groups.groups[g].1) {
                    if let Some(bits) = input.values[j] {
                        match acc {
                            Acc::FloatFold { width, state, .. } => {
                                state.add(*width, input.expr.ty.float(bits))
                            }
                            Acc::Count(n) => *n += 1,
                            _ => acc.fold(input.expr.ty.value(bits), meter)?,
                        }
                    }
                }
                // Every state here has a fixed size. A new entry may be
                // the last resident one. The suffix still owns its calls.
                if groups.bounded && (rejected || groups.resident > self.budget) {
                    groups.handover()?;
                    break;
                }
            }
        } else {
            progress.read = span.len();
            progress.kept = kept;
            progress.work = self.price * kept as i64;
            for (input, acc) in self.inputs.iter().zip(whole) {
                let ty = input.expr.ty;
                let values = input.values[..kept].iter().flatten().copied();
                match acc {
                    Acc::FloatFold { width, state, .. } => {
                        for bits in values {
                            state.add(*width, ty.float(bits));
                        }
                    }
                    Acc::Count(n) => *n += values.count() as i64,
                    Acc::MinMax { is_min, .. } => {
                        let best = values.min_by(|&x, &y| {
                            if *is_min {
                                ty.compare(x, y)
                            } else {
                                ty.compare(y, x)
                            }
                        });
                        if let Some(bits) = best {
                            acc.fold(ty.value(bits), meter)?;
                        }
                    }
                    _ => unreachable!("bound floating accumulator"),
                }
            }
        }
        Ok(())
    }
}
