//! Packed arithmetic over prefetched floating-point outputs. Complete
//! the checked expressions before mutating any whole or grouped state.

use super::*;
use crate::extension::Lane;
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
    selected: [u8; ROWS],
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
        // Only projections need scratch. A grouped bare callback can
        // drive the transition directly from its checked result lane.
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
                if std::ptr::eq(e, operand) {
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
                values: if !keys.is_empty() && call.is_some() {
                    Box::default()
                } else {
                    vec![None; ROWS].into_boxed_slice()
                },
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
            selected: [0; ROWS],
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
        let rows = &mut self.selected;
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
                && let Some(owner) = self.batch.borrowed_from(slot)
                && self.direct[owner] != usize::MAX
            {
                input.source = self.direct[owner];
                return true;
            }
            input.source = si;
            if self.keys.is_some()
                && let Some(slot) = input.direct
            {
                // All expressions must succeed before the first group
                // is admitted. No slot or position is consumed here.
                return self
                    .batch
                    .with_numeric(slot, self.db, |lane, _, _| match lane {
                        Lane::F32(_) | Lane::F64(_) => Ok(()),
                        _ => Err(()),
                    })
                    .is_ok();
            }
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
            // Resolve all group IDs before dropping strict holes. A
            // repeated result also has identical compact positions.
            let ids = &ids[..progress.kept];
            let mut sparse = CompactGroups::default();
            for (si, input) in self.inputs.iter().enumerate() {
                let source = &self.inputs[input.source];
                if let Some(slot) = source.direct {
                    self.batch
                        .with_numeric(slot, self.db, |lane, positions, count| {
                            let ids = if count == kept {
                                ids
                            } else {
                                sparse.for_lane(
                                    slot,
                                    ids,
                                    positions,
                                    keep.map(|_| &self.selected[..]),
                                )
                            };
                            #[cfg(test)]
                            host_batch::COMPACT_ROWS
                                .set(host_batch::COMPACT_ROWS.get() + ids.len());
                            match lane {
                                Lane::F32(xs) => transition_float(
                                    groups,
                                    si,
                                    Word::Single,
                                    ids.iter()
                                        .copied()
                                        .zip(xs.iter().map(|x| i64::from(x.to_bits()))),
                                ),
                                Lane::F64(xs) => transition_float(
                                    groups,
                                    si,
                                    Word::Double,
                                    ids.iter()
                                        .copied()
                                        .zip(xs.iter().map(|x| x.to_bits() as i64)),
                                ),
                                _ => unreachable!("validated float lane"),
                            }
                            Ok(())
                        })
                        .expect("checked lane remains unconsumed");
                } else {
                    let rows = ids
                        .iter()
                        .zip(&*source.values)
                        .filter_map(|(&g, &x)| Some((g, x?)));
                    transition_float(groups, si, input.expr.ty, rows);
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

/// Only the current prefix is admitted. A strict hole drops that
/// transition without removing the group or advancing the compact lane.
struct CompactGroups {
    source: Option<usize>,
    ids: [usize; ROWS],
    count: usize,
}

impl Default for CompactGroups {
    fn default() -> Self {
        Self {
            source: None,
            ids: [0; ROWS],
            count: 0,
        }
    }
}

impl CompactGroups {
    fn for_lane(
        &mut self,
        slot: usize,
        ids: &[usize],
        positions: &[usize],
        selected: Option<&[u8]>,
    ) -> &[usize] {
        if self.source != Some(slot) {
            self.count = 0;
            for (i, &g) in ids.iter().enumerate() {
                let offset = selected.map_or(i, |rows| usize::from(rows[i]));
                let j = positions[offset];
                if j != usize::MAX {
                    debug_assert_eq!(j, self.count);
                    self.ids[self.count] = g;
                    self.count += 1;
                }
            }
            self.source = Some(slot);
        }
        &self.ids[..self.count]
    }
}

#[inline]
fn transition_float(
    groups: &mut GroupTable,
    si: usize,
    ty: Word,
    rows: impl Iterator<Item = (usize, i64)>,
) {
    match groups.plan.agg_specs[si].plan {
        AggPlan::SumFloat(width) | AggPlan::AvgFloat(width) => {
            for (g, bits) in rows {
                let Acc::FloatFold { state, .. } = &mut groups.groups[g].1[si] else {
                    unreachable!("float total")
                };
                state.add(width, ty.float(bits));
            }
        }
        AggPlan::Count => {
            for (g, _) in rows {
                let Acc::Count(n) = &mut groups.groups[g].1[si] else {
                    unreachable!("float count")
                };
                *n += 1;
            }
        }
        AggPlan::Min | AggPlan::Max => {
            for (g, bits) in rows {
                let Acc::MinMax { cur, is_min, .. } = &mut groups.groups[g].1[si] else {
                    unreachable!("float extremum")
                };
                // A built-in float needs no collation or
                // variable-length comparison charge. Keep
                // the first representative on SQL ties.
                let order = match cur {
                    None => None,
                    Some(Value::Float32(x)) => {
                        Some(crate::value::total_cmp_f32(f32::from_bits(bits as u32), *x))
                    }
                    Some(Value::Float64(x)) => {
                        Some(crate::value::total_cmp_f64(f64::from_bits(bits as u64), *x))
                    }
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
