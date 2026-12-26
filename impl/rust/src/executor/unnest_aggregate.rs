//! A lateral integer-array source and a whole-input fold. No element
//! escapes the current decoded array, except through accumulator state.
use super::explain_exec::select_actual_rel_node;
use super::*;

impl Engine {
    pub(super) fn unnest_aggregate_column(&self, p: &SelectPlan) -> Option<usize> {
        let [r, u] = p.rels.as_slice() else {
            return None;
        };
        if !p.is_agg
            || p.joins.len() != 1
            || !matches!(p.joins[0].kind, JoinKind::Cross)
            || p.join_on(0).is_some()
            || p.filter.get().is_some()
            || p.has_window
            || p.distinct
            || p.distinct_on != 0
            || p.group_sets.len() != 1
            || !p.group_keys.is_empty()
            || !p.grouping_specs.is_empty()
            || p.agg_specs.is_empty()
            || optimize::physical_rel_ordinal(p, 0) != 0
            || r.cte.is_some()
            || r.derived.is_some()
            || r.srf.is_some()
            || r.lateral
            || !u.lateral
            || (0..2).any(|i| {
                p.pushed_filter(i).is_some()
                    || p.phys.rel_bounds[i].is_some()
                    || p.phys.rel_inl_bounds[i].is_some()
            })
        {
            return None;
        }
        let srf = u.srf.as_ref()?;
        if !matches!(srf.kind, SrfKind::Unnest) {
            return None;
        }
        let RExpr::OuterColumn { level: 1, index } = srf.args[0] else {
            return None;
        };
        let table = self.table_scoped(r.db.as_deref(), &r.table_name)?;
        let Type::Array(elem) = &table.columns.get(index)?.ty else {
            return None;
        };
        if !elem.is_integer() {
            return None;
        }
        for s in &p.agg_specs {
            if s.distinct || s.filter.is_some() || s.order.is_some() {
                return None;
            }
            match s.plan {
                AggPlan::CountStar => (),
                AggPlan::Count
                | AggPlan::Min
                | AggPlan::Max
                | AggPlan::SumInt
                | AggPlan::SumDecimal
                | AggPlan::Avg
                    if matches!(s.operand,Some(RExpr::Column(c)) if c==u.offset) =>
                {
                    ()
                }
                _ => return None,
            }
        }
        Some(index)
    }

    pub(super) fn aggregate_unnest(
        &self,
        p: &SelectPlan,
        col: usize,
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<Emitter> {
        let r = &p.rels[0];
        let store = self.store_scoped(r.db.as_deref(), &r.table_name);
        let bound = KeyBound::unbounded();
        let mask = &p.rel_masks[0];
        let start = m.accrued;
        let mut scan = store.node_count() as i64 * COSTS.page_read;
        m.charge(scan);
        let mut state = m.state_charge();
        if state.active() {
            state.reserve(m, crate::memsize::entry_bytes(&[]))?;
        }
        let mut accs: Vec<_> = p
            .agg_specs
            .iter()
            .map(|s| Acc::from_spec(s, &self.session.time_zone))
            .collect();
        let mut produced = 0i64;
        let (visited, _, result) = store.fold_scan_masked(&bound, &mut |n, i| {
            m.checkpoint()?;
            m.charge(COSTS.storage_row_read);
            // Charge overflow in the guarded walk, before resolving the array.
            let u = n.record_scan_units(i, store.shape(), store.cap(), mask);
            if u.pages != 0 || u.decompress != 0 {
                let work =
                    u.pages as i64 * COSTS.page_read + u.decompress as i64 * COSTS.value_decompress;
                scan += work;
                m.charge(work);
                m.guard()?;
            }
            let array = n.col_at_resolved(i, col)?;
            let elements = match &array {
                Value::Null => &[][..],
                Value::Array(a) => a.elements.as_slice(),
                _ => unreachable!(),
            };
            produced += elements.len() as i64;
            fold_element_batches(elements, &mut accs, m)
        });
        result?;
        self.observe_path("join/aggregate", produced, 0, -1);
        if let Some(profile) = self.explain_actual.borrow_mut().as_mut() {
            scan += visited as i64 * COSTS.storage_row_read;
            profile.observe_scan(0, visited, visited);
            profile.observe_scan_loops(1, produced, produced, visited as i64);
            profile.record_scan(select_actual_rel_node(r), scan, 0, p);
            profile.record_scan(
                select_actual_rel_node(&p.rels[1]),
                produced * COSTS.generated_row,
                1,
                p,
            );
            let through = start + scan + produced * (COSTS.generated_row + COSTS.nested_pair);
            profile
                .record_meter("Nested Loop".to_string(), through)
                .emitted(produced as usize);
        }
        let row = accs
            .into_iter()
            .map(|a| a.finalize(None))
            .collect::<Result<Row>>()?;
        state.release_all();
        m.admit_row(&row)?;
        self.order_aggregate_rows(p, vec![row], env, m)
    }
}

fn fold_element_batches(elements: &[Value], accs: &mut [Acc], m: &mut Meter) -> Result<()> {
    let per_element =
        COSTS.generated_row + COSTS.nested_pair + accs.len() as i64 * COSTS.aggregate_accumulate;
    for batch in elements.chunks(64) {
        m.checkpoint()?;
        m.charge(batch.len() as i64 * per_element);
        for v in batch {
            for a in &mut *accs {
                a.fold(v.clone(), m)?;
            }
        }
    }
    Ok(())
}
