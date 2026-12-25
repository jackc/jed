//! Host GiST distance ordering (gist.md §6.2). The plan keeps the opclass
//! callback; the bound function belongs to one execution and one probe.
use super::explain_exec::select_actual_rel_node;
use super::*;
use crate::costs::MEMORY_ENTRY;
use crate::gist::nearest::{Frontier, Ranked};
use crate::host_type::HostGistOrderPrepare;
use std::collections::BinaryHeap;

pub(crate) struct GistNearestPlan {
    pub(super) name: String,
    k: i64,
    probe: usize,
    slot: SigType,
    prepare: HostGistOrderPrepare,
}

impl Engine {
    pub(super) fn gist_nearest_plan(
        &self,
        plan: &SelectPlan,
        scope: &Scope<'_>,
    ) -> Option<GistNearestPlan> {
        let k = plan.phys.top_k?;
        let [rel] = scope.rels.as_slice() else {
            return None;
        };
        let first = plan.order.first()?;
        let table = rel.catalog_table();
        if k == 0
            || !rel.base
            || rel.is_attachment()
            || plan.where_contradiction()
            || plan.phys.rel_bounds[0].is_some()
            || plan.filter.get().is_some_and(|f| !pushdown_safe(f))
            || first.descending
            || first.nulls_first
            || first.col != plan.rels[0].col_count
            || (plan.order.len() > 1
                && order_satisfied_by_pk(table, rel.offset, &plan.order[1..], self) != Some(false))
        {
            return None;
        }
        let [
            RExpr::HostFunc {
                id,
                name,
                args,
                result: SigType::Scalar(ScalarType::Float64),
                op: Some(op),
                strict: true,
                def: None,
                ..
            },
        ] = plan.order_exprs.as_slice()
        else {
            return None;
        };
        // The authored call must be immutable even if its commutator supplies the bound.
        if args.len() != 2
            || self.session.env.functions().function(*id).volatility
                != crate::extension::Volatility::Immutable
        {
            return None;
        }
        for idx in &table.indexes {
            if idx.kind != IndexKind::Gist || idx.keys.len() != 1 || idx.predicate.is_some() {
                continue;
            }
            let Type::Host(h) = idx.keys[0].gist_type(&table.columns) else {
                continue;
            };
            if h.entry.as_ref().is_none_or(|e| e.unavailable.is_some()) {
                continue;
            }
            // Resolve in catalog column names, verifying the stored expression
            // dependencies and the exact named class before using its bounds.
            let Ok(resolved) = self.resolve_index(table, idx) else {
                continue;
            };
            let [crate::gist::GistOpclass::Host(g)] = resolved.gist_ops.as_slice() else {
                continue;
            };
            let key = match resolved.keys.into_iter().next()? {
                ResolvedKey::Column(c) => GistKey::Column(rel.offset + c),
                ResolvedKey::Expr(e, ..) => GistKey::Expr(std::rc::Rc::new(e), rel.offset),
            };
            let probe = if key.matches(&args[0]) {
                1
            } else if key.matches(&args[1]) {
                0
            } else {
                continue;
            };
            let q = &args[probe];
            if !(matches!(q, RExpr::OuterColumn { .. }) || rexpr_is_constant(q) && non_trapping(q))
            {
                continue;
            }
            if let Some(order) = g.ordering.iter().find(|o| {
                if probe == 1 {
                    o.symbol == name.as_ref() && o.func == *id
                } else {
                    op.commutator.as_ref() == Some(&o.symbol) && o.right == op.left
                }
            }) {
                return Some(GistNearestPlan {
                    name: resolved.name,
                    k,
                    probe,
                    slot: order.right.sig.clone(),
                    prepare: order.prepare.clone(),
                });
            }
        }
        None
    }

    pub(super) fn exec_gist_nearest(
        &self,
        plan: &SelectPlan,
        nearest: &GistNearestPlan,
        env: &EvalEnv,
        meter: &mut Meter,
    ) -> Result<Emitter> {
        let start = meter.accrued;
        let mut filter_work = 0;
        let rel = &plan.rels[0];
        let snap = self.relation_snap(rel.db.as_deref(), &rel.table_name);
        let store = snap.store(&rel.table_name);
        let mask = &plan.rel_masks[0];
        let exact = &plan.order_exprs[0];
        let RExpr::HostFunc { args, .. } = exact else {
            unreachable!("GiST ordering requires a host operator")
        };
        let probe = args[nearest.probe].eval_unmetered(&[], env, meter)?;
        let null_probe = matches!(probe, Value::Null);
        let (mut scanned, mut kept) = (0usize, 0usize);
        let mut passes = |row: &Row, meter: &mut Meter| -> Result<bool> {
            scanned += 1;
            let Some(f) = plan.filter.get() else {
                return Ok(true);
            };
            let before = meter.accrued;
            let keep = f.eval_filter(row, env, meter)?;
            kept += usize::from(keep);
            filter_work += meter.accrued - before;
            Ok(keep)
        };

        let mut winners = BinaryHeap::<Ranked<Row>>::new();
        let mut charge = meter.state_charge();
        let bytes = |w: &Ranked<Row>| {
            MEMORY_ENTRY + w.key.len() as i64 + crate::memsize::row_bytes_masked(&w.value, mask)
        };
        if !null_probe {
            let probe = crate::extension::coerce_sig_arg(&nearest.slot, probe);
            let lower = (nearest.prepare)(&probe);
            if let Some(tree) = snap.gist_tree(&nearest.name) {
                let mut frontier = Frontier::new(tree, lower, meter)?;
                loop {
                    let full = winners.len() as i64 == nearest.k;
                    let worst = full.then(|| winners.peek().unwrap().distance);
                    let Some(key) = frontier.next(worst, meter)? else {
                        break;
                    };
                    let (row, pages, slabs) = store.get_with_units_touched(&key, mask)?;
                    let mut row = row.ok_or_else(|| {
                        EngineError::data_corrupted("a GiST entry references a stored row")
                    })?;
                    meter.charge(
                        crate::cost::fetch_block_cost(pages, slabs, 1) + COSTS.storage_row_read,
                    );
                    store.resolve_columns(&mut row, mask)?;
                    if !passes(&row, meter)? {
                        continue;
                    }
                    let Value::Float64(distance) = exact.eval(&row, env, meter)? else {
                        continue; // A strict operator may also return NULL on non-NULL inputs.
                    };
                    let candidate = Ranked::row(distance, key, row);
                    if full {
                        if &candidate >= winners.peek().unwrap() {
                            continue;
                        }
                        let evicted = winners.pop().unwrap();
                        if charge.active() {
                            charge.release(bytes(&evicted));
                        }
                    }
                    if charge.active() {
                        charge.reserve(meter, bytes(&candidate))?;
                    }
                    winners.push(candidate);
                }
            }
        }

        let limit = plan.limit.unwrap();
        let mut skip = plan.offset.unwrap_or(0);
        let mut rows = Vec::new();
        for winner in winners.into_sorted_vec() {
            if charge.active() {
                charge.release(bytes(&winner));
            }
            if skip > 0 {
                skip -= 1;
                continue;
            }
            meter.admit_row_masked(&winner.value, mask)?;
            rows.push(winner.value);
        }

        // NULL index keys have no entry. A short window needs a single pass
        // merging those rows and NULL exact results in storage order.
        if (rows.len() as i64) < limit {
            let all = KeyBound::unbounded();
            let (pages, slabs) = store.overlap_scan_units(&all, mask)?;
            meter.charge_block(pages, slabs);
            store.scan_range(&all, &mut |_, row| {
                meter.checkpoint()?;
                meter.charge(COSTS.storage_row_read);
                let mut row = row.clone();
                store.resolve_columns(&mut row, mask)?;
                if !passes(&row, meter)?
                    || (!null_probe && !matches!(exact.eval(&row, env, meter)?, Value::Null))
                {
                    return Ok(true);
                }
                if skip > 0 {
                    skip -= 1;
                    return Ok(true);
                }
                meter.admit_row_masked(&row, mask)?;
                rows.push(row);
                Ok((rows.len() as i64) < limit)
            })?;
        }
        meter.checkpoint()?;
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            let total = meter.accrued - start;
            profile
                .record(select_actual_rel_node(rel), total - filter_work)
                .scan(scanned);
            if plan.filter.is_some() {
                profile
                    .record_parent("Filter".to_string(), total)
                    .rows(scanned, kept);
            }
        }
        Ok(Emitter::Buffer {
            start: 0,
            end: rows.len(),
            rows,
            mode: EmitMode::Project,
        })
    }
}
