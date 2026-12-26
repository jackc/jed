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

// One decoded window per distinct exact operand. Repeated SUM/AVG
// occurrences share the value and the associated group total.
const MAX_EXACT_WINDOWS: usize = 64;

struct Exact {
    operand: fixed::IntegerSeries,
    slot: fixed::Slot,
    values: Box<[Option<i64>; INTEGER_BATCH]>,
}

pub(super) struct IntegerGroups {
    exact: Vec<Exact>,
    // In aggregate order, (total index, first occurrence). The memory
    // charge can shrink as well as grow, so preserve interleaved uses.
    transitions: Vec<(usize, bool)>,
    second: Option<(usize, ScalarType)>,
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
        if !fold.text_cols.is_empty() || !plan.group_exprs.is_empty() {
            return None;
        }
        let integer = |c| match types.get(c)? {
            ColType::Scalar(t) if t.is_integer() => Some(*t),
            _ => None,
        };
        let (key, second) = match (plan.group_keys.as_slice(), &fold.groups) {
            ([key], Groups::Integer(..)) => (*key, None),
            ([key, b], Groups::Tuple(index))
                if matches!(
                    index.columns.as_slice(),
                    [tuple::Key::Integer(0, _), tuple::Key::Integer(1, _)]
                ) =>
            {
                (*key, Some((*b, integer(*b)?)))
            }
            _ => return None,
        };
        let mut exact = Vec::new();
        let mut transitions = Vec::new();
        let mut inputs = Vec::<Input>::new();
        let mut slots = Vec::new();
        for (spec, op) in plan.agg_specs.iter().zip(&fold.folds) {
            if spec.plan == AggPlan::CountStar {
                slots.push(None);
                continue;
            }
            if let Fold::Decimal {
                slot, index, first, ..
            } = op
            {
                if *first {
                    // Keep scratch bounded even for a wide SELECT. The
                    // chain can still execute its ordinary typed row loop.
                    if exact.len() == MAX_EXACT_WINDOWS {
                        return None;
                    }
                    debug_assert_eq!(*index, exact.len());
                    exact.push(Exact {
                        operand: fold.fixed.series(*slot)?,
                        slot: *slot,
                        values: Box::new([None; INTEGER_BATCH]),
                    });
                }
                transitions.push((*index, *first));
                slots.push(None);
                continue;
            }
            let Some(RExpr::Column(col)) = spec.operand.as_ref() else {
                return None;
            };
            let ty = integer(*col)?;
            if !matches!(op, Fold::Integer(..)) {
                return None;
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
            transitions,
            key,
            second,
            ty: integer(key)?,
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
        let (n, cost, filtered) = if let Some((n, cost)) = selected {
            rows[..n].copy_from_slice(&self.filter.as_ref().unwrap().rows[..n]);
            (n, cost, true)
        } else if let Some(test) = &fold.stages[0].test {
            // Filter before checked arithmetic, even on an unsupported page.
            let (mut n, mut cost) = (0, 0);
            for (j, i) in span.clone().enumerate() {
                if test.passes(Source::Leaf(node, i), &[], &mut cost, &mut fold.fixed)? {
                    rows[n] = j as u8;
                    n += 1;
                }
            }
            (n, cost, true)
        } else {
            (span.len(), 0, false)
        };
        fold.stages[0].filtered += cost;
        let cache = selected.is_some();
        let work = match (filtered, !self.exact.is_empty()) {
            (false, false) => self.reduce::<false, false>(fold, node, span, meter, &rows, n, cache),
            (true, false) => self.reduce::<true, false>(fold, node, span, meter, &rows, n, cache),
            (false, true) => self.reduce::<false, true>(fold, node, span, meter, &rows, n, cache),
            (true, true) => self.reduce::<true, true>(fold, node, span, meter, &rows, n, cache),
        }?;
        // Key-only counts and reductions with operands emit and charge
        // the same logical rows at the same checkpoint.
        let stage = &mut fold.stages[0];
        let projected = n as i64 * stage.unit;
        stage.projected += projected;
        fold.kept += n as i64;
        Ok(work
            + cost
            + projected
            + n as i64 * fold.folds.len() as i64 * COSTS.aggregate_accumulate)
    }

    fn reduce<const SELECTED: bool, const EXACT: bool>(
        &mut self,
        fold: &mut Chain,
        node: &Node,
        span: Range<usize>,
        meter: &Meter,
        rows: &[u8; INTEGER_BATCH],
        count: usize,
        cache: bool,
    ) -> std::result::Result<i64, ()> {
        let bind = |col| node.packed.as_ref()?.integer_run(col, span.clone());
        // Decode contiguous windows in bulk. For sparse selections it is
        // cheaper to gather just the survivors.
        let mut scratch = [0i64; INTEGER_BATCH];
        let dense = count * 2 >= span.len();
        let filter = self.filter.as_ref().filter(|_| cache);
        if EXACT {
            for t in &mut self.exact {
                t.prepare(
                    node,
                    &span,
                    &mut scratch,
                    SELECTED.then_some(&rows[..count]),
                    filter,
                )?;
            }
        }
        let keys = dense
            && node.packed.as_ref().is_some_and(|p| {
                p.decode_group_integers(self.key, span.clone(), &mut scratch[..span.len()])
            });
        // A plain COUNT(*) needs no per-row group IDs, second key or
        // subsequent operand pass. Increment the count while reading keys.
        if !EXACT
            && !SELECTED
            && keys
            && self.inputs.is_empty()
            && let Groups::Integer(_, index) = &mut fold.groups
        {
            let wide = self.ty.class_body_width() == 8;
            for (i, &x) in scratch[..count].iter().enumerate() {
                let key = decoded(x, node, span.start + i, self.key, wide);
                let id = ordinal(
                    key,
                    &mut self.recent,
                    &mut self.stars,
                    index,
                    &mut fold.budget,
                    meter,
                )?;
                self.stars[id] += 1;
            }
            return Ok(0);
        }
        let sparse_keys = if dense { None } else { bind(self.key) };
        let mut second = [0i64; INTEGER_BATCH];
        let second_decoded = dense
            && self.second.is_some_and(|(c, _)| {
                node.packed.as_ref().is_some_and(|p| {
                    p.decode_group_integers(c, span.clone(), &mut second[..span.len()])
                })
            });
        let wide_key = self.ty.class_body_width() == 8;
        let mut extra = 0;
        let mut ids = [0usize; INTEGER_BATCH];
        for i in 0..count {
            let j = if SELECTED { rows[i] as usize } else { i };
            let key = if keys {
                decoded(scratch[j], node, span.start + j, self.key, wide_key)
            } else if let Some(run) = &sparse_keys {
                run.get(j)
            } else {
                node.integer_at(span.start + j, self.key, self.ty)
            };
            let id = match &mut fold.groups {
                Groups::Integer(_, index) => ordinal(
                    key,
                    &mut self.recent,
                    &mut self.stars,
                    index,
                    &mut fold.budget,
                    meter,
                )?,
                Groups::Tuple(index) => {
                    let (c, ty) = self.second.unwrap();
                    let b = if second_decoded {
                        decoded(
                            second[j],
                            node,
                            span.start + j,
                            c,
                            ty.class_body_width() == 8,
                        )
                    } else {
                        node.integer_at(span.start + j, c, ty)
                    };
                    let id = pair_ordinal(
                        [key, b],
                        &mut self.recent,
                        index,
                        &fold.fixed,
                        &mut fold.budget,
                        meter,
                    )?;
                    if id == self.stars.len() {
                        self.stars.push(0);
                    }
                    id
                }
                _ => unreachable!(),
            };
            self.stars[id] += 1;
            if EXACT {
                for &(index, first) in &self.transitions {
                    let t = &self.exact[index];
                    let totals = &mut fold.totals[index];
                    if id == totals.len() {
                        totals.push(fixed::Total::default());
                    }
                    let Some(x) = t.values[j] else {
                        continue;
                    };
                    let total = &mut totals[id];
                    if first {
                        total.add(i128::from(x), t.slot)?;
                    }
                    extra += total.charge;
                    let (old, new) = total.payload();
                    if old != new && !fold.budget.replace(meter, old, new) {
                        return Err(());
                    }
                }
            }
            if !EXACT || !self.inputs.is_empty() {
                ids[i] = id;
            }
        }
        let n = count;
        for input in &mut self.inputs {
            input.values.resize_with(self.stars.len(), Stats::default);
            let saved = self.exact.iter().find(|t| {
                t.operand.steps.is_empty()
                    && matches!(t.operand.first, IntegerInput::Column(c,_) if c==input.col)
            });
            let key_values = match &fold.groups {
                Groups::Integer(_, index) if input.col == self.key => Some(&index.keys),
                Groups::Tuple(index) => {
                    let n = if input.col == self.key { 0 } else { 1 };
                    match &index.columns[n] {
                        tuple::Key::Integer(_, vs)
                            if n == 0 || self.second.unwrap().0 == input.col =>
                        {
                            Some(vs)
                        }
                        _ => None,
                    }
                }
                _ => None,
            };
            let values = filter.and_then(|f| f.values(input.col));
            let values = if values.is_none()
                && saved.is_none()
                && key_values.is_none()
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
                let j = if SELECTED { rows[i] as usize } else { i };
                let x = if let Some(keys) = key_values {
                    keys[ids[i]]
                } else if let Some(t) = saved {
                    t.values[j]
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
        Ok(extra)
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

impl Exact {
    // Each operation consumes the previous window and one decoded
    // operand. Never substitute a sentinel for a valid arithmetic result.
    fn prepare(
        &mut self,
        node: &Node,
        span: &Range<usize>,
        scratch: &mut [i64; INTEGER_BATCH],
        selected: Option<&[u8]>,
        filter: Option<&selection::Selection>,
    ) -> std::result::Result<(), ()> {
        let mut apply = |input: IntegerInput, operation: Option<(ArithOp, ScalarType)>| {
            let packed = match input {
                IntegerInput::Column(c, ty) => filter
                    .and_then(|f| f.values(c))
                    .or_else(|| {
                        node.packed
                            .as_ref()?
                            .decode_group_integers(c, span.clone(), &mut scratch[..span.len()])
                            .then_some(scratch.as_slice())
                    })
                    .map(|xs| (xs, c, ty.class_body_width() == 8)),
                _ => None,
            };
            for i in 0..selected.map_or(span.len(), <[u8]>::len) {
                let j = selected.map_or(i, |rows| rows[i] as usize);
                let x = if let Some((xs, col, wide)) = packed {
                    decoded(xs[j], node, span.start + j, col, wide)
                } else {
                    input.read(node, span.start + j)
                };
                self.values[j] = match operation {
                    Some((op, ty)) => match (self.values[j], x) {
                        (Some(a), Some(b)) => Some(fixed::checked_integer(op, ty, a, b)?),
                        _ => None,
                    },
                    None => x,
                };
            }
            Ok(())
        };
        apply(self.operand.first, None)?;
        for &(op, input, ty) in &self.operand.steps {
            apply(input, Some((op, ty)))?;
        }
        Ok(())
    }
}

// Keep a small, direct ordinal hint for frequent combinations. The
// tuple index still owns admission, equality (including NULL) and order.
#[inline]
fn pair_ordinal(
    pair: [Option<i64>; 2],
    recent: &mut [i32; 4096],
    index: &mut TupleIndex,
    fixed: &fixed::Program,
    budget: &mut Budget,
    meter: &Meter,
) -> std::result::Result<usize, ()> {
    let [a, b] = pair;
    let x = a.unwrap_or(i64::MAX) as usize;
    let y = b.unwrap_or(i64::MAX) as usize;
    let bucket = (x.wrapping_mul(257) ^ y) & 4095;
    let hit = recent[bucket] as usize;
    if hit != 0
        && let [tuple::Key::Integer(_, xs), tuple::Key::Integer(_, ys)] = index.columns.as_slice()
        && xs[hit - 1] == a
        && ys[hit - 1] == b
    {
        return Ok(hit - 1);
    }
    let mut work = 0;
    let id = index.probe(|i| pair[i], &[], fixed, &mut work, budget, meter)?;
    debug_assert_eq!(work, 0);
    recent[bucket] = i32::try_from(id + 1).unwrap_or(0);
    Ok(id)
}
