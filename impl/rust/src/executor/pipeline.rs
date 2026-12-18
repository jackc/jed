//! Pull one inline SELECT into a window or aggregate (cost.md §3).
use super::explain_exec::{select_actual_rel_node, select_actual_root_node};
use super::*;

fn simple(plan: &SelectPlan) -> bool {
    plan.rels.len() == 1
        && plan.joins.is_empty()
        && !plan.has_window
        && !plan.distinct
        && plan.distinct_on == 0
        && plan.phys.nearest.is_none()
        && !plan.where_contradiction()
        && plan.filter.get().is_none_or(discard_safe)
        && (plan.is_agg || plan.projections.iter().all(discard_safe))
        && !calls_host_function(plan)
}

fn aggregate_eligible(plan: &SelectPlan, body: &SelectPlan) -> bool {
    plan.group_sets.len() == 1
        && plan.group_sets[0].key_cols == plan.group_keys
        && plan.group_sets[0].slot_src.len() == plan.group_keys.len()
        && plan.group_keys.iter().enumerate().all(|(i, &col)| {
            if plan.group_sets[0].slot_src[i] != Some(i) {
                return false;
            }
            if let Some(t) = body.column_types.get(col) {
                return group_lane_result(t);
            }
            let j = col - body.column_types.len();
            plan.group_expr_types.get(j).is_some_and(group_lane_result)
                && discard_safe(&plan.group_exprs[j])
        })
        && plan.grouping_specs.is_empty()
        && !plan.agg_specs.is_empty()
        && plan.agg_specs.iter().all(vectorized_spec_eligible)
}

// The plan remains with the caller. Only the scan position and the two windows
// survive a pull. No relation rows are retained.
#[derive(Default)]
pub(crate) struct Pipeline {
    scan: Option<crate::storage::StoreScan>,
    row: Row,
    input: Row,
    inner_skip: i64,
    inner_left: Option<i64>,
    skip: i64,
    left: i64,
    scan_cost: i64,
    filter_cost: i64,
    producer_cost: i64,
    consumer_filter: i64,
}

impl Pipeline {
    pub(crate) fn open(
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Option<Box<Self>>> {
        if plan.rels.len() != 1
            || (!plan.is_agg && (plan.limit.is_none() || !plan.order.is_empty()))
        {
            return Ok(None);
        }
        let rel = &plan.rels[0];
        let Some(QueryPlan::Select(body)) = rel.derived.as_deref() else {
            return Ok(None);
        };
        if rel.lateral
            || rel.cte.is_some_and(|i| {
                env.ctes.modes[i] != CteMode::Inline || env.ctes.bindings[i].refs.get() != 1
            })
            || (plan.is_agg && !aggregate_eligible(plan, body))
            || !simple(plan)
            || plan.pushed_filter(0).is_some()
            || body.is_agg
            || !simple(body)
            || !body.order.is_empty() && !body.phys.pk_ordered
            || !matches!(body.phys.rel_bounds[0], None | Some(ScanBound::Pk(_)))
        {
            return Ok(None);
        }
        let base = &body.rels[0];
        if base.srf.is_some() || base.derived.is_some() || base.cte.is_some() {
            return Ok(None);
        }
        let mut pipe = Box::new(Self {
            left: plan.limit.unwrap_or(0),
            skip: plan.offset.unwrap_or(0),
            inner_left: body.limit,
            inner_skip: body.offset.unwrap_or(0),
            ..Self::default()
        });
        if plan.is_agg || pipe.left > 0 {
            let start = meter.accrued;
            env.exec
                .run_block_bound_inits(body, env.params, env.ctes, meter)?;
            let outer = rel.cte.map_or(env.outer, |i| env.ctes.outers[i]);
            let bound = match &body.phys.rel_bounds[0] {
                Some(ScanBound::Pk(bp)) => build_key_bound(bp, env.params, outer, &[]),
                _ => Some(KeyBound::unbounded()),
            };
            if let Some(bound) = bound {
                let store = env.exec.store_scoped(base.db.as_deref(), &base.table_name);
                let (pages, slabs) = store.overlap_scan_units(&bound, &body.rel_masks[0])?;
                meter.charge_fetch_block(pages, slabs, store.point_fetches(&bound));
                pipe.scan = Some(store.store_scan(bound, body.phys.pk_reverse));
            }
            pipe.scan_cost = meter.accrued - start;
            pipe.producer_cost = pipe.scan_cost;
        }
        Ok(Some(pipe))
    }

    fn next_input(
        &mut self,
        plan: &SelectPlan,
        env: &EvalEnv,
        filter: Option<&FilterChain<'_>>,
        meter: &mut Meter,
    ) -> Result<bool> {
        let Some(scan) = &mut self.scan else {
            return Ok(false);
        };
        let rel = &plan.rels[0];
        let Some(QueryPlan::Select(body)) = rel.derived.as_deref() else {
            unreachable!()
        };
        let inner = EvalEnv {
            outer: rel.cte.map_or(env.outer, |i| env.ctes.outers[i]),
            ..*env
        };
        while self.inner_left != Some(0) {
            if !scan.next_row_into(&mut self.row)? {
                break;
            }
            let start = meter.accrued;
            meter.checkpoint()?;
            meter.charge(COSTS.storage_row_read);
            scan.resolve_columns(&mut self.row, &body.rel_masks[0])?;
            self.scan_cost += COSTS.storage_row_read;
            let pass = match body.filter.get() {
                Some(f) => f.eval_filter(&self.row, &inner, meter)?,
                None => true,
            };
            self.filter_cost += meter.accrued - start - COSTS.storage_row_read;
            if !pass || self.inner_skip > 0 {
                if pass {
                    self.inner_skip -= 1;
                }
                self.producer_cost += meter.accrued - start;
                continue;
            }
            if let Some(n) = &mut self.inner_left {
                *n -= 1;
            }
            project_into(body, &self.row, &inner, meter, &mut self.input)?;
            self.producer_cost += meter.accrued - start;
            if let Some(f) = filter {
                let before = meter.accrued;
                let keep = f.eval_filter(&self.input, env, meter)?;
                self.consumer_filter += meter.accrued - before;
                if !keep {
                    continue;
                }
            }
            return Ok(true);
        }
        Ok(false)
    }

    pub(crate) fn next(
        &mut self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Option<Row>> {
        let filter = plan.post_join_filter();
        while self.left > 0 && self.next_input(plan, env, filter.as_ref(), meter)? {
            if self.skip > 0 {
                self.skip -= 1;
                continue;
            }
            self.left -= 1;
            meter.checkpoint()?;
            let mut output = Vec::with_capacity(plan.projections.len());
            project_into(plan, &self.input, env, meter, &mut output)?;
            return Ok(Some(output));
        }
        Ok(None)
    }

    pub(crate) fn aggregate(
        &mut self,
        plan: &SelectPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Emitter> {
        if !plan.group_keys.is_empty() {
            let mut table = super::exec_scan::GroupTable::new(env.exec, plan, meter);
            let filter = plan.post_join_filter();
            let mut keys = Vec::with_capacity(plan.group_keys.len());
            while self.next_input(plan, env, filter.as_ref(), meter)? {
                meter.checkpoint()?;
                keys.clear();
                for &col in &plan.group_keys {
                    keys.push(if col < self.input.len() {
                        self.input[col].clone()
                    } else {
                        plan.group_exprs[col - self.input.len()].eval(&self.input, env, meter)?
                    });
                }
                table.fold(&mut keys, meter, |i, m| {
                    m.charge(COSTS.aggregate_accumulate);
                    match &plan.agg_specs[i].operand {
                        None => Ok(Value::Null),
                        Some(expr) => expr.eval(&self.input, env, m),
                    }
                })?;
            }
            if let Some(profile) = env.exec.explain_actual.borrow_mut().as_mut() {
                self.record(plan, profile);
            }
            return env.exec.emit_lane_groups(plan, table.finish()?, env, meter);
        }
        let mut charge = meter.state_charge();
        if charge.active() {
            charge.reserve(meter, crate::memsize::entry_bytes(&[]))?;
        }
        let mut accs: Vec<_> = plan
            .agg_specs
            .iter()
            .map(|s| Acc::from_spec(s, &env.exec.session.time_zone))
            .collect();
        let filter = plan.post_join_filter();
        while self.next_input(plan, env, filter.as_ref(), meter)? {
            meter.checkpoint()?;
            for (a, spec) in accs.iter_mut().zip(&plan.agg_specs) {
                meter.charge(COSTS.aggregate_accumulate);
                let v = match &spec.operand {
                    None => Value::Null,
                    Some(e) => e.eval(&self.input, env, meter)?,
                };
                a.fold(v, meter)?;
            }
        }
        if let Some(profile) = env.exec.explain_actual.borrow_mut().as_mut() {
            self.record(plan, profile);
        }
        let group = accs
            .into_iter()
            .map(|a| a.finalize(None))
            .collect::<Result<Row>>()?;
        charge.release_all();
        meter.admit_row(&group)?;
        env.exec.order_aggregate_rows(plan, vec![group], env, meter)
    }

    pub(crate) fn record(&self, plan: &SelectPlan, profile: &mut ActualCostProfile) {
        let rel = &plan.rels[0];
        let Some(QueryPlan::Select(body)) = rel.derived.as_deref() else {
            unreachable!()
        };
        profile.begin_frame();
        let root = select_actual_root_node(body);
        let scan = select_actual_rel_node(&body.rels[0]);
        if root != scan {
            profile.record(scan, self.scan_cost);
        }
        if body.filter.is_some() && root != "Filter" {
            profile.record_parent("Filter".into(), self.scan_cost + self.filter_cost);
        }
        profile.record_parent(root, self.producer_cost);
        profile.end_frame();
        profile.record(select_actual_rel_node(rel), self.producer_cost);
        if plan.post_join_filter().is_some() {
            profile.record_parent("Filter".into(), self.producer_cost + self.consumer_filter);
        }
    }
}

fn project_into(
    plan: &SelectPlan,
    row: &Row,
    env: &EvalEnv,
    meter: &mut Meter,
    out: &mut Row,
) -> Result<()> {
    meter.charge(COSTS.row_produced);
    out.clear();
    for p in &plan.projections {
        out.push(p.eval(row, env, meter)?);
    }
    Ok(())
}
