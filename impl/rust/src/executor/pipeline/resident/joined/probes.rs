//! A dynamic probe owns its candidates only until completion. Compact
//! accepted inner columns into the logical join output before advancing.
use super::*;

pub(super) fn existence(
    plan: &SelectPlan,
    env: &EvalEnv,
    m: &mut Meter,
    b: &mut Budget,
) -> Result<Option<Produced>> {
    let Some(predicate) = plan.filter.get() else {
        return Ok(None);
    };
    let (predicate, anti) = match predicate {
        RExpr::Not(expr, None) => (expr.as_ref(), true),
        e => (e, false),
    };
    let RExpr::Subquery {
        plan: sub,
        kind: SubqueryKind::Exists,
        ..
    } = predicate
    else {
        return Ok(None);
    };
    let QueryPlan::Select(inner) = sub.as_ref() else {
        return Ok(None);
    };
    let Some(join) = &inner.phys.existence else {
        return Ok(None);
    };
    let key = join.column_source(inner);
    // A residual can reference different slots from the seek. Reuse one
    // binding frame with only those outer operands, independent of the
    // number of aggregate inputs and of duplicate inner candidates.
    let mut args = Vec::new();
    let mut bindings = Vec::new();
    if key.is_none() {
        let [rel] = plan.rels.as_slice() else {
            return Ok(None);
        };
        // A checked projection or the consumer's memory admission can
        // still decline after probing. Leave host predicates to the final
        // executor, which uses the same hash build or indexed first match.
        if rel.derived.is_some()
            || rel.cte.is_some()
            || inner.rels.len() != 1
            || calls_host_function(inner)
        {
            return Ok(None);
        }
        let types = env
            .exec
            .store_scoped(rel.db.as_deref(), &rel.table_name)
            .col_types();
        let mut used = vec![false; types.len()];
        collect_touched(inner.filter.get().unwrap(), 1, &mut used);
        for (c, &needed) in used.iter().enumerate() {
            if needed {
                if integer_slot(&types[c]).is_none() && Payload::bind(&types[c]).is_none() {
                    return Ok(None);
                }
                bindings.push((c, &types[c]));
                args.resize(c + 1, Value::Null);
            }
        }
    }
    let Some(input) = read(plan, 0, env, m, b, 0, None)? else {
        return Ok(None);
    };
    let cost = m.accrued;
    let joined = input.bytes();
    let mut positions = Vec::new();
    let mut hits = 0;
    let mut retained = 0;
    for i in 0..input.n {
        m.checkpoint()?;
        if anti {
            m.charge(operator_cost("not"));
            m.guard()?;
        }
        m.charge(COSTS.operator_eval);
        let found = if let Some(c) = key {
            join.probe_column(inner, input.key(c, i), env, m)?
        } else {
            for &(c, ty) in &bindings {
                args[c] = match (input.key(c, i), ty) {
                    (ColumnKey::Null, _) => Value::Null,
                    (ColumnKey::Word(v), ColType::Host(h)) => {
                        crate::host_type::host_int_value_of(&h.entry, v)
                    }
                    (ColumnKey::Word(v), _) => Value::Int(v),
                    (ColumnKey::Body(bytes), ColType::Host(h)) => {
                        crate::host_type::host_value_of(&h.entry, bytes.to_vec())
                    }
                    (ColumnKey::Body(bytes), _) => {
                        Value::Text(String::from_utf8(bytes.to_vec()).expect("validated text"))
                    }
                };
            }
            join.probe(inner, &args, env, m)?
        };
        hits += i64::from(found);
        if found != anti {
            retained += width(input.cols.len()) + input.extra(i);
            if b.bounded && !b.phase(m, &[joined, retained]) {
                return Ok(None);
            }
            positions.push((i, usize::MAX));
        }
    }
    if join.is_indexed() && key.is_some() {
        env.exec.observe_path("scan/covering", hits, 0, -1);
    }
    let pairs = Matches {
        split: input.cols.len(),
        inputs: [input, Input::default()],
        positions,
    };
    Ok(Some(Produced {
        pairs,
        filter: Tests::default(),
        scans: [cost, 0],
        cost,
        joined,
        dynamic: None,
    }))
}

enum Seek<'a> {
    Primary(ScalarType),
    Secondary(&'a IndexBound),
    Range(&'a IndexBound, Option<(KeyBound, usize)>),
}

impl<'a> Seek<'a> {
    fn bind(bound: &'a ScanBound) -> Option<(Self, &'a [BoundSrc])> {
        match bound {
            ScanBound::Pk(p) if p.member_count == 1 && p.range.is_none() => {
                let [eq] = p.eq_cols.as_slice() else {
                    return None;
                };
                (ColumnKey::supports(eq.col_type)
                    && eq.host.is_none()
                    && eq.coll.is_none()
                    && eq.ranges.is_empty())
                .then_some((Self::Primary(eq.col_type), &eq.srcs))
            }
            ScanBound::Index(b) if b.range.is_none() && b.endpoint.is_none() => {
                let [eq] = b.eq_cols.as_slice() else {
                    return None;
                };
                (ColumnKey::supports(eq.col_type) && eq.host.is_none() && eq.coll.is_none())
                    .then_some((Self::Secondary(b), &eq.srcs))
            }
            _ => None,
        }
    }
}

// Keep the same PK leaf hint and covering-index operands across probes.
// A parent in a depth-first chain owns its candidates until its child
// has been exhausted. A staged join can reuse the storage immediately.
pub(super) struct Lookup<'a> {
    pub(super) key: usize,
    same: Vec<usize>,
    seek: Seek<'a>,
    filter: Tests,
    table: &'a TableStore,
    height: usize,
    descent_fetches: usize,
    mask: &'a [bool],
    index: Option<crate::storage::IndexProbes<'a>>,
    bound: KeyBound,
    scratch: Vec<u8>,
    slots: crate::storage::IndexSlots<'a>,
    columns: Vec<(usize, ScalarType)>,
    bodies: Vec<(usize, Payload)>,
    operands: Option<Vec<access_encode::CoveredInteger<'a>>>,
}

pub(super) fn cover(plan: &SelectPlan, inner: usize, db: &Engine) -> Option<IntegerCover> {
    let ScanBound::Index(ib) = plan.phys.rel_inl_bounds[inner]
        .as_ref()
        .or(plan.phys.rel_bounds[inner].as_ref())?
    else {
        return None;
    };
    let rel = &plan.rels[inner];
    let table = db.table_scoped(rel.db.as_deref(), &rel.table_name)?;
    IntegerCover::new(table, &ib.name_key, &plan.rel_masks[inner])
}

// A static secondary interval and a per-position probe feed the same
// reader. Only the source of the interval and its equality prefix differ.
#[allow(clippy::too_many_arguments)]
pub(in crate::executor::pipeline::resident) fn interval(
    plan: &SelectPlan,
    ri: usize,
    ib: &IndexBound,
    env: &EvalEnv,
    m: &mut Meter,
    b: &mut Budget,
    prior: i64,
    mut input: Input,
) -> Result<Option<Input>> {
    let cover = cover(plan, ri, env.exec);
    let range = build_index_bound(ib, env.params, env.outer, &[]);
    let Some(mut reader) = Lookup::new(
        plan,
        ri,
        env,
        cover.as_ref(),
        Seek::Range(ib, range),
        0,
        Vec::new(),
    ) else {
        return Ok(None);
    };
    if reader.append(ColumnKey::Null, &mut input, m, b, prior)? {
        Ok(Some(input))
    } else {
        Ok(None)
    }
}

impl<'a> Lookup<'a> {
    pub(super) fn bind(
        plan: &'a SelectPlan,
        inner: usize,
        env: &EvalEnv<'a>,
        cover: Option<&'a IntegerCover>,
    ) -> Option<Self> {
        let (seek, sources) = Seek::bind(plan.phys.rel_inl_bounds[inner].as_ref()?)?;
        let [BoundSrc::Sibling(key), rest @ ..] = sources else {
            return None;
        };
        let mut same = Vec::new();
        for src in rest {
            let BoundSrc::Sibling(c) = src else {
                return None;
            };
            same.push(*c);
        }
        Self::new(plan, inner, env, cover, seek, *key, same)
    }

    pub(super) fn require_keys(&self, live: &mut [bool]) {
        live[self.key] = true;
        for &c in &self.same {
            live[c] = true;
        }
    }

    // Cyclic join graphs can constrain one indexed component from
    // several earlier relations. A disagreement or NULL empties the
    // interval before even the first page read.
    pub(super) fn agrees<'b>(&self, read: impl Fn(usize) -> ColumnKey<'b>) -> bool {
        self.same.iter().all(|c| match (read(self.key), read(*c)) {
            (ColumnKey::Word(a), ColumnKey::Word(b)) => a == b,
            (ColumnKey::Body(a), ColumnKey::Body(b)) => a == b,
            _ => false,
        })
    }

    fn new(
        plan: &'a SelectPlan,
        inner: usize,
        env: &EvalEnv<'a>,
        cover: Option<&'a IntegerCover>,
        seek: Seek<'a>,
        key: usize,
        same: Vec<usize>,
    ) -> Option<Self> {
        let rel = &plan.rels[inner];
        let snapshot = env.exec.relation_snap(rel.db.as_deref(), &rel.table_name);
        let table = snapshot.store(&rel.table_name);
        let mask = &plan.rel_masks[inner];
        let mut columns = Vec::new();
        let mut bodies = Vec::new();
        for (c, ty) in table.col_types().iter().enumerate() {
            if !mask[c] {
                continue;
            }
            if let Some(slot) = Payload::carried(ty) {
                if cover.is_some() {
                    return None;
                }
                bodies.push((c, slot));
            } else {
                columns.push((c, integer_slot(ty)?));
            }
        }
        let index = match seek {
            Seek::Secondary(ib) | Seek::Range(ib, _) => {
                Some(snapshot.index_store(&ib.name_key).index_probes())
            }
            _ => None,
        };
        let present = usize::from(matches!(seek, Seek::Secondary(_)));
        let operands = cover.map(|cover| {
            columns
                .iter()
                .map(|&(c, _)| cover.operand(c, present))
                .collect()
        });
        Some(Self {
            key,
            same,
            seek,
            filter: Tests::local(
                plan.pushed_local_filter(inner),
                table.col_types(),
                env.params,
            )?,
            table,
            height: table.height(),
            descent_fetches: table.descent_fetches(),
            mask,
            index,
            bound: KeyBound::default(),
            scratch: Vec::new(),
            columns,
            bodies,
            slots: table.index_slots(),
            operands,
        })
    }
    pub(super) fn path(&self) -> &'static str {
        if self.operands.is_some() {
            "scan/covering"
        } else if self.index.is_some() {
            "scan/index"
        } else {
            "scan/point"
        }
    }
    pub(super) fn append(
        &mut self,
        x: ColumnKey<'_>,
        right: &mut Input,
        m: &mut Meter,
        b: &mut Budget,
        prior: i64,
    ) -> Result<bool> {
        right.path = Some(self.path());
        let seek = &mut self.seek;
        let table = self.table;
        let slots = &mut self.slots;
        let scratch = &mut self.scratch;
        let columns = &self.columns;
        let operands = &self.operands;
        let inner_width = width(right.cols.len());
        let start = right.n;
        let initial = right.payload;
        let mut failed = false;
        let mut add = |m: &mut Meter, node: &crate::pmap::Node, at: usize| -> Result<bool> {
            if !self.bodies.is_empty() {
                let units = node.record_scan_units(at, table.shape(), table.cap(), self.mask);
                m.charge_block(units.pages, units.decompress);
            }
            let candidates = (right.n + 1 - start) as i64 * inner_width;
            // The ordinary PK spool first owns a temporary relation
            // row, then transfers ownership to the spillable input.
            if !b.phase_with(m, prior, &[candidates + right.payload - initial])
                || (!self.bodies.is_empty()
                    && !right.read_bodies(node, at, &self.bodies, true, |payload| {
                        b.phase_with(m, prior, &[candidates + payload - initial])
                    })?)
            {
                failed = true;
                return Ok(false);
            }
            m.charge(COSTS.storage_row_read);
            if let Some(ops) = operands {
                let parts = node.key_parts(at);
                for (&(c, _), op) in columns.iter().zip(ops) {
                    right.cols[c].push(op.read(parts)?);
                }
                m.charge(COSTS.index_cover);
            } else {
                for &(c, ty) in columns {
                    right.cols[c].push(node.integer_at(at, c, ty));
                }
            }
            right.scanned += 1;
            if !self.filter.0.is_empty() && !self.filter.passes(m, |c| (&*right, c, right.n))? {
                right.truncate(right.n);
                right.rejected += 1;
            } else {
                right.n += 1;
            }
            Ok(true)
        };
        match seek {
            Seek::Primary(ty) => {
                if x.encode_into(*ty, scratch).is_some() {
                    let hit = slots.lookup(scratch)?;
                    m.charge_fetch_block(self.height, 0, self.descent_fetches);
                    if let Some((node, at)) = hit {
                        add(m, node, at)?;
                    }
                }
            }
            Seek::Secondary(ib) | Seek::Range(ib, _) => {
                let ib = *ib;
                let prefix = if let Seek::Range(_, range) = seek {
                    range.take().map(|(bound, prefix)| {
                        self.bound = bound;
                        prefix
                    })
                } else {
                    ib.eq_cols[0].column_prefix_into(x, scratch, &mut self.bound)
                };
                if let Some(prefix) = prefix {
                    let index = self.index.as_mut().unwrap();
                    index.fold(&mut self.bound, INTEGER_BATCH, m, &mut |leaf, span, m| {
                        for at in span {
                            m.checkpoint()?;
                            if operands.is_some() {
                                if !add(m, leaf, at)? {
                                    return Ok(false);
                                }
                            } else {
                                let pk = ib.gather_key(
                                    leaf.key_into(at, scratch),
                                    prefix,
                                    table.shape().key_len,
                                );
                                let (node, slot) = slots.locate(pk)?;
                                m.charge_fetch_block(self.height, 0, 1);
                                if !add(m, node, slot)? {
                                    return Ok(false);
                                }
                            }
                        }
                        Ok(true)
                    })?;
                }
            }
        }

        // A transient oversized probe can be much larger than any
        // stored key. Do not retain its allocation for the whole edge.
        let limit = table.cap().c;
        if scratch.capacity() > limit {
            *scratch = Vec::new();
        }
        if self.bound.lo.as_ref().is_some_and(|v| v.capacity() > limit)
            || self.bound.hi.as_ref().is_some_and(|v| v.capacity() > limit)
        {
            self.bound = KeyBound::default();
        }
        Ok(!failed)
    }
}

pub(super) fn loops(
    plan: &SelectPlan,
    env: &EvalEnv,
    m: &mut Meter,
    b: &mut Budget,
    slots: &Slots,
) -> Result<Option<Produced>> {
    let bodies = &slots.bodies;
    let [edge] = plan.joins.as_slice() else {
        return Ok(None);
    };
    if matches!(edge.kind, JoinKind::Right | JoinKind::Full) {
        return Ok(None);
    }
    let Some(on) = Tests::bind(plan.join_on(0).iter(), bodies, env.params) else {
        return Ok(None);
    };
    let Some(filter) = Tests::bind(plan.post_join_filter().iter(), bodies, env.params) else {
        return Ok(None);
    };
    let driver = optimize::physical_rel_ordinal(plan, 0);
    let inner = 1 - driver;
    let rel = &plan.rels[inner];
    let cover = cover(plan, inner, env.exec);
    let mut dynamic = Lookup::bind(plan, inner, env, cover.as_ref());
    if dynamic.is_none() && plan.phys.rel_inl_bounds[inner].is_some() {
        return Ok(None);
    }
    // When only multiplicity survives a probe, reuse its columns for
    // the next seek. A post-join selection still needs per-pair sizes.
    let reuse = dynamic.is_some()
        && filter.0.is_empty()
        && !slots.required_after_join(plan)[rel.offset..rel.offset + rel.col_count].contains(&true);
    let mut inputs = [Input::default(), Input::default()];
    let mut scans = [0; 2];
    let mut prior = 0;
    for ri in 0..2 {
        if ri == inner && dynamic.is_some() {
            inputs[ri].cols = vec![vec![]; rel.col_count];
            inputs[ri].path = dynamic.as_ref().map(Lookup::path);
        } else {
            let start = m.accrued;
            let Some(input) = read(plan, ri, env, m, b, prior, None)? else {
                return Ok(None);
            };
            scans[ri] = m.accrued - start;
            prior = input.bytes();
            inputs[ri] = input;
        }
    }
    let mut pairs = Matches {
        inputs,
        split: plan.rels[1].offset,
        positions: Vec::new(),
    };
    let outer = &pairs.inputs[driver];
    let n = outer.n;
    let row = width(pairs.split + plan.rels[1].col_count);
    let running = if b.bounded {
        row * n as i64 + outer.payload
    } else {
        outer.bytes()
    };
    let static_bytes = pairs.inputs[inner].bytes();
    if b.bounded && !b.phase(m, &[outer.bytes(), static_bytes, running]) {
        return Ok(None);
    }
    let pair = |p, q| if driver == 0 { (p, q) } else { (q, p) };
    let mut joined = 0;
    for i in 0..n {
        m.checkpoint()?;
        let mut start = 0;
        let prior_bytes = pairs.inputs[inner].bytes();
        if let Some(lookup) = &mut dynamic {
            let [a, z] = &mut pairs.inputs;
            let (left, right) = if driver == 0 { (a, z) } else { (z, a) };
            let read = |c| left.key(c - plan.rels[driver].offset, i);
            let x = if lookup.agrees(read) {
                read(lookup.key)
            } else {
                ColumnKey::Null
            };
            let before = m.accrued;
            start = right.n;
            if !lookup.append(x, right, m, b, running + joined)? {
                return Ok(None);
            }
            scans[inner] += m.accrued - before;
        }
        let end = pairs.inputs[inner].n;
        let candidates = if dynamic.is_some() {
            pairs.inputs[inner].bytes() - prior_bytes
        } else {
            static_bytes
        };
        let mut accepted = start;
        for j in start..end {
            m.join_pair(dynamic.is_none())?;
            let p = pair(i, j);
            if !pairs.passes(p, &on, m)? {
                continue;
            }
            joined += row + pairs.inputs[driver].extra(i) + pairs.inputs[inner].extra(j);
            if !b.phase(m, &[running, candidates, joined]) {
                return Ok(None);
            }
            pairs.positions.push(if reuse {
                pair(i, usize::MAX)
            } else if dynamic.is_some() {
                pairs.inputs[inner].retain_at(accepted, j);
                pair(i, accepted)
            } else {
                p
            });
            accepted += 1;
        }
        if reuse {
            pairs.inputs[inner].truncate(0);
        } else if dynamic.is_some() && accepted != end {
            pairs.inputs[inner].truncate(accepted);
        }
        if accepted == start && matches!(edge.kind, JoinKind::Left) {
            joined += row + pairs.inputs[driver].extra(i);
            if !b.phase(m, &[running, candidates, joined]) {
                return Ok(None);
            }
            pairs.positions.push(pair(i, usize::MAX));
        }
    }
    Ok(Some(Produced {
        pairs,
        filter,
        scans,
        cost: m.accrued,
        joined,
        dynamic: dynamic.as_ref().map(Lookup::path),
    }))
}
