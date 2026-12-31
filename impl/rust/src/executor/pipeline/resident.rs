// Resident column relations. Track each logical spool separately against
// work_mem and reserve their overlapping high water against the query.
// A failed attempt drops all positions and replays in the spill executor.
use super::*;
use crate::costs::{MEMORY_ENTRY, MEMORY_ROW, MEMORY_VALUE};
use crate::layout_gen::LayoutClass;
use crate::spill_buffer::SpoolReader;
use std::collections::{HashMap, HashSet};
use std::rc::Rc;

mod joined;
pub(super) use joined::Window;
pub(in crate::executor) use joined::{aggregate_join, project_join};

struct Budget {
    work: i64,
    held: i64,
    bounded: bool,
    typed: bool,
}
impl Budget {
    fn phase(&mut self, m: &Meter, parts: &[i64]) -> bool {
        self.phase_with(m, 0, parts)
    }
    // The previously admitted spools are individually within work_mem.
    // Only the query account limits their combined size.
    fn phase_with(&mut self, m: &Meter, prior: i64, parts: &[i64]) -> bool {
        if parts.iter().any(|&n| n > self.work) {
            return false;
        }
        let size = prior + parts.iter().sum::<i64>();
        if size <= self.held {
            return true;
        }
        if !m.query.try_reserve(size - self.held) {
            return false;
        }
        self.held = size;
        true
    }
    fn emit(
        self,
        m: &mut Meter,
        bytes: i64,
        plan: &SelectPlan,
        n: usize,
        make: impl Fn(usize) -> Row + 'static,
    ) -> Result<Option<Emitter>> {
        m.release_query(self.held);
        let mut charge = m.state_charge();
        charge.reserve_direct(bytes)?;
        let start = plan.offset.unwrap_or(0).min(n as i64) as usize;
        let end = start + plan.limit.unwrap_or(i64::MAX).min((n - start) as i64) as usize;
        Ok(Some(Emitter::Spool {
            rows: SpoolReader::positions((start..end).map(make), charge),
            remaining: end - start,
            mode: if plan.distinct {
                EmitMode::Identity
            } else {
                EmitMode::Project
            },
            charged: false,
        }))
    }
}
fn width(n: usize) -> i64 {
    MEMORY_ROW + n as i64 * MEMORY_VALUE
}
type Cell = Option<i64>;

// Each admitted source owns its immutable bytes. Repeated matches,
// staged prefixes and reused probes can share the same allocation.
// Logical admission still includes the length at every position.
#[derive(Clone)]
enum Span {
    // Count text scalars once, independent of repeated uses in ON and WHERE.
    Bytes { bytes: Rc<[u8]>, work: i64 },
    // COUNT only needs the validity bit. Admitted positions still owe
    // the logical width of their source, including decimal groups.
    Present(i64),
}
impl Span {
    fn size(&self) -> i64 {
        match self {
            Self::Bytes { bytes, .. } => bytes.len() as i64,
            Self::Present(size) => *size,
        }
    }
    fn data(&self) -> (&[u8], i64) {
        let Self::Bytes { bytes, work } = self else {
            unreachable!("validity-only slot used as a value")
        };
        (bytes, *work)
    }
}
type Body = Option<Span>;

#[derive(Clone, Copy)]
enum Payload {
    Text,
    Bytes,
    Validity { fixed: bool },
}

impl Payload {
    // Slots::bind excludes all unsupported value demands first.
    fn carried(ty: &ColType) -> Option<Self> {
        if integer_slot(ty).is_some() {
            None
        } else {
            Some(Self::bind(ty).unwrap_or(Self::Validity {
                fixed: word_carrier(ty).is_some(),
            }))
        }
    }
    fn bind(ty: &ColType) -> Option<Self> {
        match ty {
            ColType::Scalar(t) if t.is_text() => Some(Self::Text),
            ColType::Host(h)
                if h.class() == LayoutClass::Varbytes
                    && h.entry.class() == LayoutClass::Varbytes
                    && h.entry.inline_scalarless().is_none()
                    && h.entry.stored_valid.is_none()
                    && h.entry.stored_range.is_none() =>
            {
                Some(Self::Bytes)
            }
            _ => None,
        }
    }
}

#[derive(Default)]
struct Input {
    scanned: usize,
    rejected: usize,
    path: Option<&'static str>,
    projection: Option<Box<owned::ProjectionSample>>,
    // The single non-integer key keeps its source value for output and
    // comparison work. Only the hash build retains framed keys.
    key_column: Option<usize>,
    keys: Vec<Value>,
    payload: i64,
    bodies: Vec<Vec<Body>>,
    sizes: Vec<i64>,
    cols: Vec<Vec<Cell>>,
    n: usize,
}
impl Input {
    fn bytes(&self) -> i64 {
        width(self.cols.len()) * self.n as i64 + self.payload
    }
    fn extra(&self, i: usize) -> i64 {
        if self.payload == 0 {
            return 0;
        }
        self.sizes
            .get(i)
            .copied()
            .unwrap_or_else(|| self.keys.get(i).map_or(0, crate::memsize::payload_bytes))
    }
    fn push_body(&mut self, c: usize, body: Body) {
        if self.bodies.is_empty() {
            self.bodies.resize_with(self.cols.len(), Vec::new);
        }
        // The first successful lookup can follow NULL-extended rows.
        if self.sizes.len() <= self.n {
            self.sizes.resize(self.n + 1, 0);
        }
        if self.bodies[c].len() < self.n {
            self.bodies[c].resize(self.n, None);
        }
        // The span already owns its length and nullability. Do not
        // carry a second word column through every joined prefix.
        let size = body.as_ref().map_or(0, Span::size);
        self.sizes[self.n] += size;
        self.payload += size;
        self.bodies[c].push(body);
    }
    fn read_bodies(
        &mut self,
        node: &crate::pmap::Node,
        i: usize,
        slots: &[(usize, Payload)],
        keep: bool,
        mut admit: impl FnMut(i64) -> bool,
    ) -> Result<bool> {
        fn text(s: &str) -> (&[u8], i64) {
            (s.as_bytes(), s.chars().count() as i64)
        }
        fn binary(b: &[u8]) -> (&[u8], i64) {
            (b, b.len() as i64)
        }
        for &(c, kind) in slots {
            let span = match kind {
                Payload::Validity { fixed } => {
                    let value = if node.col_is_null(i, c) {
                        None
                    } else if fixed {
                        Some(Span::Present(0))
                    } else {
                        let value = node.col_at_resolved(i, c)?;
                        Some(Span::Present(crate::memsize::payload_bytes(&value)))
                    };
                    if keep {
                        if !admit(self.payload + value.as_ref().map_or(0, Span::size)) {
                            return Ok(false);
                        }
                        self.push_body(c, value);
                    }
                    continue;
                }
                Payload::Text => node.text_at(i, c).map(|v| v.map(text)),
                Payload::Bytes => node.bytes_at(i, c, false).map(|v| v.map(binary)),
            };
            // A compressed or external value uses the ordinary checked
            // single-column decoder. Resolve every touched slot before a
            // pushed filter discards it, just as the spool reader does.
            let resolved;
            let body = match span {
                Ok(v) => v,
                Err(()) => {
                    resolved = node.col_at_resolved(i, c)?;
                    match &resolved {
                        Value::Null => None,
                        Value::Text(v) => Some(text(v)),
                        Value::Bytea(v) => Some(binary(v)),
                        v => match v.host_body() {
                            Some(body) => Some(binary(body)),
                            None => return Ok(false),
                        },
                    }
                }
            };
            if !keep {
                continue;
            }
            if !admit(self.payload + body.map_or(0, |(v, _)| v.len() as i64)) {
                return Ok(false);
            }
            self.push_body(
                c,
                body.map(|(bytes, work)| Span::Bytes {
                    bytes: Rc::from(bytes),
                    work,
                }),
            );
        }
        Ok(true)
    }
    fn copy_body(&mut self, c: usize, src: &Self, from: usize, i: usize) {
        // An unmatched probe may not have populated any columns yet.
        let body = src.bodies.get(from).and_then(|col| col.get(i));
        self.push_body(c, body.cloned().flatten());
    }
    // Compact accepted rows in place, including probe and WHERE rejections.
    fn retain_at(&mut self, to: usize, from: usize) {
        if to == from {
            return;
        }
        for column in &mut self.cols {
            if !column.is_empty() {
                column[to] = column[from];
            }
        }
        if !self.sizes.is_empty() {
            self.sizes.swap(to, from);
            for column in &mut self.bodies {
                if !column.is_empty() {
                    column.swap(to, from);
                }
            }
        }
    }
    fn truncate(&mut self, n: usize) {
        for column in &mut self.cols {
            column.truncate(n);
        }
        for column in &mut self.bodies {
            column.truncate(n);
        }
        if !self.sizes.is_empty() {
            self.payload -= self.sizes.drain(n..).sum::<i64>();
        }
        self.n = n;
    }
    fn value(&self, c: usize, i: usize) -> Value {
        if self.key_column == Some(c) {
            return self.keys.get(i).cloned().unwrap_or(Value::Null);
        }
        self.get(c, i).map_or(Value::Null, Value::Int)
    }
    fn body(&self, c: usize, i: usize) -> Option<&Span> {
        self.bodies.get(c)?.get(i)?.as_ref()
    }
    fn key(&self, c: usize, i: usize) -> ColumnKey<'_> {
        if let Some(body) = self.body(c, i) {
            ColumnKey::Body(body.data().0)
        } else {
            self.get(c, i).map_or(ColumnKey::Null, ColumnKey::Word)
        }
    }
    fn get(&self, c: usize, i: usize) -> Cell {
        self.cols[c].get(i).copied().flatten()
    }
}

fn read(
    plan: &SelectPlan,
    ri: usize,
    env: &EvalEnv,
    m: &mut Meter,
    budget: &mut Budget,
    prior: i64,
    key_column: Option<usize>,
) -> Result<Option<Input>> {
    let rel = &plan.rels[ri];
    if rel.srf.is_some()
        || rel.lateral
        || !budget.typed && rel.derived.is_some()
        || plan.phys.rel_inl_bounds[ri].is_some()
        || !budget.typed && plan.phys.rel_bounds[ri].is_some()
    {
        return Ok(None);
    }
    let mask = &plan.rel_masks[ri];
    if key_column
        .is_some_and(|c| rel.cte.is_some() || !mask[c] || plan.pushed_local_filter(ri).is_some())
    {
        return Ok(None);
    }
    let mut data = Input {
        key_column,
        cols: vec![vec![]; rel.col_count],
        ..Input::default()
    };
    if budget.typed && (rel.cte.is_some() || rel.derived.is_some()) {
        return joined::blocks(plan, ri, env, m, budget, prior, data);
    }
    let bound = match &plan.phys.rel_bounds[ri] {
        None => KeyBound::unbounded(),
        Some(ScanBound::Pk(bp)) if key_column.is_none() => {
            let Some(bound) = build_key_bound(bp, env.params, env.outer, &[]) else {
                return Ok(None);
            };
            data.path = Some("scan/range");
            bound
        }
        Some(ScanBound::Index(ib)) if key_column.is_none() && ib.endpoint.is_none() => {
            return joined::interval(plan, ri, ib, env, m, budget, prior, data);
        }
        _ => return Ok(None),
    };
    let row = width(rel.col_count);
    let mut needed = Vec::new();
    let mut bodies = Vec::new();
    let mut extra_test = Tests::default();
    let test = match plan.pushed_local_filter(ri) {
        Some(e) => {
            if let Some(p) = IntegerPredicate::bind(e) {
                Some(p)
            } else if budget.typed {
                let store = env.exec.store_scoped(rel.db.as_deref(), &rel.table_name);
                let Some(tests) = Tests::local(Some(e), store.col_types(), env.params) else {
                    return Ok(None);
                };
                extra_test = tests;
                None
            } else {
                return Ok(None);
            }
        }
        None => None,
    };
    if let Some(ci) = rel.cte {
        let CteBuffer::Integers(d) = env.ctes.buffers[ci] else {
            return Ok(None);
        };
        if d.mixed.is_some() || test.is_some() || !budget.phase(m, &[prior, d.len as i64 * row]) {
            return Ok(None);
        }
        let cost = COSTS.cte_scan_row * d.len as i64;
        m.charge(cost);
        for block in &d.blocks {
            m.checkpoint()?;
            for (c, col) in block.iter().enumerate() {
                if mask[c] {
                    data.cols[c].extend_from_slice(col)
                }
            }
        }
        data.n = d.len;
        data.scanned = d.len;
        return Ok(Some(data));
    }
    let store = env.exec.store_scoped(rel.db.as_deref(), &rel.table_name);
    for (c, t) in store.col_types().iter().enumerate() {
        if !mask[c] {
            continue;
        }
        if Some(c) == key_column {
            if !matches!(t, ColType::FixedDecimal { .. })
                && !matches!(t, ColType::Host(h) if matches!(h.layout.class(), LayoutClass::Bytes | LayoutClass::Varbytes))
            {
                return Ok(None);
            }
            continue;
        }
        if budget.typed
            && let Some(slot) = Payload::carried(t)
        {
            bodies.push((c, slot));
            continue;
        }
        let Some(carrier) = integer_slot(t) else {
            return Ok(None);
        };
        // The ordinary output buffer would erase the host value's tag.
        if !budget.typed && matches!(t, ColType::Host(_)) {
            return Ok(None);
        }
        needed.push((c, carrier));
    }
    let (pages, slabs) = store.overlap_scan_units(&bound, mask)?;
    m.charge_fetch_block(pages, slabs, store.point_fetches(&bound));
    let unit = COSTS.storage_row_read + test.as_ref().map_or(0, |(_, t)| t.cost());
    let mut failed = false;
    store
        .store_scan(bound, false)
        .fold_prefix(INTEGER_BATCH, &mut |node, span| {
            m.checkpoint()?;
            let cost = unit * span.len() as i64;
            data.scanned += span.len();
            m.charge(cost);
            m.guard()?;
            for i in span {
                let keep = if let Some((c, f)) = &test {
                    let ColType::Scalar(t) = store.col_types()[*c] else {
                        failed = true;
                        return Ok(false);
                    };
                    f.passes(node.integer_at(i, *c, t))
                } else {
                    true
                };
                if let Some(c) = key_column {
                    let value = node.col_at_resolved(i, c)?;
                    data.payload += crate::memsize::payload_bytes(&value);
                    data.keys.push(value);
                }
                let fixed = row * (data.n + 1) as i64;
                if (keep && !budget.phase_with(m, prior, &[data.bytes() + row]))
                    || (!bodies.is_empty()
                        && !data.read_bodies(node, i, &bodies, keep, |payload| {
                            budget.phase_with(m, prior, &[fixed + payload])
                        })?)
                {
                    failed = true;
                    return Ok(false);
                }
                if !keep {
                    continue;
                }
                for &(c, t) in &needed {
                    data.cols[c].push(node.integer_at(i, c, t))
                }
                if !extra_test.0.is_empty() && !extra_test.passes(m, |c| (&data, c, data.n))? {
                    data.truncate(data.n);
                } else {
                    data.n += 1;
                }
            }
            Ok(true)
        })?;
    Ok((!failed).then_some(data))
}

pub(crate) fn attempt(plan: &SelectPlan, env: &EvalEnv, m: &mut Meter) -> Result<Option<Emitter>> {
    if plan.phys.join_pk_ordered
        || plan.where_contradiction()
        || plan.has_window
        || plan.distinct_on != 0
        || plan.having.is_some()
        || !plan.group_keys.is_empty()
        || !plan.grouping_specs.is_empty()
        || !plan.order_exprs.is_empty()
        || plan.order.iter().any(|k| k.collation.is_some())
        || calls_host_function(plan)
    {
        return Ok(None);
    }
    let mark = m.mark();
    let b = Budget {
        held: 0,
        work: env.exec.session.work_mem as i64,
        bounded: true,
        typed: false,
    };
    let result = match plan.rels.len() {
        1 if !plan.has_post_join_filter() => distinct(plan, env, m, b),
        2 if plan.phys.hash_join.is_some() && !plan.distinct => join(plan, env, m, b),
        _ => return Ok(None),
    }?;
    if result.is_none() {
        m.rewind(mark)
    }
    Ok(result)
}

fn distinct(
    plan: &SelectPlan,
    env: &EvalEnv,
    m: &mut Meter,
    mut b: Budget,
) -> Result<Option<Emitter>> {
    let count = plan.is_agg;
    let c = if count {
        let [s] = plan.agg_specs.as_slice() else {
            return Ok(None);
        };
        if plan.distinct
            || !s.distinct
            || !matches!(s.plan, AggPlan::Count)
            || s.filter.is_some()
            || s.order.is_some()
            || plan.group_sets.len() != 1
            || !plan.order.is_empty()
        {
            return Ok(None);
        }
        let Some(RExpr::Column(c)) = s.operand else {
            return Ok(None);
        };
        c
    } else {
        if !plan.distinct || (!plan.order.is_empty() && plan.distinct_order().is_none()) {
            return Ok(None);
        }
        let [RExpr::Column(c)] = plan.projections.as_slice() else {
            return Ok(None);
        };
        *c
    };
    let Some(input) = read(plan, 0, env, m, &mut b, 0, None)? else {
        return Ok(None);
    };
    let scan = m.accrued;
    let bytes = input.bytes();
    if !b.phase(m, &[bytes, bytes]) {
        return Ok(None);
    }
    let state = if count {
        blocking_spill::lane_group_base_bytes(&plan.agg_specs, &env.exec.session.time_zone, 0)
    } else {
        0
    };
    let keys = if count { MEMORY_ROW } else { 0 };
    let entry = MEMORY_ENTRY + if count { 3 } else { 1 } * MEMORY_VALUE;
    let mut seen = HashSet::new();
    let mut values = vec![];
    for chunk in input.cols[c].chunks(INTEGER_BATCH) {
        m.checkpoint()?;
        if count {
            let cost = COSTS.aggregate_accumulate * chunk.len() as i64;
            m.charge(cost);
            m.guard()?;
        }
        for &v in chunk {
            if (count && v.is_none()) || !seen.insert(v) {
                continue;
            }
            m.charge(COSTS.state_entry);
            if !count {
                values.push(v)
            }
            if !b.phase(
                m,
                &[
                    bytes,
                    state,
                    keys,
                    entry * seen.len() as i64,
                    width(1) * values.len() as i64,
                ],
            ) {
                return Ok(None);
            }
        }
    }
    if count {
        if !b.phase(
            m,
            &[bytes, state, keys, entry * seen.len() as i64, width(1)],
        ) {
            return Ok(None);
        }
        values.push(Some(seen.len() as i64));
    }
    let out = width(1) * values.len() as i64;
    let before_order = m.accrued;
    crate::executor::charge_order_input(m, plan, values.len());
    if let Some(k) = plan.order.first() {
        if !b.phase(m, &[out, out]) {
            return Ok(None);
        }
        values.sort_unstable_by(|&x, &y| positions::compare(x, y, k));
    }
    if let Some(p) = env.exec.explain_actual.borrow_mut().as_mut() {
        p.record(select_actual_rel_node(&plan.rels[0]), scan)
            .rows(input.scanned, input.n);
        p.record_parent(
            if count { "Aggregate" } else { "Distinct" }.into(),
            before_order,
        )
        .emitted(values.len());
        if !plan.order.is_empty() {
            p.record_parent("Sort".into(), m.accrued)
                .sorted(plan, values.len());
        }
    }
    b.emit(m, out, plan, values.len(), move |i| {
        vec![values[i].map_or(Value::Null, Value::Int)]
    })
}

type Pair = (usize, usize);
struct Matches {
    inputs: [Input; 2],
    split: usize,
    positions: Vec<Pair>,
}
impl Matches {
    fn get(&self, (l, r): Pair, c: usize) -> Cell {
        if c < self.split {
            self.inputs[0].get(c, l)
        } else {
            self.inputs[1].get(c - self.split, r)
        }
    }
    fn fill(&self, p: Pair, row: &mut [Value]) {
        for (c, v) in row.iter_mut().enumerate() {
            *v = if c < self.split {
                self.inputs[0].value(c, p.0)
            } else {
                self.inputs[1].value(c - self.split, p.1)
            }
        }
    }
    fn filter(&mut self, tests: &Tests, m: &mut Meter) -> Result<()> {
        if tests.0.is_empty() {
            return Ok(());
        }
        let mut n = 0;
        for i in 0..self.positions.len() {
            m.poll()?;
            if self.passes(self.positions[i], tests, m)? {
                self.positions[n] = self.positions[i];
                n += 1;
            }
        }
        self.positions.truncate(n);
        Ok(())
    }

    fn passes(&self, p: Pair, tests: &Tests, m: &mut Meter) -> Result<bool> {
        tests.passes(m, |c| {
            if c < self.split {
                (&self.inputs[0], c, p.0)
            } else {
                (&self.inputs[1], c - self.split, p.1)
            }
        })
    }
}

#[derive(Clone, Copy)]
enum WordOperand {
    Column(usize),
    Literal(i64),
}

enum BodyOperand {
    Column(usize),
    Literal(Span),
}

impl BodyOperand {
    fn get<'a>(&'a self, body: impl Fn(usize) -> Option<&'a Span>) -> Option<&'a Span> {
        match self {
            Self::Column(c) => body(*c),
            Self::Literal(s) => Some(s),
        }
    }
}

enum Test {
    ChargeAnd,
    Unknown(i64),
    Words(CmpOp, i64, WordOperand, WordOperand),
    Bodies(CmpOp, i64, BodyOperand, BodyOperand),
    Like(usize, String, bool),
    All(Box<(Test, Test)>),
    Any(Vec<Test>),
}

// At a filter root, FALSE and UNKNOWN both stop an AND chain. An AND
// inside OR evaluates its right arm after UNKNOWN. Keep
// those subtrees intact, including the variable-width comparison work.
#[derive(Default)]
struct Tests(Vec<Test>);

impl Tests {
    fn bind<'a>(
        chains: impl Iterator<Item = &'a FilterChain<'a>>,
        bodies: &[usize],
        params: &[Value],
    ) -> Option<Self> {
        let mut tests = Self::default();
        for f in chains {
            for _ in 1..f.conjuncts.len() {
                tests.0.push(Test::ChargeAnd);
            }
            for e in &f.conjuncts {
                tests.push(e, bodies, params)?;
            }
        }
        Some(tests)
    }

    fn local(expr: Option<&RExpr>, types: &[ColType], params: &[Value]) -> Option<Self> {
        let mut tests = Self::default();
        if let Some(expr) = expr {
            let mut used = vec![false; types.len()];
            collect_touched(expr, 0, &mut used);
            let mut bodies = Vec::new();
            for (c, ty) in types.iter().enumerate() {
                if used[c] && integer_slot(ty).is_none() {
                    if !matches!(Payload::bind(ty), Some(Payload::Text)) {
                        return None;
                    }
                    bodies.push(c);
                }
            }
            tests.push(expr, &bodies, params)?;
        }
        Some(tests)
    }

    fn push(&mut self, e: &RExpr, bodies: &[usize], params: &[Value]) -> Option<()> {
        if let RExpr::And(l, r, None) = e {
            self.0.push(Test::ChargeAnd);
            self.push(l, bodies, params)?;
            return self.push(r, bodies, params);
        }
        self.0.push(Test::bind(e, bodies, params, 16)?);
        Some(())
    }

    fn passes<'a>(
        &self,
        m: &mut Meter,
        at: impl Fn(usize) -> (&'a Input, usize, usize),
    ) -> Result<bool> {
        for test in &self.0 {
            if test.evaluate(m, &at)? != Some(true) {
                return Ok(false);
            }
        }
        Ok(true)
    }
}

impl Test {
    fn bind(e: &RExpr, bodies: &[usize], params: &[Value], depth: usize) -> Option<Self> {
        let depth = depth.checked_sub(1)?;
        let child = |e| Self::bind(e, bodies, params, depth);
        match e {
            RExpr::ConstNull => return Some(Self::Unknown(0)),
            RExpr::And(l, r, None) => return Some(Self::All(Box::new((child(l)?, child(r)?)))),
            RExpr::Or(l, r, None) => return Some(Self::Any(vec![child(l)?, child(r)?])),
            RExpr::InList(operands) => {
                return Some(Self::Any(
                    operands.iter().map(child).collect::<Option<_>>()?,
                ));
            }
            RExpr::Like {
                lhs,
                rhs,
                negated,
                insensitive: false,
                ..
            } if let (RExpr::Column(c), RExpr::ConstText(pattern)) =
                (lhs.as_ref(), rhs.as_ref())
                && bodies.binary_search(c).is_ok()
                && pushdown_safe(e) =>
            {
                return Some(Self::Like(*c, pattern.clone(), *negated));
            }
            _ => {}
        }
        let RExpr::Compare {
            lhs,
            rhs,
            op,
            collation: None,
            kreg: None,
            ..
        } = e
        else {
            return None;
        };
        let cost = operator_cost(op.op_name());
        let null = |e: &RExpr| {
            matches!(e, RExpr::ConstNull)
                || matches!(e,RExpr::Param(i) if matches!(params.get(*i),Some(Value::Null)))
        };
        let leaf = |e: &RExpr| {
            matches!(
                e,
                RExpr::Column(_)
                    | RExpr::ConstText(_)
                    | RExpr::ConstInt(..)
                    | RExpr::Param(_)
                    | RExpr::ConstNull
            )
        };
        if null(lhs) && leaf(rhs) || null(rhs) && leaf(lhs) {
            return Some(Self::Unknown(cost));
        }
        let is_body = |c: &usize| bodies.binary_search(c).is_ok();
        let word = |e: &RExpr| match e {
            RExpr::Column(c) if !is_body(c) => Some(WordOperand::Column(*c)),
            RExpr::ConstInt(n, _) => Some(WordOperand::Literal(*n)),
            RExpr::Param(i) if let Value::Int(n) = params.get(*i)? => {
                Some(WordOperand::Literal(*n))
            }
            _ => None,
        };
        if let (Some(l), Some(r)) = (word(lhs), word(rhs)) {
            return Some(Self::Words(*op, cost, l, r));
        }
        let body = |e: &RExpr| {
            let s = match e {
                RExpr::Column(c) if is_body(c) => return Some(BodyOperand::Column(*c)),
                RExpr::ConstText(s) => s,
                _ => return None,
            };
            Some(BodyOperand::Literal(Span::Bytes {
                bytes: Rc::from(s.as_bytes()),
                work: s.chars().count() as i64,
            }))
        };
        Some(Self::Bodies(*op, cost, body(lhs)?, body(rhs)?))
    }

    fn evaluate<'a>(
        &self,
        m: &mut Meter,
        at: &impl Fn(usize) -> (&'a Input, usize, usize),
    ) -> Result<Option<bool>> {
        let word = |operand| match operand {
            WordOperand::Literal(n) => Some(n),
            WordOperand::Column(c) => {
                let (input, c, i) = at(c);
                input.get(c, i)
            }
        };
        let body = |c| {
            let (input, c, i) = at(c);
            input.body(c, i)
        };
        m.guard()?;
        Ok(match *self {
            Self::Unknown(cost) => {
                m.charge(cost);
                None
            }
            Self::ChargeAnd => {
                m.charge(operator_cost("and"));
                Some(true)
            }
            Self::All(ref pair) => {
                m.charge(operator_cost("and"));
                let left = pair.0.evaluate(m, at)?;
                if left == Some(false) {
                    return Ok(left);
                }
                let right = pair.1.evaluate(m, at)?;
                if left == Some(true) || right == Some(false) {
                    right
                } else {
                    None
                }
            }
            Self::Any(ref choices) => {
                m.charge((choices.len() as i64 - 1) * operator_cost("or"));
                let mut value = Some(false);
                for test in choices {
                    match test.evaluate(m, at)? {
                        Some(true) => return Ok(Some(true)),
                        None => value = None,
                        _ => {}
                    }
                }
                value
            }
            Self::Words(op, cost, l, r) => {
                m.charge(cost);
                m.guard()?;
                word(l)
                    .zip(word(r))
                    .map(|(x, rhs)| IntegerPredicate { op, rhs }.passes(Some(x)))
            }
            Self::Like(c, ref pattern, negated) => {
                m.charge(COSTS.operator_eval);
                let Some(x) = body(c) else { return Ok(None) };
                let text = std::str::from_utf8(x.data().0).expect("validated text");
                Some(like_match(text, pattern)? != negated)
            }
            Self::Bodies(op, cost, ref l, ref r) => {
                m.charge(cost);
                m.guard()?;
                let (Some(x), Some(y)) = (l.get(body), r.get(body)) else {
                    return Ok(None);
                };
                let (x, a) = x.data();
                let (y, b) = y.data();
                m.charge(COSTS.varlen_compare * (a.min(b).max(1) - 1));
                m.guard()?;
                Some(match op {
                    CmpOp::Eq => x == y,
                    CmpOp::Ne => x != y,
                    CmpOp::Lt => x < y,
                    CmpOp::Gt => x > y,
                    CmpOp::Le => x <= y,
                    CmpOp::Ge => x >= y,
                })
            }
        })
    }
}

struct Produced {
    pairs: Matches,
    filter: Tests,
    scans: [i64; 2],
    cost: i64,
    joined: i64,
    dynamic: Option<&'static str>,
}

// Bind the same ordered components for a binary join or a staged prefix.
// A scalar-only reduction can still use the general key encoder for a
// single decimal or fixed byte key outside the column consumer.
struct HashColumns<'a> {
    parts: Vec<(usize, usize, ScalarType)>,
    scalar: Option<&'a Type>,
    frames: Option<Vec<Vec<u8>>>,
}

impl<'a> HashColumns<'a> {
    fn bind(keys: &'a [HashJoinKey], left: usize, right: usize, typed: bool) -> Option<Self> {
        if keys.is_empty() || (!typed && keys.len() != 1) {
            return None;
        }
        let mut parts = Vec::with_capacity(keys.len());
        let mut scalar = None;
        let mut framed = false;
        for key in keys {
            let ty = match &key.ty {
                Type::Scalar(t) if t.is_integer() || (typed && t.is_text()) => *t,
                Type::Host(h)
                    if typed
                        && !h.layout.custom_key()
                        && (h.layout.is_int() || h.layout.class() == LayoutClass::Varbytes) =>
                {
                    h.layout.carrier()
                }
                ty if !typed
                    && (ty.is_decimal()
                        || matches!(ty, Type::Host(h) if !h.layout.custom_key()
                        && matches!(h.layout.class(), LayoutClass::Bytes | LayoutClass::Varbytes))) =>
                {
                    scalar = Some(ty);
                    framed = true;
                    break;
                }
                _ => return None,
            };
            framed |= !ty.is_integer();
            parts.push((
                key.left.checked_sub(left)?,
                key.right.checked_sub(right)?,
                ty,
            ));
        }
        Some(Self {
            parts,
            scalar,
            frames: framed.then(Vec::new),
        })
    }

    // Reuse one frame across probes. Charge every component, including
    // those after a NULL, then charge each collision by the shorter frame.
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
        if let Some(ty) = self.scalar {
            m.checkpoint()?;
            let value = &input.keys[i];
            if matches!(value, Value::Null) {
                m.charge(unit);
                return Ok(None);
            }
            let part = encode_typed_key(ty, value, None)?;
            m.charge(unit * hash_join_work(part.len() as i64));
            frame.extend_from_slice(&(part.len() as u32).to_be_bytes());
            frame.extend_from_slice(&part);
        }
        let mut valid = true;
        for &(l, r, ty) in &self.parts {
            m.checkpoint()?;
            let c = if build { r } else { l };
            let len = if ty.is_integer() {
                input.get(c, i).map(|x| {
                    let len = ty.width_bytes();
                    frame.extend_from_slice(&(len as u32).to_be_bytes());
                    crate::encoding::append_int(frame, ty, x);
                    len
                })
            } else {
                input.body(c, i).map(|body| {
                    let start = frame.len();
                    frame.extend_from_slice(&[0; 4]);
                    crate::encoding::append_terminated(frame, body.data().0);
                    let len = frame.len() - start - 4;
                    frame[start..start + 4].copy_from_slice(&(len as u32).to_be_bytes());
                    len
                })
            };
            if let Some(len) = len {
                m.charge(unit * hash_join_work(len as i64));
            } else {
                m.charge(unit);
                valid = false;
            }
        }
        Ok(valid.then(|| hash_join_fnv1a(frame)))
    }

    fn entry_bytes(&self, input: &Input, i: usize, frame: &[u8], bounded: bool) -> i64 {
        if bounded {
            return MEMORY_ENTRY
                + 2 * MEMORY_VALUE
                + width(input.cols.len())
                + input.extra(i)
                + frame.len() as i64;
        }
        if self.scalar.is_some() {
            return MEMORY_ENTRY + MEMORY_VALUE + input.extra(i);
        }
        MEMORY_ENTRY
            + self
                .parts
                .iter()
                .map(|&(_, c, ty)| {
                    MEMORY_VALUE
                        + if ty.is_integer() {
                            0
                        } else {
                            input.body(c, i).unwrap().size()
                        }
                })
                .sum::<i64>()
    }

    fn retain(&mut self, i: usize, frame: &mut Vec<u8>) {
        if let Some(frames) = &mut self.frames {
            frames.resize_with(i, Vec::new);
            frames.push(std::mem::take(frame));
        }
    }

    fn charge_candidate(&self, frame: &[u8], j: usize, m: &mut Meter) -> Result<()> {
        m.checkpoint()?;
        let len = self
            .frames
            .as_ref()
            .map_or(frame.len(), |f| frame.len().min(f[j].len()));
        m.charge(COSTS.hash_probe * hash_join_work(len as i64));
        Ok(())
    }

    fn equal(&self, frame: &[u8], left: &Input, i: usize, right: &Input, j: usize) -> bool {
        if let Some(frames) = &self.frames {
            frame == frames[j]
        } else {
            self.parts
                .iter()
                .all(|&(l, r, _)| left.get(l, i) == right.get(r, j))
        }
    }
}

fn hash_matches(
    plan: &SelectPlan,
    env: &EvalEnv,
    m: &mut Meter,
    b: &mut Budget,
    bodies: &[usize],
) -> Result<Option<Produced>> {
    let Some(hash) = &plan.phys.hash_join else {
        return Ok(None);
    };
    let Some(key) = hash.keys.first() else {
        return Ok(None);
    };
    let [edge] = plan.joins.as_slice() else {
        return Ok(None);
    };
    let driver = plan.phys.relation_order.first().copied().unwrap_or(0);
    let inner = 1 - driver;
    let emit_left = matches!(edge.kind, JoinKind::Left | JoinKind::Full);
    if matches!(edge.kind, JoinKind::Right | JoinKind::Full) {
        return Ok(None);
    }
    let on = plan.join_on(0);
    let filter = plan.post_join_filter();
    let Some(tests) = Tests::bind(on.iter(), bodies, env.params) else {
        return Ok(None);
    };
    let Some(filter) = Tests::bind(filter.iter(), bodies, env.params) else {
        return Ok(None);
    };
    let Some(mut keys) = HashColumns::bind(
        &hash.keys,
        plan.rels[driver].offset,
        plan.rels[inner].offset,
        b.typed,
    ) else {
        return Ok(None);
    };
    let mut columns = [None, None];
    if keys.scalar.is_some() {
        // ON must be exactly the equality already proven by the bucket.
        let Some(f) = &on else { return Ok(None) };
        let [
            RExpr::Compare {
                lhs,
                rhs,
                op: CmpOp::Eq,
                ..
            },
        ] = f.conjuncts.as_slice()
        else {
            return Ok(None);
        };
        let (RExpr::Column(x), RExpr::Column(y)) = (lhs.as_ref(), rhs.as_ref()) else {
            return Ok(None);
        };
        let same_key = (*x, *y) == (key.left, key.right) || (*y, *x) == (key.left, key.right);
        let is_key = |c| c == key.left || c == key.right;
        if !same_key
            || !filter.0.is_empty()
            || plan.order.iter().any(|k| is_key(k.col))
            || plan
                .agg_specs
                .iter()
                .any(|s| matches!(s.operand, Some(RExpr::Column(c)) if is_key(c)))
        {
            return Ok(None);
        }
        columns[driver] = Some(key.left - plan.rels[driver].offset);
        columns[inner] = Some(key.right - plan.rels[inner].offset);
    }
    let Some(a) = read(plan, 0, env, m, b, 0, columns[0])? else {
        return Ok(None);
    };
    let first = m.accrued;
    let Some(z) = read(plan, 1, env, m, b, a.bytes(), columns[1])? else {
        return Ok(None);
    };
    let scans = [first, m.accrued - first];
    let mut pairs = Matches {
        inputs: [a, z],
        split: plan.rels[1].offset,
        positions: vec![],
    };
    let probe = &pairs.inputs[driver];
    let build = &pairs.inputs[inner];
    let row = width(plan.rels[1].offset + plan.rels[1].col_count);
    let build_row = width(build.cols.len());
    let running = if b.bounded {
        row * probe.n as i64 + probe.payload
    } else {
        probe.bytes()
    };
    let prior = if b.bounded { 0 } else { build.bytes() };
    if b.bounded && !b.phase(m, &[probe.bytes(), build.bytes(), running]) {
        return Ok(None);
    }
    let mut table: HashMap<u64, Vec<usize>> = HashMap::new();
    let mut bytes = 0;
    let mut frame = Vec::new();
    for i in 0..build.n {
        let Some(k) = keys.hash(build, i, true, &mut frame, m)? else {
            continue;
        };
        bytes += keys.entry_bytes(build, i, &frame, b.bounded);
        if !b.phase(m, &[running, build.bytes(), bytes]) {
            return Ok(None);
        }
        keys.retain(i, &mut frame);
        table.entry(k).or_default().push(i);
    }
    let pair = |p, q| if driver == 0 { (p, q) } else { (q, p) };
    let mut joined = 0;
    for i in 0..probe.n {
        let before = pairs.positions.len();
        if let Some(k) = keys.hash(probe, i, false, &mut frame, m)?
            && let Some(bucket) = table.get(&k)
        {
            let equal = |j| keys.equal(&frame, probe, i, build, j);
            let mut candidates = 0;
            for &j in bucket {
                keys.charge_candidate(&frame, j, m)?;
                if b.bounded && equal(j) {
                    candidates += build_row + build.extra(j);
                }
            }
            if !b.phase(m, &[running, prior, bytes, candidates, joined]) {
                return Ok(None);
            }
            for &j in bucket {
                if !equal(j) {
                    continue;
                }
                m.poll()?;
                let p = pair(i, j);
                if keys.scalar.is_some() {
                    m.guard()?;
                    m.charge(operator_cost(CmpOp::Eq.op_name()));
                    m.guard()?;
                    let work = decimal_cmp_work(&probe.keys[i], &build.keys[j]);
                    m.charge(COSTS.decimal_work * (work - 1) as i64);
                    m.guard()?;
                    let bytes = varlen_compare_work(&probe.keys[i], &build.keys[j]);
                    m.charge(COSTS.varlen_compare * (bytes - 1));
                    m.guard()?;
                } else if !pairs.passes(p, &tests, m)? {
                    continue;
                }
                joined += row + probe.extra(i) + build.extra(j);
                if !b.phase(m, &[running, prior, bytes, candidates, joined]) {
                    return Ok(None);
                }
                pairs.positions.push(p)
            }
        }
        if emit_left && pairs.positions.len() == before {
            joined += row + probe.extra(i);
            if !b.phase(m, &[running, prior, bytes, joined]) {
                return Ok(None);
            }
            pairs.positions.push(pair(i, usize::MAX))
        }
    }
    Ok(Some(Produced {
        pairs,
        filter,
        scans,
        cost: m.accrued,
        joined,
        dynamic: None,
    }))
}

fn bare_reduction(plan: &SelectPlan) -> bool {
    plan.group_sets.len() == 1
        && plan.order.is_empty()
        && plan.agg_specs.iter().all(|s| {
            vectorized_spec_eligible(s)
                && matches!(
                    (&s.plan, &s.operand),
                    (AggPlan::CountStar, None)
                        | (
                            AggPlan::SumInt
                                | AggPlan::SumDecimal
                                | AggPlan::Count
                                | AggPlan::Min
                                | AggPlan::Max,
                            Some(RExpr::Column(_))
                        )
                )
        })
}

fn join(plan: &SelectPlan, env: &EvalEnv, m: &mut Meter, mut b: Budget) -> Result<Option<Emitter>> {
    if plan.is_agg && !bare_reduction(plan) {
        return Ok(None);
    }
    let Some(Produced {
        mut pairs,
        filter,
        scans,
        cost: joined_cost,
        joined,
        ..
    }) = hash_matches(plan, env, m, &mut b, &[])?
    else {
        return Ok(None);
    };
    let driver = optimize::physical_rel_ordinal(plan, 0);
    let inner = 1 - driver;
    let total_width = plan.rels[1].offset + plan.rels[1].col_count;
    let row = width(total_width);
    let joined_rows = pairs.positions.len();
    pairs.filter(&filter, m)?;
    let n = pairs.positions.len();
    env.exec.observe_join(true, false, pairs.inputs[driver].n);
    for input in &pairs.inputs {
        env.exec
            .observe_path("scan/column", input.scanned as i64, 0, -1);
    }
    if plan.is_agg {
        env.exec.observe_path("aggregate/typed", n as i64, 0, -1);
    }
    let filter_cost = m.accrued;
    let record = |total| {
        if let Some(profile) = env.exec.explain_actual.borrow_mut().as_mut() {
            for i in [driver, inner] {
                let input = &pairs.inputs[i];
                profile
                    .record(select_actual_rel_node(&plan.rels[i]), scans[i])
                    .rows(input.scanned, input.n);
            }
            profile
                .record_parent("Hash Join".into(), joined_cost)
                .emitted(joined_rows);
            if plan.has_post_join_filter() {
                profile
                    .record_parent("Filter".into(), filter_cost)
                    .rows(joined_rows, n);
            }
            if plan.is_agg {
                profile.record_parent("Aggregate".into(), total).emitted(1);
            }
            if !plan.order.is_empty() {
                profile.record_parent("Sort".into(), total).sorted(plan, n);
            }
        }
    };
    let filtered = if pairs.inputs[0].key_column.is_some() {
        joined
    } else {
        n as i64 * row
    };
    if !b.phase(m, &[joined, filtered]) {
        return Ok(None);
    }
    if plan.is_agg {
        let state =
            blocking_spill::lane_group_base_bytes(&plan.agg_specs, &env.exec.session.time_zone, 0);
        let out = width(plan.agg_specs.len());
        if !b.phase(m, &[filtered, state, MEMORY_ROW, out]) {
            return Ok(None);
        }
        // Payload columns are integers. Keep the same widening and decimal
        // prefix charges as the ordinary integer scan, in match order.
        let mut values = vec![None; plan.agg_specs.len()];
        let mut exact = Vec::new();
        for (s, v) in plan.agg_specs.iter().zip(&mut values) {
            if matches!(s.plan, AggPlan::CountStar | AggPlan::Count) {
                *v = Some(0i64)
            }
            if matches!(s.plan, AggPlan::SumDecimal) {
                exact.push(IntegerSum::default());
            }
        }
        let mut payload = 0;
        for &p in &pairs.positions {
            m.checkpoint()?;
            let mut totals = exact.iter_mut();
            for (s, v) in plan.agg_specs.iter().zip(&mut values) {
                m.charge(COSTS.aggregate_accumulate);
                let operand = if let Some(RExpr::Column(c)) = s.operand {
                    m.guard()?;
                    pairs.get(p, c)
                } else {
                    Some(1)
                };
                if matches!(s.plan, AggPlan::SumDecimal) {
                    let sum = totals.next().unwrap();
                    if let Some(x) = operand {
                        m.charge(sum.add(x)?);
                        m.checkpoint()?;
                        payload += sum.payload_change();
                    }
                    continue;
                }
                let Some(x) = operand else { continue };
                *v = Some(match s.plan {
                    AggPlan::Min => v.unwrap_or(x).min(x),
                    AggPlan::Max => v.unwrap_or(x).max(x),
                    AggPlan::SumInt => v
                        .unwrap_or(0)
                        .checked_add(x)
                        .ok_or_else(|| overflow(ScalarType::Int64))?,
                    AggPlan::Count | AggPlan::CountStar => v.unwrap() + 1,
                    _ => unreachable!(),
                });
            }
            if !exact.is_empty() && !b.phase(m, &[filtered, state + payload, MEMORY_ROW]) {
                return Ok(None);
            }
        }
        if !b.phase(m, &[filtered, state + payload, MEMORY_ROW, out + payload]) {
            return Ok(None);
        }
        let mut exact = exact.into_iter();
        let mut result = Vec::with_capacity(values.len());
        for (s, v) in plan.agg_specs.iter().zip(values) {
            result.push(if matches!(s.plan, AggPlan::SumDecimal) {
                exact.next().unwrap().finish()?
            } else {
                v.map_or(Value::Null, Value::Int)
            });
        }
        record(m.accrued);
        return b.emit(m, out + payload, plan, 1, move |_| result.clone());
    }
    crate::executor::charge_order_input(m, plan, n);
    let out = filtered + n as i64 * plan.order.len() as i64 * MEMORY_VALUE;
    if !plan.order.is_empty() && !b.phase(m, &[out, out]) {
        return Ok(None);
    }
    let start = plan.offset.unwrap_or(0).min(n as i64) as usize;
    let end = start + plan.limit.unwrap_or(i64::MAX).min((n - start) as i64) as usize;
    let selected = if plan.order.is_empty() {
        (start..end).collect()
    } else {
        positions::select_window(n, start, end, |i, j| {
            for k in &plan.order {
                let d = positions::compare(
                    pairs.get(pairs.positions[i], k.col),
                    pairs.get(pairs.positions[j], k.col),
                    k,
                );
                if !d.is_eq() {
                    return d;
                }
            }
            i.cmp(&j)
        })
    };
    record(m.accrued);
    b.emit(m, out, plan, n, move |i| {
        let mut row = vec![Value::Null; total_width];
        pairs.fill(pairs.positions[selected[i - start]], &mut row);
        row
    })
}
