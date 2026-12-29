//! Whole-table reductions over bounded leaf spans. The caller owns scan
//! progress, the group reservation and all logical aggregate charges.
use super::*;
use crate::pmap::Node;
use std::ops::Range;

struct Exact {
    first: usize,
    copies: i64,
    total: pipeline::IntegerSum,
}

#[derive(Default)]
struct Column {
    col: usize,
    // COUNT(column) needs only the bitmap, including for wide fixed types.
    values: Option<ScalarType>,
    tag: Option<crate::host_type::HostEntry>,
    need_extrema: bool,
    need_sum: bool,
    exact: Option<Box<Exact>>,
    count: i64,
    sum: i64,
    lo: i64,
    hi: i64,
}

impl Column {
    #[inline]
    fn add(&mut self, x: i64) {
        self.count += 1;
        if self.need_sum {
            self.sum += x;
        }
        self.lo = self.lo.min(x);
        self.hi = self.hi.max(x);
    }

    fn reset(&mut self) {
        self.count = 0;
        self.sum = 0;
        self.lo = i64::MAX;
        self.hi = i64::MIN;
    }

    // Keep each width's reduction separate from the larger scan state
    // machine so the inner loop can keep all partials in registers.
    #[inline(never)]
    fn reduce_dense(
        &mut self,
        base: i64,
        words: impl ExactSizeIterator<Item = u32>,
        test: Option<&pipeline::IntegerPredicate>,
    ) {
        // At most 256 unsigned words of at most 32 bits each. Both the
        // offset total and the final base adjustment fit in i64.
        let (mut lo, mut hi, mut sum) = (u32::MAX, 0, 0i64);
        if let Some(test) = test {
            let Some((start, span)) = test.word_range() else {
                return;
            };
            // Translate the sign-flipped i32 interval into this run's
            // offset domain. Wrapping also covers the two sides of <>.
            let start = start.wrapping_sub((base as u32) ^ (1 << 31));
            let mut count = 0u32;
            if self.need_extrema {
                for x in words {
                    let keep = x.wrapping_sub(start) <= span;
                    count += u32::from(keep);
                    lo = lo.min(if keep { x } else { u32::MAX });
                    let selected = if keep { x } else { 0 };
                    hi = hi.max(selected);
                    sum += i64::from(selected);
                }
            } else {
                for x in words {
                    let keep = x.wrapping_sub(start) <= span;
                    count += u32::from(keep);
                    sum += if keep { i64::from(x) } else { 0 };
                }
            }
            self.count = i64::from(count);
        } else {
            self.count = words.len() as i64;
            if self.need_extrema {
                for x in words {
                    lo = lo.min(x);
                    hi = hi.max(x);
                    if self.need_sum {
                        sum += i64::from(x);
                    }
                }
            } else {
                for x in words {
                    sum += i64::from(x);
                }
            }
        }
        self.lo = base + i64::from(lo);
        self.hi = base + i64::from(hi);
        self.sum = sum + base * self.count;
    }

    fn reduce(
        &mut self,
        node: &Node,
        range: Range<usize>,
        test: Option<&pipeline::IntegerPredicate>,
        log: Option<&paths::PathLog>,
    ) {
        self.reset();
        let Some(ty) = self.values else {
            self.count = match &node.packed {
                Some(p) => range.len() - p.fixed_null_count(self.col, range),
                None => range.filter(|&i| !node.col_is_null(i, self.col)).count(),
            } as i64;
            return;
        };
        // A plain signed word is a sign-flipped unsigned word minus its
        // bias. A narrow run just shifts that origin by the stored base.
        if let Some(p) = &node.packed
            && let Some((base, width, bytes)) = p
                .integer_run(self.col, range.clone())
                .and_then(|run| run.dense())
        {
            if let Some(log) = log {
                let bytes_read = if test.is_some_and(|t| t.word_range().is_none()) {
                    0
                } else {
                    bytes.len()
                };
                log.record("decode/integer", range.len() as i64, 0, bytes_read as i64);
            }
            match width {
                0 => {
                    if test.is_none_or(|t| t.passes(Some(base))) {
                        self.count = range.len() as i64;
                        self.sum = base * self.count;
                        self.lo = base;
                        self.hi = base;
                    }
                }
                1 => self.reduce_dense(base, bytes.iter().copied().map(u32::from), test),
                2 => {
                    let words = bytes
                        .as_chunks::<2>()
                        .0
                        .iter()
                        .map(|&b| u32::from(u16::from_be_bytes(b)));
                    self.reduce_dense(base, words, test);
                }
                4 => {
                    let words = bytes
                        .as_chunks::<4>()
                        .0
                        .iter()
                        .copied()
                        .map(u32::from_be_bytes);
                    self.reduce_dense(base, words, test);
                }
                _ => unreachable!("bound narrow integer width"),
            }
            return;
        }
        // A NULL bitmap does not require slot-by-slot page lookup.
        if let Some(run) = node
            .packed
            .as_ref()
            .and_then(|p| p.integer_run(self.col, range.clone()))
        {
            let mut values = [0i64; 256];
            run.decode(&mut values[..range.len()]);
            for &x in &values[..range.len()] {
                if x != i64::MAX && test.is_none_or(|t| t.passes(Some(x))) {
                    self.add(x);
                }
            }
            return;
        }
        if ty.class_body_width() == 8
            && let Some(p) = &node.packed
        {
            let mut xs = [0; 256];
            if p.decode_group_integers(self.col, range.clone(), &mut xs[..range.len()])
                .is_some()
            {
                for (j, &x) in xs[..range.len()].iter().enumerate() {
                    if (x != i64::MAX || !node.col_is_null(range.start + j, self.col))
                        && test.is_none_or(|t| t.passes(Some(x)))
                    {
                        self.add(x);
                    }
                }
                return;
            }
        }
        // Key-backed slots, exceptions and pending writes.
        for i in range {
            if let Some(x) = node.integer_at(i, self.col, ty)
                && test.is_none_or(|t| t.passes(Some(x)))
            {
                self.add(x);
            }
        }
    }
}

pub(super) struct WholeFold {
    columns: Vec<Column>,
    slots: Vec<Option<usize>>,
    test: Option<pipeline::IntegerPredicate>,
    has_sum: bool,
    selection: Option<pipeline::selection::Selection>,
    test_cost: i64,
    cardinality_cost: i64,
    pub(super) fold_cost: i64,
}

impl WholeFold {
    pub(super) fn bind(plan: &SelectPlan, types: &[ColType], params: &[Value]) -> Option<Self> {
        let mut columns = Vec::<Column>::new();
        let mut slots = Vec::with_capacity(plan.agg_specs.len());
        let mut has_sum = false;
        let integer = |c: usize| pipeline::integer_slot(types.get(c)?);
        let mut selection = None;
        let test = if let Some(expr) = plan.filter.get() {
            // Decimal folds need selected offsets even for a single
            // narrow comparison. They charge each surviving prefix.
            if !plan
                .agg_specs
                .iter()
                .any(|s| matches!(s.plan, AggPlan::SumDecimal | AggPlan::Avg))
                && let Some((col, test)) = pipeline::IntegerPredicate::bound_column(expr, params)
                && integer(col)?.class_body_width() <= 4
            {
                columns.push(Column {
                    col,
                    values: Some(integer(col)?),
                    ..Default::default()
                });
                Some(test)
            } else {
                selection = Some(pipeline::selection::Selection::bind(expr, types, params)?);
                None
            }
        } else {
            None
        };
        // A length-only fold can skip spill accounting if every accessed
        // column has a packed array region. Other scans use the per-record
        // reader, including filtered folds that only need survivor lengths.
        let mut cardinality_cost = 0;
        if plan.filter.get().is_none() {
            for spec in &plan.agg_specs {
                if let Some(col) = cardinality_col(spec) {
                    cardinality_cost += COSTS.operator_eval;
                    if !columns.iter().any(|c| c.col == col) {
                        columns.push(Column {
                            col,
                            ..Default::default()
                        });
                    }
                }
            }
        }
        let reads_text = |c| selection.as_ref().is_some_and(|s| s.reads_text(c));
        for (c, (ty, &used)) in types.iter().zip(&plan.rel_masks[0]).enumerate() {
            if used
                && crate::format::is_spillable(ty)
                && !reads_text(c)
                && !(cardinality_cost != 0 && columns.iter().any(|a| a.col == c))
            {
                return None;
            }
        }
        for (i, spec) in plan.agg_specs.iter().enumerate() {
            if spec.plan == AggPlan::CountStar {
                slots.push(None);
                continue;
            }
            if cardinality_cost != 0 {
                let col = cardinality_col(spec).or_else(|| {
                    // COUNT(array) and COUNT(cardinality(array)) see the same NULLs.
                    operand_col(spec).filter(|_| spec.plan == AggPlan::Count)
                })?;
                let idx = columns.iter().position(|a| a.col == col)?;
                columns[idx].need_sum |= spec.plan == AggPlan::SumInt;
                columns[idx].need_extrema |= matches!(spec.plan, AggPlan::Min | AggPlan::Max);
                has_sum |= columns[idx].need_sum;
                slots.push(Some(idx));
                continue;
            }
            let col = operand_col(spec)?;
            let idx = columns
                .iter()
                .position(|c| c.col == col)
                .unwrap_or_else(|| {
                    columns.push(Column {
                        col,
                        ..Default::default()
                    });
                    columns.len() - 1
                });
            match spec.plan {
                AggPlan::Count => {
                    if !reads_text(col) {
                        crate::format::fixed_value_width(types.get(col)?)?;
                    }
                }
                AggPlan::SumDecimal | AggPlan::Avg => {
                    let ty = integer(col)?;
                    columns[idx].values = Some(ty);
                    let exact = columns[idx].exact.get_or_insert_with(|| {
                        Box::new(Exact {
                            first: i,
                            copies: 0,
                            total: pipeline::IntegerSum::default(),
                        })
                    });
                    exact.copies += 1;
                }
                AggPlan::SumInt | AggPlan::Min | AggPlan::Max => {
                    let ty = integer(col)?;
                    // Wide SUM has an exact decimal transition in the chain.
                    if spec.plan == AggPlan::SumInt && ty.class_body_width() > 4 {
                        return None;
                    }
                    columns[idx].values = Some(ty);
                    if let ColType::Host(h) = &types[col] {
                        columns[idx].tag = Some(h.entry.clone());
                    }
                    columns[idx].need_extrema |= spec.plan != AggPlan::SumInt;
                    columns[idx].need_sum |= spec.plan == AggPlan::SumInt;
                    has_sum |= spec.plan == AggPlan::SumInt;
                }
                _ => return None,
            }
            slots.push(Some(idx));
        }
        Some(Self {
            columns,
            slots,
            selection,
            test_cost: test.as_ref().map_or(0, |t| t.cost()),
            cardinality_cost,
            test,
            has_sum,
            fold_cost: 0,
        })
    }

    // Decline before touching state if a live filter charge can trip the
    // meter or a prefix could overflow even though the final sum fits.
    pub(super) fn reduce(
        &mut self,
        node: &Node,
        range: Range<usize>,
        accs: &mut [Acc],
        meter: &mut Meter,
        log: Option<&paths::PathLog>,
    ) -> Option<usize> {
        let n = range.len() as i64;
        self.fold_cost = self.cardinality_cost * n;
        let mut cost = self.test_cost * n;
        if cost + self.fold_cost > 0 && meter.pending_trips(cost + self.fold_cost) {
            return None;
        }
        if self.has_sum
            && accs.iter().any(|a| match a {
                Acc::SumInt { sum, .. } => {
                    *sum < i64::MIN - n * i64::from(i32::MIN)
                        || *sum > i64::MAX - n * i64::from(i32::MAX)
                }
                _ => false,
            })
        {
            return None;
        }
        let kept = if self.cardinality_cost != 0 {
            let packed = node.packed.as_ref()?;
            for col in &mut self.columns {
                let counts = packed.integer_array_counts(col.col)?;
                col.reset();
                for &len in &counts[range.clone()] {
                    if len != u8::MAX {
                        col.add(i64::from(len));
                    }
                }
            }
            n
        } else if let Some(filter) = &mut self.selection {
            let (kept, units) = filter.select(node, range.clone(), meter, log)?;
            cost = units;
            for col in &mut self.columns {
                if col.exact.is_some() {
                    self.fold_cost += col.reduce_exact(
                        node,
                        range.clone(),
                        Some(&filter.rows[..kept]),
                        filter.values(col.col),
                        accs,
                    )?;
                    continue;
                }
                col.reduce_rows(
                    node,
                    range.clone(),
                    &filter.rows[..kept],
                    filter.values(col.col),
                );
            }
            kept as i64
        } else {
            if let Some(test) = &self.test
                && self.columns.len() > 1
            {
                reduce_selected(node, range, test, &mut self.columns);
            } else {
                for col in &mut self.columns {
                    if col.exact.is_some() {
                        self.fold_cost +=
                            col.reduce_exact(node, range.clone(), None, None, accs)?;
                    } else {
                        col.reduce(node, range.clone(), self.test.as_ref(), log);
                    }
                }
            }
            if self.test.is_some() {
                self.columns[0].count
            } else {
                n
            }
        };
        if cost + self.fold_cost != 0 {
            meter.charge(cost + self.fold_cost);
        }
        for (a, slot) in accs.iter_mut().zip(&self.slots) {
            if let Acc::CountStar(count) = a {
                *count += kept;
                continue;
            }
            let col = &self.columns[slot.unwrap()];
            if col.count == 0 {
                continue;
            }
            match a {
                Acc::Count(v) => *v += col.count,
                Acc::SumInt { sum, seen } => {
                    *sum += col.sum;
                    *seen = true;
                }
                Acc::SumDecimal { sum, seen } => {
                    *sum = col.exact.as_ref().unwrap().total.decimal();
                    *seen = true;
                }
                Acc::Avg { sum, count } => {
                    *sum = col.exact.as_ref().unwrap().total.decimal();
                    *count += col.count;
                }
                Acc::MinMax { cur, is_min, .. } => {
                    let x = if *is_min { col.lo } else { col.hi };
                    if let Some(old) = cur.as_ref().and_then(engine_kernel::kernel_int_arg)
                        && if *is_min { x >= old } else { x <= old }
                    {
                        continue;
                    }
                    *cur = Some(match &col.tag {
                        Some(tag) => crate::host_type::host_int_value_of(tag, x),
                        None => Value::Int(x),
                    });
                }
                _ => unreachable!("bound whole-table aggregate"),
            }
        }
        Some(kept as usize)
    }
}

// Offsets are relative to this prefix, so the 256-row checkpoint bounds
// both the scratch and each index. Preserve row alignment across NULLs.
fn reduce_selected(
    node: &Node,
    range: Range<usize>,
    test: &pipeline::IntegerPredicate,
    columns: &mut [Column],
) {
    let (key, rest) = columns.split_first_mut().unwrap();
    let start = range.start;
    let bind = |col| node.packed.as_ref()?.integer_run(col, range.clone());
    let input = bind(key.col);
    key.reset();
    if let [other] = rest
        && other.values.is_some()
        && let Some((_, 4, left)) = input.as_ref().and_then(|r| r.dense())
        && let Some((_, 4, right)) = bind(other.col).and_then(|r| r.dense())
    {
        other.reset();
        if let Some((start, span)) = test.word_range() {
            reduce_pair(left, right, start, span, key, other);
        }
        return;
    }

    let mut offsets = [0u8; 256];
    if let Some(run) = input {
        let mut values = [0i64; 256];
        run.decode(&mut values[..range.len()]);
        let kept = pipeline::selection::matching_rows(test, &values, range.len(), &mut offsets);
        if key.need_sum || key.need_extrema {
            for &j in &offsets[..kept] {
                key.add(values[j as usize]);
            }
        } else {
            key.count = kept as i64;
        }
    } else {
        for j in 0..range.len() {
            if let Some(x) = node.integer_at(start + j, key.col, key.values.unwrap())
                && test.passes(Some(x))
            {
                offsets[key.count as usize] = j as u8;
                key.add(x);
            }
        }
    }
    let selected = &offsets[..key.count as usize];
    for col in rest {
        col.reduce_rows(node, range.clone(), selected, None);
    }
}

impl Column {
    // Stage one exact running sum per column, including every prefix's
    // decimal work. Reuse the same selected values for COUNT and extrema.
    fn reduce_exact(
        &mut self,
        node: &Node,
        range: Range<usize>,
        selected: Option<&[u8]>,
        saved: Option<&[i64]>,
        accs: &[Acc],
    ) -> Option<i64> {
        self.reset();
        let exact = self.exact.as_mut()?;
        let (sum, seen) = match &accs[exact.first] {
            Acc::SumDecimal { sum, seen } => (sum, *seen),
            Acc::Avg { sum, count } => (sum, *count > 0),
            _ => return None,
        };
        exact.total = pipeline::IntegerSum::resume(sum, seen)?;
        let mut xs = [0; 256];
        let kept = selected.map_or(range.len(), <[u8]>::len);
        let values = if saved.is_none()
            && kept * 2 >= range.len()
            && node.packed.as_ref().is_some_and(|p| {
                p.decode_group_integers(self.col, range.clone(), &mut xs[..range.len()])
                    .is_some()
            }) {
            Some(xs.as_slice())
        } else {
            saved
        };
        let mut work = 0;
        let ty = self.values?;
        for i in 0..kept {
            let j = selected.map_or(i, |rows| usize::from(rows[i]));
            let x = if let Some(values) = values {
                let x = values[j];
                if x == i64::MAX && node.col_is_null(range.start + j, self.col) {
                    continue;
                }
                x
            } else if let Some(x) = node.integer_at(range.start + j, self.col, ty) {
                x
            } else {
                continue;
            };
            self.count += 1;
            work += exact.total.add(x).ok()?;
            if self.need_sum {
                self.sum += x;
            }
            if self.need_extrema {
                self.lo = self.lo.min(x);
                self.hi = self.hi.max(x);
            }
        }
        Some(work * exact.copies)
    }

    #[inline]
    fn reduce_rows(
        &mut self,
        node: &Node,
        range: Range<usize>,
        selected: &[u8],
        saved: Option<&[i64]>,
    ) {
        self.reset();
        if let Some(xs) = saved {
            for &j in selected {
                let x = xs[j as usize];
                if x != i64::MAX || !node.col_is_null(range.start + j as usize, self.col) {
                    self.add(x);
                }
            }
        } else if let Some(ty) = self.values {
            let start = range.start;
            let input = node
                .packed
                .as_ref()
                .and_then(|p| p.integer_run(self.col, range));
            for &offset in selected {
                let j = usize::from(offset);
                let value = match &input {
                    Some(run) => run.get(j),
                    None => node.integer_at(start + j, self.col, ty),
                };
                if let Some(x) = value {
                    self.add(x);
                }
            }
        } else {
            self.count = selected
                .iter()
                .filter(|&&offset| !node.col_is_null(range.start + usize::from(offset), self.col))
                .count() as i64;
        }
    }
}

// The two dense inputs share both the comparison and the count. Keep
// words in stored order through the reductions, then remove the bias.
fn reduce_pair(
    left: &[u8],
    right: &[u8],
    start: u32,
    span: u32,
    key: &mut Column,
    other: &mut Column,
) {
    let (mut lo, mut hi) = (u32::MAX, 0);
    let (mut min, mut max) = (u32::MAX, 0);
    let (mut sum, mut total, mut count) = (0i64, 0i64, 0i64);
    for (a, b) in left.chunks_exact(4).zip(right.chunks_exact(4)) {
        let x = u32::from_be_bytes(a.try_into().unwrap());
        let y = u32::from_be_bytes(b.try_into().unwrap());
        let keep = x.wrapping_sub(start) <= span;
        count += i64::from(keep);
        lo = lo.min(if keep { x } else { u32::MAX });
        min = min.min(if keep { y } else { u32::MAX });
        let x = if keep { x } else { 0 };
        let y = if keep { y } else { 0 };
        hi = hi.max(x);
        max = max.max(y);
        sum += i64::from(x);
        total += i64::from(y);
    }
    for (col, low, high, s) in [(key, lo, hi, sum), (other, min, max, total)] {
        col.count = count;
        col.lo = i64::from(low) - (1 << 31);
        col.hi = i64::from(high) - (1 << 31);
        col.sum = s - (count << 31);
    }
}
