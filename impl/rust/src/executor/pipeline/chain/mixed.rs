// Mixed CTEs use the projection program's lane numbering, including aliases.
// Readers repopulate their own slots. No leaf or reader scratch is retained.
use super::*;
use std::rc::Rc;

enum Lane {
    Integer,
    Host(HostEntry),
    Body(usize),
    Word(Word),
    Text(usize),
    Decimal(usize),
}

// Each distinct source owns its payload. The logical block slot holds
// the nullable payload size. An empty string, empty host body or zero
// coefficient is present with length Some(0).
struct Bodies {
    column: usize,
    ty: HostEntry,
    starts: Vec<usize>,
    bytes: Vec<u8>,
}

struct Text {
    source: usize,
    starts: Vec<usize>,
    data: String,
}

impl Text {
    fn get(&self, row: usize, len: Option<i64>) -> Option<&str> {
        let start = self.starts[row];
        Some(&self.data[start..start + len? as usize])
    }
}

struct Coefficients {
    slot: fixed::Slot,
    values: Vec<Option<i128>>,
    payload: i64,
}

pub(in crate::executor::pipeline) struct Mixed {
    lanes: Vec<Lane>,
    bodies: Vec<Bodies>,
    text: Vec<Text>,
    decimals: Vec<Coefficients>,
    starts: Vec<usize>,
    pub(super) slots: Vec<Option<fixed::Slot>>,
    pub(super) width: usize,
    pub(in crate::executor::pipeline) payload: i64,
}

impl Mixed {
    // The same sealed representation serves leaf projections and joins.
    // Aliases share a physical column and retain separate logical sizes.
    fn text_lane(texts: &mut Vec<Text>, source: usize) -> Lane {
        Lane::Text(
            texts
                .iter()
                .position(|t| t.source == source)
                .unwrap_or_else(|| {
                    texts.push(Text {
                        source,
                        starts: Vec::new(),
                        data: String::new(),
                    });
                    texts.len() - 1
                }),
        )
    }

    fn body_lane(bodies: &mut Vec<Bodies>, column: usize, ty: &HostEntry) -> Lane {
        Lane::Body(
            bodies
                .iter()
                .position(|b| b.column == column)
                .unwrap_or_else(|| {
                    bodies.push(Bodies {
                        column,
                        ty: ty.clone(),
                        starts: Vec::new(),
                        bytes: Vec::new(),
                    });
                    bodies.len() - 1
                }),
        )
    }

    pub(in crate::executor::pipeline) fn joined(
        types: &[ColType],
        aliases: &[usize],
        payload: i64,
    ) -> Option<Self> {
        if types
            .iter()
            .all(|t| matches!(t, ColType::Scalar(s) if s.is_integer()))
        {
            return None;
        }
        let mut text = Vec::new();
        let mut bodies = Vec::new();
        let lanes = types
            .iter()
            .zip(aliases)
            .map(|(ty, &source)| match ty {
                ColType::Host(h) if h.is_int() => Lane::Host(h.entry.clone()),
                ColType::Host(h) => Self::body_lane(&mut bodies, source, &h.entry),
                ColType::Scalar(t) if t.is_text() => Self::text_lane(&mut text, source),
                _ => Lane::Integer,
            })
            .collect();
        Some(Self {
            lanes,
            bodies,
            text,
            payload,
            decimals: vec![],
            starts: vec![],
            slots: vec![None; types.len()],
            width: 0,
        })
    }

    pub(in crate::executor::pipeline) fn append_joined<'a>(
        &mut self,
        start: usize,
        len: usize,
        body: impl Fn(usize, usize) -> Option<&'a [u8]>,
    ) {
        self.starts.push(start);
        for column in &mut self.bodies {
            for i in start..start + len {
                column.starts.push(column.bytes.len());
                if let Some(v) = body(column.column, i) {
                    column.bytes.extend_from_slice(v);
                }
            }
        }
        for column in &mut self.text {
            for i in start..start + len {
                column.starts.push(column.data.len());
                if let Some(v) = body(column.source, i) {
                    column
                        .data
                        .push_str(std::str::from_utf8(v).expect("validated text span"));
                }
            }
        }
    }

    pub(super) fn variable(&self) -> bool {
        !self.bodies.is_empty() || !self.text.is_empty() || !self.decimals.is_empty()
    }

    // The specialized text/decimal reduction only needs a single
    // payload total when every stage forwards a complete permutation.
    // All other readers measure each selected column independently.
    pub(super) fn plain_reduction(
        &self,
        stage: Option<&SelectPlan>,
        plan: &SelectPlan,
        rows: usize,
    ) -> bool {
        self.bodies.is_empty()
            && plan.filter.get().is_none()
            && plan.rel_masks[0].iter().all(|v| *v)
            && plan.agg_specs.iter().all(|spec| {
                vectorized_spec_eligible(spec)
                    && matches!(spec.operand, None | Some(RExpr::Column(_)))
            })
            && stage.is_none_or(|p| {
                let mut seen = vec![false; self.lanes.len()];
                p.filter.get().is_none()
                    && p.offset.unwrap_or(0) == 0
                    && p.limit.is_none_or(|k| k >= rows as i64)
                    && p.projections.len() == seen.len()
                    && p.projections.iter().all(|e| match e {
                        RExpr::Column(c) => !std::mem::replace(&mut seen[*c], true),
                        _ => false,
                    })
            })
    }

    pub(in crate::executor::pipeline) fn payload_len(&self, c: usize) -> Option<i64> {
        Some(match self.lanes[c] {
            Lane::Body(slot) => self.bodies[slot].bytes.len() as i64,
            Lane::Text(slot) => self.text[slot].data.len() as i64,
            Lane::Decimal(slot) => self.decimals[slot].payload,
            _ => return None,
        })
    }

    pub(in crate::executor::pipeline) fn decimal(
        &self,
        c: usize,
        b: usize,
        i: usize,
    ) -> Option<Decimal> {
        let Lane::Decimal(slot) = self.lanes[c] else {
            unreachable!("bound decimal column")
        };
        let column = &self.decimals[slot];
        Some(Decimal::from_unscaled_i128(
            column.values[self.starts[b] + i]?,
            column.slot.scale as i32,
        ))
    }

    pub(in crate::executor::pipeline) fn body(
        &self,
        c: usize,
        b: usize,
        i: usize,
        len: i64,
    ) -> &[u8] {
        let row = self.starts[b] + i;
        match self.lanes[c] {
            Lane::Body(slot) => {
                let source = &self.bodies[slot];
                let start = source.starts[row];
                &source.bytes[start..start + len as usize]
            }
            Lane::Text(slot) => self.text[slot].get(row, Some(len)).unwrap().as_bytes(),
            _ => unreachable!("bound byte column"),
        }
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
            Lane::Text(slot) => self.text[*slot]
                .get(self.starts[b] + i, col[i])
                .map_or(Value::Null, |s| Value::Text(s.to_owned())),
            Lane::Decimal(_) => self.decimal(c, b, i).map_or(Value::Null, Value::Decimal),
        }
    }
}

// A CTE reference admits each touched column once. A derived table
// admits each output (including aliases), then relinquishes the ones
// its consumer does not touch. Keep the original column ordinals so a
// filter, OFFSET or LIMIT can measure precisely its surviving spans.
#[derive(Default)]
pub(super) struct ReaderPayload {
    pub sources: Vec<Option<usize>>,
    touched: Vec<usize>,
    projected: Vec<usize>,
    input: Vec<usize>,
    pub original: i64,
    pub max_projection: i64,
    pub max_keys: i64,
    pub max_winners: i64,
    pub matched: i64,
    pub emitted: i64,
    pub admitted: i64,
    pub filtered: i64,
}

impl ReaderPayload {
    // A direct join is already filtered. No staged selections remain.
    pub fn joined(plan: &SelectPlan, sizes: &[i64], total: i64) -> Self {
        let max_keys = plan.group_keys.iter().filter_map(|&c| sizes.get(c)).sum();
        let max_winners = plan
            .agg_specs
            .iter()
            .filter_map(|s| match (&s.plan, &s.operand) {
                (AggPlan::Min | AggPlan::Max, Some(RExpr::Column(c))) => sizes.get(*c),
                _ => None,
            })
            .sum();
        Self {
            filtered: total,
            max_projection: total,
            max_keys,
            max_winners,
            ..Self::default()
        }
    }

    pub fn bind(m: &Mixed, stage: Option<&SelectPlan>, plan: &SelectPlan) -> Self {
        let mut sources = vec![None; plan.rel_masks[0].len()];
        let touched: Vec<_> = stage.unwrap_or(plan).rel_masks[0]
            .iter()
            .enumerate()
            .filter_map(|(c, &used)| (used && m.payload_len(c).is_some()).then_some(c))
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
            if let Some(size) = m.payload_len(source) {
                sources[c] = Some(source);
                projected.push(source);
                if used {
                    input.push(source);
                    max_keys += size * plan.group_keys.iter().filter(|&&k| k == c).count() as i64;
                }
            }
        }
        let total = |cols: &[usize]| cols.iter().map(|&c| m.payload_len(c).unwrap()).sum();
        // Each MIN or MAX can retain at most one input per group.
        // Bound all their payloads before any callback can be issued.
        let max_winners = plan
            .agg_specs
            .iter()
            .filter_map(|spec| {
                let Some(RExpr::Column(c)) = spec.operand else {
                    return None;
                };
                if !matches!(spec.plan, AggPlan::Min | AggPlan::Max) {
                    return None;
                }
                m.payload_len(sources[c]?)
            })
            .sum();
        Self {
            sources,
            original: total(&touched),
            max_projection: if stage.is_some() {
                total(&projected)
            } else {
                total(&input)
            },
            max_keys,
            max_winners,
            touched,
            projected,
            input,
            matched: 0,
            emitted: 0,
            admitted: 0,
            filtered: 0,
        }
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
    sample: Option<&mut owned::ProjectionSample>,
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
    let mut texts = Vec::<Text>::new();
    let mut decimals = Vec::<Coefficients>::new();
    let mut distinct = Vec::new();
    let mut gathered = vec![false; source.len()];
    for (c, expr) in plan.projections.iter().enumerate() {
        if gather {
            let RExpr::Column(i) = expr else {
                return Ok(None);
            };
            distinct.push(!std::mem::replace(&mut gathered[*i], true));
        }
        lanes.push(if let Some(source) = aliases[c] {
            Mixed::text_lane(&mut texts, source)
        } else if let Some(slot) = fixed.columns[c] {
            let index = decimals
                .iter()
                .position(|d| d.slot == slot)
                .unwrap_or_else(|| {
                    decimals.push(Coefficients {
                        slot,
                        values: Vec::new(),
                        payload: 0,
                    });
                    decimals.len() - 1
                });
            Lane::Decimal(index)
        } else if let Some(ty) = p.word(c) {
            Lane::Word(ty)
        } else if let Some(input) = p.bytes.iter().find(|b| b.slot == c) {
            Mixed::body_lane(&mut bodies, input.column, &input.ty.entry)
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
        text: texts,
        decimals,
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
    if gather && !store.is_file_backed() && p.test.is_some() {
        return Ok(None);
    }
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
                let Ok((n, predicate)) =
                    writer.project(node, span.clone(), plan.phys.pk_reverse, log)
                else {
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
                filter += predicate;
                meter.charge(COSTS.storage_row_read * read as i64 + predicate + p.unit * n as i64);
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
                    let size = match lane {
                        Lane::Integer | Lane::Word(_) | Lane::Host(_) => continue,
                        Lane::Body(slot) => bodies[*slot].map(<[u8]>::len),
                        Lane::Text(slot) => text[m.text[*slot].source].map(str::len),
                        Lane::Decimal(slot) => {
                            fixed.values[m.decimals[*slot].slot.index].map(fixed::payload)
                        }
                    }
                    .map(|n| n as i64);
                    p.slots[c] = size;
                    let len = size.unwrap_or(0);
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
                for column in &mut m.text {
                    column.starts.push(column.data.len());
                    if let Some(s) = text[column.source] {
                        column.data.push_str(s);
                    }
                }
                for column in &mut m.decimals {
                    let v = fixed.values[column.slot.index];
                    column.payload += v.map_or(0, fixed::payload) as i64;
                    column.values.push(v);
                }
                for (col, &value) in block.iter_mut().zip(&p.slots) {
                    col.push(value);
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
    if sample.is_none() {
        engine.observe_path("project/typed", scanned as i64, 0, -1);
    }
    if declined {
        engine.observe_path("fallback/project", -1, -1, -1);
        meter.rewind(mark);
        return Ok(None);
    }
    if gather {
        meter.release_query(extra * data.len as i64 + gathered_payload)
    }
    if let Some(sample) = sample {
        *sample = owned::ProjectionSample {
            scan,
            filter,
            total: meter.accrued,
            counts: (scanned, kept, data.len),
        };
    } else if let Some(p) = engine.explain_actual.borrow_mut().as_mut() {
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
                *v = m.text[*col].get(j, block[c][i]);
            }
            for column in &m.decimals {
                fold.fixed.values[column.slot.index] = column.values[j]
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
