// An ordinal identifies an arm, a block and a slot. Only reconstruct the
// requested window. Equal keys keep the original concatenation order.
use super::*;
use crate::costs::{MEMORY_ENTRY, MEMORY_VALUE};
use crate::spill_buffer::SpoolReader;
use std::rc::Rc;

struct Positions {
    data: Vec<Rc<owned::IntegerBlocks>>,
    slots: Vec<(usize, usize, usize)>,
}

impl Positions {
    fn new(data: Vec<Rc<owned::IntegerBlocks>>, meter: &Meter) -> Result<Self> {
        let mut slots = Vec::new();
        for (a, d) in data.iter().enumerate() {
            for (b, block) in d.blocks.iter().enumerate() {
                meter.poll()?;
                slots.extend((0..block[0].len()).map(|i| (a, b, i)));
            }
        }
        Ok(Self { data, slots })
    }
    fn get(&self, p: usize, c: usize) -> Option<i64> {
        let (a, b, i) = self.slots[p];
        self.data[a].blocks[b][c][i]
    }
    fn row(&self, p: usize) -> Row {
        let (a, b, i) = self.slots[p];
        self.data[a].blocks[b]
            .iter()
            .map(|c| c[i].map_or(Value::Null, Value::Int))
            .collect()
    }
    fn select(&self, order: &[SortKey], offset: Option<i64>, limit: Option<i64>) -> Vec<usize> {
        let n = self.slots.len();
        let start = offset.unwrap_or(0).min(n as i64) as usize;
        let end = start + limit.unwrap_or(i64::MAX).min((n - start) as i64) as usize;
        if order.is_empty() || start == end {
            return (start..end).collect();
        }
        select_window(n, start, end, |a, b| {
            for k in order {
                let d = compare(self.get(a, k.col), self.get(b, k.col), k);
                if !d.is_eq() {
                    return d;
                }
            }
            a.cmp(&b)
        })
    }
}

pub(super) fn compare(a: Option<i64>, b: Option<i64>, key: &SortKey) -> std::cmp::Ordering {
    let reverse = if a.is_none() || b.is_none() {
        !key.nulls_first
    } else {
        key.descending
    };
    if reverse { b.cmp(&a) } else { a.cmp(&b) }
}
pub(super) fn select_window(
    n: usize,
    start: usize,
    end: usize,
    cmp: impl Fn(usize, usize) -> std::cmp::Ordering,
) -> Vec<usize> {
    if start == end {
        return vec![];
    }
    let mut positions: Vec<_> = (0..n).collect();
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
}

impl Engine {
    pub(crate) fn union_positions(
        &self,
        plan: &SetOpPlan,
        outer: &[&[Value]],
        params: &[Value],
        ctx: CteCtx,
    ) -> Result<Option<SelectResult>> {
        if plan.convert.is_some()
            || !plan
                .column_types
                .iter()
                .all(|t| matches!(t, ResolvedType::Int(_)))
            || plan.order.iter().any(|k| k.collation.is_some())
        {
            return Ok(None);
        }
        let mut meter = self.session.new_meter();
        let mark = meter.mark();
        let mut data = vec![];
        let mut cost = 0;
        let profile = self.explain_actual.borrow().clone();
        for arm in [&plan.lhs, &plan.rhs] {
            if let QueryPlan::Select(p) = arm
                && !p.deferred_bound_inits
                && let Some((CteBuffer::Integers(d), units)) =
                    self.integer_cte(arm, outer, params, ctx, true)?
                && d.mixed.is_none()
            {
                data.push(d);
                cost += units;
            } else {
                meter.rewind(mark);
                self.explain_actual.replace(profile);
                return Ok(None);
            }
        }
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            let rows: usize = data.iter().map(|d| d.len).sum();
            profile.record_parent("Union".into(), cost).emitted(rows);
            if !plan.order.is_empty() {
                profile.record_parent("Sort".into(), cost).emitted(rows);
            }
            if plan.limit.is_some() || plan.offset.is_some() {
                let remaining = (rows as i64 - plan.offset.unwrap_or(0)).max(0);
                profile
                    .record_parent("Limit".into(), cost)
                    .emitted(plan.limit.unwrap_or(remaining).min(remaining) as usize);
            }
        }
        let blocks = Positions::new(data, &meter)?;
        let positions = blocks.select(&plan.order, plan.offset, plan.limit);
        meter.release_query(
            (blocks.slots.len() - positions.len()) as i64 * blocks.data[0].row_bytes,
        );
        let mut rows = Vec::with_capacity(positions.len());
        for p in positions {
            meter.poll()?;
            rows.push(blocks.row(p));
        }
        Ok(Some(SelectResult {
            column_names: plan.column_names.clone(),
            column_types: plan.column_types.clone(),
            rows,
            cost,
        }))
    }
}

pub(crate) fn window_positions(
    plan: &SelectPlan,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Option<Emitter>> {
    let [rel] = plan.rels.as_slice() else {
        return Ok(None);
    };
    let Some(ci) = rel.cte else { return Ok(None) };
    let CteBuffer::Integers(d) = env.ctes.buffers[ci] else {
        return Ok(None);
    };
    let Some(first) = plan.window_specs.first() else {
        return Ok(None);
    };
    let partition = first.partition.first().copied();
    if first.partition.len() > 1
        || partition.is_some_and(|c| plan.order.first().is_none_or(|k| k.col != c))
        || d.mixed.is_some()
        || plan.is_agg
        || plan.distinct
        || plan.distinct_on != 0
        || !plan.window_keys.is_empty()
        || plan.filter.get().is_some()
        || plan.order.is_empty()
        || !plan.order_exprs.is_empty()
        || plan
            .order
            .iter()
            .any(|k| k.collation.is_some() || k.col >= d.types.len())
        || calls_host_function(plan)
        || plan.window_specs.iter().any(|s| {
            !matches!(s.plan, WindowPlan::RowNumber)
                || s.partition != first.partition
                || s.order != plan.order[first.partition.len()..]
        })
    {
        return Ok(None);
    }
    let n = d.len as i64;
    let count = plan.window_specs.len() as i64;
    let cost = n * (COSTS.cte_scan_row + count * COSTS.window_result);
    let size = d.row_bytes + count * MEMORY_VALUE;
    let mark = meter.mark();
    let mut charge = meter.state_charge();
    if meter.pending_trips(cost)
        || !charge.try_reserve_direct(
            n * size
                + if n > 0 && partition.is_none() {
                    MEMORY_ENTRY
                } else {
                    0
                },
        )
    {
        return Ok(None);
    }
    if let Some(c) = partition {
        let mut seen = std::collections::HashSet::new();
        let entry = MEMORY_ENTRY + MEMORY_VALUE;
        for block in &d.blocks {
            meter.poll()?;
            for &key in &block[c] {
                if seen.insert(key) && !charge.try_reserve_direct(entry) {
                    drop(charge);
                    meter.rewind(mark);
                    return Ok(None);
                }
            }
        }
        charge.release(seen.len() as i64 * entry);
    } else if n > 0 {
        charge.release(MEMORY_ENTRY)
    }
    if let Some(k) = plan.phys.top_k {
        charge.release((n - k).max(0) * size)
    }
    crate::executor::charge_order_input(meter, plan, d.len);
    meter.charge(cost);
    if let Some(p) = env.exec.explain_actual.borrow_mut().as_mut() {
        p.record(select_actual_rel_node(rel), n * COSTS.cte_scan_row)
            .scan(d.len);
        p.record_parent("Window".into(), cost).emitted(d.len);
        if !plan.order.is_empty() {
            p.record_parent(
                "Sort".into(),
                cost + n * crate::executor::order_units(plan) * COSTS.order_work,
            )
            .sorted(plan, d.len);
        }
    }
    let blocks = Positions::new(vec![d.clone()], meter)?;
    let start = plan.offset.unwrap_or(0).min(n);
    // Include the prefix only when the first surviving rank depends on it.
    let mut rank = start;
    let mut prev = None;
    let positions = if let Some(c) = partition
        && start < n
    {
        let mut prefix = blocks.select(
            &plan.order,
            None,
            plan.limit.map(|k| k.saturating_add(start)),
        );
        let skip = start as usize;
        if let Some(&first) = prefix.get(skip) {
            let key = blocks.get(first, c);
            prev = Some(key);
            rank = 0;
            for &p in prefix[..skip].iter().rev() {
                if rank % 256 == 0 {
                    meter.poll()?;
                }
                if blocks.get(p, c) != key {
                    break;
                }
                rank += 1;
            }
        }
        prefix.drain(..skip);
        prefix
    } else {
        blocks.select(&plan.order, plan.offset, plan.limit)
    };
    let remaining = positions.len();
    let positions = positions.into_iter();
    let rows = positions.map(move |p| {
        if let Some(c) = partition {
            let key = blocks.get(p, c);
            if prev != Some(key) {
                rank = 0;
            }
            prev = Some(key);
        }
        rank += 1;
        let mut row = blocks.row(p);
        row.resize(row.len() + count as usize, Value::Int(rank));
        row
    });
    Ok(Some(Emitter::Spool {
        rows: SpoolReader::positions(rows, charge),
        remaining,
        mode: EmitMode::Project,
        charged: false,
    }))
}
