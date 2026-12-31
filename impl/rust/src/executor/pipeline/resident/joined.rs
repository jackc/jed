//! The join owns its sources and ordered match positions. Resolve aliases
//! once, then gather only the requested columns in bounded windows. The
//! consumer may accumulate directly or seal the projection for a CTE.
use super::*;

mod multi;
mod probes;
pub(super) use probes::interval;

const COLUMNS: usize = 64;

/// Ordinals in the consumer's immediate input. Distinct aliases of one
/// source share a gather. The join's ON columns need not reach the fold.
struct Slots {
    types: Vec<ColType>,
    slots: Vec<Option<BoundSlot>>,
    sources: Vec<usize>,
    input_width: usize,
    expressions: Vec<exec_scan::IntegerProgram>,
    // Logical source ordinals, before aliases or physical reordering.
    bodies: Vec<usize>,
}

impl Slots {
    fn bind(source: &SelectPlan, env: &EvalEnv) -> Option<Self> {
        if source.rels.is_empty()
            || source.where_contradiction()
            || source.has_window
            || source.distinct
            || source.distinct_on != 0
            || source.phys.join_pk_ordered
            || source.phys.nearest.is_some()
            || source.phys.index_order.is_some()
            || source.phys.pk_reverse
            || source.rels.iter().any(|r| r.srf.is_some() || r.lateral)
        {
            return None;
        }
        if source.rels.len() == 1 && source.phys.existence_filters.is_empty() {
            return None;
        }
        let mut input = Vec::new();
        let mut bodies = Vec::new();
        let mut validity = Vec::new();
        for (i, r) in source.rels.iter().enumerate() {
            let projected;
            let types = if let Some(ci) = r.cte
                && env.ctes.modes[ci] == CteMode::Materialize
            {
                let CteBuffer::Integers(data) = env.ctes.buffers[ci] else {
                    return None;
                };
                data.types.as_slice()
            } else if let Some(QueryPlan::Select(query)) = r.derived.as_deref() {
                if query.is_agg
                    || !simple(query)
                    || !scan_base(query)
                    || !query.phys.existence_filters.is_empty()
                {
                    return None;
                }
                projected = chain::projected_types(query)?;
                &projected
            } else if r.cte.is_some() || r.derived.is_some() {
                return None;
            } else {
                env.exec
                    .store_scoped(r.db.as_deref(), &r.table_name)
                    .col_types()
            };
            if types.len() != r.col_count {
                return None;
            }
            for (c, ty) in types.iter().enumerate() {
                if source.rel_masks[i][c] {
                    if let Some(role) = Payload::carried(ty) {
                        if matches!(role, Payload::Validity { .. }) {
                            validity.push(input.len());
                        }
                        bodies.push(input.len());
                    }
                }
                input.push(ty.clone());
            }
        }
        // A validity lane is sufficient only when no comparison, group,
        // filter, projection or other aggregate needs the actual value.
        if !validity.is_empty() {
            if !source.is_agg {
                return None;
            }
            let mut values = vec![false; input.len()];
            for &c in &source.group_keys {
                if c < values.len() {
                    values[c] = true;
                }
            }
            for e in source
                .group_exprs
                .iter()
                .chain(source.filter.get())
                .chain(source.joins.iter().flat_map(|j| j.on.iter()))
            {
                collect_touched(e, 0, &mut values);
            }
            for s in &source.agg_specs {
                if let Some(f) = &s.filter {
                    collect_touched(f, 0, &mut values);
                }
                if let Some(e) = &s.operand
                    && !(s.plan == AggPlan::Count && !s.distinct && matches!(e, RExpr::Column(_)))
                {
                    collect_touched(e, 0, &mut values);
                }
            }
            if validity.iter().any(|&c| values[c]) {
                return None;
            }
        }
        // A custom key may use different equality from the stored body.
        // It may be carried as payload, but cannot be compared directly.
        if !bodies.is_empty() && source.rels.len() > 1 {
            let mut tests = vec![false; input.len()];
            for f in source
                .join_ons()
                .iter()
                .flatten()
                .chain(source.post_join_filter().iter())
            {
                for expr in &f.conjuncts {
                    collect_touched(expr, 0, &mut tests);
                }
            }
            if bodies
                .iter()
                .any(|&c| tests[c] && matches!(&input[c], ColType::Host(h) if h.entry.custom_key()))
            {
                return None;
            }
        }
        let bind = |c: usize, slot| {
            if Payload::carried(&input[c]).is_some() {
                BoundSlot::Payload(slot)
            } else {
                BoundSlot::Word(slot)
            }
        };
        let mut output = Self {
            types: Vec::new(),
            slots: Vec::new(),
            sources: Vec::new(),
            input_width: input.len(),
            expressions: Vec::new(),
            bodies,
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
                    bind(c, output.sources.len() - 1)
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
            let mut remaining = COLUMNS;
            for (p, ty) in source.projections.iter().zip(&source.column_types) {
                let RExpr::Column(c) = *p else {
                    let ResolvedType::Int(ty) = ty else {
                        return None;
                    };
                    let expr = exec_scan::IntegerProgram::computed(p, &input, env.params)?;
                    remaining = remaining.checked_sub(expr.slots())?;
                    let slot = output.sources.len();
                    output.sources.push(input.len() + output.expressions.len());
                    output.expressions.push(expr);
                    output.slots.push(Some(BoundSlot::Word(slot)));
                    output.types.push(ColType::Scalar(*ty));
                    continue;
                };
                let slot = output
                    .sources
                    .iter()
                    .position(|&x| x == c)
                    .unwrap_or_else(|| {
                        output.sources.push(c);
                        output.sources.len() - 1
                    });
                output.slots.push(Some(bind(c, slot)));
                output.types.push(input[c].clone());
            }
        }
        (output.sources.len() <= COLUMNS).then_some(output)
    }

    // The scan mask also contains columns used only to find a match.
    // Start at the actual consumer, before any computed projection has
    // replaced its operands with a synthetic slot.
    fn required_after_join(&self, plan: &SelectPlan) -> Vec<bool> {
        let mut live = vec![false; self.input_width];
        for &c in &self.sources {
            if c < live.len() {
                live[c] = true;
            }
        }
        if !self.expressions.is_empty() {
            for expr in &plan.projections {
                collect_touched(expr, 0, &mut live);
            }
        }
        if let Some(filter) = plan.post_join_filter() {
            for expr in &filter.conjuncts {
                collect_touched(expr, 0, &mut live);
            }
        }
        live
    }

    // Count a projected alias each time it occurs. Logical widths always
    // include the full row, even when a downstream reader elides a slot.
    fn payload(&self, src: &Source, m: &mut Meter) -> Result<Vec<i64>> {
        if self.bodies.is_empty() {
            return Ok(Vec::new());
        }
        let mut sizes = vec![0; self.types.len()];
        for (i, slot) in self.slots.iter().enumerate() {
            let Some(BoundSlot::Payload(s)) = slot else {
                continue;
            };
            let c = self.sources[*s];
            for start in (0..src.len()).step_by(INTEGER_BATCH) {
                m.poll()?;
                for row in start..src.len().min(start + INTEGER_BATCH) {
                    sizes[i] += src.span(c, row).map_or(0, Span::size);
                }
            }
        }
        Ok(sizes)
    }

    fn column<'a>(&self, projected: &'a Output, c: usize) -> Column<'a> {
        if c >= self.input_width {
            return Column::Dense(&projected.computed[c - self.input_width]);
        }
        let source = &projected.produced;
        if self.bodies.binary_search(&c).is_ok() {
            return Column::Body(source, c);
        }
        match source {
            Source::Multi(join) => Column::Dense(&join.input.cols[c]),
            Source::Pairs(src) => Column::Pairs(&src.pairs, c),
        }
    }
}

// An aggregate can borrow dense words and consult body spans directly.
// Only an ordered gather or an owning CTE block needs a copy.
#[derive(Clone, Copy)]
enum Column<'a> {
    Dense(&'a [Cell]),
    Pairs(&'a Matches, usize),
    Body(&'a Source, usize),
}

impl Column<'_> {
    fn copy(self, start: usize, out: &mut [Cell]) {
        let end = start + out.len();
        match self {
            Self::Dense(data) => out.copy_from_slice(&data[start..end]),
            Self::Body(source, c) => {
                // Empty bodies contribute Some(0), missing positions None.
                for (i, cell) in out.iter_mut().enumerate() {
                    *cell = source.span(c, start + i).map(Span::size);
                }
            }
            Self::Pairs(pairs, c) if c < pairs.split => {
                let col = &pairs.inputs[0].cols[c];
                for (x, &(i, _)) in out.iter_mut().zip(&pairs.positions[start..end]) {
                    *x = col.get(i).copied().flatten();
                }
            }
            Self::Pairs(pairs, c) => {
                let col = &pairs.inputs[1].cols[c - pairs.split];
                for (x, &(_, i)) in out.iter_mut().zip(&pairs.positions[start..end]) {
                    *x = col.get(i).copied().flatten();
                }
            }
        }
    }
}

fn record_input(
    db: &Engine,
    path: &'static str,
    rows: usize,
    projection: Option<&owned::ProjectionSample>,
) {
    let scanned = if let Some(sample) = projection {
        db.observe_path("project/typed", sample.counts.0 as i64, 0, -1);
        sample.counts.0
    } else {
        rows
    };
    db.observe_path(path, scanned as i64, 0, -1);
}

// Inline projections use the same writer as materialized CTEs. Transfer
// the admitted result to the join under its own touched mask. An owned
// reader keeps the CTE live and pays for its independent scan instead.
pub(super) fn blocks(
    plan: &SelectPlan,
    ri: usize,
    env: &EvalEnv,
    m: &mut Meter,
    budget: &mut Budget,
    prior: i64,
    mut data: Input,
) -> Result<Option<Input>> {
    let rel = &plan.rels[ri];
    let mask = &plan.rel_masks[ri];
    let derived;
    let buffer = if let Some(ci) = rel.cte
        && env.ctes.modes[ci] == CteMode::Materialize
    {
        env.ctes.buffers[ci]
    } else {
        let mut sample = Box::new(owned::ProjectionSample::default());
        let outer = rel.cte.map_or(env.outer, |i| env.ctes.outers[i]);
        let Some((result, cost)) = env.exec.project_blocks(
            rel.derived.as_ref().unwrap(),
            outer,
            env.params,
            env.ctes,
            false,
            Some(&mut sample),
        )?
        else {
            return Ok(None);
        };
        m.charge_nested(cost);
        m.release_query(result.bytes(&m.query));
        data.projection = Some(sample);
        derived = result;
        &derived
    };
    let CteBuffer::Integers(d) = buffer else {
        return Ok(None);
    };
    let Some(filter) = Tests::local(plan.pushed_local_filter(ri), &d.types, env.params) else {
        return Ok(None);
    };
    let mixed = d.mixed.as_ref();
    let mut bodies = Vec::new();
    let mut words = Vec::new();
    let mut size = d.len as i64 * d.row_bytes;
    for (c, ty) in d.types.iter().enumerate() {
        if !mask[c] {
            continue;
        }
        if let Some(role) = Payload::carried(ty) {
            let Some(columns) = mixed else {
                return Ok(None);
            };
            size += columns.payload_len(c).unwrap_or(0);
            bodies.push((c, role));
        } else {
            words.push(c);
        }
    }
    if !budget.phase_with(m, prior, &[size]) {
        return Ok(None);
    }
    for (b, block) in d.blocks.iter().enumerate() {
        let count = block[0].len();
        m.checkpoint()?;
        if data.projection.is_none() {
            m.charge(count as i64 * COSTS.cte_scan_row);
        }
        for &c in &words {
            data.cols[c].extend_from_slice(&block[c]);
        }
        if let Some(source) = mixed {
            for i in 0..count {
                for &(c, kind) in &bodies {
                    let span = block[c][i].map(|len| {
                        if let Payload::Validity { fixed } = kind {
                            return Span::Present(if fixed { 0 } else { len });
                        }
                        let bytes = source.body(c, b, i, len);
                        let work = match kind {
                            Payload::Text => std::str::from_utf8(bytes)
                                .expect("validated text")
                                .chars()
                                .count(),
                            _ => bytes.len(),
                        };
                        Span::Bytes {
                            bytes: Rc::from(bytes),
                            work: work as i64,
                        }
                    });
                    data.push_body(c, span);
                }
                data.n += 1;
            }
        } else {
            data.n += count;
        }
    }
    data.scanned = data.n;
    if !filter.0.is_empty() {
        let mut n = 0;
        for i in 0..data.n {
            m.checkpoint()?;
            if filter.passes(m, |c| (&data, c, i))? {
                data.retain_at(n, i);
                n += 1;
            }
        }
        data.truncate(n);
    }
    Ok(Some(data))
}

enum Source {
    Pairs(Produced),
    Multi(multi::Joined),
}
impl Source {
    fn position(&self, c: usize, row: usize) -> (&Input, usize, usize) {
        match self {
            Self::Multi(src) => (&src.input, c, row),
            Self::Pairs(src) => {
                let p = &src.pairs;
                let (i, j) = p.positions[row];
                if c < p.split {
                    (&p.inputs[0], c, i)
                } else {
                    (&p.inputs[1], c - p.split, j)
                }
            }
        }
    }

    fn span(&self, c: usize, row: usize) -> Option<&Span> {
        let (input, col, at) = self.position(c, row);
        input.body(col, at)
    }

    fn body(&self, c: usize, row: usize) -> Option<&[u8]> {
        Some(self.span(c, row)?.data().0)
    }

    fn len(&self) -> usize {
        match self {
            Self::Pairs(src) => src.pairs.positions.len(),
            Self::Multi(src) => src.input.n,
        }
    }
}

#[derive(Clone, Copy)]
pub(in crate::executor::pipeline) struct Window<'a> {
    source: &'a Source,
    columns: &'a [usize],
    start: usize,
}

impl Window<'_> {
    pub(in crate::executor::pipeline) fn present(self, slot: usize, row: usize) -> bool {
        self.source
            .span(self.columns[slot], self.start + row)
            .is_some()
    }

    pub(in crate::executor::pipeline) fn value(
        self,
        slot: usize,
        row: usize,
        ty: &ColType,
    ) -> Value {
        let body = match self.source.span(self.columns[slot], self.start + row) {
            None => return Value::Null,
            // Slots::bind proves only COUNT uses this validity column.
            // On an ordered suffix use the same internal non-NULL marker
            // as the scan reader's OperandRead::Nullness.
            Some(Span::Present(_)) => return Value::Bool(true),
            Some(Span::Bytes { bytes, .. }) => bytes,
        };
        match ty {
            ColType::Host(h) => crate::host_type::host_value_of(&h.entry, body.to_vec()),
            _ => Value::Text(String::from_utf8(body.to_vec()).expect("validated text span")),
        }
    }
}

struct Output {
    produced: Source,
    computed: Vec<Vec<Cell>>,
    project_cost: i64,
    joined_rows: usize,
    filter_cost: i64,
    held: i64,
    sizes: Vec<i64>,
}

impl Output {
    fn record(&self, plan: &SelectPlan, db: &Engine, profile: bool) {
        let src = match &self.produced {
            Source::Pairs(src) => src,
            Source::Multi(src) => {
                return src.record(plan, db, profile, self.filter_cost, self.project_cost);
            }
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
            let path = inputs[ri].path.unwrap_or("scan/column");
            record_input(
                db,
                path,
                inputs[ri].scanned,
                inputs[ri].projection.as_deref(),
            );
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
            let extra = self.project_cost;
            if !plan.is_agg {
                p.begin_frame();
            }
            for i in 0..plan.rels.len() {
                let ri = optimize::physical_rel_ordinal(plan, i);
                let input = &inputs[ri];
                if let Some(child) = &input.projection {
                    child.record(&plan.rels[ri], p);
                }
                let sample = p.record(select_actual_rel_node(&plan.rels[ri]), src.scans[ri]);
                if i == 1 && src.dynamic.is_some() {
                    // Dynamic columns keep only accepted pairs. The logical
                    // scan delivers every candidate before ON rejection.
                    sample.rows(input.scanned, input.scanned - input.rejected);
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

fn produce(
    plan: &SelectPlan,
    slots: &mut Slots,
    env: &EvalEnv,
    m: &mut Meter,
) -> Result<Option<Output>> {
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
        let Some(src) = multi::produce(plan, env, m, &mut b, slots)? else {
            return Ok(None);
        };
        let rows = src.joined_rows();
        let bytes = src.joined_bytes;
        (Source::Multi(src), bytes, rows)
    } else {
        let Some(mut src) = (if plan.rels.len() == 1 {
            probes::existence(plan, env, m, &mut b)?
        } else if plan.phys.hash_join.is_some() {
            hash_matches(plan, env, m, &mut b, &slots.bodies)?
        } else {
            probes::loops(plan, env, m, &mut b, slots)?
        }) else {
            return Ok(None);
        };
        let rows = if plan.rels.len() == 1 {
            src.pairs.inputs[0].n
        } else {
            src.pairs.positions.len()
        };
        src.pairs.filter(&src.filter, m)?;
        let bytes = src.joined;
        (Source::Pairs(src), bytes, rows)
    };
    let filter_cost = m.accrued;
    let n = src.len() as i64;
    let kept = match &src {
        Source::Multi(src) => src.input.bytes(),
        Source::Pairs(_) if joined_rows == src.len() => joined,
        Source::Pairs(p) => {
            let mut size = n * width(plan.rels.iter().map(|r| r.col_count).sum());
            let [left, right] = &p.pairs.inputs;
            if left.payload != 0 || right.payload != 0 {
                for batch in p.pairs.positions.chunks(INTEGER_BATCH) {
                    m.poll()?;
                    for &(i, j) in batch {
                        size += left.extra(i) + right.extra(j);
                    }
                }
            }
            size
        }
    };
    if bounded && !b.phase(m, &[joined, kept]) {
        return Ok(None);
    }
    let sizes = slots.payload(&src, m)?;
    let mut computed = Vec::new();
    let held = if plan.is_agg {
        kept
    } else {
        // The nested query's fully projected result overlaps its input.
        // A collector owns this output, outside the spillable spools.
        let projected = n * width(plan.projections.len()) + sizes.iter().sum::<i64>();
        if b.held < kept + projected {
            if !m.query.try_reserve(kept + projected - b.held) {
                return Ok(None);
            }
            b.held = kept + projected;
        }
        // Finish checked projections into their admitted output slots
        // before the first aggregate callback. A trap must reach the
        // ordered evaluator without replaying a callback.
        let unit =
            COSTS.row_produced + slots.expressions.iter().map(|expr| expr.bound).sum::<i64>();
        computed = slots
            .expressions
            .iter()
            .map(|_| Vec::with_capacity(n as usize))
            .collect();
        for start in (0..n as usize).step_by(INTEGER_BATCH) {
            m.checkpoint()?;
            let end = (start + INTEGER_BATCH).min(n as usize);
            for (expr, out) in slots.expressions.iter_mut().zip(&mut computed) {
                let Ok(values) = expr.project(end - start, |c, i| {
                    let (src, col, row) = src.position(c, start + i);
                    src.get(col, row)
                }) else {
                    return Ok(None);
                };
                out.extend_from_slice(values);
            }
            m.charge((end - start) as i64 * unit);
        }
        projected
    };
    m.release_query(b.held - held);
    Ok(Some(Output {
        produced: src,
        computed,
        project_cost: m.accrued - filter_cost,
        joined_rows,
        filter_cost,
        held,
        sizes,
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
        || plan.agg_specs.is_empty()
    {
        return Ok(None);
    }
    let Some(mut slots) = Slots::bind(source, env) else {
        return Ok(None);
    };
    // Preserve direct integer reductions and streaming grouped PK probes.
    // A plain COUNT of a payload needs this reader's validity lane.
    if source.is_agg
        && ((plan.phys.hash_join.is_some()
            && plan.group_keys.is_empty()
            && plan.having.is_none()
            && bare_reduction(plan)
            && slots.bodies.is_empty()
            && env.exec.blocking_spill_eligible(plan))
            || env.exec.streams_grouped_join(plan))
    {
        return Ok(None);
    }
    let Some(mut reader) = chain::Joined::bind(plan, &slots.types, env, meter) else {
        return Ok(None);
    };
    let mark = meter.mark();
    let mut nested = (!source.is_agg).then(|| env.exec.session.new_meter());
    // A derived body owns its existence state through its final projection.
    let _sets = (!source.is_agg).then(|| existence::ExecutionSets(source));
    let attempt = produce(source, &mut slots, env, nested.as_mut().unwrap_or(meter))?;
    let Some(mut out) = attempt else {
        source.release_existence_sets();
        meter.rewind(mark);
        return Ok(None);
    };
    if nested.is_some() {
        source.release_existence_sets();
        // The complete projection was admitted above. Rebase a derived
        // relation under its consumer's touched mask (memory.md §5.2).
        for (size, &used) in out.sizes.iter_mut().zip(&plan.rel_masks[0]) {
            if !used {
                meter.release_query(*size);
                out.held -= *size;
                *size = 0;
            }
        }
    }
    let n = out.produced.len();
    if !reader.admit(n, out.held, &out.sizes, meter) {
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
    let inputs: Vec<_> = slots
        .sources
        .iter()
        .map(|&c| slots.column(&out, c))
        .collect();
    let gathers = inputs
        .iter()
        .filter(|c| matches!(c, Column::Pairs(..)))
        .count();
    let mut values = vec![None; gathers * INTEGER_BATCH];
    let rows: [u8; INTEGER_BATCH] = std::array::from_fn(|i| i as u8);
    reader.start(meter)?;
    for start in (0..n).step_by(INTEGER_BATCH) {
        let len = (n - start).min(INTEGER_BATCH);
        meter.checkpoint()?;
        let mut columns = [&[][..]; COLUMNS];
        let mut scratch = values.chunks_exact_mut(INTEGER_BATCH);
        for (column, &input) in columns.iter_mut().zip(&inputs) {
            *column = match input {
                Column::Body(..) => continue,
                Column::Dense(data) => &data[start..start + len],
                Column::Pairs(..) => {
                    let cells = &mut scratch.next().unwrap()[..len];
                    input.copy(start, cells);
                    cells
                }
            };
        }
        let input = BoundColumns {
            payload: Some(&PayloadSource::Joined(Window {
                source: &out.produced,
                columns: &slots.sources,
                start,
            })),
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
    if plan.is_agg {
        return Ok(None);
    }
    let Some(mut slots) = Slots::bind(plan, env) else {
        return Ok(None);
    };
    let mut m = env.exec.session.new_meter();
    let mark = m.mark();
    let _sets = existence::ExecutionSets(plan);
    let Some(out) = produce(plan, &mut slots, env, &mut m)? else {
        plan.release_existence_sets();
        m.rewind(mark);
        return Ok(None);
    };
    let n = out.produced.len();
    let aliases: Rc<[usize]> = slots
        .slots
        .iter()
        .map(|s| match s {
            Some(BoundSlot::Word(c) | BoundSlot::Payload(c)) => *c,
            _ => unreachable!(),
        })
        .collect();
    let mut mixed = chain::Mixed::joined(&slots.types, &aliases, out.sizes.iter().sum());
    let mut blocks = Vec::with_capacity(n.div_ceil(INTEGER_BATCH));
    for start in (0..n).step_by(INTEGER_BATCH) {
        let len = (n - start).min(INTEGER_BATCH);
        m.poll()?;
        let mut columns = vec![None; slots.sources.len() * INTEGER_BATCH];
        for (&c, dst) in slots
            .sources
            .iter()
            .zip(columns.chunks_exact_mut(INTEGER_BATCH))
        {
            slots.column(&out, c).copy(start, &mut dst[..len]);
        }
        if let Some(data) = &mut mixed {
            data.append_joined(start, len, |slot, row| {
                out.produced.body(slots.sources[slot], row)
            });
        }
        blocks.push(owned::Block::Packed {
            aliases: aliases.clone(),
            columns,
            len,
        });
    }
    out.record(plan, env.exec, visible);
    env.exec.observe_path("join/typed", n as i64, 0, -1);
    let data = owned::IntegerBlocks {
        mixed,
        blocks,
        len: n,
        row_bytes: width(slots.types.len()),
        types: slots.types,
    };
    Ok(Some((CteBuffer::Integers(Rc::new(data)), m.accrued)))
}
