//! Finalize once, before applying the output window. The ordinary executor
//! can still consume these same slots in creation order on a spill.
use super::*;
use crate::costs::MEMORY_DECIMAL_GROUP;
use crate::decimal::Decimal;
use crate::spill_buffer::SpoolReader;
use std::cmp::Ordering;

enum Column {
    Null,
    Boolean(Vec<Option<bool>>),
    Single(Vec<Option<f32>>),
    Double(Vec<Option<f64>>),
    // An uncommon MIN/MAX layout must still reach ordinary emission.
    Other(Vec<Value>),
    Integer(Vec<Option<i64>>),
    HostInteger(HostEntry, Vec<Option<i64>>),
    Text(Vec<Option<String>>),
    Bytes(tuple::ByteColumn),
    Numeric(Vec<Option<Decimal>>),
    Fixed(fixed::Slot, Vec<Option<i128>>),
}

impl Column {
    fn words(t: Word, v: Vec<Option<i64>>) -> Self {
        match t {
            Word::Boolean => Self::Boolean(v.into_iter().map(|x| x.map(|n| n != 0)).collect()),
            Word::Single => Self::Single(
                v.into_iter()
                    .map(|x| x.map(|n| f32::from_bits(n as u32)))
                    .collect(),
            ),
            Word::Double => Self::Double(
                v.into_iter()
                    .map(|x| x.map(|n| f64::from_bits(n as u64)))
                    .collect(),
            ),
        }
    }
    // Pick a representation on the first non-NULL value. A leading run
    // of NULLs costs no storage until then. Never narrow a carried value.
    fn push(&mut self, i: usize, value: Value) {
        if matches!(self, Self::Null) {
            *self = match &value {
                Value::Null => return,
                Value::Bool(_) => Self::Boolean(vec![None; i]),
                Value::Float32(_) => Self::Single(vec![None; i]),
                Value::Float64(_) => Self::Double(vec![None; i]),
                Value::Int(_) => Self::Integer(vec![None; i]),
                Value::Text(_) => Self::Text(vec![None; i]),
                Value::Decimal(_) => Self::Numeric(vec![None; i]),
                _ => Self::Other(vec![Value::Null; i]),
            };
        }
        match (&mut *self, value) {
            (Self::Boolean(v), Value::Bool(x)) => v.push(Some(x)),
            (Self::Single(v), Value::Float32(x)) => v.push(Some(x)),
            (Self::Double(v), Value::Float64(x)) => v.push(Some(x)),
            (Self::Integer(v), Value::Int(x)) => v.push(Some(x)),
            (Self::Text(v), Value::Text(x)) => v.push(Some(x)),
            (Self::Numeric(v), Value::Decimal(x)) => v.push(Some(x)),
            (Self::Boolean(v), Value::Null) => v.push(None),
            (Self::Single(v), Value::Null) => v.push(None),
            (Self::Double(v), Value::Null) => v.push(None),
            (Self::Integer(v), Value::Null) => v.push(None),
            (Self::Text(v), Value::Null) => v.push(None),
            (Self::Numeric(v), Value::Null) => v.push(None),
            (Self::Other(v), x) => v.push(x),
            (_, x) => {
                let mut v: Vec<_> = (0..i).map(|j| self.take(j)).collect();
                v.push(x);
                *self = Self::Other(v);
            }
        }
    }

    fn take(&mut self, i: usize) -> Value {
        match self {
            Self::Null => Value::Null,
            Self::Boolean(v) => v[i].map_or(Value::Null, Value::Bool),
            Self::Single(v) => v[i].map_or(Value::Null, Value::Float32),
            Self::Double(v) => v[i].map_or(Value::Null, Value::Float64),
            Self::Other(v) => std::mem::replace(&mut v[i], Value::Null),
            Self::Integer(v) => v[i].map_or(Value::Null, Value::Int),
            Self::HostInteger(tag, v) => v[i].map_or(Value::Null, |x| host_int_value_of(tag, x)),
            Self::Fixed(slot, v) => slot.value(v[i]),
            Self::Text(v) => v[i].take().map_or(Value::Null, Value::Text),
            Self::Bytes(v) => v.values[i].take().map_or(Value::Null, |body| {
                crate::host_type::host_value_of(&v.entry, body.into_vec())
            }),
            Self::Numeric(v) => v[i].take().map_or(Value::Null, Value::Decimal),
        }
    }

    fn read(&self, i: usize) -> Value {
        match self {
            Self::Null => Value::Null,
            Self::Boolean(v) => v[i].map_or(Value::Null, Value::Bool),
            Self::Single(v) => v[i].map_or(Value::Null, Value::Float32),
            Self::Double(v) => v[i].map_or(Value::Null, Value::Float64),
            Self::Other(v) => v[i].clone(),
            Self::Integer(v) => v[i].map_or(Value::Null, Value::Int),
            Self::HostInteger(tag, v) => v[i].map_or(Value::Null, |x| host_int_value_of(tag, x)),
            Self::Fixed(slot, v) => slot.value(v[i]),
            Self::Text(v) => v[i].clone().map_or(Value::Null, Value::Text),
            Self::Bytes(v) => v.values[i].as_ref().map_or(Value::Null, |body| {
                crate::host_type::host_value_of(&v.entry, body.to_vec())
            }),
            Self::Numeric(v) => v[i].clone().map_or(Value::Null, Value::Decimal),
        }
    }

    fn payload_at(&self, i: usize) -> i64 {
        match self {
            Self::Null
            | Self::Boolean(_)
            | Self::Single(_)
            | Self::Double(_)
            | Self::Integer(_)
            | Self::HostInteger(..) => 0,
            Self::Other(v) => crate::memsize::payload_bytes(&v[i]),
            Self::Text(v) => v[i].as_ref().map_or(0, |s| s.len() as i64),
            Self::Bytes(v) => v.payload(v.values[i].as_deref()),
            Self::Fixed(_, v) => v[i].map_or(0, fixed::payload) as i64,
            Self::Numeric(v) => v[i]
                .as_ref()
                .map_or(0, |d| d.codec_group_count() as i64 * MEMORY_DECIMAL_GROUP),
        }
    }

    fn compact(&mut self, kept: &[usize]) {
        fn move_kept<T>(v: &mut Vec<T>, kept: &[usize]) {
            for (to, &from) in kept.iter().enumerate() {
                v.swap(to, from);
            }
            v.truncate(kept.len());
        }
        match self {
            Self::Null => {}
            Self::Boolean(v) => move_kept(v, kept),
            Self::Single(v) => move_kept(v, kept),
            Self::Double(v) => move_kept(v, kept),
            Self::Other(v) => move_kept(v, kept),
            Self::Integer(v) | Self::HostInteger(_, v) => move_kept(v, kept),
            Self::Text(v) => move_kept(v, kept),
            Self::Bytes(v) => move_kept(&mut v.values, kept),
            Self::Numeric(v) => move_kept(v, kept),
            Self::Fixed(_, v) => move_kept(v, kept),
        }
    }

    fn payload(&self) -> i64 {
        match self {
            Self::Null
            | Self::Boolean(_)
            | Self::Single(_)
            | Self::Double(_)
            | Self::Integer(_)
            | Self::HostInteger(..) => 0,
            Self::Other(v) => v.iter().map(crate::memsize::payload_bytes).sum(),
            Self::Text(v) => v.iter().flatten().map(|s| s.len() as i64).sum(),
            Self::Bytes(v) if v.variable_payload => {
                v.values.iter().flatten().map(|b| b.len() as i64).sum()
            }
            Self::Bytes(_) => 0,
            Self::Fixed(_, v) => v.iter().flatten().map(|&x| fixed::payload(x) as i64).sum(),
            Self::Numeric(v) => v
                .iter()
                .flatten()
                .map(|d| d.codec_group_count() as i64 * MEMORY_DECIMAL_GROUP)
                .sum(),
        }
    }

    fn compare(&self, a: usize, b: usize, key: &SortKey) -> Ordering {
        match self {
            Self::Null => Ordering::Equal,
            Self::Boolean(v) => compare(&v[a], &v[b], key, bool::cmp),
            Self::Single(v) => compare(&v[a], &v[b], key, |x, y| {
                crate::value::total_cmp_f32(*x, *y)
            }),
            Self::Double(v) => compare(&v[a], &v[b], key, |x, y| {
                crate::value::total_cmp_f64(*x, *y)
            }),
            Self::Other(_) => unreachable!("ordinary emission"),
            Self::Integer(v) | Self::HostInteger(_, v) => compare(&v[a], &v[b], key, i64::cmp),
            Self::Text(v) => compare(&v[a], &v[b], key, String::cmp),
            Self::Bytes(v) => compare(&v.values[a], &v.values[b], key, Ord::cmp),
            Self::Fixed(_, v) => compare(&v[a], &v[b], key, i128::cmp),
            Self::Numeric(v) => compare(&v[a], &v[b], key, Decimal::cmp_value),
        }
    }
}

fn compare<T>(
    a: &Option<T>,
    b: &Option<T>,
    key: &SortKey,
    cmp: fn(&T, &T) -> Ordering,
) -> Ordering {
    match (a, b) {
        (Some(x), Some(y)) => {
            if key.descending {
                cmp(y, x)
            } else {
                cmp(x, y)
            }
        }
        (None, None) => Ordering::Equal,
        _ => {
            if a.is_none() == key.nulls_first {
                Ordering::Less
            } else {
                Ordering::Greater
            }
        }
    }
}

fn take_row(cols: &mut [Column], i: usize) -> Row {
    cols.iter_mut().map(|col| col.take(i)).collect()
}

pub(super) fn finalize(
    groups: Groups,
    mut folds: Vec<Fold>,
    totals: Vec<Vec<fixed::Total>>,
    floats: Vec<floats::Input>,
    integer_tags: Vec<(usize, HostEntry)>,
    plan: &SelectPlan,
    meter: &mut Meter,
) -> Result<Option<GroupOutput>> {
    let n = groups.len();
    let width = plan.group_keys.len();
    if width != 0 {
        meter.charge(n as i64 * COSTS.state_entry);
    }
    let mut cols = Vec::with_capacity(width + folds.len());
    match groups {
        Groups::Whole => {}
        Groups::Tuple(index) => {
            for key in index.columns {
                cols.push(match key {
                    tuple::Key::Word(_, t, v) => Column::words(t, v),
                    tuple::Key::Integer(_, v) => Column::Integer(v),
                    tuple::Key::IntegerText(_, format, v) => {
                        let mut rendered = Vec::with_capacity(n);
                        for batch in v.chunks(INTEGER_BATCH) {
                            meter.poll()?;
                            rendered.extend(batch.iter().map(|x| x.map(|n| format.render(n))));
                        }
                        Column::Text(rendered)
                    }
                    tuple::Key::WordText(_, _, _, v) | tuple::Key::Text(_, v) => Column::Text(v),
                    tuple::Key::Decimal(slot, v) => Column::Fixed(slot, v),
                    tuple::Key::Bytes(_, v) => Column::Bytes(v),
                });
            }
        }
        Groups::Integer(_, index) => cols.push(Column::Integer(index.keys)),
        Groups::Decimal(slot, index) => cols.push(Column::Fixed(slot, index.keys)),
    }
    for op in &mut folds {
        cols.push(match op {
            Fold::Text(..) => Column::Text(Vec::with_capacity(n)),
            Fold::Float {
                output: floats::Output::Count,
                ..
            } => Column::Integer(Vec::with_capacity(n)),
            Fold::Float { index, .. } if floats[*index].ty == Word::Single => {
                Column::Single(Vec::with_capacity(n))
            }
            Fold::Float { .. } => Column::Double(Vec::with_capacity(n)),
            Fold::Decimal { .. } => Column::Numeric(Vec::with_capacity(n)),
            Fold::Extremum { slot, values, .. } => Column::Fixed(*slot, std::mem::take(values)),
            Fold::Integer(IntegerFold::Word(_, ty, _), values) => {
                Column::words(*ty, std::mem::take(values))
            }
            Fold::Integer(_, values) => Column::Integer(std::mem::take(values)),
        });
    }
    for at in 0..n {
        meter.poll()?;
        for (col, op) in cols[width..].iter_mut().zip(&mut folds) {
            match (col, op) {
                (out, Fold::Float { index, output }) => {
                    use floats::Output;
                    let input = &floats[*index];
                    let total = input.totals[at];
                    match output {
                        Output::Count => {
                            let Column::Integer(v) = out else {
                                unreachable!()
                            };
                            v.push(Some(total.count));
                            continue;
                        }
                        Output::Min | Output::Max => {
                            let bits = if matches!(output, Output::Min) {
                                &input.min
                            } else {
                                &input.max
                            };
                            let x = (total.count != 0).then(|| bits.as_ref().unwrap()[at]);
                            match out {
                                Column::Single(v) => v.push(x.map(|n| f32::from_bits(n as u32))),
                                Column::Double(v) => v.push(x.map(|n| f64::from_bits(n as u64))),
                                _ => unreachable!(),
                            }
                            continue;
                        }
                        Output::Sum | Output::Average => {}
                    }
                    // The resident attempt reserved output for every group.
                    // A finite overflow stops before admitting this result.
                    // Let the ordered emitter handle that SQL error, never
                    // a cancellation or an exhausted budget.
                    let Ok(value) = finalize_float_fold(
                        input.sum.unwrap(),
                        matches!(output, Output::Average),
                        total,
                    ) else {
                        meter.guard()?;
                        return Ok(None);
                    };
                    out.push(at, value);
                }
                (
                    Column::Integer(_)
                    | Column::Fixed(..)
                    | Column::Boolean(_)
                    | Column::Single(_)
                    | Column::Double(_),
                    _,
                ) => {}
                (Column::Text(v), Fold::Text(_, _, winners)) => {
                    v.push(winners[at].take().map(|w| w.value))
                }
                (
                    Column::Numeric(v),
                    Fold::Decimal {
                        input, index, avg, ..
                    },
                ) => v.push(totals[*index][at].finish(input.scale(), *avg)?),
                _ => unreachable!("bound aggregate layout"),
            }
        }
    }
    for (c, tag) in integer_tags {
        let Column::Integer(values) = &mut cols[c] else {
            unreachable!("bound integer result")
        };
        cols[c] = Column::HostInteger(tag, std::mem::take(values));
    }
    Ok(Some(GroupOutput { cols, n }))
}

pub(crate) struct GroupOutput {
    cols: Vec<Column>,
    n: usize,
}

impl GroupOutput {
    pub(crate) fn finalize(
        groups: Vec<(Row, Vec<Acc>)>,
        plan: &SelectPlan,
        meter: &mut Meter,
    ) -> Result<Self> {
        let n = groups.len();
        let width = plan.group_keys.len();
        if width != 0 {
            meter.charge(n as i64 * COSTS.state_entry);
        }
        let mut cols: Vec<_> = (0..width + plan.agg_specs.len())
            .map(|_| Column::Null)
            .collect();
        for (i, (keys, accs)) in groups.into_iter().enumerate() {
            meter.poll()?;
            for (col, key) in cols.iter_mut().zip(keys) {
                col.push(i, key);
            }
            for (col, acc) in cols[width..].iter_mut().zip(accs) {
                col.push(i, acc.finalize(None)?);
            }
        }
        Ok(Self { cols, n })
    }

    // The memory store holds its scan rows through group admission.
    // Record that overlap before the common window takes ownership.
    pub(super) fn row_bytes(&self) -> i64 {
        self.n as i64 * (MEMORY_ROW + self.cols.len() as i64 * MEMORY_VALUE)
            + self.cols.iter().map(Column::payload).sum::<i64>()
    }

    pub(super) fn try_overlap(&self, survivors: i64, meter: &Meter) -> bool {
        let bytes = survivors + self.row_bytes();
        if !meter.query.try_reserve(bytes) {
            return false;
        }
        meter.query.release(bytes);
        true
    }

    pub(crate) fn admit_overlap(&self, meter: &mut Meter) -> Result<()> {
        if meter.query_memory_active() {
            let bytes = self.row_bytes();
            meter.reserve_query(bytes)?;
            meter.release_query(bytes);
        }
        Ok(())
    }

    pub(crate) fn emit(
        self,
        work: Option<i64>,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Emitter> {
        let Self { mut cols, n } = self;
        if !plan.group_keys.is_empty()
            && !cols.iter().any(|c| matches!(c, Column::Other(_)))
            && let Some((positions, charge)) = window(&mut cols, n, plan, work, env, meter)?
        {
            let remaining = positions.len();
            // A positional identity can transfer the owned group keys
            // directly to the consumer. The original spool reservation
            // remains live through the last emitted row.
            let identity = plan.projections.len() == cols.len()
                && plan
                    .projections
                    .iter()
                    .enumerate()
                    .all(|(i, e)| matches!(e, RExpr::Column(c) if *c == i));
            let rows = positions.into_iter().map(move |i| take_row(&mut cols, i));
            return Ok(Emitter::Spool {
                rows: SpoolReader::positions(rows, charge),
                remaining,
                mode: if identity {
                    EmitMode::MoveColumns
                } else {
                    EmitMode::Project
                },
                charged: false,
            });
        }
        let rows = (0..n).map(|i| take_row(&mut cols, i));
        let result = if work.is_some() {
            let mut spool = env.exec.blocking_group_spool();
            for row in rows {
                meter.poll()?;
                spool.push(row)?;
            }
            exec_scan::LaneGroups::Spool(spool)
        } else {
            exec_scan::LaneGroups::Rows(rows.collect())
        };
        env.exec.emit_lane_groups(plan, result, env, meter)
    }
}

type Window = (Vec<usize>, crate::cost::StateCharge);

// Bind only the slots read by this phase. A subquery could change the
// account or populate an init slot which a meter rewind cannot undo.
fn inputs<'a>(exprs: impl ExactSizeIterator<Item = &'a RExpr>, width: usize) -> Option<Vec<usize>> {
    fn visit(e: &RExpr, used: &mut [bool]) -> bool {
        match e {
            RExpr::InitPlan { .. } | RExpr::Subquery { .. } | RExpr::InValues { .. } => false,
            RExpr::Column(c) => {
                used[*c] = true;
                true
            }
            _ => estimator_expression_children(e)
                .into_iter()
                .all(|e| visit(e, used)),
        }
    }
    if exprs.len() == 0 {
        return Some(Vec::new());
    }
    let mut used = vec![false; width];
    for e in exprs {
        if !discard_safe(e)
            || rexpr_calls_host_callback(e)
            || rexpr_calls_host_def(e)
            || !visit(e, &mut used)
        {
            return None;
        }
    }
    Some((0..width).filter(|&i| used[i]).collect())
}

fn window(
    cols: &mut [Column],
    n: usize,
    plan: &SelectPlan,
    work: Option<i64>,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Option<Window>> {
    if plan.order.iter().any(|k| k.collation.is_some()) {
        return Ok(None);
    }
    let mark = meter.mark();
    match attempt(cols, n, plan, work, env, meter) {
        Ok(Some(window)) => Ok(Some(window)),
        Err(e) if e.execution_stopped() => Err(e),
        _ => {
            meter.rewind(mark);
            Ok(None)
        }
    }
}

fn attempt(
    cols: &mut [Column],
    n: usize,
    plan: &SelectPlan,
    work: Option<i64>,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Option<Window>> {
    let Some(filter) = inputs(plan.having.iter(), cols.len()) else {
        return Ok(None);
    };
    let computed = plan
        .order_exprs
        .iter()
        .filter(|e| !matches!(e, RExpr::Column(_)))
        .collect::<Vec<_>>();
    let Some(order) = inputs(computed.iter().copied(), cols.len()) else {
        return Ok(None);
    };
    let mut scratch = if plan.having.is_some() || !computed.is_empty() {
        vec![Value::Null; cols.len()]
    } else {
        Vec::new()
    };
    let mut payload: Vec<_> = cols.iter().map(Column::payload).collect();
    let base = MEMORY_ROW + cols.len() as i64 * MEMORY_VALUE;
    let input = base * n as i64 + payload.iter().sum::<i64>();
    let mut charge = meter.state_charge();
    if work.is_some_and(|w| input > w) || !charge.try_reserve_direct(input) {
        return Ok(None);
    }

    let mut kept = Vec::new();
    let mut bytes = input;
    if let Some(h) = &plan.having {
        payload.fill(0);
        bytes = 0;
        for i in 0..n {
            meter.poll()?;
            for &c in &filter {
                scratch[c] = cols[c].read(i);
            }
            if !h.eval_filter(&scratch, env, meter)? {
                continue;
            }
            let mut size = base;
            for (col, total) in cols.iter().zip(&mut payload) {
                let b = col.payload_at(i);
                *total += b;
                size += b;
            }
            if work.is_some() && !charge.try_reserve_direct(size) {
                return Ok(None);
            }
            bytes += size;
            kept.push(i);
        }
        charge.release(if work.is_some() { input } else { input - bytes });
    }
    let count = if plan.having.is_some() { kept.len() } else { n };

    // Keep input columns intact until all computed keys and reservations
    // succeed. Only the temporary key columns use compact indices so far.
    let original = bytes;
    let mut slots: Vec<_> = (0..cols.len()).collect();
    let mut keys = Vec::new();
    for e in &plan.order_exprs {
        if let RExpr::Column(c) = e {
            slots.push(*c);
            bytes += count as i64 * MEMORY_VALUE + payload[*c];
        } else {
            slots.push(cols.len() + keys.len());
            keys.push(Column::Null);
            payload.push(0);
        }
    }
    let aggregate = meter.accrued;
    let bounded_sort = work.is_some() && !plan.order.is_empty();
    let overlap = if bounded_sort { original } else { 0 };
    if work.is_some_and(|w| bytes > w) || !charge.try_reserve_direct(bytes - original + overlap) {
        return Ok(None);
    }
    if !computed.is_empty() {
        for pos in 0..count {
            meter.poll()?;
            let i = if plan.having.is_some() {
                kept[pos]
            } else {
                pos
            };
            for &c in &order {
                scratch[c] = cols[c].read(i);
            }
            for (j, expr) in computed.iter().enumerate() {
                let v = expr.eval(&scratch, env, meter)?;
                let size = crate::memsize::value_bytes(&v);
                bytes += size;
                if work.is_some_and(|w| bytes > w) || !charge.try_reserve_direct(size) {
                    return Ok(None);
                }
                keys[j].push(pos, v);
                if matches!(keys[j], Column::Other(_)) {
                    return Ok(None);
                }
                payload[cols.len() + j] += size - MEMORY_VALUE;
            }
        }
    }
    let mut cost = 0;
    let mut copies = 0;
    for key in &plan.order {
        let size = payload[slots[key.col]];
        cost += COSTS.sort_key * size;
        copies += count as i64 * MEMORY_VALUE + size;
    }
    if bounded_sort {
        // Move from survivors + decorated rows to sorter + sorted output.
        let sorted = bytes + copies;
        if work.is_some_and(|w| sorted > w)
            || !charge.try_reserve_direct(2 * sorted - bytes - original)
        {
            return Ok(None);
        }
        charge.release(sorted);
    }
    meter.charge(cost);
    crate::executor::charge_order_input(meter, plan, count);
    if count > 0 && !plan.order.is_empty() {
        meter.guard()?;
    }
    if plan.having.is_some() && count < n {
        for col in cols.iter_mut() {
            col.compact(&kept);
        }
    }
    let positions = ordered_positions(cols, &keys, &slots, count, plan);
    meter.poll()?;
    env.exec
        .record_actual_parent(plan, "Aggregate", aggregate, count);
    if !plan.order.is_empty() {
        env.exec
            .record_actual_parent(plan, "Sort", meter.accrued, count);
    }
    Ok(Some((positions, charge)))
}

// After compaction, direct and computed slots have the same ordinals.
fn ordered_positions(
    cols: &[Column],
    keys: &[Column],
    slots: &[usize],
    n: usize,
    plan: &SelectPlan,
) -> Vec<usize> {
    let start = plan.offset.unwrap_or(0).min(n as i64) as usize;
    let end = start + plan.limit.unwrap_or(i64::MAX).min((n - start) as i64) as usize;
    if plan.order.is_empty() || start == end {
        (start..end).collect()
    } else {
        // Resolve aliases once. A computed column with no values is
        // uniformly NULL and cannot break a tie.
        let order: Vec<_> = plan
            .order
            .iter()
            .filter_map(|key| {
                let slot = slots[key.col];
                let col = if slot < cols.len() {
                    &cols[slot]
                } else {
                    &keys[slot - cols.len()]
                };
                (!matches!(col, Column::Null)).then_some((col, key))
            })
            .collect();
        let cmp = |a: usize, b: usize| {
            for &(col, key) in &order {
                let result = col.compare(a, b, key);
                if !result.is_eq() {
                    return result;
                }
            }
            a.cmp(&b)
        };
        positions::select_window(n, start, end, cmp)
    }
}
