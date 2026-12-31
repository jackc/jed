//! Phase-preserving blocking execution over repeatable, bounded scratch spools.
mod grouped_join;
use super::*;
use crate::spill_buffer::{HashRows, HashRowsReader, RowSpool, StateMap};
use std::borrow::Cow;

impl SelectPlan {
    // Position and row traversal must agree on the lifetime of each prefix.
    pub(super) fn indexed_join_chain(&self) -> bool {
        let order = &self.phys.relation_order;
        (3..=64).contains(&order.len())
            && order.len() == self.rels.len()
            && self.phys.join_steps.len() + 1 == order.len()
            && order[1..]
                .iter()
                .all(|&i| self.phys.rel_inl_bounds[i].is_some())
            && self
                .rels
                .iter()
                .all(|r| !r.lateral && r.srf.is_none() && r.cte.is_none() && r.derived.is_none())
            && self
                .joins
                .iter()
                .all(|j| matches!(j.kind, JoinKind::Inner | JoinKind::Cross))
            && self.safe_join_ons()
            && self.filter.get().is_none_or(rewrite::pushdown_safe)
    }
}

impl Engine {
    pub(crate) fn bounded_whole_aggregate(&self, plan: &SelectPlan) -> bool {
        if plan.rels.len() != 1
            || plan.group_sets.len() != 1
            || !plan.group_sets[0].key_cols.is_empty()
        {
            return false;
        }
        let rel = &plan.rels[0];
        if rel.srf.is_some() || rel.derived.is_some() || rel.cte.is_some() {
            return false;
        }
        // A variable-width touched column no longer declines the columnar aggregate lane (packed-leaf.md
        // §11 Track A4), whose whole-table fold holds constant state.
        self.store_scoped(rel.db.as_deref(), &rel.table_name)
            .is_file_backed()
    }
    // Every spill structure charges its resident elements to the statement's query-memory account
    // (memory.md §6.6) and returns them on spill or when discarded — a spool or map feeding a stage is
    // discarded (dropped) when that stage completes.
    fn blocking_spool(&self) -> RowSpool {
        RowSpool::new(
            self.session.work_mem,
            self.spill.clone(),
            crate::cost::StateCharge::new(self.session.query_account()),
        )
    }
    /// A spool for the columnar lane's finished groups, which then take this lane's `ORDER BY` stage.
    pub(crate) fn blocking_group_spool(&self) -> RowSpool {
        self.blocking_spool()
    }
    fn blocking_map(&self) -> StateMap {
        StateMap::new(
            self.session.work_mem,
            self.spill.clone(),
            crate::cost::StateCharge::new(self.session.query_account()),
        )
    }
    pub(super) fn blocking_hash_rows(&self) -> HashRows {
        HashRows::new(
            self.session.work_mem,
            self.spill.clone(),
            crate::cost::StateCharge::new(self.session.query_account()),
        )
    }
    /// Spool a materialized relation's rows: they leave the Q1 row account and enter spool residency
    /// with their untouched slots NULLed (memory.md §5.3/§6.1).
    fn spool_materialized(
        &self,
        rows: Vec<Row>,
        mask: &[bool],
        meter: &mut Meter,
    ) -> Result<RowSpool> {
        meter.release_rows_masked(&rows, mask);
        let mut spool = self.blocking_spool();
        for mut row in rows {
            super::exec_scan::null_untouched(&mut row, mask);
            spool.push(row)?;
        }
        Ok(spool)
    }

    pub(crate) fn blocking_spill_eligible(&self, plan: &SelectPlan) -> bool {
        if self.session.work_mem == 0 || self.spill.is_none() {
            return self.resident_conditional_join(plan);
        }
        plan.is_agg
            || plan.distinct
            || plan.distinct_on > 0
            || plan.phys.hash_join.is_some()
            || !plan.phys.join_steps.is_empty()
    }

    /// Stream secondary join inputs directly into their spillable owner.
    /// Other producers keep the ordinary materialize-and-transfer contract.
    fn spool_relation(
        &self,
        plan: &SelectPlan,
        ri: usize,
        left: &[Value],
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<RowSpool> {
        let lateral = plan.rels[ri].lateral;
        let bound = plan.phys.rel_inl_bounds[ri]
            .as_ref()
            .or(plan.phys.rel_bounds[ri].as_ref());
        if let Some(ScanBound::Index(ib)) = bound
            && ib.endpoint.is_none()
            && plan.rels.len() > 1
            && !lateral
            && !plan.where_contradiction()
        {
            let mut spool = self.blocking_spool();
            let examined =
                self.gather_index_rows(plan, ri, ib, left, env, meter, None, &mut |row, _| {
                    spool.push(row)
                })?;
            if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                profile.observe_scan(ri, examined, spool.len());
            }
            return Ok(spool);
        }
        let mut extended;
        let outer = if lateral {
            extended = env.outer.to_vec();
            extended.push(left);
            &extended[..]
        } else {
            env.outer
        };
        let rows =
            self.materialize_rel(plan, ri, env.params, outer, left, env.rng, env.ctes, meter)?;
        self.spool_materialized(rows, &plan.rel_masks[ri], meter)
    }

    fn scan_blocking_relation(
        &self,
        plan: &SelectPlan,
        ri: usize,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<RowSpool> {
        let rel = &plan.rels[ri];
        if rel.srf.is_some()
            || rel.cte.is_some()
            || rel.derived.is_some()
            || !matches!(plan.phys.rel_bounds[ri], None | Some(ScanBound::Pk(_)))
        {
            return self.spool_relation(plan, ri, &[], env, meter);
        }
        let mut out = self.blocking_spool();
        let store = self.store_scoped(rel.db.as_deref(), &rel.table_name);
        let bound = match &plan.phys.rel_bounds[ri] {
            Some(ScanBound::Pk(bp)) => match build_key_bound(bp, env.params, env.outer, &[]) {
                Some(b) => b,
                None => {
                    meter.checkpoint()?;
                    if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                        profile.observe_scan(ri, 0, 0);
                    }
                    return Ok(out);
                }
            },
            None => KeyBound::unbounded(),
            _ => unreachable!("bounded relation eligibility"),
        };
        let mask = &plan.rel_masks[ri];
        let (pages, slabs) = store.overlap_scan_units(&bound, mask)?;
        meter.charge(COSTS.value_decompress * slabs as i64);
        meter.checkpoint()?;
        meter.charge(
            COSTS.page_read * pages as i64 + COSTS.index_fetch * store.point_fetches(&bound) as i64,
        );
        let pushed = plan.pushed_local_filter(ri);
        let width = store.col_types().len();
        let mut first = true;
        // Walk the bound reading only the touched columns, each resolved straight from its leaf
        // (the columnar lanes' walk, packed-leaf.md §11): an untouched column is not a SQL input to
        // this plan, so it is never reconstructed and enters the spool as NULL. The scan block was
        // charged above from the same bound and mask, so the charges are those of a full-row walk.
        let mut visit = |node: &crate::pmap::Node, i: usize| -> Result<()> {
            if !first {
                meter.checkpoint()?;
            }
            first = false;
            meter.charge(COSTS.storage_row_read);
            let mut row: Row = Vec::with_capacity(width);
            for c in 0..width {
                row.push(if mask.get(c) == Some(&true) {
                    node.col_at_resolved(i, c)?
                } else {
                    Value::Null
                });
            }
            // The relation's pushed WHERE conjuncts (planner.md §3.2), exactly as materialize_rel
            // runs them.
            if let Some(f) = pushed
                && !f.eval_filter(&row, env, meter)?
            {
                return Ok(());
            }
            out.push(row)?;
            Ok(())
        };
        let (visited, _, scanned) = store.fold_scan_masked(&bound, &mut visit);
        scanned?;
        self.observe_path("scan/row", visited as i64, visited as i64, -1);
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            profile.observe_scan(ri, visited, out.len());
        }
        if !first {
            meter.checkpoint()?;
        }
        Ok(out)
    }

    /// The bounded-spill lane's `ORDER BY` stage: decorate every row with its order-expression values
    /// and order keys (memory.md §6.6 element shapes), sort, and return the sorted rows as a spool.
    pub(crate) fn blocking_order(
        &self,
        plan: &SelectPlan,
        mut rows: RowSpool,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<RowSpool> {
        self.observe_path("sort/full", rows.len() as i64, -1, -1);
        crate::executor::charge_order_input(meter, plan, rows.len());
        // Finish expression evaluation for every row before collation decoration can fail.
        let mut decorated = self.blocking_spool();
        let mut scan = rows.into_reader()?;
        while let Some(mut row) = scan.next()? {
            meter.poll()?;
            let values = plan
                .order_exprs
                .iter()
                .map(|expr| expr.eval(&row, env, meter))
                .collect::<Result<Row>>()?;
            row.extend(values);
            decorated.push(row)?;
        }
        drop(scan);
        let mut scan = decorated.into_reader()?;
        let mut sorter = None;
        while let Some(mut row) = scan.next()? {
            meter.poll()?;
            let base = row.len();
            let order: Vec<_> = plan
                .order
                .iter()
                .enumerate()
                .map(
                    |(
                        i,
                        SortKey {
                            descending: d,
                            nulls_first: n,
                            ..
                        },
                    )| SortKey {
                        col: base + i,
                        descending: *d,
                        nulls_first: *n,
                        collation: None,
                    },
                )
                .collect();
            for SortKey {
                col: column,
                collation: coll,
                ..
            } in &plan.order
            {
                charge_sort_key(meter, &row[*column], coll.as_deref())?;
                let key = match (coll, &row[*column]) {
                    (Some(coll), v @ (Value::Text(_) | Value::Bpchar(_) | Value::Array(_))) => {
                        Value::Bytea(collation_sort_key(coll, v)?.expect("a non-NULL key"))
                    }
                    _ => row[*column].clone(),
                };
                row.push(key);
            }
            if sorter.is_none() {
                sorter = Some(self.new_sorter(&order));
            }
            sorter.as_mut().unwrap().push(row)?;
        }
        drop(scan);
        let sorter = sorter.unwrap_or_else(|| self.new_sorter(&[]));
        let mut sorted = sorter.finish()?;
        rows = self.blocking_spool();
        while let Some(row) = sorted.next()? {
            meter.poll()?;
            rows.push(row)?;
        }
        Ok(rows)
    }

    /// The bounded-spill lane. Its spill structures reserve without the meter in reach, so a rejected
    /// reservation is passed through [`Meter::cost_first`] here (memory.md §6.7).
    #[inline(never)]
    pub(crate) fn exec_blocking_spill(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Emitter> {
        let result = self.exec_blocking_spill_lane(plan, env, meter);
        meter.cost_first(result)
    }

    fn blocking_group_input(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<RowSpool> {
        use super::explain_exec::{select_actual_rel_node, select_actual_root_node};
        let root = select_actual_root_node(plan);
        let mut inputs = Vec::new();
        let mut rel_work = Vec::new();
        for ri in 0..plan.rels.len() {
            let before = meter.accrued;
            inputs.push(
                if plan.rels[ri].lateral || plan.phys.rel_inl_bounds[ri].is_some() {
                    self.blocking_spool()
                } else {
                    self.scan_blocking_relation(plan, ri, env, meter)?
                },
            );
            rel_work.push(meter.accrued - before);
        }
        let mut rows = if plan.rels.len() >= 2 {
            self.blocking_join_steps(
                plan,
                &mut inputs,
                env,
                &mut rel_work,
                plan.rels.len() - 1,
                meter,
            )?
        } else if inputs.is_empty() {
            let mut rows = self.blocking_spool();
            rows.push(Vec::new())?;
            rows
        } else {
            inputs.remove(0)
        };
        drop(inputs);
        let order = if plan.phys.relation_order.len() == plan.rels.len() {
            plan.phys.relation_order.clone()
        } else {
            (0..plan.rels.len()).collect()
        };
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            for ri in order {
                let node = select_actual_rel_node(&plan.rels[ri]);
                if root != node {
                    profile.record_scan(node, rel_work[ri], ri, plan);
                }
            }
            if plan.rels.len() > 1 {
                let node = if plan.phys.hash_join.is_some()
                    || plan
                        .phys
                        .join_steps
                        .last()
                        .is_some_and(|s| s.hash_join.is_some())
                {
                    "Hash Join"
                } else {
                    "Nested Loop"
                };
                if root != node {
                    profile
                        .record_meter(node.to_string(), meter.accrued)
                        .emitted(rows.len());
                }
            }
        }
        // After a pushdown only the residual remains (planner.md §3.2).
        let filter = plan.post_join_filter();
        if filter.is_some() {
            self.observe_path("filter/row", rows.len() as i64, 0, 0);
        }
        if filter.is_some() || meter.query_memory_active() || meter.has_cancellation() {
            let mut filtered = self.blocking_spool();
            let mut scan = rows.into_reader()?;
            while let Some(row) = scan.next()? {
                meter.poll()?;
                if match &filter {
                    Some(f) => f.eval_filter(&row, env, meter)?,
                    None => true,
                } {
                    filtered.push(row)?;
                }
            }
            drop(scan);
            rows = filtered;
        }
        if filter.is_some()
            && root != "Filter"
            && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
        {
            profile
                .record_meter("Filter".to_string(), meter.accrued)
                .emitted(rows.len());
        }
        if plan.has_window && !plan.is_agg {
            rows = self.blocking_window(plan, rows, env, meter)?;
        }
        if plan.is_agg {
            self.observe_row_fold(!plan.group_keys.is_empty(), rows.len());
            rows = self.blocking_aggregate(plan, rows, env, meter)?;
        }
        Ok(rows)
    }

    fn exec_blocking_spill_lane(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Emitter> {
        if let Some(em) = outline(|| pipeline::resident::attempt(plan, env, meter))? {
            return Ok(em);
        }
        if plan.phys.join_pk_ordered {
            return self.exec_blocking_topn(plan, env, meter);
        }
        use super::explain_exec::select_actual_root_node;
        let root = select_actual_root_node(plan);
        let mut rows = if let Some(rows) = self.try_grouped_join(plan, env, meter)? {
            rows
        } else {
            self.blocking_group_input(plan, env, meter)?
        };
        if plan.is_agg {
            if plan.having.is_some() {
                rows = self.blocking_having(plan, rows, env, meter)?;
            }
            if root != "Aggregate"
                && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
            {
                profile
                    .record_meter("Aggregate".to_string(), meter.accrued)
                    .emitted(rows.len());
            }
            if plan.has_window {
                rows = self.blocking_window(plan, rows, env, meter)?;
            }
        }
        let distinct_order = plan.distinct_order();
        let mut prior_sort = None;
        if !plan.order.is_empty()
            && distinct_order.is_none()
            && !(plan.has_window && plan.phys.pk_ordered)
        {
            let before = meter.accrued;
            rows = self.blocking_order(plan, rows, env, meter)?;
            if plan.distinct {
                prior_sort = Some(meter.accrued - before);
            } else if root != "Sort"
                && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
            {
                profile
                    .record_meter("Sort".to_string(), meter.accrued)
                    .sorted(plan, rows.len());
            }
        }
        if plan.distinct_on > 0 {
            // DISTINCT ON (grammar.md §11.1): the sorted spool keeps the first row of each run of
            // equal dedup keys. Only the previous survivor's key values are held.
            let keys = &plan.order[..plan.distinct_on];
            let mut kept = self.blocking_spool();
            let mut prev: Option<Row> = None;
            let mut scan = rows.into_reader()?;
            while let Some(row) = scan.next()? {
                meter.poll()?;
                let same = prev.as_ref().is_some_and(|p| {
                    keys.iter().zip(p).all(
                        |(
                            SortKey {
                                col: idx,
                                descending: d,
                                nulls_first: n,
                                ..
                            },
                            v,
                        )| {
                            key_cmp(v, &row[*idx], *d, *n) == std::cmp::Ordering::Equal
                        },
                    )
                });
                if same {
                    continue;
                }
                prev = Some(
                    keys.iter()
                        .map(|SortKey { col: idx, .. }| row[*idx].clone())
                        .collect(),
                );
                kept.push(row)?;
            }
            rows = kept;
            if root != "Distinct"
                && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
            {
                profile
                    .record_meter("Distinct".to_string(), meter.accrued)
                    .emitted(rows.len());
            }
        }
        let mode = if plan.distinct {
            let mut seen = self.blocking_map();
            let mut distinct = self.blocking_spool();
            let mut scan = rows.into_reader()?;
            while let Some(row) = scan.next()? {
                meter.poll()?;
                let out = plan.distinct_projection(row, env, meter)?;
                charge_hash_keys(meter, &out)?;
                if seen.insert(&out.iter().collect::<Vec<_>>())? {
                    meter.charge(COSTS.state_entry);
                    distinct.push(out)?;
                }
            }
            rows = distinct;
            self.record_distinct(plan, meter, rows.len(), prior_sort);
            EmitMode::Identity
        } else {
            EmitMode::Project
        };
        if let Some(order) = distinct_order {
            crate::executor::charge_order_input(meter, plan, rows.len());
            // Direct keys already live in the projected row. Spill that
            // exact tuple at every stage (memory.md §6.6).
            let mut sorter = self.new_sorter(&order);
            let mut scan = rows.into_reader()?;
            while let Some(row) = scan.next()? {
                meter.poll()?;
                charge_sort_keys(meter, &row, &order)?;
                sorter.push(row)?;
            }
            drop(scan);
            let mut sorted = sorter.finish()?;
            rows = self.blocking_spool();
            while let Some(row) = sorted.next()? {
                meter.poll()?;
                rows.push(row)?;
            }
            self.record_actual_parent(plan, "Sort", meter.accrued, rows.len());
        }
        let len = rows.len();
        let start = plan.offset.unwrap_or(0).min(len as i64) as usize;
        let remaining = plan
            .limit
            .map_or(len - start, |n| n.min((len - start) as i64) as usize);
        let mut rows = rows.into_reader()?;
        for _ in 0..start {
            rows.next()?;
        }
        Ok(Emitter::Spool {
            rows,
            remaining,
            mode,
            charged: false,
        })
    }

    fn exec_blocking_topn(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Emitter> {
        use super::explain_exec::{select_actual_rel_node, select_actual_root_node};
        let start_cost = meter.accrued;
        let n = plan.rels.len();
        let nway = n >= 3;
        let order: Vec<_> = if plan.phys.relation_order.len() == n {
            plan.phys.relation_order.clone()
        } else {
            (0..n).collect()
        };
        let scan_order: Vec<_> = if nway {
            (0..n).collect()
        } else {
            order.clone()
        };
        let mut inputs: Vec<_> = (0..n).map(|_| self.blocking_spool()).collect();
        let mut rel_work = vec![0i64; n];
        let mut driver = self.ordered_probe_driver(plan, meter)?;
        if driver.is_some() {
            rel_work[order[0]] = meter.accrued - start_cost;
        }
        for ri in scan_order {
            if driver.is_some() && ri == order[0] {
                continue;
            }
            if plan.rels[ri].lateral || plan.phys.rel_inl_bounds[ri].is_some() {
                continue;
            }
            let before = meter.accrued;
            inputs[ri] = self.scan_blocking_relation(plan, ri, env, meter)?;
            rel_work[ri] = meter.accrued - before;
        }
        let rows = self.blocking_join_steps(plan, &mut inputs, env, &mut rel_work, n - 2, meter)?;
        let inner = order[n - 1];
        let hash = if nway {
            plan.phys.join_steps[n - 2].hash_join.as_ref()
        } else {
            plan.phys.hash_join.as_ref()
        };
        let on_indices = if nway {
            plan.phys.join_steps[n - 2].on_indices.clone()
        } else {
            vec![0]
        };
        let table = if nway || plan.limit != Some(0) {
            hash.map(|hash| {
                SpillHashTable::build(
                    self,
                    hash,
                    plan.rels[inner].offset,
                    0,
                    &inputs[inner],
                    meter,
                )
            })
            .transpose()?
        } else {
            None
        };
        if table.is_some() {
            inputs[inner] = self.blocking_spool();
        }
        let mut output = self.blocking_spool();
        let mut filter_work = 0i64;
        let mut output_work = 0i64;
        let mut passed = 0i64;
        let (mut probes, mut joined) = (0usize, 0usize);
        // After a pushdown only the residual WHERE remains over the joined rows (planner.md §3.2).
        let post_join_filter = plan.post_join_filter();
        // Each join evaluates only its residual ON after an ON pushdown (planner.md §3.3).
        let join_ons = plan.join_ons();
        if plan.limit != Some(0) {
            let mut scan = rows.into_reader()?;
            'probe: loop {
                let left = if let Some(source) = driver.as_mut() {
                    let Some(row) =
                        Self::next_probe_driver(source, &plan.rel_masks[order[0]], meter)?
                    else {
                        break;
                    };
                    rel_work[order[0]] += COSTS.storage_row_read;
                    super::exec_emit::place_physical_relation_row(plan, order[0], &row)
                } else if let Some(left) = scan.next()? {
                    left
                } else {
                    break;
                };
                probes += 1;
                let mut candidates = if plan.phys.rel_inl_bounds[inner].is_some() {
                    let before = meter.accrued;
                    let generated = self.spool_relation(plan, inner, &left, env, meter)?;
                    rel_work[inner] += meter.accrued - before;
                    generated.into_reader()?
                } else if let Some(table) = &table {
                    table.probe(&left, meter)?.into_reader()?
                } else {
                    inputs[inner].reader()?
                };
                while let Some(right) = candidates.next()? {
                    meter
                        .join_pair(table.is_none() && plan.phys.rel_inl_bounds[inner].is_none())?;
                    let mut combined = left.clone();
                    let offset = plan.rels[inner].offset;
                    combined[offset..offset + right.len()].clone_from_slice(&right);
                    let mut keep = true;
                    for &oi in &on_indices {
                        if let Some(on) = &join_ons[oi]
                            && !on.eval_filter(&combined, env, meter)?
                        {
                            keep = false;
                            break;
                        }
                    }
                    if !keep {
                        continue;
                    }
                    joined += 1;
                    if let Some(filter) = &post_join_filter {
                        let before = meter.accrued;
                        keep = filter.eval_filter(&combined, env, meter)?;
                        filter_work += meter.accrued - before;
                        if !keep {
                            continue;
                        }
                    }
                    passed += 1;
                    if passed <= plan.offset.unwrap_or(0) {
                        continue;
                    }
                    meter.checkpoint()?;
                    let before = meter.accrued;
                    meter.charge(COSTS.row_produced);
                    let projected = plan
                        .projections
                        .iter()
                        .map(|p| p.eval(&combined, env, meter))
                        .collect::<Result<Row>>()?;
                    output_work += meter.accrued - before;
                    output.push(projected)?;
                    if plan.limit.is_some_and(|limit| output.len() as i64 >= limit) {
                        break 'probe;
                    }
                }
            }
        }
        self.observe_join(
            table.is_some(),
            plan.phys.rel_inl_bounds[inner].is_some(),
            probes,
        );
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            let root = select_actual_root_node(plan);
            if driver.is_some() {
                profile.observe_scan(order[0], probes, probes);
            }
            for ri in order {
                let node = select_actual_rel_node(&plan.rels[ri]);
                if nway || root != node {
                    profile.record_scan(node, rel_work[ri], ri, plan);
                }
            }
            let join = if hash.is_some() {
                "Hash Join"
            } else {
                "Nested Loop"
            };
            let through_join = meter.accrued - start_cost - filter_work - output_work;
            if nway || root != join {
                profile
                    .record_parent(join.to_string(), through_join)
                    .streaming_join(joined, hash.is_some(), table.is_some(), probes);
            }
            if post_join_filter.is_some() && (nway || root != "Filter") {
                profile
                    .record_parent("Filter".to_string(), through_join + filter_work)
                    .rows(joined, passed as usize);
            }
        }
        let remaining = output.len();
        Ok(Emitter::Spool {
            rows: output.into_reader()?,
            remaining,
            mode: EmitMode::Identity,
            charged: true,
        })
    }

    fn blocking_window(
        &self,
        plan: &SelectPlan,
        rows: RowSpool,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<RowSpool> {
        // Window partition state remains an upstream materialization owner. Other blocking stages
        // resume bounded processing as soon as the window releases its complete row buffer.
        // While materialized it is a query-memory row buffer (memory.md §5.1): pre-projection rows
        // under the touched mask, or projected-shape group rows for a grouped window.
        let mask = if plan.is_agg {
            Vec::new()
        } else {
            plan.memory_mask(meter)
        };
        let mut scan = rows.into_reader()?;
        let mut materialized = Vec::new();
        while let Some(row) = scan.next()? {
            meter.admit_row_masked(&row, &mask)?;
            materialized.push(row);
        }
        apply_window_stage(
            &mut materialized,
            &plan.window_specs,
            &plan.window_keys,
            env,
            meter,
        )?;
        if plan.phys.pk_reverse {
            materialized.reverse();
        }
        meter.release_rows_masked(&materialized, &mask);
        let mut out = self.blocking_spool();
        for row in materialized {
            out.push(row)?;
        }
        self.record_actual_parent(plan, "Window", meter.accrued, out.len());
        Ok(out)
    }

    /// Depth-first traversal of an all-indexed inner chain (memory.md §6.6).
    /// Each open reader owns its spool and charge. The scratch row holds
    /// only the current path, and only a completed path enters the result.
    fn indexed_join_chain(
        &self,
        plan: &SelectPlan,
        driver: RowSpool,
        env: &EvalEnv,
        rel_work: &mut [i64],
        meter: &mut Meter,
    ) -> Result<RowSpool> {
        let order = &plan.phys.relation_order;
        let ons = plan.join_ons();
        let mut row = super::exec_emit::place_physical_relation_row(plan, order[0], &Vec::new());
        let mut stack = Vec::with_capacity(order.len());
        let driver_count = driver.len();
        stack.push(driver.into_reader()?);
        let mut out = self.blocking_spool();
        let mut prefix = meter.accrued;
        let mut counts = vec![0usize; order.len()];
        counts[0] = driver_count;
        let mut on_work = vec![0i64; order.len()];
        'path: while !stack.is_empty() {
            let depth = stack.len() - 1;
            let rel = &plan.rels[order[depth]];
            let slots = &mut row[rel.offset..rel.offset + rel.col_count];
            let Some(mut values) = stack[depth].next()? else {
                slots.fill(Value::Null);
                stack.pop();
                continue;
            };
            slots.swap_with_slice(&mut values);
            drop(values);
            if depth != 0 {
                meter.join_pair(false)?;
                let before = meter.accrued;
                for &i in &plan.phys.join_steps[depth - 1].on_indices {
                    if let Some(on) = &ons[i]
                        && !on.eval_filter(&row, env, meter)?
                    {
                        on_work[depth] += meter.accrued - before;
                        continue 'path;
                    }
                }
                on_work[depth] += meter.accrued - before;
                counts[depth] += 1;
            }
            if depth + 1 == order.len() {
                out.push(row.clone())?;
                continue;
            }
            let inner = order[depth + 1];
            let before = meter.accrued;
            let matches = self.spool_relation(plan, inner, &row, env, meter)?;
            rel_work[inner] += meter.accrued - before;
            stack.push(matches.into_reader()?);
        }
        for &probes in &counts[..order.len() - 1] {
            self.observe_join(false, true, probes);
        }
        // The caller records the last join. Reconstruct the logical
        // intermediate prefixes independently of physical interleaving.
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            for depth in 1..order.len() - 1 {
                prefix += rel_work[order[depth]] + on_work[depth];
                profile
                    .record_meter("Nested Loop".into(), prefix)
                    .emitted(counts[depth]);
            }
        }
        Ok(out)
    }

    fn blocking_join_steps(
        &self,
        plan: &SelectPlan,
        inputs: &mut [RowSpool],
        env: &EvalEnv,
        rel_work: &mut [i64],
        count: usize,
        meter: &mut Meter,
    ) -> Result<RowSpool> {
        let physical = plan.phys.relation_order.len() == plan.rels.len()
            && (plan.rels.len() == 2 || plan.phys.join_steps.len() + 1 == plan.rels.len());
        let order: Vec<_> = if physical {
            plan.phys.relation_order.clone()
        } else {
            (0..plan.rels.len()).collect()
        };
        let driver = order[0];
        if physical && count + 1 == order.len() && plan.indexed_join_chain() {
            let input = std::mem::replace(&mut inputs[driver], self.blocking_spool());
            return self.indexed_join_chain(plan, input, env, rel_work, meter);
        }
        // Each join evaluates only its residual ON after an ON pushdown (planner.md §3.3).
        let join_ons = plan.join_ons();
        let mut rows = self.blocking_spool();
        let mut scan = inputs[driver].reader()?;
        while let Some(row) = scan.next()? {
            rows.push(super::exec_emit::place_physical_relation_row(
                plan, driver, &row,
            ))?;
        }
        drop(scan);
        inputs[driver] = self.blocking_spool();
        for position in 0..count {
            let inner = order[position + 1];
            let on_indices = if physical && plan.rels.len() >= 3 {
                plan.phys.join_steps[position].on_indices.clone()
            } else {
                vec![position]
            };
            let hash = if physical && plan.rels.len() >= 3 {
                plan.phys.join_steps[position].hash_join.as_ref()
            } else if position == 0 {
                plan.phys.hash_join.as_ref()
            } else {
                None
            };
            self.observe_join(
                hash.is_some(),
                plan.phys.rel_inl_bounds[inner].is_some(),
                rows.len(),
            );
            let table = hash
                .map(|hash| {
                    SpillHashTable::build(
                        self,
                        hash,
                        plan.rels[inner].offset,
                        0,
                        &inputs[inner],
                        meter,
                    )
                })
                .transpose()?;
            let emit_left = on_indices
                .iter()
                .any(|&i| matches!(plan.joins[i].kind, JoinKind::Left | JoinKind::Full));
            let emit_right = on_indices
                .iter()
                .any(|&i| matches!(plan.joins[i].kind, JoinKind::Right | JoinKind::Full));
            if table.is_some() && !emit_right {
                inputs[inner] = self.blocking_spool();
            }
            let mut right_matches = self.blocking_map();
            let mut next = self.blocking_spool();
            let mut scan = rows.into_reader()?;
            while let Some(left) = scan.next()? {
                let mut candidates =
                    if plan.rels[inner].lateral || plan.phys.rel_inl_bounds[inner].is_some() {
                        let before = meter.accrued;
                        let generated = self.spool_relation(plan, inner, &left, env, meter)?;
                        rel_work[inner] += meter.accrued - before;
                        generated.into_reader()?
                    } else if let Some(table) = &table {
                        table.probe(&left, meter)?.into_reader()?
                    } else {
                        inputs[inner].reader()?
                    };
                let mut matched = false;
                let mut ordinal = 0i64;
                while let Some(right) = candidates.next()? {
                    meter
                        .join_pair(table.is_none() && plan.phys.rel_inl_bounds[inner].is_none())?;
                    let mut combined = left.clone();
                    let offset = plan.rels[inner].offset;
                    combined[offset..offset + right.len()].clone_from_slice(&right);
                    let mut keep = true;
                    for &on_index in &on_indices {
                        if let Some(predicate) = &join_ons[on_index]
                            && !predicate.eval_filter(&combined, env, meter)?
                        {
                            keep = false;
                            break;
                        }
                    }
                    if keep {
                        next.push(combined)?;
                        matched = true;
                        if emit_right {
                            right_matches.insert(&[&Value::Int(ordinal)])?;
                        }
                    }
                    ordinal += 1;
                }
                if emit_left && !matched {
                    next.push(left)?;
                }
            }
            if emit_right {
                let mut right = inputs[inner].reader()?;
                let mut ordinal = 0i64;
                while let Some(row) = right.next()? {
                    if right_matches.get(&[&Value::Int(ordinal)])?.is_none() {
                        next.push(super::exec_emit::place_physical_relation_row(
                            plan, inner, &row,
                        ))?;
                    }
                    ordinal += 1;
                }
            }
            rows = next;
            inputs[inner] = self.blocking_spool();
            if position + 2 < order.len()
                && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
            {
                profile
                    .record_meter(
                        if hash.is_some() {
                            "Hash Join"
                        } else {
                            "Nested Loop"
                        }
                        .to_string(),
                        meter.accrued
                            - order[position + 2..]
                                .iter()
                                .map(|&i| rel_work[i])
                                .sum::<i64>(),
                    )
                    .emitted(rows.len());
            }
        }
        Ok(rows)
    }

    fn blocking_aggregate(
        &self,
        plan: &SelectPlan,
        mut rows: RowSpool,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<RowSpool> {
        if !plan.group_exprs.is_empty() {
            let mut decorated = self.blocking_spool();
            let mut scan = rows.into_reader()?;
            while let Some(mut row) = scan.next()? {
                meter.checkpoint()?;
                for ge in &plan.group_exprs {
                    let v = ge.eval(&row, env, meter)?;
                    row.push(v);
                }
                decorated.push(row)?;
            }
            rows = decorated;
        }
        let mut output = self.blocking_spool();
        let zone = &env.exec.session.time_zone;
        // Each aggregate's fresh packed tuple, built once: a new group clones them.
        let templates: Vec<Row> = plan
            .agg_specs
            .iter()
            .map(|s| pack_acc(Acc::from_spec(s, zone)))
            .collect();
        // The aggregates whose packed size can change as they fold: an in-place fold measures only
        // these (memory.md §6.6.2).
        let variable: Vec<usize> = (0..plan.agg_specs.len())
            .filter(|&si| !packed_fixed_size(&plan.agg_specs[si]))
            .collect();
        let measure_variable = |state: &Row| -> i64 {
            variable
                .iter()
                .map(|&si| crate::memsize::value_bytes(&state[si + 1]))
                .sum()
        };
        for gset in &plan.group_sets {
            let mut groups = self.blocking_map();
            let mut keys = self.blocking_spool();
            let mut seen = self.blocking_map();
            let mut unique = self.blocking_map();
            let mut collections = self.blocking_hash_rows();
            let fresh = |ordinal: usize| -> Row {
                let mut state = Vec::with_capacity(1 + templates.len());
                state.push(Value::Int(ordinal as i64));
                state.extend(templates.iter().map(|t| Value::Composite(t.clone())));
                state
            };
            if gset.key_cols.is_empty() {
                groups.put(&[], fresh(0))?;
                keys.push(Vec::new())?;
            }
            rows.each(|row| {
                meter.checkpoint()?;
                // The group key is the row's own key slots: an existing group is found without
                // copying them, and only a new group's key is copied (into the key spool and the map).
                let key: Vec<&Value> = gset.key_cols.iter().map(|&k| &row[k]).collect();
                charge_hash_keys(meter, key.iter().copied())?;
                // While the map is resident the stored state is folded in place and committed with
                // put's charge (memory.md §6.6.2); once it has spilled, the state is got and put.
                let slot = groups.resident_slot(&key);
                let mut loaded: Row = Vec::new();
                let (state, at, new) = match slot {
                    Some(Ok(at)) => (groups.resident_value_mut(at), Some(at), false),
                    Some(Err(hash)) => {
                        meter.charge(COSTS.state_entry);
                        let state = fresh(keys.len());
                        let owned: Row = key.iter().map(|v| (*v).clone()).collect();
                        keys.push(owned.clone())?;
                        let at = groups.insert_resident(hash, owned, state);
                        (groups.resident_value_mut(at), Some(at), true)
                    }
                    None => {
                        loaded = match groups.get(&key)? {
                            Some(state) => state,
                            None => {
                                meter.charge(COSTS.state_entry);
                                let state = fresh(keys.len());
                                keys.push(key.iter().map(|v| (*v).clone()).collect())?;
                                state
                            }
                        };
                        (&mut loaded, None, false)
                    }
                };
                let before = if at.is_some() && !new {
                    measure_variable(state)
                } else {
                    0
                };
                let Value::Int(group) = state[0] else {
                    unreachable!()
                };
                for (si, spec) in plan.agg_specs.iter().enumerate() {
                    if let Some(f) = &spec.filter
                        && !f.eval(row, env, meter)?.is_true()
                    {
                        continue;
                    }
                    meter.charge(COSTS.aggregate_accumulate);
                    let owner = group as u64 * plan.agg_specs.len() as u64 + si as u64;
                    if let Some(hp) = &spec.hypo {
                        let mut tuple = Vec::with_capacity(hp.keys.len());
                        for (k, sort) in hp.keys.iter().zip(&hp.sorts) {
                            let v = k.eval(row, env, meter)?;
                            charge_sort_key(meter, &v, sort.collation.as_deref())?;
                            tuple.push(v);
                        }
                        collections.push(owner, tuple)?;
                        continue;
                    }
                    let v = match &spec.operand {
                        Some(op) => op.eval(row, env, meter)?,
                        None => Value::Null,
                    };
                    // An in-aggregate ORDER BY's keys follow the argument (aggregates.md §22).
                    let tuple = match &spec.order {
                        Some(order) => Some(agg_order_tuple(order, v.clone(), row, env, meter)?),
                        None => None,
                    };
                    if spec.distinct {
                        if matches!(v, Value::Null) && !spec.distinct_keeps_null() {
                            continue;
                        }
                        charge_hash_key(meter, &v)?;
                        if !seen.insert(&[&Value::Int(group), &Value::Int(si as i64), &v])? {
                            continue;
                        }
                        meter.charge(COSTS.state_entry);
                    }
                    // An ordered aggregate spools its `[keys…, argument]` tuple; finalize sorts and
                    // folds them.
                    if let Some(tuple) = tuple {
                        collections.push(owner, tuple)?;
                        continue;
                    }
                    let Value::Composite(packed) = &mut state[si + 1] else {
                        unreachable!()
                    };
                    let mut acc = unpack_acc(spec, packed, zone);
                    fold_spilled_value(
                        &mut acc,
                        v,
                        meter,
                        &mut unique,
                        &[Value::Int(group), Value::Int(si as i64)],
                        &mut collections,
                        owner,
                        Some(AggSession {
                            exec: env.exec,
                            rng: env.rng,
                        }),
                    )?;
                    repack_acc(acc, packed);
                }
                match at {
                    Some(at) => {
                        let grown = if new {
                            0
                        } else {
                            measure_variable(state) - before
                        };
                        groups.commit(at, new, grown)?;
                    }
                    None => groups.put(&key, loaded)?,
                }
                Ok(())
            })?;
            let mut key_scan = keys.into_reader()?;
            while let Some(key) = key_scan.next()? {
                let state = groups.get(&key.iter().collect::<Vec<_>>())?.unwrap();
                let Value::Int(group) = state[0] else {
                    unreachable!()
                };
                let mut out: Row = gset
                    .slot_src
                    .iter()
                    .map(|src| src.map_or(Value::Null, |j| key[j].clone()))
                    .collect();
                for (si, (spec, packed)) in plan
                    .agg_specs
                    .iter()
                    .zip(state.into_iter().skip(1))
                    .enumerate()
                {
                    let Value::Composite(packed) = packed else {
                        unreachable!()
                    };
                    let acc = unpack_acc(spec, &packed, &env.exec.session.time_zone);
                    out.push(self.finalize_spilled_acc(
                        acc,
                        spec,
                        &out,
                        &collections,
                        group as u64 * plan.agg_specs.len() as u64 + si as u64,
                        env,
                        meter,
                    )?);
                }
                for positions in &plan.grouping_specs {
                    out.push(Value::Int(grouping_value(positions, gset.mask)));
                }
                output.push(out)?;
            }
        }
        Ok(output)
    }
    #[allow(clippy::too_many_arguments)]
    fn finalize_spilled_acc(
        &self,
        acc: Acc,
        spec: &AggSpec,
        srow: &Row,
        collections: &HashRows,
        owner: u64,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Value> {
        let mut values = collections.reader(owner)?;
        match acc {
            // An in-aggregate ORDER BY (aggregates.md §22): stable-sort the spooled `[keys…,
            // argument]` tuples by the keys (collated keys were spooled as sort-key bytes), fold the
            // arguments in that order into the plan's own accumulator — spooling its retained input
            // into a fresh collection exactly as the unordered fold does — and finalize that.
            Acc::Ordered { .. } => {
                let order = spec.order.as_ref().expect("an ordered acc has its order");
                let keys: Vec<SortKey> = order
                    .sorts
                    .iter()
                    .enumerate()
                    .map(|(i, s)| SortKey {
                        col: i,
                        descending: s.desc,
                        nulls_first: s.nulls_first,
                        collation: None,
                    })
                    .collect();
                let mut sorter = self.new_sorter(&keys);
                while let Some(row) = values.next()? {
                    sorter.push(row)?;
                }
                let mut sorted = sorter.finish()?;
                let mut inner = Acc::from_spec_unordered(spec, &env.exec.session.time_zone);
                let mut unique = self.blocking_map();
                let mut folded = self.blocking_hash_rows();
                // A _unique key entry keeps the per-group map's (group, aggregate, key) shape, so its
                // measured bytes match every core's (memory.md §6.6).
                let prefix = [Value::Int(0), Value::Int(0)];
                while let Some(mut row) = sorted.next()? {
                    meter.checkpoint()?;
                    let v = row.pop().expect("an ordered tuple ends with its value");
                    fold_spilled_value(
                        &mut inner,
                        v,
                        meter,
                        &mut unique,
                        &prefix,
                        &mut folded,
                        0,
                        Some(AggSession {
                            exec: env.exec,
                            rng: env.rng,
                        }),
                    )?;
                }
                // A host ordered-set aggregate's direct arguments, evaluated per group against the
                // synthetic row like a percentile fraction (unmetered), after the fold as in memory.
                if !spec.direct.is_empty() {
                    inner.set_host_direct(eval_direct_args(&spec.direct, srow, env, meter)?);
                }
                // The sorted run, the key map, and the refolded collection all stay resident until the
                // plan's own finalize below completes (memory.md §6.6).
                self.finalize_spilled_acc(inner, spec, srow, &folded, 0, env, meter)
            }
            Acc::OrderedSet {
                kind,
                desc,
                collation,
                ..
            } => {
                let fraction = spec
                    .osa
                    .as_ref()
                    .and_then(|o| o.frac.as_ref())
                    .map(|expr| expr.eval_unmetered(srow, env, meter))
                    .transpose()?;
                let key_slot = usize::from(collation.is_some());
                let mut sorter = self.new_sorter(&[SortKey {
                    col: key_slot,
                    descending: desc,
                    nulls_first: false,
                    collation: None,
                }]);
                while let Some(mut row) = values.next()? {
                    if let Some(c) = &collation {
                        let key = collation_sort_key(c, &row[0])?
                            .expect("a collated WITHIN GROUP key buffers only text or text[]");
                        row.push(Value::Bytea(key));
                    }
                    sorter.push(row)?;
                }
                let mut sorted = sorter.finish()?;
                if matches!(kind, AggPlan::OrderedSetMode) {
                    let mut best = Value::Null;
                    let mut current: Option<Value> = None;
                    let mut count = 0usize;
                    let mut best_count = 0usize;
                    while let Some(mut row) = sorted.next()? {
                        let value = row.remove(0);
                        if current
                            .as_ref()
                            .is_some_and(|old| value_cmp(old, &value).is_eq())
                        {
                            count += 1;
                        } else {
                            current = Some(value);
                            count = 1;
                        }
                        if count > best_count {
                            best_count = count;
                            best = current.as_ref().unwrap().clone();
                        }
                    }
                    return Ok(best);
                }
                let mut ordered = self.blocking_spool();
                while let Some(row) = sorted.next()? {
                    ordered.push(row)?;
                }
                let n = ordered.len();
                finalize_percentile(fraction.as_ref(), n == 0, |p| {
                    let pos = p * (n - 1) as f64;
                    let first = if matches!(kind, AggPlan::OrderedSetDisc) {
                        ((p * n as f64).ceil() as usize)
                            .saturating_sub(1)
                            .min(n - 1)
                    } else {
                        pos.floor() as usize
                    };
                    let second = if matches!(kind, AggPlan::OrderedSetDisc) {
                        first
                    } else {
                        pos.ceil() as usize
                    };
                    let mut scan = ordered.reader()?;
                    let mut low = Value::Null;
                    let mut high = Value::Null;
                    for i in 0..=second {
                        let row = scan.next()?.unwrap();
                        if i == first {
                            low = row[0].clone();
                        }
                        if i == second {
                            high = row[0].clone();
                        }
                    }
                    if first == second {
                        return Ok(low);
                    }
                    if matches!(kind, AggPlan::OrderedSetContInterval) {
                        Ok(Value::Interval(interval_lerp(
                            expect_interval(&low),
                            expect_interval(&high),
                            pos - first as f64,
                        )?))
                    } else {
                        let (Value::Float64(lo), Value::Float64(hi)) = (low, high) else {
                            unreachable!()
                        };
                        Ok(Value::Float64(lo + ((pos - first as f64) * (hi - lo))))
                    }
                })
            }
            Acc::Hypothetical { kind, .. } => {
                let hp = spec.hypo.as_ref().unwrap();
                let hyp = hp
                    .args
                    .iter()
                    .map(|expr| expr.eval_unmetered(srow, env, meter))
                    .collect::<Result<Row>>()?;
                let mut distinct = self.blocking_map();
                let (mut n, mut before, mut le, mut unique) = (0u64, 0u64, 0u64, 0u64);
                while let Some(row) = values.next()? {
                    n += 1;
                    match hypo_cmp(&row, &hyp, &hp.sorts)? {
                        std::cmp::Ordering::Less => {
                            before += 1;
                            le += 1;
                            if matches!(kind, AggPlan::HypoDenseRank)
                                && distinct.insert(&row.iter().collect::<Vec<_>>())?
                            {
                                unique += 1;
                            }
                        }
                        std::cmp::Ordering::Equal => le += 1,
                        _ => {}
                    }
                }
                Ok(match kind {
                    AggPlan::HypoRank => Value::Int(before as i64 + 1),
                    AggPlan::HypoDenseRank => Value::Int(unique as i64 + 1),
                    AggPlan::HypoPercentRank => Value::Float64(if n == 0 {
                        0.0
                    } else {
                        before as f64 / n as f64
                    }),
                    AggPlan::HypoCumeDist => Value::Float64((le + 1) as f64 / (n + 1) as f64),
                    _ => unreachable!(),
                })
            }
            Acc::StringAgg { seen, .. } => {
                if !seen {
                    return Ok(Value::Null);
                }
                let mut rows = Vec::new();
                while let Some(row) = values.next()? {
                    rows.push(row);
                }
                Ok(super::aggregate::finalize_string_agg(rows))
            }
            Acc::ArrayAgg { seen, nested, .. } => {
                if !seen {
                    return Ok(Value::Null);
                }
                let mut elems = Vec::new();
                while let Some(mut row) = values.next()? {
                    elems.push(row.remove(0));
                }
                super::aggregate::finalize_array_agg(nested, elems)
            }
            Acc::JsonAgg {
                compact,
                seen,
                conv,
                ..
            } => {
                if !seen {
                    return Ok(Value::Null);
                }
                if compact {
                    let breaks = json_agg_breaks_line(&conv.tys[0]);
                    let mut out = String::from("[");
                    let mut i = 0;
                    while let Some(mut row) = values.next()? {
                        push_json_agg_elem(&mut out, i, &row.remove(0), breaks);
                        i += 1;
                    }
                    out.push(']');
                    // The aggregate nests each input one level (json.md §6.4).
                    json::check_text_depth(&out)?;
                    Ok(Value::Json(out))
                } else {
                    let mut nodes = Vec::new();
                    while let Some(mut row) = values.next()? {
                        nodes.push(jsonb_image_node(row.remove(0)));
                    }
                    let out = JsonNode::Array(nodes);
                    json::check_depth(&out)?;
                    Ok(Value::Jsonb(out))
                }
            }
            Acc::JsonObjectAgg {
                json: text_json,
                seen,
                ..
            } => {
                if !seen {
                    return Ok(Value::Null);
                }
                if text_json {
                    let mut out = String::from("{ ");
                    let mut i = 0;
                    while let Some(mut row) = values.next()? {
                        let value = row.pop().unwrap();
                        let Value::Text(key) = row.pop().unwrap() else {
                            unreachable!()
                        };
                        push_json_object_agg_pair(&mut out, i, &key, &value);
                        i += 1;
                    }
                    out.push_str(" }");
                    json::check_text_depth(&out)?;
                    Ok(Value::Json(out))
                } else {
                    // The values were converted as they were folded, in input order; sort by key
                    // (length, then bytes — the canonical order) and keep the last of equal keys.
                    let mut sorter = self.new_sorter(&[SortKey::asc(0), SortKey::asc(1)]);
                    while let Some(mut row) = values.next()? {
                        let value = row.pop().unwrap();
                        let Value::Text(key) = row.pop().unwrap() else {
                            unreachable!()
                        };
                        sorter.push(vec![Value::Int(key.len() as i64), Value::Text(key), value])?;
                    }
                    let mut sorted = sorter.finish()?;
                    let mut members: Vec<(String, JsonNode)> = Vec::new();
                    while let Some(mut row) = sorted.next()? {
                        let value = jsonb_image_node(row.pop().unwrap());
                        let Value::Text(key) = row.pop().unwrap() else {
                            unreachable!()
                        };
                        if let Some((old_key, old_value)) = members.last_mut()
                            && old_key == &key
                        {
                            *old_value = value;
                            continue;
                        }
                        members.push((key, value));
                    }
                    let out = JsonNode::Object(members);
                    json::check_depth(&out)?;
                    Ok(Value::Jsonb(out))
                }
            }
            other => other.finalize_in(
                Some(&mut *meter),
                Some(AggSession {
                    exec: env.exec,
                    rng: env.rng,
                }),
            ),
        }
    }
}

/// Fold one argument into a spilled aggregate's accumulator, then move whatever the fold retained
/// (JSON elements / pairs, ordered-set values) into `collections` under `owner`, so the in-memory
/// accumulator stays O(1). A `_unique` object aggregate's key is checked against `unique` (keyed by
/// `prefix` + the key) — 22030 on a repeat.
fn fold_spilled_value(
    acc: &mut Acc,
    v: Value,
    meter: &mut Meter,
    unique: &mut StateMap,
    prefix: &[Value],
    collections: &mut HashRows,
    owner: u64,
    sess: Option<AggSession<'_>>,
) -> Result<()> {
    acc.fold_in(v, meter, sess)?;
    if let Acc::JsonObjectAgg {
        pairs,
        unique: true,
        ..
    } = &acc
        && let Some((key, _)) = pairs.first()
    {
        let key = Value::Text(key.clone());
        let mut entry: Vec<&Value> = prefix.iter().collect();
        entry.push(&key);
        if !unique.insert(&entry)? {
            return Err(EngineError::new(
                SqlState::DuplicateJsonObjectKeyValue,
                "duplicate JSON object key value",
            ));
        }
    }
    match acc {
        Acc::JsonAgg { elems, .. } => {
            for elem in elems.drain(..) {
                collections.push(owner, vec![elem])?;
            }
        }
        Acc::JsonObjectAgg { pairs, .. } => {
            for (key, value) in pairs.drain(..) {
                collections.push(owner, vec![Value::Text(key), value])?;
            }
        }
        Acc::ArrayAgg { elems, .. } => {
            for elem in elems.drain(..) {
                collections.push(owner, vec![elem])?;
            }
        }
        Acc::StringAgg { rows, .. } => {
            for row in rows.drain(..) {
                collections.push(owner, row)?;
            }
        }
        Acc::OrderedSet { vals, floats, .. } => {
            for value in vals.drain(..) {
                collections.push(owner, vec![value])?;
            }
            for value in floats.drain(..) {
                collections.push(owner, vec![Value::Float64(value)])?;
            }
        }
        _ => {}
    }
    Ok(())
}

// ---- the columnar grouped lane's hand-over (packed-leaf.md §11) ----------------------------------
//
// On a spill-capable host the columnar aggregate lane folds a grouped aggregate into an in-memory
// group table only while that table fits `work_mem`. Past it, the table moves into the structures
// `blocking_aggregate` keeps — a key spool in group-creation order and a state map of packed
// accumulators — and the same scan carries on folding into those, one state at a time. Each group
// still folds its survivors in scan order through `Acc::fold`, so rows, their order, and every
// charge are those of the lane and of `blocking_aggregate` alike.

/// How many grouped lane folds have handed their group table over in this process — for tests, so
/// one that means to exercise the hand-over cannot pass without it.
pub static LANE_GROUP_HANDOVERS: std::sync::atomic::AtomicU64 =
    std::sync::atomic::AtomicU64::new(0);

/// A new group's state-map value, as `blocking_aggregate` builds it: its creation ordinal, then
/// each aggregate's packed fresh accumulator.
fn fresh_group_state(specs: &[AggSpec], ordinal: usize, zone: &crate::timezone::ZoneRef) -> Row {
    let mut state = vec![Value::Int(ordinal as i64)];
    state.extend(
        specs
            .iter()
            .map(|s| Value::Composite(pack_acc(Acc::from_spec(s, zone)))),
    );
    state
}

/// What one group with fixed-width (or NULL) components holds in a resident state map before any fold
/// (memory.md §6.6): `ENTRY + key + state`.
pub(crate) fn lane_group_base_bytes(
    specs: &[AggSpec],
    zone: &crate::timezone::ZoneRef,
    width: usize,
) -> i64 {
    crate::memsize::map_entry_bytes(
        &vec![Value::Null; width],
        &fresh_group_state(specs, 0, zone),
    )
}

/// The part of an accumulator's packed size that changes as it folds: a decimal sum's digit groups,
/// a MIN/MAX's held value. Every other accumulator the lane folds packs to a fixed size.
pub(crate) fn acc_variable_bytes(acc: &Acc) -> i64 {
    match acc {
        Acc::SumDecimal { sum, .. } | Acc::Avg { sum, .. } => {
            crate::costs::MEMORY_DECIMAL_GROUP * sum.codec_group_count() as i64
        }
        Acc::MinMax { cur, .. } => cur.as_ref().map_or(0, crate::memsize::payload_bytes),
        _ => 0,
    }
}

/// Whether `spec`'s accumulator has a [`acc_variable_bytes`] part.
pub(crate) fn acc_is_variable(spec: &AggSpec) -> bool {
    matches!(
        spec.plan,
        AggPlan::SumDecimal | AggPlan::Avg | AggPlan::Min | AggPlan::Max
    )
}

/// The columnar grouped lane's group table once it has outgrown `work_mem`: the spill executor's
/// own structures, which spill by their own rule.
pub(crate) struct LaneGroupSpill {
    /// Group key → `[creation ordinal, packed accumulator…]`.
    groups: StateMap,
    /// The group keys in creation order — the emission order.
    keys: RowSpool,
}

impl LaneGroupSpill {
    /// `key`'s state, creating the group (and recording its key for emission) when it is new.
    pub(crate) fn state(
        &mut self,
        key: &[&Value],
        specs: &[AggSpec],
        zone: &crate::timezone::ZoneRef,
    ) -> Result<Row> {
        match self.groups.get(key)? {
            Some(state) => Ok(state),
            None => {
                let state = fresh_group_state(specs, self.keys.len(), zone);
                self.keys.push(key.iter().copied().cloned().collect())?;
                Ok(state)
            }
        }
    }

    /// Fold `v` into aggregate `si` of a loaded `state`.
    pub(crate) fn fold(
        state: &mut Row,
        si: usize,
        spec: &AggSpec,
        v: Value,
        zone: &crate::timezone::ZoneRef,
        meter: &mut Meter,
    ) -> Result<()> {
        let packed = std::mem::replace(&mut state[si + 1], Value::Null);
        let Value::Composite(packed) = packed else {
            unreachable!("a group state holds packed accumulators")
        };
        let mut acc = unpack_acc(spec, &packed, zone);
        acc.fold(v, meter)?;
        state[si + 1] = Value::Composite(pack_acc(acc));
        Ok(())
    }

    /// Store `key`'s folded `state` back.
    pub(crate) fn put(&mut self, key: &[&Value], state: Row) -> Result<()> {
        self.groups.put(key, state)
    }
}

impl Engine {
    /// Whether the columnar lane may run grouped `plan` on a spill-capable host, handing its group
    /// table over to the spill structures when it outgrows `work_mem` or the query-memory account
    /// turns a reservation away (memory.md §5.4): one nonempty grouping set over one file-backed
    /// base table.
    pub(crate) fn handover_grouped_aggregate(&self, plan: &SelectPlan) -> bool {
        if plan.rels.len() != 1
            || plan.group_sets.len() != 1
            || plan.group_sets[0].key_cols.is_empty()
        {
            return false;
        }
        let rel = &plan.rels[0];
        if rel.srf.is_some() || rel.derived.is_some() || rel.cte.is_some() {
            return false;
        }
        self.store_scoped(rel.db.as_deref(), &rel.table_name)
            .is_file_backed()
    }

    /// The bounded-spill lane's `HAVING` stage: each group row, in order, is kept in a new spool when
    /// the predicate is TRUE; the consumed spool is discarded once the pass completes. The columnar
    /// aggregate lane's bounded form runs it over its own output spool (memory.md §6.6.1).
    pub(crate) fn blocking_having(
        &self,
        plan: &SelectPlan,
        rows: RowSpool,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<RowSpool> {
        let having = plan.having.as_ref().expect("a HAVING");
        let mut kept = self.blocking_spool();
        let mut scan = rows.into_reader()?;
        while let Some(row) = scan.next()? {
            meter.poll()?;
            if having.eval_filter(&row, env, meter)? {
                kept.push(row)?;
            }
        }
        Ok(kept)
    }

    /// Move the lane's in-memory `groups` (in creation order) into the spill structures — exactly
    /// what `blocking_aggregate` would hold after folding the same rows.
    pub(crate) fn lane_group_handover(
        &self,
        groups: Vec<(Row, Vec<Acc>)>,
    ) -> Result<LaneGroupSpill> {
        LANE_GROUP_HANDOVERS.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        let mut spill = LaneGroupSpill {
            groups: self.blocking_map(),
            keys: self.blocking_spool(),
        };
        for (ordinal, (key, accs)) in groups.into_iter().enumerate() {
            let mut state = vec![Value::Int(ordinal as i64)];
            state.extend(accs.into_iter().map(|acc| Value::Composite(pack_acc(acc))));
            spill.groups.put(&key.iter().collect::<Vec<_>>(), state)?;
            spill.keys.push(key)?;
        }
        Ok(spill)
    }

    /// Finalize a handed-over group table into its synthetic rows `[key, agg…]`, in group-creation
    /// order, as a spool.
    pub(crate) fn lane_group_finish(
        &self,
        spill: LaneGroupSpill,
        specs: &[AggSpec],
        meter: &mut Meter,
    ) -> Result<RowSpool> {
        let LaneGroupSpill { mut groups, keys } = spill;
        meter.charge(keys.len() as i64 * COSTS.state_entry);
        let zone = &self.session.time_zone;
        let mut output = self.blocking_spool();
        let mut key_scan = keys.into_reader()?;
        while let Some(key) = key_scan.next()? {
            let state = groups
                .get(&key.iter().collect::<Vec<_>>())?
                .expect("a spooled group key has its state");
            let mut out = key;
            for (spec, packed) in specs.iter().zip(state.into_iter().skip(1)) {
                let Value::Composite(packed) = packed else {
                    unreachable!("a group state holds packed accumulators")
                };
                out.push(unpack_acc(spec, &packed, zone).finalize(None)?); // no host aggregate takes the columnar lane
            }
            output.push(out)?;
        }
        Ok(output)
    }
}

fn pack_acc(acc: Acc) -> Row {
    match acc {
        // The state (NULL before a first value or after a step returned NULL) and whether it has
        // begun, which tells those two NULLs apart (extensibility.md §4.2.3).
        Acc::Host { cur, started, .. } => vec![cur, Value::Bool(started)],
        Acc::CountStar(n) | Acc::Count(n) | Acc::RegrCount(n) => vec![Value::Int(n)],
        Acc::SumInt { sum, seen } => vec![Value::Int(sum), Value::Bool(seen)],
        Acc::SumDecimal { sum, seen } => vec![Value::Decimal(sum), Value::Bool(seen)],
        Acc::Avg { sum, count } => vec![Value::Decimal(sum), Value::Int(count)],
        Acc::FloatFold { state, .. } => vec![
            Value::Float64(state.total),
            Value::Int(state.count),
            Value::Bool(state.any_nan),
            Value::Bool(state.pos_inf),
            Value::Bool(state.neg_inf),
        ],
        Acc::MinMax { cur, .. } => vec![cur.unwrap_or(Value::Null)],
        Acc::Bool { cur, .. } => vec![cur.map_or(Value::Null, Value::Bool)],
        Acc::Bit { cur, .. } => vec![cur.map_or(Value::Null, Value::Int)],
        Acc::MomentsExact { n, sx, sxx, .. } => {
            vec![Value::Int(n), Value::Decimal(sx), Value::Decimal(sxx)]
        }
        Acc::MomentsFloat { n, sx, sxx, .. } => {
            vec![Value::Float64(n), Value::Float64(sx), Value::Float64(sxx)]
        }
        // [f64 N, f64 Σx, f64 Sxx, f64 Σy, f64 Syy, f64 Sxy].
        Acc::PairsFloat { t, .. } => t.into_iter().map(Value::Float64).collect(),
        // The seen flag; over array inputs then the first input's shape — its dimension count and
        // each (length, lower bound) pair — so a later input is checked against it.
        Acc::ArrayAgg {
            seen,
            nested,
            shape,
            ..
        } => {
            let mut row = vec![Value::Bool(seen)];
            if nested {
                let (dims, lbounds) = shape.unwrap_or_default();
                row.push(Value::Int(dims.len() as i64));
                for (d, l) in dims.iter().zip(&lbounds) {
                    row.push(Value::Int(*d as i64));
                    row.push(Value::Int(*l as i64));
                }
            }
            row
        }
        Acc::JsonAgg { seen, .. }
        | Acc::JsonObjectAgg { seen, .. }
        | Acc::StringAgg { seen, .. } => vec![Value::Bool(seen)],
        Acc::OrderedSet { .. } | Acc::Hypothetical { .. } | Acc::Ordered { .. } => Vec::new(),
    }
}
/// Writes `acc` back over its packed tuple `row` — the fields [`pack_acc`] builds, overwritten in
/// place when the tuple keeps its shape, so a resident group's fold allocates nothing
/// (memory.md §6.6.2).
fn repack_acc(acc: Acc, row: &mut Row) {
    match acc {
        Acc::CountStar(n) | Acc::Count(n) | Acc::RegrCount(n) => row[0] = Value::Int(n),
        Acc::SumInt { sum, seen } => {
            row[0] = Value::Int(sum);
            row[1] = Value::Bool(seen);
        }
        Acc::SumDecimal { sum, seen } => {
            row[0] = Value::Decimal(sum);
            row[1] = Value::Bool(seen);
        }
        Acc::Avg { sum, count } => {
            row[0] = Value::Decimal(sum);
            row[1] = Value::Int(count);
        }
        Acc::MinMax { cur, .. } => row[0] = cur.unwrap_or(Value::Null),
        Acc::Bool { cur, .. } => row[0] = cur.map_or(Value::Null, Value::Bool),
        Acc::Bit { cur, .. } => row[0] = cur.map_or(Value::Null, Value::Int),
        acc => *row = pack_acc(acc),
    }
}

/// Whether `spec`'s packed tuple keeps one size however it folds — a count, an integer sum, the float
/// folds — so an in-place fold need not measure it (memory.md §6.6.2).
fn packed_fixed_size(spec: &AggSpec) -> bool {
    if spec.order.is_some() {
        return true; // its packed tuple is empty; the tuples it spools are the collection's
    }
    matches!(
        spec.plan,
        AggPlan::CountStar
            | AggPlan::Count
            | AggPlan::RegrCount
            | AggPlan::SumInt
            | AggPlan::SumFloat(_)
            | AggPlan::AvgFloat(_)
            | AggPlan::Moment { float: true, .. }
            | AggPlan::Pair { .. }
    )
}

fn unpack_acc(spec: &AggSpec, state: &[Value], zone: &crate::timezone::ZoneRef) -> Acc {
    let int = |i| match state[i] {
        Value::Int(n) => n,
        _ => unreachable!(),
    };
    let flag = |i| matches!(state[i], Value::Bool(true));
    let dec = |i| match &state[i] {
        Value::Decimal(d) => d.clone(),
        _ => unreachable!(),
    };
    // The plain-valued plans are built straight from their packed fields — the accumulator
    // `Acc::from_spec` makes and the general path below fills, without building the JSON
    // conversion context they ignore (this runs once per row per aggregate).
    if spec.order.is_none() {
        match spec.plan {
            AggPlan::CountStar => return Acc::CountStar(int(0)),
            AggPlan::Count => return Acc::Count(int(0)),
            AggPlan::RegrCount => return Acc::RegrCount(int(0)),
            AggPlan::SumInt => {
                return Acc::SumInt {
                    sum: int(0),
                    seen: flag(1),
                };
            }
            AggPlan::SumDecimal => {
                return Acc::SumDecimal {
                    sum: dec(0),
                    seen: flag(1),
                };
            }
            AggPlan::Avg => {
                return Acc::Avg {
                    sum: dec(0),
                    count: int(1),
                };
            }
            AggPlan::Min | AggPlan::Max => {
                return Acc::MinMax {
                    cur: (!matches!(state[0], Value::Null)).then(|| state[0].clone()),
                    is_min: spec.plan == AggPlan::Min,
                    collation: spec.collation.clone(),
                };
            }
            _ => {}
        }
    }
    let mut acc = Acc::from_spec(spec, zone);
    match &mut acc {
        Acc::Host { cur, started, .. } => {
            *cur = state[0].clone();
            *started = flag(1);
        }
        Acc::CountStar(n) | Acc::Count(n) | Acc::RegrCount(n) => *n = int(0),
        Acc::SumInt { sum, seen } => {
            *sum = int(0);
            *seen = flag(1);
        }
        Acc::SumDecimal { sum, seen } => {
            *sum = dec(0);
            *seen = flag(1);
        }
        Acc::Avg { sum, count } => {
            *sum = dec(0);
            *count = int(1);
        }
        Acc::FloatFold { state: running, .. } => {
            running.total = match state[0] {
                Value::Float64(v) => v,
                _ => unreachable!(),
            };
            running.count = int(1);
            running.any_nan = flag(2);
            running.pos_inf = flag(3);
            running.neg_inf = flag(4);
        }
        Acc::MinMax { cur, .. } => {
            *cur = if matches!(state[0], Value::Null) {
                None
            } else {
                Some(state[0].clone())
            }
        }
        Acc::Bool { cur, .. } => {
            *cur = match state[0] {
                Value::Bool(b) => Some(b),
                _ => None,
            }
        }
        Acc::Bit { cur, .. } => {
            *cur = match state[0] {
                Value::Int(n) => Some(n),
                _ => None,
            }
        }
        Acc::MomentsExact { n, sx, sxx, .. } => {
            *n = int(0);
            *sx = dec(1);
            *sxx = dec(2);
        }
        Acc::MomentsFloat { n, sx, sxx, .. } => {
            let f = |i: usize| match state[i] {
                Value::Float64(v) => v,
                _ => unreachable!(),
            };
            *n = f(0);
            *sx = f(1);
            *sxx = f(2);
        }
        Acc::PairsFloat { t, .. } => {
            *t = std::array::from_fn(|i| match state[i] {
                Value::Float64(v) => v,
                _ => unreachable!(),
            });
        }
        Acc::ArrayAgg {
            seen,
            nested,
            shape,
            ..
        } => {
            *seen = flag(0);
            if *nested && int(1) > 0 {
                let n = int(1) as usize;
                let dims = (0..n).map(|i| int(2 + 2 * i) as usize).collect();
                let lbounds = (0..n).map(|i| int(3 + 2 * i) as i32).collect();
                *shape = Some((dims, lbounds));
            }
        }
        Acc::JsonAgg { seen, .. }
        | Acc::JsonObjectAgg { seen, .. }
        | Acc::StringAgg { seen, .. } => *seen = flag(0),
        Acc::OrderedSet { .. } | Acc::Hypothetical { .. } | Acc::Ordered { .. } => {}
    }
    acc
}

// Share the framed key, admission and candidate order with semi and anti
// joins. The consumer can stop after a match without retaining a probe list.
impl HashRows {
    pub(super) fn push_join(&mut self, key: Vec<u8>, row: Row) -> Result<()> {
        self.push(
            hash_join_fnv1a(&key),
            vec![Value::Bytea(key), Value::Composite(row)],
        )
    }

    pub(super) fn visit_join(
        &self,
        key: &[u8],
        meter: &mut Meter,
        mut stop: impl FnMut(Cow<'_, Row>, &mut Meter) -> Result<bool>,
    ) -> Result<bool> {
        let mut entries = self.reader(hash_join_fnv1a(key))?;
        // Borrow resident candidates directly. A spilled candidate
        // transfers its decoded row to an ordinary join on a match.
        let mut visit = |stored_key: &[u8], row: Cow<'_, Row>| {
            meter.checkpoint()?;
            let bytes = stored_key.len().min(key.len());
            meter.charge(COSTS.hash_probe * hash_join_work(bytes as i64));
            if stored_key == key {
                stop(row, meter)
            } else {
                Ok(false)
            }
        };
        if let HashRowsReader::Memory { rows, .. } = entries {
            for entry in rows.iter() {
                let [Value::Bytea(stored), Value::Composite(row)] = entry.as_slice() else {
                    unreachable!()
                };
                if visit(stored, Cow::Borrowed(row))? {
                    return Ok(true);
                }
            }
        } else {
            while let Some(mut entry) = entries.next()? {
                let Value::Composite(row) = entry.pop().unwrap() else {
                    unreachable!()
                };
                let Value::Bytea(stored) = &entry[0] else {
                    unreachable!()
                };
                if visit(stored, Cow::Owned(row))? {
                    return Ok(true);
                }
            }
        }
        Ok(false)
    }
}

struct SpillHashTable {
    entries: HashRows,
    left_indices: Vec<usize>,
    types: Vec<Type>,
    budget: usize,
    spill: Option<std::sync::Arc<dyn crate::spillhost::SpillHost>>,
    acct: crate::cost::QueryAccount,
}
impl SpillHashTable {
    fn build(
        engine: &Engine,
        hash: &HashJoinPlan,
        build_offset: usize,
        probe_offset: usize,
        rows: &RowSpool,
        meter: &mut Meter,
    ) -> Result<Self> {
        let left_indices = hash.keys.iter().map(|k| k.left - probe_offset).collect();
        let right_indices: Vec<usize> = hash.keys.iter().map(|k| k.right - build_offset).collect();
        let types: Vec<&Type> = hash.keys.iter().map(|k| &k.ty).collect();
        let spill = engine.spill.clone();
        let budget = engine.session.work_mem;
        let mut entries = engine.blocking_hash_rows();
        let mut build = rows.reader()?;
        while let Some(row) = build.next()? {
            if let Some(key) =
                hash_join_row_key(&row, &right_indices, &types, COSTS.hash_build, meter)?
            {
                entries.push_join(key, row)?;
            }
        }
        Ok(Self {
            entries,
            left_indices,
            types: hash.keys.iter().map(|k| k.ty.clone()).collect(),
            budget,
            spill,
            acct: engine.session.query_account(),
        })
    }
    fn probe(&self, left: &Row, meter: &mut Meter) -> Result<RowSpool> {
        let mut matches = RowSpool::new(
            self.budget,
            self.spill.clone(),
            crate::cost::StateCharge::new(self.acct.clone()),
        );
        if let Some(key) = hash_join_row_key(
            left,
            &self.left_indices,
            &self.types.iter().collect::<Vec<_>>(),
            COSTS.hash_probe,
            meter,
        )? {
            self.entries.visit_join(&key, meter, |row, _| {
                matches.push(row.into_owned())?;
                Ok(false)
            })?;
        }
        Ok(matches)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Folding the resident group state map in place is indistinguishable from getting and putting
    /// each state (memory.md §6.6.2): the same rows, cost, and error at every `work_mem` (so the map
    /// spills at the same row) and the same minimal passing query-memory budget, with the same
    /// outcomes around it (so the same reservation is rejected).
    #[test]
    fn grouped_fold_in_place_matches_load_and_put() {
        use crate::spill_buffer::LOAD_AND_PUT_FOR_TEST;
        let path = std::env::temp_dir().join(format!(
            "{}-jed-grouped-fold-in-place.jed",
            std::process::id()
        ));
        let _ = std::fs::remove_file(&path);
        let db = crate::Database::create(
            &path,
            crate::CreateOptions {
                open: crate::OpenOptions {
                    skip_fsync: true,
                    ..Default::default()
                },
                ..Default::default()
            },
        )
        .unwrap();
        let mut session = db.session(crate::SessionOptions::default()).unwrap();
        session
            .execute(
                "CREATE TABLE t (id i32 PRIMARY KEY, g i32, h text, d decimal, v i32, b bool)",
                &[],
            )
            .unwrap();
        let mut seed = 7u64;
        let mut next = |n: u64| {
            seed = seed
                .wrapping_mul(6364136223846793005)
                .wrapping_add(1442695040888963407);
            (seed >> 33) % n
        };
        let mut values = Vec::new();
        for id in 1..=240u64 {
            let h = if next(9) == 0 {
                "NULL".to_string()
            } else {
                let c = char::from(b'a' + next(5) as u8);
                format!("'{}'", c.to_string().repeat(1 + next(40) as usize))
            };
            // Decimals of growing magnitude and scale, so a sum's digit groups change as it folds.
            let scale = next(6) as usize;
            let frac = next(1000);
            let d = if scale == 0 {
                format!("{}", next(1 + id * id * 10))
            } else {
                format!("{}.{:0scale$}", next(1 + id * id * 10), frac)
            };
            values.push(format!(
                "({id}, {}, {h}, {d}, {}, {})",
                next(25),
                next(200) as i64 - 50,
                next(3) != 0
            ));
        }
        session
            .execute(&format!("INSERT INTO t VALUES {}", values.join(", ")), &[])
            .unwrap();
        let queries = [
            "SELECT g, h, count(*), count(v), sum(v), sum(d), avg(d), min(h), max(d), bool_and(b), bit_or(v) FROM t GROUP BY g, h ORDER BY 1, 2",
            "SELECT g % 7, string_agg(h, ',' ORDER BY id), json_agg(v), count(DISTINCT v), sum(v) FILTER (WHERE b), array_agg(id ORDER BY id DESC) FROM t GROUP BY g % 7 ORDER BY 1",
            "SELECT g, h, sum(d), max(h) FROM t GROUP BY ROLLUP (g, h) ORDER BY 1, 2",
            "SELECT g, var_samp(d), stddev_pop(v::float8), corr(v, g), sum(v::float8), regr_count(v, g) FROM t GROUP BY g ORDER BY g",
            "SELECT count(*), sum(d), min(h), max(v) FROM t",
            "SELECT h, count(*) FROM t WHERE v > 0 GROUP BY h HAVING sum(d) > 0 ORDER BY h",
        ];
        let mut run = |sql: &str, work_mem: usize, budget: i64, load_and_put: bool| -> String {
            LOAD_AND_PUT_FOR_TEST.set(load_and_put);
            session
                .set_work_mem(crate::Limit::effective((work_mem) as u64))
                .unwrap();
            session
                .set_max_query_memory_bytes(crate::Limit::effective((budget) as u64))
                .unwrap();
            let out = match session.query(sql, &[]) {
                Err(e) => format!("error {}", e.code()),
                Ok(mut rows) => {
                    let mut out = String::new();
                    let mut failed = None;
                    for row in rows.by_ref() {
                        match row {
                            Ok(row) => out.push_str(&format!("{row:?}\n")),
                            Err(e) => failed = Some(e.code()),
                        }
                    }
                    match failed {
                        Some(code) => format!("error {code}"),
                        None => format!("{out}cost {}", rows.cost()),
                    }
                }
            };
            LOAD_AND_PUT_FOR_TEST.set(false);
            out
        };
        for sql in queries {
            let plain = run(sql, 1 << 30, 0, false);
            assert!(!plain.starts_with("error"), "{sql}: {plain}");
            for work_mem in [256, 4096, 1 << 30] {
                // The smallest budget the statement passes under, found the same way in each form.
                let mut min_budget = |load_and_put: bool| {
                    let (mut lo, mut hi) = (1i64, 1i64 << 22);
                    while lo < hi {
                        let mid = lo + (hi - lo) / 2;
                        if run(sql, work_mem, mid, load_and_put).starts_with("error 54P05") {
                            lo = mid + 1;
                        } else {
                            hi = mid;
                        }
                    }
                    lo
                };
                let (in_place, load_and_put) = (min_budget(false), min_budget(true));
                assert_eq!(in_place, load_and_put, "{sql}: work_mem {work_mem}");
                for budget in [
                    0,
                    1 << 40,
                    in_place,
                    in_place - 1,
                    in_place * 3 / 4,
                    in_place / 2,
                ] {
                    assert_eq!(
                        run(sql, work_mem, budget, false),
                        run(sql, work_mem, budget, true),
                        "{sql}: work_mem {work_mem}, budget {budget}"
                    );
                }
            }
        }
        drop(session);
        drop(db);
        let _ = std::fs::remove_file(&path);
    }

    #[test]
    fn bounded_scan_releases_untouched_inline_page_references() {
        let path = std::env::temp_dir().join(format!(
            "{}-jed-bounded-scan-untouched.jed",
            std::process::id()
        ));
        let _ = std::fs::remove_file(&path);
        let db = crate::Database::create(
            &path,
            crate::CreateOptions {
                open: crate::OpenOptions {
                    skip_fsync: true,
                    ..Default::default()
                },
                ..Default::default()
            },
        )
        .unwrap();
        let mut session = db.session(crate::SessionOptions::default()).unwrap();
        session
            .execute("CREATE TABLE t (id i32 PRIMARY KEY, unused text)", &[])
            .unwrap();
        let mut seed = 17u64;
        let payload: String = (0..2048)
            .map(|_| {
                seed = seed.wrapping_mul(6364136223846793005).wrapping_add(1);
                char::from(b'a' + ((seed >> 32) % 26) as u8)
            })
            .collect();
        for i in 0..16 {
            session
                .execute(
                    "INSERT INTO t VALUES ($1, $2)",
                    &[Value::Int(i), Value::Text(payload.clone())],
                )
                .unwrap();
        }
        drop(session);
        drop(db);
        let db = crate::Database::open(&path).unwrap();
        let session = db.session(crate::SessionOptions::default()).unwrap();
        let engine = session.test_engine();
        let mut saw_inline = false;
        engine
            .store_scoped(None, "t")
            .scan_range(&KeyBound::unbounded(), &mut |_, row| {
                saw_inline |= matches!(
                    row[1],
                    Value::Unfetched(crate::value::Unfetched::Inline { .. })
                );
                Ok(true)
            })
            .unwrap();
        assert!(
            saw_inline,
            "fixture must carry page-backed untouched values"
        );
        let Statement::Select(select) = engine.parse("SELECT count(DISTINCT id) FROM t").unwrap()
        else {
            unreachable!()
        };
        let plan = engine
            .plan_select(&select, None, &[], &mut ParamTypes::default())
            .unwrap();
        assert_eq!(plan.rel_masks[0], vec![true, false]);
        let rng = crate::seam::StmtRng::new();
        let env = EvalEnv {
            exec: engine,
            params: &[],
            outer: &[],
            rng: &rng,
            ctes: CteCtx::empty(),
            host_batch: None,
        };
        let rows = engine
            .scan_blocking_relation(&plan, 0, &env, &mut Meter::new())
            .unwrap();
        let mut reader = rows.into_reader().unwrap();
        for i in 0..16 {
            assert_eq!(
                reader.next().unwrap(),
                Some(vec![Value::Int(i), Value::Null])
            );
        }
        drop(reader);
        drop(session);
        drop(db);
        std::fs::remove_file(&path).unwrap();
        let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
    }

    #[test]
    fn spilled_hash_collision_rechecks_keys_and_keeps_build_order() {
        let ty = Type::Scalar(ScalarType::Int32);
        let key = |n| {
            hash_join_row_key(
                &vec![Value::Int(n)],
                &[0],
                &[&ty],
                COSTS.hash_build,
                &mut Meter::new(),
            )
            .unwrap()
            .unwrap()
        };
        let hash = hash_join_fnv1a(&key(2));
        let spill = crate::spillhost::os_spill_host(std::env::temp_dir());
        let mut entries = HashRows::new(1, spill.clone(), crate::cost::StateCharge::default());
        // Force distinct complete keys into the same full-hash bucket; a one-byte budget means
        // every record is backed by scratch, including the duplicate matches for one hot key.
        for (n, ordinal) in [(1, 10), (2, 20), (2, 21)] {
            entries
                .push(
                    hash,
                    vec![
                        Value::Bytea(key(n)),
                        Value::Composite(vec![Value::Int(n), Value::Int(ordinal)]),
                    ],
                )
                .unwrap();
        }
        let table = SpillHashTable {
            entries,
            left_indices: vec![0],
            types: vec![ty],
            budget: 1,
            spill: Some(spill),
            acct: crate::cost::QueryAccount::default(),
        };
        let mut meter = Meter::new();
        let mut matches = table
            .probe(&vec![Value::Int(2)], &mut meter)
            .unwrap()
            .into_reader()
            .unwrap();
        assert_eq!(
            matches.next().unwrap(),
            Some(vec![Value::Int(2), Value::Int(20)])
        );
        assert_eq!(
            matches.next().unwrap(),
            Some(vec![Value::Int(2), Value::Int(21)])
        );
        assert!(matches.next().unwrap().is_none());
        assert!(meter.accrued > 0);
    }

    /// The lane tracks a group's size without packing it: what `acc_variable_bytes` adds for an
    /// accumulator is exactly how much its packed form grew over a fresh one.
    #[test]
    fn lane_group_size_tracks_the_packed_state() {
        let packed_bytes = |acc: Acc| crate::memsize::value_bytes(&Value::Composite(pack_acc(acc)));
        let min = |cur: Option<Value>| Acc::MinMax {
            cur,
            is_min: true,
            collation: None,
        };
        let wide = Decimal::from_digits_scale(true, &"7".repeat(61), 9);
        // (fresh, folded) pairs: decimal sums over one and many digit groups, a MIN over fixed-width,
        // text, and decimal values, and the fixed-size accumulators.
        let cases: Vec<(Acc, Acc)> = vec![
            (
                Acc::SumDecimal {
                    sum: Decimal::from_i64(0),
                    seen: false,
                },
                Acc::SumDecimal {
                    sum: Decimal::from_i64(12345),
                    seen: true,
                },
            ),
            (
                Acc::SumDecimal {
                    sum: Decimal::from_i64(0),
                    seen: false,
                },
                Acc::SumDecimal {
                    sum: wide.clone(),
                    seen: true,
                },
            ),
            (
                Acc::Avg {
                    sum: Decimal::from_i64(0),
                    count: 0,
                },
                Acc::Avg {
                    sum: wide.clone(),
                    count: 9,
                },
            ),
            (min(None), min(Some(Value::Int(7)))),
            (min(None), min(Some(Value::Text("ñandú and more".into())))),
            (min(None), min(Some(Value::Decimal(wide)))),
            (Acc::Count(0), Acc::Count(41)),
            (
                Acc::SumInt {
                    sum: 0,
                    seen: false,
                },
                Acc::SumInt {
                    sum: i64::MAX,
                    seen: true,
                },
            ),
        ];
        for (fresh, folded) in cases {
            let tracked = acc_variable_bytes(&folded) - acc_variable_bytes(&fresh);
            assert_eq!(tracked, packed_bytes(folded) - packed_bytes(fresh));
        }
    }
}
