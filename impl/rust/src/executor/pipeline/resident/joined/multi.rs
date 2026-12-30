//! Physical join prefixes over bound columns. Staged steps keep only
//! touched columns in logical slots. A fully indexed chain keeps one
//! active position per relation and copies columns only at its leaves.
use super::*;
use probes::Lookup;

#[derive(Default)]
struct Scan {
    cost: i64,
    visited: usize,
    rows: usize,
    dynamic: Option<&'static str>,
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
        let extra = if plan.is_agg {
            0
        } else {
            n as i64 * COSTS.row_produced
        };
        let mut cost = self.start;
        for depth in 0..plan.rels.len() {
            let ri = optimize::physical_rel_ordinal(plan, depth);
            let scan = &self.scans[ri];
            let indexed = scan.dynamic.is_some();
            db.observe_path(
                scan.dynamic.unwrap_or("scan/column"),
                scan.visited as i64,
                0,
                -1,
            );
            cost += scan.cost;
            if let Some(p) = &mut p {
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
    tests: Vec<&'a FilterChain<'a>>,
    keys: Vec<(usize, usize, ScalarType)>,
    lookup: Option<Lookup<'a>>,
}

impl Edge<'_> {
    fn passes(&self, m: &mut Meter, at: impl Fn(usize) -> Cell + Copy) -> Result<bool> {
        m.join_pair(self.lookup.is_none() && self.keys.is_empty())?;
        for test in &self.tests {
            if !passes(&test.conjuncts, m, at)? {
                return Ok(false);
            }
        }
        Ok(true)
    }

    // Reuse a frame for all build or probe positions. Charge every key
    // component, even when an earlier NULL already rules out a match.
    fn hash(
        &self,
        input: &Input,
        i: usize,
        build: bool,
        frame: &mut Vec<u8>,
        m: &mut Meter,
    ) -> Result<Option<u64>> {
        let unit = if build {
            COSTS.hash_build
        } else {
            COSTS.hash_probe
        };
        frame.clear();
        let mut valid = true;
        for &(l, r, ty) in &self.keys {
            m.checkpoint()?;
            let Some(x) = input.get(if build { r } else { l }, i) else {
                m.charge(unit);
                valid = false;
                continue;
            };
            let len = ty.width_bytes();
            m.charge(unit * hash_join_work(len as i64));
            frame.extend_from_slice(&(len as u32).to_be_bytes());
            crate::encoding::append_int(frame, ty, x);
        }
        Ok(valid.then(|| hash_join_fnv1a(frame)))
    }
}

fn empty(width: usize) -> Input {
    Input {
        cols: vec![vec![]; width],
        ..Input::default()
    }
}

// Bind each demanded slot once as its relation enters the prefix. A
// word copy never visits the reference-counted body columns.
#[derive(Default)]
struct Projection {
    words: Vec<usize>,
    bodies: Vec<usize>,
}

impl Projection {
    fn include(&mut self, plan: &SelectPlan, ri: usize, bodies: &[usize]) {
        for (i, &used) in plan.rel_masks[ri].iter().enumerate() {
            if used {
                let c = plan.rels[ri].offset + i;
                if bodies.binary_search(&c).is_ok() {
                    self.bodies.push(c);
                } else {
                    self.words.push(c);
                }
            }
        }
    }
}

pub(super) fn produce(
    plan: &SelectPlan,
    env: &EvalEnv,
    m: &mut Meter,
    b: &mut Budget,
    bodies: &[usize],
) -> Result<Option<Joined>> {
    let n = plan.rels.len();
    let physical = plan.phys.relation_order.len() == n && plan.phys.join_steps.len() == n - 1;
    let ons = plan.join_ons();
    let filter = plan.post_join_filter();
    if plan
        .joins
        .iter()
        .any(|j| matches!(j.kind, JoinKind::Full | JoinKind::Right))
        || ons
            .iter()
            .flatten()
            .chain(&filter)
            .any(|f| !f.conjuncts.iter().all(|e| comparison(e)))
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
    for depth in 1..n {
        let inner = optimize::physical_rel_ordinal(plan, depth);
        let pos = depth - 1;
        let (indices, hash) = if physical {
            let step = &plan.phys.join_steps[pos];
            (step.on_indices.as_slice(), step.hash_join.as_ref())
        } else {
            (std::slice::from_ref(&pos), None)
        };
        let mut keys = Vec::new();
        if let Some(hash) = hash {
            for k in &hash.keys {
                let ty = match &k.ty {
                    Type::Scalar(t) if t.is_integer() => *t,
                    Type::Host(h) if h.layout.is_int() => h.layout.carrier(),
                    _ => return Ok(None),
                };
                keys.push((k.left, k.right - plan.rels[inner].offset, ty));
            }
        }
        let lookup = Lookup::bind(plan, inner, env.exec, covers[inner].as_ref());
        if lookup.is_none() && plan.phys.rel_inl_bounds[inner].is_some() {
            return Ok(None);
        }
        joined.scans[inner].dynamic = lookup.as_ref().map(Lookup::path);
        edges.push(Edge {
            inner,
            keys,
            lookup,
            tests: indices.iter().filter_map(|&i| ons[i].as_ref()).collect(),
            keep_left: indices
                .iter()
                .any(|&i| matches!(plan.joins[i].kind, JoinKind::Left)),
        });
    }
    let mut sources = Vec::with_capacity(n);
    let mut total = 0;
    for (ri, scan) in joined.scans.iter_mut().enumerate() {
        if scan.dynamic.is_some() {
            sources.push(empty(plan.rels[ri].col_count));
            continue;
        }
        let start = m.accrued;
        let Some(input) = read(plan, ri, env, m, b, total, None)? else {
            return Ok(None);
        };
        scan.visited = input.scanned;
        scan.rows = input.n;
        scan.cost = m.accrued - start;
        total += input.bytes();
        sources.push(input);
    }
    let driver = optimize::physical_rel_ordinal(plan, 0);
    if b.bounded && plan.indexed_join_chain() {
        if !joined.depth_first(plan, &mut edges, &mut sources, total, b, m, bodies)? {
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
        let mut active = Projection::default();
        active.include(plan, driver, bodies);
        for (pos, edge) in edges.iter_mut().enumerate() {
            let ri = edge.inner;
            let rel = &plan.rels[ri];
            let right = &mut sources[ri];
            active.include(plan, ri, bodies);
            let row = if full {
                width(joined.input.cols.len())
            } else {
                width(rel.offset + rel.col_count)
            };
            let start = m.accrued;
            let step = &mut joined.steps[pos];
            step.probes = joined.input.n;
            step.hash = !edge.keys.is_empty();
            let scan = &mut joined.scans[ri];
            let stage = Stage {
                active: &active,
                offset: rel.offset,
                row,
                prior: total + bytes,
            };
            let Some(next) = extend(edge, &joined.input, right, stage, scan, b, m)? else {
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
    if let Some(f) = filter {
        let input = &mut joined.input;
        let mut kept = 0;
        for i in 0..input.n {
            m.poll()?;
            if passes(&f.conjuncts, m, |c| input.get(c, i))? {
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
struct Stage<'a> {
    active: &'a Projection,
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
        active,
        offset,
        row,
        mut prior,
    } = stage;
    let mut next = empty(left.cols.len());
    let mut table: HashMap<u64, Vec<usize>> = HashMap::new();
    let mut frame = Vec::new();
    let inner_width = width(right.cols.len());
    let range = offset..(offset + right.cols.len());
    if !edge.keys.is_empty() {
        let mut bytes = 0;
        for j in 0..right.n {
            if let Some(hash) = edge.hash(right, j, true, &mut frame, m)? {
                bytes += if b.bounded {
                    MEMORY_ENTRY
                        + 2 * MEMORY_VALUE
                        + inner_width
                        + frame.len() as i64
                        + right.extra(j)
                } else {
                    MEMORY_ENTRY + edge.keys.len() as i64 * MEMORY_VALUE
                };
                if !b.phase_with(m, prior, &[bytes]) {
                    return Ok(None);
                }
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
            if !lookup.append(
                left.get(lookup.key, i),
                right,
                m,
                b,
                prior + row * next.n as i64 + next.payload,
            )? {
                return Ok(None);
            }
            scan.cost += m.accrued - start;
            scan.rows += right.n;
            scan.visited += right.n;
            candidates = right.bytes();
        } else if !edge.keys.is_empty() {
            bucket.clear();
            if let Some(hash) = edge.hash(left, i, false, &mut frame, m)?
                && let Some(hits) = table.get(&hash)
            {
                for &j in hits {
                    m.checkpoint()?;
                    m.charge(COSTS.hash_probe * hash_join_work(frame.len() as i64));
                    if edge
                        .keys
                        .iter()
                        .all(|&(l, r, _)| left.get(l, i) == right.get(r, j))
                    {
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
            let mut bytes = (next.n + 1) as i64 * row;
            if !active.bodies.is_empty() {
                bytes += next.payload + left.extra(i) + right.extra(j);
            }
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
            next.n += 1;
            true
        };
        // A loop consumes a contiguous range. A hash probe instead
        // consumes the verified positions, in their original order.
        let contiguous = if edge.keys.is_empty() { right.n } else { 0 };
        for j in (0..contiguous).chain(bucket.iter().copied()) {
            if edge.passes(m, |c| at(c, j))? && !append(j, m, &mut next) {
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
        bodies: &[usize],
    ) -> Result<bool> {
        let order = &plan.phys.relation_order;
        let mut slot = vec![];
        let mut used = Projection::default();
        for (ri, mask) in plan.rel_masks.iter().enumerate() {
            used.include(plan, ri, bodies);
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
                inputs[r].get(i, pos[r])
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
                let mut size = self.input.bytes() + row;
                if !used.bodies.is_empty() {
                    size += inputs
                        .iter()
                        .zip(&pos)
                        .map(|(r, &i)| r.extra(i))
                        .sum::<i64>();
                }
                if !b.phase_with(m, live, &[size]) {
                    return Ok(false);
                }
                for &c in &used.words {
                    self.input.cols[c].push(at(c));
                }
                for &c in &used.bodies {
                    let (r, i) = slot[c];
                    self.input.copy_body(c, &inputs[r], i, pos[r]);
                }
                self.input.n += 1;
                pos[ri] += 1;
                continue;
            }
            self.steps[depth].probes += 1;
            let edge = &mut edges[depth];
            let lookup = edge.lookup.as_mut().unwrap();
            m.checkpoint()?;
            let x = at(lookup.key);
            let input = &mut inputs[edge.inner];
            let start = m.accrued;
            if !lookup.append(x, input, m, b, live + self.input.bytes())? {
                return Ok(false);
            }
            let scan = &mut self.scans[edge.inner];
            scan.cost += m.accrued - start;
            scan.visited += input.n;
            scan.rows += input.n;
            live += input.bytes();
            pos[edge.inner] = 0;
            depth += 1;
        }
    }
}
