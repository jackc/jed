//! Direct integer GROUP BY. Resolve keys in scan order, then scatter each
//! input once per survivor, sharing its statistics across output slots.
use super::*;
use crate::pmap::Node;
use std::ops::Range;

#[derive(Default)]
struct Stats {
    count: i64,
    sum: i64,
    lo: i64,
    hi: i64,
}

struct Input {
    col: usize,
    ty: ScalarType,
    sum: bool,
    values: Vec<Stats>,
}

// One exact total may feed several SUM/AVG results. Apply each
// logical payload transition before admitting the next group.
struct Exact {
    col: usize,
    ty: ScalarType,
    slot: fixed::Slot,
    uses: i64,
}

pub(super) struct IntegerGroups {
    exact: Option<Exact>,
    key: usize,
    ty: ScalarType,
    // Positive entries identify a small key exactly. Negative entries
    // cache other keys and require a full comparison.
    recent: Box<[i32; 4096]>,
    filter: Option<selection::Selection>,
    stars: Vec<i64>,
    inputs: Vec<Input>,
    slots: Vec<Option<usize>>,
}

impl IntegerGroups {
    pub(super) fn bind(plan: &SelectPlan, types: &[ColType], fold: &Chain) -> Option<Self> {
        let [key] = plan.group_keys.as_slice() else {
            return None;
        };
        if !matches!(fold.groups, Groups::Integer(..))
            || !fold.text_cols.is_empty()
            || !plan.group_exprs.is_empty()
            || fold.stages[0].unit != 0
        {
            return None;
        }
        let integer = |c| match types.get(c)? {
            ColType::Scalar(t) if t.is_integer() => Some(*t),
            _ => None,
        };
        let mut exact: Option<Exact> = None;
        let mut inputs = Vec::<Input>::new();
        let mut slots = Vec::new();
        for (spec, op) in plan.agg_specs.iter().zip(&fold.folds) {
            if spec.plan == AggPlan::CountStar {
                slots.push(None);
                continue;
            }
            let Some(RExpr::Column(col)) = spec.operand.as_ref() else {
                return None;
            };
            let ty = integer(*col)?;
            match op {
                Fold::Decimal { slot, index: 0, .. } => {
                    let total = exact.get_or_insert(Exact {
                        col: *col,
                        ty,
                        slot: *slot,
                        uses: 0,
                    });
                    total.uses += 1;
                    slots.push(None);
                    continue;
                }
                Fold::Integer(..) => {}
                _ => return None,
            }
            let slot = inputs
                .iter()
                .position(|c| c.col == *col)
                .unwrap_or_else(|| {
                    inputs.push(Input {
                        col: *col,
                        ty,
                        sum: false,
                        values: vec![],
                    });
                    inputs.len() - 1
                });
            inputs[slot].sum |= spec.plan == AggPlan::SumInt;
            slots.push(Some(slot));
        }
        Some(Self {
            exact,
            key: *key,
            ty: integer(*key)?,
            recent: Box::new([0; 4096]),
            filter: plan
                .filter
                .get()
                .and_then(|e| selection::Selection::bind(e, types, &[])),
            stars: vec![],
            inputs,
            slots,
        })
    }

    pub(super) fn batch(
        &mut self,
        fold: &mut Chain,
        node: &Node,
        span: Range<usize>,
        meter: &Meter,
    ) -> std::result::Result<i64, ()> {
        let mut rows = [0u8; INTEGER_BATCH];
        let selected = self
            .filter
            .as_mut()
            .and_then(|f| f.select(node, span.clone(), meter));
        // Keep the unfiltered loop free of indirect loads and checks
        // for saved operands. Exceptional pages use the original test.
        let (n, cost) = selected.unwrap_or((span.len(), 0));
        if selected.is_some() {
            rows[..n].copy_from_slice(&self.filter.as_ref().unwrap().rows[..n]);
        }
        match (selected.is_some(), self.exact.is_some()) {
            (false, false) => {
                self.reduce::<false, false>(fold, node, span, meter, &mut rows, n, cost)
            }
            (true, false) => {
                self.reduce::<true, false>(fold, node, span, meter, &mut rows, n, cost)
            }
            (false, true) => {
                self.reduce::<false, true>(fold, node, span, meter, &mut rows, n, cost)
            }
            (true, true) => self.reduce::<true, true>(fold, node, span, meter, &mut rows, n, cost),
        }
    }

    fn reduce<const SELECTED: bool, const EXACT: bool>(
        &mut self,
        fold: &mut Chain,
        node: &Node,
        span: Range<usize>,
        meter: &Meter,
        rows: &mut [u8; INTEGER_BATCH],
        count: usize,
        mut filter_cost: i64,
    ) -> std::result::Result<i64, ()> {
        let Groups::Integer(_, index) = &mut fold.groups else {
            unreachable!()
        };
        let stage = &mut fold.stages[0];
        let bind = |col| node.packed.as_ref()?.integer_run(col, span.clone());
        // Decode contiguous windows in bulk. For sparse selections it is
        // cheaper to gather just the survivors.
        let mut scratch = [0i64; INTEGER_BATCH];
        let dense = count * 2 >= span.len();
        let keys = dense
            && node.packed.as_ref().is_some_and(|p| {
                p.decode_group_integers(self.key, span.clone(), &mut scratch[..span.len()])
            });
        let sparse_keys = if dense { None } else { bind(self.key) };
        let mut exact_values = [0i64; INTEGER_BATCH];
        let exact_decoded = EXACT
            && dense
            && self.exact.as_ref().is_some_and(|t| {
                t.col != self.key
                    && node.packed.as_ref().is_some_and(|p| {
                        p.decode_group_integers(
                            t.col,
                            span.clone(),
                            &mut exact_values[..span.len()],
                        )
                    })
            });
        let wide_key = self.ty.class_body_width() == 8;
        let mut extra = 0;
        let mut ids = [0usize; INTEGER_BATCH];
        let mut n = 0;
        for i in 0..count {
            let j = if SELECTED { rows[i] as usize } else { i };
            if !SELECTED
                && let Some(test) = &stage.test
                && !test.passes(
                    Source::Leaf(node, span.start + j),
                    &[],
                    &mut filter_cost,
                    &mut fold.fixed,
                )?
            {
                continue;
            }
            let key = if keys {
                decoded(scratch[j], node, span.start + j, self.key, wide_key)
            } else if let Some(run) = &sparse_keys {
                run.get(j)
            } else {
                node.integer_at(span.start + j, self.key, self.ty)
            };
            let id = ordinal(
                key,
                &mut self.recent,
                &mut self.stars,
                index,
                &mut fold.budget,
                meter,
            )?;
            self.stars[id] += 1;
            if EXACT {
                let t = self.exact.as_ref().unwrap();
                let totals = &mut fold.totals[0];
                if id == totals.len() {
                    totals.push(fixed::Total::default());
                }
                let value = if t.col == self.key {
                    key
                } else if exact_decoded {
                    decoded(
                        exact_values[j],
                        node,
                        span.start + j,
                        t.col,
                        t.ty.class_body_width() == 8,
                    )
                } else {
                    node.integer_at(span.start + j, t.col, t.ty)
                };
                if let Some(x) = value {
                    let total = &mut totals[id];
                    total.add(i128::from(x), t.slot)?;
                    extra += t.uses * total.charge;
                    let (old, new) = total.payload();
                    if old != new
                        && !fold
                            .budget
                            .replace(meter, old * t.uses as usize, new * t.uses as usize)
                    {
                        return Err(());
                    }
                }
            }
            if !EXACT || !self.inputs.is_empty() {
                ids[n] = id;
                if !SELECTED {
                    rows[n] = j as u8;
                }
            }
            n += 1;
        }
        for input in &mut self.inputs {
            input.values.resize_with(self.stars.len(), Stats::default);
            let values = if exact_decoded && self.exact.as_ref().is_some_and(|t| t.col == input.col)
            {
                Some(exact_values.as_slice())
            } else if SELECTED {
                self.filter.as_ref().and_then(|f| f.values(input.col))
            } else {
                None
            };
            let values = if values.is_none()
                && input.col != self.key
                && n * 2 >= span.len()
                && node.packed.as_ref().is_some_and(|p| {
                    p.decode_group_integers(input.col, span.clone(), &mut scratch[..span.len()])
                }) {
                Some(scratch.as_slice())
            } else {
                values
            };
            let run = if values.is_none() {
                bind(input.col)
            } else {
                None
            };
            let wide = input.ty.class_body_width() == 8;
            for i in 0..n {
                let j = rows[i] as usize;
                let x = if input.col == self.key {
                    index.keys[ids[i]]
                } else if let Some(xs) = values {
                    decoded(xs[j], node, span.start + j, input.col, wide)
                } else if let Some(r) = &run {
                    r.get(j)
                } else {
                    node.integer_at(span.start + j, input.col, input.ty)
                };
                if let Some(x) = x {
                    let s = &mut input.values[ids[i]];
                    if input.sum {
                        s.sum = s.sum.checked_add(x).ok_or(())?;
                    }
                    s.lo = if s.count == 0 { x } else { s.lo.min(x) };
                    s.hi = if s.count == 0 { x } else { s.hi.max(x) };
                    s.count += 1;
                }
            }
        }
        stage.filtered += filter_cost;
        fold.kept += n as i64;
        Ok(extra + filter_cost + n as i64 * fold.folds.len() as i64 * COSTS.aggregate_accumulate)
    }

    pub(super) fn finish(self, folds: &mut [Fold]) {
        for (op, slot) in folds.iter_mut().zip(self.slots) {
            if matches!(op, Fold::Decimal { .. }) {
                continue; // Already accumulated in the chain's shared totals.
            }
            let Fold::Integer(kind, out) = op else {
                unreachable!()
            };
            let Some(input) = slot else {
                out.extend(self.stars.iter().copied().map(Some));
                continue;
            };
            out.extend(self.inputs[input].values.iter().map(|s| match kind {
                IntegerFold::Count(_) => Some(s.count),
                IntegerFold::Sum(_) => (s.count > 0).then_some(s.sum),
                IntegerFold::Min(_) => (s.count > 0).then_some(s.lo),
                IntegerFold::Max(_) => (s.count > 0).then_some(s.hi),
                _ => unreachable!("bound integer aggregate"),
            }));
        }
    }
}

#[inline]
fn decoded(x: i64, node: &Node, i: usize, col: usize, wide: bool) -> Option<i64> {
    if wide && x == i64::MAX {
        return (!node.col_is_null(i, col)).then_some(x);
    }
    (x != i64::MAX).then_some(x)
}

#[inline]
fn ordinal(
    key: Option<i64>,
    recent: &mut [i32; 4096],
    stars: &mut Vec<i64>,
    index: &mut GroupIndex<i64>,
    budget: &mut Budget,
    meter: &Meter,
) -> std::result::Result<usize, ()> {
    let x = key.unwrap_or(i64::MAX) as u64;
    let high = x.wrapping_add(2048) >> 12;
    let bucket = (x ^ (high.wrapping_mul(0x9e37_79b1) >> 4)) as usize & 4095;
    let hit = recent[bucket];
    if high == 0 && hit > 0 {
        return Ok(hit as usize - 1);
    }
    if hit < 0 && index.keys[(-hit) as usize - 1] == key {
        return Ok((-hit) as usize - 1);
    }
    let id = index.probe(key, 0, budget, meter)?;
    let entry = i32::try_from(id + 1).unwrap_or(0);
    recent[bucket] = if high == 0 { entry } else { -entry };
    if id == stars.len() {
        stars.push(0);
    }
    Ok(id)
}
