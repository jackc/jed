// Mixed CTEs use the projection program's lane numbering, including aliases.
// Readers repopulate their own slots. No leaf or reader scratch is retained.
use super::*;
use std::rc::Rc;

enum Lane {
    Integer,
    Host(HostEntry),
    Body(usize),
    Word(Word),
    Text(Vec<Option<String>>),
    Decimal(Vec<Option<i128>>),
}

// One immutable arena per distinct projected byte source. The block
// slot is its nullable length, so COUNT and memory accounting do not
// need to visit the bytes. A present empty body has length Some(0).
struct Bodies {
    column: usize,
    ty: HostEntry,
    starts: Vec<usize>,
    bytes: Vec<u8>,
}

pub(in crate::executor::pipeline) struct Mixed {
    lanes: Vec<Lane>,
    bodies: Vec<Bodies>,
    starts: Vec<usize>,
    pub(super) slots: Vec<Option<fixed::Slot>>,
    pub(super) width: usize,
    pub(in crate::executor::pipeline) payload: i64,
}

impl Mixed {
    pub(super) fn variable(&self) -> bool {
        !self.bodies.is_empty()
            || self
                .lanes
                .iter()
                .any(|c| matches!(c, Lane::Text(_) | Lane::Decimal(_)))
    }

    pub(super) fn has_bodies(&self) -> bool {
        !self.bodies.is_empty()
    }

    fn body_len(&self, c: usize) -> Option<i64> {
        let Lane::Body(slot) = self.lanes[c] else {
            return None;
        };
        Some(self.bodies[slot].bytes.len() as i64)
    }

    pub(in crate::executor::pipeline) fn value(
        &self,
        c: usize,
        b: usize,
        i: usize,
        col: &[Option<i64>],
    ) -> Value {
        match &self.lanes[c] {
            Lane::Integer => col[i].map_or(Value::Null, Value::Int),
            Lane::Host(h) => col[i].map_or(Value::Null, |v| host_int_value_of(h, v)),
            Lane::Body(slot) => col[i].map_or(Value::Null, |len| {
                let column = &self.bodies[*slot];
                let start = column.starts[self.starts[b] + i];
                let body = &column.bytes[start..start + len as usize];
                crate::host_type::host_value_of(&column.ty, body.to_vec())
            }),
            Lane::Word(ty) => col[i].map_or(Value::Null, |v| ty.value(v)),
            Lane::Text(v) => v[self.starts[b] + i]
                .clone()
                .map_or(Value::Null, Value::Text),
            Lane::Decimal(v) => self.slots[c].unwrap().value(v[self.starts[b] + i]),
        }
    }
}

// A CTE reference admits each touched column once. A derived table
// admits each output (including aliases), then relinquishes the ones
// its consumer does not touch. Keep the original column ordinals so a
// filter, OFFSET or LIMIT can measure precisely its surviving spans.
pub(super) struct ReaderPayload {
    touched: Vec<usize>,
    projected: Vec<usize>,
    input: Vec<usize>,
    pub original: i64,
    pub max_projection: i64,
    pub max_keys: i64,
    pub matched: i64,
    pub emitted: i64,
    pub admitted: i64,
    pub filtered: i64,
}

impl ReaderPayload {
    pub fn bind(m: &Mixed, stage: Option<&SelectPlan>, plan: &SelectPlan) -> Option<Self> {
        if m.lanes
            .iter()
            .any(|l| matches!(l, Lane::Text(_) | Lane::Decimal(_)))
        {
            return None;
        }
        let touched: Vec<_> = stage.unwrap_or(plan).rel_masks[0]
            .iter()
            .enumerate()
            .filter_map(|(c, &used)| (used && m.body_len(c).is_some()).then_some(c))
            .collect();
        let mut projected = Vec::new();
        let mut input = Vec::new();
        let mut max_keys = 0;
        for (c, &used) in plan.rel_masks[0].iter().enumerate() {
            let source = match stage {
                Some(s) => match s.projections[c] {
                    RExpr::Column(i) => i,
                    _ => continue,
                },
                None => c,
            };
            if let Some(size) = m.body_len(source) {
                projected.push(source);
                if used {
                    input.push(source);
                    max_keys += size * plan.group_keys.iter().filter(|&&k| k == c).count() as i64;
                }
            }
        }
        let total = |cols: &[usize]| cols.iter().map(|&c| m.body_len(c).unwrap()).sum();
        Some(Self {
            original: total(&touched),
            max_projection: if stage.is_some() {
                total(&projected)
            } else {
                total(&input)
            },
            max_keys,
            touched,
            projected,
            input,
            matched: 0,
            emitted: 0,
            admitted: 0,
            filtered: 0,
        })
    }

    fn sum(block: &owned::Block, cols: &[usize], rows: &[u8]) -> i64 {
        cols.iter()
            .map(|&c| {
                let lengths = &block[c];
                rows.iter()
                    .map(|&i| lengths[i as usize].unwrap_or(0))
                    .sum::<i64>()
            })
            .sum()
    }

    pub fn matches(&mut self, block: &owned::Block, rows: &[u8]) {
        self.matched += Self::sum(block, &self.touched, rows);
    }

    pub fn project(&mut self, block: &owned::Block, rows: &[u8]) {
        let size = Self::sum(block, &self.projected, rows);
        self.emitted += size;
        self.admitted += if self.projected.len() == self.input.len() {
            size
        } else {
            Self::sum(block, &self.input, rows)
        };
    }

    pub fn filter(&mut self, block: &owned::Block, rows: &[u8]) {
        self.filtered += Self::sum(block, &self.input, rows);
    }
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
            || plan.pushed_local_filter(0).is_some()
            || plan.limit.is_some()
            || plan.offset.is_some())
    {
        return Ok(None);
    }
    let source = store.col_types();
    let (cols, mut aliases) = text_inputs(source, &plan.rel_masks[0]);
    let mut fixed = fixed::Program::default();
    let Some(mut p) = Project::bind(
        plan,
        source,
        &mut aliases,
        &mut fixed,
        true,
        None,
        None,
        true,
    ) else {
        return Ok(None);
    };
    let mut lanes = Vec::new();
    let mut bodies = Vec::<Bodies>::new();
    let mut distinct = Vec::new();
    let mut gathered = vec![false; source.len()];
    for (c, expr) in plan.projections.iter().enumerate() {
        if gather {
            let RExpr::Column(i) = expr else {
                return Ok(None);
            };
            distinct.push(!std::mem::replace(&mut gathered[*i], true));
        }
        lanes.push(if aliases[c].is_some() {
            Lane::Text(vec![])
        } else if fixed.columns[c].is_some() {
            Lane::Decimal(vec![])
        } else if let Some(ty) = p.word(c) {
            Lane::Word(ty)
        } else if let Some(input) = p.bytes.iter().find(|b| b.slot == c) {
            let slot = bodies
                .iter()
                .position(|b| b.column == input.column)
                .unwrap_or_else(|| {
                    bodies.push(Bodies {
                        column: input.column,
                        ty: input.ty.entry.clone(),
                        starts: Vec::new(),
                        bytes: Vec::new(),
                    });
                    bodies.len() - 1
                });
            Lane::Body(slot)
        } else if let ColType::Host(h) = &types[c] {
            Lane::Host(h.entry.clone())
        } else {
            Lane::Integer
        });
    }
    let extra = if !gather {
        0
    } else if store.is_file_backed() {
        MEMORY_VALUE * distinct.iter().filter(|&&b| b).count() as i64
    } else {
        MEMORY_ROW + MEMORY_VALUE * source.len() as i64
    };
    let mut m = Mixed {
        lanes,
        bodies,
        starts: vec![],
        slots: fixed.columns.clone(),
        width: fixed.values.len(),
        payload: 0,
    };
    // Fixed-width bare projections use the ordinary writer, including
    // filtered and permuted CTEs. Keep variable payloads on the path
    // that admits the logical sizes before taking an owned copy.
    let mut writer = if gather && !m.variable() {
        Writer::bind(plan, source)
    } else {
        None
    };
    let predicate = match &p.test {
        None => 0,
        Some(Test::Integer(_, _, unit)) if store.is_file_backed() => *unit,
        _ if gather => return Ok(None),
        _ => 0,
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
    let mut gathered_payload = 0;
    let mut declined = false;
    store.store_scan(bound, plan.phys.pk_reverse).fold_prefix(
        INTEGER_BATCH,
        &mut |node, span| {
            meter.checkpoint()?;
            if let Some(writer) = &mut writer {
                let read = span.len();
                let log = engine.paths.as_deref();
                let Ok(n) = writer.project(node, span.clone(), plan.phys.pk_reverse, log) else {
                    declined = true;
                    return Ok(false);
                };
                if !meter.query.try_reserve((row_bytes + extra) * n as i64)
                    || (n != 0 && writer.append(&mut data.blocks, n, node, span, log).is_err())
                {
                    declined = true;
                    return Ok(false);
                }
                data.len += n;
                scanned += read;
                kept += n;
                scan += COSTS.storage_row_read * read as i64;
                filter += predicate * read as i64;
                meter
                    .charge((COSTS.storage_row_read + predicate) * read as i64 + p.unit * n as i64);
                return Ok(true);
            }
            let mut text = vec![None; cols.len()];
            let mut bodies = vec![None; m.bodies.len()];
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
                for (body, column) in bodies.iter_mut().zip(&m.bodies) {
                    let Ok(value) = node.bytes_at(i, column.column, false) else {
                        declined = true;
                        return Ok(false);
                    };
                    *body = value;
                }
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
                let mut payload = 0;
                let mut temporary = 0;
                for (c, lane) in m.lanes.iter().enumerate() {
                    let len = match lane {
                        Lane::Integer | Lane::Word(_) | Lane::Host(_) => 0,
                        Lane::Body(slot) => bodies[*slot].map_or(0, <[u8]>::len),
                        Lane::Text(_) => text[aliases[c].unwrap()].map_or(0, str::len),
                        Lane::Decimal(_) => {
                            fixed.values[m.slots[c].unwrap().index].map_or(0, fixed::payload)
                        }
                    } as i64;
                    payload += len;
                    if gather && distinct[c] {
                        temporary += len;
                    }
                }
                if !meter
                    .query
                    .try_reserve(row_bytes + payload + extra + temporary)
                {
                    declined = true;
                    return Ok(false);
                }
                gathered_payload += temporary;
                for (body, column) in bodies.iter().zip(&mut m.bodies) {
                    column.starts.push(column.bytes.len());
                    if let Some(span) = body {
                        column.bytes.extend_from_slice(span);
                    }
                }
                for (c, lane) in m.lanes.iter_mut().enumerate() {
                    match lane {
                        Lane::Integer | Lane::Word(_) | Lane::Host(_) => {}
                        Lane::Body(slot) => p.slots[c] = bodies[*slot].map(|b| b.len() as i64),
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
        meter.release_query(extra * data.len as i64 + gathered_payload)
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
