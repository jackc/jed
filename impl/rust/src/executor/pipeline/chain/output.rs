//! Finalize once, before applying the output window. The ordinary executor
//! can still consume these same slots in creation order on a spill.
use super::*;
use crate::costs::MEMORY_DECIMAL_GROUP;
use crate::decimal::Decimal;
use crate::spill_buffer::SpoolReader;
use std::cmp::Ordering;

enum Column {
    Integer(Vec<Option<i64>>),
    Text(Vec<Option<String>>),
    Numeric(Vec<Option<Decimal>>),
}

impl Column {
    fn take(&mut self, i: usize) -> Value {
        match self {
            Self::Integer(v) => v[i].map_or(Value::Null, Value::Int),
            Self::Text(v) => v[i].take().map_or(Value::Null, Value::Text),
            Self::Numeric(v) => v[i].take().map_or(Value::Null, Value::Decimal),
        }
    }

    fn payload(&self) -> i64 {
        match self {
            Self::Integer(_) => 0,
            Self::Text(v) => v.iter().flatten().map(|s| s.len() as i64).sum(),
            Self::Numeric(v) => v
                .iter()
                .flatten()
                .map(|d| d.codec_group_count() as i64 * MEMORY_DECIMAL_GROUP)
                .sum(),
        }
    }

    fn compare(&self, a: usize, b: usize, key: &SortKey) -> Ordering {
        match self {
            Self::Integer(v) => compare(&v[a], &v[b], key, i64::cmp),
            Self::Text(v) => compare(&v[a], &v[b], key, String::cmp),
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

pub(super) fn finish(
    groups: Vec<Group>,
    folds: &[Fold],
    work: Option<i64>,
    plan: &SelectPlan,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Emitter> {
    let n = groups.len();
    let width = plan.group_keys.len();
    let mut cols = Vec::with_capacity(width + folds.len());
    if width != 0 {
        cols.push(Column::Integer(Vec::with_capacity(n)));
    }
    for op in folds {
        cols.push(match op {
            Fold::Text(..) => Column::Text(Vec::with_capacity(n)),
            Fold::Decimal { .. } => Column::Numeric(Vec::with_capacity(n)),
            _ => Column::Integer(Vec::with_capacity(n)),
        });
    }
    for g in groups {
        meter.poll()?;
        if width != 0
            && let Column::Integer(keys) = &mut cols[0]
        {
            keys.push(g.key);
        }
        let mut winners = g.winners.into_iter();
        for ((col, op), value) in cols[width..].iter_mut().zip(folds).zip(g.values) {
            match (col, op) {
                (Column::Integer(v), _) => v.push(value),
                (Column::Text(v), _) => v.push(winners.next().unwrap().map(|w| w.value)),
                (
                    Column::Numeric(v),
                    Fold::Decimal {
                        slot, index, avg, ..
                    },
                ) => v.push(g.totals[*index].finish(*slot, *avg)?),
                _ => unreachable!("bound aggregate layout"),
            }
        }
    }
    if width != 0
        && let Some((positions, charge)) = window(&cols, n, plan, work, meter)?
    {
        let remaining = positions.len();
        let rows = positions.into_iter().map(move |i| take_row(&mut cols, i));
        return Ok(Emitter::Spool {
            rows: SpoolReader::positions(rows, charge),
            remaining,
            mode: EmitMode::Project,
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

type Window = (Vec<usize>, crate::cost::StateCharge);

fn window(
    cols: &[Column],
    n: usize,
    plan: &SelectPlan,
    work: Option<i64>,
    meter: &mut Meter,
) -> Result<Option<Window>> {
    if plan.having.is_some() || plan.order.iter().any(|k| k.collation.is_some()) {
        return Ok(None);
    }
    // A bare aggregate reference may occupy an appended expression slot.
    // Count each logical copy even though the sort reuses its column.
    let mut slots: Vec<_> = (0..cols.len()).collect();
    for expr in &plan.order_exprs {
        let RExpr::Column(c) = expr else {
            return Ok(None);
        };
        slots.push(*c);
    }
    let payload: Vec<_> = cols.iter().map(Column::payload).collect();
    let mut bytes = n as i64 * (MEMORY_ROW + slots.len() as i64 * MEMORY_VALUE)
        + slots.iter().map(|&c| payload[c]).sum::<i64>();
    let mut cost = 0;
    for key in &plan.order {
        let size = payload[slots[key.col]];
        cost += COSTS.sort_key * size;
        if work.is_some() {
            bytes += n as i64 * MEMORY_VALUE + size;
        }
    }
    if work.is_some_and(|limit| bytes > limit) || meter.pending_trips(cost) {
        return Ok(None);
    }
    // The full in-memory sorter and sorted output coexist. If either could
    // spill, leave both the key charges and admission to blocking_order.
    let overlap = if work.is_some() && !plan.order.is_empty() {
        bytes
    } else {
        0
    };
    let mut charge = meter.state_charge();
    if !charge.try_reserve_direct(bytes + overlap) {
        return Ok(None);
    }
    charge.release(overlap);
    meter.charge(cost);
    let start = plan.offset.unwrap_or(0).min(n as i64) as usize;
    let end = start + plan.limit.unwrap_or(i64::MAX).min((n - start) as i64) as usize;
    let positions = if plan.order.is_empty() || start == end {
        (start..end).collect()
    } else {
        let cmp = |a: usize, b: usize| {
            for key in &plan.order {
                let order = cols[slots[key.col]].compare(a, b, key);
                if !order.is_eq() {
                    return order;
                }
            }
            a.cmp(&b)
        };
        let mut positions: Vec<_> = (0..n).collect();
        // The ordinal makes this a total order. Partition away both
        // discarded ranges in linear time and sort only the window.
        if end < n {
            positions.select_nth_unstable_by(end, |&a, &b| cmp(a, b));
            positions.truncate(end);
        }
        if start > 0 {
            positions.select_nth_unstable_by(start, |&a, &b| cmp(a, b));
            positions.drain(..start);
        }
        positions.sort_unstable_by(|&a, &b| cmp(a, b));
        positions
    };
    meter.poll()?;
    Ok(Some((positions, charge)))
}
