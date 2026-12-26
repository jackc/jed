//! Hash semi-joins and anti-joins for WHERE [NOT] EXISTS (planner.md §3.3.2).
//! Keep the resolved expression in place so outer references, masks, short
//! circuiting and Filter attribution are the same before and after selection.
use super::*;
use crate::estimator::{PlanEstimate, sat_add, sat_mul};
use crate::estimator_constants::{UNIT_HASH_BUILD, UNIT_HASH_PROBE, UNIT_OPERATOR_EVAL};
use crate::spill_buffer::StateMap;
use std::cell::RefCell;
use std::rc::Rc;

const MAX_TERMS: usize = 64;

struct Key {
    inner: usize,
    outer: usize,
    width: usize,
}

pub(super) struct ExistenceJoin {
    pub(super) anti: bool,
    keys: Vec<Key>,
    residual: Option<RExpr>,
    build: PlanEstimate,
    probe_work: i64,
    distinct: RefCell<Option<StateMap>>,
}

fn correlation(term: &RExpr) -> Option<(usize, usize)> {
    let RExpr::Compare {
        op: CmpOp::Eq,
        lhs,
        rhs,
        ..
    } = term
    else {
        return None;
    };
    match (lhs.as_ref(), rhs.as_ref()) {
        (RExpr::Column(i), RExpr::OuterColumn { level: 1, index: o })
        | (RExpr::OuterColumn { level: 1, index: o }, RExpr::Column(i)) => Some((*i, *o)),
        _ => None,
    }
}

impl Engine {
    pub(super) fn plan_existence_joins(&self, plan: &mut SelectPlan) {
        let [rel] = plan.rels.as_slice() else { return };
        if rel.lateral
            || plan.limit.is_some()
            || plan.offset.is_some()
            || plan.where_contradiction()
        {
            return;
        }
        let Some(filter) = plan.filter.get() else {
            return;
        };
        if !has_existence(filter) {
            return;
        }
        let Some(outer) = self.estimate_plan_rel_scope(rel) else {
            return;
        };
        let probes =
            estimate_selected_scan(plan.phys.rel_bounds[0].as_ref(), Some(filter), &outer, self)
                .rows;
        if probes < 8 {
            return;
        }
        let mut stack = vec![plan.filter.get_mut().unwrap()];
        while let Some(term) = stack.pop() {
            if let RExpr::And(l, r, _) = term {
                stack.push(r);
                stack.push(l);
                continue;
            }
            let (term, anti) = match term {
                RExpr::Not(child, _) => (child.as_mut(), true),
                _ => (term, false),
            };
            if let RExpr::Subquery {
                plan: sub,
                kind: SubqueryKind::Exists,
                ..
            } = term
                && let QueryPlan::Select(inner) = sub.as_mut()
                && let Some(join) = self.existence_join(&outer, inner, anti, probes)
            {
                let join = Rc::new(join);
                inner.phys.existence = Some(join.clone());
                plan.phys.existence_filters.push(join);
            }
        }
    }

    fn existence_join(
        &self,
        outer: &ScopeRel,
        inner: &SelectPlan,
        anti: bool,
        probes: i64,
    ) -> Option<ExistenceJoin> {
        let [rel] = inner.rels.as_slice() else {
            return None;
        };
        if rel.lateral
            || inner.where_contradiction()
            || inner.is_agg
            || inner.has_window
            || inner.having.is_some()
            || inner.distinct
            || inner.distinct_on != 0
            || !inner.order.is_empty()
            || inner.limit.is_some()
            || inner.offset.is_some()
            || inner.projections.iter().any(|e| {
                !matches!(e, RExpr::Column(_))
                    && (!estimator_literal(e) || matches!(e, RExpr::Param(_)))
            })
        {
            return None;
        }
        let scope = self.estimate_plan_rel_scope(rel)?;
        let mut terms = Vec::new();
        estimator_flatten_boolean(inner.filter.get()?, true, &mut terms);
        if terms.len() > MAX_TERMS {
            return None;
        }
        let mut keys = Vec::new();
        let mut residual = None;
        let mut probe_work = 0;
        for term in terms {
            if let Some((i, o)) = correlation(term) {
                let ty = &scope.table.columns.get(i)?.ty;
                if ty != &outer.table.columns.get(o)?.ty || !(ty.is_integer() || ty.is_text()) {
                    return None;
                }
                probe_work = sat_add(
                    probe_work,
                    hash_join_work(self.estimate_hash_width(inner, i, ty)),
                );
                keys.push(Key {
                    inner: i,
                    outer: o,
                    width: ty.peel_width(),
                });
            } else if pushdown_safe(term) {
                residual = Some(rewrite::and_conjunct(
                    residual,
                    rewrite::clone_pushdown_safe(term),
                ));
            } else {
                return None;
            }
        }
        if keys.is_empty() {
            return None;
        }
        let mut build = estimate_selected_scan(None, None, &scope, self);
        build.add_unit(
            UNIT_OPERATOR_EVAL,
            sat_mul(build.rows, estimator_operator_nodes(residual.as_ref())),
        );
        build.add_unit(UNIT_HASH_BUILD, sat_mul(build.rows, probe_work));
        let join = ExistenceJoin {
            anti,
            keys,
            residual,
            build,
            probe_work,
            distinct: RefCell::new(None),
        };
        let repeated = sat_mul(probes, self.estimate_select_plan_cost(inner));
        (join.estimate(probes).cost() < repeated).then_some(join)
    }
}

impl ExistenceJoin {
    pub(super) fn estimate(&self, invocations: i64) -> PlanEstimate {
        if invocations == 0 {
            return PlanEstimate::empty(0);
        }
        let mut cost = self.build.clone();
        cost.add_unit(UNIT_HASH_PROBE, sat_mul(invocations, self.probe_work));
        cost
    }

    // DISTINCT uses the exact SQL values, so it needs neither a framed
    // copy of a key nor a recheck on a hit. Charge the ordinary hash key
    // widths, including every component after a NULL (cost.md §3).
    fn access(
        &self,
        set: &mut StateMap,
        row: &[Value],
        build: bool,
        m: &mut Meter,
    ) -> Result<bool> {
        let mut key = [&Value::Null; MAX_TERMS];
        let mut present = true;
        let unit = if build {
            COSTS.hash_build
        } else {
            COSTS.hash_probe
        };
        for (slot, k) in key.iter_mut().zip(&self.keys) {
            m.checkpoint()?;
            let value = &row[if build { k.inner } else { k.outer }];
            let width = match value {
                Value::Null => {
                    present = false;
                    0
                }
                // A terminated text key adds two bytes and escapes each zero.
                Value::Text(s) => s.len() + 2 + s.as_bytes().iter().filter(|&&b| b == 0).count(),
                Value::Int(_) => k.width,
                _ => unreachable!("existence keys are signed integers or text"),
            };
            m.charge(unit * hash_join_work(width as i64));
            *slot = value;
        }
        let key = &key[..self.keys.len()];
        if !present {
            Ok(false)
        } else if build {
            m.cost_first(set.insert(key))
        } else {
            Ok(set.get(key)?.is_some())
        }
    }

    fn build_set(&self, inner: &SelectPlan, env: &EvalEnv, m: &mut Meter) -> Result<StateMap> {
        let rel = &inner.rels[0];
        let store = env.exec.store_scoped(rel.db.as_deref(), &rel.table_name);
        let mask = &inner.rel_masks[0];
        let mut set = StateMap::new(
            env.exec.session.work_mem,
            env.exec.spill.clone(),
            m.state_charge(),
        );
        let bound = KeyBound::unbounded();
        let (pages, slabs) = store.overlap_scan_units(&bound, mask)?;
        m.charge_fetch_block(pages, slabs, 0);
        let local = EvalEnv {
            host_batch: None,
            outer: &[],
            ..*env
        };
        store.scan_range(&bound, &mut |_key, row| {
            m.checkpoint()?;
            m.charge(COSTS.storage_row_read);
            let mut resolved;
            let row = if TableStore::needs_resolution(row, mask) {
                resolved = row.clone();
                store.resolve_columns(&mut resolved, mask)?;
                &resolved
            } else {
                row
            };
            if let Some(filter) = &self.residual
                && !filter.eval_filter(row, &local, m)?
            {
                return Ok(true);
            }
            self.access(&mut set, row, true, m)?;
            Ok(true)
        })?;
        Ok(set)
    }

    pub(super) fn probe(
        &self,
        inner: &SelectPlan,
        row: &[Value],
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<bool> {
        let mut distinct = self.distinct.borrow_mut();
        let set = match distinct.as_mut() {
            Some(set) => set,
            None => distinct.insert(self.build_set(inner, env, m)?),
        };
        // As for an ordinary OuterColumn, permit the touched-column
        // backstop to resolve a value deferred by a buffering lane.
        if self
            .keys
            .iter()
            .any(|k| matches!(row[k.outer], Value::Unfetched(_)))
        {
            let mut resolved = row.to_vec();
            for k in &self.keys {
                if let Value::Unfetched(u) = &resolved[k.outer] {
                    resolved[k.outer] = crate::format::resolve_unfetched_self(u)?;
                }
            }
            return self.access(set, &resolved, false, m);
        }
        self.access(set, row, false, m)
    }
}

// Check for a candidate before estimating the outer scan. Visit right
// operands first so a left-deep AND chain needs only one pending item.
fn has_existence(mut expr: &RExpr) -> bool {
    let mut pending = Vec::new();
    loop {
        if let RExpr::And(left, right, _) = expr {
            pending.push(left.as_ref());
            expr = right;
            continue;
        }
        if let RExpr::Not(child, _) = expr {
            expr = child;
        }
        if let RExpr::Subquery {
            kind: SubqueryKind::Exists,
            ..
        } = expr
        {
            return true;
        }
        let Some(next) = pending.pop() else {
            return false;
        };
        expr = next;
    }
}

impl SelectPlan {
    pub(super) fn release_existence_sets(&self) {
        for join in &self.phys.existence_filters {
            join.distinct.take();
        }
    }
}

// A nested SELECT can run many times within one statement. Release after
// its output is collected, also on error. Pull cursors release on close.
pub(super) struct ExecutionSets<'a>(pub(super) &'a SelectPlan);
impl Drop for ExecutionSets<'_> {
    fn drop(&mut self) {
        self.0.release_existence_sets();
    }
}
