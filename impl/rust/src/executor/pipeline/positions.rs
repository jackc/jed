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
        let get = |p: usize, c: usize| {
            let (a, b, i) = self.slots[p];
            self.data[a].blocks[b][c][i]
        };
        select_window(n, start, end, |a, b| {
            for k in order {
                let d = compare(get(a, k.col), get(b, k.col), k);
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
        for arm in [&plan.lhs, &plan.rhs] {
            if let QueryPlan::Select(p) = arm
                && !p.deferred_bound_inits
                && let Some((CteBuffer::Integers(d), units)) =
                    self.integer_cte(arm, outer, params, ctx)?
                && d.mixed.is_none()
            {
                data.push(d);
                cost += units;
            } else {
                meter.rewind(mark);
                return Ok(None);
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
    if d.mixed.is_some()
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
        || env.exec.explain_actual.borrow().is_some()
        || calls_host_function(plan)
        || plan.window_specs.iter().any(|s| {
            !matches!(s.plan, WindowPlan::RowNumber)
                || !s.partition.is_empty()
                || s.order != plan.order
        })
    {
        return Ok(None);
    }
    let n = d.len as i64;
    let count = plan.window_specs.len() as i64;
    let cost = n * (COSTS.cte_scan_row + count * COSTS.window_result);
    let size = d.row_bytes + count * MEMORY_VALUE;
    let mut charge = meter.state_charge();
    if meter.pending_trips(cost)
        || !charge.try_reserve_direct(n * size + if n > 0 { MEMORY_ENTRY } else { 0 })
    {
        return Ok(None);
    }
    if n > 0 {
        charge.release(MEMORY_ENTRY)
    }
    if let Some(k) = plan.phys.top_k {
        charge.release((n - k).max(0) * size)
    }
    meter.charge(cost);
    let blocks = Positions::new(vec![d.clone()], meter)?;
    let positions = blocks.select(&plan.order, plan.offset, plan.limit);
    let remaining = positions.len();
    let start = plan.offset.unwrap_or(0);
    let rows = positions.into_iter().enumerate().map(move |(i, p)| {
        let mut row = blocks.row(p);
        row.resize(row.len() + count as usize, Value::Int(start + i as i64 + 1));
        row
    });
    Ok(Some(Emitter::Spool {
        rows: SpoolReader::positions(rows, charge),
        remaining,
        mode: EmitMode::Project,
        charged: false,
    }))
}
