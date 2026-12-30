//! The join owns its sources and ordered match positions. Resolve aliases
//! once, then gather only the requested columns in bounded windows. The
//! consumer may accumulate directly or seal the projection for a CTE.
use super::*;
use std::rc::Rc;

mod multi;
mod probes;

const COLUMNS: usize = 64;

/// Ordinals in the consumer's immediate input. Distinct aliases of one
/// source share a gather. The join's ON columns need not reach the fold.
struct Slots {
    types: Vec<ColType>,
    slots: Vec<Option<BoundSlot>>,
    sources: Vec<usize>,
}

impl Slots {
    fn bind(source: &SelectPlan, db: &Engine) -> Option<Self> {
        if source.rels.is_empty()
            || source.where_contradiction()
            || source.has_window
            || source.distinct
            || source.distinct_on != 0
            || source.phys.join_pk_ordered
            || source.phys.nearest.is_some()
            || source.phys.rel_bounds.iter().any(Option::is_some)
            || source
                .rels
                .iter()
                .any(|r| r.srf.is_some() || r.derived.is_some() || r.cte.is_some() || r.lateral)
        {
            return None;
        }
        if source.rels.len() == 1 && source.phys.existence_filters.is_empty() {
            return None;
        }
        let mut input = Vec::new();
        for (i, r) in source.rels.iter().enumerate() {
            let store = db.store_scoped(r.db.as_deref(), &r.table_name);
            for (c, ty) in store.col_types().iter().enumerate() {
                if source.rel_masks[i][c] {
                    integer_slot(ty)?;
                }
                input.push(ty.clone());
            }
        }
        let mut output = Self {
            types: Vec::new(),
            slots: Vec::new(),
            sources: Vec::new(),
        };
        if source.is_agg {
            let mut used = vec![false; input.len()];
            for &c in &source.group_keys {
                if c < used.len() {
                    used[c] = true;
                }
            }
            for expr in source.group_exprs.iter().chain(
                source
                    .agg_specs
                    .iter()
                    .flat_map(|s| s.operand.iter().chain(&s.filter)),
            ) {
                collect_touched(expr, 0, &mut used);
            }
            for (c, needed) in used.into_iter().enumerate() {
                output.slots.push(needed.then(|| {
                    output.sources.push(c);
                    BoundSlot::Word(output.sources.len() - 1)
                }));
            }
            output.types = input;
        } else {
            if source.limit.is_some()
                || source.offset.is_some()
                || !source.order.is_empty()
                || source.projections.is_empty()
            {
                return None;
            }
            for p in &source.projections {
                let RExpr::Column(c) = *p else { return None };
                let slot = output
                    .sources
                    .iter()
                    .position(|&x| x == c)
                    .unwrap_or_else(|| {
                        output.sources.push(c);
                        output.sources.len() - 1
                    });
                output.slots.push(Some(BoundSlot::Word(slot)));
                output.types.push(input[c].clone());
            }
        }
        (output.sources.len() <= COLUMNS).then_some(output)
    }

    fn fill(&self, source: &Source, start: usize, len: usize, columns: &mut [Cell]) {
        let (out, _) = columns.as_chunks_mut::<INTEGER_BATCH>();
        for (&c, out) in self.sources.iter().zip(out) {
            let pairs = match source {
                Source::Multi(join) => {
                    out[..len].copy_from_slice(&join.input.cols[c][start..start + len]);
                    continue;
                }
                Source::Pairs(src) => &src.pairs,
            };
            let positions = &pairs.positions[start..start + len];
            if c < pairs.split {
                let col = &pairs.inputs[0].cols[c];
                for (x, &(i, _)) in out.iter_mut().zip(positions) {
                    *x = col.get(i).copied().flatten();
                }
            } else {
                let col = &pairs.inputs[1].cols[c - pairs.split];
                for (x, &(_, i)) in out.iter_mut().zip(positions) {
                    *x = col.get(i).copied().flatten();
                }
            }
        }
    }
}

enum Source {
    Pairs(Produced),
    Multi(multi::Joined),
}
impl Source {
    fn len(&self) -> usize {
        match self {
            Self::Pairs(src) => src.pairs.positions.len(),
            Self::Multi(src) => src.input.n,
        }
    }
}

struct Output {
    produced: Source,
    joined_rows: usize,
    filter_cost: i64,
    held: i64,
}

impl Output {
    fn record(&self, plan: &SelectPlan, db: &Engine, profile: bool) {
        let src = match &self.produced {
            Source::Pairs(src) => src,
            Source::Multi(src) => return src.record(plan, db, profile, self.filter_cost),
        };
        let inputs = &src.pairs.inputs;
        let driver = optimize::physical_rel_ordinal(plan, 0);
        let probes = inputs[driver].n;
        let n = src.pairs.positions.len();
        let existence = plan.phys.existence_filters.first();
        let hash = existence.map_or(plan.phys.hash_join.is_some(), |e| !e.is_indexed());
        db.observe_join(hash, src.dynamic.is_some() || existence.is_some(), probes);
        for i in 0..plan.rels.len() {
            let ri = optimize::physical_rel_ordinal(plan, i);
            let path = if i == 0 {
                "scan/column"
            } else {
                src.dynamic.unwrap_or("scan/column")
            };
            db.observe_path(path, inputs[ri].scanned as i64, 0, -1);
        }
        if plan.has_post_join_filter() {
            db.observe_path("filter/typed", self.joined_rows as i64, 0, 0);
        }
        if !plan.is_agg {
            db.observe_path("project/typed", n as i64, 0, -1);
        }
        if !profile {
            return;
        }
        if let Some(p) = db.explain_actual.borrow_mut().as_mut() {
            let extra = if plan.is_agg {
                0
            } else {
                n as i64 * COSTS.row_produced
            };
            if !plan.is_agg {
                p.begin_frame();
            }
            for i in 0..plan.rels.len() {
                let ri = optimize::physical_rel_ordinal(plan, i);
                let input = &inputs[ri];
                let sample = p.record(select_actual_rel_node(&plan.rels[ri]), src.scans[ri]);
                if i == 1 && src.dynamic.is_some() {
                    // Dynamic columns keep only accepted pairs. The logical
                    // scan delivers every candidate before ON rejection.
                    sample.scan(input.scanned);
                    sample.loops = probes as i64;
                } else {
                    sample.rows(input.scanned, input.n);
                }
            }
            if existence.is_none() {
                let node = if hash { "Hash Join" } else { "Nested Loop" };
                let total = src.cost
                    + if plan.has_post_join_filter() {
                        0
                    } else {
                        extra
                    };
                p.record_parent(node.into(), total)
                    .emitted(self.joined_rows);
            }
            if plan.has_post_join_filter() {
                p.record_parent("Filter".into(), self.filter_cost + extra)
                    .rows(self.joined_rows, n);
            }
            if !plan.is_agg {
                p.end_frame();
            }
        }
    }
}

fn produce(plan: &SelectPlan, env: &EvalEnv, m: &mut Meter) -> Result<Option<Output>> {
    let bounded = env.exec.blocking_spill_eligible(plan);
    let mut b = Budget {
        work: if bounded {
            env.exec.session.work_mem as i64
        } else {
            i64::MAX
        },
        bounded,
        typed: true,
        held: 0,
    };
    let (src, joined, joined_rows) = if plan.rels.len() >= 3 {
        let Some(src) = multi::produce(plan, env, m, &mut b)? else {
            return Ok(None);
        };
        let rows = src.joined_rows();
        let bytes = width(src.input.cols.len()) * rows as i64;
        (Source::Multi(src), bytes, rows)
    } else {
        let Some(mut src) = (if plan.rels.len() == 1 {
            probes::existence(plan, env, m, &mut b)?
        } else if plan.phys.hash_join.is_some() {
            hash_matches(plan, env, m, &mut b)?
        } else {
            probes::loops(plan, env, m, &mut b)?
        }) else {
            return Ok(None);
        };
        let rows = if plan.rels.len() == 1 {
            src.pairs.inputs[0].n
        } else {
            src.pairs.positions.len()
        };
        if plan.rels.len() == 2
            && let Some(f) = plan.post_join_filter()
        {
            src.pairs.filter(&f, m)?;
        }
        let bytes = src.joined;
        (Source::Pairs(src), bytes, rows)
    };
    let filter_cost = m.accrued;
    let n = src.len() as i64;
    let kept = n * width(plan.rels.iter().map(|r| r.col_count).sum());
    if bounded && !b.phase(m, &[joined, kept]) {
        return Ok(None);
    }
    let held = if plan.is_agg {
        kept
    } else {
        // The nested query's fully projected result overlaps its input.
        // A collector owns this output, outside the spillable spools.
        let projected = n * width(plan.projections.len());
        if b.held < kept + projected {
            if !m.query.try_reserve(kept + projected - b.held) {
                return Ok(None);
            }
            b.held = kept + projected;
        }
        for start in (0..n).step_by(INTEGER_BATCH) {
            m.checkpoint()?;
            m.charge((n - start).min(INTEGER_BATCH as i64) * COSTS.row_produced);
        }
        projected
    };
    m.release_query(b.held - held);
    Ok(Some(Output {
        produced: src,
        joined_rows,
        filter_cost,
        held,
    }))
}

fn projected_source<'a>(p: &'a SelectPlan, env: &EvalEnv) -> Option<&'a SelectPlan> {
    let [r] = p.rels.as_slice() else { return None };
    if r.lateral
        || p.has_post_join_filter()
        || p.pushed_filter(0).is_some()
        || r.cte.is_some_and(|i| env.ctes.modes[i] != CteMode::Inline)
    {
        return None;
    }
    let QueryPlan::Select(body) = r.derived.as_deref()? else {
        return None;
    };
    (!body.is_agg).then_some(body)
}

/// A join can finish before evaluating any operand. Acquire the reader
/// before dispatch so a declined memory reservation never repeats a call.
pub(in crate::executor) fn aggregate_join(
    plan: &SelectPlan,
    env: &EvalEnv,
    meter: &mut Meter,
) -> Result<Option<Emitter>> {
    let source = projected_source(plan, env).unwrap_or(plan);
    if source.rels.len() < 2 && source.phys.existence_filters.is_empty() {
        return Ok(None);
    }
    if !plan.is_agg
        || plan.has_window
        || plan.distinct
        || plan.distinct_on != 0
        || plan.group_sets.len() != 1
        || plan.group_sets[0].key_cols != plan.group_keys
        || !plan.group_sets[0]
            .slot_src
            .iter()
            .copied()
            .eq((0..plan.group_keys.len()).map(Some))
        || !plan.grouping_specs.is_empty()
        || !plan.group_exprs.iter().all(non_trapping)
        || !plan.agg_specs.iter().all(direct_fold_spec)
        || plan.agg_specs.is_empty()
    {
        return Ok(None);
    }
    // Preserve direct reductions and streaming grouped PK probes.
    if source.is_agg
        && ((plan.phys.hash_join.is_some()
            && plan.group_keys.is_empty()
            && plan.having.is_none()
            && bare_reduction(plan)
            && env.exec.blocking_spill_eligible(plan))
            || env.exec.streams_grouped_join(plan))
    {
        return Ok(None);
    }
    let Some(slots) = Slots::bind(source, env.exec) else {
        return Ok(None);
    };
    let Some(mut reader) = chain::Joined::bind(plan, &slots.types, env, meter) else {
        return Ok(None);
    };
    let mark = meter.mark();
    let mut nested = (!source.is_agg).then(|| env.exec.session.new_meter());
    // A derived body owns its existence state through its final projection.
    let _sets = (!source.is_agg).then(|| existence::ExecutionSets(source));
    let attempt = produce(source, env, nested.as_mut().unwrap_or(meter))?;
    let Some(out) = attempt else {
        source.release_existence_sets();
        meter.rewind(mark);
        return Ok(None);
    };
    if nested.is_some() {
        source.release_existence_sets();
    }
    let n = out.produced.len();
    if !reader.admit(n, out.held, meter) {
        env.exec.observe_path("fallback/join", n as i64, 0, -1);
        source.release_existence_sets();
        meter.rewind(mark);
        return Ok(None);
    }
    out.record(source, env.exec, true);
    if let Some(child) = nested {
        meter.charge_nested(child.accrued);
        if let Some(p) = env.exec.explain_actual.borrow_mut().as_mut() {
            p.record(select_actual_rel_node(&plan.rels[0]), child.accrued)
                .scan(n);
        }
    }
    let mut values = vec![None; slots.sources.len() * INTEGER_BATCH];
    let rows: [u8; INTEGER_BATCH] = std::array::from_fn(|i| i as u8);
    reader.start(meter)?;
    for start in (0..n).step_by(INTEGER_BATCH) {
        let len = (n - start).min(INTEGER_BATCH);
        meter.checkpoint()?;
        slots.fill(&out.produced, start, len, &mut values);
        let mut columns = [&[][..]; COLUMNS];
        for (column, cells) in columns
            .iter_mut()
            .zip(values.as_chunks::<INTEGER_BATCH>().0)
        {
            *column = cells;
        }
        let input = BoundColumns {
            leaf: None,
            owned: None,
            slots: &slots.slots,
            types: &slots.types,
            columns: &columns[..slots.sources.len()],
            rows: &rows[..len],
        };
        reader.batch(input, env, meter)?;
    }
    reader.finish(env, meter).map(Some)
}

/// Seal a materialized join body into the ordinary CTE representation.
/// Its readers retain independent selections, costs and grouping state.
pub(in crate::executor) fn project_join(
    plan: &SelectPlan,
    env: &EvalEnv,
    visible: bool,
) -> Result<Option<(CteBuffer, i64)>> {
    if plan.is_agg || integer_types(plan).is_none() {
        return Ok(None);
    }
    let Some(slots) = Slots::bind(plan, env.exec) else {
        return Ok(None);
    };
    let mut m = env.exec.session.new_meter();
    let mark = m.mark();
    let _sets = existence::ExecutionSets(plan);
    let Some(out) = produce(plan, env, &mut m)? else {
        plan.release_existence_sets();
        m.rewind(mark);
        return Ok(None);
    };
    let n = out.produced.len();
    let aliases: Rc<[usize]> = slots
        .slots
        .iter()
        .map(|s| match s {
            Some(BoundSlot::Word(c)) => *c,
            _ => unreachable!(),
        })
        .collect();
    let mut blocks = Vec::with_capacity(n.div_ceil(INTEGER_BATCH));
    for start in (0..n).step_by(INTEGER_BATCH) {
        let len = (n - start).min(INTEGER_BATCH);
        m.poll()?;
        let mut columns = vec![None; slots.sources.len() * INTEGER_BATCH];
        slots.fill(&out.produced, start, len, &mut columns);
        blocks.push(owned::Block::Packed {
            aliases: aliases.clone(),
            columns,
            len,
        });
    }
    out.record(plan, env.exec, visible);
    env.exec.observe_path("join/typed", n as i64, 0, -1);
    let data = owned::IntegerBlocks {
        mixed: None,
        blocks,
        len: n,
        row_bytes: width(slots.types.len()),
        types: slots.types,
    };
    Ok(Some((CteBuffer::Integers(Rc::new(data)), m.accrued)))
}
