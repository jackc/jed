//! Result emission and post-scan projection (the back half of SELECT execution; mirrors impl/go
//! exec_emit.go): the exec_select_emit driver (projection/GROUP BY/HAVING/DISTINCT/window/ORDER BY),
//! its eager drain, and uncorrelated-subquery folding — as Engine methods.

use super::explain_exec::{select_actual_rel_node, select_actual_root_node};
use super::*;

impl SelectPlan {
    /// A consumed DISTINCT input can give up a single projected column
    /// without cloning its body. Keep the column checkpoint and let eval
    /// resolve deferred values at the ordinary point of use.
    pub(super) fn distinct_projection(
        &self,
        mut row: Row,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Row> {
        if let [RExpr::Column(c)] = self.projections.as_slice()
            && !matches!(row[*c], Value::Unfetched(_))
        {
            meter.guard()?;
            return Ok(if row.len() == 1 {
                row
            } else {
                vec![row.swap_remove(*c)]
            });
        }
        let mut out = Vec::with_capacity(self.projections.len());
        for p in &self.projections {
            out.push(p.eval(&row, env, meter)?);
        }
        Ok(out)
    }
}

/// The exact secondary interval supplies a single nullable integer stream.
/// Share transitions across outputs and charge each decimal SUM separately.
#[derive(Default)]
struct IndexFold {
    nonnull: i64,
    min: Option<i64>,
    max: Option<i64>,
    sum: Option<i64>,
    decimal: pipeline::IntegerSum,
    decimal_sums: i64,
}

impl IndexFold {
    fn new(specs: &[AggSpec]) -> Self {
        let mut fold = Self::default();
        for spec in specs {
            match spec.plan {
                AggPlan::Min => fold.min = Some(i64::MAX),
                AggPlan::Max => fold.max = Some(i64::MIN),
                AggPlan::SumInt => fold.sum = Some(0),
                AggPlan::SumDecimal => fold.decimal_sums += 1,
                AggPlan::Count | AggPlan::CountStar => {}
                _ => unreachable!("exact index aggregate"),
            }
        }
        fold
    }

    #[inline]
    fn add(&mut self, x: i64) -> Result<i64> {
        self.nonnull += 1;
        if let Some(min) = &mut self.min {
            *min = (*min).min(x);
        }
        if let Some(max) = &mut self.max {
            *max = (*max).max(x);
        }
        if let Some(sum) = &mut self.sum {
            *sum = sum
                .checked_add(x)
                .ok_or_else(|| overflow(ScalarType::Int64))?;
        }
        if self.decimal_sums != 0 {
            return Ok(self.decimal.add(x)? * self.decimal_sums);
        }
        Ok(0)
    }

    fn finish(self, specs: &[AggSpec], count: i64) -> Result<Row> {
        let decimal = if self.decimal_sums != 0 {
            self.decimal.finish()?
        } else {
            Value::Null
        };
        Ok(specs
            .iter()
            .map(|spec| match spec.plan {
                AggPlan::CountStar => Value::Int(count),
                AggPlan::Count => Value::Int(self.nonnull),
                _ if self.nonnull == 0 => Value::Null,
                AggPlan::Min => Value::Int(self.min.unwrap()),
                AggPlan::Max => Value::Int(self.max.unwrap()),
                AggPlan::SumInt => Value::Int(self.sum.unwrap()),
                AggPlan::SumDecimal => decimal.clone(),
                _ => unreachable!("exact index aggregate"),
            })
            .collect())
    }
}

/// Per relation, the touched columns whose large `text`, `bytea`, or `json` values the eager lane's
/// relation buffer keeps by reference (spec/design/large-values.md §16): every touched column but
/// the key columns the lane reads without evaluating — a bare grouping slot (of any grouping set)
/// when the plan aggregates, otherwise a bare ORDER BY or window PARTITION BY / ORDER BY slot — and,
/// over more than one relation, every column an ON clause or the WHERE references, which covers the
/// join keys. A `None` entry keeps nothing by reference. Mirrors impl/go `bufferedColumns`.
fn buffered_columns(plan: &SelectPlan) -> Vec<Option<Vec<bool>>> {
    let total: usize = plan.rels.iter().map(|r| r.col_count).sum();
    let mut key = vec![false; total];
    // A slot at or past `total` is synthetic (a materialized expression key), never an input column.
    let mut mark = |slot: usize| {
        if slot < total {
            key[slot] = true;
        }
    };
    if plan.is_agg {
        for &gk in &plan.group_keys {
            mark(gk);
        }
        for set in &plan.group_sets {
            for &gk in &set.key_cols {
                mark(gk);
            }
        }
    } else {
        for key in &plan.order {
            mark(key.col);
        }
        for spec in &plan.window_specs {
            for &pk in &spec.partition {
                mark(pk);
            }
            for key in &spec.order {
                mark(key.col);
            }
        }
    }
    if plan.rels.len() > 1 {
        if let Some(f) = plan.filter.get() {
            collect_touched(f, 0, &mut key);
        }
        for j in &plan.joins {
            if let Some(on) = &j.on {
                collect_touched(on, 0, &mut key);
            }
        }
    }
    mark_nested_reads(plan, &mut key);
    plan.rels
        .iter()
        .zip(&plan.rel_masks)
        .map(|(rel, touched)| {
            let buffer: Vec<bool> = touched
                .iter()
                .enumerate()
                .map(|(c, &t)| t && !key[rel.offset + c])
                .collect();
            buffer.contains(&true).then_some(buffer)
        })
        .collect()
}

/// Mark the columns of `plan`'s frame that a nested subquery or a LATERAL derived body reads. Those
/// plans read an outer value into their own scan bounds without evaluating it, so such a column is a
/// key column (spec/design/large-values.md §16). The expressions walked are `collect_touched_plan`'s.
/// Mirrors impl/go `markNestedReads`.
fn mark_nested_reads(plan: &SelectPlan, key: &mut [bool]) {
    for j in &plan.joins {
        if let Some(on) = &j.on {
            collect_nested_reads(on, key);
        }
    }
    if let Some(f) = plan.filter.get() {
        collect_nested_reads(f, key);
    }
    if let Some(h) = &plan.having {
        collect_nested_reads(h, key);
    }
    for s in &plan.agg_specs {
        if let Some(op) = &s.operand {
            collect_nested_reads(op, key);
        }
        if let Some(f) = &s.filter {
            collect_nested_reads(f, key);
        }
        if let Some(f) = s.osa.as_ref().and_then(|o| o.frac.as_ref()) {
            collect_nested_reads(f, key);
        }
        for e in &s.direct {
            collect_nested_reads(e, key);
        }
        if let Some(order) = &s.order {
            for k in &order.keys {
                collect_nested_reads(k, key);
            }
        }
        if let Some(h) = &s.hypo {
            for e in h.args.iter().chain(h.keys.iter()) {
                collect_nested_reads(e, key);
            }
        }
    }
    for w in &plan.window_specs {
        for a in &w.args {
            collect_nested_reads(a, key);
        }
        if let Some(f) = &w.filter {
            collect_nested_reads(f, key);
        }
    }
    for p in &plan.projections {
        collect_nested_reads(p, key);
    }
    for oe in &plan.order_exprs {
        collect_nested_reads(oe, key);
    }
    for ge in &plan.group_exprs {
        collect_nested_reads(ge, key);
    }
    for r in &plan.rels {
        if let Some(srf) = &r.srf {
            for a in &srf.args {
                collect_nested_reads(a, key);
            }
        }
        if let Some(derived) = r.derived.as_ref().filter(|_| r.lateral) {
            collect_touched_plan(derived, 1, key);
        }
    }
}

fn logical_join_row_width(plan: &SelectPlan) -> usize {
    plan.rels.last().map_or(0, |rel| rel.offset + rel.col_count)
}

pub(crate) fn place_physical_relation_row(plan: &SelectPlan, ordinal: usize, row: &Row) -> Row {
    let mut out = vec![Value::Null; logical_join_row_width(plan)];
    let offset = plan.rels[ordinal].offset;
    out[offset..offset + row.len()].clone_from_slice(row);
    out
}

pub(crate) fn combine_physical_relation_rows(
    plan: &SelectPlan,
    outer_ordinal: usize,
    outer: &Row,
    inner_ordinal: usize,
    inner: &Row,
) -> Row {
    let mut out = place_physical_relation_row(plan, outer_ordinal, outer);
    let offset = plan.rels[inner_ordinal].offset;
    out[offset..offset + inner.len()].clone_from_slice(inner);
    out
}

fn physical_step_kind(plan: &SelectPlan, step: &PhysicalJoinStep) -> JoinKind {
    step.on_indices.iter().fold(
        if step.on_indices.is_empty() {
            JoinKind::Cross
        } else {
            JoinKind::Inner
        },
        |kind, on_index| match plan.joins[*on_index].kind {
            JoinKind::Left | JoinKind::Right | JoinKind::Full => plan.joins[*on_index].kind,
            _ => kind,
        },
    )
}

/// One authored-order nested-loop join step (cost.md §3 "JOIN"): the join's residual ON, the pad
/// width of its right relation, and whether it preserves unmatched left rows.
struct NestedLoopStep<'a> {
    on: Option<&'a FilterChain<'a>>,
    ordinary: bool,
    env: &'a EvalEnv<'a>,
    mem_mask: &'a [bool],
    emit_left: bool,
    right_pad: usize,
}

impl NestedLoopStep<'_> {
    /// Join one left row against its candidate right rows, in candidate order: each pair that
    /// passes ON is admitted and appended to `next`, and a left row no pair kept is NULL-extended
    /// when the join preserves the left side. A candidate carries its index in the right relation,
    /// marked in `right_matched` when the join also preserves the right side.
    fn join_left_row<'r>(
        &self,
        left: &Row,
        candidates: impl Iterator<Item = (usize, &'r Row)>,
        mut right_matched: Option<&mut [bool]>,
        next: &mut Vec<Row>,
        meter: &mut Meter,
    ) -> Result<()> {
        let mut left_matched = false;
        // The candidate pair is assembled in one scratch row, so a pair ON rejects allocates nothing.
        let mut combined = left.clone();
        for (ri, right) in candidates {
            meter.join_pair(self.ordinary)?;
            combined.truncate(left.len());
            combined.extend_from_slice(right);
            let keep = match self.on {
                None => true,
                Some(pred) => pred.eval_filter(&combined, self.env, meter)?,
            };
            if keep {
                meter.admit_row_masked(&combined, self.mem_mask)?;
                next.push(combined.clone());
                left_matched = true;
                if let Some(matched) = right_matched.as_deref_mut() {
                    matched[ri] = true;
                }
            }
        }
        if self.emit_left && !left_matched {
            combined.truncate(left.len());
            combined.resize(left.len() + self.right_pad, Value::Null);
            meter.admit_row_masked(&combined, self.mem_mask)?;
            next.push(combined);
        }
        Ok(())
    }
}

impl Engine {
    pub(crate) fn exec_costed_nway_join(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv<'_>,
        params: &[Value],
        outer_stack: &[&[Value]],
        materialized: &[Vec<Row>],
        rel_work: &mut [i64],
        step_count: usize,
        stmt_rng: &crate::seam::StmtRng,
        meter: &mut Meter,
    ) -> Result<Vec<Row>> {
        let driver = plan.phys.relation_order[0];
        let mask = plan.memory_mask(meter);
        // Each join's residual ON after an ON pushdown (planner.md §3.3), else its complete ON.
        let join_ons = plan.join_ons();
        let mut running: Vec<Row> = Vec::with_capacity(materialized[driver].len());
        for row in &materialized[driver] {
            let placed = place_physical_relation_row(plan, driver, row);
            meter.admit_row_masked(&placed, &mask)?;
            running.push(placed);
        }
        for (position, step) in plan.phys.join_steps.iter().take(step_count).enumerate() {
            let inner = plan.phys.relation_order[position + 1];
            let inner_inl = plan.phys.rel_inl_bounds[inner].is_some();
            self.observe_join(step.hash_join.is_some(), inner_inl, running.len());
            let inner_lateral = plan.rels[inner].lateral;
            let inner_rows = &materialized[inner];
            let step_kind = physical_step_kind(plan, step);
            let emit_left = matches!(step_kind, JoinKind::Left | JoinKind::Full);
            let emit_right = matches!(step_kind, JoinKind::Right | JoinKind::Full);
            let hash_table = step
                .hash_join
                .as_ref()
                .map(|hash| {
                    HashJoinTable::build(hash, plan.rels[inner].offset, 0, inner_rows, meter)
                })
                .transpose()?;
            let mut next = Vec::new();
            let mut right_matched = vec![false; inner_rows.len()];
            for left in &running {
                let inl_rows;
                let lateral_rows;
                let mut lateral_outer_stack;
                let hash_rows;
                let candidates = if inner_inl {
                    let before = meter.accrued;
                    inl_rows = self.materialize_rel(
                        plan,
                        inner,
                        params,
                        outer_stack,
                        left,
                        stmt_rng,
                        env.ctes,
                        meter,
                    )?;
                    rel_work[inner] += meter.accrued - before;
                    &inl_rows
                } else if inner_lateral {
                    lateral_outer_stack = outer_stack.to_vec();
                    lateral_outer_stack.push(left);
                    let before = meter.accrued;
                    lateral_rows = self.materialize_rel(
                        plan,
                        inner,
                        params,
                        &lateral_outer_stack,
                        &[],
                        stmt_rng,
                        env.ctes,
                        meter,
                    )?;
                    rel_work[inner] += meter.accrued - before;
                    &lateral_rows
                } else if let Some(table) = &hash_table {
                    hash_rows = table
                        .probe(step.hash_join.as_ref().expect("hash step"), left, meter)?
                        .into_iter()
                        .map(|index| inner_rows[index].clone())
                        .collect();
                    &hash_rows
                } else {
                    inner_rows
                };
                let mut left_matched = false;
                // The candidate pair is assembled in one scratch row, so a pair ON rejects
                // allocates nothing.
                let mut combined = left.clone();
                let offset = plan.rels[inner].offset;
                for (candidate_index, right) in candidates.iter().enumerate() {
                    meter.join_pair(!inner_inl && hash_table.is_none())?;
                    combined[offset..offset + right.len()].clone_from_slice(right);
                    let mut keep = true;
                    for &on_index in &step.on_indices {
                        let Some(predicate) = &join_ons[on_index] else {
                            continue;
                        };
                        if !predicate.eval_filter(&combined, env, meter)? {
                            keep = false;
                            break;
                        }
                    }
                    if keep {
                        meter.admit_row_masked(&combined, &mask)?;
                        next.push(combined.clone());
                        left_matched = true;
                        if emit_right {
                            right_matched[candidate_index] = true;
                        }
                    }
                }
                if emit_left && !left_matched {
                    meter.admit_row_masked(left, &mask)?;
                    next.push(left.clone());
                }
                // A per-left-row INL / LATERAL re-materialization is consumed (memory.md §5.3).
                if inner_inl || inner_lateral {
                    meter.release_rows_masked(candidates, &plan.rel_masks[inner]);
                }
            }
            if emit_right {
                for (index, right) in inner_rows.iter().enumerate() {
                    if right_matched[index] {
                        continue;
                    }
                    let mut combined = vec![Value::Null; logical_join_row_width(plan)];
                    let offset = plan.rels[inner].offset;
                    combined[offset..offset + right.len()].clone_from_slice(right);
                    meter.admit_row_masked(&combined, &mask)?;
                    next.push(combined);
                }
            }
            // The step's input rows are consumed once its output is built (memory.md §5.3).
            meter.release_rows_masked(&running, &mask);
            running = next;
            if position + 1 < plan.phys.join_steps.len()
                && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
            {
                profile
                    .record_meter(
                        if step.hash_join.is_some() {
                            "Hash Join"
                        } else {
                            "Nested Loop"
                        }
                        .to_string(),
                        meter.accrued
                            - plan.phys.relation_order[position + 2..]
                                .iter()
                                .map(|&i| rel_work[i])
                                .sum::<i64>(),
                    )
                    .emitted(running.len());
            }
        }
        Ok(running)
    }

    fn exec_costed_two_relation_join(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv<'_>,
        params: &[Value],
        outer_stack: &[&[Value]],
        materialized: &[Vec<Row>],
        rel_work: &mut [i64],
        stmt_rng: &crate::seam::StmtRng,
        meter: &mut Meter,
    ) -> Result<Vec<Row>> {
        let outer_ordinal = super::optimize::physical_rel_ordinal(plan, 0);
        let inner_ordinal = super::optimize::physical_rel_ordinal(plan, 1);
        let outer_rows = &materialized[outer_ordinal];
        let inner_inl = plan.phys.rel_inl_bounds[inner_ordinal].is_some();
        self.observe_join(plan.phys.hash_join.is_some(), inner_inl, outer_rows.len());
        let inner_rows = &materialized[inner_ordinal];
        let on = plan.join_on(0);
        let hash_table = if let Some(hash) = &plan.phys.hash_join {
            Some(HashJoinTable::build(
                hash,
                plan.rels[inner_ordinal].offset,
                plan.rels[outer_ordinal].offset,
                inner_rows,
                meter,
            )?)
        } else {
            None
        };

        let mask = plan.memory_mask(meter);
        let mut out = Vec::new();
        let inner_offset = plan.rels[inner_ordinal].offset;
        for outer_row in outer_rows {
            // The outer row in its logical slots: the INL probe's sibling row, and the scratch row
            // each candidate pair is assembled in, so a pair ON rejects allocates nothing.
            let mut combined = place_physical_relation_row(plan, outer_ordinal, outer_row);
            let inl_rows = if inner_inl {
                let before = meter.accrued;
                let rows = self.materialize_rel(
                    plan,
                    inner_ordinal,
                    params,
                    outer_stack,
                    &combined,
                    stmt_rng,
                    env.ctes,
                    meter,
                )?;
                rel_work[inner_ordinal] += meter.accrued - before;
                rows
            } else {
                Vec::new()
            };
            let hash_rows: Vec<&Row>;
            // The inner relation is read in place; only a kept pair copies its values.
            let candidates: &mut dyn Iterator<Item = &Row> = if inner_inl {
                &mut inl_rows.iter()
            } else if let Some(table) = &hash_table {
                hash_rows = table
                    .probe(
                        plan.phys.hash_join.as_ref().expect("hash plan"),
                        outer_row,
                        meter,
                    )?
                    .into_iter()
                    .map(|i| &inner_rows[i])
                    .collect();
                &mut hash_rows.into_iter()
            } else {
                &mut inner_rows.iter()
            };
            for inner_row in candidates {
                meter.join_pair(!inner_inl && hash_table.is_none())?;
                combined[inner_offset..inner_offset + inner_row.len()].clone_from_slice(inner_row);
                let keep = match &on {
                    None => true,
                    Some(pred) => pred.eval_filter(&combined, env, meter)?,
                };
                if keep {
                    meter.admit_row_masked(&combined, &mask)?;
                    out.push(combined.clone());
                }
            }
            // A per-outer-row INL re-materialization is consumed (memory.md §5.3).
            if inner_inl {
                meter.release_rows_masked(&inl_rows, &plan.rel_masks[inner_ordinal]);
            }
        }
        Ok(out)
    }

    /// Record `label` as a parent node of the running EXPLAIN ANALYZE profile, unless it is the
    /// plan root (whose cost the statement total already reports). A no-op when no profile is open.
    pub(crate) fn record_actual_parent(
        &self,
        plan: &SelectPlan,
        label: &'static str,
        cost: i64,
        rows: usize,
    ) {
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut()
            && select_actual_root_node(plan) != label
        {
            let sample = profile.record_parent(label.to_string(), cost);
            if label == "Sort" {
                sample.sorted(plan, rows);
            } else {
                sample.emitted(rows);
            }
        }
    }

    // Plain DISTINCT renders below Sort. A non-direct projection may
    // physically sort first. Attribute that work only after deduplication,
    // when the logical input and output counts of the Sort are known.
    pub(crate) fn record_distinct(
        &self,
        plan: &SelectPlan,
        meter: &Meter,
        rows: usize,
        prior_sort: Option<i64>,
    ) {
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            let root = select_actual_root_node(plan);
            if root != "Distinct" {
                profile
                    .record_meter("Distinct".into(), meter.accrued - prior_sort.unwrap_or(0))
                    .emitted(rows);
            }
            if prior_sort.is_some() && root != "Sort" {
                profile
                    .record_meter("Sort".into(), meter.accrued)
                    .sorted(plan, rows);
            }
        }
    }

    /// SELECT DISTINCT over materialized rows: project every input row (charging its projection
    /// cost — the cost.md §3 asymmetry) and keep the first occurrence of each projected row. The
    /// dedup index is membership-only, so the output order is the input order and no hash-map
    /// iteration order leaks (CLAUDE.md §8/§10). Each input row is freed once projected; its
    /// memory charge (measured through `input_mask` when the plan masks unread columns) and the
    /// dedup set's are returned after the pass (memory.md §5.3, §6.2).
    fn distinct_project(
        &self,
        plan: &SelectPlan,
        rows: Vec<Row>,
        input_mask: Option<&[bool]>,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Vec<Vec<Value>>> {
        let mut seen = RowIndex::default();
        let mut distinct_rows: Vec<Vec<Value>> = Vec::new();
        let mut seen_charge = 0i64;
        let mut input_charge = 0i64;
        for row in rows {
            if meter.query_memory_active() {
                input_charge += match input_mask {
                    Some(mask) => crate::memsize::row_bytes_masked(&row, mask),
                    None => crate::memsize::row_bytes(&row),
                };
            }
            let out = plan.distinct_projection(row, env, meter)?;
            charge_hash_keys(meter, &out)?;
            if let Err(hash) = seen.probe_distinct(&out, |at| distinct_rows[at] == out) {
                if meter.query_memory_active() {
                    let bytes = crate::memsize::entry_bytes(&out);
                    meter.reserve_query(bytes)?;
                    seen_charge += bytes;
                }
                meter.admit_row(&out)?;
                meter.charge(COSTS.state_entry);
                seen.insert(hash, distinct_rows.len());
                distinct_rows.push(out);
            }
        }
        meter.release_query(seen_charge);
        meter.release_query(input_charge);
        Ok(distinct_rows)
    }

    // Specialized paths run before recursive materialization. Keep their
    // scratch and tentative emitters off every nested WITH frame (cost.md §7.1).
    #[inline(never)]
    fn try_select_emitter(
        &self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
        fast: bool,
    ) -> Result<Option<Emitter>> {
        let (params, outer, stmt_rng) = (env.params, env.outer, env.rng);
        if fast
            && plan.is_agg
            && let Some(col) = self.unnest_aggregate_column(plan)
        {
            return outline(|| self.aggregate_unnest(plan, col, env, meter)).map(Some);
        }
        if fast
            && let [Some(ScanBound::Index(ib))] = plan.phys.rel_bounds.as_slice()
            && (ib.count_only || ib.fold_column.is_some())
            && exact_endpoints(ib, params, outer)
        {
            return outline(|| {
                let rel = &plan.rels[0];
                let mut count = 0i64;
                let accumulate = COSTS.aggregate_accumulate * plan.agg_specs.len() as i64;
                let mut fold = IndexFold::new(&plan.agg_specs);
                let mut extra = 0;
                let mut covered = false;
                if let Some((bound, prefix)) = build_index_bound(ib, params, outer, &[]) {
                    let snap = self.relation_snap(rel.db.as_deref(), &rel.table_name);
                    let store = snap.index_store(&ib.name_key);
                    let table = snap.store(&rel.table_name);
                    let pk_width = table.shape().key_len;
                    let cover = ib.fold_column.and_then(|_| {
                        IntegerCover::new(
                            snap.table(&rel.table_name)?,
                            &ib.name_key,
                            &plan.rel_masks[0],
                        )
                    });
                    let operand = cover.as_ref().map(|c| {
                        c.operand(
                            ib.fold_column.unwrap(),
                            ib.eq_cols.len() + usize::from(ib.range.is_some()),
                        )
                    });
                    covered = operand.is_some();
                    let read = if covered {
                        COSTS.index_cover
                    } else {
                        table.height() as i64 * COSTS.page_read + COSTS.index_fetch
                    };
                    let mut slots =
                        table.integer_index_slots(if ib.fold_column.is_some() && !covered {
                            pk_width
                        } else {
                            0
                        });
                    let mut key = Vec::new();
                    let nodes = store.overlap_node_count(&bound);
                    store.store_scan(bound, false).fold_prefix(
                        u16::MAX as usize, // A full leaf, including on 32-bit hosts.
                        &mut |leaf, range| {
                            if let Some(col) = ib.fold_column {
                                let ty = table.col_types()[col].scalar();
                                let minimum = prefix + ib.suffix.len() + pk_width;
                                let unit = read + COSTS.storage_row_read + accumulate;
                                for start in range.clone().step_by(32) {
                                    meter.checkpoint()?;
                                    let mut work = 0;
                                    let mut hits = 0;
                                    // Preserve entry order and charge the completed prefix
                                    // even if a point lookup or checked transition fails.
                                    let result = (|| -> Result<()> {
                                        for i in start..range.end.min(start + 32) {
                                            let value = if let Some(operand) = &operand {
                                                operand.read(leaf.key_parts(i))?
                                            } else {
                                                let pk = leaf
                                                    .packed
                                                    .as_ref()
                                                    .and_then(|p| {
                                                        p.index_suffix(i, pk_width, minimum)
                                                    })
                                                    .unwrap_or_else(|| {
                                                        ib.gather_key(
                                                            leaf.key_into(i, &mut key),
                                                            prefix,
                                                            pk_width,
                                                        )
                                                    });
                                                slots.integer(pk, col, ty)?
                                            };
                                            if let Some(x) = value {
                                                work += fold.add(x)?;
                                            }
                                            hits += 1;
                                        }
                                        Ok(())
                                    })();
                                    count += hits;
                                    extra += work;
                                    meter.charge(hits * unit + work);
                                    result?;
                                }
                            } else {
                                meter.checkpoint()?;
                                let n = range.len() as i64;
                                let before = (count + 31) / 32;
                                count += n;
                                meter.charge(
                                    ((count + 31) / 32 - before)
                                        * (COSTS.storage_row_read + accumulate),
                                );
                            }
                            Ok(true)
                        },
                    )?;
                    meter.charge(nodes as i64 * COSTS.page_read);
                }
                self.observe_path(
                    if ib.count_only {
                        "scan/metadata"
                    } else if covered {
                        "scan/covering"
                    } else {
                        "scan/index"
                    },
                    count,
                    0,
                    -1,
                );
                if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                    let billed = if ib.count_only {
                        (count + 31) / 32
                    } else {
                        count
                    };
                    let scan = meter
                        .accrued
                        .saturating_sub(billed * accumulate + extra)
                        .max(0);
                    profile
                        .record(select_actual_rel_node(rel), scan)
                        .scan(count as usize);
                    profile
                        .record_parent("Filter".to_string(), scan)
                        .rows(count as usize, count as usize);
                }
                let row = fold.finish(&plan.agg_specs, count)?;
                meter.admit_row(&row)?;
                self.order_aggregate_rows(plan, vec![row], env, meter)
            })
            .map(Some);
        }
        if fast
            && plan.is_agg
            && let [Some(ScanBound::Index(ib))] = plan.phys.rel_bounds.as_slice()
            && let Some(em) = outline(|| pipeline::indexed(plan, ib, env, meter))?
        {
            return Ok(Some(em));
        }
        if fast
            && plan.has_window
            && let Some(em) = outline(|| pipeline::window_positions(plan, env, meter))?
        {
            return Ok(Some(em));
        }
        if fast
            && plan.is_agg
            && (plan.rels.len() >= 2 || matches!(plan.rels.as_slice(), [r] if r.derived.is_some()))
            && let Some(em) = outline(|| pipeline::resident::aggregate_join(plan, env, meter))?
        {
            return Ok(Some(em));
        }
        if fast
            && plan.is_agg
            && let Some(em) = outline(|| self.integer_cte_aggregate(plan, env, meter))?
        {
            return Ok(Some(em));
        }
        if let Some(mut pipe) = pipeline::Pipeline::open(plan, env, meter)? {
            if plan.is_agg {
                return pipe.aggregate(plan, env, meter).map(Some);
            }
            return Ok(Some(Emitter::Pipeline(pipe)));
        }
        if fast && let Some(nearest) = &plan.phys.nearest {
            // Keep GiST search scratch off the recursive SELECT stack (nested WITH).
            return outline(|| self.exec_gist_nearest(plan, nearest, env, meter)).map(Some);
        }
        // A set-returning host call alone in FROM streams (host_srf.rs): its kernel is pulled only as
        // far as the WHERE, OFFSET and LIMIT need.
        if fast && host_set_stream_eligible(plan) {
            return self.exec_host_set_stream(plan, env, meter).map(Some);
        }

        // Vectorized single-table aggregate (batch, the PAX/vectorization program's executor track): a
        // SUM/COUNT/MIN/MAX/AVG with no DISTINCT / window, either whole-table or grouped by a
        // single integer column or expression (with any HAVING / ORDER BY), folds columnar /
        // int64-bucketed instead of the row-at-a-time group machinery below. Results and accrued cost
        // are byte-identical either way (the conformance corpus proves both). Ineligible ⇒ this is
        // skipped and the general aggregate branch runs unchanged. (An aggregate plan skips every
        // streaming fast-path below — they all require `!is_agg` — so this front-position placement
        // is only for clarity, mirroring the Go core's ordering.)
        let lane = fast
            && (!self.blocking_spill_eligible(plan)
                || self.bounded_whole_aggregate(plan)
                || self.handover_grouped_aggregate(plan))
            && self.vectorized_agg_eligible(plan);
        // A run that folds an expression or groups by one is always an attempt (below): it
        // interleaves filter and expression evaluation where the row path filters every row first.
        let expr_ops = lane && lane_evaluates_expressions(plan);
        if lane && !expr_ops && meter.can_batch_costs() {
            return self.exec_vectorized_agg(plan, env, meter).map(Some);
        }
        // Only a semantic fallback may rewind the meter (cost.md §6.1).
        if lane
            && !LANE_CEILING_OFF.get()
            && meter.guard().is_ok()
            && plan.filter.get().is_none_or(discard_safe)
            && plan.having.as_ref().is_none_or(discard_safe)
            && plan.order_exprs.iter().all(discard_safe)
        {
            let mark = meter.mark();
            let profile = self.explain_actual.borrow().clone();
            begin_attempt_inits();
            let attempt = self.exec_vectorized_agg(plan, env, meter);
            let accepted = match attempt {
                Ok(em) => Some(em),
                Err(e) if e.execution_stopped() => {
                    end_attempt_inits(false);
                    let (attempts, fallbacks) = LANE_CEILING_ATTEMPTS.get();
                    LANE_CEILING_ATTEMPTS.set((attempts + 1, fallbacks));
                    return Err(e);
                }
                // Dropped here, before the rewind, so the attempt's own releases run first.
                other => {
                    drop(other);
                    None
                }
            };
            end_attempt_inits(accepted.is_some());
            let (attempts, fallbacks) = LANE_CEILING_ATTEMPTS.get();
            LANE_CEILING_ATTEMPTS.set((attempts + 1, fallbacks + accepted.is_none() as u64));
            if let Some(em) = accepted {
                return Ok(Some(em));
            }
            self.observe_path(
                if plan.group_keys.is_empty() {
                    "fallback/aggregate"
                } else {
                    "fallback/group"
                },
                -1,
                -1,
                -1,
            );
            meter.rewind(mark);
            self.explain_actual.replace(profile);
        }

        // A direct EXISTS filter can already stream a plain reduction in
        // the scan lane above. Keep its constant-space input when eligible.
        if fast
            && plan.is_agg
            && !plan.phys.existence_filters.is_empty()
            && let Some(em) = outline(|| pipeline::resident::aggregate_join(plan, env, meter))?
        {
            return Ok(Some(em));
        }
        // Bounded streaming scan (spec/design/cost.md §3): a single-table query whose chosen access
        // path supplies its observable order stops row fetch/filter/project work at the LIMIT window.
        // This covers PK and compatible ordered-index intervals plus GIN/GiST candidate sets (whose
        // gather remains complete). Generalized bounds reach this dispatch from BufferedScan's first
        // pull; the older full/contiguous-PK shape also has a direct pull cursor.
        if fast && streaming_scan_eligible(plan) {
            return Ok(Some(Emitter::Final {
                rows: self.exec_streaming_scan(plan, env, meter, params)?.rows,
            }));
        }

        // Streaming secondary-index-order scan (cost.md §3 "secondary-index order"): compatible
        // bounded plans were caught above, so this fallback handles the no-bound LIMIT shape. Walk
        // the ordering index, decoding a covered row or fetching its table payload.
        if let Some(io) = &plan.phys.index_order
            && fast
        {
            return Ok(Some(Emitter::Final {
                rows: self.exec_index_order_scan(plan, io, env, meter)?.rows,
            }));
        }

        // Streaming external sort (spec/design/spill.md §5): a single-table, no-join,
        // non-aggregate, non-DISTINCT query with an ORDER BY the scan does NOT already satisfy
        // (`!plan.phys.pk_ordered` — caught above) streams scan→filter→Sorter, so the input is never
        // materialized in the executor heap and the sort spills sorted runs to disk under work_mem
        // (file-backed databases). DISTINCT/aggregate/join take the eager path below, and an
        // incompatible index bound does not stream through this sorter. Results + cost are identical
        // to the eager sort (the sort is unmetered — cost.md §3; spill.md §6).
        if fast
            && !plan.order.is_empty()
            && !plan.phys.pk_ordered
            && plan.order_exprs.is_empty() // a materialized expression key takes the eager path below
            && plan.rels.len() == 1
            && plan.joins.is_empty()
            && !plan.is_agg
            && !plan.has_window
            && !plan.distinct
            && plan.distinct_on == 0
            && !matches!(
                plan.phys.rel_bounds[0],
                Some(ScanBound::Index(_))
                | Some(ScanBound::Gin(_))
                | Some(ScanBound::Gist(_))
                | Some(ScanBound::PkSet(_))
                | Some(ScanBound::IndexSet(_))
            )
            // A set-returning relation takes the eager path (functions.md §10).
            && plan.rels[0].srf.is_none()
            // A CTE reference takes the eager path (cte.md §5).
            && plan.rels[0].cte.is_none()
            // A derived table takes the eager path (grammar.md §42).
            && plan.rels[0].derived.is_none()
        {
            // The streaming sort yields its output LAZILY (streaming.md §4/§7) — `exec_streaming_sort`
            // runs the scan + sort + OFFSET skip and returns an `Emitter::Sorted` over the `SortedRows`
            // pull iterator; the window's row_produced + projection is charged by the emitter drive.
            return self.exec_streaming_sort(plan, env, meter, params).map(Some);
        }

        // Streaming two-table join (cost.md §3 "JOIN"): the planner set `join_pk_ordered` only for a
        // two-table INNER/CROSS join whose ORDER BY the OUTER relation's PK scan order satisfies, with
        // a LIMIT. The join drives/probes the outer in PK order so the output is already ordered — the
        // sort is elided and the loop short-circuits a top-N.
        if fast && plan.phys.join_pk_ordered {
            if self.blocking_spill_eligible(plan) {
                return self.exec_blocking_spill(plan, env, meter).map(Some);
            }
            return Ok(Some(Emitter::Final {
                rows: if plan.phys.join_steps.len() + 1 == plan.rels.len() && plan.rels.len() >= 3 {
                    self.exec_streaming_nway_join(plan, env, meter, params, outer, stmt_rng)?
                        .rows
                } else {
                    self.exec_streaming_join(plan, env, meter, params, outer, stmt_rng)?
                        .rows
                },
            }));
        }

        // Windowed top-N (spec/design/window.md §5.2, cost.md §3): a plain window query whose LIMIT is
        // answerable from the first OFFSET+LIMIT PK-scan rows (a backward window over the PK-ordered
        // scan) scans only that prefix instead of the whole table — the window analog of the streaming
        // LIMIT short-circuit. Ineligible window queries fall through to the eager materialize below.
        if fast && self.window_top_n_eligible(plan) {
            return self.exec_window_top_n(plan, env, meter, params).map(Some);
        }

        // Columnar projection fast path (batch, packed-leaf.md §11 Tracks A2–A4): a bare-column projection
        // over a single-table full/PK-bounded scan with no ORDER BY / LIMIT / OFFSET / blocking operator
        // gathers only its projected columns of the surviving records into dense lanes and emits from them
        // — never the full-width row the materialize path below allocates per record. A WHERE predicate is
        // evaluated during the walk, on the stored bytes where it can (A4). Under a cost ceiling it runs as
        // an attempt (below). Gated to file-backed stores
        // (project_columnar declines otherwise, falling through to the identical-cost row path).
        // Cost-neutral by construction.
        if fast
            && meter.can_batch_costs()
            && vectorized_project_eligible(plan)
            && let Some(em) = self.project_columnar(plan, env, params, outer, meter)?
        {
            return Ok(Some(em));
        }
        // Under a cost ceiling the gather is an attempt, exactly as the aggregate lane's is (cost.md
        // §6.1): the row path here is the eager materialize below, which also scans and filters
        // everything before it emits, so the two differ only in how they accrue on the way.
        if fast
            && !meter.can_batch_costs()
            && vectorized_project_eligible(plan)
            && !LANE_CEILING_OFF.get()
            && meter.guard().is_ok()
            && plan.filter.get().is_none_or(discard_safe)
        {
            let mark = meter.mark();
            let profile = self.explain_actual.borrow().clone();
            begin_attempt_inits();
            let attempt = self.project_columnar(plan, env, params, outer, meter);
            let declined = matches!(attempt, Ok(None));
            let accepted = match attempt {
                Ok(Some(em)) => Some(em),
                Err(e) if e.execution_stopped() => {
                    end_attempt_inits(false);
                    let (attempts, fallbacks) = LANE_CEILING_ATTEMPTS.get();
                    LANE_CEILING_ATTEMPTS.set((attempts + 1, fallbacks));
                    return Err(e);
                }
                other => {
                    drop(other);
                    None
                }
            };
            end_attempt_inits(accepted.is_some());
            if !declined {
                let (attempts, fallbacks) = LANE_CEILING_ATTEMPTS.get();
                LANE_CEILING_ATTEMPTS.set((attempts + 1, fallbacks + accepted.is_none() as u64));
            }
            if let Some(em) = accepted {
                return Ok(Some(em));
            }
            self.observe_path("fallback/project", -1, -1, -1);
            meter.rewind(mark);
            self.explain_actual.replace(profile);
        }

        if fast && self.blocking_spill_eligible(plan) {
            return self.exec_blocking_spill(plan, env, meter).map(Some);
        }

        Ok(None)
    }

    /// Run a [`SelectPlan`]'s **blocking part** and return an [`Emitter`] describing how to emit its
    /// output rows (spec/design/streaming.md §4, S4): the scan / join / `WHERE` / window / `ORDER BY`
    /// / `GROUP BY` / `DISTINCT` all run here (charging their cost into `meter`), producing either an
    /// intermediate `Buffer` (windowed, projected lazily on emission) or, for the special
    /// input-streaming paths, a fully-formed `Final` result. The caller drives the emission — eagerly
    /// ([`exec_select_plan`], the materialized `execute()` path) or lazily (`BufferedScan`, the
    /// `query()` path) — so the output `Vec` is built once, by whichever drive is in use. The shared
    /// `stmt_rng` threads the per-statement entropy through both the blocking part and the (possibly
    /// deferred) projection, so a projection-list `uuidv7()`/`now()` draws the identical sequence
    /// whichever drive runs it (streaming.md §6).
    pub(crate) fn exec_select_emit(
        &self,
        plan: &SelectPlan,
        outer: &[&[Value]],
        params: &[Value],
        ctes: CteCtx,
        stmt_rng: &crate::seam::StmtRng,
        meter: &mut Meter,
    ) -> Result<Emitter> {
        // A deferred body's key-bound uncorrelated subqueries run as its block is set up, before any
        // scan opens (cost.md §3 "Subqueries").
        self.run_block_bound_inits(plan, params, ctes, meter)?;
        // A FROM-less SELECT starts with one logical zero-column row.
        // A bare Result is the root, so its cursor already supplies this count.
        if plan.rels.is_empty()
            && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
            && select_actual_root_node(plan) != "Result"
        {
            profile.record("Result".into(), 0).emitted(1);
        }
        let env = EvalEnv {
            exec: self,
            params,
            outer,
            rng: stmt_rng,
            ctes,
            host_batch: None,
        };
        // A WHERE contradiction (planner.md §3.1) skips every scan lane: the eager pipeline below
        // runs over an empty FROM (materialize_rel reads nothing), so aggregates still see their
        // empty input.
        let fast = !plan.where_contradiction();
        if let Some(emitter) = self.try_select_emitter(plan, &env, meter, fast)? {
            return Ok(emitter);
        }

        // Materialize each relation once, in primary-key order (base tables drain a ScanSource — the
        // page_read block + per-row storage_row_read accrue inside next(), cost.md §3). The nested
        // loop re-reads from these in-memory buffers, which are not stores and charge nothing. A
        // CORRELATED `LATERAL` relation (§44) depends on the left-hand row, so it cannot be
        // materialized up front — a placeholder holds its slot and the join loop re-materializes it
        // per combined left row.
        // An INDEX-NESTED-LOOP relation (cost.md §3 "JOIN") likewise depends on the left-hand row
        // (its bound seeks per outer row), so it is not materialized up front either — a placeholder
        // holds its slot and the join loop re-materializes it per left row.
        let mem_mask = plan.memory_mask(meter);
        let mut materialized: Vec<Vec<Row>> = Vec::with_capacity(plan.rels.len());
        let mut rel_work = vec![0i64; plan.rels.len()];
        let buffered = buffered_columns(plan);
        for (ri, rel) in plan.rels.iter().enumerate() {
            if rel.lateral || plan.phys.rel_inl_bounds[ri].is_some() {
                materialized.push(Vec::new());
                continue;
            }
            let before = meter.accrued;
            materialized.push(self.materialize_rel_buffering(
                plan,
                ri,
                params,
                outer,
                &[],
                stmt_rng,
                env.ctes,
                meter,
                buffered[ri].as_deref(),
            )?);
            rel_work[ri] = meter.accrued - before;
        }

        // Everything after the relations are materialized runs in its own frame: a derived table
        // nests through `materialize_rel` above, so that recursion carries only this prefix
        // (spec/design/cost.md §7.1).
        outline(|| {
            // Left-deep nested-loop join. `running` holds the combined rows over the relations
            // joined so far (starting with the first table's rows). For each join, concatenate
            // every running row with every right-table row; CROSS keeps all pairs, INNER keeps a
            // pair iff its ON predicate is TRUE (three-valued — a NULL join key never matches).
            // LEFT/FULL additionally emit each unmatched left row NULL-extended over the right
            // side; RIGHT/FULL emit each unmatched right row NULL-extended over the left side.
            // The NULL-extension pushes evaluate no ON (no operator_eval — spec/design/cost.md §3).
            // Output order is deterministic: running order (outer) then right key order (inner),
            // each unmatched left row after its (empty) match run, all unmatched right rows last in
            // right key order — so a join is deterministic even with no ORDER BY (CLAUDE.md §10).
            // A FROM-less SELECT has no relations: seed `running` with ONE virtual zero-column row
            // instead of a table's rows (grammar.md §34). No scan ran, so no scan cost accrued.
            let mut running: Vec<Row>;
            if plan.phys.join_steps.len() + 1 == plan.rels.len()
                && plan.phys.relation_order.len() == plan.rels.len()
                && plan.rels.len() >= 3
            {
                running = self.exec_costed_nway_join(
                    plan,
                    &env,
                    params,
                    outer,
                    &materialized,
                    &mut rel_work,
                    plan.phys.join_steps.len(),
                    stmt_rng,
                    meter,
                )?;
            } else if plan.phys.relation_order.len() == 2 {
                running = self.exec_costed_two_relation_join(
                    plan,
                    &env,
                    params,
                    outer,
                    &materialized,
                    &mut rel_work,
                    stmt_rng,
                    meter,
                )?;
            } else {
                running = if plan.rels.is_empty() {
                    // (A FROM-less contradiction produces no virtual row either.)
                    if fast {
                        meter.admit_row(&[])?;
                        vec![Vec::new()]
                    } else {
                        Vec::new()
                    }
                } else {
                    std::mem::take(&mut materialized[0])
                };
                for (k, pj) in plan.joins.iter().enumerate() {
                    if k > 0
                        && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
                    {
                        // The previous step has finished. Scans for the
                        // not-yet-joined right inputs were preloaded.
                        let node = if k == 1 && plan.phys.hash_join.is_some() {
                            "Hash Join"
                        } else {
                            "Nested Loop"
                        };
                        profile
                            .record_meter(
                                node.into(),
                                meter.accrued - rel_work[k + 1..].iter().sum::<i64>(),
                            )
                            .emitted(running.len());
                    }
                    // The residual ON after an ON pushdown (planner.md §3.3), else the complete ON.
                    let on = plan.join_on(k);
                    let emit_left = matches!(pj.kind, JoinKind::Left | JoinKind::Full);
                    let emit_right = matches!(pj.kind, JoinKind::Right | JoinKind::Full);
                    // NULL-pad widths come from the PLAN, never a sampled row, so they are correct even
                    // when `running`/`right_rows` is empty: the right table begins at flat offset
                    // rels[k+1].offset (= the width of every running row) and is that many columns wide.
                    let left_pad = plan.rels[k + 1].offset;
                    let right_pad = plan.rels[k + 1].col_count;
                    let mut next: Vec<Row> = Vec::new();
                    let step = NestedLoopStep {
                        on: on.as_ref(),
                        ordinary: plan.phys.rel_inl_bounds[k + 1].is_none()
                            && (k != 0 || plan.phys.hash_join.is_none()),
                        env: &env,
                        mem_mask: &mem_mask,
                        emit_left,
                        right_pad,
                    };
                    // Two shapes re-materialize the right relation ONCE PER combined left-hand row:
                    // - a CORRELATED LATERAL relation (§44), with that row pushed onto the outer-row
                    //   stack as the body's immediate outer (the correlated-subquery mechanism). The
                    //   plan guarantees INNER/CROSS/LEFT here (RIGHT/FULL to a correlated lateral is
                    //   42P10);
                    // - an INDEX-NESTED-LOOP inner relation (cost.md §3 "JOIN"), its scan bounded per
                    //   outer row by the `Sibling` columns of that row (a per-outer-row seek instead of
                    //   a full scan). Detection restricts this to the RIGHT/nullable side of an
                    //   INNER/CROSS/LEFT join (a preserved side cannot be bounded per outer row).
                    // Neither has an unmatched-RIGHT emission. The whole ON/WHERE stays applied (the
                    // ON here, the WHERE below), so rows are unchanged.
                    self.observe_join(
                        k == 0 && plan.phys.hash_join.is_some(),
                        plan.phys.rel_inl_bounds[k + 1].is_some(),
                        running.len(),
                    );
                    let lateral = plan.rels[k + 1].lateral;
                    if lateral || plan.phys.rel_inl_bounds[k + 1].is_some() {
                        debug_assert!(
                            lateral || !emit_right,
                            "index-nested-loop excludes RIGHT/FULL joins"
                        );
                        for left in &running {
                            let lat_outer: Vec<&[Value]>;
                            let (rel_outer, sibling): (&[&[Value]], &[Value]) = if lateral {
                                let mut stack = outer.to_vec();
                                stack.push(left);
                                lat_outer = stack;
                                (&lat_outer, &[])
                            } else {
                                (outer, left)
                            };
                            let before = meter.accrued;
                            let right_rows = self.materialize_rel(
                                plan,
                                k + 1,
                                params,
                                rel_outer,
                                sibling,
                                stmt_rng,
                                env.ctes,
                                meter,
                            )?;
                            rel_work[k + 1] += meter.accrued - before;
                            step.join_left_row(
                                left,
                                right_rows.iter().enumerate(),
                                None,
                                &mut next,
                                meter,
                            )?;
                            // The per-left-row re-materialization is consumed (memory.md §5.3).
                            meter.release_rows_masked(&right_rows, &plan.rel_masks[k + 1]);
                        }
                        meter.release_rows_masked(&running, &mem_mask);
                        running = next;
                        continue;
                    }
                    let right_rows = &materialized[k + 1];
                    // The hash rule is exactly two inputs, so it can only own join 0. Build the right input
                    // once, then probe running rows in left order. Bucket indices retain right order and the
                    // full ON is rechecked, reproducing nested-loop enumeration and LEFT null-extension.
                    if k == 0
                        && let Some(hash_plan) = &plan.phys.hash_join
                    {
                        let table = HashJoinTable::build(
                            hash_plan,
                            plan.rels[1].offset,
                            plan.rels[0].offset,
                            right_rows,
                            meter,
                        )?;
                        debug_assert!(on.is_some(), "a hash join always has an ON predicate");
                        for left in &running {
                            let candidates = table.probe(hash_plan, left, meter)?;
                            step.join_left_row(
                                left,
                                candidates.into_iter().map(|ri| (ri, &right_rows[ri])),
                                None,
                                &mut next,
                                meter,
                            )?;
                        }
                        meter.release_rows_masked(&running, &mem_mask);
                        running = next;
                        continue;
                    }
                    let mut right_matched = vec![false; right_rows.len()];
                    for left in &running {
                        step.join_left_row(
                            left,
                            right_rows.iter().enumerate(),
                            Some(&mut right_matched),
                            &mut next,
                            meter,
                        )?;
                    }
                    if emit_right {
                        for (ri, right) in right_rows.iter().enumerate() {
                            meter.poll()?;
                            if !right_matched[ri] {
                                let mut combined: Row = vec![Value::Null; left_pad];
                                combined.extend_from_slice(right);
                                meter.admit_row_masked(&combined, &mem_mask)?;
                                next.push(combined);
                            }
                        }
                    }
                    meter.release_rows_masked(&running, &mem_mask);
                    running = next;
                }
            }
            // The join phase is complete: its relation buffers are consumed (memory.md §5.3). A relation
            // moved into `running` left an empty buffer here.
            for (ri, rows) in materialized.iter().enumerate() {
                meter.release_rows_masked(rows, &plan.rel_masks[ri]);
            }

            // Scan labels can repeat (self joins), while the optimizer may render relations in physical
            // rather than authored order. Publish the accumulated leaf work in that same render order so
            // the label queues remain deterministic; dynamic INL/LATERAL probes contribute to one leaf.
            let physical_tree = (plan.rels.len() == 2 && plan.phys.relation_order.len() == 2)
                || (plan.rels.len() >= 3
                    && plan.phys.relation_order.len() == plan.rels.len()
                    && plan.phys.join_steps.len() + 1 == plan.rels.len());
            let relation_order: Vec<usize> = if physical_tree {
                plan.phys.relation_order.clone()
            } else {
                (0..plan.rels.len()).collect()
            };
            for ordinal in relation_order {
                let node = select_actual_rel_node(&plan.rels[ordinal]);
                if select_actual_root_node(plan) != node
                    && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
                {
                    profile.record_scan(node, rel_work[ordinal], ordinal, plan);
                }
            }

            if plan.rels.len() > 1 {
                let is_hash = (plan.rels.len() == 2 && plan.phys.hash_join.is_some())
                    || plan
                        .phys
                        .join_steps
                        .last()
                        .is_some_and(|step| step.hash_join.is_some());
                if let Some(profile) = self.explain_actual.borrow_mut().as_mut()
                    && select_actual_root_node(plan)
                        != if is_hash { "Hash Join" } else { "Nested Loop" }
                {
                    profile
                        .record_parent(
                            if is_hash { "Hash Join" } else { "Nested Loop" }.to_string(),
                            meter.accrued,
                        )
                        .emitted(running.len());
                }
            }

            // WHERE over the combined rows (consume `running`, no extra clone). A WHERE arithmetic
            // can trap (22003/22012); each surviving combined row's filter accrues operator_eval.
            // After a pushdown only the residual remains (planner.md §3.2); the pushed conjuncts
            // already ran as each relation was read.
            let filter = plan.post_join_filter();
            // The combined rows are in hand: the WHERE's host calls prefetch over them
            // (extensibility.md §4.2.1). Only a lone conjunct's calls are evaluated on every row; a
            // later conjunct's run only when the earlier ones pass (an AND), so they stay
            // batch-of-one.
            let filter_batch = filter
                .as_ref()
                .filter(|f| f.conjuncts.len() == 1)
                .and_then(|f| {
                    HostBatch::for_expr_iter(f.conjuncts.iter().copied(), self.host_registry())
                });
            let filter_env = EvalEnv {
                host_batch: filter_batch.as_ref(),
                ..env
            };
            if filter.is_some() {
                self.observe_path("filter/row", running.len() as i64, 0, 0);
            }
            let mut rows: Vec<Row> = Vec::new();
            for ri in 0..running.len() {
                meter.poll()?;
                if let Some(b) = &filter_batch {
                    b.set_row(ri, &running, running.len(), &filter_env, meter);
                }
                // Consume `running` row by row: the prefetch above has read the rows it needs.
                let row = std::mem::take(&mut running[ri]);
                let keep = match &filter {
                    None => true,
                    Some(f) => f.eval_filter(&row, &filter_env, meter)?,
                };
                if keep {
                    rows.push(row);
                } else {
                    meter.release_row_masked(&row, &mem_mask);
                }
            }
            if filter.is_some()
                && let Some(profile) = self.explain_actual.borrow_mut().as_mut()
                && select_actual_root_node(plan) != "Filter"
            {
                profile
                    .record_meter("Filter".to_string(), meter.accrued)
                    .rows(running.len(), rows.len());
            }

            // WINDOW stage (spec/design/window.md §5.2): a blocking operator over the post-WHERE rows,
            // running BEFORE the query ORDER BY / DISTINCT / LIMIT. Each window function's per-row
            // result is APPENDED to its row (so the projection reads result `i` at flat slot
            // `input_width + i`). Keep forward scan order for window ties. Reverse only the
            // completed rows for a descending full-PK ORDER BY. A GROUPED
            // window query (§2) runs the window stage over the GROUPED rows instead, inside the aggregate
            // branch below (after GROUP BY/HAVING) — so it is gated to plain (non-aggregate) windows here.
            if plan.has_window && !plan.is_agg {
                apply_window_stage(
                    &mut rows,
                    &plan.window_specs,
                    &plan.window_keys,
                    &env,
                    meter,
                )?;
                if plan.phys.pk_reverse {
                    rows.reverse();
                }
                self.record_actual_parent(plan, "Window", meter.accrued, rows.len());
            }

            // ORDER BY: a stable sort applying each key left to right — the first non-equal key
            // decides, and a full tie keeps the scan order (the sort is stable). Each key's NULL
            // placement is decoupled from its value-direction flip, so an explicit NULLS
            // FIRST|LAST overrides the default (spec/design/grammar.md §10).
            // (Aggregate queries sort their GROUP rows in the aggregate branch below — not these
            // pre-aggregation rows — so the sort here is gated to plain queries.)
            let distinct_order = plan.distinct_order();
            let mut prior_sort = None;
            if !plan.is_agg
                && !plan.order.is_empty()
                && distinct_order.is_none()
                && !(plan.has_window && plan.phys.pk_ordered)
            {
                let before = meter.accrued;
                // Materialize each general-expression ORDER BY key (grammar.md §10): evaluate it against the
                // post-WHERE (post-window) row and append the value, so its sort slot `final_width + k` reads
                // the appended column and the slot-based sort below is unchanged — the window-key precedent.
                // The evaluation is metered per node (cost.md §3); empty for a column/ordinal-only ORDER BY.
                crate::executor::charge_order_input(meter, plan, rows.len());
                materialize_order_exprs(&mut rows, &plan.order_exprs, &env, meter)?;
                if let Some(k) = plan.phys.top_k {
                    // Rows the top-k selection drops are discarded (memory.md §5.3): release the input,
                    // then re-reserve the kept rows (never more than was released).
                    meter.release_rows_masked(&rows, &mem_mask);
                    let acct = meter.query.clone();
                    let r = top_k_rows(rows, &plan.order, k, &acct, meter);
                    rows = meter.cost_first(r)?;
                    for row in &rows {
                        meter.admit_row_masked(row, &mem_mask)?;
                    }
                } else {
                    let acct = meter.query.clone();
                    let r = sort_rows(&mut rows, &plan.order, &acct, meter);
                    meter.cost_first(r)?;
                }
                if plan.distinct {
                    prior_sort = Some(meter.accrued - before);
                } else {
                    self.record_actual_parent(plan, "Sort", meter.accrued, rows.len());
                }
                if plan.distinct_on > 0 {
                    // DISTINCT ON (grammar.md §11.1): keep the first row of each key run; only the
                    // survivors are windowed and projected below.
                    rows = dedup_sorted_runs(rows, &plan.order[..plan.distinct_on], |row| {
                        meter.release_row_masked(row, &mem_mask)
                    });
                    self.record_actual_parent(plan, "Distinct", meter.accrued, rows.len());
                }
            }

            // LIMIT / OFFSET window bounds over a result of `len` rows. Clamp in the integer
            // domain against the row count before indexing — never truncate a huge count into
            // usize (CLAUDE.md §8; spec/design/grammar.md §9). The counts are already
            // non-negative (parser).
            let window_bounds = |len: usize| -> (usize, usize) {
                let start = plan.offset.unwrap_or(0).min(len as i64) as usize;
                let end = match plan.limit {
                    Some(lim) if lim < (len - start) as i64 => start + lim as usize,
                    _ => len,
                };
                (start, end)
            };

            // Build the output rows. The two paths differ in pipeline order
            // (spec/design/grammar.md §11): without DISTINCT the window slices the sorted
            // source rows and ONLY the windowed rows are projected; with DISTINCT every
            // (sorted) filtered row is projected — dedup must see them all — duplicates drop
            // by first occurrence, and the window then slices the DISTINCT rows.
            let emitter = if plan.is_agg {
                self.observe_row_fold(!plan.group_keys.is_empty(), rows.len());
                // Aggregate query — group + accumulate (aggregates.md §5). Fold every filtered row into
                // the accumulators — charging aggregate_accumulate per (row × aggregate) and the
                // operand's own operator_evals — then finalize to the synthetic row [agg_0..] and
                // project it. Even an empty input yields ONE group row (COUNT 0, others NULL —
                // spec/design/aggregates.md §4). The bucketing/finalize is unmetered (cost.md §3).
                // Bucket the post-WHERE rows by their group-key values. The bucket key is the
                // value-canonical Vec<Value> (its Eq/Hash collapse 1.5/1.50 and group NULL with
                // NULL — value.rs); the map is only an index, never iterated, so output order comes
                // from the insertion-ordered `groups` (no hashmap-order leak — CLAUDE.md §8/§10).
                // Whole-table aggregation (no GROUP BY) is one pre-created empty-key group, so it
                // emits ONE row even over zero input (COUNT 0, others NULL); GROUP BY over an empty
                // table creates no groups -> zero rows.
                // Per group: its key values, one Acc per aggregate, and one DISTINCT dedup set per
                // DISTINCT aggregate (`None` for a plain aggregate — `COUNT(DISTINCT x)`,
                // aggregates.md §5). The set is value-canonical (`Value`'s own Eq/Hash, so `1.5`/`1.50`
                // and `-0`/`+0` collapse, identical to the group-key bucketing).
                let new_accs = || -> Vec<Acc> {
                    plan.agg_specs
                        .iter()
                        .map(|s| Acc::from_spec(s, &self.session.time_zone))
                        .collect()
                };
                let new_seen = || -> Vec<Option<ValueSet>> {
                    plan.agg_specs
                        .iter()
                        .map(|s| s.distinct.then(ValueSet::default))
                        .collect()
                };
                // One grouping set per `plan.group_sets` (spec/design/aggregates.md §12): a plain GROUP BY
                // / whole-table aggregate has exactly one; ROLLUP / CUBE / GROUPING SETS have several. Each
                // set is bucketed independently over the SAME post-WHERE rows and its groups projected into
                // the shared synthetic row `[master_columns…, aggregate_results…, GROUPING_results…]`: a
                // column not grouped in this set is NULL, and each GROUPING() call's value comes from this
                // set's mask. The scan (storage_row_read) is upstream and counted once; aggregate_accumulate
                // + operand evals accrue per (set × row × passing aggregate). The per-set bucket index is
                // never iterated — output order comes from the insertion-ordered `groups` then the set order
                // (no hashmap-order leak — CLAUDE.md §8/§10).
                // Materialize the general-expression GROUP BY keys (aggregates.md §15): evaluate each per
                // post-WHERE row ONCE (charging its operator_evals, like an aggregate operand) and append
                // the value at flat slot `input_width + k`, so a master grouping-key index pointing there
                // reads it. Done before the (possibly multi-) grouping-set loop so each row is extended
                // once and the values are shared across sets. A plain column GROUP BY appends nothing.
                if !plan.group_exprs.is_empty() {
                    for row in rows.iter_mut() {
                        meter.checkpoint()?;
                        for ge in &plan.group_exprs {
                            let v = ge.eval(row, &env, meter)?;
                            meter.admit_value(&v)?;
                            row.push(v);
                        }
                    }
                }
                let mut group_rows: Vec<Vec<Value>> = Vec::new();
                // The last grouping set frees each post-WHERE row once folded; their charge is still
                // returned only after aggregation (memory.md §5.3).
                let input_charge: i64 = if meter.query_memory_active() {
                    rows.iter()
                        .map(|r| crate::memsize::row_bytes_masked(r, &mem_mask))
                        .sum()
                } else {
                    0
                };
                // The post-WHERE rows are in hand: the operands of the aggregates without a FILTER
                // (each evaluated once per row) prefetch their host calls over them, once per
                // grouping set (extensibility.md §4.2.1).
                let operand_batch = HostBatch::for_expr_iter(
                    plan.agg_specs
                        .iter()
                        .filter(|s| s.filter.is_none() && s.hypo.is_none())
                        .filter_map(|s| s.operand.as_ref()),
                    self.host_registry(),
                );
                let operand_env = EvalEnv {
                    host_batch: operand_batch.as_ref(),
                    ..env
                };
                for (set_index, gset) in plan.group_sets.iter().enumerate() {
                    let last_set = set_index + 1 == plan.group_sets.len();
                    if let Some(b) = &operand_batch {
                        b.reset();
                    }
                    // The bucket index holds group positions; a probe reads the row's key slots in place.
                    let mut index = RowIndex::default();
                    // Per group: key, accumulators, DISTINCT sets, and the group's query-memory charge —
                    // its entry plus everything its accumulators retain (memory.md §6.2/§6.3).
                    #[allow(clippy::type_complexity)]
                    let mut groups: Vec<(
                        Vec<Value>,
                        Vec<Acc>,
                        Vec<Option<ValueSet>>,
                        i64,
                    )> = Vec::new();
                    // An empty grouping set (the `()` / whole-table grand total) is one pre-created group,
                    // so it emits ONE row even over zero input; a non-empty set over an empty input emits
                    // nothing (spec/design/aggregates.md §4/§12).
                    if gset.key_cols.is_empty() {
                        let entry = if meter.query_memory_active() {
                            crate::memsize::entry_bytes(&[])
                        } else {
                            0
                        };
                        meter.reserve_query(entry)?;
                        groups.push((Vec::new(), new_accs(), new_seen(), entry));
                        index.insert(index.hash(std::iter::empty()), 0);
                    }
                    for ri in 0..rows.len() {
                        let owned;
                        let row: &Row = if last_set {
                            owned = std::mem::take(&mut rows[ri]);
                            &owned
                        } else {
                            &rows[ri]
                        };
                        meter.checkpoint()?; // enforce the cost ceiling per folded row (CLAUDE.md §13)
                        charge_hash_keys(meter, gset.key_cols.iter().map(|&gk| &row[gk]))?;
                        let hash = index.hash(gset.key_cols.iter().map(|&gk| &row[gk]));
                        let found = index.find(hash, |at| {
                            gset.key_cols
                                .iter()
                                .zip(&groups[at].0)
                                .all(|(&gk, v)| row[gk] == *v)
                        });
                        let gi = match found {
                            Some(i) => i,
                            None => {
                                let key: Vec<Value> =
                                    gset.key_cols.iter().map(|&gk| row[gk].clone()).collect();
                                let entry = if meter.query_memory_active() {
                                    crate::memsize::entry_bytes(&key)
                                } else {
                                    0
                                };
                                meter.reserve_query(entry)?;
                                let i = groups.len();
                                index.insert(hash, i);
                                meter.charge(COSTS.state_entry);
                                groups.push((key, new_accs(), new_seen(), entry));
                                i
                            }
                        };
                        for (si, spec) in plan.agg_specs.iter().enumerate() {
                            // FILTER (WHERE cond): a row for which the filter is not TRUE (FALSE or NULL)
                            // contributes nothing to THIS aggregate — its operand is not evaluated and it
                            // is not accumulated (aggregates.md §11). The filter's own operator_evals are
                            // charged (it is evaluated per row, like the operand); aggregate_accumulate is
                            // charged only for a row that passes. The pass/fold decision is deterministic
                            // (scan order is cross-core identical), so the metered cost is identical.
                            if let Some(f) = &spec.filter
                                && !f.eval(row, &env, meter)?.is_true()
                            {
                                continue;
                            }
                            meter.charge(COSTS.aggregate_accumulate);
                            // A hypothetical-set aggregate (rank/dense_rank/… — aggregates.md §19) buffers
                            // the row's WITHIN GROUP key TUPLE (no NULL-skip — every row counts, sorted by
                            // NULLS FIRST/LAST). The hypothetical row itself is evaluated per group at
                            // finalize. No DISTINCT (rejected at resolve).
                            if let Some(hp) = &spec.hypo {
                                let mut tuple = Vec::with_capacity(hp.keys.len());
                                for (k, sort) in hp.keys.iter().zip(&hp.sorts) {
                                    let kv = k.eval(row, &env, meter)?;
                                    charge_sort_key(meter, &kv, sort.collation.as_deref())?;
                                    tuple.push(kv);
                                }
                                if meter.query_memory_active() {
                                    let bytes = crate::memsize::row_bytes(&tuple);
                                    meter.reserve_query(bytes)?;
                                    groups[gi].3 += bytes;
                                }
                                if let Acc::Hypothetical { rows, .. } = &mut groups[gi].1[si] {
                                    rows.push(tuple);
                                }
                                continue;
                            }
                            let v = match &spec.operand {
                                Some(RExpr::Column(c)) if spec.counts_presence() => {
                                    meter.guard()?;
                                    if matches!(row[*c], Value::Null) {
                                        Value::Null
                                    } else {
                                        Value::Bool(true)
                                    }
                                }
                                Some(op) => {
                                    if let Some(b) = &operand_batch {
                                        b.set_row_with(
                                            ri,
                                            rows.len(),
                                            &|k| if k == ri { row } else { &rows[k] },
                                            &operand_env,
                                            meter,
                                        );
                                    }
                                    op.eval(row, &operand_env, meter)?
                                }
                                None => Value::Null, // COUNT(*) ignores the value
                            };
                            // An in-aggregate ORDER BY's keys are evaluated per passing row, after the
                            // argument and before the DISTINCT check (aggregates.md §22).
                            let tuple = match &spec.order {
                                Some(order) => {
                                    Some(agg_order_tuple(order, v.clone(), row, &env, meter)?)
                                }
                                None => None,
                            };
                            // DISTINCT: skip any value already folded into this group — the FIRST
                            // occurrence in scan order wins, so the set of folded values (and the
                            // decimal_work fold charges) is order-deterministic and cross-core identical.
                            // `insert` returns false when the value is a repeat. A NULL is skipped too,
                            // except by the JSON array aggregates, which fold it (aggregates.md §5).
                            if let Some(seen) = &mut groups[gi].2[si] {
                                if matches!(v, Value::Null) && !spec.distinct_keeps_null() {
                                    continue;
                                }
                                charge_hash_key(meter, &v)?;
                                if !seen.insert(&v) {
                                    continue;
                                }
                                if meter.query_memory_active() {
                                    let bytes =
                                        crate::memsize::entry_bytes(std::slice::from_ref(&v));
                                    meter.reserve_query(bytes)?;
                                    groups[gi].3 += bytes;
                                }
                                meter.charge(COSTS.state_entry);
                            }
                            // An ordered aggregate buffers the tuple (its retention charged like the
                            // hypothetical-set tuples); the fold runs in key order at finalize.
                            if let Some(tuple) = tuple {
                                if meter.query_memory_active() {
                                    let bytes = crate::memsize::row_bytes(&tuple);
                                    meter.reserve_query(bytes)?;
                                    groups[gi].3 += bytes;
                                }
                                if let Acc::Ordered { rows } = &mut groups[gi].1[si] {
                                    rows.push(tuple);
                                }
                                continue;
                            }
                            let group = &mut groups[gi];
                            group.1[si].fold_charged_in(
                                v,
                                meter,
                                &mut group.3,
                                Some(AggSession {
                                    exec: env.exec,
                                    rng: env.rng,
                                }),
                            )?;
                        }
                    }
                    // Build one synthetic row per group of this set: each master grouping column's value
                    // (NULL where this set doesn't group it), then the aggregate results, then each
                    // GROUPING() value (computed from this set's mask — spec/design/aggregates.md §12).
                    for (key, accs, _seen, mut charge) in groups {
                        let mut srow: Vec<Value> = Vec::with_capacity(
                            plan.group_keys.len()
                                + plan.agg_specs.len()
                                + plan.grouping_specs.len(),
                        );
                        for src in &gset.slot_src {
                            srow.push(match src {
                                Some(j) => key[*j].clone(),
                                None => Value::Null,
                            });
                        }
                        let sess = Some(AggSession {
                            exec: env.exec,
                            rng: env.rng,
                        });
                        for (si, mut acc) in accs.into_iter().enumerate() {
                            // An ordered-set aggregate's percentile fraction (the direct argument) is
                            // evaluated PER GROUP here, against the synthetic row's grouping-key values
                            // (aggregates.md §13/§17) — so it may reference grouping columns. Unmetered
                            // (the finalize step, like the sort), via a scratch meter. `mode` has none.
                            if let Acc::OrderedSet { frac, .. } = &mut acc
                                && let Some(osa) = &plan.agg_specs[si].osa
                                && let Some(fe) = &osa.frac
                            {
                                *frac = Some(fe.eval_unmetered(&srow, &env, meter)?);
                            }
                            // A hypothetical-set aggregate is finalized here (not via `Acc::finalize`)
                            // because it needs the spec's per-key sort specs: evaluate the hypothetical
                            // row's direct args per group (against the synthetic row, like a fraction),
                            // then count its rank among the buffered key tuples (aggregates.md §19).
                            let result = if let Acc::Hypothetical { kind, rows, .. } = &acc {
                                let hp = plan.agg_specs[si]
                                    .hypo
                                    .as_ref()
                                    .expect("a hypothetical plan carries its HypoParams");
                                let hyp = hp
                                    .args
                                    .iter()
                                    .map(|a| a.eval_unmetered(&srow, &env, meter))
                                    .collect::<Result<Vec<Value>>>()?;
                                finalize_hypothetical(*kind, rows, &hyp, &hp.sorts)?
                            } else if let Acc::Ordered { rows } = acc {
                                // An in-aggregate ORDER BY (aggregates.md §22): fold the buffered
                                // arguments in key order into the plan's own accumulator, charging the
                                // fold (its decimal_work / generated_row and its retention) as usual.
                                let spec = &plan.agg_specs[si];
                                let order =
                                    spec.order.as_ref().expect("an ordered acc has its order");
                                let mut inner =
                                    Acc::from_spec_unordered(spec, &self.session.time_zone);
                                for v in sort_agg_order_rows(rows, order) {
                                    meter.checkpoint()?;
                                    inner.fold_charged_in(v, meter, &mut charge, sess)?;
                                }
                                // A host ordered-set aggregate's direct arguments, evaluated per
                                // group against the synthetic row like a percentile fraction
                                // (unmetered).
                                if !spec.direct.is_empty() {
                                    inner.set_host_direct(eval_direct_args(
                                        &spec.direct,
                                        &srow,
                                        &env,
                                        meter,
                                    )?);
                                }
                                inner.finalize_in(Some(&mut *meter), sess)?
                            } else {
                                acc.finalize_metered_in(meter, sess)?
                            };
                            srow.push(result);
                        }
                        for positions in &plan.grouping_specs {
                            srow.push(Value::Int(grouping_value(positions, gset.mask)));
                        }
                        // The finalized group's operator state gives way to its row (memory.md §6.2).
                        meter.release_query(charge);
                        meter.admit_row(&srow)?;
                        group_rows.push(srow);
                    }
                }
                // Aggregation consumed the post-WHERE rows (memory.md §5.3).
                drop(rows);
                meter.release_query(input_charge);
                // HAVING: filter the grouped rows (after aggregation, before ORDER BY). The
                // predicate is evaluated against each group's synthetic row (charging its
                // operator_evals per group); only a TRUE result keeps the group. A dropped group
                // then charges no row_produced (spec/design/aggregates.md §8).
                if let Some(h) = &plan.having {
                    let mut kept: Vec<Vec<Value>> = Vec::with_capacity(group_rows.len());
                    for srow in group_rows {
                        meter.poll()?;
                        if h.eval_filter(&srow, &env, meter)? {
                            kept.push(srow);
                        } else {
                            meter.release_row(&srow);
                        }
                    }
                    group_rows = kept;
                }
                self.record_actual_parent(plan, "Aggregate", meter.accrued, group_rows.len());
                // WINDOW stage over the grouped rows (spec/design/window.md §2): runs AFTER GROUP
                // BY/HAVING and BEFORE the query ORDER BY. It appends each window result to the grouped
                // row [group_keys…, agg_results…], so the projection reads window result `w` at slot
                // group_keys.len()+agg_specs.len()+w (the rebased slot — §5.1). The group-key slots the
                // ORDER BY below sorts on are unchanged (they precede the appended results).
                if plan.has_window {
                    apply_window_stage(
                        &mut group_rows,
                        &plan.window_specs,
                        &plan.window_keys,
                        &env,
                        meter,
                    )?;
                    self.record_actual_parent(plan, "Window", meter.accrued, group_rows.len());
                }
                // ORDER BY over the grouped output (a column/ordinal key is a synthetic group-key slot; an
                // expression key is materialized against the grouped row and appended — grammar.md §10).
                if !plan.order.is_empty() {
                    let before = meter.accrued;
                    crate::executor::charge_order_input(meter, plan, group_rows.len());
                    materialize_order_exprs(&mut group_rows, &plan.order_exprs, &env, meter)?;
                    let acct = meter.query.clone();
                    let r = sort_rows(&mut group_rows, &plan.order, &acct, meter);
                    meter.cost_first(r)?;
                    if plan.distinct {
                        prior_sort = Some(meter.accrued - before);
                    } else {
                        self.record_actual_parent(plan, "Sort", meter.accrued, group_rows.len());
                    }
                    if plan.distinct_on > 0 {
                        // DISTINCT ON over the sorted group rows (grammar.md §11.1).
                        group_rows =
                            dedup_sorted_runs(group_rows, &plan.order[..plan.distinct_on], |row| {
                                meter.release_row(row)
                            });
                        self.record_actual_parent(
                            plan,
                            "Distinct",
                            meter.accrued,
                            group_rows.len(),
                        );
                    }
                }
                if plan.distinct {
                    // SELECT DISTINCT: project EVERY grouped row (charging its projection operator_evals,
                    // the §3 asymmetry — like the non-aggregate DISTINCT path below), dedup by equality
                    // keeping the first occurrence in the (already ORDER-BY-sorted) order, then apply
                    // LIMIT/OFFSET. `seen` is membership-only; output order comes from the deterministic
                    // group iteration / sort, never set iteration (no hashmap-order leak — CLAUDE.md §8/§10).
                    let distinct_rows =
                        self.distinct_project(plan, group_rows, None, &env, meter)?;
                    self.record_distinct(plan, meter, distinct_rows.len(), prior_sort);
                    // The dedup already projected every grouped row (the §3 asymmetry, charged above), so
                    // emission is Identity — window + charge row_produced, deferred to the drive (streaming.md §4).
                    let (start, end) = window_bounds(distinct_rows.len());
                    Emitter::Buffer {
                        rows: distinct_rows,
                        start,
                        end,
                        mode: EmitMode::Identity,
                    }
                } else {
                    // Window then project on emission; only an emitted row charges row_produced +
                    // projection cost. Deferred to the drive (streaming.md §4).
                    let (start, end) = window_bounds(group_rows.len());
                    Emitter::Buffer {
                        rows: group_rows,
                        start,
                        end,
                        mode: EmitMode::Project,
                    }
                }
            } else if plan.distinct {
                // Project every filtered row (charging projection cost per row, the §3
                // asymmetry), keeping first occurrences. `seen` is membership-only: the
                // output order comes from the deterministic source iteration, never from set
                // iteration (no hashmap-order leak — CLAUDE.md §8/§10). The set indexes the kept
                // rows in place, and each input row is freed once projected; the input's charge is
                // still returned only after the pass (memory.md §5.3).
                let mut distinct_rows =
                    self.distinct_project(plan, rows, Some(&mem_mask), &env, meter)?;
                self.record_distinct(plan, meter, distinct_rows.len(), prior_sort);
                if let Some(order) = distinct_order {
                    let acct = meter.query.clone();
                    crate::executor::charge_order_input(meter, plan, distinct_rows.len());
                    let sorted = sort_rows(&mut distinct_rows, &order, &acct, meter);
                    meter.cost_first(sorted)?;
                    self.record_actual_parent(plan, "Sort", meter.accrued, distinct_rows.len());
                }
                // LIMIT / OFFSET applies to the DISTINCT rows; only the emitted rows charge row_produced
                // (spec/design/cost.md §3). The rows were already projected for their dedup key (the §3
                // asymmetry, charged above), so emission is Identity — deferred to the drive (streaming.md §4).
                let (start, end) = window_bounds(distinct_rows.len());
                Emitter::Buffer {
                    rows: distinct_rows,
                    start,
                    end,
                    mode: EmitMode::Identity,
                }
            } else {
                // Window the sorted rows BEFORE projection, so rows skipped by OFFSET or excluded by LIMIT
                // accrue no row_produced/projection cost (they were still scanned + filtered above).
                // Producing a row, and each projection-list evaluation, accrue cost on emission — deferred
                // to the drive (streaming.md §4). (ORDER BY's sort comparisons are not metered — cost.md §3.)
                let (start, end) = window_bounds(rows.len());
                Emitter::Buffer {
                    rows,
                    start,
                    end,
                    mode: EmitMode::Project,
                }
            };
            Ok(emitter)
        })
    }

    /// Run an uncorrelated subquery on its first use and keep its result (grammar.md §26, cost.md §3
    /// "Subqueries"): its cost is charged to `m` here, once; every later use reads the result.
    pub(crate) fn force_init_plan(
        &self,
        slot: &std::sync::Arc<InitPlan>,
        params: &[Value],
        ctes: CteCtx,
        m: &mut Meter,
    ) -> Result<std::rc::Rc<InitResult>> {
        let (result, cost) = self.run_init_plan(slot, params, ctes)?;
        m.charge_nested(cost);
        Ok(result)
    }

    /// Run `slot`'s subquery unless it already ran, returning its result and the cost this call
    /// incurred (0 when it had already run).
    fn run_init_plan(
        &self,
        slot: &std::sync::Arc<InitPlan>,
        params: &[Value],
        ctes: CteCtx,
    ) -> Result<(std::rc::Rc<InitResult>, i64)> {
        if let Some(r) = slot.result.borrow().as_ref() {
            return Ok((std::rc::Rc::clone(r), 0));
        }
        let (rows, mut cost, flat) =
            if let Some((list, cost)) = self.integer_membership_values(slot, params, ctes)? {
                (Vec::new(), cost, Some(list))
            } else {
                let r = self.exec_hidden_query_plan(&slot.plan, &[], params, ctes)?;
                (r.rows, r.cost, None)
            };
        let values = |rows: Vec<Row>| -> Vec<Value> {
            flat.unwrap_or_else(|| {
                rows.into_iter()
                    .map(|row| subquery_row_value(row, slot.row_valued))
                    .collect()
            })
        };
        // A host implicit cast reconciling the body's column with the left operand converts each
        // value (host-types.md §5.2).
        let mut converted = |mut vals: Vec<Value>| -> Result<Vec<Value>> {
            // Conversions use a scratch meter. The caller imports the whole
            // initplan cost as already charged to this session.
            let extra = convert_membership_values(self, slot.elem_cast.as_ref(), &mut vals)?;
            if extra > 0 {
                self.session.new_meter().charge(extra);
                cost += extra;
            }
            Ok(vals)
        };
        let result = match slot.kind {
            SubqueryKind::Scalar => {
                if rows.len() > 1 {
                    return Err(EngineError::new(
                        SqlState::CardinalityViolation,
                        "more than one row returned by a subquery used as an expression",
                    ));
                }
                let value = values(rows).into_iter().next().unwrap_or(Value::Null);
                InitResult::Scalar(value_to_rexpr(&value))
            }
            SubqueryKind::Array => InitResult::Scalar(RExpr::ConstArray(Box::new(
                super::aggregate::array_subquery(&slot.plan, rows)?,
            ))),
            SubqueryKind::Exists => InitResult::Exists(!rows.is_empty() != slot.negated),
            SubqueryKind::In => {
                let list = converted(values(rows))?;
                if let Some(p) = &slot.points {
                    let _ = p.values.set(list.clone());
                }
                InitResult::List(list)
            }
            SubqueryKind::Quantified { .. } => {
                let elements = converted(values(rows))?;
                if let Some(p) = &slot.points {
                    let _ = p.values.set(elements.clone());
                }
                InitResult::Array(Value::Array(if elements.is_empty() {
                    ArrayVal::empty()
                } else {
                    ArrayVal {
                        dims: vec![elements.len()],
                        lbounds: vec![1],
                        elements,
                    }
                }))
            }
        };
        let result = std::rc::Rc::new(result);
        *slot.result.borrow_mut() = Some(std::rc::Rc::clone(&result));
        // An open lane attempt forgets this run if it is discarded (cost.md §6.1).
        ATTEMPT_INITS.with(|a| {
            if let Some(top) = a.borrow_mut().last_mut() {
                top.push(std::sync::Arc::clone(slot));
            }
        });
        Ok((result, cost))
    }

    /// Run, now, the uncorrelated subqueries a filter could take a key bound from (grammar.md §26):
    /// `col IN (SELECT …)` and `col = ANY (SELECT …)` over a bare column with point-capable values,
    /// reached from the filter root through AND / OR alone. A bound reads their values when its scan
    /// starts, and a mutation chooses its access path from them, so they run when the block is set up,
    /// in filter order; every other uncorrelated subquery waits for its first use.
    pub(crate) fn run_bound_capable_inits(
        &self,
        filter: &RExpr,
        bound: &[Value],
        ctes: CteCtx,
        cost: &mut i64,
    ) -> Result<()> {
        // An explicit stack, so a long AND / OR chain (an IN list's desugar) does not grow the
        // native stack (cost.md §7f); pushing the right side first keeps left-to-right order.
        if self.explain_mark_only.get() {
            return Ok(());
        }
        for slot in bound_capable_inits(filter) {
            *cost += self.run_init_plan(slot, bound, ctes)?.1;
        }
        Ok(())
    }

    /// Fold a derived-table, view, or CTE body (cost.md §3 "Subqueries"): its uncorrelated
    /// subqueries become shared slots exactly as anywhere else, but nothing runs now — the body's
    /// key-bound ones run when its block is set up (`run_block_bound_inits`), every other one on
    /// first use. Marking runs nothing (the `explain_mark_only` rule), so the pass needs no CTE
    /// context for the body.
    pub(crate) fn fold_uncorrelated_deferred(
        &self,
        plan: &mut QueryPlan,
        bound: &[Value],
        ctes: CteCtx,
        cost: &mut i64,
    ) -> Result<()> {
        let was = self.explain_mark_only.replace(true);
        let r = self.fold_uncorrelated_in_plan(plan, bound, ctes, cost);
        self.explain_mark_only.set(was);
        r
    }

    /// Fold every query CTE body of a `WITH` (and each recursive term) as a deferred
    /// body (`fold_uncorrelated_deferred`).
    pub(crate) fn fold_uncorrelated_in_bindings(
        &self,
        bindings: &mut [CteBinding],
        bound: &[Value],
    ) -> Result<()> {
        let mut ignored = 0i64;
        for b in bindings.iter_mut() {
            if let CteSource::Query(plan) = &mut b.source {
                self.fold_uncorrelated_deferred(plan, bound, CteCtx::empty(), &mut ignored)?;
            }
            if let Some(rt) = &mut b.recursive {
                self.fold_uncorrelated_deferred(
                    &mut rt.plan,
                    bound,
                    CteCtx::empty(),
                    &mut ignored,
                )?;
            }
        }
        Ok(())
    }

    /// Run a deferred body's key-bound uncorrelated subqueries as its block is set up — before its
    /// scans open, in `ON`-then-`WHERE` order (cost.md §3 "Subqueries"). Each runs once per
    /// statement; a later run of the body finds it done.
    pub(crate) fn run_block_bound_inits(
        &self,
        plan: &SelectPlan,
        params: &[Value],
        ctes: CteCtx,
        meter: &mut Meter,
    ) -> Result<()> {
        if !plan.deferred_bound_inits {
            return Ok(());
        }
        let filters = plan
            .joins
            .iter()
            .filter_map(|j| j.on.as_ref())
            .chain(plan.filter.get());
        for f in filters {
            let mut cost = 0i64;
            let r = self.run_bound_capable_inits(f, params, ctes, &mut cost);
            meter.charge_nested(cost);
            r?;
        }
        Ok(())
    }

    /// Mark a WHERE / ON filter's uncorrelated subqueries and run the bound-capable ones now.
    pub(crate) fn fold_uncorrelated_in_filter(
        &self,
        filter: &mut RExpr,
        bound: &[Value],
        ctes: CteCtx,
        cost: &mut i64,
    ) -> Result<()> {
        self.fold_uncorrelated_in_rexpr(filter, bound, ctes, cost)?;
        self.run_bound_capable_inits(filter, bound, ctes, cost)
    }

    // ---- Uncorrelated subquery folding (spec/design/grammar.md §26) ----------------------
    //
    // After the whole statement tree is planned + the parameters bound, this bottom-up pass
    // walks every `RExpr::Subquery` node in the plan tree: it first folds within the node's own
    // sub-plan, then — if the subquery references NO enclosing scope (a global constant, PG's
    // "initplan") — executes it ONCE and replaces it with a constant (scalar -> its value;
    // EXISTS -> a boolean; IN -> an `InValues` over the result column), accruing the subquery's
    // cost once (preserving the committed once-only cost — cost.md §3). A CORRELATED subquery is
    // left in place; the evaluator re-executes it per outer row. So after this pass the only
    // surviving `Subquery` nodes are correlated.

    pub(crate) fn fold_uncorrelated_in_plan(
        &self,
        plan: &mut QueryPlan,
        bound: &[Value],
        ctes: CteCtx,
        cost: &mut i64,
    ) -> Result<()> {
        let frame = self
            .explain_actual
            .borrow()
            .as_ref()
            .map(|profile| profile.frames.len() + 1)
            .unwrap_or(1);
        self.fold_uncorrelated_in_plan_at(plan, bound, ctes, cost, frame)
    }

    fn fold_uncorrelated_in_plan_at(
        &self,
        plan: &mut QueryPlan,
        bound: &[Value],
        ctes: CteCtx,
        cost: &mut i64,
        frame: usize,
    ) -> Result<()> {
        match plan {
            QueryPlan::Select(sp) => {
                self.fold_uncorrelated_in_select_at(sp, bound, ctes, cost, frame)
            }
            QueryPlan::SetOp(sop) => {
                self.fold_uncorrelated_in_plan_at(&mut sop.lhs, bound, ctes, cost, frame + 1)?;
                self.fold_uncorrelated_in_plan_at(&mut sop.rhs, bound, ctes, cost, frame + 1)
            }
            // A VALUES-body value may itself hold an (uncorrelated) scalar subquery to fold once
            // before the rows are produced (grammar.md §42; the §26 fold).
            QueryPlan::Values(vp) => {
                for row in &mut vp.rows {
                    for e in row {
                        self.fold_uncorrelated_in_rexpr(e, bound, ctes, cost)?;
                    }
                }
                Ok(())
            }
            // Defer key sources until the node's block opens in its own CTE context (cte.md §7).
            QueryPlan::With(wp) => {
                self.fold_uncorrelated_in_bindings(&mut wp.bindings, bound)?;
                self.fold_uncorrelated_deferred(&mut wp.body, bound, ctes, cost)
            }
        }
    }

    pub(crate) fn fold_uncorrelated_in_select(
        &self,
        sp: &mut SelectPlan,
        bound: &[Value],
        ctes: CteCtx,
        cost: &mut i64,
    ) -> Result<()> {
        let frame = self
            .explain_actual
            .borrow()
            .as_ref()
            .map(|profile| profile.frames.len() + 1)
            .unwrap_or(1);
        self.fold_uncorrelated_in_select_at(sp, bound, ctes, cost, frame)
    }

    fn fold_uncorrelated_in_select_at(
        &self,
        sp: &mut SelectPlan,
        bound: &[Value],
        ctes: CteCtx,
        cost: &mut i64,
        frame: usize,
    ) -> Result<()> {
        for j in &mut sp.joins {
            if let Some(on) = &mut j.on {
                self.fold_uncorrelated_in_filter(on, bound, ctes, cost)?;
            }
        }
        if let Some(f) = sp.filter.get_mut() {
            let before = *cost;
            self.fold_uncorrelated_in_filter(f, bound, ctes, cost)?;
            if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                profile.record_folded(frame, "Filter", *cost - before);
            }
        }
        if let Some(h) = &mut sp.having {
            self.fold_uncorrelated_in_rexpr(h, bound, ctes, cost)?;
        }
        // Every expression the query evaluates is visited, so an uncorrelated subquery anywhere in it
        // becomes a shared slot that runs at most once, on first use (cost.md "Subqueries"): a
        // GROUP BY / ORDER BY / window key, an aggregate's FILTER or direct argument, and a window
        // function's arguments included.
        for ge in &mut sp.group_exprs {
            self.fold_uncorrelated_in_rexpr(ge, bound, ctes, cost)?;
        }
        for s in &mut sp.agg_specs {
            if let Some(op) = &mut s.operand {
                self.fold_uncorrelated_in_rexpr(op, bound, ctes, cost)?;
            }
            if let Some(f) = &mut s.filter {
                self.fold_uncorrelated_in_rexpr(f, bound, ctes, cost)?;
            }
            if let Some(order) = &mut s.order {
                for k in &mut order.keys {
                    self.fold_uncorrelated_in_rexpr(k, bound, ctes, cost)?;
                }
            }
            if let Some(frac) = s.osa.as_mut().and_then(|o| o.frac.as_mut()) {
                self.fold_uncorrelated_in_rexpr(frac, bound, ctes, cost)?;
            }
            for e in &mut s.direct {
                self.fold_uncorrelated_in_rexpr(e, bound, ctes, cost)?;
            }
            if let Some(hypo) = &mut s.hypo {
                for e in hypo.args.iter_mut().chain(hypo.keys.iter_mut()) {
                    self.fold_uncorrelated_in_rexpr(e, bound, ctes, cost)?;
                }
            }
        }
        for wk in &mut sp.window_keys {
            self.fold_uncorrelated_in_rexpr(wk, bound, ctes, cost)?;
        }
        for w in &mut sp.window_specs {
            for a in &mut w.args {
                self.fold_uncorrelated_in_rexpr(a, bound, ctes, cost)?;
            }
            if let Some(f) = &mut w.filter {
                self.fold_uncorrelated_in_rexpr(f, bound, ctes, cost)?;
            }
        }
        for p in &mut sp.projections {
            self.fold_uncorrelated_in_rexpr(p, bound, ctes, cost)?;
        }
        for oe in &mut sp.order_exprs {
            self.fold_uncorrelated_in_rexpr(oe, bound, ctes, cost)?;
        }
        // A set-returning relation's arguments may themselves contain an (uncorrelated) subquery
        // to fold once before the generator runs (functions.md §10).
        for r in &mut sp.rels {
            if let Some(srf) = &mut r.srf {
                for a in &mut srf.args {
                    self.fold_uncorrelated_in_rexpr(a, bound, ctes, cost)?;
                }
            }
        }
        // A derived-table, view, LATERAL, or planned CTE-reference body folds too, as a deferred
        // body: its globally-uncorrelated subqueries run once per statement, not with each body row
        // (cost.md §3 "Subqueries").
        for r in &mut sp.rels {
            if let Some(body) = &mut r.derived {
                self.fold_uncorrelated_deferred(body, bound, ctes, cost)?;
            }
        }
        // In a deferred body nothing ran above; its key-bound subqueries run when the block is set
        // up.
        if self.explain_mark_only.get() {
            sp.deferred_bound_inits = sp
                .joins
                .iter()
                .filter_map(|j| j.on.as_ref())
                .chain(sp.filter.get())
                .any(|f| !bound_capable_inits(f).is_empty());
        }
        Ok(())
    }

    /// Fold this node if it is an uncorrelated `Subquery`, else recurse into its children.
    pub(crate) fn fold_uncorrelated_in_rexpr(
        &self,
        e: &mut RExpr,
        bound: &[Value],
        ctes: CteCtx,
        cost: &mut i64,
    ) -> Result<()> {
        if matches!(e, RExpr::Subquery { .. }) {
            // Bottom-up: fold within this subquery's own sub-plan (and its IN lhs) first, so a
            // globally-uncorrelated subquery nested inside it is already a constant before we run
            // it. Then leave it untouched if it is correlated (re-run per outer row at eval).
            if let RExpr::Subquery {
                plan,
                lhs,
                reads_nested_cte,
                ..
            } = e
            {
                if let Some(l) = lhs {
                    self.fold_uncorrelated_in_rexpr(l, bound, ctes, cost)?;
                }
                if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                    profile.suppress_folded();
                }
                let fold_result = self.fold_uncorrelated_in_plan(plan, bound, ctes, cost);
                if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
                    profile.unsuppress_folded();
                }
                fold_result?;
                // The enclosing row or a nested CTE may change on each run.
                if *reads_nested_cte || query_plan_references_outer(plan, 0) {
                    return Ok(());
                }
            }
            // Uncorrelated: move it into a shared slot that runs on first use (grammar.md §26). Take
            // ownership so the sub-plan moves without aliasing the node we are about to overwrite.
            let taken = std::mem::replace(e, RExpr::ConstNull);
            let RExpr::Subquery {
                plan,
                kind,
                lhs,
                negated,
                row_valued,
                points,
                attempt_safe,
                elem_cast,
                ..
            } = taken
            else {
                unreachable!("guarded by matches! above")
            };
            let slot = std::sync::Arc::new(InitPlan {
                plan,
                kind,
                negated,
                row_valued,
                points: points.clone(),
                attempt_safe,
                elem_cast,
                result: std::cell::RefCell::new(None),
            });
            *e = RExpr::InitPlan { slot, lhs };
            return Ok(());
        }
        match e {
            RExpr::Cast { inner, .. } | RExpr::ArrayCast { inner, .. } | RExpr::CompositeCast { inner, .. } | RExpr::RowFloat { inner, .. } | RExpr::DomainCoerce { inner, .. } | RExpr::AssignCoerce { inner, .. } | RExpr::HostTypmod { inner, .. } => {
                self.fold_uncorrelated_in_rexpr(inner, bound, ctes, cost)
            }
            RExpr::Neg { operand, .. } => {
                self.fold_uncorrelated_in_rexpr(operand, bound, ctes, cost)
            }
            RExpr::Not(x, _) => self.fold_uncorrelated_in_rexpr(x, bound, ctes, cost),
            RExpr::Casing { arg, .. } => self.fold_uncorrelated_in_rexpr(arg, bound, ctes, cost),
            RExpr::AtTimeZone { zone, value, .. } => {
                self.fold_uncorrelated_in_rexpr(zone, bound, ctes, cost)?;
                self.fold_uncorrelated_in_rexpr(value, bound, ctes, cost)
            }
            RExpr::DateTrunc {
            unit, value, zone, ..
        } => {
                self.fold_uncorrelated_in_rexpr(unit, bound, ctes, cost)?;
                self.fold_uncorrelated_in_rexpr(value, bound, ctes, cost)?;
                if let Some(z) = zone {
                    self.fold_uncorrelated_in_rexpr(z, bound, ctes, cost)?;
                }
                Ok(())
            }
            RExpr::Extract { value, .. } => {
                self.fold_uncorrelated_in_rexpr(value, bound, ctes, cost)
            }
            RExpr::DateConvert { inner, .. } => {
                self.fold_uncorrelated_in_rexpr(inner, bound, ctes, cost)
            }
            RExpr::Arith { lhs, rhs, .. }
            | RExpr::Compare { lhs, rhs, .. }
            | RExpr::Distinct { lhs, rhs, .. }
            | RExpr::Like { lhs, rhs, .. }
            | RExpr::Regex { lhs, rhs, .. } => {
                self.fold_uncorrelated_in_rexpr(lhs, bound, ctes, cost)?;
                self.fold_uncorrelated_in_rexpr(rhs, bound, ctes, cost)
            }
            RExpr::And(..) | RExpr::Or(..) => {
                // A left-deep AND / OR chain (an IN list's desugar, grammar.md §20) is folded
                // along its left spine iteratively, not by recursing into each lhs, so the stack
                // does not grow with the chain (cost.md §7f). The order is the recursive one's —
                // the deepest lhs, then each rhs from the deepest node up — so subqueries run,
                // and errors surface, in list order.
                // The chain is taken apart into its owned pieces (the borrow checker cannot
                // hold every level's rhs mutably while descending), folded, and put back together
                // in its original shape — on an error too, so the plan is intact either way.
                let is_and = matches!(e, RExpr::And(..));
                let mut rhss: Vec<RExpr> = Vec::new(); // the root's rhs first
                let mut node = std::mem::replace(e, RExpr::ConstNull);
                let mut leaf = loop {
                    match node {
                        RExpr::And(l, r, _) if is_and => {
                            rhss.push(*r);
                            node = *l;
                        }
                        RExpr::Or(l, r, _) if !is_and => {
                            rhss.push(*r);
                            node = *l;
                        }
                        other => break other,
                    }
                };
                let mut result = self.fold_uncorrelated_in_rexpr(&mut leaf, bound, ctes, cost);
                if result.is_ok() {
                    for r in rhss.iter_mut().rev() {
                        result = self.fold_uncorrelated_in_rexpr(r, bound, ctes, cost);
                        if result.is_err() {
                            break;
                        }
                    }
                }
                let mut chain = leaf;
                for r in rhss.into_iter().rev() {
                    chain = if is_and {
                        RExpr::And(Box::new(chain), Box::new(r), None)
                    } else {
                        RExpr::Or(Box::new(chain), Box::new(r), None)
                    };
                }
                *e = chain;
                result
            }
            // The chain's order: each operand in list order, stopping at the first error.
            RExpr::InList(operands) => {
                for operand in operands {
                    self.fold_uncorrelated_in_rexpr(operand, bound, ctes, cost)?;
                }
                Ok(())
            }
            RExpr::JsonGet { base, arg, .. }
            | RExpr::JsonHasKey { base, arg, .. }
            | RExpr::JsonDelete { base, arg, .. } => {
                self.fold_uncorrelated_in_rexpr(base, bound, ctes, cost)?;
                self.fold_uncorrelated_in_rexpr(arg, bound, ctes, cost)
            }
            RExpr::JsonContains { a, b } | RExpr::JsonConcat { a, b } => {
                self.fold_uncorrelated_in_rexpr(a, bound, ctes, cost)?;
                self.fold_uncorrelated_in_rexpr(b, bound, ctes, cost)
            }
            RExpr::IsNull { operand, .. }
            | RExpr::IsJson { operand, .. }
            | RExpr::IsBoolean { operand, .. }
            | RExpr::JsonCtor { operand, .. } => {
                self.fold_uncorrelated_in_rexpr(operand, bound, ctes, cost)
            }
            RExpr::Case { arms, els, .. } => {
                for (c, res) in arms {
                    self.fold_uncorrelated_in_rexpr(c, bound, ctes, cost)?;
                    self.fold_uncorrelated_in_rexpr(res, bound, ctes, cost)?;
                }
                self.fold_uncorrelated_in_rexpr(els, bound, ctes, cost)
            }
            RExpr::Coalesce { args, .. }
            | RExpr::GreatestLeast { args, .. }
            | RExpr::NullIf { args, .. }
            | RExpr::ScalarFunc { args, .. }
            | RExpr::EnumFunc { args, .. }
            | RExpr::HostFunc { args, .. }
            | RExpr::ArrayFunc { args, .. }
            | RExpr::RangeFunc { args, .. }
            | RExpr::RegexFunc { args, .. }
            | RExpr::RangeCtor { args, .. }
            | RExpr::RangeOp { args, .. }
            | RExpr::RangeSetOp { args, .. }
            | RExpr::Variadic { args, .. }
            | RExpr::JsonBuild { args, .. }
            | RExpr::JsonSetInsert { args, .. }
            | RExpr::JsonObjectFromArrays { args, .. }
            | RExpr::JsonImage { args, .. }
            | RExpr::JsonPathFn { args, .. } => {
                for a in args {
                    self.fold_uncorrelated_in_rexpr(a, bound, ctes, cost)?;
                }
                Ok(())
            }
            RExpr::JsonSqlFn {
                ctx,
                path,
                passing,
                on_empty_default,
                on_error_default,
                ..
            } => {
                self.fold_uncorrelated_in_rexpr(ctx, bound, ctes, cost)?;
                self.fold_uncorrelated_in_rexpr(path, bound, ctes, cost)?;
                for p in passing
                    .iter_mut()
                    .chain(on_empty_default.iter_mut().map(|d| &mut **d))
                    .chain(on_error_default.iter_mut().map(|d| &mut **d))
                {
                    self.fold_uncorrelated_in_rexpr(p, bound, ctes, cost)?;
                }
                Ok(())
            }
            RExpr::Row(fields) | RExpr::Array { elems: fields, .. } => {
                for f in fields {
                    self.fold_uncorrelated_in_rexpr(f, bound, ctes, cost)?;
                }
                Ok(())
            }
            RExpr::Field { base, .. } => self.fold_uncorrelated_in_rexpr(base, bound, ctes, cost),
            RExpr::Subscript {
                base, subscripts, ..
            } => {
                self.fold_uncorrelated_in_rexpr(base, bound, ctes, cost)?;
                for s in subscripts {
                    match s {
                        RSubscript::Index(i) => {
                            self.fold_uncorrelated_in_rexpr(i, bound, ctes, cost)?
                        }
                        RSubscript::Slice { lower, upper } => {
                            if let Some(l) = lower {
                                self.fold_uncorrelated_in_rexpr(l, bound, ctes, cost)?;
                            }
                            if let Some(u) = upper {
                                self.fold_uncorrelated_in_rexpr(u, bound, ctes, cost)?;
                            }
                        }
                    }
                }
                Ok(())
            }
            RExpr::InValues { lhs, .. } => self.fold_uncorrelated_in_rexpr(lhs, bound, ctes, cost),
            RExpr::Quantified { lhs, array, .. }
            | RExpr::WidthBucketArray {
                operand: lhs,
                thresholds: array,
                ..
            } => {
                self.fold_uncorrelated_in_rexpr(lhs, bound, ctes, cost)?;
                self.fold_uncorrelated_in_rexpr(array, bound, ctes, cost)
            }
            // Leaves and the (already-handled) Subquery: nothing to recurse into. An InitPlan was
            // marked by an earlier pass over the same plan; it keeps its slot.
            RExpr::Subquery { .. }
            | RExpr::InitPlan { .. }
            | RExpr::Column(_)
            | RExpr::OuterColumn { .. }
            | RExpr::Param(_)
            | RExpr::ConstInt(..)
            | RExpr::ConstBool(_)
            | RExpr::ConstText(_)
            | RExpr::ConstBpchar(_)
            | RExpr::ConstDecimal(_)
            | RExpr::ConstFloat32(_)
            | RExpr::ConstFloat64(_)
            | RExpr::ConstEnum(_)
            | RExpr::ConstHost(_)
            | RExpr::ConstJson(_)
            | RExpr::ConstJsonPath(_)
            | RExpr::ConstJsonb(_)
            | RExpr::ConstTimestamp(_)
            | RExpr::ConstTimestamptz(_)
            | RExpr::ConstTime(_)
            | RExpr::ConstDate(_)
            | RExpr::ConstInterval(_)
            | RExpr::ConstArray(_)
            | RExpr::ConstRange(_)
            // A DateClock leaf reads only the transaction clock/session zone — nothing to fold.
            | RExpr::DateClock { .. }
            | RExpr::ConstNull => Ok(()),
        }
    }

    /// The snapshot a foreign key's tables live in (spec/design/temp-tables.md §8): an FK never
    /// crosses databases, so both its child and parent are in the session-local temp domain
    /// (`temp`) or both in the main database. Explicit, so a same-named table of the other domain
    /// can never capture an FK lookup. It ignores a writable-CTE read pin: a foreign key is checked
    /// against the statement's end state, which includes an earlier sub-statement's writes
    /// (spec/design/writable-cte.md §2, PostgreSQL's end-of-statement RI triggers).
    pub(crate) fn fk_snap(&self, temp: bool) -> &Snapshot {
        if temp {
            self.temp_unpinned_snap()
        } else {
            self.main_unpinned_snap()
        }
    }

    /// The FK domain of a DML target (temp-tables.md §8): `Some(true)` for a session-local temp
    /// table, `Some(false)` for a main-database table, `None` for an attached database, whose
    /// tables have no foreign keys. An explicit `main`/`temp` qualifier survives a same-named
    /// table in the other domain; a bare name takes the temp-first resolution walk.
    pub(crate) fn fk_domain(&self, scope: Option<&str>, table: &str) -> Option<bool> {
        match scope.map(str::to_string).as_deref() {
            None => Some(self.is_temp_table(table)),
            Some("temp") => Some(true),
            Some("main") => Some(false),
            Some(_) => None,
        }
    }

    /// Whether the parent currently holds the key/prefix `probe` (committed + working state) — the
    /// child-side foreign-key existence test (spec/design/constraints.md §6.4). `parent_table` is
    /// the referenced table's name, in the FK's domain (`temp`). Unmetered, like the PK/UNIQUE
    /// probes (cost.md §3).
    pub(crate) fn fk_probe_hits(
        &self,
        probe: &FkProbe,
        parent_table: &str,
        temp: bool,
    ) -> Result<bool> {
        match probe {
            FkProbe::Pk(key) => Ok(self.fk_snap(temp).store(parent_table).get(key)?.is_some()),
            FkProbe::Unique { index, prefix } => Ok(!self
                .fk_snap(temp)
                .index_store(index)
                .range_entries(&unique_probe_bound(prefix))?
                .is_empty()),
            FkProbe::Absent => Ok(false),
        }
    }

    /// Whether any row of `child_table` references the parent tuple via `fk` — the reverse of the
    /// child-side probe (spec/design/constraints.md §6.5). `values` is the parent tuple in FK slot
    /// order (`values[i]` pairs `fk.columns[i]` ⇄ `fk.ref_columns[i]`), every member non-NULL;
    /// `target` is the same tuple in the parent's stored-key byte space ([`fk_probe`]). A usable
    /// child PK/index is probed for the prefix; otherwise the child is scanned in storage-key order
    /// (MATCH SIMPLE: a child row with any NULL FK column references nothing). Metered and guarded
    /// before the work it pays for (constraints.md §6.11, cost.md §3 "Foreign-key reverse match").
    /// `temp` is the FK's domain ([`fk_snap`](Engine::fk_snap)).
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn fk_child_references(
        &self,
        child_table: &str,
        fk: &ForeignKeyConstraint,
        parent: &Table,
        values: &[Value],
        target: &[u8],
        temp: bool,
        meter: &mut Meter,
    ) -> Result<bool> {
        let snap = self.fk_snap(temp);
        let child = snap
            .table(child_table)
            .ok_or_else(|| crate::error::EngineError::data_corrupted("foreign-key child exists"))?;
        let store = snap.store(child_table);
        if let Some(path) = fk_choose_reverse_path(snap, fk, child, parent) {
            let child_colls = self.column_collations(&child.columns);
            let Some(prefix) = fk_reverse_prefix(&path, fk, child, &child_colls, values)? else {
                return Ok(false);
            };
            let bound = unique_probe_bound(&prefix);
            let tree = match &path.index {
                Some(name) => snap.index_store(name),
                None => store,
            };
            meter.charge(COSTS.page_read * tree.overlap_node_count(&bound) as i64);
            meter.checkpoint()?;
            let mut found = false;
            tree.scan_range(&bound, &mut |_, _| {
                found = true;
                Ok(false)
            })?;
            return Ok(found);
        }
        let mut mask = vec![false; store.col_types().len()];
        for &column in &fk.columns {
            mask[column] = true;
        }
        let (pages, slabs) = store.scan_units(&mask)?;
        meter.charge_block(pages, slabs);
        meter.checkpoint()?;
        // `target` is in the parent's stored-key byte space, so the child probe encodes a collated
        // parent key column with the PARENT's collation (§2.12).
        let parent_colls = self.column_collations(&parent.columns);
        let mut found = false;
        store.scan_range(&KeyBound::unbounded(), &mut |_, row| {
            meter.charge(COSTS.storage_row_read);
            meter.checkpoint()?;
            // Persisted child rows may defer even inline values. Leave unrelated payloads deferred.
            let mut row = row.clone();
            store.resolve_columns(&mut row, &mask)?;
            if let Some(probe) = fk_probe(fk, parent, &parent_colls, &row, &fk.columns)?
                && probe.bytes() == target
            {
                found = true;
                return Ok(false);
            }
            Ok(true)
        })?;
        Ok(found)
    }

    /// Build a generated referential action's keyed target (constraints.md §6.6): de-duplicate
    /// `old` by parent-space probe bytes, pairing each kept tuple with its new tuple when `next` is
    /// given (ON UPDATE CASCADE). Every tuple is complete (non-NULL) — the callers drop MATCH
    /// SIMPLE-exempt parent rows. `temp` is the FK's domain, where the action's child lives.
    pub(crate) fn new_fk_keyed_target(
        &self,
        parent: &Table,
        fk: &ForeignKeyConstraint,
        old: &[Vec<Value>],
        next: Option<&[Vec<Value>]>,
        temp: bool,
    ) -> Result<FkKeyedTarget> {
        let mut t = FkKeyedTarget {
            temp,
            parent: parent.clone(),
            parent_colls: self.column_collations(&parent.columns),
            fk: fk.clone(),
            tuples: Vec::new(),
            next: next.map(|_| Vec::new()),
            keys: HashMap::with_capacity(old.len()),
        };
        for (i, tuple) in old.iter().enumerate() {
            // The tuple in FK slot order, viewed as a row whose ordinal i supplies
            // fk.ref_columns[i].
            let ordinals: Vec<usize> = (0..tuple.len()).collect();
            let Some(probe) = fk_probe(fk, parent, &t.parent_colls, tuple, &ordinals)? else {
                continue;
            };
            if t.keys.contains_key(probe.bytes()) {
                continue;
            }
            t.keys.insert(probe.bytes().to_vec(), t.tuples.len());
            t.tuples.push(tuple.clone());
            if let (Some(out), Some(next)) = (t.next.as_mut(), next) {
                out.push(next[i].clone());
            }
        }
        Ok(t)
    }

    /// Gather a keyed target's candidate child rows (constraints.md §6.6): one prefix probe per
    /// tuple through the §6.5 reverse path, de-duplicated and in storage-key order, or else the
    /// child's full scan. The batch's page/slab block is the sum of the probes' bounded-scan blocks
    /// (or the full-scan block); the caller charges it, then `storage_row_read` per entry, then
    /// applies [`FkKeyedTarget::match_row`] as the row filter.
    pub(crate) fn fk_keyed_scan(
        &self,
        t: &FkKeyedTarget,
        child_table: &str,
        mask: &[bool],
    ) -> Result<MutationScanBatch> {
        let snap = self.fk_snap(t.temp);
        let child = snap
            .table(child_table)
            .ok_or_else(|| crate::error::EngineError::data_corrupted("foreign-key child exists"))?;
        let store = snap.store(child_table);
        let Some(path) = fk_choose_reverse_path(snap, &t.fk, child, &t.parent) else {
            let (entries, pages, slabs) = store.scan_with_units(mask)?;
            return Ok(MutationScanBatch {
                entries,
                pages,
                slabs,
                fetches: 0,
            });
        };
        let mut suffix: Vec<KeySlot> = Vec::new();
        if let Some(name) = &path.index {
            let ix = child
                .indexes
                .iter()
                .find(|ix| ix.name == *name)
                .expect("the reverse-path index exists");
            for (i, key) in ix.keys.iter().enumerate().skip(path.cols.len()) {
                let c = key
                    .as_column()
                    .expect("a reverse-path tail key is a plain column");
                let col = &child.columns[c];
                // A fixed-width column: its key slot is its constant key width (a scalar's, or a
                // host class's — host-types.md §8).
                let w = col.ty.peel_width();
                debug_assert!(w > 0, "a reverse-path tail column is fixed-width");
                suffix.push(KeySlot::asc(KeySlotKind::Fixed(w)).with_order(ix.key_order(i)));
            }
        }
        let child_colls = self.column_collations(&child.columns);
        let mut out = MutationScanBatch {
            entries: Vec::new(),
            pages: 0,
            slabs: 0,
            fetches: 0,
        };
        let mut seen: HashSet<Vec<u8>> = HashSet::new();
        for tuple in &t.tuples {
            let Some(prefix) = fk_reverse_prefix(&path, &t.fk, child, &child_colls, tuple)? else {
                continue;
            };
            let bound = unique_probe_bound(&prefix);
            let (entries, pages, slabs, fetches) = match &path.index {
                None => {
                    let (entries, pages, slabs) = store.range_scan_with_units(&bound, mask)?;
                    (entries, pages, slabs, 0)
                }
                Some(name) => {
                    // Both stores come from the FK's own domain snapshot: a same-named table
                    // of the other domain must not capture the lookups (§6.6).
                    let (entries, (pages, slabs, fetches)) = index_store_bound_entries(
                        snap.index_store(name),
                        store,
                        &suffix,
                        &bound,
                        prefix.len(),
                        mask,
                    )?;
                    (entries, pages, slabs, fetches)
                }
            };
            out.pages += pages;
            out.slabs += slabs;
            out.fetches += fetches;
            for (key, row) in entries {
                if seen.insert(key.clone()) {
                    out.entries.push((key, row));
                }
            }
        }
        out.entries.sort_by(|a, b| a.0.cmp(&b.0));
        Ok(out)
    }

    /// Every (child table name, FK) pair in the parent's domain snapshot (`temp`) whose FK
    /// references `parent_name` (exact name), including a self-reference — the inbound FKs a
    /// parent DELETE/UPDATE must not strand (spec/design/constraints.md §6.5). Sorted by (child
    /// table name, FK name) for a deterministic report order; cloned so the caller can probe
    /// stores without a snapshot borrow.
    pub(crate) fn fk_referencers(
        &self,
        parent_name: &str,
        temp: bool,
    ) -> Vec<(String, ForeignKeyConstraint)> {
        let snap = self.fk_snap(temp);
        let key = parent_name.to_string();
        let mut out: Vec<(String, ForeignKeyConstraint)> = Vec::new();
        let mut tkeys: Vec<&String> = snap.tables.keys().collect();
        tkeys.sort();
        for tk in tkeys {
            let t = &snap.tables[tk];
            for fk in &t.foreign_keys {
                if fk.ref_table == key {
                    out.push((t.name.clone(), fk.clone()));
                }
            }
        }
        out
    }

    /// Find the table owning the named index in the visible snapshot (exact name).
    pub(crate) fn find_index(&self, name: &str) -> Option<(&str, &IndexDef)> {
        self.read_snap().find_index(name)
    }

    /// Whether `name` is taken in the shared relation namespace (a table OR an index —
    /// spec/design/indexes.md §2), by exact name.
    pub(crate) fn relation_exists(&self, name: &str) -> bool {
        // `self.table` already covers session-local temp tables (the resolution walk); the temp
        // snapshot's index names join the namespace too, so a name colliding with a temp table's
        // UNIQUE index is also 42P07 (preclude-overlaps — spec/design/temp-tables.md §3).
        self.table(name).is_some()
            || self.find_index(name).is_some()
            || self.temp_read_snap().find_index(name).is_some()
            || self.sequence(name).is_some()
            || self.read_snap().view(name).is_some()
            || self.temp_read_snap().view(name).is_some()
    }

    /// Choose the auto-generated name for a `serial` column's OWNED sequence (sequences.md §12),
    /// matching PostgreSQL's `ChooseRelationName(table, column, "seq")`: `<table>_<column>_seq`,
    /// truncated to fit 63 bytes (grammar.md §3.1), with the smallest integer suffix `seq1`,
    /// `seq2`, … until the name is free in the relation namespace — not taken by an existing
    /// relation, not equal to the table being created, not already chosen by an earlier `serial`
    /// column of the same statement (`pending`), and not held by a caller-known pending relation.
    /// Identifier-derived, so deterministic.
    /// Validate an explicit identity `SEQUENCE NAME` (sequences.md §13.1): the `jed_` reservation
    /// (42939), then the relation namespace as `choose_serial_seq_name` sees it — an existing
    /// relation, the owning table, a pending owned sequence, or a caller-reserved name is 42P07.
    pub(crate) fn check_identity_sequence_name(
        &self,
        table: &str,
        name: &str,
        pending: &[SequenceDef],
        reserved: &[String],
    ) -> Result<()> {
        crate::executor::check_reserved_name("sequence", name)?;
        if self.relation_exists(name)
            || name == table
            || pending.iter().any(|s| s.name == name)
            || reserved.iter().any(|r| r == name)
        {
            return Err(EngineError::new(
                SqlState::DuplicateTable,
                format!("relation already exists: {name}"),
            ));
        }
        Ok(())
    }

    pub(crate) fn choose_serial_seq_name(
        &self,
        table: &str,
        column: &str,
        pending: &[SequenceDef],
        reserved: &[String],
    ) -> String {
        choose_object_name(table, Some(column), "seq", |c| {
            self.relation_exists(c)
                || c == table
                || pending.iter().any(|s| s.name == c)
                || reserved.iter().any(|name| name == c)
        })
    }
}

/// A generated referential action's target (constraints.md §6.6): the batch's distinct, complete
/// old parent tuples (FK slot order), keyed by their parent-space probe bytes. For ON UPDATE
/// CASCADE, `next[i]` is `tuples[i]`'s new tuple; `None` for DELETE / SET NULL / SET DEFAULT.
pub(crate) struct FkKeyedTarget {
    /// The FK's domain: the child (and parent) are session-local temp tables (temp-tables.md §8).
    pub(crate) temp: bool,
    pub(crate) parent: Table,
    pub(crate) parent_colls: Vec<Option<std::sync::Arc<Collation>>>,
    pub(crate) fk: ForeignKeyConstraint,
    pub(crate) tuples: Vec<Vec<Value>>,
    pub(crate) next: Option<Vec<Vec<Value>>>,
    pub(crate) keys: HashMap<Vec<u8>, usize>,
}

impl FkKeyedTarget {
    /// Which batch tuple a child row's FK tuple equals, in the parent's key space. A row with any
    /// NULL FK column references nothing (MATCH SIMPLE). Unmetered set membership (§6.11).
    pub(crate) fn match_row(&self, row: &Row) -> Result<Option<usize>> {
        let Some(probe) = fk_probe(
            &self.fk,
            &self.parent,
            &self.parent_colls,
            row,
            &self.fk.columns,
        )?
        else {
            return Ok(None);
        };
        Ok(self.keys.get(probe.bytes()).copied())
    }
}

/// A filter's key-bound uncorrelated subqueries, in filter order: `col IN (SELECT …)` and
/// `col = ANY (SELECT …)` over a bare column with point-capable values, reached from the filter
/// root through AND / OR alone. An explicit stack, so a long AND / OR chain (an IN list's desugar)
/// does not grow the native stack (cost.md §7f); pushing the right side first keeps left-to-right
/// order.
fn bound_capable_inits(filter: &RExpr) -> Vec<&std::sync::Arc<InitPlan>> {
    let mut out = Vec::new();
    let mut stack: Vec<&RExpr> = vec![filter];
    while let Some(e) = stack.pop() {
        match e {
            RExpr::And(l, r, _) | RExpr::Or(l, r, _) => {
                stack.push(r);
                stack.push(l);
            }
            RExpr::InList(operands) => stack.extend(operands.iter().rev()),
            RExpr::InitPlan {
                slot,
                lhs: Some(lhs),
            } if bound_capable(slot) && matches!(**lhs, RExpr::Column(_)) => out.push(slot),
            _ => {}
        }
    }
    out
}

/// Whether an uncorrelated membership subquery's values can be a key's points (cost.md §3 "OR /
/// IN-list"): a non-negated, non-row-valued `IN` or `= ANY` with point-capable values.
fn bound_capable(slot: &InitPlan) -> bool {
    slot.points.is_some()
        && !slot.negated
        && !slot.row_valued
        && matches!(
            slot.kind,
            SubqueryKind::In
                | SubqueryKind::Quantified {
                    op: CmpOp::Eq,
                    all: false,
                    ..
                }
        )
}
