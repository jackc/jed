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
    let Some(c) = join.integer_source(inner) else {
        return Ok(None);
    };
    let Some(input) = read(plan, 0, env, m, b, 0, None)? else {
        return Ok(None);
    };
    let cost = m.accrued;
    let joined = input.bytes();
    let mut positions = Vec::new();
    let mut hits = 0;
    for i in 0..input.n {
        m.checkpoint()?;
        if anti {
            m.charge(operator_cost("not"));
            m.guard()?;
        }
        m.charge(COSTS.operator_eval);
        let found = join.probe_integer(inner, input.get(c, i), env, m)?;
        hits += i64::from(found);
        if found != anti {
            if b.bounded
                && !b.phase(
                    m,
                    &[
                        joined,
                        width(input.cols.len()) * (positions.len() + 1) as i64,
                    ],
                )
            {
                return Ok(None);
            }
            positions.push((i, usize::MAX));
        }
    }
    if join.is_indexed() {
        env.exec.observe_path("scan/covering", hits, 0, -1);
    }
    let pairs = Matches {
        split: input.cols.len(),
        inputs: [input, Input::default()],
        positions,
    };
    Ok(Some(Produced {
        pairs,
        scans: [cost, 0],
        cost,
        joined,
        dynamic: None,
    }))
}

enum Seek<'a> {
    Primary(ScalarType),
    Secondary(&'a IndexBound),
}

impl<'a> Seek<'a> {
    fn bind(bound: &'a ScanBound) -> Option<(Self, usize)> {
        match bound {
            ScanBound::Pk(p) if p.member_count == 1 && p.range.is_none() => {
                let [eq] = p.eq_cols.as_slice() else {
                    return None;
                };
                let [BoundSrc::Sibling(c)] = eq.srcs.as_slice() else {
                    return None;
                };
                (eq.col_type.is_integer()
                    && eq.host.is_none()
                    && eq.coll.is_none()
                    && eq.ranges.is_empty())
                .then_some((Self::Primary(eq.col_type), *c))
            }
            ScanBound::Index(b) if b.range.is_none() && b.endpoint.is_none() => {
                let [eq] = b.eq_cols.as_slice() else {
                    return None;
                };
                let [BoundSrc::Sibling(c)] = eq.srcs.as_slice() else {
                    return None;
                };
                (eq.col_type.is_integer() && eq.host.is_none() && eq.coll.is_none())
                    .then_some((Self::Secondary(b), *c))
            }
            _ => None,
        }
    }
}

pub(super) fn loops(
    plan: &SelectPlan,
    env: &EvalEnv,
    m: &mut Meter,
    b: &mut Budget,
) -> Result<Option<Produced>> {
    let [edge] = plan.joins.as_slice() else {
        return Ok(None);
    };
    if matches!(edge.kind, JoinKind::Right | JoinKind::Full) {
        return Ok(None);
    }
    let on = plan.join_on(0);
    if on
        .iter()
        .chain(plan.post_join_filter().iter())
        .any(|f| !f.conjuncts.iter().all(|e| comparison(e)))
    {
        return Ok(None);
    }
    let driver = optimize::physical_rel_ordinal(plan, 0);
    let inner = 1 - driver;
    let rel = &plan.rels[inner];
    let dynamic = if let Some(bound) = &plan.phys.rel_inl_bounds[inner] {
        let Some(seek) = Seek::bind(bound) else {
            return Ok(None);
        };
        if plan.pushed_filter(inner).is_some() {
            return Ok(None);
        }
        Some(seek)
    } else {
        None
    };
    let mut inputs = [Input::default(), Input::default()];
    let mut scans = [0; 2];
    let mut prior = 0;
    for ri in 0..2 {
        if ri == inner && dynamic.is_some() {
            inputs[ri].cols = vec![vec![]; rel.col_count];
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
    let inner_width = width(rel.col_count);
    let running = if b.bounded {
        row * n as i64
    } else {
        outer.bytes()
    };
    let static_bytes = pairs.inputs[inner].bytes();
    if b.bounded && !b.phase(m, &[outer.bytes(), static_bytes, running]) {
        return Ok(None);
    }
    let snapshot = env.exec.relation_snap(rel.db.as_deref(), &rel.table_name);
    let table = snapshot.store(&rel.table_name);
    let mask = &plan.rel_masks[inner];
    let columns: Vec<_> = table
        .col_types()
        .iter()
        .enumerate()
        .filter_map(|(c, t)| mask[c].then(|| (c, integer_slot(t).unwrap())))
        .collect();
    let mut slots = table.index_slots();
    let mut path = None;
    let index = match &dynamic {
        Some((Seek::Secondary(ib), _)) => Some(snapshot.index_store(&ib.name_key)),
        _ => None,
    };
    let cover = match &dynamic {
        Some((Seek::Secondary(ib), _)) => snapshot
            .table(&rel.table_name)
            .and_then(|t| IntegerCover::new(t, &ib.name_key, mask)),
        _ => None,
    };
    let operands = cover.as_ref().map(|cover| {
        columns
            .iter()
            .map(|&(c, _)| cover.operand(c, 1))
            .collect::<Vec<_>>()
    });
    if dynamic.is_some() {
        path = Some(if cover.is_some() {
            "scan/covering"
        } else if index.is_some() {
            "scan/index"
        } else {
            "scan/point"
        });
    }
    let pair = |p, q| if driver == 0 { (p, q) } else { (q, p) };
    let mut joined = 0;
    for i in 0..n {
        m.checkpoint()?;
        let mut start = 0;
        if let Some((seek, c)) = &dynamic {
            let x = pairs.inputs[driver].get(*c - plan.rels[driver].offset, i);
            let before = m.accrued;
            let right = &mut pairs.inputs[inner];
            start = right.n;
            let mut failed = false;
            let mut add = |m: &mut Meter, node: &crate::pmap::Node, at: usize| -> Result<bool> {
                let candidates = (right.n + 1 - start) as i64 * inner_width;
                // The ordinary PK spool first owns a temporary relation
                // row, then transfers ownership to the spillable input.
                if !b.phase(m, &[running, candidates, joined]) {
                    failed = true;
                    return Ok(false);
                }
                m.charge(COSTS.storage_row_read);
                if let Some(ops) = &operands {
                    let parts = node.key_parts(at);
                    for (&(c, _), op) in columns.iter().zip(ops) {
                        right.cols[c].push(op.read(parts)?);
                    }
                    m.charge(COSTS.index_cover);
                } else {
                    for &(c, ty) in &columns {
                        right.cols[c].push(node.integer_at(at, c, ty));
                    }
                }
                right.n += 1;
                right.scanned += 1;
                Ok(true)
            };
            match seek {
                Seek::Primary(ty) => {
                    if let Some(x) = x.filter(|&x| ty.in_range(x)) {
                        let hit = slots.lookup(&encode_int(*ty, x))?;
                        m.charge_fetch_block(table.height(), 0, table.descent_fetches());
                        if let Some((node, at)) = hit {
                            add(m, node, at)?;
                        }
                    }
                }
                Seek::Secondary(ib) => {
                    if let Some(bound) = x.and_then(|v| ib.eq_cols[0].integer_prefix(v)) {
                        let index = index.unwrap();
                        let prefix = 1 + ib.eq_cols[0].col_type.width_bytes();
                        let mut key = Vec::new();
                        m.charge_block(index.overlap_node_count(&bound), 0);
                        index.store_scan(bound, false).fold_prefix(
                            INTEGER_BATCH,
                            &mut |leaf, span| {
                                for at in span {
                                    m.checkpoint()?;
                                    if cover.is_some() {
                                        if !add(m, leaf, at)? {
                                            return Ok(false);
                                        }
                                    } else {
                                        let pk = ib.gather_key(
                                            leaf.key_into(at, &mut key),
                                            prefix,
                                            table.shape().key_len,
                                        );
                                        let (node, slot) = slots.locate(pk)?;
                                        m.charge_fetch_block(table.height(), 0, 1);
                                        if !add(m, node, slot)? {
                                            return Ok(false);
                                        }
                                    }
                                }
                                Ok(true)
                            },
                        )?;
                    }
                }
            }
            if failed {
                return Ok(None);
            }
            scans[inner] += m.accrued - before;
        }
        let end = pairs.inputs[inner].n;
        let candidates = if dynamic.is_some() {
            (end - start) as i64 * inner_width
        } else {
            static_bytes
        };
        let mut accepted = start;
        for j in start..end {
            m.join_pair(dynamic.is_none())?;
            let p = pair(i, j);
            if let Some(f) = &on
                && !pairs.passes(p, &f.conjuncts, m)?
            {
                continue;
            }
            joined += row;
            if !b.phase(m, &[running, candidates, joined]) {
                return Ok(None);
            }
            if dynamic.is_some() && accepted != j {
                for &(c, _) in &columns {
                    let col = &mut pairs.inputs[inner].cols[c];
                    col[accepted] = col[j];
                }
            }
            pairs.positions.push(if dynamic.is_some() {
                pair(i, accepted)
            } else {
                p
            });
            accepted += 1;
        }
        if dynamic.is_some() && accepted != end {
            let right = &mut pairs.inputs[inner];
            for &(c, _) in &columns {
                right.cols[c].truncate(accepted);
            }
            right.n = accepted;
        }
        if accepted == start && matches!(edge.kind, JoinKind::Left) {
            joined += row;
            if !b.phase(m, &[running, candidates, joined]) {
                return Ok(None);
            }
            pairs.positions.push(pair(i, usize::MAX));
        }
    }
    Ok(Some(Produced {
        pairs,
        scans,
        cost: m.accrued,
        joined,
        dynamic: path,
    }))
}
