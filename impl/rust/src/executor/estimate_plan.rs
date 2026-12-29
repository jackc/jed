//! P5 whole-plan estimate propagation. The traversal mirrors `explain_exec`'s pre-order renderer
//! and observes the physical plan after P6's single-relation pipeline selection.

use super::*;
use crate::costs::CHARACTER_BYTES_PER_BLOCK;
use crate::estimator::{EstimatedPlan, PlanEstimate, estimate_rows, sat_add, sat_mul, scale_ceil};
use crate::estimator_constants::*;

pub(crate) struct EstimateCteCtx {
    // Earlier bindings lack final modes during selection. Their rows live on PlanRel.
    base: usize,
    modes: Vec<CteMode>,
    bodies: Vec<EstimatedPlan>,
}

fn sum_expr_nodes<'a>(exprs: impl IntoIterator<Item = &'a RExpr>) -> i64 {
    exprs.into_iter().fold(0, |total, expr| {
        sat_add(total, estimator_operator_nodes(Some(expr)))
    })
}

fn estimate_pow(base: i64, exponent: usize) -> i64 {
    (0..exponent).fold(1, |total, _| sat_mul(total, base))
}

struct ConditionalGroups {
    groups: i64,
    passing: Option<i64>,
}

fn integer_comparison(expr: &RExpr) -> Option<(usize, CmpOp, i64)> {
    let RExpr::Compare {
        op,
        lhs,
        rhs,
        kreg: None,
        collation: None,
    } = expr
    else {
        return None;
    };
    match (&**lhs, &**rhs) {
        (RExpr::Column(slot), RExpr::ConstInt(n, _)) => Some((*slot, *op, *n)),
        _ => None,
    }
}

// HAVING references the finalized row. Match the aggregate's original
// input, not the grouped output slot, against the CASE guard.
fn same_sign_sum(sp: &SelectPlan, column: usize, sign: CmpOp) -> bool {
    let Some((slot, op, 0)) = sp.having.as_ref().and_then(integer_comparison) else {
        return false;
    };
    let Some(agg) = slot
        .checked_sub(sp.group_keys.len())
        .and_then(|i| sp.agg_specs.get(i))
    else {
        return false;
    };
    op == sign
        && matches!(op, CmpOp::Gt | CmpOp::Lt)
        && matches!(agg.plan, AggPlan::SumInt | AggPlan::SumDecimal)
        && !agg.distinct
        && agg.filter.is_none()
        && matches!(agg.operand, Some(RExpr::Column(c)) if c == column)
}

fn estimate_window_rows(mut rows: i64, limit: Option<i64>, offset: Option<i64>) -> i64 {
    rows = rows.clamp(0, MAX_ESTIMATE);
    if let Some(offset) = offset {
        rows = rows.saturating_sub(offset).max(0);
    }
    if let Some(limit) = limit {
        rows = rows.min(limit.max(0));
    }
    rows
}

pub(super) fn ceil_estimate_mul_div(a: i64, b: i64, d: i64) -> i64 {
    if a <= 0 || b <= 0 || d <= 0 {
        return 0;
    }
    (((a as i128) * (b as i128) + (d as i128) - 1) / (d as i128)).min(MAX_ESTIMATE as i128) as i64
}

/// Full-series counts for a repeated equality lookup (estimator.md §10.1).
/// A secondary scan pays per hit for either a table fetch or a covered decode.
struct ProbePopulation {
    reads: i64,
    delivered: i64,
    filter_nodes: i64,
    table_height: Option<i64>,
}

/// A long series pays a ranking floor in the units of its inner access.
fn price_probe_floor(root: &mut PlanEstimate, inner: &PlanEstimate, calls: i64) {
    let unit = if inner.units[UNIT_INDEX_COVER] > 0 {
        UNIT_INDEX_COVER
    } else {
        UNIT_INDEX_FETCH
    };
    root.add_unit(unit, (calls - inner.units[unit]).max(0));
}

/// Reprice a repeated input for the calls actually started. Keep seek work
/// per call, even for an equality that usually finds no row.
fn repeat_inner(
    inner: &mut EstimatedPlan,
    calls: i64,
    outer_rows: i64,
    probes: Option<ProbePopulation>,
) {
    let mut root = inner.root.repeated(calls);
    if let Some(probes) = probes {
        let prefix = |rows| {
            if calls == outer_rows {
                rows
            } else {
                ceil_estimate_mul_div(rows, calls, outer_rows)
            }
        };
        let reads = prefix(probes.reads);
        root.rows = prefix(probes.delivered);
        root.logical_rows = root.rows;
        root.units[UNIT_STORAGE_ROW_READ] = reads;
        root.units[UNIT_OPERATOR_EVAL] = sat_mul(probes.filter_nodes, reads);
        if inner.root.units[UNIT_INDEX_COVER] > 0 {
            root.units[UNIT_INDEX_COVER] = reads;
        } else if let Some(height) = probes.table_height {
            let per_call = &inner.root.units;
            let access_pages =
                per_call[UNIT_PAGE_READ] - sat_mul(per_call[UNIT_STORAGE_ROW_READ], height);
            root.units[UNIT_PAGE_READ] =
                sat_add(sat_mul(access_pages, calls), sat_mul(reads, height));
            root.units[UNIT_INDEX_FETCH] = reads;
        }
        // Only a base-table leaf is eligible.
        if let Some(scan) = inner.nodes.first_mut() {
            *scan = root.clone();
        }
    } else {
        for node in &mut inner.nodes {
            *node = node.repeated(calls);
        }
    }
    inner.root = root;
}

/// The rows a filtered streaming scan expects to read to deliver `target` survivors (estimator.md
/// §8.3). The survivors S are the filter applied once to the logical population and capped by the
/// scan's maximum rows N, exactly as the Filter node's rows are. Taken as placed at random in scan
/// order, the target-th survivor's expected position is target × (N + 1) / (S + 1), so the scan reads
/// min(N, ceil(target × (N + 1) / (S + 1))); fewer survivors than target read every row.
pub(super) fn required_estimate_input(
    selectivity: &crate::estimator::Selectivity,
    target: i64,
    maximum: i64,
    logical: i64,
) -> i64 {
    let target = target.clamp(0, MAX_ESTIMATE);
    let maximum = maximum.clamp(0, MAX_ESTIMATE);
    if target == 0 || maximum == 0 {
        return 0;
    }
    let survivors = estimate_rows(selectivity, logical).min(maximum);
    if survivors < target {
        return maximum;
    }
    maximum.min(ceil_estimate_mul_div(
        target,
        crate::estimator::sat_add(maximum, 1),
        crate::estimator::sat_add(survivors, 1),
    ))
}

fn merge_expression_owner(
    a: std::result::Result<Option<usize>, ()>,
    b: std::result::Result<Option<usize>, ()>,
) -> std::result::Result<Option<usize>, ()> {
    match (a, b) {
        (Ok(Some(a)), Ok(Some(b))) if a == b => Ok(Some(a)),
        (Ok(Some(a)), Ok(None)) | (Ok(None), Ok(Some(a))) => Ok(Some(a)),
        (Ok(None), Ok(None)) => Ok(None),
        _ => Err(()),
    }
}

/// The one relation a predicate's bare columns belong to (`Ok(None)`: none; `Err`: several).
pub(super) fn estimate_expression_owner(
    sp: &SelectPlan,
    expr: &RExpr,
) -> std::result::Result<Option<usize>, ()> {
    match expr {
        RExpr::Column(global) => Ok(sp
            .rels
            .iter()
            .position(|rel| *global >= rel.offset && *global < rel.offset + rel.col_count)),
        RExpr::Compare { lhs, rhs, .. }
        | RExpr::Like { lhs, rhs, .. }
        | RExpr::Distinct { lhs, rhs, .. }
        | RExpr::And(lhs, rhs, _)
        | RExpr::Or(lhs, rhs, _) => merge_expression_owner(
            estimate_expression_owner(sp, lhs),
            estimate_expression_owner(sp, rhs),
        ),
        RExpr::Not(child, _) | RExpr::IsNull { operand: child, .. } => {
            estimate_expression_owner(sp, child)
        }
        // The chain's owner: its operands merged left to right, as the nested pairs merge.
        RExpr::InList(operands) => operands
            .iter()
            .map(|o| estimate_expression_owner(sp, o))
            .reduce(merge_expression_owner)
            .expect("an InList has operands"),
        RExpr::InValues { lhs, .. } => estimate_expression_owner(sp, lhs),
        RExpr::ScalarFunc { .. } => {
            size_column(expr).map_or(Ok(None), |(arg, _)| estimate_expression_owner(sp, arg))
        }
        // The GIN-served shapes, which GIN term statistics price (statistics.md §6.1).
        RExpr::ArrayFunc { args, .. } if args.len() == 2 => merge_expression_owner(
            estimate_expression_owner(sp, &args[0]),
            estimate_expression_owner(sp, &args[1]),
        ),
        RExpr::Quantified { lhs, array, .. } => merge_expression_owner(
            estimate_expression_owner(sp, lhs),
            estimate_expression_owner(sp, array),
        ),
        RExpr::JsonContains { a, b } => merge_expression_owner(
            estimate_expression_owner(sp, a),
            estimate_expression_owner(sp, b),
        ),
        RExpr::JsonHasKey { base, arg, .. } => merge_expression_owner(
            estimate_expression_owner(sp, base),
            estimate_expression_owner(sp, arg),
        ),
        _ => Ok(None),
    }
}

/// Cap a streamed set-returning host call's estimate at the rows its LIMIT window pulls: its
/// generated rows and their declared cost.
fn cap_host_set_estimate(plan: &mut EstimatedPlan, sp: &SelectPlan, cap: i64) {
    if plan.nodes.is_empty() {
        return;
    }
    let cap = cap.clamp(0, MAX_ESTIMATE);
    let rows = plan.root.units[UNIT_GENERATED_ROW];
    if cap >= rows {
        return;
    }
    let delta = rows - cap;
    plan.root.rows = cap;
    plan.root.units[UNIT_GENERATED_ROW] = cap;
    let cost = match sp.rels[0].srf.as_ref().map(|s| &s.args[0]) {
        Some(RExpr::HostFunc { cost, .. }) => *cost,
        _ => 0,
    };
    let reduction = sat_mul(delta, cost).min(plan.root.units[UNIT_OPERATOR_EVAL]);
    plan.root.units[UNIT_OPERATOR_EVAL] -= reduction;
    plan.nodes[0] = plan.root.clone();
}

impl Engine {
    fn cap_streaming_scan_estimate(
        &self,
        plan: &mut EstimatedPlan,
        sp: &SelectPlan,
        requested: i64,
    ) {
        if sp.rels.len() != 1 || plan.nodes.is_empty() {
            return;
        }
        let old_rows = plan.root.units[UNIT_STORAGE_ROW_READ];
        let cap = requested.clamp(0, old_rows);
        if cap == old_rows {
            return;
        }
        let delta = old_rows - cap;
        plan.root.rows = cap;
        plan.root.units[UNIT_STORAGE_ROW_READ] = cap;
        let rel = &sp.rels[0];
        let store = self.store_scoped(rel.db.as_deref(), &rel.table_name);
        let height = store.height() as i64;
        let bound = sp.phys.rel_bounds[0].as_ref();
        let index_fetch = matches!(
            bound,
            Some(
                ScanBound::Index(_)
                    | ScanBound::Gin(_)
                    | ScanBound::Gist(_)
                    | ScanBound::IndexSet(_)
            )
        );
        if plan.root.units[UNIT_INDEX_COVER] > 0 {
            // The index page block was charged when the walk opened.
            plan.root.units[UNIT_INDEX_COVER] = cap;
        } else if index_fetch {
            let reduction = sat_mul(delta, height).min(plan.root.units[UNIT_PAGE_READ]);
            plan.root.units[UNIT_PAGE_READ] -= reduction;
            plan.root.units[UNIT_INDEX_FETCH] = plan.root.units[UNIT_INDEX_FETCH].min(cap);
        } else if let (Some(order), None) = (&sp.phys.index_order, bound) {
            let index = self
                .relation_snap(rel.db.as_deref(), &rel.table_name)
                .index_store(&order.name_key);
            let index_pages =
                estimator_clamp_pages(cap, index.node_count() as i64, index.height() as i64);
            plan.root.units[UNIT_PAGE_READ] = sat_add(index_pages, sat_mul(cap, height));
            plan.root.units[UNIT_INDEX_FETCH] = cap;
        } else {
            let pages = estimator_clamp_pages(cap, store.node_count() as i64, height);
            plan.root.units[UNIT_PAGE_READ] = plan.root.units[UNIT_PAGE_READ].min(pages);
            // A streaming PK interval set starts only the point intervals the prefix needs.
            if matches!(bound, Some(ScanBound::PkSet(_))) {
                plan.root.units[UNIT_INDEX_FETCH] = plan.root.units[UNIT_INDEX_FETCH].min(cap);
            }
        }
        plan.nodes[0] = plan.root.clone();
    }

    fn add_expression_subqueries(
        &self,
        dst: &mut PlanEstimate,
        expr: Option<&RExpr>,
        invocations: i64,
        ctx: Option<&EstimateCteCtx>,
    ) {
        let Some(expr) = expr else { return };
        if let RExpr::Subquery { plan, lhs, .. } = expr {
            self.add_expression_subqueries(dst, lhs.as_deref(), invocations, ctx);
            if let QueryPlan::Select(inner) = plan.as_ref()
                && let Some(join) = &inner.phys.existence
            {
                *dst = dst.add(&join.estimate(invocations));
                return;
            }
            let count = if query_plan_references_outer(plan, 0) {
                invocations
            } else {
                1
            };
            let extra = self.estimate_query_plan(plan, ctx).root.repeated(count);
            for (value, addend) in dst.units.iter_mut().zip(extra.units) {
                *value = sat_add(*value, addend);
            }
            return;
        }
        // A marked uncorrelated subquery still runs once in the statement, as an unmarked
        // uncorrelated one does: the estimate counts it once either way, so DML EXPLAIN and
        // execution, which plan after marking, show the same total as a plan made before it.
        if let RExpr::InitPlan { slot, lhs } = expr {
            self.add_expression_subqueries(dst, lhs.as_deref(), invocations, ctx);
            let extra = self.estimate_query_plan(&slot.plan, ctx).root.repeated(1);
            for (value, addend) in dst.units.iter_mut().zip(extra.units) {
                *value = sat_add(*value, addend);
            }
            return;
        }
        if let RExpr::And(..) | RExpr::Or(..) = expr {
            // A left-deep AND / OR chain (an IN list's desugar, grammar.md §20) is walked along
            // its left spine iteratively, not by recursing into each lhs, so the stack does not
            // grow with the chain (cost.md §7f); the order — the deepest lhs, then each rhs from
            // the deepest node up — is the recursive one's.
            let is_and = matches!(expr, RExpr::And(..));
            let mut rhss: Vec<&RExpr> = Vec::new();
            let mut node: &RExpr = expr;
            loop {
                match node {
                    RExpr::And(l, r, _) if is_and => {
                        rhss.push(r);
                        node = l;
                    }
                    RExpr::Or(l, r, _) if !is_and => {
                        rhss.push(r);
                        node = l;
                    }
                    _ => break,
                }
            }
            self.add_expression_subqueries(dst, Some(node), invocations, ctx);
            for r in rhss.into_iter().rev() {
                self.add_expression_subqueries(dst, Some(r), invocations, ctx);
            }
            return;
        }
        for child in estimator_expression_children(expr) {
            self.add_expression_subqueries(dst, Some(child), invocations, ctx);
        }
    }

    fn add_expression_list_subqueries<'a>(
        &self,
        dst: &mut PlanEstimate,
        exprs: impl IntoIterator<Item = &'a RExpr>,
        invocations: i64,
        ctx: Option<&EstimateCteCtx>,
    ) {
        for expr in exprs {
            self.add_expression_subqueries(dst, Some(expr), invocations, ctx);
        }
    }

    /// A join's ON work: `nodes(ON) × invocations` operator_eval plus its subqueries, over the
    /// residual ON chain (an AND node holds no subquery, so the chain's subqueries are its
    /// conjuncts' in order).
    fn add_join_on_units(
        &self,
        dst: &mut PlanEstimate,
        on: Option<&FilterChain<'_>>,
        invocations: i64,
        ctx: Option<&EstimateCteCtx>,
    ) {
        let Some(on) = on else { return };
        dst.add_unit(
            UNIT_OPERATOR_EVAL,
            sat_mul(on.operator_nodes(), invocations),
        );
        self.add_expression_list_subqueries(dst, on.conjuncts.iter().copied(), invocations, ctx);
    }

    pub(super) fn estimate_plan_rel_scope<'a>(&'a self, rel: &PlanRel) -> Option<ScopeRel<'a>> {
        if rel.srf.is_some() || rel.derived.is_some() || rel.cte.is_some() {
            return None;
        }
        let table = self.table_scoped(rel.db.as_deref(), &rel.table_name)?;
        Some(ScopeRel {
            label: rel.table_name.to_string(),
            table,
            offset: rel.offset,
            qualifier_only: false,
            view: None,
            base: false,
            cte: None,
            db: rel.db.clone(),
            layer: None,
            presence: RowPresence::Always,
            row_names: None,
            join_hidden: None,
        })
    }

    fn estimate_column_population(
        &self,
        sp: &SelectPlan,
        global: usize,
    ) -> Option<(usize, ColumnPopulation<'_>)> {
        for (ordinal, rel) in sp.rels.iter().enumerate() {
            if global < rel.offset || global >= rel.offset + rel.col_count {
                continue;
            }
            let scope = self.estimate_plan_rel_scope(rel)?;
            return current_column_population(&scope, global - rel.offset, self)
                .map(|statistics| (ordinal, statistics));
        }
        None
    }

    fn estimate_expression_relation<'a>(
        &'a self,
        sp: &SelectPlan,
        expr: &RExpr,
    ) -> Option<ScopeRel<'a>> {
        self.estimate_plan_rel_scope(&sp.rels[estimate_expression_owner(sp, expr).ok()??])
    }

    /// A residual filter is the left-deep AND of its conjuncts (rewrite.rs `FilterChain`).
    /// Only ON passes a join population, and only through the top-level AND.
    fn estimate_chain_selectivity(
        &self,
        sp: &SelectPlan,
        chain: &FilterChain<'_>,
        join_max: Option<i64>,
    ) -> crate::estimator::Selectivity {
        self.estimate_conjunct_prefix_selectivity(sp, &chain.conjuncts, join_max)
    }

    fn estimate_conjunct_prefix_selectivity(
        &self,
        sp: &SelectPlan,
        conjuncts: &[&RExpr],
        join_max: Option<i64>,
    ) -> crate::estimator::Selectivity {
        let (last, prefix) = conjuncts
            .split_last()
            .expect("a filter chain has at least one conjunct");
        if prefix.is_empty() {
            return self.estimate_predicate_selectivity(sp, last, join_max);
        }
        // An AND node: the cross-relation column-equality rule never applies; a single-relation AND
        // takes the relation-aware conjunction program; otherwise AND the two sides.
        let owner = conjuncts.iter().try_fold(None, |acc, c| {
            merge_expression_owner(Ok(acc), estimate_expression_owner(sp, c))
        });
        if let Ok(Some(ri)) = owner
            && let Some(rel) = self.estimate_plan_rel_scope(&sp.rels[ri])
        {
            return estimator_conjunction_selectivity_with_statistics(conjuncts, &rel, self);
        }
        self.estimate_conjunct_prefix_selectivity(sp, prefix, join_max)
            .and(self.estimate_predicate_selectivity(sp, last, join_max))
    }

    pub(super) fn estimate_predicate_selectivity(
        &self,
        sp: &SelectPlan,
        expr: &RExpr,
        join_max: Option<i64>,
    ) -> crate::estimator::Selectivity {
        use crate::estimator::Selectivity;
        if let RExpr::Compare {
            op: CmpOp::Eq,
            lhs,
            rhs,
            ..
        } = expr
            && let (RExpr::Column(left), RExpr::Column(right)) = (lhs.as_ref(), rhs.as_ref())
            && let (Some((left_rel, left_stats)), Some((right_rel, right_stats))) = (
                self.estimate_column_population(sp, *left),
                self.estimate_column_population(sp, *right),
            )
            && left_rel != right_rel
            && let (Some(left_ndv), Some(right_ndv)) = (left_stats.ndv, right_stats.ndv)
        {
            let population = sat_mul(left_stats.rows, right_stats.rows);
            // Only restrict a domain that fits both base populations
            // (estimator.md §7.3).
            let mut domain = left_ndv.max(right_ndv).max(1);
            if let Some(m) = join_max
                && m > 0
                && domain <= left_stats.rows.min(right_stats.rows)
            {
                domain = domain.min(m);
            }
            let rows =
                ceil_estimate_mul_div(left_stats.nonnull_rows, right_stats.nonnull_rows, domain)
                    .min(population);
            return if rows == 0 || population == 0 {
                Selectivity::Zero
            } else if rows >= population {
                Selectivity::All
            } else {
                Selectivity::fraction(EstimatorFraction {
                    numerator: rows,
                    denominator: population,
                })
            };
        }
        if let Some(rel) = self.estimate_expression_relation(sp, expr) {
            return estimator_predicate_selectivity_with_statistics(Some(expr), &rel, self);
        }
        match expr {
            RExpr::And(lhs, rhs, _) => self
                .estimate_predicate_selectivity(sp, lhs, join_max)
                .and(self.estimate_predicate_selectivity(sp, rhs, join_max)),
            RExpr::Or(lhs, rhs, _) => self
                .estimate_predicate_selectivity(sp, lhs, None)
                .or(self.estimate_predicate_selectivity(sp, rhs, None)),
            // The left-deep chain's recursion, unrolled: descend the prefixes `o1 … ok` until one
            // has a single owning relation (priced by its statistics, as the chain's node is) or
            // only `o1` is left, then OR in each later operand. The OR rule's capped sum is
            // associative, so the parts fold as a balanced tree (estimator.rs `or_selectivities`).
            RExpr::InList(operands) => {
                let mut owners = Vec::with_capacity(operands.len());
                let mut owner = Ok(None);
                for (i, o) in operands.iter().enumerate() {
                    let own = estimate_expression_owner(sp, o);
                    owner = if i == 0 {
                        own
                    } else {
                        merge_expression_owner(owner, own)
                    };
                    owners.push(owner);
                }
                let mut k = operands.len() - 1; // the whole list was not single-owned
                let mut parts = Vec::with_capacity(operands.len());
                loop {
                    if k == 1 {
                        parts.push(self.estimate_predicate_selectivity(sp, &operands[0], None));
                        break;
                    }
                    if let Ok(Some(rel)) = owners[k - 1]
                        && let Some(rel) = self.estimate_plan_rel_scope(&sp.rels[rel])
                    {
                        let prefix: Vec<&RExpr> = operands[..k].iter().collect();
                        parts.push(estimator_disjunction_selectivity_with_statistics(
                            &prefix, &rel, self,
                        ));
                        break;
                    }
                    k -= 1;
                }
                for o in &operands[k..] {
                    parts.push(self.estimate_predicate_selectivity(sp, o, None));
                }
                crate::estimator::or_selectivities(parts)
            }
            RExpr::Not(child, _) => self.estimate_predicate_selectivity(sp, child, None).not(),
            _ => estimator_predicate_selectivity(Some(expr)),
        }
    }

    // A grouped primary key determines the rest of its relation.
    fn independent_group_keys(&self, sp: &SelectPlan) -> Vec<usize> {
        let mut keys = sp.group_keys.clone();
        if sp.rels.len() < 2
            || sp.group_sets.len() != 1
            || sp.joins.iter().any(|j| !matches!(j.kind, JoinKind::Inner))
        {
            return keys;
        }
        for r in &sp.rels {
            if r.srf.is_some() || r.derived.is_some() || r.cte.is_some() {
                continue;
            }
            let Some(scope) = self.estimate_plan_rel_scope(r) else {
                continue;
            };
            let pk = scope.table.pk_indices();
            if !pk.is_empty() && pk.iter().all(|c| keys.contains(&(r.offset + c))) {
                keys.retain(|&k| {
                    k < r.offset || k >= r.offset + r.col_count || pk.contains(&(k - r.offset))
                });
            }
        }
        keys
    }

    fn estimate_base_column(
        &self,
        sp: &SelectPlan,
        global: usize,
    ) -> Option<(ScopeRel<'_>, usize)> {
        let r = sp
            .rels
            .iter()
            .find(|r| global >= r.offset && global < r.offset + r.col_count)?;
        Some((self.estimate_plan_rel_scope(r)?, global - r.offset))
    }

    fn estimate_group_expr_slot(sp: &SelectPlan, key: usize) -> Option<usize> {
        let width = sp.rels.last().map_or(0, |r| r.offset + r.col_count);
        key.checked_sub(width).filter(|&j| j < sp.group_exprs.len())
    }

    /// The source offset identifies a single FROM input even for a self-join.
    fn estimate_substring_buckets(&self, sp: &SelectPlan, args: &[RExpr]) -> Option<(usize, i64)> {
        let [RExpr::Column(source), start, length] = args else {
            return None;
        };
        let position = |e: &RExpr| match estimator_value(e)?.as_ref() {
            RExpr::ConstInt(n, _) if (0..=STATISTICS_MAX_VALUE_BYTES as i64).contains(n) => {
                Some(*n)
            }
            _ => None,
        };
        let (Some(start), Some(length)) = (position(start), position(length)) else {
            return None;
        };
        if start == 0 {
            return None;
        }
        let (rel, col) = self.estimate_base_column(sp, *source)?;
        let column = &rel.table.columns[col];
        if !column.ty.is_text() || column.collation.is_some() {
            return None;
        }
        let st = current_column_statistics(&rel, col, self)?;
        let window = SubstringWindow::new(start, Some(length))?;
        let ndv = st.substring_ndv(&window)?;
        Some((rel.offset, sat_add(ndv, i64::from(st.null_rows > 0))))
    }

    /// One nullable CASE key (estimator.md §7.4). Price the group table
    /// before applying the correlation between the guard and HAVING.
    fn conditional_groups(&self, sp: &SelectPlan, input: i64) -> Option<ConditionalGroups> {
        let [key] = sp.group_keys.as_slice() else {
            return None;
        };
        if sp.rels.len() != 1 || sp.group_sets.len() != 1 {
            return None;
        }
        let slot = Self::estimate_group_expr_slot(sp, *key)?;
        let RExpr::Case {
            arms,
            els,
            coerce_decimal: false,
        } = &sp.group_exprs[slot]
        else {
            return None;
        };
        let [(guard, result)] = arms.as_slice() else {
            return None;
        };
        if !matches!(**els, RExpr::ConstNull) {
            return None;
        }
        let (test, op, threshold) = integer_comparison(guard)?;
        let (source, divisor) = match result {
            RExpr::Column(c) => (*c, 1),
            RExpr::Arith {
                op: ArithOp::Div,
                lhs,
                rhs,
                result,
                kreg: None,
            } if result.is_integer() => match (&**lhs, &**rhs) {
                (RExpr::Column(c), RExpr::ConstInt(d, _)) if *d > 0 => (*c, *d),
                _ => return None,
            },
            _ => return None,
        };
        let (rel, col) = self.estimate_base_column(sp, source)?;
        let guard_col = rel.table.columns.get(test.checked_sub(rel.offset)?)?;
        let Type::Scalar(ty) = rel.table.columns[col].ty else {
            return None;
        };
        if source == test || !guard_col.ty.is_integer() || !ty.is_integer() {
            return None;
        }
        let taken = estimate_rows(&self.estimate_predicate_selectivity(sp, guard, None), input);
        let stats = current_column_population(&rel, col, self);
        let nonnull = stats.as_ref().map_or(taken, |s| {
            ceil_estimate_mul_div(taken, s.nonnull_rows, s.rows)
        });
        let buckets = if divisor == 1 && rel.table.pk_indices() == [col] {
            nonnull
        } else if let Some(ndv) = stats.and_then(|s| s.quotient_ndv(divisor)) {
            ndv.min(nonnull)
        } else {
            // The full signed domain can span 2^64 values. Cap by the
            // selected population before taking the midpoint.
            let span = i128::from(ty.max() / divisor) - i128::from(ty.min() / divisor) + 1;
            ((span.min(i128::from(nonnull)) + 1) / 2) as i64
        };
        Some(ConditionalGroups {
            groups: buckets + i64::from(nonnull < input),
            passing: (threshold == 0 && same_sign_sum(sp, test, op))
                .then_some(buckets + i64::from(nonnull < taken)),
        })
    }

    // Preserve known buckets even when another key has no statistics.
    fn estimate_buckets(
        &self,
        sp: &SelectPlan,
        keys: &[usize],
        input: i64,
        skip_null: Option<usize>,
    ) -> i64 {
        if keys.is_empty() {
            return 1;
        }
        if let [r] = sp.rels.as_slice()
            && let Some(rel) = self.estimate_plan_rel_scope(r)
        {
            let pk = rel.table.pk_indices();
            if !pk.is_empty() && pk.iter().all(|c| keys.contains(&(c + r.offset))) {
                return input;
            }
        }
        let mut groups = 1;
        let mut unknown = DEFAULT_DISTINCT_VALUES;
        // At most two MCV splits (estimator.md §7.3). Keep the ordinary
        // product too, in case a later key belongs to another relation.
        let mut partitions = [(input, 1); 4];
        let mut active = 1;
        let mut owner = None;
        let mut same_relation = keys[1..].iter().any(|&key| key != keys[0]);
        for (i, &key) in keys.iter().enumerate() {
            if keys[..i].contains(&key) {
                continue;
            }
            let include_null = Some(key) != skip_null;
            let mut source = None;
            let mut split = None;
            let known = if let Some((rel, col)) = self.estimate_base_column(sp, key) {
                source = Some(rel.offset);
                if let Some(st) = current_column_statistics(&rel, col, self)
                    && let Some(ndv) = st.ndv
                {
                    let buckets = sat_add(ndv, i64::from(include_null && st.null_rows > 0));
                    if same_relation && active < partitions.len() {
                        let (common, mass) = st.mcv_population();
                        if common > 0 && common < buckets && mass > 0 && mass < st.rows {
                            split = Some((common, mass, st.rows));
                        }
                    }
                    Some(buckets)
                } else if rel.table.columns[col].ty.is_bool() {
                    Some(2 + i64::from(include_null))
                } else {
                    None
                }
            } else if let Some(j) = Self::estimate_group_expr_slot(sp, key) {
                let expr = &sp.group_exprs[j];
                if let RExpr::ScalarFunc {
                    func: ScalarFunc::Substr,
                    args,
                    ..
                } = expr
                    && let Some((offset, buckets)) = self.estimate_substring_buckets(sp, args)
                {
                    source = Some(offset);
                    Some(buckets)
                } else if let RExpr::Arith {
                    op: ArithOp::Mod,
                    result,
                    rhs,
                    ..
                } = expr
                    && result.is_integer()
                    && let Some(RExpr::ConstInt(d, _)) = estimator_value(rhs).as_deref()
                    && (1..=DEFAULT_DISTINCT_VALUES / 2).contains(d)
                {
                    Some(2 * d)
                } else {
                    None
                }
            } else {
                None
            };
            let buckets =
                known.unwrap_or_else(|| std::mem::replace(&mut unknown, ADDITIONAL_KEY_BUCKETS));
            groups = sat_mul(groups, buckets);
            if i == 0 {
                owner = source;
            }
            same_relation &= source.is_some() && source == owner;
            if !same_relation {
                continue;
            }
            if let Some((common, mass, population)) = split {
                for j in 0..active {
                    let (rows, product) = partitions[j];
                    let frequent = ceil_estimate_mul_div(rows, mass, population).min(rows);
                    partitions[j] = (frequent, sat_mul(product, common));
                    partitions[j + active] = (rows - frequent, sat_mul(product, buckets - common));
                }
                active *= 2;
            } else {
                for (_, product) in &mut partitions[..active] {
                    *product = sat_mul(*product, buckets);
                }
            }
        }
        if same_relation && active > 1 {
            return partitions[..active]
                .iter()
                .map(|&(rows, product)| rows.min(product))
                .sum();
        }
        groups.min(input)
    }

    // Estimate total work after applying the per-value curve (estimator.md §11.1).
    fn estimate_payload(&self, sp: &SelectPlan, key: usize, mut rows: i64, unit: usize) -> i64 {
        if unit == UNIT_HASH_KEY
            && let Some(j) = Self::estimate_group_expr_slot(sp, key)
        {
            if !resolved_to_key_type(&sp.group_expr_types[j])
                .is_some_and(|t| t.is_text_like() || t.is_decimal() || t.is_bytea())
            {
                return 0;
            }
            let mut w = DEFAULT_PAYLOAD_BYTES;
            if let RExpr::ScalarFunc {
                func: ScalarFunc::Substr,
                args,
                ..
            } = &sp.group_exprs[j]
                && args.len() == 3
                && let Some(RExpr::ConstInt(n, _)) = estimator_value(&args[2]).as_deref()
                && *n >= 0
            {
                w = w.min(*n);
            }
            return sat_mul(rows, key_meter::hash_work(w));
        }
        let Some((rel, col)) = self.estimate_base_column(sp, key) else {
            return 0;
        };
        let ty = &rel.table.columns[col].ty;
        if rows == 0
            || !(ty.is_text_like()
                || unit != UNIT_VALUE_BLOCK && (ty.is_decimal() || ty.is_bytea()))
        {
            return 0;
        }
        let mut width = DEFAULT_PAYLOAD_BYTES;
        if let Some(st) = current_column_statistics(&rel, col, self) {
            rows = ceil_estimate_mul_div(st.nonnull_rows, rows, st.rows);
            if !ty.is_decimal()
                && let Some(w) = st.average_width
            {
                width = w;
            }
        } else if !ty.is_decimal()
            && let Some((_, density)) = wide_table_density(&rel, self)
        {
            width = density;
        }
        let work = match unit {
            UNIT_HASH_KEY => key_meter::hash_work(width),
            UNIT_VALUE_BLOCK => width / CHARACTER_BYTES_PER_BLOCK,
            _ => width,
        };
        sat_mul(rows, work)
    }

    fn estimate_elements(&self, sp: &SelectPlan, arg: &RExpr) -> i64 {
        if let Some(n) = estimator_known_array_len(arg) {
            return n;
        }
        let RExpr::Column(k) = arg else {
            return DEFAULT_ARRAY_ELEMENTS as i64;
        };
        if let Some((rel, col)) = self.estimate_base_column(sp, *k)
            && let Some(fact) =
                self.column_statistics_scoped(rel.db.as_deref(), &rel.table.name, col)
            && let Some(terms) = &fact.terms
            && fact.analyzed_rows > fact.null_count
        {
            return ceil_estimate_mul_div(
                1,
                terms.occurrences,
                fact.analyzed_rows - fact.null_count,
            );
        }
        DEFAULT_STORED_ELEMENTS
    }

    fn estimate_traversal_chain(
        &self,
        sp: &SelectPlan,
        parts: &[&RExpr],
        mut rows: i64,
        and: bool,
    ) -> i64 {
        let mut first = 0;
        let mut total = 0;
        for (i, &p) in parts.iter().enumerate() {
            let mut work = self.estimate_traversal(sp, p, rows);
            if work == 0 {
                continue;
            }
            if and && i > first {
                for &prev in &parts[first..i] {
                    rows = estimate_rows(&estimator_predicate_selectivity(Some(prev)), rows);
                }
                first = i;
                work = self.estimate_traversal(sp, p, rows);
            }
            total = sat_add(total, work);
        }
        total
    }

    fn estimate_aggregate_traversal(&self, sp: &SelectPlan, e: &RExpr, rows: i64) -> i64 {
        // Only the direct aggregate argument sees the post-WHERE size partition.
        // Its row estimate already excludes NULLs (estimator.md §11.2).
        if let RExpr::ScalarFunc {
            func: ScalarFunc::Length,
            args,
            kreg: None,
            ..
        } = e
            && let [RExpr::Column(column)] = args.as_slice()
            && let [rel] = sp.rels.as_slice()
            && sp.joins.is_empty()
            && let Some(filter) = sp.filter.get()
            && let Some(scope) = self.estimate_plan_rel_scope(rel)
            && let Some(partition) = length_partition(filter, &scope, self, Some(*column))
        {
            return sat_mul(rows, partition.width / CHARACTER_BYTES_PER_BLOCK);
        }
        self.estimate_traversal(sp, e, rows)
    }

    fn estimate_traversal(&self, sp: &SelectPlan, e: &RExpr, rows: i64) -> i64 {
        match e {
            RExpr::ScalarFunc {
                func: ScalarFunc::Length,
                args,
                ..
            } => {
                if let RExpr::Column(k) = &args[0] {
                    return self.estimate_payload(sp, *k, rows, UNIT_VALUE_BLOCK);
                }
                match estimator_value(&args[0]).as_deref() {
                    Some(RExpr::ConstText(v) | RExpr::ConstBpchar(v)) => {
                        sat_mul(rows, v.len() as i64 / CHARACTER_BYTES_PER_BLOCK)
                    }
                    _ => 0,
                }
            }
            RExpr::ArrayFunc {
                func: ArrayFunc::Contains | ArrayFunc::ContainedBy | ArrayFunc::Overlaps,
                args,
                ..
            } => {
                if estimator_is_null(&args[0]) || estimator_is_null(&args[1]) {
                    return 0;
                }
                let a = self.estimate_elements(sp, &args[0]);
                let b = self.estimate_elements(sp, &args[1]);
                sat_mul(rows, sat_add(sat_mul(4, sat_add(a, b)), sat_mul(a, b)))
            }
            RExpr::And(..) | RExpr::Or(..) => {
                let mut parts = Vec::new();
                estimator_flatten_boolean(e, matches!(e, RExpr::And(..)), &mut parts);
                self.estimate_traversal_chain(sp, &parts, rows, matches!(e, RExpr::And(..)))
            }
            RExpr::Compare { lhs, rhs, .. } => sat_add(
                self.estimate_traversal(sp, lhs, rows),
                self.estimate_traversal(sp, rhs, rows),
            ),
            _ => 0,
        }
    }

    pub(super) fn estimate_hash_width(&self, sp: &SelectPlan, global: usize, ty: &Type) -> i64 {
        match ty.peel_width() {
            w if w > 0 => w as i64,
            _ => self
                .estimate_column_population(sp, global)
                .and_then(|(_, statistics)| statistics.average_width)
                .unwrap_or(DEFAULT_VARIABLE_KEY_BYTES)
                .max(1),
        }
    }

    fn estimate_generate_series_rows(srf: &SrfPlan) -> i64 {
        // A bound parameter is a plan-time literal (estimator.md §6.1); an unbound one keeps the
        // default.
        let int = |arg: &RExpr| match estimator_value(arg).as_deref() {
            Some(RExpr::ConstInt(n, _)) => Some(*n),
            _ => None,
        };
        if srf.kind != SrfKind::GenerateSeries || !(2..=3).contains(&srf.args.len()) {
            return DEFAULT_SRF_ROWS;
        }
        if srf
            .args
            .iter()
            .any(|a| matches!(estimator_value(a).as_deref(), Some(RExpr::ConstDecimal(_))))
        {
            return Self::estimate_numeric_series_rows(srf);
        }
        let (Some(start), Some(stop)) = (int(&srf.args[0]), int(&srf.args[1])) else {
            return DEFAULT_SRF_ROWS;
        };
        let (start, stop) = (&start, &stop);
        let step = match srf.args.get(2) {
            None => 1,
            Some(arg) => match int(arg) {
                Some(step) => step,
                None => return DEFAULT_SRF_ROWS,
            },
        };
        if step == 0 || (step > 0 && start > stop) || (step < 0 && start < stop) {
            return 0;
        }
        let distance = (*stop as i128 - *start as i128).abs();
        let rows = distance / (step as i128).abs() + 1;
        rows.min(MAX_ESTIMATE as i128) as i64
    }

    /// The numeric `generate_series` with plan-time literal bounds/step (estimator.md §7.2): exact
    /// when every argument, taken at the largest of their scales, has an unscaled integer within
    /// `i64` — the integer rule over those unscaled values. Any wider value keeps the default, so
    /// the estimate never does big-decimal division.
    fn estimate_numeric_series_rows(srf: &SrfPlan) -> i64 {
        let dec = |arg: &RExpr| match estimator_value(arg).as_deref() {
            Some(RExpr::ConstDecimal(d)) => Some(d.clone()),
            Some(RExpr::ConstInt(n, _)) => Some(Decimal::from_i64(*n)),
            _ => None,
        };
        let mut vals = Vec::with_capacity(3);
        for a in &srf.args {
            match dec(a) {
                Some(d) => vals.push(d),
                None => return DEFAULT_SRF_ROWS,
            }
        }
        if vals.len() == 2 {
            vals.push(Decimal::from_i64(1));
        }
        let scale = vals.iter().map(Decimal::scale).max().unwrap_or(0);
        let mut u = [0i128; 3];
        for (i, v) in vals.iter().enumerate() {
            match v.unscaled_i64(scale) {
                Some(x) => u[i] = x as i128,
                None => return DEFAULT_SRF_ROWS,
            }
        }
        let (start, stop, step) = (u[0], u[1], u[2]);
        if step == 0 || (step > 0 && start > stop) || (step < 0 && start < stop) {
            return 0;
        }
        let rows = (stop - start).abs() / step.abs() + 1;
        rows.min(MAX_ESTIMATE as i128) as i64
    }

    fn estimate_catalog_rows(&self, srf: &SrfPlan) -> i64 {
        let Some(snap) = self.snap_for_scope(&srf.introspect_scope) else {
            return 0;
        };
        match srf.kind {
            SrfKind::JedStatistics => {
                return snap.statistics_sorted().len().min(MAX_ESTIMATE as usize) as i64;
            }
            SrfKind::JedSequences => {
                return snap.sequences_sorted().len().min(MAX_ESTIMATE as usize) as i64;
            }
            SrfKind::JedTypes => {
                return (snap.types.len() + snap.enums.len() + snap.domains.len())
                    .min(MAX_ESTIMATE as usize) as i64;
            }
            SrfKind::JedViews | SrfKind::JedMatviews => {
                let materialized = srf.kind == SrfKind::JedMatviews;
                return snap
                    .views_sorted()
                    .into_iter()
                    .filter(|v| v.materialized == materialized)
                    .count()
                    .min(MAX_ESTIMATE as usize) as i64;
            }
            SrfKind::JedFunctions => {
                return snap.function_count().min(MAX_ESTIMATE as usize) as i64;
            }
            SrfKind::JedOperators => {
                return snap.operators_sorted().len().min(MAX_ESTIMATE as usize) as i64;
            }
            SrfKind::JedAggregates => {
                return snap.aggregates_sorted().len().min(MAX_ESTIMATE as usize) as i64;
            }
            SrfKind::JedCasts => {
                return snap.casts_sorted().len().min(MAX_ESTIMATE as usize) as i64;
            }
            SrfKind::JedTypeFields => {
                return snap
                    .composite_types_sorted()
                    .into_iter()
                    .fold(0, |rows, ty| sat_add(rows, ty.fields.len() as i64));
            }
            _ => {}
        }
        // jed_columns lists the main database's (or, scoped temp, the session's temporary) view
        // columns after its tables' (introspection.md §5).
        let view_rows = if srf.kind == SrfKind::JedColumns
            && matches!(srf.introspect_scope.as_str(), "main" | "temp")
        {
            snap.views_sorted()
                .into_iter()
                .filter(|view| !view.materialized)
                .fold(0, |rows, view| sat_add(rows, view.columns.len() as i64))
        } else {
            0
        };
        snap.tables_sorted()
            .into_iter()
            .fold(view_rows, |rows, table| {
                let count = match srf.kind {
                    // A materialized view's table half is not a jed_tables row (§5.5).
                    SrfKind::JedTables if snap.matview(&table.name).is_some() => 0,
                    SrfKind::JedTables => 1,
                    SrfKind::JedColumns => table.columns.len(),
                    SrfKind::JedIndexes => table.indexes.len(),
                    SrfKind::JedConstraints => {
                        table.checks.len()
                            + table.foreign_keys.len()
                            + table.exclusions.len()
                            + table
                                .indexes
                                .iter()
                                .filter(|index| index.is_unique_constraint())
                                .count()
                    }
                    _ => 0,
                };
                sat_add(rows, count as i64)
            })
    }

    /// Estimate one FROM relation as the executor reads it. A WHERE contradiction reads no relation
    /// (planner.md §3.1), so its whole rendered subtree estimates zero.
    fn estimate_relation(
        &self,
        sp: &SelectPlan,
        index: usize,
        ctx: Option<&EstimateCteCtx>,
    ) -> EstimatedPlan {
        let mut plan = self.estimate_relation_read(sp, index, ctx);
        if sp.where_contradiction() {
            plan.root = PlanEstimate::empty(0);
            for node in &mut plan.nodes {
                *node = PlanEstimate::empty(0);
            }
        }
        plan
    }

    fn estimate_relation_read(
        &self,
        sp: &SelectPlan,
        index: usize,
        ctx: Option<&EstimateCteCtx>,
    ) -> EstimatedPlan {
        let rel = &sp.rels[index];
        let mut plan = self.estimate_relation_produced(sp, index, ctx);
        if rel.srf.is_none() && rel.cte.is_none() && rel.derived.is_none() {
            return plan;
        }
        // A computed relation's scan-pushed filter (planner.md §3.2) runs once over each produced
        // row R: it adds nodes(F) × R operator_eval to the relation's node, and its selectivity
        // shapes the logical rows, which cap the delivered rows.
        if let Some(pushed) = sp.pushed_filter(index) {
            let produced = plan.root.rows;
            plan.root.logical_rows = estimate_rows(
                &self.estimate_predicate_selectivity(sp, pushed, None),
                plan.root.logical_rows,
            );
            plan.root.rows = plan.root.logical_rows.min(produced);
            plan.root.add_unit(
                UNIT_OPERATOR_EVAL,
                sat_mul(estimator_operator_nodes(Some(pushed)), produced),
            );
            plan.nodes[0] = plan.root.clone();
        }
        plan
    }

    fn price_index_order(&self, estimate: &mut PlanEstimate, sp: &SelectPlan, order: &IndexOrder) {
        let rel = &sp.rels[0];
        let index_store = self
            .relation_snap(rel.db.as_deref(), &rel.table_name)
            .index_store(&order.name_key);
        let pages = index_store.node_count() as i64;
        if self.integer_cover_available(sp, 0, &order.name_key) {
            estimate.units[UNIT_PAGE_READ] = pages;
            estimate.units[UNIT_INDEX_COVER] = estimate.rows;
        } else {
            let table = self.store_scoped(rel.db.as_deref(), &rel.table_name);
            estimate.units[UNIT_PAGE_READ] =
                sat_add(pages, sat_mul(estimate.rows, table.height() as i64));
            estimate.units[UNIT_INDEX_FETCH] = estimate.rows;
        }
    }

    fn integer_cover_available(&self, sp: &SelectPlan, index: usize, name: &str) -> bool {
        let Some(mask) = sp.rel_masks.get(index) else {
            return false;
        };
        let rel = &sp.rels[index];
        self.table_scoped(rel.db.as_deref(), &rel.table_name)
            .and_then(|table| IntegerCover::new(table, name, mask))
            .is_some()
    }

    /// An endpoint proves coverage independently of the storage key type.
    fn covered_index_read(&self, sp: &SelectPlan, index: usize, bound: Option<&ScanBound>) -> bool {
        let Some(ScanBound::Index(ib)) = bound else {
            return false;
        };
        ib.endpoint.is_some()
            || (!ib.count_only && self.integer_cover_available(sp, index, &ib.name_key))
    }

    fn estimate_relation_produced(
        &self,
        sp: &SelectPlan,
        index: usize,
        ctx: Option<&EstimateCteCtx>,
    ) -> EstimatedPlan {
        let rel = &sp.rels[index];
        if let Some(derived) = &rel.derived {
            let body = self.estimate_query_plan(derived, ctx);
            return EstimatedPlan::parent(body.root.clone(), &[&body]);
        }
        if let (Some(cte), Some(ctx)) = (rel.cte, ctx)
            && let Some(slot) = cte.checked_sub(ctx.base)
            && let Some(body) = ctx.bodies.get(slot)
        {
            if ctx.modes.get(slot) == Some(&CteMode::Materialize) {
                let mut estimate = PlanEstimate::empty(body.root.rows);
                estimate.add_unit(UNIT_CTE_SCAN_ROW, body.root.rows);
                return EstimatedPlan::leaf(estimate);
            }
            return EstimatedPlan::leaf(body.root.clone());
        }
        if rel.cte.is_some() {
            return EstimatedPlan::leaf(PlanEstimate::empty(rel.cte_rows));
        }
        if let Some(srf) = &rel.srf
            && let Some(host) = &srf.host
        {
            // A set-returning host call (host_srf.rs): its declared ROWS, each row one generated_row
            // and the function's declared cost (counted as operator_eval, as a host call's cost
            // is), its arguments once.
            let RExpr::HostFunc { args, cost, .. } = &srf.args[0] else {
                unreachable!("a host set-returning relation's argument is its call node")
            };
            let rows = host.rows;
            let mut estimate = PlanEstimate::empty(rows);
            estimate.add_unit(UNIT_GENERATED_ROW, rows);
            estimate.add_unit(
                UNIT_OPERATOR_EVAL,
                sat_add(sum_expr_nodes(args), sat_mul(rows, *cost)),
            );
            self.add_expression_list_subqueries(&mut estimate, args, 1, ctx);
            return EstimatedPlan::leaf(estimate);
        }
        if let Some(srf) = &rel.srf {
            let rows = match srf.kind {
                SrfKind::Scalar => 1,
                SrfKind::Unnest | SrfKind::UnnestRecord => self.estimate_elements(sp, &srf.args[0]),
                SrfKind::GenerateSeries => Self::estimate_generate_series_rows(srf),
                kind if kind.is_catalog() => self.estimate_catalog_rows(srf),
                _ => DEFAULT_SRF_ROWS,
            };
            let mut estimate = PlanEstimate::empty(rows);
            estimate.add_unit(UNIT_GENERATED_ROW, rows);
            estimate.add_unit(UNIT_OPERATOR_EVAL, sum_expr_nodes(&srf.args));
            self.add_expression_list_subqueries(&mut estimate, &srf.args, 1, ctx);
            return EstimatedPlan::leaf(estimate);
        }
        let Some(scope) = self.estimate_plan_rel_scope(rel) else {
            return EstimatedPlan::leaf(PlanEstimate::empty(0));
        };
        let bound = sp.phys.rel_inl_bounds[index]
            .as_ref()
            .or(sp.phys.rel_bounds[index].as_ref());
        let (access, population) =
            estimate_selected_access(bound, sp.filter.access(), &scope, self);
        let covered = self.covered_index_read(sp, index, bound);
        let mut estimate = candidate_scan(&access, population, bound, covered);
        // An unbounded secondary-index ORDER BY walks the index and point-fetches the table; it is
        // physically different from the full-table candidate that supplied the legacy access bound.
        if index == 0
            && bound.is_none()
            && let Some(order) = &sp.phys.index_order
        {
            self.price_index_order(&mut estimate, sp, order);
        }
        // A pushed WHERE filter (planner.md §3.2) runs on every row the access path delivers. Its
        // logical selectivity applies once to the relation's logical population; the delivered rows
        // are that, capped by the scan rows — except an index-nested-loop inner, whose per-call scan
        // is bounded by the join key rather than the filter, so the filter scales those rows.
        if let Some(pushed) = sp.pushed_filter(index)
            && rel.cte.is_none()
        {
            let scan_rows = estimate.rows;
            let selectivity = self.estimate_predicate_selectivity(sp, pushed, None);
            estimate.logical_rows = estimate_rows(&selectivity, estimate.logical_rows);
            if sp.phys.rel_inl_bounds[index].is_some() {
                estimate.rows = estimate_rows(&selectivity, scan_rows);
            } else {
                estimate.rows = estimate.logical_rows.min(scan_rows);
            }
            estimate.add_unit(
                UNIT_OPERATOR_EVAL,
                sat_mul(estimator_operator_nodes(Some(pushed)), scan_rows),
            );
        }
        EstimatedPlan::leaf(estimate)
    }

    /// Estimate reads and survivors over the whole prefix so a fractional
    /// match does not round up to a row on every call (estimator.md §10.1).
    /// The single-read estimate remains reusable across search prefixes.
    fn estimate_probe_population(
        &self,
        sp: &SelectPlan,
        ordinal: usize,
        calls: i64,
        scan: &PlanEstimate,
    ) -> Option<ProbePopulation> {
        let bound = sp.phys.rel_inl_bounds[ordinal].as_ref()?;
        if calls == 0 || scan.units[UNIT_STORAGE_ROW_READ] == 0 {
            return None;
        }
        let rel = self.estimate_plan_rel_scope(&sp.rels[ordinal])?;
        let (column, sources, unique) = match bound {
            ScanBound::Pk(key)
                if key.eq_cols.len() == 1
                    && key.range.is_none()
                    && key.eq_cols[0].ranges.is_empty() =>
            {
                (
                    *rel.table.pk_indices().first()?,
                    &key.eq_cols[0].srcs,
                    key.member_count == 1,
                )
            }
            ScanBound::Index(key)
                if key.eq_cols.len() == 1
                    && key.range.is_none()
                    && !key.count_only
                    && key.endpoint.is_none() =>
            {
                let idx = rel.table.indexes.iter().find(|idx| {
                    idx.name == key.name_key
                        && idx.kind == IndexKind::Btree
                        && idx.predicate.is_none()
                })?;
                (
                    idx.keys.first()?.as_column()?,
                    &key.eq_cols[0].srcs,
                    idx.unique && idx.keys.len() == 1,
                )
            }
            _ => return None,
        };
        let [BoundSrc::Sibling(global)] = sources.as_slice() else {
            return None;
        };
        let inner = current_column_population(&rel, column, self)?;
        let (_, outer) = self.estimate_column_population(sp, *global)?;
        let domain = outer.ndv?.max(inner.ndv?).max(1);
        let probes = ceil_estimate_mul_div(calls, outer.nonnull_rows, outer.rows);
        let mut reads = ceil_estimate_mul_div(probes, inner.nonnull_rows, domain);
        if unique {
            reads = reads.min(probes);
        }
        let survivors = ceil_estimate_mul_div(scan.logical_rows, inner.nonnull_rows, inner.rows);
        let filtered_domain = if domain <= outer.rows.min(inner.rows) {
            domain.min(calls.max(scan.logical_rows))
        } else {
            domain
        };
        let delivered = ceil_estimate_mul_div(probes, survivors, filtered_domain).min(reads);
        Some(ProbePopulation {
            reads,
            delivered,
            filter_nodes: estimator_operator_nodes(sp.pushed_filter(ordinal)),
            table_height: matches!(bound, ScanBound::Index(_)).then(|| {
                self.store_scoped(rel.db.as_deref(), &rel.table.name)
                    .height() as i64
            }),
        })
    }

    fn estimate_join_rows(
        &self,
        sp: &SelectPlan,
        kind: JoinKind,
        on: Option<&FilterChain<'_>>,
        physical_pairs: i64,
        logical_pairs: i64,
        preserved_left: i64,
        preserved_right: i64,
        unbound_join_max: Option<i64>,
    ) -> (i64, i64) {
        let (mut rows, mut logical_rows) = (physical_pairs, logical_pairs);
        if let Some(on) = on
            && unbound_join_max.is_some()
        {
            let selectivity = self.estimate_chain_selectivity(sp, on, unbound_join_max);
            rows = estimate_rows(&selectivity, rows);
            logical_rows = estimate_rows(&selectivity, logical_rows);
        }
        match kind {
            JoinKind::Left => {
                rows = rows.max(preserved_left);
                logical_rows = logical_rows.max(preserved_left);
            }
            JoinKind::Right => {
                rows = rows.max(preserved_right);
                logical_rows = logical_rows.max(preserved_right);
            }
            JoinKind::Full => {
                let preserved = preserved_left.max(preserved_right);
                rows = rows.max(preserved);
                logical_rows = logical_rows.max(preserved);
            }
            JoinKind::Inner | JoinKind::Cross => {}
        }
        (rows, logical_rows)
    }

    /// Only a single base input can prove uniqueness. A joined prefix may
    /// repeat a key, and every member of a composite PK must be covered.
    fn cap_hash_matches(
        &self,
        sp: &SelectPlan,
        order: &[usize],
        hash: &HashJoinPlan,
        outer: &PlanEstimate,
        inner: &PlanEstimate,
        mut rows: i64,
        mut logical: i64,
    ) -> (i64, i64) {
        let covers = |position: usize, build| {
            let rel = &sp.rels[order[position]];
            if rel.srf.is_some() || rel.derived.is_some() || rel.cte.is_some() {
                return false;
            }
            let Some(scope) = self.estimate_plan_rel_scope(rel) else {
                return false;
            };
            let pk = scope.table.pk_indices();
            !pk.is_empty()
                && pk.iter().all(|column| {
                    hash.keys.iter().any(|key| {
                        let slot = if build { key.right } else { key.left };
                        slot == rel.offset + column
                    })
                })
        };
        if covers(order.len() - 1, true) {
            rows = rows.min(outer.rows);
            logical = logical.min(outer.logical_rows);
        }
        if order.len() == 2 && covers(0, false) {
            rows = rows.min(inner.rows);
            logical = logical.min(inner.logical_rows);
        }
        (rows, logical)
    }

    fn add_hash_join_units(
        &self,
        root: &mut PlanEstimate,
        sp: &SelectPlan,
        hash: &HashJoinPlan,
        build_rows: i64,
        outer_calls: i64,
        matches: i64,
    ) {
        let (build_work, probe_work, framed_bytes) =
            hash.keys
                .iter()
                .fold((0, 0, 0), |(build, probe, framed), key| {
                    let build_width = self.estimate_hash_width(sp, key.right, &key.ty);
                    let probe_width = self.estimate_hash_width(sp, key.left, &key.ty);
                    (
                        sat_add(build, hash_join_work(build_width)),
                        sat_add(probe, hash_join_work(probe_width)),
                        sat_add(framed, sat_add(4, build_width.min(probe_width))),
                    )
                });
        root.add_unit(UNIT_HASH_BUILD, sat_mul(build_rows, build_work));
        root.add_unit(
            UNIT_HASH_PROBE,
            sat_add(
                sat_mul(outer_calls, probe_work),
                sat_mul(matches, hash_join_work(framed_bytes)),
            ),
        );
    }

    fn estimate_join_tree(
        &self,
        sp: &SelectPlan,
        n: usize,
        ctx: Option<&EstimateCteCtx>,
    ) -> EstimatedPlan {
        if sp.phys.relation_order.len() == sp.rels.len()
            && sp.phys.join_steps.len() + 1 == sp.rels.len()
        {
            return self.estimate_nway_join_tree(sp, n, ctx);
        }
        if n == 2 && (sp.phys.relation_order.len() == 2 || sp.phys.hash_join.is_some()) {
            return self.estimate_two_relation_join(sp, ctx);
        }
        if n == 1 {
            return self.estimate_relation(sp, 0, ctx);
        }
        let left = self.estimate_join_tree(sp, n - 1, ctx);
        let mut right = self.estimate_relation(sp, n - 1, ctx);
        let right_per_call_logical = right.root.logical_rows;
        let bound_by_outer = sp.phys.rel_inl_bounds[n - 1].is_some();
        let join_max = (!bound_by_outer).then_some(left.root.rows.max(right.root.rows));
        if bound_by_outer || sp.rels[n - 1].lateral {
            let probes = self.estimate_probe_population(sp, n - 1, left.root.rows, &right.root);
            repeat_inner(&mut right, left.root.rows, left.root.rows, probes);
        }
        let physical_pairs = if bound_by_outer || sp.rels[n - 1].lateral {
            right.root.rows
        } else {
            sat_mul(left.root.rows, right.root.rows)
        };
        let logical_pairs = if bound_by_outer {
            physical_pairs
        } else {
            sat_mul(left.root.logical_rows, right_per_call_logical)
        };
        let join = &sp.joins[n - 2];
        // The join's residual ON after an ON pushdown (planner.md §3.3), else its complete ON.
        let on = sp.join_on(n - 2);
        let (rows, logical_rows) = self.estimate_join_rows(
            sp,
            join.kind,
            on.as_ref(),
            physical_pairs,
            logical_pairs,
            left.root.rows,
            right.root.rows,
            join_max,
        );
        let mut root = left.root.add(&right.root);
        root.rows = rows;
        root.logical_rows = logical_rows;
        let invocations = physical_pairs;
        if !bound_by_outer {
            root.add_unit(UNIT_NESTED_PAIR, invocations);
        }
        self.add_join_on_units(&mut root, on.as_ref(), invocations, ctx);
        EstimatedPlan::parent(root, &[&left, &right])
    }

    fn estimate_nway_join_tree(
        &self,
        sp: &SelectPlan,
        n: usize,
        ctx: Option<&EstimateCteCtx>,
    ) -> EstimatedPlan {
        if n == 1 {
            return self.estimate_relation(sp, sp.phys.relation_order[0], ctx);
        }
        let outer = self.estimate_nway_join_tree(sp, n - 1, ctx);
        let inner = self.estimate_relation(sp, sp.phys.relation_order[n - 1], ctx);
        self.estimate_nway_join_step(
            sp,
            &sp.phys.relation_order[..n],
            &sp.phys.join_steps[n - 2],
            &outer,
            &inner,
            ctx,
        )
    }

    /// The estimate of the first `n` (≥ 2) relations in physical order, given the estimate `outer`
    /// of the first `n - 1` and the estimate `inner_per_call` of one read of the last: the last join
    /// step alone. It reads only that step's and that relation's physical choices.
    fn estimate_nway_join_step(
        &self,
        sp: &SelectPlan,
        order: &[usize],
        step: &PhysicalJoinStep,
        outer: &EstimatedPlan,
        inner_per_call: &EstimatedPlan,
        ctx: Option<&EstimateCteCtx>,
    ) -> EstimatedPlan {
        let n = order.len();
        let inner_ordinal = order[n - 1];
        let bound_by_outer = sp.phys.rel_inl_bounds[inner_ordinal].is_some();
        let lateral = sp.rels[inner_ordinal].lateral;
        let probes = self.estimate_probe_population(
            sp,
            inner_ordinal,
            outer.root.rows,
            &inner_per_call.root,
        );
        let full_pairs = probes.as_ref().map_or_else(
            || sat_mul(outer.root.rows, inner_per_call.root.rows),
            |p| p.delivered,
        );
        let full_logical_pairs = sat_mul(outer.root.logical_rows, inner_per_call.root.logical_rows);
        let mut full_rows = full_pairs;
        let mut full_logical_rows = if bound_by_outer {
            full_pairs
        } else {
            full_logical_pairs
        };
        // Each join's residual ON after an ON pushdown (planner.md §3.3), else its complete ON.
        let join_ons: Vec<_> = step
            .on_indices
            .iter()
            .filter_map(|&i| sp.join_on(i))
            .collect();
        if !bound_by_outer {
            let join_max = Some(outer.root.rows.max(inner_per_call.root.rows));
            for on in &join_ons {
                let selectivity = self.estimate_chain_selectivity(sp, on, join_max);
                full_rows = estimate_rows(&selectivity, full_rows);
                full_logical_rows = estimate_rows(&selectivity, full_logical_rows);
            }
        }
        if let Some(hash) = &step.hash_join {
            (full_rows, full_logical_rows) = self.cap_hash_matches(
                sp,
                order,
                hash,
                &outer.root,
                &inner_per_call.root,
                full_rows,
                full_logical_rows,
            );
        }
        let matches = full_rows;
        let step_kind = step.on_indices.iter().fold(
            if step.on_indices.is_empty() {
                JoinKind::Cross
            } else {
                JoinKind::Inner
            },
            |kind, on_index| match sp.joins[*on_index].kind {
                JoinKind::Left | JoinKind::Right | JoinKind::Full => sp.joins[*on_index].kind,
                _ => kind,
            },
        );
        if matches!(step_kind, JoinKind::Left | JoinKind::Full) {
            full_rows = full_rows.max(outer.root.rows);
            full_logical_rows = full_logical_rows.max(outer.root.logical_rows);
        }
        if matches!(step_kind, JoinKind::Right | JoinKind::Full) {
            full_rows = full_rows.max(inner_per_call.root.rows);
            full_logical_rows = full_logical_rows.max(inner_per_call.root.logical_rows);
        }

        let mut outer_calls = outer.root.rows;
        let mut delivered_rows = full_rows;
        if n == sp.rels.len()
            && sp.phys.join_pk_ordered
            && let Some(limit) = sp.limit
        {
            let target = sat_add(limit, sp.offset.unwrap_or(0));
            let post_filter_rows = sp.post_join_filter().map_or(full_rows, |filter| {
                estimate_rows(
                    &self.estimate_chain_selectivity(sp, &filter, None),
                    full_rows,
                )
            });
            if target == 0 {
                outer_calls = 0;
                delivered_rows = 0;
            } else if post_filter_rows > target && full_rows > 0 {
                outer_calls = ceil_estimate_mul_div(target, outer.root.rows, post_filter_rows)
                    .min(outer.root.rows);
                delivered_rows =
                    ceil_estimate_mul_div(outer_calls, full_rows, outer.root.rows).min(full_rows);
            }
        }

        let mut inner = inner_per_call.clone();
        let mut visited_pairs = full_pairs;
        if bound_by_outer || lateral {
            repeat_inner(&mut inner, outer_calls, outer.root.rows, probes);
            visited_pairs = inner.root.rows;
        } else if outer_calls < outer.root.rows {
            visited_pairs = ceil_estimate_mul_div(outer_calls, full_pairs, outer.root.rows);
        }

        let mut root = outer.root.add(&inner.root);
        if bound_by_outer && outer_calls >= REPEATED_PROBE_THRESHOLD {
            price_probe_floor(&mut root, &inner.root, outer_calls);
        }
        root.rows = delivered_rows;
        root.logical_rows = full_logical_rows;
        let mut invocations = visited_pairs;
        if let Some(hash) = &step.hash_join {
            // LEFT adds unmatched rows, while a streaming INNER prefix can stop early.
            invocations = matches.min(delivered_rows);
            self.add_hash_join_units(
                &mut root,
                sp,
                hash,
                inner_per_call.root.rows,
                outer_calls,
                invocations,
            );
        } else if !bound_by_outer {
            root.add_unit(UNIT_NESTED_PAIR, visited_pairs);
        }
        let on_nodes = join_ons
            .iter()
            .fold(0, |total, on| sat_add(total, on.operator_nodes()));
        root.add_unit(UNIT_OPERATOR_EVAL, sat_mul(on_nodes, invocations));
        for on in &join_ons {
            // An AND node holds no subquery, so the chain's subqueries are its conjuncts' in order.
            self.add_expression_list_subqueries(
                &mut root,
                on.conjuncts.iter().copied(),
                invocations,
                ctx,
            );
        }
        if outer.nodes.is_empty() {
            return EstimatedPlan {
                root,
                nodes: Vec::new(),
            };
        }
        EstimatedPlan::parent(root, &[outer, &inner])
    }

    /// Extend a prefix without installing its earlier access paths or join steps.
    pub(crate) fn estimate_join_search_step(
        &self,
        sp: &SelectPlan,
        order: &[usize],
        step: &PhysicalJoinStep,
        outer: &PlanEstimate,
        inner: &EstimatedPlan,
    ) -> PlanEstimate {
        // The search compares roots. Build reporting nodes only for a selected plan.
        let outer = EstimatedPlan {
            root: outer.clone(),
            nodes: Vec::new(),
        };
        self.estimate_nway_join_step(sp, order, step, &outer, inner, None)
            .root
    }

    /// One read of relation `ordinal` through its installed access path. It depends only on that
    /// relation's own physical choices.
    pub(crate) fn estimate_join_search_relation(
        &self,
        sp: &SelectPlan,
        ordinal: usize,
    ) -> EstimatedPlan {
        let mut leaf = self.estimate_relation(sp, ordinal, None);
        leaf.nodes = Vec::new();
        leaf
    }

    fn estimate_two_relation_join(
        &self,
        sp: &SelectPlan,
        ctx: Option<&EstimateCteCtx>,
    ) -> EstimatedPlan {
        let outer_ordinal = super::optimize::physical_rel_ordinal(sp, 0);
        let inner_ordinal = super::optimize::physical_rel_ordinal(sp, 1);
        let mut outer = self.estimate_relation(sp, outer_ordinal, ctx);
        let inner_per_call = self.estimate_relation(sp, inner_ordinal, ctx);
        let bound_by_outer = sp.phys.rel_inl_bounds[inner_ordinal].is_some();
        let probes = self.estimate_probe_population(
            sp,
            inner_ordinal,
            outer.root.rows,
            &inner_per_call.root,
        );
        let (full_pairs, full_logical_pairs) = if let Some(p) = &probes {
            (p.delivered, p.delivered)
        } else {
            (
                sat_mul(outer.root.rows, inner_per_call.root.rows),
                sat_mul(outer.root.logical_rows, inner_per_call.root.logical_rows),
            )
        };
        let join = &sp.joins[0];
        let on = sp.join_on(0);
        let (mut full_rows, mut full_logical_rows) = self.estimate_join_rows(
            sp,
            JoinKind::Inner,
            on.as_ref(),
            full_pairs,
            full_logical_pairs,
            outer.root.rows,
            inner_per_call.root.rows,
            (!bound_by_outer).then_some(outer.root.rows.max(inner_per_call.root.rows)),
        );

        if let Some(hash) = &sp.phys.hash_join {
            (full_rows, full_logical_rows) = self.cap_hash_matches(
                sp,
                &[outer_ordinal, inner_ordinal],
                hash,
                &outer.root,
                &inner_per_call.root,
                full_rows,
                full_logical_rows,
            );
        }
        let matches = full_rows;
        if join.kind == JoinKind::Left {
            full_rows = full_rows.max(outer.root.rows);
            full_logical_rows = full_logical_rows.max(outer.root.logical_rows);
        }
        let mut outer_calls = outer.root.rows;
        let mut delivered_rows = full_rows;
        if sp.phys.join_pk_ordered
            && let Some(limit) = sp.limit
        {
            let target = sat_add(limit, sp.offset.unwrap_or(0));
            let post_filter_rows = sp.post_join_filter().map_or(full_rows, |filter| {
                estimate_rows(
                    &self.estimate_chain_selectivity(sp, &filter, None),
                    full_rows,
                )
            });
            if target == 0 {
                outer_calls = 0;
                delivered_rows = 0;
            } else if post_filter_rows > target && full_rows > 0 {
                outer_calls = ceil_estimate_mul_div(target, outer.root.rows, post_filter_rows)
                    .min(outer.root.rows);
                delivered_rows =
                    ceil_estimate_mul_div(outer_calls, full_rows, outer.root.rows).min(full_rows);
            }
        }

        let mut inner = inner_per_call.clone();
        let mut visited_pairs = full_pairs;
        if bound_by_outer {
            repeat_inner(&mut inner, outer_calls, outer.root.rows, probes);
            visited_pairs = inner.root.rows;
        } else if outer_calls < outer.root.rows {
            visited_pairs = ceil_estimate_mul_div(outer_calls, full_pairs, outer.root.rows);
        }

        if Self::pulls_probe_driver(sp) && outer_calls < outer.root.rows {
            outer.root.rows = outer_calls;
            outer.root.units[UNIT_STORAGE_ROW_READ] = outer_calls;
            outer.nodes[0] = outer.root.clone();
        }
        let mut root = outer.root.add(&inner.root);
        if bound_by_outer && outer_calls >= REPEATED_PROBE_THRESHOLD {
            price_probe_floor(&mut root, &inner.root, outer_calls);
        }
        root.rows = delivered_rows;
        root.logical_rows = full_logical_rows;
        let mut invocations = visited_pairs;
        if let Some(hash) = &sp.phys.hash_join {
            // LEFT adds unmatched rows, while a streaming INNER prefix can stop early.
            invocations = matches.min(delivered_rows);
            self.add_hash_join_units(
                &mut root,
                sp,
                hash,
                inner_per_call.root.rows,
                outer_calls,
                invocations,
            );
        } else if !bound_by_outer {
            root.add_unit(UNIT_NESTED_PAIR, visited_pairs);
        }
        self.add_join_on_units(&mut root, on.as_ref(), invocations, ctx);
        EstimatedPlan::parent(root, &[&outer, &inner])
    }

    // Count runs of the leading sort keys over the full qualifying population (estimator.md §7).
    fn estimate_distinct_on_rows(&self, sp: &SelectPlan, input: i64) -> i64 {
        let keys = &sp.order[..sp.distinct_on];
        let input_width: usize = sp.rels.iter().map(|r| r.col_count).sum();
        let default = || input.min(estimate_pow(DEFAULT_DISTINCT_VALUES, keys.len()));
        if !sp.is_agg
            && keys
                .iter()
                .all(|SortKey { col: slot, .. }| *slot < input_width)
        {
            self.estimate_buckets(
                sp,
                &keys.iter().map(|k| k.col).collect::<Vec<_>>(),
                input,
                None,
            )
        } else {
            default()
        }
    }

    /// An exact GIN stream reads the complete posting lists, then pulls
    /// storage keys only through the LIMIT window (estimator.md §8.1).
    /// Price it here, where the complete ordering and projection are known.
    fn estimate_covering_gin(&self, sp: &SelectPlan) -> Option<PlanEstimate> {
        let [Some(bound @ ScanBound::Gin(gb))] = sp.phys.rel_bounds.as_slice() else {
            return None;
        };
        if !streaming_scan_eligible(sp) || sp.where_contradiction() {
            return None;
        }
        let rel = self.estimate_plan_rel_scope(&sp.rels[0])?;
        let filter = sp.filter.get()?;
        let operand = gin_bound_query(filter, gb)?;
        exec_scan::gin_integer_cover(sp, rel.table, gb, operand, None)?;
        // An empty containment operand requires an ordinary table scan.
        if gb.strategy == GinStrategy::Contains && estimator_known_array_len(operand)? == 0 {
            return None;
        }
        let (rows, entries, pages) =
            gin_candidate_term_estimate(Some(bound), Some(filter), &rel, self).unwrap_or_else(
                || {
                    let store = self.store_scoped(rel.db.as_deref(), &rel.table.name);
                    let selectivity = gb.structural_selectivity();
                    let rows = estimate_rows(&selectivity, store.count().unwrap_or(0));
                    let pages = gin_structural_pages(gb, &selectivity, &rel, self);
                    (rows, rows, pages)
                },
            );
        let mut scan = PlanEstimate::empty(rows);
        if let Some(limit) = sp.limit {
            scan.rows = if limit == 0 {
                0
            } else {
                rows.min(sat_add(limit, sp.offset.unwrap_or(0)))
            };
        }
        scan.add_unit(UNIT_GIN_ENTRY, entries);
        scan.add_unit(UNIT_PAGE_READ, pages);
        scan.add_unit(UNIT_STORAGE_ROW_READ, scan.rows);
        Some(scan)
    }

    pub(super) fn estimate_select_plan(
        &self,
        sp: &SelectPlan,
        ctx: Option<&EstimateCteCtx>,
    ) -> EstimatedPlan {
        self.estimate_select_plan_with_scan(sp, ctx, None, None)
    }

    /// Only trials in the original single-relation search can supply a scan
    /// and WHERE estimate. Stages after the scan still price the actual path.
    pub(super) fn estimate_select_plan_with_scan(
        &self,
        sp: &SelectPlan,
        ctx: Option<&EstimateCteCtx>,
        scan: Option<(&crate::estimator::CandidateEstimate, i64)>,
        predicate: Option<&crate::estimator::Selectivity>,
    ) -> EstimatedPlan {
        let covering = self.estimate_covering_gin(sp);
        let gin_cover = covering.is_some();
        let mut plan = if let Some(scan) = covering {
            EstimatedPlan::leaf(scan)
        } else if let Some((access, population)) = scan {
            let bound = sp.phys.rel_bounds[0].as_ref();
            let covered = self.covered_index_read(sp, 0, bound);
            let mut estimate = candidate_scan(access, population, bound, covered);
            if sp.phys.rel_bounds[0].is_none()
                && let Some(order) = &sp.phys.index_order
            {
                self.price_index_order(&mut estimate, sp, order);
            }
            EstimatedPlan::leaf(estimate)
        } else if sp.rels.is_empty() {
            // One virtual row, unless a WHERE contradiction removes it (planner.md §3.1).
            EstimatedPlan::leaf(PlanEstimate::empty(if sp.where_contradiction() {
                0
            } else {
                1
            }))
        } else {
            self.estimate_join_tree(sp, sp.rels.len(), ctx)
        };
        let mut streamed_groups = None;
        let ordered = self.estimate_ordered_existence(sp, &plan.root);
        if let Some(prefix) = &ordered {
            self.cap_streaming_scan_estimate(&mut plan, sp, prefix.input_rows);
        } else if !gin_cover
            && let Some(limit) = sp.limit
            && !sp.distinct
            && (streaming_scan_eligible(sp)
                || sp.phys.index_order.is_some()
                || sp.phys.nearest.is_some()
                || self.window_top_n_eligible(sp))
        {
            let mut target = sat_add(limit, sp.offset.unwrap_or(0));
            let computed;
            let selectivity = if predicate.is_some() {
                predicate
            } else {
                computed = sp
                    .filter
                    .get()
                    .map(|filter| self.estimate_predicate_selectivity(sp, filter, None));
                computed.as_ref()
            };
            if sp.distinct_on > 0 {
                // One survivor starts the last run. Earlier runs consume their average length.
                if limit == 0 {
                    target = 0;
                }
                let survivors = selectivity.map_or(plan.root.rows, |sel| {
                    estimate_rows(sel, plan.root.logical_rows).min(plan.root.rows)
                });
                let groups = self.estimate_distinct_on_rows(sp, survivors);
                streamed_groups = Some(target.min(groups));
                target = if target == 0 {
                    0
                } else if target > groups {
                    plan.root.rows
                } else {
                    sat_add(1, ceil_estimate_mul_div(target - 1, survivors, groups))
                };
            }
            let cap = selectivity.map_or(target, |sel| {
                required_estimate_input(sel, target, plan.root.rows, plan.root.logical_rows)
            });
            self.cap_streaming_scan_estimate(&mut plan, sp, cap);
            if sp.phys.nearest.is_some() {
                let rows = plan.root.rows;
                plan.root.add_unit(UNIT_INDEX_FETCH, rows);
                plan.root.add_unit(
                    UNIT_OPERATOR_EVAL,
                    sat_mul(sum_expr_nodes(&sp.order_exprs), rows),
                );
                plan.nodes[0] = plan.root.clone();
            }
        }
        if let Some(limit) = sp.limit
            && host_set_stream_eligible(sp)
            && !sp.where_contradiction()
        {
            // A streamed set-returning host call stops pulling at the LIMIT window (host_srf.rs).
            let target = sat_add(limit, sp.offset.unwrap_or(0));
            let cap = sp.filter.get().map_or(target, |filter| {
                required_estimate_input(
                    &self.estimate_predicate_selectivity(sp, filter, None),
                    target,
                    plan.root.rows,
                    plan.root.logical_rows,
                )
            });
            cap_host_set_estimate(&mut plan, sp, cap);
        }

        if let Some(prefix) = ordered {
            plan = EstimatedPlan::wrap(
                plan,
                prefix.filter.rows,
                prefix.filter.logical_rows,
                prefix.filter.units,
            );
        } else if gin_cover {
            // Keep the logical Filter node. Every posting key qualifies.
            let rows = plan.root.rows;
            let logical_rows = plan.root.logical_rows;
            plan = EstimatedPlan::wrap(plan, rows, logical_rows, [0; ESTIMATOR_UNIT_COUNT]);
        } else if let Some(filter) = sp.post_join_filter() {
            let input_rows = plan.root.rows;
            let computed;
            let selectivity = if let Some(sel) = predicate {
                sel
            } else {
                computed = self.estimate_chain_selectivity(sp, &filter, None);
                &computed
            };
            let logical_rows = estimate_rows(selectivity, plan.root.logical_rows);
            let rows = logical_rows.min(plan.root.rows);
            let mut local = [0; ESTIMATOR_UNIT_COUNT];
            if !matches!(sp.phys.rel_bounds.as_slice(),[Some(ScanBound::Index(b))] if b.count_only || b.fold_column.is_some())
            {
                local[UNIT_OPERATOR_EVAL] = sat_mul(filter.operator_nodes(), plan.root.rows);
                local[UNIT_VALUE_BLOCK] =
                    self.estimate_traversal_chain(sp, &filter.conjuncts, input_rows, true);
            }
            plan = EstimatedPlan::wrap(plan, rows, logical_rows, local);
            // An AND node holds no subquery, so the chain's subqueries are its conjuncts' in order.
            self.add_expression_list_subqueries(
                &mut plan.root,
                filter.conjuncts.iter().copied(),
                input_rows,
                ctx,
            );
            plan.nodes[0] = plan.root.clone();
        }

        if sp.is_agg {
            let input_rows = plan.root.rows;
            let conditional = self.conditional_groups(sp, input_rows);
            let mut rows = 0;
            let mut local = [0; ESTIMATOR_UNIT_COUNT];
            for set in &sp.group_sets {
                let independent;
                let keys = if sp.group_sets.len() == 1 {
                    independent = self.independent_group_keys(sp);
                    &independent
                } else {
                    &set.key_cols
                };
                let groups = conditional.as_ref().map_or_else(
                    || self.estimate_buckets(sp, keys, input_rows, None),
                    |c| c.groups,
                );
                rows = sat_add(rows, groups);
                if !keys.is_empty() {
                    local[UNIT_STATE_ENTRY] = sat_add(local[UNIT_STATE_ENTRY], groups);
                }
                for &k in &set.key_cols {
                    local[UNIT_HASH_KEY] = sat_add(
                        local[UNIT_HASH_KEY],
                        self.estimate_payload(sp, k, input_rows, UNIT_HASH_KEY),
                    );
                }
                for agg in sp.agg_specs.iter().filter(|agg| agg.distinct) {
                    let entries = if let Some(RExpr::Column(k)) = &agg.operand {
                        let mut joint = keys.clone();
                        joint.push(*k);
                        local[UNIT_HASH_KEY] = sat_add(
                            local[UNIT_HASH_KEY],
                            self.estimate_payload(sp, *k, input_rows, UNIT_HASH_KEY),
                        );
                        self.estimate_buckets(sp, &joint, input_rows, Some(*k))
                    } else {
                        input_rows.min(sat_mul(groups, DEFAULT_DISTINCT_VALUES))
                    };
                    local[UNIT_STATE_ENTRY] = sat_add(local[UNIT_STATE_ENTRY], entries);
                }
            }
            let group_rows = rows;
            let mut logical_rows = rows;
            local[UNIT_OPERATOR_EVAL] = sat_mul(sum_expr_nodes(&sp.group_exprs), input_rows);
            for agg in &sp.agg_specs {
                if let Some(e) = &agg.operand {
                    local[UNIT_VALUE_BLOCK] = sat_add(
                        local[UNIT_VALUE_BLOCK],
                        self.estimate_aggregate_traversal(sp, e, input_rows),
                    );
                }
                if let Some(e) = &agg.filter {
                    local[UNIT_VALUE_BLOCK] = sat_add(
                        local[UNIT_VALUE_BLOCK],
                        self.estimate_traversal(sp, e, input_rows),
                    );
                }
                let mut nodes = sat_add(
                    estimator_operator_nodes(agg.operand.as_ref()),
                    estimator_operator_nodes(agg.filter.as_ref()),
                );
                if let Some(hypo) = &agg.hypo {
                    nodes = sat_add(nodes, sum_expr_nodes(&hypo.keys));
                }
                if let Some(order) = &agg.order {
                    nodes = sat_add(nodes, sum_expr_nodes(&order.keys));
                }
                local[UNIT_OPERATOR_EVAL] =
                    sat_add(local[UNIT_OPERATOR_EVAL], sat_mul(nodes, input_rows));
                let fraction = agg.osa.as_ref().and_then(|osa| osa.frac.as_ref());
                local[UNIT_OPERATOR_EVAL] = sat_add(
                    local[UNIT_OPERATOR_EVAL],
                    sat_mul(estimator_operator_nodes(fraction), rows),
                );
                local[UNIT_OPERATOR_EVAL] = sat_add(
                    local[UNIT_OPERATOR_EVAL],
                    sat_mul(sum_expr_nodes(&agg.direct), rows),
                );
            }
            let visits = if matches!(sp.phys.rel_bounds.as_slice(), [Some(ScanBound::Index(b))] if b.count_only)
            {
                sat_add(input_rows, 31) / 32
            } else {
                input_rows
            };
            local[UNIT_AGGREGATE_ACCUMULATE] = sat_mul(visits, sp.agg_specs.len() as i64);
            if let Some(having) = &sp.having {
                local[UNIT_OPERATOR_EVAL] = sat_add(
                    local[UNIT_OPERATOR_EVAL],
                    sat_mul(estimator_operator_nodes(Some(having)), rows),
                );
                rows = conditional.and_then(|c| c.passing).unwrap_or_else(|| {
                    estimate_rows(&estimator_predicate_selectivity(Some(having)), rows)
                });
                logical_rows = rows;
            }
            plan = EstimatedPlan::wrap(plan, rows, logical_rows, local);
            self.add_expression_list_subqueries(&mut plan.root, &sp.group_exprs, input_rows, ctx);
            for agg in &sp.agg_specs {
                self.add_expression_subqueries(
                    &mut plan.root,
                    agg.operand.as_ref(),
                    input_rows,
                    ctx,
                );
                self.add_expression_subqueries(
                    &mut plan.root,
                    agg.filter.as_ref(),
                    input_rows,
                    ctx,
                );
                if let Some(hypo) = &agg.hypo {
                    self.add_expression_list_subqueries(
                        &mut plan.root,
                        &hypo.keys,
                        input_rows,
                        ctx,
                    );
                }
                if let Some(order) = &agg.order {
                    self.add_expression_list_subqueries(
                        &mut plan.root,
                        &order.keys,
                        input_rows,
                        ctx,
                    );
                }
                self.add_expression_subqueries(
                    &mut plan.root,
                    agg.osa.as_ref().and_then(|osa| osa.frac.as_ref()),
                    group_rows,
                    ctx,
                );
                self.add_expression_list_subqueries(&mut plan.root, &agg.direct, group_rows, ctx);
            }
            self.add_expression_subqueries(&mut plan.root, sp.having.as_ref(), group_rows, ctx);
            plan.nodes[0] = plan.root.clone();
        }

        if sp.has_window {
            let rows = plan.root.rows;
            let mut nodes = sum_expr_nodes(&sp.window_keys);
            for spec in &sp.window_specs {
                nodes = sat_add(nodes, sum_expr_nodes(&spec.args));
                nodes = sat_add(nodes, estimator_operator_nodes(spec.filter.as_ref()));
                if let Some(RExpr::HostFunc { cost, .. }) = spec.host.as_deref() {
                    // A host window function charges its declared cost per row, counted as
                    // operator_eval as a host call's cost is (host_window.rs).
                    nodes = sat_add(nodes, *cost);
                }
            }
            let mut local = [0; ESTIMATOR_UNIT_COUNT];
            local[UNIT_OPERATOR_EVAL] = sat_mul(nodes, rows);
            local[UNIT_WINDOW_RESULT] = sat_mul(rows, sp.window_specs.len() as i64);
            let logical_rows = plan.root.logical_rows;
            plan = EstimatedPlan::wrap(plan, rows, logical_rows, local);
            self.add_expression_list_subqueries(&mut plan.root, &sp.window_keys, rows, ctx);
            for spec in &sp.window_specs {
                self.add_expression_list_subqueries(&mut plan.root, &spec.args, rows, ctx);
                self.add_expression_subqueries(&mut plan.root, spec.filter.as_ref(), rows, ctx);
            }
            plan.nodes[0] = plan.root.clone();
        }

        let mut distinct_input_rows = None;
        if sp.distinct {
            distinct_input_rows = Some(plan.root.rows);
            let mut local = [0; ESTIMATOR_UNIT_COUNT];
            let globals: Vec<usize> = sp
                .projections
                .iter()
                .filter_map(|p| match p {
                    RExpr::Column(k) => Some(*k),
                    _ => None,
                })
                .collect();
            let rows = if !sp.is_agg && !globals.is_empty() && globals.len() == sp.projections.len()
            {
                for &k in &globals {
                    local[UNIT_HASH_KEY] = sat_add(
                        local[UNIT_HASH_KEY],
                        self.estimate_payload(sp, k, plan.root.rows, UNIT_HASH_KEY),
                    );
                }
                self.estimate_buckets(sp, &globals, plan.root.rows, None)
            } else {
                plan.root
                    .rows
                    .min(estimate_pow(DEFAULT_DISTINCT_VALUES, sp.projections.len()))
            };
            local[UNIT_STATE_ENTRY] = rows;
            plan = EstimatedPlan::wrap(plan, rows, rows, local);
        }

        let order_elided = sp.phys.pk_ordered
            || sp.phys.index_order.is_some()
            || sp.phys.nearest.is_some()
            || sp.phys.join_pk_ordered;
        if !sp.order.is_empty() && !order_elided {
            let mut local = [0; ESTIMATOR_UNIT_COUNT];
            local[UNIT_ORDER_WORK] = sat_mul(order_units(sp), plan.root.rows);
            if !sp.is_agg {
                for k in &sp.order {
                    if k.collation.is_none() {
                        local[UNIT_SORT_KEY] = sat_add(
                            local[UNIT_SORT_KEY],
                            self.estimate_payload(sp, k.col, plan.root.rows, UNIT_SORT_KEY),
                        );
                    }
                }
            }
            local[UNIT_OPERATOR_EVAL] = sat_mul(sum_expr_nodes(&sp.order_exprs), plan.root.rows);
            let rows = plan.root.rows;
            let logical_rows = plan.root.logical_rows;
            plan = EstimatedPlan::wrap(plan, rows, logical_rows, local);
            self.add_expression_list_subqueries(&mut plan.root, &sp.order_exprs, rows, ctx);
            plan.nodes[0] = plan.root.clone();
        }

        if sp.distinct_on > 0 {
            let rows = streamed_groups
                .unwrap_or_else(|| self.estimate_distinct_on_rows(sp, plan.root.rows));
            plan = EstimatedPlan::wrap(plan, rows, rows, [0; ESTIMATOR_UNIT_COUNT]);
        }

        if sp.limit.is_some() || sp.offset.is_some() {
            let rows = estimate_window_rows(plan.root.rows, sp.limit, sp.offset);
            plan = EstimatedPlan::wrap(plan, rows, rows, [0; ESTIMATOR_UNIT_COUNT]);
        }

        let projection_rows = distinct_input_rows.unwrap_or(plan.root.rows);
        plan.add_root_unit(
            UNIT_OPERATOR_EVAL,
            sat_mul(sum_expr_nodes(&sp.projections), projection_rows),
        );
        if !sp.is_agg {
            for p in &sp.projections {
                plan.add_root_unit(
                    UNIT_VALUE_BLOCK,
                    self.estimate_traversal(sp, p, projection_rows),
                );
            }
        }
        self.add_expression_list_subqueries(&mut plan.root, &sp.projections, projection_rows, ctx);
        plan.add_root_unit(UNIT_ROW_PRODUCED, plan.root.rows);
        plan.nodes[0] = plan.root.clone();
        plan
    }

    pub(crate) fn estimate_select_plan_cost(&self, sp: &SelectPlan) -> i64 {
        self.estimate_select_plan(sp, None).root.cost()
    }

    fn estimate_values_plan(
        &self,
        plan: &ValuesPlan,
        ctx: Option<&EstimateCteCtx>,
    ) -> EstimatedPlan {
        let mut estimate = PlanEstimate::empty(plan.rows.len() as i64);
        for row in &plan.rows {
            estimate.add_unit(UNIT_OPERATOR_EVAL, sum_expr_nodes(row));
            self.add_expression_list_subqueries(&mut estimate, row, 1, ctx);
        }
        estimate.add_unit(UNIT_ROW_PRODUCED, estimate.rows);
        EstimatedPlan::leaf(estimate)
    }

    fn estimate_set_op_plan(
        &self,
        plan: &SetOpPlan,
        ctx: Option<&EstimateCteCtx>,
    ) -> EstimatedPlan {
        let lhs = self.estimate_query_plan(&plan.lhs, ctx);
        let rhs = self.estimate_query_plan(&plan.rhs, ctx);
        let mut rows = sat_add(lhs.root.rows, rhs.root.rows);
        if !plan.all {
            rows = match plan.op {
                SetOpKind::Union => rows.min(estimate_pow(
                    DEFAULT_DISTINCT_VALUES,
                    plan.column_types.len(),
                )),
                SetOpKind::Intersect => {
                    scale_ceil(lhs.root.rows.min(rhs.root.rows), SELECTIVITY_OPAQUE)
                }
                SetOpKind::Except => scale_ceil(lhs.root.rows, SELECTIVITY_OPAQUE),
            };
        }
        let mut root = lhs.root.add(&rhs.root);
        root.rows = rows;
        root.logical_rows = rows;
        let mut out = EstimatedPlan::parent(root, &[&lhs, &rhs]);
        if !plan.order.is_empty() {
            let rows = out.root.rows;
            let logical_rows = out.root.logical_rows;
            out = EstimatedPlan::wrap(out, rows, logical_rows, [0; ESTIMATOR_UNIT_COUNT]);
        }
        if plan.limit.is_some() || plan.offset.is_some() {
            rows = estimate_window_rows(out.root.rows, plan.limit, plan.offset);
            out = EstimatedPlan::wrap(out, rows, rows, [0; ESTIMATOR_UNIT_COUNT]);
        }
        out
    }

    pub(super) fn estimate_with_plan(
        &self,
        plan: &WithPlan,
        inherited: Option<&EstimateCteCtx>,
        native: bool,
    ) -> EstimatedPlan {
        let mut ctx = match inherited {
            Some(inherited) => {
                let base = inherited.base.min(plan.inherited_len);
                let count = plan.inherited_len - base;
                assert!(
                    count <= inherited.bodies.len(),
                    "invalid inherited CTE estimate prefix"
                );
                EstimateCteCtx {
                    base,
                    modes: inherited.modes[..count].to_vec(),
                    bodies: inherited.bodies[..count].to_vec(),
                }
            }
            None => EstimateCteCtx {
                base: plan.inherited_len,
                modes: Vec::new(),
                bodies: Vec::new(),
            },
        };
        ctx.modes.extend_from_slice(&plan.modes);
        ctx.bodies.reserve(plan.bindings.len());
        let mut definition_nodes = Vec::new();
        let mut binding_contribution = PlanEstimate::empty(0);
        for (index, binding) in plan.bindings.iter().enumerate() {
            let body = match &binding.source {
                // An expanded native definition can be metadata only. Its
                // physical producer is estimated at the reference.
                CteSource::Query(_) if native && binding.expanded.get() => {
                    EstimatedPlan::leaf(PlanEstimate::empty(0))
                }
                CteSource::Query(query) => self.estimate_query_plan(query, Some(&ctx)),
                CteSource::Dml(_) => EstimatedPlan::leaf(PlanEstimate::empty(0)),
            };
            let mode = plan.modes.get(index).copied().unwrap_or(CteMode::Inline);
            let mut cte_estimate = PlanEstimate::empty(body.root.rows);
            if mode == CteMode::Materialize && binding.refs.get() > 0 {
                cte_estimate = body.root.clone();
                binding_contribution = binding_contribution.add(&body.root);
            }
            definition_nodes.push(cte_estimate);
            // A body planned at its reference is estimated there (planner.md §3.4).
            if matches!(binding.source, CteSource::Query(_)) && !binding.expanded.get() {
                definition_nodes.extend(body.nodes.iter().cloned());
            }
            ctx.bodies.push(body);
        }
        let body = self.estimate_query_plan(&plan.body, Some(&ctx));
        let mut root = binding_contribution.add(&body.root);
        root.rows = body.root.rows;
        root.logical_rows = body.root.logical_rows;
        let mut nodes = vec![root.clone()];
        nodes.extend(definition_nodes);
        nodes.extend(body.nodes);
        EstimatedPlan { root, nodes }
    }

    pub(crate) fn estimate_query_plan(
        &self,
        plan: &QueryPlan,
        ctx: Option<&EstimateCteCtx>,
    ) -> EstimatedPlan {
        match plan {
            QueryPlan::Select(select) => self.estimate_select_plan(select, ctx),
            // Keep the set-op and VALUES estimate buffers out of every recursive
            // WITH frame as the unit vector grows (cost.md §7.1).
            QueryPlan::SetOp(set_op) => outline(|| self.estimate_set_op_plan(set_op, ctx)),
            QueryPlan::Values(values) => outline(|| self.estimate_values_plan(values, ctx)),
            QueryPlan::With(with) => self.estimate_with_plan(with, ctx, false),
        }
    }

    fn estimate_mutation_scan(
        &self,
        table: &Table,
        db: Option<&str>,
        filter: Option<&RExpr>,
        ctx: Option<&EstimateCteCtx>,
    ) -> EstimatedPlan {
        let rel = ScopeRel {
            label: table.name.to_string(),
            table,
            offset: 0,
            qualifier_only: false,
            view: None,
            base: false,
            cte: None,
            db: db.map(str::to_owned),
            layer: None,
            presence: RowPresence::Always,
            row_names: None,
            join_hidden: None,
        };
        let contradiction = where_contradicts(filter);
        let mutation = self.plan_mutation_scan(db, table, filter, contradiction);
        let mut scan = EstimatedPlan::leaf(estimate_selected_scan(
            mutation.bound.as_ref(),
            filter,
            &rel,
            self,
        ));
        if contradiction {
            // A WHERE contradiction reads no relation (planner.md §3.1): the target scan estimates
            // zero, so the Filter above it runs over no row and only its uncorrelated subqueries
            // remain.
            scan = EstimatedPlan::leaf(PlanEstimate::empty(0));
        }
        let Some(filter) = filter else {
            return scan;
        };
        let logical_rows = estimate_rows(
            &estimator_predicate_selectivity(Some(filter)),
            scan.root.logical_rows,
        );
        let rows = logical_rows.min(scan.root.rows);
        let mut local = [0; ESTIMATOR_UNIT_COUNT];
        local[UNIT_OPERATOR_EVAL] = sat_mul(estimator_operator_nodes(Some(filter)), scan.root.rows);
        let invocation_rows = scan.root.rows;
        let mut plan = EstimatedPlan::wrap(scan, rows, logical_rows, local);
        self.add_expression_subqueries(&mut plan.root, Some(filter), invocation_rows, ctx);
        plan.nodes[0] = plan.root.clone();
        plan
    }

    /// Estimate a MERGE (spec/design/estimator.md §9.4): the source plan; the target probe — the
    /// UPDATE/DELETE scan estimate of the join condition, its join-condition filter included —
    /// repeated once per estimated source row, as an index-nested-loop inner; and the full target
    /// scan of NOT MATCHED BY SOURCE. The matching loop delivers the repeated probe's matched rows;
    /// the Merge root sums its children and estimates one action per source row plus one per scanned
    /// not-matched-by-source row.
    fn estimate_merge(
        &self,
        m: &Merge,
        visible: &[&CteBinding],
        ctx: Option<&EstimateCteCtx>,
    ) -> Result<EstimatedPlan> {
        let mut m = m.clone();
        let mv = self.merge_target(&mut m)?;
        let m = &m;
        let table = self.merge_table(m);
        let plan =
            self.plan_merge_detached(m, table, mv.as_ref(), visible, &mut ParamTypes::default())?;
        let source = self.estimate_query_plan(plan.source(), ctx);
        let source_rows = source.root.rows;
        let (nested, hashed) = self.estimate_merge_loop(
            table,
            m.db.as_deref(),
            &source,
            plan.on(),
            plan.probe(),
            plan.hash(),
            ctx,
        );
        let matching = match (plan.hash(), hashed) {
            (Some(_), Some(hashed)) => hashed,
            _ => nested,
        };
        let mut root = matching.root.clone();
        root.rows = source_rows;
        root.logical_rows = source_rows;
        if plan.has_by_source() {
            let full =
                self.estimate_mutation_scan(table, m.db.as_deref(), plan.target_filter(), ctx);
            root = root.add(&full.root);
            root.rows = sat_add(source_rows, full.root.rows);
            root.logical_rows = root.rows;
            root.add_unit(UNIT_ROW_WRITE, root.rows);
            return Ok(EstimatedPlan::parent(root, &[&matching, &full]));
        }
        root.add_unit(UNIT_ROW_WRITE, root.rows);
        Ok(EstimatedPlan::parent(root, &[&matching]))
    }

    /// The MERGE matching loop's two estimates (estimator.md §9.4) over the source estimate `source`:
    /// the nested loop — the probe `P` (the selected scan with the complete join condition as its
    /// WHERE) repeated per source row — and, given `hash` keys, the hash join — one full scan plus
    /// the hash build over its rows, the probe per source row and per matched pair, and the join
    /// condition per matched pair. Each is the loop node over `[source, scan]`.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn estimate_merge_loop(
        &self,
        table: &Table,
        db: Option<&str>,
        source: &EstimatedPlan,
        on: &RExpr,
        probe: &RExpr,
        hash: Option<&HashJoinPlan>,
        ctx: Option<&EstimateCteCtx>,
    ) -> (EstimatedPlan, Option<EstimatedPlan>) {
        let source_rows = source.root.rows;
        let per = self.estimate_mutation_scan(table, db, Some(probe), ctx);
        let probes = per.root.repeated(source_rows);
        let probe_scan = EstimatedPlan::leaf(per.nodes[1].repeated(source_rows));
        let mut loop_root = source.root.add(&probes);
        loop_root.rows = probes.rows;
        loop_root.logical_rows = probes.logical_rows;
        let nested = EstimatedPlan::parent(loop_root, &[source, &probe_scan]);
        let hashed = hash.map(|hash| {
            let rel = ScopeRel {
                label: table.name.to_string(),
                table,
                offset: 0,
                qualifier_only: false,
                view: None,
                base: false,
                cte: None,
                db: db.map(str::to_owned),
                layer: None,
                presence: RowPresence::Always,
                row_names: None,
                join_hidden: None,
            };
            // Each key's width is its target column's: the type's fixed width, else the column's
            // analyzed average width, else the default variable-width key (§8.4).
            let (work, framed_bytes) = hash
                .keys
                .iter()
                .map(|key| match key.ty.peel_width() {
                    w if w > 0 => w as i64,
                    _ => current_column_statistics(&rel, key.right, self)
                        .and_then(|statistics| statistics.average_width)
                        .unwrap_or(DEFAULT_VARIABLE_KEY_BYTES)
                        .max(1),
                })
                .fold((0, 0), |(work, framed), width| {
                    (
                        sat_add(work, hash_join_work(width)),
                        sat_add(framed, sat_add(4, width)),
                    )
                });
            let scan = per.nodes[1].clone();
            let matched = probes.rows;
            let mut root = source.root.add(&scan);
            root.add_unit(UNIT_HASH_BUILD, sat_mul(scan.rows, work));
            root.add_unit(
                UNIT_HASH_PROBE,
                sat_add(
                    sat_mul(source_rows, work),
                    sat_mul(matched, hash_join_work(framed_bytes)),
                ),
            );
            root.add_unit(
                UNIT_OPERATOR_EVAL,
                sat_mul(estimator_operator_nodes(Some(on)), matched),
            );
            root.rows = matched;
            root.logical_rows = probes.logical_rows;
            EstimatedPlan::parent(root, &[source, &EstimatedPlan::leaf(scan)])
        });
        (nested, hashed)
    }

    /// Build the pre-order estimate stream consumed by the EXPLAIN renderer.
    pub(crate) fn estimate_explain(&self, inner: &Statement) -> Result<Vec<PlanEstimate>> {
        if let Statement::With(wq) = inner
            && with_has_dml(wq)
        {
            return self.estimate_explain_with_dml(wq);
        }
        self.estimate_explain_scoped(inner, &[], None)
    }

    fn estimate_explain_scoped(
        &self,
        inner: &Statement,
        bindings: &[CteBinding],
        ctx: Option<&EstimateCteCtx>,
    ) -> Result<Vec<PlanEstimate>> {
        let visible: Vec<&CteBinding> = bindings.iter().collect();
        let plan = match inner {
            Statement::Insert(insert) => {
                // A write through an updatable view estimates its base-table statement (§15.5).
                let mut insert = insert.clone();
                self.rewrite_insert_target(&mut insert)?;
                let insert = &insert;
                if self
                    .table_scoped(insert.db.as_deref(), &insert.table)
                    .is_none()
                {
                    return Err(EngineError::new(
                        SqlState::UndefinedTable,
                        format!("table does not exist: {}", insert.table),
                    )
                    .at_target(insert.table_pos.0));
                }
                let source = match &insert.source {
                    InsertSource::Query(source) => {
                        let mut ptypes = ParamTypes::default();
                        let query = self.plan_query(source, None, &visible, &mut ptypes)?;
                        self.estimate_query_plan(&query, ctx)
                    }
                    InsertSource::Values(rows) => {
                        EstimatedPlan::leaf(PlanEstimate::empty(rows.len() as i64))
                    }
                };
                let mut root = source.root.clone();
                root.add_unit(UNIT_ROW_WRITE, root.rows);
                EstimatedPlan::parent(root, &[&source])
            }
            Statement::Update(update) => {
                let mut update = update.clone();
                let vw = self.rewrite_update_target(&mut update)?;
                let update = &update;
                let table = self
                    .table_scoped(update.db.as_deref(), &update.table)
                    .ok_or_else(|| {
                        EngineError::new(
                            SqlState::UndefinedTable,
                            format!("table does not exist: {}", update.table),
                        )
                        .at_target(update.table_pos.0)
                    })?;
                let (filter, _) =
                    self.explain_update_target(table, update, &visible, vw.as_ref())?;
                let scan =
                    self.estimate_mutation_scan(table, update.db.as_deref(), filter.as_ref(), ctx);
                let mut root = scan.root.clone();
                root.add_unit(UNIT_ROW_WRITE, root.rows);
                EstimatedPlan::parent(root, &[&scan])
            }
            Statement::Delete(delete) => {
                let mut delete = delete.clone();
                let vw = self.rewrite_delete_target(&mut delete)?;
                let delete = &delete;
                let table = self
                    .table_scoped(delete.db.as_deref(), &delete.table)
                    .ok_or_else(|| {
                        EngineError::new(
                            SqlState::UndefinedTable,
                            format!("table does not exist: {}", delete.table),
                        )
                        .at_target(delete.table_pos.0)
                    })?;
                let (filter, _) =
                    self.explain_delete_target(table, delete, &visible, vw.as_ref())?;
                let scan =
                    self.estimate_mutation_scan(table, delete.db.as_deref(), filter.as_ref(), ctx);
                let mut root = scan.root.clone();
                root.add_unit(UNIT_ROW_WRITE, root.rows);
                EstimatedPlan::parent(root, &[&scan])
            }
            Statement::Merge(merge) => self.estimate_merge(merge, &visible, ctx)?,
            _ => self.estimate_query_plan(&self.plan_explain_inner(inner)?, None),
        };
        Ok(plan.nodes)
    }

    fn estimate_explain_with_dml(&self, wq: &WithQuery) -> Result<Vec<PlanEstimate>> {
        let (bindings, modes, primary_plan) =
            self.plan_explain_with_dml(wq, &mut ParamTypes::default())?;
        let mut ctx = EstimateCteCtx {
            base: 0,
            modes: modes.clone(),
            bodies: Vec::with_capacity(bindings.len()),
        };
        let mut definition_nodes = Vec::new();
        let mut contribution = PlanEstimate::empty(0);
        for (i, binding) in bindings.iter().enumerate() {
            let body = match &binding.source {
                CteSource::Query(query) => self.estimate_query_plan(query, Some(&ctx)),
                CteSource::Dml(dm) => {
                    let stmt = match &dm.stmt {
                        DmStmt::Insert(v) => Statement::Insert((**v).clone()),
                        DmStmt::Update(v) => Statement::Update((**v).clone()),
                        DmStmt::Delete(v) => Statement::Delete((**v).clone()),
                        DmStmt::Merge(v) => Statement::Merge((**v).clone()),
                    };
                    let nodes = self.estimate_explain_scoped(&stmt, &bindings[..i], Some(&ctx))?;
                    EstimatedPlan {
                        root: nodes[0].clone(),
                        nodes,
                    }
                }
            };
            let mut cte_estimate = PlanEstimate::empty(body.root.rows);
            if matches!(binding.source, CteSource::Dml(_))
                || modes[i] == CteMode::Materialize && binding.refs.get() > 0
            {
                cte_estimate = body.root.clone();
                contribution = contribution.add(&body.root);
            }
            definition_nodes.push(cte_estimate);
            if !binding.at_reference {
                definition_nodes.extend(body.nodes.iter().cloned());
            }
            ctx.bodies.push(body);
        }
        let primary = if let Some(plan) = primary_plan {
            self.estimate_query_plan(&plan, Some(&ctx))
        } else {
            let stmt = match &wq.body {
                CteBody::Insert(v) => Statement::Insert((**v).clone()),
                CteBody::Update(v) => Statement::Update((**v).clone()),
                CteBody::Delete(v) => Statement::Delete((**v).clone()),
                CteBody::Merge(v) => Statement::Merge((**v).clone()),
                CteBody::Query(_) => unreachable!("a query primary was planned above"),
            };
            let nodes = self.estimate_explain_scoped(&stmt, &bindings, Some(&ctx))?;
            EstimatedPlan {
                root: nodes[0].clone(),
                nodes,
            }
        };
        let mut root = contribution.add(&primary.root);
        root.rows = primary.root.rows;
        root.logical_rows = primary.root.logical_rows;
        let mut nodes = vec![root];
        nodes.extend(definition_nodes);
        nodes.extend(primary.nodes);
        Ok(nodes)
    }
}
