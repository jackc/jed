// Mixed CTEs use the projection program's lane numbering, including aliases.
// Readers repopulate their own slots. No leaf or reader scratch is retained.
use super::*;
use std::rc::Rc;

enum Lane {
    Integer,
    Word(Word),
    Text(Vec<Option<String>>),
    Decimal(Vec<Option<i128>>),
}
pub(in crate::executor::pipeline) struct Mixed {
    lanes: Vec<Lane>,
    starts: Vec<usize>,
    pub(super) slots: Vec<Option<fixed::Slot>>,
    pub(super) width: usize,
    pub(in crate::executor::pipeline) payload: i64,
}

impl Mixed {
    pub(super) fn variable(&self) -> bool {
        self.lanes
            .iter()
            .any(|c| matches!(c, Lane::Text(_) | Lane::Decimal(_)))
    }

    pub(in crate::executor::pipeline) fn value(
        &self,
        c: usize,
        b: usize,
        i: usize,
        col: &[Option<i64>],
    ) -> Value {
        let j = self.starts[b] + i;
        match &self.lanes[c] {
            Lane::Integer => col[i].map_or(Value::Null, Value::Int),
            Lane::Word(ty) => col[i].map_or(Value::Null, |v| ty.value(v)),
            Lane::Text(v) => v[j].clone().map_or(Value::Null, Value::Text),
            Lane::Decimal(v) => self.slots[c].unwrap().value(v[j]),
        }
    }
}

// A bare, fixed-width projection can fill each owned column from a
// bounded leaf window. No row scratch or per-cell memory admission.
fn numeric_block(
    columns: &[(usize, ScalarType)],
    node: &crate::pmap::Node,
    span: std::ops::Range<usize>,
    reverse: bool,
    log: Option<&paths::PathLog>,
) -> Option<Vec<Vec<Option<i64>>>> {
    let page = node.packed.as_ref()?;
    let mut scratch = [0; INTEGER_BATCH];
    let mut block = Vec::with_capacity(columns.len());
    for &(c, ty) in columns {
        let mut col: Vec<Option<i64>> = if ty.is_float() {
            let input = page.float_column(c)?;
            span.clone().map(|i| input.bits(i)).collect()
        } else if selection::decode(page, c, span.clone(), &mut scratch[..span.len()], log) {
            span.clone()
                .enumerate()
                .map(|(j, i)| {
                    let x = scratch[j];
                    (x != i64::MAX || !node.col_is_null(i, c)).then_some(x)
                })
                .collect()
        } else {
            span.clone().map(|i| node.integer_at(i, c, ty)).collect()
        };
        if reverse {
            col.reverse();
        }
        block.push(col);
    }
    Some(block)
}

pub(in crate::executor::pipeline) fn mixed_cte(
    plan: &SelectPlan,
    store: &TableStore,
    bound: KeyBound,
    mut meter: Meter,
    engine: &Engine,
) -> Result<Option<(CteBuffer, i64)>> {
    let Some(types) = projected_types(plan) else {
        return Ok(None);
    };
    let gather = !streaming_scan_eligible(plan);
    if gather
        && (!vectorized_project_eligible(plan)
            || plan.filter.get().is_some()
            || plan.limit.is_some()
            || plan.offset.is_some())
    {
        return Ok(None);
    }
    let source = store.col_types();
    let (cols, mut aliases) = text_inputs(source, Some(plan));
    let mut fixed = fixed::Program::default();
    let Some(mut p) = Project::bind(plan, source, &mut aliases, &mut fixed, true, None) else {
        return Ok(None);
    };
    let mut lanes = Vec::new();
    for (c, expr) in plan.projections.iter().enumerate() {
        if gather
            && (!matches!(expr, RExpr::Column(_))
                || plan.projections[..c]
                    .iter()
                    .any(|e| matches!((e,expr),(RExpr::Column(a),RExpr::Column(b)) if a==b)))
        {
            return Ok(None);
        }
        lanes.push(if aliases[c].is_some() {
            Lane::Text(vec![])
        } else if fixed.columns[c].is_some() {
            Lane::Decimal(vec![])
        } else if let Some(ty) = p.word(c) {
            Lane::Word(ty)
        } else {
            Lane::Integer
        });
    }
    let extra = if !gather {
        0
    } else if store.is_file_backed() {
        MEMORY_VALUE * types.len() as i64
    } else {
        MEMORY_ROW + MEMORY_VALUE * source.len() as i64
    };
    let mut m = Mixed {
        lanes,
        starts: vec![],
        slots: fixed.columns.clone(),
        width: fixed.values.len(),
        payload: 0,
    };
    let numeric = if p.test.is_none() && p.skip == 0 && plan.limit.is_none() {
        plan.projections
            .iter()
            .map(|expr| {
                let RExpr::Column(c) = expr else { return None };
                let ColType::Scalar(ty) = source[*c] else {
                    return None;
                };
                (ty.is_float() || ty.is_integer()).then_some((*c, ty))
            })
            .collect::<Option<Vec<_>>>()
    } else {
        None
    };
    let row_bytes = MEMORY_ROW + MEMORY_VALUE * types.len() as i64;
    let mut data = owned::IntegerBlocks {
        types,
        row_bytes,
        mixed: None,
        len: 0,
        blocks: vec![],
    };
    let mark = meter.mark();
    let (pages, slabs) = store.overlap_scan_units(&bound, &plan.rel_masks[0])?;
    meter.charge_fetch_block(pages, slabs, store.point_fetches(&bound));
    let mut scan = meter.accrued;
    let (mut scanned, mut kept) = (0, 0);
    let mut filter = 0;
    let mut declined = false;
    store.store_scan(bound, plan.phys.pk_reverse).fold_prefix(
        INTEGER_BATCH,
        &mut |node, span| {
            meter.checkpoint()?;
            if let Some(cols) = &numeric
                && node.packed.is_some()
            {
                let n = span.len();
                if !meter.query.try_reserve((row_bytes + extra) * n as i64) {
                    declined = true;
                    return Ok(false);
                }
                let Some(block) = numeric_block(
                    cols,
                    node,
                    span,
                    plan.phys.pk_reverse,
                    engine.paths.as_deref(),
                ) else {
                    declined = true;
                    return Ok(false);
                };
                m.starts.push(data.len);
                data.blocks.push(owned::Block::Columns(block));
                data.len += n;
                scanned += n;
                kept += n;
                scan += COSTS.storage_row_read * n as i64;
                meter.charge((COSTS.storage_row_read + p.unit) * n as i64);
                return Ok(true);
            }
            let mut text = vec![None; cols.len()];
            let mut block = vec![vec![]; data.types.len()];
            let mut pending = 0;
            let start = data.len;
            for k in 0..span.len() {
                let i = if plan.phys.pk_reverse {
                    span.end - 1 - k
                } else {
                    span.start + k
                };
                pending += COSTS.storage_row_read;
                scan += COSTS.storage_row_read;
                scanned += 1;
                for (v, &c) in text.iter_mut().zip(&cols) {
                    let Ok(s) = node.text_at(i, c) else {
                        declined = true;
                        return Ok(false);
                    };
                    *v = s;
                }
                let row = Source::Leaf(node, i);
                if let Some(test) = &p.test {
                    let before = pending;
                    let pass = test.passes(row, &text, &mut pending, &mut fixed);
                    filter += pending - before;
                    match pass {
                        Ok(false) => continue,
                        Err(()) => {
                            declined = true;
                            return Ok(false);
                        }
                        _ => {}
                    }
                }
                kept += 1;
                if p.skip > 0 {
                    p.skip -= 1;
                    continue;
                }
                if p.project_slots(row, &mut fixed, &mut pending).is_err() {
                    declined = true;
                    return Ok(false);
                }
                let payload = m
                    .lanes
                    .iter()
                    .enumerate()
                    .map(|(c, lane)| match lane {
                        Lane::Integer | Lane::Word(_) => 0,
                        Lane::Text(_) => text[aliases[c].unwrap()].map_or(0, str::len),
                        Lane::Decimal(_) => {
                            fixed.values[m.slots[c].unwrap().index].map_or(0, fixed::payload)
                        }
                    })
                    .sum::<usize>() as i64;
                if !meter
                    .query
                    .try_reserve(row_bytes + payload + extra + if gather { payload } else { 0 })
                {
                    declined = true;
                    return Ok(false);
                }
                for (c, lane) in m.lanes.iter_mut().enumerate() {
                    match lane {
                        Lane::Integer | Lane::Word(_) => {}
                        Lane::Decimal(v) => v.push(fixed.values[m.slots[c].unwrap().index]),
                        Lane::Text(v) => v.push(text[aliases[c].unwrap()].map(str::to_owned)),
                    }
                    block[c].push(p.slots[c]);
                }
                m.payload += payload;
                data.len += 1;
                p.left -= 1;
                if p.left == 0 {
                    break;
                }
            }
            meter.charge(pending);
            if data.len > start {
                m.starts.push(start);
                data.blocks.push(owned::Block::Columns(block))
            }
            Ok(p.left > 0)
        },
    )?;
    engine.observe_path("project/typed", scanned as i64, 0, -1);
    if declined {
        engine.observe_path("fallback/project", -1, -1, -1);
        meter.rewind(mark);
        return Ok(None);
    }
    if gather {
        meter.release_query(extra * data.len as i64 + m.payload)
    }
    if let Some(p) = engine.explain_actual.borrow_mut().as_mut() {
        p.begin_frame();
        p.block(plan, scan, filter, meter.accrued, (scanned, kept, data.len));
        p.end_frame();
    }
    data.mixed = Some(m);
    Ok(Some((CteBuffer::Integers(Rc::new(data)), meter.accrued)))
}

pub(super) fn consume(
    m: &Mixed,
    data: &owned::IntegerBlocks,
    mut fold: Chain,
    plan: &SelectPlan,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Option<Emitter>> {
    let input = fold.budget.original + m.payload;
    let work = fold.budget.work;
    if work.is_some_and(|w| input > w)
        || !fold.budget.admit(
            meter,
            if work.is_some() || !fold.stages.is_empty() {
                2 * input
            } else {
                input
            },
        )
    {
        return Ok(None);
    }
    let mut text = vec![None; fold.text_cols.len()];
    for (b, block) in data.blocks.iter().enumerate() {
        meter.checkpoint()?;
        let mut pending = 0;
        for i in 0..block[0].len() {
            let j = m.starts[b] + i;
            for (v, &c) in text.iter_mut().zip(&fold.text_cols) {
                let Lane::Text(col) = &m.lanes[c] else {
                    return Ok(None);
                };
                *v = col[j].as_deref();
            }
            for (c, lane) in m.lanes.iter().enumerate() {
                if let Lane::Decimal(col) = lane {
                    fold.fixed.values[m.slots[c].unwrap().index] = col[j]
                }
            }
            if fold
                .push(Source::Block(block, i), &mut text, &[], &mut pending, meter)
                .is_err()
            {
                return Ok(None);
            }
            let n = fold.groups.len() as i64;
            let a = &mut fold.budget;
            let state = n * a.state + a.key_payload + a.variable;
            let keys = if work.is_some() {
                n * a.key_row + a.key_payload
            } else {
                0
            };
            if work.is_some_and(|w| state > w || keys > w) || !a.admit(meter, input + state + keys)
            {
                return Ok(None);
            }
        }
        meter.charge(pending);
    }
    let n = fold.groups.len() as i64;
    let Some(result) = fold.finalize(plan, meter)? else {
        return Ok(None);
    };
    let a = &mut fold.budget;
    let overlap = if work.is_some() {
        n * (a.state + a.key_row) + 2 * a.key_payload + a.variable
    } else {
        0
    };
    if work.is_some_and(|w| result.row_bytes() > w)
        || !a.admit(meter, input + overlap + result.row_bytes())
    {
        return Ok(None);
    }
    meter.release_query(a.held);
    env.exec.observe_path(
        if plan.group_keys.is_empty() {
            "aggregate/typed"
        } else {
            "group/typed"
        },
        data.len as i64,
        0,
        -1,
    );
    if env.exec.explain_actual.borrow().is_some() {
        let producers = producers(plan);
        let stages = producers.iter().map(|s| s.plan).collect::<Vec<_>>();
        fold.record(env, plan, &stages, COSTS.cte_scan_row * data.len as i64);
    }
    result.emit(work, plan, env, meter).map(Some)
}
