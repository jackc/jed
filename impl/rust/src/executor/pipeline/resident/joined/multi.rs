//! Physical join prefixes over bound columns. Staged steps keep only
//! columns needed after the step. A fully indexed chain keeps one
//! active position per relation and copies columns only at its leaves.
use super::*;
use probes::Lookup;

#[derive(Default)]
struct Scan {
    cost: i64,
    visited: usize,
    rows: usize,
    dynamic: Option<&'static str>,
    path: Option<&'static str>,
    projection: Option<Box<owned::ProjectionSample>>,
}

#[derive(Default)]
struct Step {
    hash: bool,
    probes: usize,
    matches: usize,
    work: i64,
}

pub(super) struct Joined {
    pub(super) input: Input,
    pub(super) joined_bytes: i64,
    scans: Vec<Scan>,
    steps: Vec<Step>,
    start: i64,
}

impl Joined {
    pub(super) fn joined_rows(&self) -> usize {
        self.steps.last().unwrap().matches
    }

    // Defer publication until the consumer has admitted the complete
    // input. Accumulate inclusive physical prefixes even for interleaved
    // index lookups, recording self-join scans in physical order.
    pub(super) fn record(
        &self,
        plan: &SelectPlan,
        db: &Engine,
        profile_enabled: bool,
        filter_cost: i64,
        extra: i64,
    ) {
        let n = self.input.n;
        let filtered = plan.has_post_join_filter();
        let mut profile = db.explain_actual.borrow_mut();
        let mut p = profile.as_mut().filter(|_| profile_enabled);
        if !plan.is_agg {
            db.observe_path("project/typed", n as i64, 0, -1);
            if let Some(p) = &mut p {
                p.begin_frame();
            }
        }
        let mut cost = self.start;
        for depth in 0..plan.rels.len() {
            let ri = optimize::physical_rel_ordinal(plan, depth);
            let scan = &self.scans[ri];
            let indexed = scan.dynamic.is_some();
            record_input(
                db,
                scan.dynamic.or(scan.path).unwrap_or("scan/column"),
                scan.visited,
                scan.projection.as_deref(),
            );
            cost += scan.cost;
            if let Some(p) = &mut p {
                if let Some(child) = &scan.projection {
                    child.record(&plan.rels[ri], p);
                }
                let s = p.record(select_actual_rel_node(&plan.rels[ri]), scan.cost);
                s.rows(scan.visited, scan.rows);
                if indexed {
                    s.loops = self.steps[depth - 1].probes as i64;
                }
            }
            if depth == 0 {
                continue;
            }
            let step = &self.steps[depth - 1];
            db.observe_join(step.hash, indexed, step.probes);
            // The common aggregate or CTE writer owns the final handoff.
            let last = depth == self.steps.len();
            if !last {
                db.observe_path("join/typed", step.matches as i64, 0, -1);
            }
            cost += step.work;
            if let Some(p) = &mut p {
                let node = if step.hash {
                    "Hash Join"
                } else {
                    "Nested Loop"
                };
                let total = if last && !filtered {
                    cost + extra
                } else {
                    cost
                };
                p.record_parent(node.into(), total).emitted(step.matches);
            }
        }
        if filtered {
            db.observe_path("filter/typed", self.joined_rows() as i64, 0, 0);
            if let Some(p) = &mut p {
                p.record_parent("Filter".into(), filter_cost + extra)
                    .rows(self.joined_rows(), n);
            }
        }
        if !plan.is_agg
            && let Some(p) = p
        {
            p.end_frame();
        }
    }
}

struct Edge<'a> {
    inner: usize,
    keep_left: bool,
    tests: Tests,
    keys: Option<HashColumns<'a>>,
    lookup: Option<Lookup<'a>>,
    output: Projection,
}

impl Edge<'_> {
    fn passes<'a>(
        &self,
        m: &mut Meter,
        at: impl Fn(usize) -> (&'a Input, usize, usize),
    ) -> Result<bool> {
        m.join_pair(self.lookup.is_none() && self.keys.is_none())?;
        self.tests.passes(m, at)
    }
}

fn empty(width: usize) -> Input {
    Input {
        cols: vec![vec![]; width],
        ..Input::default()
    }
}

impl Input {
    // Each surviving body column receives one entry for every match,
    // including NULL extensions. Charge the whole row in finish_match.
    fn copy_body(&mut self, c: usize, src: &Self, from: usize, i: usize) {
        if self.bodies.is_empty() {
            self.bodies.resize_with(self.cols.len(), Vec::new);
        }
        self.bodies[c].push(src.body(from, i).cloned());
    }
}

// Distinguish demand for the actual value from the logical payload of
// the row. Even a prefix with no live columns can carry variable bytes.
#[derive(Default)]
struct Projection {
    words: Vec<usize>,
    bodies: Vec<usize>,
    sized: bool,
}

impl Projection {
    fn prefix(plan: &SelectPlan, depth: usize, live: &[bool], bodies: &[usize]) -> Self {
        let mut output = Self::default();
        for pos in 0..=depth {
            let ri = optimize::physical_rel_ordinal(plan, pos);
            for (i, &used) in plan.rel_masks[ri].iter().enumerate() {
                if !used {
                    continue;
                }
                let c = plan.rels[ri].offset + i;
                if bodies.binary_search(&c).is_ok() {
                    output.sized = true;
                    if live[c] {
                        output.bodies.push(c);
                    }
                } else if live[c] {
                    output.words.push(c);
                }
            }
        }
        output
    }

    fn finish_match(&self, out: &mut Input, extra: i64) {
        if self.sized {
            out.sizes.push(extra);
            out.payload += extra;
        }
        out.n += 1;
    }
}

pub(super) fn produce(
    plan: &SelectPlan,
    env: &EvalEnv,
    m: &mut Meter,
    b: &mut Budget,
    slots: &Slots,
) -> Result<Option<Joined>> {
    let n = plan.rels.len();
    let bodies = &slots.bodies;
    let streamed = b.bounded && plan.indexed_join_chain();
    let physical = plan.phys.relation_order.len() == n && plan.phys.join_steps.len() == n - 1;
    let ons = plan.join_ons();
    let Some(filter) = Tests::bind(plan.post_join_filter().iter(), bodies, env.params) else {
        return Ok(None);
    };
    if plan
        .joins
        .iter()
        .any(|j| matches!(j.kind, JoinKind::Full | JoinKind::Right))
    {
        return Ok(None);
    }
    let covers: Vec<_> = (0..n).map(|ri| probes::cover(plan, ri, env.exec)).collect();
    let mut edges = Vec::with_capacity(n - 1);
    let mut joined = Joined {
        start: m.accrued,
        joined_bytes: 0,
        steps: (1..n).map(|_| Step::default()).collect(),
        scans: (0..n).map(|_| Scan::default()).collect(),
        input: empty(plan.rels.iter().map(|r| r.col_count).sum()),
    };
    // Walk physical edges backwards. The current ON, hash and seek
    // operands are needed by its input, not necessarily by its output.
    let mut live = slots.required_after_join(plan);
    for depth in (1..n).rev() {
        let inner = optimize::physical_rel_ordinal(plan, depth);
        let pos = depth - 1;
        let (indices, hash) = if physical {
            let step = &plan.phys.join_steps[pos];
            (step.on_indices.as_slice(), step.hash_join.as_ref())
        } else {
            (std::slice::from_ref(&pos), None)
        };
        let keys = if let Some(hash) = hash {
            let Some(keys) = HashColumns::bind(&hash.keys, 0, plan.rels[inner].offset, true) else {
                return Ok(None);
            };
            Some(keys)
        } else {
            None
        };
        let lookup = Lookup::bind(plan, inner, env, covers[inner].as_ref());
        if lookup.is_none() && plan.phys.rel_inl_bounds[inner].is_some() {
            return Ok(None);
        }
        joined.scans[inner].dynamic = lookup.as_ref().map(Lookup::path);
        let Some(tests) = Tests::bind(
            indices.iter().filter_map(|&i| ons[i].as_ref()),
            bodies,
            env.params,
        ) else {
            return Ok(None);
        };
        let output = if streamed && depth < n - 1 {
            Projection::default()
        } else {
            Projection::prefix(plan, depth, &live, bodies)
        };
        if !streamed && depth > 1 {
            for on in indices.iter().filter_map(|&i| ons[i].as_ref()) {
                for expr in &on.conjuncts {
                    collect_touched(expr, 0, &mut live);
                }
            }
            if let Some(hash) = hash {
                for key in &hash.keys {
                    live[key.left] = true;
                }
            }
            if let Some(lookup) = &lookup {
                lookup.require_keys(&mut live);
            }
        }
        edges.push(Edge {
            inner,
            keys,
            lookup,
            tests,
            output,
            keep_left: indices
                .iter()
                .any(|&i| matches!(plan.joins[i].kind, JoinKind::Left)),
        });
    }
    edges.reverse();
    let mut sources = Vec::with_capacity(n);
    let mut total = 0;
    for (ri, scan) in joined.scans.iter_mut().enumerate() {
        if scan.dynamic.is_some() {
            sources.push(empty(plan.rels[ri].col_count));
            continue;
        }
        let start = m.accrued;
        let Some(mut input) = read(plan, ri, env, m, b, total, None)? else {
            return Ok(None);
        };
        scan.projection = input.projection.take();
        scan.path = input.path;
        scan.visited = input.scanned;
        scan.rows = input.n;
        scan.cost = m.accrued - start;
        total += input.bytes();
        sources.push(input);
    }
    let driver = optimize::physical_rel_ordinal(plan, 0);
    if streamed {
        if !joined.depth_first(plan, &mut edges, &mut sources, total, b, m)? {
            return Ok(None);
        }
    } else {
        // In-memory costed joins retain all input buffers. Spillable
        // and authored loops release each input as it is consumed.
        let full = b.bounded || physical;
        let data = std::mem::take(&mut sources[driver]);
        joined.input.n = data.n;
        joined.input.payload = data.payload;
        let offset = plan.rels[driver].offset;
        let mut bytes = data.bytes();
        if full {
            bytes = joined.input.bytes();
            if !b.phase_with(m, total, &[bytes]) {
                return Ok(None);
            }
        }
        if b.bounded || !physical {
            total -= data.bytes();
        }
        for (c, col) in data.cols.into_iter().enumerate() {
            joined.input.cols[offset + c] = col;
        }
        joined.input.sizes = data.sizes;
        if !data.bodies.is_empty() {
            joined
                .input
                .bodies
                .resize_with(joined.input.cols.len(), Vec::new);
            for (c, body) in data.bodies.into_iter().enumerate() {
                joined.input.bodies[offset + c] = body;
            }
        }
        // Drop each step's retained hash frames with its source spool.
        for (pos, mut edge) in edges.into_iter().enumerate() {
            let ri = edge.inner;
            let rel = &plan.rels[ri];
            let right = &mut sources[ri];
            let row = if full {
                width(joined.input.cols.len())
            } else {
                width(rel.offset + rel.col_count)
            };
            let start = m.accrued;
            let step = &mut joined.steps[pos];
            step.probes = joined.input.n;
            step.hash = edge.keys.is_some();
            let scan = &mut joined.scans[ri];
            let stage = Stage {
                offset: rel.offset,
                row,
                prior: total + bytes,
            };
            let Some(next) = extend(&mut edge, &joined.input, right, stage, scan, b, m)? else {
                return Ok(None);
            };
            step.matches = next.n;
            step.work = m.accrued - start - if edge.lookup.is_some() { scan.cost } else { 0 };
            bytes = row * next.n as i64 + next.payload;
            joined.input = next;
            if b.bounded && edge.lookup.is_none() {
                total -= right.bytes();
            }
            *right = Input::default();
        }
    }
    joined.joined_bytes = joined.input.bytes();
    if !filter.0.is_empty() {
        let input = &mut joined.input;
        let mut kept = 0;
        for i in 0..input.n {
            m.poll()?;
            if filter.passes(m, |c| (&*input, c, i))? {
                input.retain_at(kept, i);
                kept += 1;
            }
        }
        input.truncate(kept);
    }
    Ok(Some(joined))
}

// Logical layout and existing reservations while one prefix is built.
// Only active columns need storage. Every logical slot contributes
// to the width, including slots reserved for later physical inputs.
struct Stage {
    offset: usize,
    row: i64,
    prior: i64,
}

fn extend(
    edge: &mut Edge,
    left: &Input,
    right: &mut Input,
    stage: Stage,
    scan: &mut Scan,
    b: &mut Budget,
    m: &mut Meter,
) -> Result<Option<Input>> {
    let Stage {
        offset,
        row,
        mut prior,
    } = stage;
    let mut next = empty(left.cols.len());
    let mut table: HashMap<u64, Vec<usize>> = HashMap::new();
    let mut frame = Vec::new();
    let inner_width = width(right.cols.len());
    let range = offset..(offset + right.cols.len());
    if let Some(keys) = &mut edge.keys {
        let mut bytes = 0;
        for j in 0..right.n {
            if let Some(hash) = keys.hash(right, j, true, &mut frame, m)? {
                bytes += keys.entry_bytes(right, j, &frame, b.bounded);
                if !b.phase_with(m, prior, &[bytes]) {
                    return Ok(None);
                }
                keys.retain(j, &mut frame);
                table.entry(hash).or_default().push(j);
            }
        }
        if b.bounded {
            prior -= right.bytes();
        }
        prior += bytes;
    }
    let mut bucket = Vec::new();
    for i in 0..left.n {
        m.checkpoint()?;
        let mut candidates = 0;
        if let Some(lookup) = &mut edge.lookup {
            right.truncate(0);
            let start = m.accrued;
            let key = if lookup.agrees(|c| left.key(c, i)) {
                left.key(lookup.key, i)
            } else {
                ColumnKey::Null
            };
            if !lookup.append(key, right, m, b, prior + row * next.n as i64 + next.payload)? {
                return Ok(None);
            }
            scan.cost += m.accrued - start;
            scan.rows += right.n;
            scan.visited = right.scanned;
            candidates = right.bytes();
        } else if let Some(keys) = &mut edge.keys {
            bucket.clear();
            if let Some(hash) = keys.hash(left, i, false, &mut frame, m)?
                && let Some(hits) = table.get(&hash)
            {
                for &j in hits {
                    keys.charge_candidate(&frame, j, m)?;
                    if keys.equal(&frame, left, i, right, j) {
                        if b.bounded {
                            candidates += inner_width + right.extra(j);
                            if !b.phase_with(
                                m,
                                prior + row * next.n as i64 + next.payload,
                                &[candidates],
                            ) {
                                return Ok(None);
                            }
                        }
                        bucket.push(j);
                    }
                }
            }
        }
        let start = next.n;
        let at = |c: usize, j: usize| {
            if range.contains(&c) {
                right.get(c - offset, j)
            } else {
                left.get(c, i)
            }
        };
        let mut append = |j: usize, m: &Meter, next: &mut Input| {
            let active = &edge.output;
            let extra = if active.sized {
                left.extra(i) + right.extra(j)
            } else {
                0
            };
            let bytes = (next.n + 1) as i64 * row + next.payload + extra;
            if !b.phase_with(m, prior + candidates, &[bytes]) {
                return false;
            }
            for &c in &active.words {
                next.cols[c].push(at(c, j));
            }
            for &c in &active.bodies {
                if range.contains(&c) {
                    next.copy_body(c, right, c - offset, j);
                } else {
                    next.copy_body(c, left, c, i);
                }
            }
            active.finish_match(next, extra);
            true
        };
        // A loop consumes a contiguous range. A hash probe instead
        // consumes the verified positions, in their original order.
        let contiguous = if edge.keys.is_none() { right.n } else { 0 };
        for j in (0..contiguous).chain(bucket.iter().copied()) {
            if edge.passes(m, |c| {
                if range.contains(&c) {
                    (&*right, c - offset, j)
                } else {
                    (left, c, i)
                }
            })? && !append(j, m, &mut next)
            {
                return Ok(None);
            }
        }
        if edge.keep_left && next.n == start && !append(usize::MAX, m, &mut next) {
            return Ok(None);
        }
    }
    Ok(Some(next))
}

impl Joined {
    // No prefix spools. At each depth the parent owns its current
    // position until this probe exhausts its candidate columns.
    fn depth_first(
        &mut self,
        plan: &SelectPlan,
        edges: &mut [Edge],
        inputs: &mut [Input],
        mut live: i64,
        b: &mut Budget,
        m: &mut Meter,
    ) -> Result<bool> {
        let order = &plan.phys.relation_order;
        let mut slot = vec![];
        for (ri, mask) in plan.rel_masks.iter().enumerate() {
            for c in 0..mask.len() {
                slot.push((ri, c));
            }
        }
        let mut pos = vec![0; inputs.len()];
        let mut depth = 0;
        let row = width(slot.len());
        loop {
            let ri = order[depth];
            if pos[ri] == inputs[ri].n {
                if depth == 0 {
                    return Ok(true);
                }
                live -= inputs[ri].bytes();
                inputs[ri].truncate(0);
                depth -= 1;
                pos[order[depth]] += 1;
                continue;
            }
            let at = |c: usize| {
                let (r, i) = slot[c];
                (&inputs[r], i, pos[r])
            };
            if depth > 0 {
                let step = &mut self.steps[depth - 1];
                let start = m.accrued;
                let keep = edges[depth - 1].passes(m, at)?;
                step.work += m.accrued - start;
                if !keep {
                    pos[ri] += 1;
                    continue;
                }
                step.matches += 1;
            }
            if depth == edges.len() {
                let used = &edges.last().unwrap().output;
                let extra = if used.sized {
                    inputs
                        .iter()
                        .zip(&pos)
                        .map(|(r, &i)| r.extra(i))
                        .sum::<i64>()
                } else {
                    0
                };
                let size = self.input.bytes() + row + extra;
                if !b.phase_with(m, live, &[size]) {
                    return Ok(false);
                }
                for &c in &used.words {
                    let (r, i) = slot[c];
                    self.input.cols[c].push(inputs[r].get(i, pos[r]));
                }
                for &c in &used.bodies {
                    let (r, i) = slot[c];
                    self.input.copy_body(c, &inputs[r], i, pos[r]);
                }
                used.finish_match(&mut self.input, extra);
                pos[ri] += 1;
                continue;
            }
            self.steps[depth].probes += 1;
            let edge = &mut edges[depth];
            let lookup = edge.lookup.as_mut().unwrap();
            m.checkpoint()?;
            let agreed = lookup.agrees(|c| {
                let (input, column, row) = at(c);
                input.key(column, row)
            });
            let (r, c) = slot[lookup.key];
            let [source, input] = inputs.get_disjoint_mut([r, edge.inner]).unwrap();
            let x = if agreed {
                source.key(c, pos[r])
            } else {
                ColumnKey::Null
            };
            let start = m.accrued;
            if !lookup.append(x, input, m, b, live + self.input.bytes())? {
                return Ok(false);
            }
            let scan = &mut self.scans[edge.inner];
            scan.cost += m.accrued - start;
            scan.visited = input.scanned;
            scan.rows += input.n;
            live += input.bytes();
            pos[edge.inner] = 0;
            depth += 1;
        }
    }
}
