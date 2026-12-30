//! Whole-table aggregates over complete, compact result lanes
//! (layout-classes.md §7.4). The scan owns the selection, checkpoint
//! and the costs shared by all operands.

use super::*;
use crate::extension::Lane;

impl FoldWindow<'_> {
    pub(in crate::executor) fn can_reduce(&self, accs: &[Acc]) -> bool {
        !accs.is_empty()
            && self.direct.len() == accs.len()
            && self.direct.iter().all(Option::is_some)
            && accs
                .iter()
                .all(|a| a.accepts_scalar() || matches!(a, Acc::MinMax { .. }))
    }

    /// The caller prefetched every slot over the same input range.
    /// Confirm that no operand can fail before changing any accumulator.
    /// A saved kernel failure belongs to its original row, even when a
    /// sibling failed at a different point. Let the row fold take both.
    pub(in crate::executor) fn reduce(
        &self,
        accs: &mut [Acc],
        kept: usize,
        meter: &mut Meter,
    ) -> Result<Option<i64>> {
        for (direct, acc) in self.direct.iter().zip(accs.iter()) {
            let (slot, hf) = direct.expect("bound direct operand");
            if slot.typed_rows.get().is_none() || slot.error.borrow().is_some() {
                return Ok(None);
            }
            let lanes = slot.lanes.borrow();
            let Some(values) =
                lanes.reduction_lane(hf.lane.as_ref().unwrap(), matches!(acc, Acc::MinMax { .. }))
            else {
                return Ok(None);
            };
            if let Acc::SumInt { sum, .. } = acc {
                // Bound every intermediate prefix, including a large
                // positive and negative pair that cancels out.
                let n = kept as i64;
                if !matches!(values, Lane::I16(_) | Lane::I32(_))
                    || *sum < i64::MIN - n * i64::from(i32::MIN)
                    || *sum > i64::MAX - n * i64::from(i32::MAX)
                {
                    return Ok(None);
                }
            }
        }

        let mut work = 0;
        for (direct, acc) in self.direct.iter().zip(accs) {
            let (slot, hf) = direct.expect("bound direct operand");
            // Every survivor enters the expression. A strict NULL
            // still owes its declared cost but has no kernel result.
            work += kept as i64 * hf.cost;
            let n = slot.typed_rows.get().expect("complete typed lane");
            if n == 0 {
                // An empty gather never invokes the kernel. Its
                // scratch may still contain the previous window.
                continue;
            }
            let mut lanes = slot.lanes.borrow_mut();
            let values = lanes
                .reduction_lane(hf.lane.as_ref().unwrap(), false)
                .unwrap();
            debug_assert_eq!(values.len(), n);
            match acc {
                Acc::Count(count) => *count += n as i64,
                Acc::MinMax { is_min, .. } => {
                    // Materialize only the first winning representative
                    // with its original width, spelling and type.
                    let i = extreme(values, *is_min);
                    acc.fold(hf.lane_result(&mut lanes, i)?, meter)?;
                }
                Acc::FloatFold { width, state, .. } => match values {
                    Lane::F32(xs) => xs.iter().for_each(|&x| state.add(*width, f64::from(x))),
                    Lane::F64(xs) => xs.iter().for_each(|&x| state.add(*width, x)),
                    _ => unreachable!("float aggregate input"),
                },
                Acc::Bool { is_and, cur } => {
                    let xs = values.as_bool();
                    let and = *is_and;
                    *cur = Some(if and {
                        cur.unwrap_or(true) && xs.iter().all(|&x| x)
                    } else {
                        cur.unwrap_or(false) || xs.iter().any(|&x| x)
                    });
                }
                _ => {
                    work += match values {
                        Lane::I16(xs) => integers(acc, xs.iter().copied().map(i64::from)),
                        Lane::I32(xs) => integers(acc, xs.iter().copied().map(i64::from)),
                        Lane::I64(xs) => integers(acc, xs.iter().copied()),
                        _ => unreachable!("integer aggregate input"),
                    }?;
                }
            }
            #[cfg(test)]
            FOLDED_ROWS.set(FOLDED_ROWS.get() + n);
        }
        Ok(Some(work))
    }
}

/// The exact transition used for stored columns also tracks the
/// decimal work of every running prefix in compact input order.
pub(in crate::executor) fn integers(
    acc: &mut Acc,
    values: impl ExactSizeIterator<Item = i64>,
) -> Result<i64> {
    let n = values.len() as i64;
    let (sum, present) = match acc {
        Acc::SumInt { sum, seen } => {
            *sum += values.sum::<i64>();
            *seen = true;
            return Ok(0);
        }
        Acc::SumDecimal { sum, seen } => (sum, std::mem::replace(seen, true)),
        Acc::Avg { sum, count } => {
            let present = *count > 0;
            *count += n;
            (sum, present)
        }
        _ => unreachable!("integer reduction"),
    };
    // At most i64::MAX signed 64-bit inputs fit in a signed i128 sum.
    let mut total = pipeline::IntegerSum::resume(sum, present).expect("integer numerator");
    let mut work = 0;
    for x in values {
        work += total.add(x)?;
    }
    *sum = total.decimal();
    Ok(work)
}

fn extreme(values: Lane<'_>, min: bool) -> usize {
    use crate::value::{total_cmp_f32, total_cmp_f64};
    // Dispatch on the carrier only once per compact lane.
    fn best<T: Copy>(xs: &[T], min: bool, order: impl Fn(T, T) -> std::cmp::Ordering) -> usize {
        let mut winner = 0;
        for i in 1..xs.len() {
            let cmp = order(xs[i], xs[winner]);
            let better = if min { cmp.is_lt() } else { cmp.is_gt() };
            if better {
                winner = i;
            }
        }
        winner
    }
    match values {
        Lane::Bool(xs) => best(xs, min, |a, b| a.cmp(&b)),
        Lane::I16(xs) => best(xs, min, |a, b| a.cmp(&b)),
        Lane::I32(xs) => best(xs, min, |a, b| a.cmp(&b)),
        Lane::I64(xs) => best(xs, min, |a, b| a.cmp(&b)),
        Lane::F32(xs) => best(xs, min, total_cmp_f32),
        Lane::F64(xs) => best(xs, min, total_cmp_f64),
        _ => unreachable!("scalar extrema"),
    }
}

impl HostBatch {
    /// Direct float projections can consume one compact column twice.
    /// A retained answer from another range is private to its slot.
    pub(in crate::executor) fn borrowed_from(&self, id: usize) -> Option<usize> {
        let slot = &self.slots[id];
        if slot.borrowed.get() && slot.base.get() == self.row.get() {
            slot.result_owner
        } else {
            None
        }
    }

    // Keep the call's identity even when another operand has identical
    // arguments. Its price is fixed but each invocation owns its position.
    pub(in crate::executor) fn numeric_input(
        &self,
        e: &RExpr,
        db: &Engine,
        units: &mut i64,
    ) -> Option<(usize, ScalarType)> {
        let RExpr::HostFunc {
            result: SigType::Scalar(ty),
            generic: None,
            ..
        } = e
        else {
            return None;
        };
        if !ty.is_float() && !ty.is_integer() {
            return None;
        }
        let addr = e as *const RExpr as usize;
        let (i, slot) = self
            .slots
            .iter()
            .enumerate()
            .find(|(_, s)| s.node == addr)?;
        let hf = e.host_entry(db.host_registry());
        if hf.lane.is_none()
            || hf.per_byte != 0
            || slot.info.as_ref().is_some_and(|i| i.prep.is_some())
        {
            return None;
        }
        *units = units
            .checked_add(hf.cost)?
            .checked_add(slot.argument_cost)?;
        Some((i, *ty))
    }

    // Only a complete typed gather can map a hole to a strict NULL.
    // Leave positions and kernel outcomes intact on a speculative read.
    pub(in crate::executor) fn with_numeric(
        &self,
        id: usize,
        db: &Engine,
        read: impl FnOnce(Lane<'_>, &[usize], usize) -> std::result::Result<(), ()>,
    ) -> std::result::Result<(), ()> {
        let slot = &self.slots[self.borrowed_from(id).unwrap_or(id)];
        if slot.base.get() != self.row.get() || slot.error.borrow().is_some() {
            return Err(());
        }
        let count = slot.typed_rows.get().ok_or(())?;
        let hf = slot
            .def
            .as_deref()
            .unwrap_or_else(|| db.host_registry().function(slot.id));
        let lanes = slot.lanes.borrow();
        let lane = lanes
            .reduction_lane(hf.lane.as_ref().ok_or(())?, false)
            .ok_or(())?;
        read(lane, &slot.positions.borrow(), count)
    }

    pub(in crate::executor) fn read_numeric(
        &self,
        id: usize,
        db: &Engine,
        selected: Option<&[u8]>,
        dst: &mut [Option<i64>],
    ) -> std::result::Result<(), ()> {
        self.with_numeric(id, db, |lane, positions, count| {
            // This gather covers exactly the current selection. With no
            // strict holes its existing compact order is already correct.
            let dense = count == dst.len();
            #[inline]
            fn copy(
                dst: &mut [Option<i64>],
                positions: &[usize],
                selected: Option<&[u8]>,
                dense: bool,
                read: impl Fn(usize) -> i64,
            ) {
                if dense {
                    for (i, v) in dst.iter_mut().enumerate() {
                        *v = Some(read(i));
                    }
                } else {
                    for (i, v) in dst.iter_mut().enumerate() {
                        let j = positions[selected.map_or(i, |s| usize::from(s[i]))];
                        *v = (j != usize::MAX).then(|| read(j));
                    }
                }
            }
            match lane {
                Lane::F32(xs) => copy(dst, positions, selected, dense, |j| {
                    i64::from(xs[j].to_bits())
                }),
                Lane::F64(xs) => copy(dst, positions, selected, dense, |j| xs[j].to_bits() as i64),
                Lane::I16(xs) => copy(dst, positions, selected, dense, |j| i64::from(xs[j])),
                Lane::I32(xs) => copy(dst, positions, selected, dense, |j| i64::from(xs[j])),
                Lane::I64(xs) => copy(dst, positions, selected, dense, |j| xs[j]),
                _ => return Err(()),
            }
            Ok(())
        })
    }

    #[cfg(test)]
    pub(in crate::executor) fn consumed_integers(&self, read: usize) {
        for slot in &self.slots {
            let n = slot.positions.borrow()[..read]
                .iter()
                .filter(|&&j| j != usize::MAX)
                .count();
            FOLDED_ROWS.set(FOLDED_ROWS.get() + n);
        }
    }
}
