//! Direct integer GROUP BY. Resolve keys in scan order, then scatter each
//! input once per survivor, sharing its statistics across output slots.
use super::*;
use crate::pmap::Node;
use std::num::NonZeroI64;
use std::ops::Range;

struct Stats {
    count: i64,
    sum: i64,
    lo: i64,
    hi: i64,
}

impl Default for Stats {
    fn default() -> Self {
        // Count determines whether the result is NULL. The two bounds
        // make the first non-null value an ordinary min/max update.
        Self {
            count: 0,
            sum: 0,
            lo: i64::MAX,
            hi: i64::MIN,
        }
    }
}

struct Input {
    col: usize,
    ty: ScalarType,
    sum: bool,
    extrema: bool,
    values: Vec<Stats>,
}

impl Input {
    #[inline]
    fn add(&mut self, id: usize, x: i64, extrema: bool) -> std::result::Result<(), ()> {
        let s = &mut self.values[id];
        if self.sum {
            s.sum = s.sum.checked_add(x).ok_or(())?;
        }
        if extrema {
            s.lo = s.lo.min(x);
            s.hi = s.hi.max(x);
        }
        s.count += 1;
        Ok(())
    }
}

// One decoded window per distinct exact operand. Repeated SUM/AVG
// occurrences share the value and the associated group total.
const MAX_EXACT_WINDOWS: usize = 64;

// Keep NULL out of the integer hash domain, including i64::MAX. A
// repeated NULL then takes the same direct lookup as a small integer.
const NULL_SLOT: usize = 4096;
pub(super) type Recent = [i32; NULL_SLOT + 1];

pub(super) fn recent() -> Box<Recent> {
    Box::new([0; NULL_SLOT + 1])
}

struct Exact {
    operand: fixed::IntegerSeries,
    slot: fixed::Slot,
    values: Box<[Option<i64>; INTEGER_BATCH]>,
}

// The source slots stay unmodified. Lookup sees the derived key, while a
// repeated column in a second key or aggregate still sees the original value.
#[derive(Clone, Copy)]
enum Bucket {
    Quotient(NonZeroI64),
    Remainder(NonZeroI64),
    Conditional(usize),
}

struct Conditional {
    branch: usize,
    values: [Option<i64>; INTEGER_BATCH],
}

#[derive(Clone, Copy)]
struct Key {
    col: usize,
    ty: ScalarType,
    bucket: Option<Bucket>,
}

impl Key {
    fn bind(stage: &Project, slot: usize, cases: &mut Vec<Conditional>) -> Option<Self> {
        let Some(projection) = stage.exprs.get(slot)? else {
            let branch = stage.branches.iter().position(|(i, _)| *i == slot)?;
            let Branch::Case(IntegerInput::Column(col, ty), ..) = stage.branches[branch].1 else {
                return None;
            };
            let bucket = Some(Bucket::Conditional(cases.len()));
            cases.push(Conditional {
                branch,
                values: [None; INTEGER_BATCH],
            });
            return Some(Self { col, ty, bucket });
        };
        let IntegerInput::Column(col, ty) = projection.left else {
            return None;
        };
        let bucket = match projection.arithmetic {
            None => None,
            // Truncation toward zero cannot increase the magnitude. Leave
            // MIN / -1 and any narrowing conversion to checked evaluation.
            Some((op, IntegerInput::Literal(n), result))
                if n != -1 && result.class_body_width() >= ty.class_body_width() =>
            {
                let divisor = NonZeroI64::new(n)?;
                Some(match op {
                    ArithOp::Div => Bucket::Quotient(divisor),
                    ArithOp::Mod => Bucket::Remainder(divisor),
                    _ => return None,
                })
            }
            _ => return None,
        };
        Some(Self { col, ty, bucket })
    }

    #[inline]
    fn project(self, value: Option<i64>, cases: &[Conditional], j: usize) -> Option<i64> {
        match self.bucket {
            None => value,
            Some(Bucket::Quotient(n)) => Some(value? / n.get()),
            Some(Bucket::Remainder(n)) => Some(value? % n.get()),
            Some(Bucket::Conditional(i)) => cases[i].values[j],
        }
    }
}

pub(super) struct IntegerGroups<'a> {
    log: Option<&'a paths::PathLog>,
    exact: Vec<Exact>,
    // In aggregate order, (total index, first occurrence). The memory
    // charge can shrink as well as grow, so preserve interleaved uses.
    transitions: Vec<(usize, bool)>,
    second: Option<Key>,
    key: Key,
    cases: Vec<Conditional>,
    // Positive entries identify a small key exactly. Negative entries
    // cache other keys and require a full comparison.
    filter: Option<selection::Selection>,
    stars: Vec<i64>,
    inputs: Vec<Input>,
    float_cols: Vec<usize>,
    slots: Vec<Option<usize>>,
}

impl<'a> IntegerGroups<'a> {
    pub(super) fn bind(
        plan: &SelectPlan,
        types: &[ColType],
        fold: &Chain,
        log: Option<&'a paths::PathLog>,
    ) -> Option<Self> {
        if !fold.text_cols.is_empty() {
            return None;
        }
        let integer = |c| match types.get(c)? {
            ColType::Scalar(t) if t.is_integer() => Some(*t),
            _ => None,
        };
        // The direct aggregate projection puts keys in leading slots.
        // A plan key itself may be a synthetic ordinal beyond the schema.
        let stage = &fold.stages[0];
        let mut cases = Vec::new();
        let key = Key::bind(stage, 0, &mut cases)?;
        let second = match &fold.groups {
            Groups::Integer(..) => None,
            Groups::Tuple(index)
                if matches!(
                    index.columns.as_slice(),
                    [tuple::Key::Integer(0, _), tuple::Key::Integer(1, _)]
                ) =>
            {
                Some(Key::bind(stage, 1, &mut cases)?)
            }
            _ => return None,
        };
        let mut exact = Vec::new();
        let mut transitions = Vec::new();
        let mut inputs = Vec::<Input>::new();
        let float_cols = fold
            .floats
            .iter()
            .map(|f| stage.words.iter().position(|(c, _)| *c == f.column))
            .collect::<Option<Vec<_>>>()?;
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
            if matches!(op, Fold::Float { .. }) {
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
                        extrema: false,
                        values: vec![],
                    });
                    inputs.len() - 1
                });
            inputs[slot].sum |= spec.plan == AggPlan::SumInt;
            inputs[slot].extrema |= matches!(spec.plan, AggPlan::Min | AggPlan::Max);
            slots.push(Some(slot));
        }
        Some(Self {
            log,
            exact,
            transitions,
            key,
            second,
            cases,
            filter: plan
                .filter
                .get()
                .and_then(|e| selection::Selection::bind(e, types, &[])),
            stars: vec![],
            inputs,
            float_cols,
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
        // Keep arithmetic dispatch out of both the single-key and pair
        // lookup loops when grouping on stored columns.
        if self.key.bucket.is_some() || self.second.is_some_and(|k| k.bucket.is_some()) {
            self.fold_batch::<true>(fold, node, span, meter)
        } else {
            self.fold_batch::<false>(fold, node, span, meter)
        }
    }

    fn fold_batch<const BUCKET: bool>(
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
            .and_then(|f| f.select(node, span.clone(), meter, self.log));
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
            (false, false) => {
                self.reduce::<false, false, BUCKET>(fold, node, span, meter, &rows, n, cache)
            }
            (true, false) => {
                self.reduce::<true, false, BUCKET>(fold, node, span, meter, &rows, n, cache)
            }
            (false, true) => {
                self.reduce::<false, true, BUCKET>(fold, node, span, meter, &rows, n, cache)
            }
            (true, true) => {
                self.reduce::<true, true, BUCKET>(fold, node, span, meter, &rows, n, cache)
            }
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

    fn reduce<const SELECTED: bool, const EXACT: bool, const BUCKET: bool>(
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
        // Decode contiguous windows in bulk. For sparse selections gather
        // just the survivors, unless a CASE can also borrow the same inputs
        // for the condition, selected arm and aggregate.
        let mut scratch = [0i64; INTEGER_BATCH];
        let conditional = BUCKET && !self.cases.is_empty();
        let dense = count * 2 >= span.len() || (conditional && count != 0);
        let filter = self.filter.as_ref().filter(|_| cache);
        let decode = |col, out: &mut [i64; INTEGER_BATCH]| {
            dense
                && node.packed.as_ref().is_some_and(|p| {
                    selection::decode(p, col, span.clone(), &mut out[..span.len()], self.log)
                })
        };
        let mut first = [0i64; INTEGER_BATCH];
        let keys = filter
            .and_then(|f| f.values(self.key.col))
            .or_else(|| decode(self.key.col, &mut first).then_some(first.as_slice()));
        let wide_key = self.key.ty.class_body_width() == 8;
        let recent = fold.recent.get_or_insert_with(recent);
        // With a single source for the key and reductions, update the
        // group directly. COUNT(*) includes a NULL bucket, SUM(v) does not.
        if !EXACT
            && !conditional
            && self.float_cols.is_empty()
            && let Some(xs) = keys
            && self.inputs.iter().all(|input| input.col == self.key.col)
            && let Groups::Integer(_, index) = &mut fold.groups
        {
            for i in 0..count {
                let j = if SELECTED { rows[i] as usize } else { i };
                let x = decoded(xs[j], node, span.start + j, self.key.col, wide_key);
                let id = ordinal(
                    if BUCKET {
                        self.key.project(x, &[], j)
                    } else {
                        x
                    },
                    recent,
                    index,
                    &mut fold.budget,
                    meter,
                )?;
                if id == self.stars.len() {
                    self.stars.push(0);
                }
                self.stars[id] += 1;
                if let Some(input) = self.inputs.first_mut() {
                    if id == input.values.len() {
                        input.values.push(Stats::default());
                    }
                    if let Some(x) = x {
                        input.add(id, x, input.extrema)?;
                    }
                }
            }
            return Ok(0);
        }
        let sparse_keys = if dense { None } else { bind(self.key.col) };
        let mut second = [0i64; INTEGER_BATCH];
        let second_values = self.second.and_then(|k| {
            if k.col == self.key.col {
                return keys;
            }
            filter
                .and_then(|f| f.values(k.col))
                .or_else(|| decode(k.col, &mut second).then_some(second.as_slice()))
        });
        let saved_values = |col| {
            if self.key.col == col {
                keys
            } else if self.second.is_some_and(|k| k.col == col) {
                second_values
            } else {
                filter.and_then(|f| f.values(col))
            }
        };
        if EXACT {
            for t in &mut self.exact {
                t.prepare(
                    node,
                    &span,
                    &mut scratch,
                    SELECTED.then_some(&rows[..count]),
                    saved_values,
                    self.log,
                )?;
            }
        }
        let mut extra = 0;
        if BUCKET {
            for case in &mut self.cases {
                extra += case.prepare(
                    &fold.stages[0],
                    node,
                    &span,
                    SELECTED.then_some(&rows[..count]),
                    saved_values,
                    &mut scratch,
                    self.log,
                )?;
            }
        }
        let mut ids = [0usize; INTEGER_BATCH];
        // A positive cache entry identifies a compact key exactly. For
        // stored narrow keys MAX unambiguously means NULL. Consume just
        // the known prefix, leaving admission and collisions to ordinal.
        let mut start = 0;
        if !BUCKET
            && !SELECTED
            && !EXACT
            && !wide_key
            && self.second.is_none()
            && let Some(xs) = keys
        {
            for &x in &xs[..count] {
                let slot = if x == i64::MAX {
                    NULL_SLOT
                } else if (-2048..2048).contains(&x) {
                    x as usize & (NULL_SLOT - 1)
                } else {
                    break;
                };
                let hit = recent[slot];
                if hit <= 0 {
                    break;
                }
                let id = hit as usize - 1;
                self.stars[id] += 1;
                ids[start] = id;
                start += 1;
            }
        }
        for i in start..count {
            let j = if SELECTED { rows[i] as usize } else { i };
            let source = if let Some(xs) = keys {
                decoded(xs[j], node, span.start + j, self.key.col, wide_key)
            } else if let Some(run) = &sparse_keys {
                run.get(j)
            } else {
                node.integer_at(span.start + j, self.key.col, self.key.ty)
            };
            let key = if BUCKET {
                self.key.project(source, &self.cases, j)
            } else {
                source
            };
            let id = match &mut fold.groups {
                Groups::Integer(_, index) => ordinal(key, recent, index, &mut fold.budget, meter)?,
                Groups::Tuple(index) => {
                    let k = self.second.unwrap();
                    let b = if BUCKET && k.col == self.key.col {
                        source
                    } else if let Some(xs) = second_values {
                        decoded(
                            xs[j],
                            node,
                            span.start + j,
                            k.col,
                            k.ty.class_body_width() == 8,
                        )
                    } else {
                        node.integer_at(span.start + j, k.col, k.ty)
                    };
                    pair_ordinal(
                        [
                            key,
                            if BUCKET {
                                k.project(b, &self.cases, j)
                            } else {
                                b
                            },
                        ],
                        recent,
                        index,
                        &fold.fixed,
                        &mut fold.budget,
                        meter,
                    )?
                }
                _ => unreachable!(),
            };
            if id == self.stars.len() {
                self.stars.push(0);
            }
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
            if !EXACT || !self.inputs.is_empty() || !self.float_cols.is_empty() {
                ids[i] = id;
            }
        }
        let n = count;
        for (input, &col) in fold.floats.iter_mut().zip(&self.float_cols) {
            input.resize(self.stars.len());
            input.scatter(
                node,
                &fold.stages[0].words[col].1,
                span.start,
                &ids[..n],
                SELECTED.then_some(rows),
            )?;
        }
        for input in &mut self.inputs {
            input.values.resize_with(self.stars.len(), Stats::default);
            let saved = self.exact.iter().find(|t| {
                t.operand.steps.is_empty()
                    && matches!(t.operand.first, IntegerInput::Column(c,_) if c==input.col)
            });
            let values = saved_values(input.col);
            let values = if values.is_none() && saved.is_none() && decode(input.col, &mut scratch) {
                Some(scratch.as_slice())
            } else {
                values
            };
            let wide = input.ty.class_body_width() == 8;
            // Narrow decoded slots have an unambiguous NULL marker.
            // Decide the reader once, before scattering the window.
            if !EXACT
                && !wide
                && let Some(xs) = values
            {
                for i in 0..n {
                    let j = if SELECTED { rows[i] as usize } else { i };
                    if xs[j] != i64::MAX {
                        input.add(ids[i], xs[j], true)?;
                    }
                }
                continue;
            }
            let run = if values.is_none() {
                bind(input.col)
            } else {
                None
            };
            for i in 0..n {
                let j = if SELECTED { rows[i] as usize } else { i };
                let x = if let Some(t) = saved {
                    t.values[j]
                } else if let Some(xs) = values {
                    decoded(xs[j], node, span.start + j, input.col, wide)
                } else if let Some(r) = &run {
                    r.get(j)
                } else {
                    node.integer_at(span.start + j, input.col, input.ty)
                };
                if let Some(x) = x {
                    // The general scatter keeps both extrema branch-free
                    // for stored keys. The fused bucket kernel above can
                    // skip that work for a SUM-only operand.
                    input.add(ids[i], x, true)?;
                }
            }
        }
        Ok(extra)
    }

    pub(super) fn finish(self, folds: &mut [Fold]) {
        for (op, slot) in folds.iter_mut().zip(self.slots) {
            if matches!(op, Fold::Decimal { .. } | Fold::Float { .. }) {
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
pub(super) fn ordinal(
    key: Option<i64>,
    recent: &mut Recent,
    index: &mut GroupIndex<i64>,
    budget: &mut Budget,
    meter: &Meter,
) -> std::result::Result<usize, ()> {
    let x = key.unwrap_or(0) as u64;
    let high = x.wrapping_add(2048) >> 12;
    let bucket = if key.is_none() {
        NULL_SLOT
    } else {
        (x ^ (high.wrapping_mul(0x9e37_79b1) >> 4)) as usize & (NULL_SLOT - 1)
    };
    let hit = recent[bucket];
    if high == 0 && hit > 0 {
        return Ok(hit as usize - 1);
    }
    if hit < 0 && index.keys[(-hit) as usize - 1] == key {
        return Ok((-hit) as usize - 1);
    }
    let id = index.integer(key, budget, meter)?;
    let entry = i32::try_from(id + 1).unwrap_or(0);
    recent[bucket] = if high == 0 { entry } else { -entry };
    Ok(id)
}

impl Conditional {
    // Partition survivor positions once. A NULL condition joins the ELSE
    // positions. As with exact operands, a checked arithmetic failure
    // returns to ordered evaluation before the window is admitted.
    fn prepare<'a>(
        &mut self,
        stage: &Project,
        node: &Node,
        span: &Range<usize>,
        selected: Option<&[u8]>,
        saved: impl Fn(usize) -> Option<&'a [i64]>,
        scratch: &mut [i64; INTEGER_BATCH],
        log: Option<&paths::PathLog>,
    ) -> std::result::Result<i64, ()> {
        let Branch::Case(IntegerInput::Column(col, ty), test, yes, no) =
            &stage.branches[self.branch].1
        else {
            unreachable!()
        };
        let n = selected.map_or(span.len(), <[u8]>::len);
        let mut positions = [0u8; INTEGER_BATCH];
        let mut matched = 0;
        let mut other = n;
        let guard = saved(*col);
        let wide = ty.class_body_width() == 8;
        for i in 0..n {
            let j = selected.map_or(i, |rows| rows[i] as usize);
            let x = match guard {
                Some(xs) => decoded(xs[j], node, span.start + j, *col, wide),
                None => node.integer_at(span.start + j, *col, *ty),
            };
            if test.passes(x) {
                positions[matched] = j as u8;
                matched += 1;
            } else {
                other -= 1;
                positions[other] = j as u8;
            }
        }
        let mut work = n as i64 * (COSTS.operator_eval + test.cost());
        let (taken, other) = positions[..n].split_at(matched);
        for (rows, arm) in [(taken, yes), (other, no)] {
            if rows.is_empty() {
                continue;
            }
            let Some(p) = arm else {
                for &r in rows {
                    self.values[r as usize] = None;
                }
                continue;
            };
            work += p.cost() * rows.len() as i64;
            // The common forms k/d and d/k have one nonliteral input.
            // Borrow its original slots when the predicate already read it.
            let input = match p.left {
                IntegerInput::Column(..) => Some(p.left),
                _ => p.arithmetic.map(|(_, right, _)| right),
            };
            let column = match input {
                Some(IntegerInput::Column(c, _)) => saved(c)
                    .or_else(|| {
                        selection::decode(
                            node.packed.as_ref()?,
                            c,
                            span.clone(),
                            &mut scratch[..span.len()],
                            log,
                        )
                        .then_some(scratch.as_slice())
                    })
                    .map(|xs| (c, xs)),
                _ => None,
            };
            for &r in rows {
                let j = r as usize;
                self.values[j] = p.eval(|x| {
                    if let IntegerInput::Column(c, ty) = x
                        && let Some((k, xs)) = column
                        && c == k
                    {
                        return decoded(xs[j], node, span.start + j, c, ty.class_body_width() == 8);
                    }
                    x.read(node, span.start + j)
                })?;
            }
        }
        Ok(work)
    }
}

impl Exact {
    // Each operation consumes the previous window and one decoded
    // operand. Never substitute a sentinel for a valid arithmetic result.
    fn prepare<'a>(
        &mut self,
        node: &Node,
        span: &Range<usize>,
        scratch: &mut [i64; INTEGER_BATCH],
        selected: Option<&[u8]>,
        saved: impl Fn(usize) -> Option<&'a [i64]>,
        log: Option<&paths::PathLog>,
    ) -> std::result::Result<(), ()> {
        let mut apply = |input: IntegerInput, operation: Option<(ArithOp, ScalarType)>| {
            let packed = match input {
                IntegerInput::Column(c, ty) => saved(c)
                    .or_else(|| {
                        selection::decode(
                            node.packed.as_ref()?,
                            c,
                            span.clone(),
                            &mut scratch[..span.len()],
                            log,
                        )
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
    recent: &mut Recent,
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
    let id = index.probe(|i| pair[i], &[], &[], fixed, &mut work, budget, meter)?;
    debug_assert_eq!(work, 0);
    recent[bucket] = i32::try_from(id + 1).unwrap_or(0);
    Ok(id)
}
