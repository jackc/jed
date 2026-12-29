//! Packed arithmetic over prefetched floating-point outputs. Complete
//! the checked expressions before mutating any whole or grouped state.

use super::*;
use expressions::{ROWS, SLOTS};
use pipeline::{Word, WordProjection};

struct Input {
    expr: WordProjection,
    values: Box<[Option<i64>]>,
    direct: Option<usize>,
    source: usize,
}

pub(in crate::executor::exec_scan) struct FloatWindow<'a> {
    batch: &'a HostBatch,
    db: &'a Engine,
    inputs: Vec<Input>,
    /// Direct result slot -> projection. A call embedded in arithmetic
    /// has no projection of its own (only its raw answer is shared).
    direct: Vec<usize>,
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
        let mut direct = Vec::new();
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
            let operand = s.operand.as_ref()?;
            let mut call = None;
            let expr = WordProjection::bind_with(operand, types, |e| {
                let (id, ty) = batch.numeric_input(e, db, &mut price)?;
                if plan.agg_specs.len() > 1 && std::ptr::eq(e, operand) {
                    direct.resize(id + 1, usize::MAX);
                    direct[id] = inputs.len();
                    call = Some(id);
                }
                Some((id, Word::bind(&ColType::Scalar(ty))?))
            })?;
            if expr.ty == Word::Boolean || expr.nodes() > SLOTS {
                return None;
            }
            price = price.checked_add(expr.cost())?;
            inputs.push(Input {
                expr,
                values: vec![None; ROWS].into_boxed_slice(),
                direct: call,
                source: inputs.len(),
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
            direct,
            keys,
            price,
            charges: FoldWindow::fixed(bound),
        })
    }

    pub(in crate::executor::exec_scan) fn prepare(
        &mut self,
        node: &Node,
        start: usize,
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
        self.inputs.iter_mut().enumerate().all(|(si, input)| {
            if let Some(slot) = input.direct
                && let Some(owner) = self.batch.copied_from(slot)
                && self.direct[owner] != usize::MAX
            {
                input.source = self.direct[owner];
                return true;
            }
            input.source = si;
            input
                .expr
                .window(
                    node,
                    start,
                    selected,
                    &mut input.values[..kept],
                    |id, values| self.batch.read_numeric(id, self.db, selected, values),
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
            keys.decode(node, span.clone(), groups);
            // All checked arithmetic is complete. Each transition here
            // has fixed storage and cannot trap. Admit groups in order
            // and stop at the same final resident input as a row fold.
            let mut ids = [0; ROWS];
            let mut spill = false;
            for (offset, i) in span.enumerate() {
                progress.read += 1;
                if keep.is_some_and(|bits| !bits[offset]) {
                    continue;
                }
                let mut rejected = false;
                ids[progress.kept] = keys.group(groups, node, i, offset, meter, &mut rejected)?;
                progress.kept += 1;
                progress.work += self.price;
                if groups.bounded && (rejected || groups.resident > self.budget) {
                    spill = true;
                    break;
                }
            }
            // Projection sharing does not merge accumulator histories.
            for (si, input) in self.inputs.iter().enumerate() {
                let rows = ids[..progress.kept]
                    .iter()
                    .zip(&*self.inputs[input.source].values);
                let ty = input.expr.ty;
                match groups.plan.agg_specs[si].plan {
                    AggPlan::SumFloat(width) | AggPlan::AvgFloat(width) => {
                        for (&g, &value) in rows {
                            let Some(bits) = value else { continue };
                            let Acc::FloatFold { state, .. } = &mut groups.groups[g].1[si] else {
                                unreachable!("float total")
                            };
                            state.add(width, ty.float(bits));
                        }
                    }
                    AggPlan::Count => {
                        for (&g, value) in rows {
                            let Acc::Count(n) = &mut groups.groups[g].1[si] else {
                                unreachable!("float count")
                            };
                            *n += i64::from(value.is_some());
                        }
                    }
                    AggPlan::Min | AggPlan::Max => {
                        for (&g, &value) in rows {
                            let Some(bits) = value else { continue };
                            let Acc::MinMax { cur, is_min, .. } = &mut groups.groups[g].1[si]
                            else {
                                unreachable!("float extremum")
                            };
                            // A built-in float needs no collation or
                            // variable-length comparison charge. Keep
                            // the first representative on SQL ties.
                            let order = match cur {
                                None => None,
                                Some(Value::Float32(x)) => Some(crate::value::total_cmp_f32(
                                    f32::from_bits(bits as u32),
                                    *x,
                                )),
                                Some(Value::Float64(x)) => Some(crate::value::total_cmp_f64(
                                    f64::from_bits(bits as u64),
                                    *x,
                                )),
                                _ => unreachable!("float extremum"),
                            };
                            if order.is_none_or(|o| if *is_min { o.is_lt() } else { o.is_gt() }) {
                                *cur = Some(ty.value(bits));
                            }
                        }
                    }
                    _ => unreachable!("bound floating accumulator"),
                }
            }
            if spill {
                groups.handover()?;
            }
        } else {
            progress.read = span.len();
            progress.kept = kept;
            progress.work = self.price * kept as i64;
            for (input, acc) in self.inputs.iter().zip(whole) {
                let ty = input.expr.ty;
                let values = self.inputs[input.source].values[..kept]
                    .iter()
                    .flatten()
                    .copied();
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
