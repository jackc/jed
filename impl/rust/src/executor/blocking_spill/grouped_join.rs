//! Stream grouped PK probes, with bounded partial counts and conditional sums (memory.md §6.6).
use super::*;
use std::collections::HashMap;

struct GroupProbe<'a> {
    inner: usize,
    on: usize,
    hash: &'a HashJoinPlan,
}

type Pair = [Option<i64>; 2];

// No calls or subqueries in a fold moved into the probe loop.
fn join_fold_operand(e: &RExpr) -> bool {
    match e {
        RExpr::Column(_) | RExpr::ConstInt(_, _) | RExpr::ConstNull => true,
        RExpr::Compare { lhs, rhs, .. } => join_fold_operand(lhs) && join_fold_operand(rhs),
        RExpr::Case { arms, els, .. } => {
            arms.iter()
                .all(|(c, r)| join_fold_operand(c) && join_fold_operand(r))
                && join_fold_operand(els)
        }
        _ => false,
    }
}

struct SumArm {
    slot: usize,
    matches: i64,
    zero: bool,
}

struct ConditionalSums {
    flag: usize,
    amount: usize,
    cost: i64,
    arms: Vec<SumArm>,
}

impl ConditionalSums {
    // The worst subtotal (4096 i64 values) fits in i128. None is distinct
    // from the seen zero contributed by an unselected ELSE 0.
    fn add(
        &self,
        totals: &mut [Option<i128>],
        node: &crate::pmap::Node,
        index: usize,
    ) -> Result<()> {
        let flag = node.col_at_resolved(index, self.flag)?;
        let mut amount = None;
        for arm in &self.arms {
            let total = &mut totals[arm.slot];
            if !matches!(flag, Value::Int(v) if v == arm.matches) {
                if arm.zero {
                    total.get_or_insert(0);
                }
                continue;
            }
            if amount.is_none() {
                amount = Some(node.col_at_resolved(index, self.amount)?);
            }
            if let Some(Value::Int(v)) = amount {
                *total.get_or_insert(0) += i128::from(v);
            }
        }
        Ok(())
    }
}

impl Engine {
    fn conditional_sums(
        &self,
        p: &SelectPlan,
        r: &PlanRel,
        cols: &[usize],
        size: i64,
    ) -> Option<ConditionalSums> {
        let driver = r.offset..r.offset + r.col_count;
        if p.agg_specs.len() > 8
            || p.group_sets[0]
                .key_cols
                .iter()
                .any(|k| driver.contains(k) && !cols.contains(&(k - r.offset)))
        {
            return None;
        }
        let mut source = None;
        let mut arms = Vec::new();
        for (slot, spec) in p.agg_specs.iter().enumerate() {
            match spec.plan {
                AggPlan::CountStar => continue,
                AggPlan::SumDecimal => (),
                AggPlan::SumInt if size <= i64::from(u32::MAX) => (),
                _ => return None,
            }
            let RExpr::Case {
                arms: cases,
                els,
                coerce_decimal: false,
            } = spec.operand.as_ref()?
            else {
                return None;
            };
            let [
                (
                    RExpr::Compare {
                        op: CmpOp::Eq,
                        lhs,
                        rhs,
                        ..
                    },
                    RExpr::Column(value),
                ),
            ] = cases.as_slice()
            else {
                return None;
            };
            let (RExpr::Column(test), RExpr::ConstInt(matches, _)) = (lhs.as_ref(), rhs.as_ref())
            else {
                return None;
            };
            let zero = match els.as_ref() {
                RExpr::ConstNull => false,
                RExpr::ConstInt(0, _) => true,
                _ => return None,
            };
            if !driver.contains(test) || !driver.contains(value) {
                return None;
            }
            let pair = (test - r.offset, value - r.offset);
            if *source.get_or_insert(pair) != pair {
                return None;
            }
            arms.push(SumArm {
                slot,
                matches: *matches,
                zero,
            });
        }
        let (flag, amount) = source?;
        let t = self.table_scoped(r.db.as_deref(), &r.table_name)?;
        if !t.columns[flag].ty.is_integer() || !t.columns[amount].ty.is_integer() {
            return None;
        }
        let cost = arms.len() as i64
            * (COSTS.operator_eval
                + operator_cost(CmpOp::Eq.op_name())
                + COSTS.aggregate_accumulate);
        Some(ConditionalSums {
            flag,
            amount,
            cost,
            arms,
        })
    }

    pub(super) fn resident_conditional_join(&self, p: &SelectPlan) -> bool {
        let Some(steps) = self.group_probes(p) else {
            return false;
        };
        let r = &p.rels[optimize::physical_rel_ordinal(p, 0)];
        let cols: Vec<_> = steps
            .iter()
            .map(|s| s.hash.keys[0].left - r.offset)
            .collect();
        let size = self
            .store_scoped(r.db.as_deref(), &r.table_name)
            .count()
            .unwrap_or(0);
        self.conditional_sums(p, r, &cols, size).is_some()
    }

    pub(in crate::executor) fn streams_grouped_join(&self, p: &SelectPlan) -> bool {
        self.blocking_spill_eligible(p) && self.group_probes(p).is_some()
    }

    fn group_probes<'a>(&self, p: &'a SelectPlan) -> Option<Vec<GroupProbe<'a>>> {
        let n = p.rels.len();
        if !(2..=3).contains(&n)
            || !p.is_agg
            || p.group_sets.len() != 1
            || p.group_sets[0].key_cols.is_empty()
            || !p.group_exprs.is_empty()
            || p.agg_specs.is_empty()
            || p.filter.get().is_some()
            || p.agg_specs.iter().any(|s| {
                !matches!(
                    s.plan,
                    AggPlan::CountStar | AggPlan::Count | AggPlan::SumInt | AggPlan::SumDecimal
                ) || s.operand.as_ref().is_some_and(|op| !join_fold_operand(op))
                    || s.filter.is_some()
                    || s.distinct
                    || s.order.is_some()
            })
            || p.rels.iter().enumerate().any(|(i, r)| {
                r.srf.is_some()
                    || r.cte.is_some()
                    || r.derived.is_some()
                    || r.lateral
                    || p.pushed_filter(i).is_some()
                    || p.phys.rel_bounds[i].is_some()
                    || p.phys.rel_inl_bounds[i].is_some()
            })
        {
            return None;
        }
        let driver = &p.rels[optimize::physical_rel_ordinal(p, 0)];
        let mut steps = Vec::new();
        for i in 0..n - 1 {
            let inner = optimize::physical_rel_ordinal(p, i + 1);
            let (on, hash) = if n == 2 {
                (0, p.phys.hash_join.as_ref()?)
            } else {
                let step = p.phys.join_steps.get(i)?;
                let &[on] = step.on_indices.as_slice() else {
                    return None;
                };
                (on, step.hash_join.as_ref()?)
            };
            let [k] = hash.keys.as_slice() else {
                return None;
            };
            if !matches!(p.joins[on].kind, JoinKind::Inner)
                || !matches!(p.join_on(on)?.conjuncts.as_slice(), [RExpr::Compare { .. }])
                || !k.ty.is_integer()
                || !(driver.offset..driver.offset + driver.col_count).contains(&k.left)
            {
                return None;
            }
            let r = &p.rels[inner];
            let pk = self
                .table_scoped(r.db.as_deref(), &r.table_name)?
                .pk_indices();
            if pk.len() != 1 || pk[0] + r.offset != k.right {
                return None;
            }
            steps.push(GroupProbe { inner, on, hash });
        }
        Some(steps)
    }

    pub(super) fn try_grouped_join(
        &self,
        p: &SelectPlan,
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<Option<RowSpool>> {
        let Some(steps) = self.group_probes(p) else {
            return Ok(None);
        };
        m.guard()?;
        self.grouped_join(p, steps, env, m).map(Some)
    }

    fn grouped_join(
        &self,
        p: &SelectPlan,
        steps: Vec<GroupProbe<'_>>,
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<RowSpool> {
        let driver = optimize::physical_rel_ordinal(p, 0);
        let r = &p.rels[driver];
        let mask = &p.rel_masks[driver];
        let mut scan_work = [0_i64; 3];
        let mut through = m.accrued;
        let mut join_work = [0_i64; 2];
        let mut join_rows = [0usize; 2];
        let mut tables = Vec::new();
        let mut cols = Vec::new();
        for (i, s) in steps.iter().enumerate() {
            cols.push(s.hash.keys[0].left - r.offset);
            let before = m.accrued;
            let input = self.scan_blocking_relation(p, s.inner, env, m)?;
            scan_work[s.inner] = m.accrued - before;
            let before = m.accrued;
            tables.push(SpillHashTable::build(
                self,
                s.hash,
                p.rels[s.inner].offset,
                0,
                &input,
                m,
            )?);
            join_work[i] = m.accrued - before;
        }
        let store = self.store_scoped(r.db.as_deref(), &r.table_name);
        let size = store.count().unwrap_or(0);
        let sums = self.conditional_sums(p, r, &cols, size);
        let slots = if sums.is_some() { p.agg_specs.len() } else { 0 };
        let max_entries = if sums.is_some() {
            4096
        } else if mask
            .iter()
            .enumerate()
            .any(|(c, &touched)| touched && !cols.contains(&c))
            || p.agg_specs
                .iter()
                .any(|s| !matches!(s.plan, AggPlan::CountStar))
        {
            0
        } else {
            32768
        };
        let entry_bytes = 256 + 32 * slots;
        let mut capacity =
            (self.session.work_mem / entry_bytes).min(size.min(max_entries) as usize);
        let row_cost = COSTS.storage_row_read + sums.as_ref().map_or(0, |s| s.cost);
        let mut charge = m.state_charge();
        while capacity > 0 && !charge.try_reserve_direct((capacity * entry_bytes) as i64) {
            capacity /= 2
        }
        let gs = &p.group_sets[0];
        let mut spill = LaneGroupSpill {
            groups: self.blocking_map(),
            keys: self.blocking_spool(),
        };
        let zone = &self.session.time_zone;
        let mut cache: HashMap<(usize, i64), (Row, i64)> = HashMap::new();
        let mut free = self.session.work_mem.min(1 << 20) as i64;
        let ons = p.join_ons();
        let mut row = super::super::exec_emit::place_physical_relation_row(p, driver, &Vec::new());
        let mut probe =
            |row: &mut Row, weight: i64, totals: &[Option<i128>], m: &mut Meter| -> Result<()> {
                m.checkpoint()?;
                let before = m.accrued;
                for (i, (step, table)) in steps.iter().zip(&tables).enumerate() {
                    let step_start = m.accrued;
                    let offset = p.rels[step.inner].offset;
                    let cache_key = match row[step.hash.keys[0].left] {
                        Value::Int(v) if capacity == 0 => Some((i, v)),
                        _ => None,
                    };
                    if let Some(k) = cache_key
                        && let Some((right, work)) = cache.get(&k)
                    {
                        row[offset..offset + right.len()].clone_from_slice(right);
                        m.charge(*work);
                        join_work[i] = join_work[i].saturating_add(*work);
                        join_rows[i] += weight as usize;
                        continue;
                    }
                    let mut matches = table.probe(row, m)?.into_reader()?;
                    let hit = if let Some(right) = matches.next()? {
                        row[offset..offset + right.len()].clone_from_slice(&right);
                        ons[step.on].as_ref().unwrap().eval_filter(row, env, m)?
                    } else {
                        false
                    };
                    drop(matches);
                    if hit
                        && let Some(k) = cache_key
                        && free >= 128
                    {
                        let right = &row[offset..offset + p.rels[step.inner].col_count];
                        let bytes = 128 + crate::memsize::row_bytes(right);
                        if bytes <= free && charge.try_reserve_direct(bytes) {
                            cache.insert(k, (right.to_vec(), m.accrued - step_start));
                            free -= bytes;
                        }
                    }
                    join_work[i] = join_work[i]
                        .saturating_add((m.accrued - step_start).saturating_mul(weight));
                    if !hit {
                        m.charge((m.accrued - before).saturating_mul(weight - 1));
                        return Ok(());
                    }
                    join_rows[i] += weight as usize;
                }
                let key: Vec<&Value> = gs.key_cols.iter().map(|&c| &row[c]).collect();

                charge_hash_keys(m, key.iter().copied())?;
                let mut state = spill.state(&key, &p.agg_specs, zone)?;
                for (si, spec) in p.agg_specs.iter().enumerate() {
                    if !totals.is_empty() && !matches!(spec.plan, AggPlan::CountStar) {
                        if let Some(v) = totals[si] {
                            let Value::Composite(packed) = &mut state[si + 1] else {
                                unreachable!()
                            };
                            match &mut packed[0] {
                                Value::Int(n) => *n += v as i64,
                                Value::Decimal(d) => {
                                    *d = d.add_uncapped(&Decimal::from_unscaled_i128(v, 0))
                                }
                                _ => unreachable!(),
                            }
                            packed[1] = Value::Bool(true);
                        }
                        continue;
                    }
                    m.charge(COSTS.aggregate_accumulate);
                    if matches!(spec.plan, AggPlan::CountStar) {
                        let Value::Composite(packed) = &mut state[si + 1] else {
                            unreachable!()
                        };
                        let Value::Int(count) = &mut packed[0] else {
                            unreachable!()
                        };
                        *count += weight;
                    } else {
                        let v = spec.operand.as_ref().unwrap().eval(row, env, m)?;
                        LaneGroupSpill::fold(&mut state, si, spec, v, zone, m)?;
                    }
                }
                m.charge((m.accrued - before).saturating_mul(weight - 1));
                spill.put(&key, state)
            };
        // Hash iteration never sets output order. Drain the insertion list.
        let mut positions: HashMap<Pair, usize> = HashMap::new();
        let mut batch: Vec<(Pair, i64)> = Vec::new();
        let mut totals = vec![None; capacity.max(1) * slots];
        let mut pending = 0;
        let mut flush = |batch: &mut Vec<(Pair, i64)>,
                         totals: &mut [Option<i128>],
                         row: &mut Row,
                         m: &mut Meter|
         -> Result<()> {
            if capacity == 0 {
                return probe(row, 1, &totals[..slots], m);
            }
            for (pos, (pair, weight)) in batch.drain(..).enumerate() {
                for (i, &col) in cols.iter().enumerate() {
                    row[r.offset + col] = pair[i].map_or(Value::Null, Value::Int);
                }
                let partial = &mut totals[pos * slots..(pos + 1) * slots];
                probe(row, weight, partial, m)?;
                partial.fill(None);
            }
            Ok(())
        };
        let bound = KeyBound::unbounded();
        let (pages, slabs) = store.overlap_scan_units(&bound, mask)?;
        scan_work[driver] = COSTS.value_decompress * slabs as i64 + COSTS.page_read * pages as i64;
        m.charge(scan_work[driver]);
        scan_work[driver] += size * COSTS.storage_row_read;
        let mut visit = |node: &crate::pmap::Node, i: usize| -> Result<()> {
            m.checkpoint()?;
            m.charge(row_cost);
            if capacity == 0 {
                if let Some(s) = &sums {
                    for &c in &cols {
                        row[r.offset + c] = node.col_at_resolved(i, c)?;
                    }
                    totals.fill(None);
                    s.add(&mut totals, node, i)?;
                    return flush(&mut batch, &mut totals, &mut row, m);
                }
                for (c, &touched) in mask.iter().enumerate() {
                    if touched {
                        row[r.offset + c] = node.col_at_resolved(i, c)?
                    }
                }
                return flush(&mut batch, &mut totals, &mut row, m);
            }
            let mut pair = [None; 2];
            for (j, &c) in cols.iter().enumerate() {
                pair[j] = match node.col_at_resolved(i, c)? {
                    Value::Int(v) => Some(v),
                    Value::Null => None,
                    _ => unreachable!(),
                };
            }
            let pos = *positions.entry(pair).or_insert_with(|| {
                batch.push((pair, 0));
                batch.len() - 1
            });
            batch[pos].1 += 1;
            if let Some(s) = &sums {
                s.add(&mut totals[pos * slots..(pos + 1) * slots], node, i)?;
                pending += 1;
            }
            if batch.len() == capacity || pending == 4096 {
                flush(&mut batch, &mut totals, &mut row, m)?;
                pending = 0;
                positions.clear();
            }
            Ok(())
        };
        let (visited, _, result) = store.fold_scan_masked(&bound, &mut visit);
        result?;
        if capacity > 0 {
            flush(&mut batch, &mut totals, &mut row, m)?;
        }
        m.guard()?;
        self.observe_path("join/aggregate", visited as i64, -1, -1);
        drop((positions, batch, totals, charge, tables, cache));
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            profile.observe_scan(driver, visited, visited);
            for i in 0..p.rels.len() {
                let ri = optimize::physical_rel_ordinal(p, i);
                profile.record_scan(
                    super::super::explain_exec::select_actual_rel_node(&p.rels[ri]),
                    scan_work[ri],
                    ri,
                    p,
                );
            }
            through = through.saturating_add(scan_work[driver]);
            for (i, (s, work)) in steps.iter().zip(join_work.iter()).enumerate() {
                through = through.saturating_add(scan_work[s.inner]);
                through = through.saturating_add(*work);
                profile
                    .record_meter("Hash Join".to_string(), through)
                    .emitted(join_rows[i]);
            }
        }
        let mut out = self.blocking_spool();
        let mut scan = spill.keys.into_reader()?;
        while let Some(key) = scan.next()? {
            m.charge(COSTS.state_entry);
            m.poll()?;
            let state = spill.groups.get(&key.iter().collect::<Vec<_>>())?.unwrap();
            let mut values: Row = gs
                .slot_src
                .iter()
                .map(|src| src.map_or(Value::Null, |j| key[j].clone()))
                .collect();
            for (spec, packed) in p.agg_specs.iter().zip(state.into_iter().skip(1)) {
                let Value::Composite(packed) = packed else {
                    unreachable!()
                };
                values.push(unpack_acc(spec, &packed, zone).finalize(Some(m))?);
            }
            for positions in &p.grouping_specs {
                values.push(Value::Int(grouping_value(positions, gs.mask)));
            }
            out.push(values)?;
        }
        Ok(out)
    }
}
