//! Hash and indexed semi-joins and anti-joins for WHERE [NOT] EXISTS (planner.md §3.3.2–3).
//! Keep the resolved expression in place so outer references, masks, short
//! circuiting and Filter attribution are the same before and after selection.
use super::estimate_plan::{ceil_estimate_mul_div, required_estimate_input};
use super::*;
use crate::estimator::{PlanEstimate, Selectivity, estimate_rows, sat_add, sat_mul};
use crate::estimator_constants::{
    UNIT_HASH_BUILD, UNIT_HASH_PROBE, UNIT_INDEX_FETCH, UNIT_OPERATOR_EVAL, UNIT_PAGE_READ,
    UNIT_STORAGE_ROW_READ,
};
use crate::spill_buffer::StateMap;
use std::cell::RefCell;
use std::rc::Rc;

mod ordered;

const MAX_TERMS: usize = 64;

struct Key {
    inner: usize,
    outer: usize,
    ty: Type,
}

pub(super) struct ExistenceJoin {
    anti: bool,
    keys: Vec<Key>,
    residual: Option<RExpr>,
    work: PlanEstimate,
    method: Method,
}

enum Method {
    Hash {
        probe_work: i64,
        distinct: RefCell<Option<StateMap>>,
    },
    Index {
        only: bool,
    },
}

struct FirstMatch<'a> {
    target: Option<&'a TableStore>,
    probes: i64,
    hits: i64,
    selectivity: Selectivity,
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
        if rel.lateral || plan.where_contradiction() {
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
        let probes = if plan.limit.is_some() || plan.offset.is_some() {
            0 // No hash build ahead of a short outer scan.
        } else {
            estimate_selected_scan(plan.phys.rel_bounds[0].as_ref(), Some(filter), &outer, self)
                .rows
        };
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
        let ([rel] | [rel, _]) = inner.rels.as_slice() else {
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
        for term in terms {
            if let Some((i, o)) = correlation(term) {
                let ty = &scope.table.columns.get(i)?.ty;
                if !optimize::hash_join_key_pair(ty, &outer.table.columns.get(o)?.ty) {
                    return None;
                }
                keys.push(Key {
                    inner: i,
                    outer: o,
                    ty: ty.clone(),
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
        let only = inner.rels.len() == 1 && residual.is_none();
        let indexed = match keys.as_slice() {
            [key] => self.index_probe_work(inner, &scope, key, residual.as_ref(), only),
            _ => None,
        };
        if inner.rels.len() == 1 && probes >= 8 {
            let mut probe_work = 0;
            for key in &keys {
                let width = self.estimate_hash_width(inner, key.inner, &key.ty);
                probe_work = sat_add(probe_work, hash_join_work(width));
            }
            let mut build = estimate_selected_scan(None, None, &scope, self);
            build.add_unit(
                UNIT_OPERATOR_EVAL,
                sat_mul(build.rows, estimator_operator_nodes(residual.as_ref())),
            );
            // A structural default cannot distinguish an early match
            // from a late one. Retain the full build and ordinary scan
            // comparison unless the residual has statistical support.
            let support = self.existence_selectivity(residual.as_ref(), &scope);
            let passing = support
                .as_ref()
                .map_or(build.rows, |sel| estimate_rows(sel, build.rows));
            build.add_unit(UNIT_HASH_BUILD, sat_mul(passing, probe_work));
            let repeated = if let (Some(indexed), Some(_)) = (&indexed, support) {
                // Even an index-only miss pays for a search. Apply the
                // ranking floor only to the candidate used for comparison.
                let mut rank = indexed.repeated(probes);
                rank.units[UNIT_INDEX_FETCH] = rank.units[UNIT_INDEX_FETCH].max(probes);
                rank.cost()
            } else {
                sat_mul(probes, self.estimate_select_plan_cost(inner))
            };
            if hash_estimate(&build, probes, probe_work).cost() < repeated {
                return Some(ExistenceJoin {
                    anti,
                    keys,
                    residual,
                    work: build,
                    method: Method::Hash {
                        probe_work,
                        distinct: RefCell::new(None),
                    },
                });
            }
        }
        Some(ExistenceJoin {
            anti,
            keys,
            residual,
            work: indexed?,
            method: Method::Index { only },
        })
    }

    // Require direct statistics for each residual leaf. Estimate the
    // whole conjunction together to keep paired-range selectivity.
    fn existence_selectivity(
        &self,
        residual: Option<&RExpr>,
        scope: &ScopeRel,
    ) -> Option<Selectivity> {
        let Some(expr) = residual else {
            return Some(Selectivity::All);
        };
        if !matches!(expr, RExpr::And(..)) {
            return statistics_leaf_selectivity(expr, scope, self);
        }
        let mut terms = Vec::new();
        estimator_flatten_boolean(expr, true, &mut terms);
        for term in &terms {
            statistics_leaf_selectivity(term, scope, self)?;
        }
        Some(estimator_conjunction_selectivity_with_statistics(
            &terms, scope, self,
        ))
    }

    // Specialize only the selected path. The original bounds remain the
    // authority on index eligibility, key direction, and storage codecs.
    fn index_probe_work(
        &self,
        inner: &SelectPlan,
        scope: &ScopeRel,
        key: &Key,
        residual: Option<&RExpr>,
        only: bool,
    ) -> Option<PlanEstimate> {
        let bound = inner.phys.rel_bounds[0].as_ref()?;
        let ScanBound::Index(index) = bound else {
            return None;
        };
        let [eq] = index.eq_cols.as_slice() else {
            return None;
        };
        if index.range.is_some()
            || !matches!(eq.srcs.as_slice(), [BoundSrc::Outer { level: 1, index }] if *index == key.outer)
        {
            return None;
        }
        let snapshot = self.relation_snap(scope.db.as_deref(), &scope.table.name);
        let mut work = PlanEstimate::empty(0);
        work.add_unit(
            UNIT_PAGE_READ,
            snapshot.index_store(&index.name_key).height() as i64,
        );
        let entries = estimate_selected_scan(Some(bound), inner.filter.get(), scope, self).rows;
        if only {
            work.add_unit(UNIT_STORAGE_ROW_READ, entries.min(1));
            return Some(work);
        }

        // The bound already accounts for the correlation. Estimate which
        // entries reach the local filter, then price its first survivor
        // as a filtered LIMIT 1 over the entire candidate prefix.
        let FirstMatch {
            probes,
            hits,
            target,
            selectivity,
        } = self.first_match_population(inner, scope, residual, entries)?;
        let visited = required_estimate_input(&selectivity, 1, entries, hits);
        let hits = ceil_estimate_mul_div(hits, visited, entries);
        let driver = snapshot.store(&scope.table.name);
        work.add_unit(UNIT_PAGE_READ, sat_mul(visited, driver.height() as i64));
        work.add_unit(UNIT_INDEX_FETCH, visited);
        work.add_unit(UNIT_STORAGE_ROW_READ, sat_mul(visited, 2)); // entry and driver
        work.add_unit(
            UNIT_OPERATOR_EVAL,
            sat_mul(hits, estimator_operator_nodes(residual)),
        );
        if let Some(store) = target {
            let probes = ceil_estimate_mul_div(probes, visited, entries);
            work.add_unit(UNIT_PAGE_READ, sat_mul(probes, store.height() as i64));
            work.add_unit(
                UNIT_INDEX_FETCH,
                sat_mul(probes, store.descent_fetches() as i64),
            );
            work.add_unit(UNIT_STORAGE_ROW_READ, hits);
            work.add_unit(UNIT_OPERATOR_EVAL, hits); // ON
        }
        Some(work)
    }

    // Apply the same coverage and residual model to an average index prefix
    // and to the smallest observed prefix used for ordered key membership.
    fn first_match_population(
        &self,
        inner: &SelectPlan,
        scope: &ScopeRel,
        residual: Option<&RExpr>,
        entries: i64,
    ) -> Option<FirstMatch<'_>> {
        let (target, probes, hits) = if let [_, rel] = inner.rels.as_slice() {
            let (store, source) = self.existence_target(inner, scope, rel)?;
            let stats = current_column_population(scope, source, self);
            let probes = stats.as_ref().map_or(entries, |s| {
                ceil_estimate_mul_div(entries, s.nonnull_rows, s.rows)
            });
            let hits = match (store.count(), stats.and_then(|s| s.ndv)) {
                (Some(0), _) => 0,
                (Some(rows), Some(ndv)) if ndv > 0 => {
                    ceil_estimate_mul_div(probes, rows, ndv).min(probes)
                }
                _ => probes,
            };
            (Some(store), probes, hits)
        } else {
            (None, 0, entries)
        };
        Some(FirstMatch {
            target,
            probes,
            hits,
            selectivity: residual.map_or(Selectivity::All, |expr| {
                self.estimate_predicate_selectivity(inner, expr, None)
            }),
        })
    }

    // Require a single bare ON equality between the driver column used by
    // the point bound and the entire primary key of the second base table.
    fn existence_target(
        &self,
        inner: &SelectPlan,
        scope: &ScopeRel,
        target: &PlanRel,
    ) -> Option<(&TableStore, usize)> {
        if target.lateral || inner.phys.relation_order.first().is_some_and(|&i| i != 0) {
            return None;
        }
        let (pk, on) = target_probe(inner)?;
        let [eq] = pk.eq_cols.as_slice() else {
            return None;
        };
        let [BoundSrc::Sibling(left)] = eq.srcs.as_slice() else {
            return None;
        };
        if pk.member_count != 1 || pk.range.is_some() || !eq.ranges.is_empty() {
            return None;
        }
        let RExpr::Compare {
            op: CmpOp::Eq,
            lhs,
            rhs,
            ..
        } = on
        else {
            return None;
        };
        let (RExpr::Column(a), RExpr::Column(b)) = (lhs.as_ref(), rhs.as_ref()) else {
            return None;
        };
        let right = self.estimate_plan_rel_scope(target)?;
        let [member] = right.table.pk.as_slice() else {
            return None;
        };
        let dest = target.offset + member;
        let ty = &scope.table.columns.get(*left)?.ty;
        if !((*a == *left && *b == dest) || (*a == dest && *b == *left))
            || !optimize::hash_join_key_pair(ty, &right.table.columns[*member].ty)
        {
            return None;
        }
        Some((
            self.store_scoped(target.db.as_deref(), &target.table_name),
            *left,
        ))
    }
}

fn target_probe(inner: &SelectPlan) -> Option<(&PkBound, &RExpr)> {
    let [
        PlanJoin {
            kind: JoinKind::Inner,
            on: Some(on),
        },
    ] = inner.joins.as_slice()
    else {
        return None;
    };
    let ScanBound::Pk(pk) = inner.phys.rel_inl_bounds.get(1)?.as_ref()? else {
        return None;
    };
    Some((pk, on))
}

fn hash_estimate(build: &PlanEstimate, invocations: i64, probe_work: i64) -> PlanEstimate {
    let mut cost = build.clone();
    cost.add_unit(UNIT_HASH_PROBE, sat_mul(invocations, probe_work));
    cost
}

impl ExistenceJoin {
    pub(super) fn is_indexed(&self) -> bool {
        matches!(self.method, Method::Index { .. })
    }

    pub(super) fn explain(&self) -> &'static str {
        match (&self.method, self.anti) {
            (Method::Hash { .. }, false) => "; Hash Semi Join",
            (Method::Hash { .. }, true) => "; Hash Anti Join",
            (Method::Index { only: false }, false) => "; Index Semi Join",
            (Method::Index { only: false }, true) => "; Index Anti Join",
            (Method::Index { only: true }, false) => "; Index Only Semi Join",
            (Method::Index { only: true }, true) => "; Index Only Anti Join",
        }
    }

    pub(super) fn estimate(&self, invocations: i64) -> PlanEstimate {
        if invocations == 0 {
            return PlanEstimate::empty(0);
        }
        match self.method {
            Method::Hash { probe_work, .. } => hash_estimate(&self.work, invocations, probe_work),
            Method::Index { .. } => self.work.repeated(invocations),
        }
    }

    // DISTINCT uses the exact SQL values, so it needs neither a framed
    // copy of a key nor a recheck on a hit. Charge the ordinary hash key
    // widths, including every component after a NULL (cost.md §3).
    fn access<'a>(
        &self,
        set: &mut StateMap,
        read: impl Fn(usize) -> &'a Value,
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
            let value = read(if build { k.inner } else { k.outer });
            present &= !matches!(value, Value::Null);
            m.charge(unit * hash_join_component_work(&k.ty, value)?);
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
        if self.residual.is_none()
            && let [key] = self.keys.as_slice()
        {
            let mut rows = 0;
            let (_, _, scanned) = store.fold_scan_masked(&bound, &mut |leaf, slot| {
                m.checkpoint()?;
                m.charge(COSTS.storage_row_read);
                rows += 1;
                let value = leaf.col_at_resolved(slot, key.inner)?;
                self.access(&mut set, |_| &value, true, m)?;
                Ok(())
            });
            env.exec.observe_path("scan/column", rows, 0, -1);
            scanned?;
            return Ok(set);
        }
        let local = EvalEnv {
            host_batch: None,
            outer: &[],
            ..*env
        };
        // The set copies each distinct key. Reuse one row for the residual and
        // key slots, without reconstructing storage keys or untouched columns.
        let touched: Vec<_> = (0..mask.len()).filter(|&c| mask[c]).collect();
        let mut row = vec![Value::Null; mask.len()];
        let (_, _, scanned) = store.fold_scan_masked(&bound, &mut |leaf, slot| {
            m.checkpoint()?;
            m.charge(COSTS.storage_row_read);
            for &c in &touched {
                row[c] = leaf.col_at_resolved(slot, c)?;
            }
            if let Some(filter) = &self.residual
                && !filter.eval_filter(&row, &local, m)?
            {
                return Ok(());
            }
            self.access(&mut set, |i| &row[i], true, m)?;
            Ok(())
        });
        scanned?;
        Ok(set)
    }

    /// Bind a single stored column key. Residual and chained probes
    /// still need their full inner evaluator and first-match schedule.
    pub(super) fn column_source(&self, inner: &SelectPlan) -> Option<usize> {
        let [key] = self.keys.as_slice() else {
            return None;
        };
        let [rel] = inner.rels.as_slice() else {
            return None;
        };
        if self.residual.is_some()
            || inner.pushed_filter(0).is_some()
            || inner.phys.rel_inl_bounds[0].is_some()
            || rel.lateral
            || rel.srf.is_some()
            || rel.derived.is_some()
            || rel.cte.is_some()
            || matches!(self.method, Method::Index { only: false })
        {
            return None;
        }
        match &key.ty {
            Type::Scalar(t) if t.is_integer() || t.is_text() => {}
            Type::Host(h)
                if ((!self.is_indexed() && h.layout.is_int())
                    || h.layout.class() == crate::layout_gen::LayoutClass::Varbytes)
                    && !h.layout.custom_key()
                    && h.entry.is_some() => {}
            _ => return None,
        }
        if self.is_indexed() {
            let Some(ScanBound::Index(b)) = &inner.phys.rel_bounds[0] else {
                return None;
            };
            let [eq] = b.eq_cols.as_slice() else {
                return None;
            };
            if b.range.is_some()
                || b.endpoint.is_some()
                || !ColumnKey::supports(eq.col_type)
                || eq.host.is_some()
                || eq.coll.is_some()
                || !matches!(eq.srcs.as_slice(), [BoundSrc::Outer {level: 1, index}] if *index == key.outer)
            {
                return None;
            }
        }
        Some(key.outer)
    }

    pub(super) fn probe_column(
        &self,
        inner: &SelectPlan,
        x: ColumnKey<'_>,
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<bool> {
        match &self.method {
            Method::Hash { distinct, .. } => {
                let value = match (x, &self.keys[0].ty) {
                    (ColumnKey::Null, _) => Value::Null,
                    (ColumnKey::Word(v), Type::Host(h)) => {
                        crate::host_type::host_int_value_of(h.entry.as_ref().unwrap(), v)
                    }
                    (ColumnKey::Word(v), _) => Value::Int(v),
                    (ColumnKey::Body(bytes), Type::Host(h)) => {
                        crate::host_type::host_value_of(h.entry.as_ref().unwrap(), bytes.to_vec())
                    }
                    (ColumnKey::Body(bytes), _) => {
                        Value::Text(String::from_utf8(bytes.to_vec()).expect("validated text"))
                    }
                };
                self.probe_set(inner, distinct, |_| &value, env, m)
            }
            Method::Index { .. } => {
                let Some(ScanBound::Index(index)) = &inner.phys.rel_bounds[0] else {
                    unreachable!()
                };
                let Some(bound) = index.eq_cols[0].column_prefix(x) else {
                    return Ok(false);
                };
                let prefix = bound.lo.as_ref().unwrap().len();
                self.first_match(inner, (bound, prefix), true, env, m)
            }
        }
    }

    pub(super) fn probe(
        &self,
        inner: &SelectPlan,
        row: &[Value],
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<bool> {
        // As for an ordinary OuterColumn, permit the touched-column
        // backstop to resolve a value deferred by a buffering lane.
        let mut resolved;
        let row = if self
            .keys
            .iter()
            .any(|k| matches!(row[k.outer], Value::Unfetched(_)))
        {
            resolved = row.to_vec();
            for k in &self.keys {
                if let Value::Unfetched(u) = &resolved[k.outer] {
                    resolved[k.outer] = crate::format::resolve_unfetched_self(u)?;
                }
            }
            &resolved
        } else {
            row
        };
        match &self.method {
            Method::Index { only } => {
                let Some(ScanBound::Index(index)) = &inner.phys.rel_bounds[0] else {
                    unreachable!("indexed existence requires a secondary bound")
                };
                let Some(range) = build_index_bound(index, env.params, &[row], &[]) else {
                    return Ok(false);
                };
                self.first_match(inner, range, *only, env, m)
            }
            Method::Hash { distinct, .. } => self.probe_set(inner, distinct, |i| &row[i], env, m),
        }
    }

    fn probe_set<'a>(
        &self,
        inner: &SelectPlan,
        distinct: &RefCell<Option<StateMap>>,
        read: impl Fn(usize) -> &'a Value,
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<bool> {
        let mut distinct = distinct.borrow_mut();
        let set = match distinct.as_mut() {
            Some(set) => set,
            None => distinct.insert(self.build_set(inner, env, m)?),
        };
        self.access(set, read, false, m)
    }

    fn first_match(
        &self,
        inner: &SelectPlan,
        (bound, prefix): (KeyBound, usize),
        only: bool,
        env: &EvalEnv,
        m: &mut Meter,
    ) -> Result<bool> {
        let Some(ScanBound::Index(index)) = &inner.phys.rel_bounds[0] else {
            unreachable!("indexed existence requires a secondary bound")
        };
        let rel = &inner.rels[0];
        let snapshot = env.exec.relation_snap(rel.db.as_deref(), &rel.table_name);
        let tree = snapshot.index_store(&index.name_key);
        let driver = (!only).then(|| snapshot.store(&rel.table_name));
        let target = target_probe(inner).map(|(pk, on)| {
            let rel = &inner.rels[1];
            (
                pk,
                on,
                env.exec.store_scoped(rel.db.as_deref(), &rel.table_name),
            )
        });
        let local = EvalEnv {
            outer: &[],
            host_batch: None,
            ..*env
        };
        let mut found = false;
        m.charge_block(tree.height(), 0);
        tree.scan_range(&bound, &mut |entry, _| {
            m.checkpoint()?;
            m.charge(COSTS.storage_row_read);
            if let Some(driver) = driver {
                let key = index.gather_key(entry, prefix, driver.shape().key_len);
                let Some(mut row) = fetch_point(driver, key, &inner.rel_masks[0], 1, m)? else {
                    return Err(EngineError::data_corrupted(
                        "an index entry references a stored row",
                    ));
                };
                if let Some((pk, on, store)) = target {
                    let CompletePkPoint::Key(key) =
                        build_complete_pk_point(pk, env.params, &[], &row)
                    else {
                        return Ok(true);
                    };
                    let Some(right) =
                        fetch_point(store, &key, &inner.rel_masks[1], store.descent_fetches(), m)?
                    else {
                        return Ok(true);
                    };
                    row.extend(right);
                    if !on.eval_filter(&row, &local, m)? {
                        return Ok(true);
                    }
                }
                if let Some(filter) = &self.residual
                    && !filter.eval_filter(&row, &local, m)?
                {
                    return Ok(true);
                }
            }
            found = true;
            Ok(false)
        })?;
        Ok(found)
    }
}

fn fetch_point(
    store: &TableStore,
    key: &[u8],
    mask: &[bool],
    fetches: usize,
    m: &mut Meter,
) -> Result<Option<Row>> {
    let (mut row, pages, slabs) = store.get_with_units_touched(key, mask)?;
    m.charge_fetch_block(pages, slabs, fetches);
    if let Some(row) = &mut row {
        m.charge(COSTS.storage_row_read);
        if TableStore::needs_resolution(row, mask) {
            store.resolve_columns(row, mask)?;
        }
    }
    Ok(row)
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
            if let Method::Hash { distinct, .. } = &join.method {
                distinct.take();
            }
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
