//! Physical / access-path selection — Stage 3 of the planner (spec/design/planner.md §4). The
//! `optimize_select` pass runs after the resolve half has built the logical plan (`plan_select`,
//! planner.rs) and applies each optimization as a DISCRETE RULE: one function owning its gate (the
//! structural pattern it requires) and its action (the `plan.phys` fields it sets). A rule that
//! does not fire leaves its fields defaulted — the executor then takes the always-correct
//! unoptimized path (full scan, eager sort). The pattern-matching MECHANISMS the rules call
//! (`detect_scan_bound`, `detect_inl_bound`, `order_satisfied_by_pk`, `order_satisfied_by_index`)
//! live in access_encode.rs — they also serve UPDATE/DELETE planning and exec-time eligibility,
//! so they are machinery, not rules. Mirrors impl/go optimize.go.

use super::*;
use crate::estimator_constants::JOIN_DP_LIMIT;
use std::rc::Rc;

pub(crate) fn physical_rel_ordinal(plan: &SelectPlan, position: usize) -> usize {
    if plan.phys.relation_order.len() == plan.rels.len() {
        plan.phys.relation_order[position]
    } else {
        position
    }
}

fn relation_columns(plan: &SelectPlan, ordinal: usize) -> (usize, usize) {
    let rel = &plan.rels[ordinal];
    (rel.offset, rel.offset + rel.col_count)
}

impl SelectPlan {
    /// A WHERE-derived host probe prunes rows before a join's ON can raise.
    pub(crate) fn safe_join_ons(&self) -> bool {
        self.joins
            .iter()
            .all(|j| j.on.as_ref().is_none_or(pushdown_safe))
    }
}

// A host GiST probe from WHERE can skip rows before ON runs. Apply the
// error gate to every inventory used by the legacy and costed join rules.
fn inventory_join_scan_candidates<'a>(
    plan: &'a SelectPlan,
    rel: &ScopeRel,
    catalog: &Engine,
) -> Vec<ScanCandidate<'a>> {
    let mut candidates = inventory_scan_candidates(plan.filter.access(), rel, catalog);
    candidates.retain(|c| {
        // A WHERE that admits a NULL-extended row cannot justify hiding a
        // real match. Keep partial-index proofs separate from ON (indexes.md §9.3).
        if rel.presence.nullable()
            && plan.filter.get().is_some()
            && !c.identity.index_name.is_empty()
            && let Some(idx) = rel
                .table
                .indexes
                .iter()
                .find(|idx| idx.name == c.identity.index_name)
        {
            if matches!(idx.keys.first(), Some(IndexKey::Expr(_))) {
                return false;
            }
            if idx.predicate.is_some()
                && let Some(ri) = plan
                    .rels
                    .iter()
                    .position(|r| r.offset == rel.offset && r.col_count > 0)
                && let Some(on) = plan.pushed_filter(ri)
                && !partial_index_implied(on, rel.table, rel.offset, idx, catalog)
            {
                return false;
            }
        }
        let Some(ScanBound::Gist(g)) = &c.bound else {
            return true;
        };
        !g.comps.iter().any(|c| c.host.is_some()) || plan.safe_join_ons()
    });
    candidates
}

/// One relation's inventoried access paths, owned: each identity and the bound the executor
/// would run for it.
type OwnedCandidates = Rc<Vec<(ScanCandidateIdentity, Option<ScanBound>)>>;

/// Source-ordinal set. DP keys need no allocation. Larger queries keep
/// the full WHERE prefix without building a relation dependency matrix.
#[derive(PartialEq, Eq, Hash)]
enum ProbeSiblings {
    Mask(usize),
    Full(Vec<usize>),
}

/// Only relations sharing a top-level WHERE conjunct with the inner can
/// supply one of its bounds. Keep whole disjunctions and expressions intact.
fn where_sibling_masks(plan: &SelectPlan, scope: &Scope<'_>) -> Vec<usize> {
    if plan.rels.len() > JOIN_DP_LIMIT {
        return Vec::new();
    }
    let mut masks = vec![0; plan.rels.len()];
    let Some(filter) = plan.filter.get() else {
        return masks;
    };
    // A constant expression key need not mention any column of its table.
    for (ordinal, rel) in scope.rels.iter().enumerate() {
        if rel.table.indexes.iter().any(|index| !index.all_columns()) {
            masks[ordinal] = usize::MAX;
        }
    }
    let mut conjuncts = Vec::new();
    flatten_hash_join_conjuncts(filter, &mut conjuncts);
    let mut touched = vec![false; plan.rels.last().map_or(0, |r| r.offset + r.col_count)];
    for conjunct in conjuncts {
        touched.fill(false);
        collect_touched(conjunct, 0, &mut touched);
        let mut sources = 0;
        for (ordinal, rel) in plan.rels.iter().enumerate() {
            if touched[rel.offset..rel.offset + rel.col_count].contains(&true) {
                sources |= 1 << ordinal;
            }
        }
        for (ordinal, mask) in masks.iter_mut().enumerate() {
            if sources & (1 << ordinal) != 0 {
                *mask |= sources;
            }
        }
    }
    masks
}

/// The N-way search installs and estimates thousands of candidate states, each naming its access
/// paths by identity. An inventory is a pure function of the query, the relation and (for an
/// index-nested-loop probe) the relations joined before it, none of which the search changes, so
/// each is built once per search and its bounds cloned out.
#[derive(Default)]
struct NwayInventoryMemo<'a> {
    /// Root-only constraints and the longest prefix admitted so far.
    request: &'a [PlanStep],
    matched: usize,
    /// Precomputed in authored order. A missing ON has no dependencies.
    dependencies: Vec<Vec<usize>>,
    where_siblings: Vec<usize>,
    scan: HashMap<usize, OwnedCandidates>,
    // A fixed relation keeps the original INL bound. Its partial-index proof
    // can use both ON and WHERE, unlike a search candidate from just one source.
    fixed_inl: HashMap<usize, ScanBound>,
    inl: HashMap<(usize, Option<usize>, ProbeSiblings), OwnedCandidates>,
    /// One access only. The series is priced separately for each prefix.
    relation:
        HashMap<(usize, JoinSearchAccess, ProbeSiblings), Rc<crate::estimator::EstimatedPlan>>,
}

impl NwayInventoryMemo<'_> {
    /// A ready ON has all its siblings. The WHERE inventory depends on
    /// availability, never order, of the relevant siblings (estimator.md §10.2).
    fn probe_siblings(
        &self,
        ordinal: usize,
        on_index: Option<usize>,
        prefix: &[usize],
    ) -> ProbeSiblings {
        if on_index.is_some() {
            return ProbeSiblings::Mask(0);
        }
        if let Some(&relevant) = self.where_siblings.get(ordinal) {
            let present = prefix.iter().fold(0, |mask, &i| mask | (1 << i));
            return ProbeSiblings::Mask(present & relevant);
        }
        let mut sources = prefix.to_vec();
        sources.sort_unstable();
        ProbeSiblings::Full(sources)
    }

    fn driver_allowed(&mut self, ordinal: usize, identity: &ScanCandidateIdentity) -> bool {
        if let Some(driver) = self.request.first() {
            if !driver.accepts(ordinal, PlanMethod::Scan, identity) {
                return false;
            }
            self.matched = 1;
        }
        true
    }

    /// The ordinary scan candidates of relation `ordinal`, in inventory order.
    fn scan(&mut self, plan: &SelectPlan, scope: &Scope<'_>, ordinal: usize) -> OwnedCandidates {
        self.scan
            .entry(ordinal)
            .or_insert_with(|| {
                Rc::new(
                    inventory_join_scan_candidates(plan, &scope.rels[ordinal], scope.catalog)
                        .into_iter()
                        .map(|candidate| (candidate.identity, candidate.bound))
                        .collect(),
                )
            })
            .clone()
    }

    /// The index-nested-loop candidates of relation `ordinal` probed from the relations in
    /// `prefix`, bounded by join `on_index`'s ON, or by the WHERE when it is `None`.
    fn inl(
        &mut self,
        plan: &SelectPlan,
        scope: &Scope<'_>,
        ordinal: usize,
        on_index: Option<usize>,
        prefix: &[usize],
    ) -> OwnedCandidates {
        let siblings = self.probe_siblings(ordinal, on_index, prefix);
        self.inl
            .entry((ordinal, on_index, siblings))
            .or_insert_with(|| {
                let sibling_columns: Vec<_> = prefix
                    .iter()
                    .map(|&source| relation_columns(plan, source))
                    .collect();
                Rc::new(
                    inventory_inl_candidates(
                        plan,
                        on_index,
                        plan.filter.get().filter(|_| on_index.is_none()),
                        &scope.rels[ordinal],
                        &sibling_columns,
                        scope.catalog,
                    )
                    .into_iter()
                    .map(|candidate| (candidate.identity, candidate.bound))
                    .collect(),
                )
            })
            .clone()
    }
}

/// One inventoried access path of a single base relation, without the borrow of the filter a
/// [`ScanCandidate`] carries.
struct OwnedPipelineAccess {
    identity: ScanCandidateIdentity,
    bound: Option<ScanBound>,
    scan_order: ScanOrderCapability,
}

/// The same predicate and population apply to every trial of this base relation.
struct SingleInventory {
    access: Vec<OwnedPipelineAccess>,
    population: i64,
    filter: Option<crate::estimator::Selectivity>,
}

#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
enum JoinSearchAlgorithm {
    Inl,
    Hash,
    Nested,
}

#[derive(Clone, PartialEq, Eq, Hash)]
enum JoinSearchAccess {
    Ordinary(ScanCandidateIdentity),
    Inl {
        identity: ScanCandidateIdentity,
        on_index: Option<usize>,
    },
}

impl JoinSearchAccess {
    fn identity(&self) -> &ScanCandidateIdentity {
        match self {
            Self::Ordinary(identity) | Self::Inl { identity, .. } => identity,
        }
    }
}

#[derive(Clone)]
struct JoinSearchStep {
    algorithm: JoinSearchAlgorithm,
    on_indices: Vec<usize>,
}

#[derive(Clone)]
struct JoinSearchState {
    order: Vec<usize>,
    access: Vec<JoinSearchAccess>,
    steps: Vec<JoinSearchStep>,
    estimate: crate::estimator::PlanEstimate,
    satisfies_query_order: bool,
}

enum JoinSearchSegment {
    Island(Vec<usize>),
    Fixed(usize),
}

impl Engine {
    /// Apply the physical rules to a freshly resolved logical plan, in a FIXED order that is part
    /// of the cross-core contract (spec/design/planner.md §4): later rules read earlier rules'
    /// output — `rule_order_by_index_scan` reads `rel_bounds[0]` (`rule_scan_bounds`) and
    /// `pk_ordered` (`rule_order_by_pk_scan`); `rule_join_pk_ordered` reads `rel_bounds[0]` and
    /// `rel_inl_bounds`. `scope` is the resolve scope — the rules need the `&Table` references
    /// (and the attachment flag) the owned plan deliberately drops (`PlanRel` carries only names,
    /// so the plan outlives the scope).
    pub(crate) fn optimize_select(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        request: &[PlanStep],
    ) -> Result<()> {
        // Single-table order selection can price the prefix through DISTINCT ON.
        // Other shapes still sort and deduplicate the complete result (planner.md §4).
        if plan.distinct_on > 0 && (plan.rels.len() != 1 || plan.is_agg || plan.has_window) {
            let order = std::mem::take(&mut plan.order);
            let limit = plan.limit.take();
            let offset = plan.offset.take();
            let distinct_on = std::mem::take(&mut plan.distinct_on);
            self.optimize_select_rules(plan, scope, request)?;
            plan.order = order;
            plan.limit = limit;
            plan.offset = offset;
            plan.distinct_on = distinct_on;
        } else {
            self.optimize_select_rules(plan, scope, request)?;
        }
        if !request.is_empty() {
            plan.verify_plan_request(request)?;
        }
        Ok(())
    }

    fn optimize_select_rules(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        request: &[PlanStep],
    ) -> Result<()> {
        let single_inventory = self.rule_scan_bounds(plan, scope);
        self.rule_index_nested_loop(plan, scope);
        self.rule_hash_join(plan, scope);
        self.rule_order_by_pk_scan(plan, scope);
        self.rule_order_by_index_scan(plan, scope);
        self.rule_costed_single_relation_pipeline(plan, scope, single_inventory, request.first());
        self.rule_costed_two_relation_join(plan, scope, request)?;
        self.rule_costed_nway_join(plan, scope, request)?;
        self.rule_join_pk_ordered(plan, scope);
        self.rule_order_by_limit_top_k(plan);
        if let Some(nearest) = self.gist_nearest_plan(plan, scope) {
            plan.phys.nearest = Some(nearest);
            plan.phys.top_k = None;
        }
        Ok(())
    }

    /// Select the deterministic two-input in-memory hash operator after INL has had first refusal.
    /// The ON tree must be an AND-chain of non-trapping leaf equality/inequality comparisons, with
    /// at least one same-type bare-column equality crossing the inputs. Crossing equalities become
    /// keys in source order; the full ON remains authoritative at execution.
    fn rule_hash_join(&self, plan: &mut SelectPlan, scope: &Scope<'_>) {
        if scope.rels.len() != 2
            || plan.joins.len() != 1
            || plan.rels[0].lateral
            || plan.rels[1].lateral
            || plan.phys.rel_inl_bounds[1].is_some()
            || !matches!(plan.joins[0].kind, JoinKind::Inner | JoinKind::Left)
        {
            return;
        }
        plan.phys.hash_join = build_hash_join_plan_for_ons(plan, scope, &[0], 1, &[0], false);
    }

    fn hash_join_plan_for(
        &self,
        plan: &SelectPlan,
        scope: &Scope<'_>,
        outer: usize,
        inner: usize,
    ) -> Option<HashJoinPlan> {
        build_hash_join_plan(plan, scope, outer, inner)
    }

    /// P7's exhaustive two-base INNER/CROSS selector.
    fn rule_costed_two_relation_join(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        request: &[PlanStep],
    ) -> Result<()> {
        if scope.rels.len() != 2 || plan.rels.len() != 2 || plan.joins.len() != 1 {
            return Ok(());
        }
        // A LEFT edge or a non-base driver fixes the orientation, but a staged
        // sibling probe still competes with building the inner once.
        let reversible = matches!(plan.joins[0].kind, JoinKind::Inner | JoinKind::Cross)
            && plan
                .rels
                .iter()
                .all(|r| !r.lateral && r.srf.is_none() && r.cte.is_none() && r.derived.is_none());
        if !reversible && (plan.phys.rel_inl_bounds[1].is_none() || plan.rels[0].lateral) {
            return Ok(());
        }

        struct Candidate {
            order: [usize; 2],
            outer_identity: ScanCandidateIdentity,
            inner_identity: ScanCandidateIdentity,
            algorithm: JoinSearchAlgorithm,
            outer_bound: Option<ScanBound>,
            inner_bound: Option<ScanBound>,
            inner_inl: Option<ScanBound>,
        }

        let mut ordinary = [
            inventory_join_scan_candidates(plan, &scope.rels[0], scope.catalog),
            inventory_join_scan_candidates(plan, &scope.rels[1], scope.catalog),
        ];
        let mut candidates = Vec::new();
        for order in [[0, 1], [1, 0]]
            .into_iter()
            .take(if reversible { 2 } else { 1 })
        {
            let [outer, inner] = order;
            let has_hash = self.hash_join_plan_for(plan, scope, outer, inner).is_some();
            let outer_access = std::mem::take(&mut ordinary[outer]);
            for oc in outer_access {
                let inner_access =
                    inventory_join_scan_candidates(plan, &scope.rels[inner], scope.catalog);
                for mut ic in inner_access {
                    if has_hash {
                        candidates.push(Candidate {
                            order,
                            outer_identity: oc.identity.clone(),
                            inner_identity: ic.identity.clone(),
                            algorithm: JoinSearchAlgorithm::Hash,
                            outer_bound: None,
                            inner_bound: ic.bound.take(),
                            inner_inl: None,
                        });
                        // Rebuild the same ordinary bound for the nested alternative; ScanBound is
                        // intentionally owned, so inventory rather than cloning keeps the type flat.
                        ic =
                            inventory_join_scan_candidates(plan, &scope.rels[inner], scope.catalog)
                                .into_iter()
                                .find(|c| c.identity == ic.identity)
                                .expect("ordinary candidate identity is reproducible");
                    }
                    candidates.push(Candidate {
                        order,
                        outer_identity: oc.identity.clone(),
                        inner_identity: ic.identity,
                        algorithm: JoinSearchAlgorithm::Nested,
                        outer_bound: None,
                        inner_bound: ic.bound,
                        inner_inl: None,
                    });
                }
                for ic in inventory_inl_candidates(
                    plan,
                    Some(0),
                    plan.filter.get(),
                    &scope.rels[inner],
                    &[relation_columns(plan, outer)],
                    scope.catalog,
                ) {
                    candidates.push(Candidate {
                        order,
                        outer_identity: oc.identity.clone(),
                        inner_identity: ic.identity,
                        algorithm: JoinSearchAlgorithm::Inl,
                        outer_bound: None,
                        inner_bound: None,
                        inner_inl: ic.bound,
                    });
                }
                // Candidate outer bounds are likewise owned. Re-inventory them after structural
                // expansion and attach by identity below.
            }
            ordinary[outer] =
                inventory_join_scan_candidates(plan, &scope.rels[outer], scope.catalog);
        }
        if let Some(driver) = request.first() {
            candidates.retain(|c| driver.accepts(c.order[0], PlanMethod::Scan, &c.outer_identity));
            if candidates.is_empty() {
                return Err(unavailable_plan_step(0));
            }
            if let Some(step) = request.get(1) {
                candidates.retain(|c| {
                    let method = match c.algorithm {
                        JoinSearchAlgorithm::Inl => PlanMethod::Inl,
                        JoinSearchAlgorithm::Nested => PlanMethod::Nested,
                        JoinSearchAlgorithm::Hash => PlanMethod::Hash,
                    };
                    step.accepts(c.order[1], method, &c.inner_identity)
                });
                if candidates.is_empty() {
                    return Err(unavailable_plan_step(1));
                }
            }
        }
        candidates.sort_by(|a, b| {
            a.order
                .cmp(&b.order)
                .then_with(|| a.outer_identity.cmp(&b.outer_identity))
                .then_with(|| a.inner_identity.cmp(&b.inner_identity))
                .then_with(|| a.algorithm.cmp(&b.algorithm))
        });

        let mut winner: Option<(i64, Candidate)> = None;
        for mut candidate in candidates {
            let [outer, inner] = candidate.order;
            let mut outer_candidate =
                inventory_join_scan_candidates(plan, &scope.rels[outer], scope.catalog)
                    .into_iter()
                    .find(|c| c.identity == candidate.outer_identity)
                    .expect("outer candidate identity is reproducible");
            candidate.outer_bound = outer_candidate.bound.take();
            // A two-input permutation selects the INNER-only executor. Fixed
            // joins keep the authored executor, including LEFT null extension.
            if reversible {
                plan.phys.relation_order = candidate.order.to_vec();
            }
            plan.phys.rel_bounds = vec![None, None];
            plan.phys.rel_inl_bounds = vec![None, None];
            plan.phys.rel_bounds[outer] = candidate.outer_bound.take();
            plan.phys.rel_bounds[inner] = candidate.inner_bound.take();
            plan.phys.rel_inl_bounds[inner] = candidate.inner_inl.take();
            plan.phys.hash_join = matches!(candidate.algorithm, JoinSearchAlgorithm::Hash)
                .then(|| self.hash_join_plan_for(plan, scope, outer, inner))
                .flatten();
            plan.phys.pk_ordered = false;
            plan.phys.pk_reverse = false;
            plan.phys.index_order = None;
            plan.phys.join_pk_ordered = self.join_pk_ordered_for_candidate(plan, scope);
            plan.phys.top_k = None;
            let cost = self.estimate_select_plan_cost(plan);
            candidate.outer_bound = plan.phys.rel_bounds[outer].take();
            candidate.inner_bound = plan.phys.rel_bounds[inner].take();
            candidate.inner_inl = plan.phys.rel_inl_bounds[inner].take();
            plan.phys.hash_join = None;
            if winner.as_ref().is_none_or(|(prior, _)| cost < *prior) {
                winner = Some((cost, candidate));
            }
        }
        if let Some((_, mut selected)) = winner {
            let [outer, inner] = selected.order;
            if reversible {
                plan.phys.relation_order = selected.order.to_vec();
            }
            plan.phys.rel_bounds = vec![None, None];
            plan.phys.rel_inl_bounds = vec![None, None];
            plan.phys.rel_bounds[outer] = selected.outer_bound.take();
            plan.phys.rel_bounds[inner] = selected.inner_bound.take();
            plan.phys.rel_inl_bounds[inner] = selected.inner_inl.take();
            plan.phys.hash_join = matches!(selected.algorithm, JoinSearchAlgorithm::Hash)
                .then(|| self.hash_join_plan_for(plan, scope, outer, inner))
                .flatten();
        }
        Ok(())
    }

    /// P8's bounded deterministic N-way left-deep island search. Semantic fences remain fixed in
    /// source order; each maximal all-base INNER/CROSS run on either side is searched independently.
    fn rule_costed_nway_join(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        request: &[PlanStep],
    ) -> Result<()> {
        let n = plan.rels.len();
        if n < 3 || scope.rels.len() != n || plan.joins.len() + 1 != n {
            return Ok(());
        }
        let segments = join_search_segments(plan);
        if !segments
            .iter()
            .any(|segment| matches!(segment, JoinSearchSegment::Island(_)))
            && plan.phys.rel_inl_bounds.iter().all(Option::is_none)
        {
            return Ok(());
        }
        let legacy_access: Vec<_> = (0..n)
            .map(|ordinal| {
                let (bound, inl) = match &plan.phys.rel_inl_bounds[ordinal] {
                    Some(bound) => (Some(bound), true),
                    None => (plan.phys.rel_bounds[ordinal].as_ref(), false),
                };
                let identity = scan_bound_identity(bound);
                if inl {
                    JoinSearchAccess::Inl {
                        identity,
                        on_index: ordinal.checked_sub(1),
                    }
                } else {
                    JoinSearchAccess::Ordinary(identity)
                }
            })
            .collect();

        let memo = &mut NwayInventoryMemo {
            request,
            where_siblings: where_sibling_masks(plan, scope),
            dependencies: (0..plan.joins.len())
                .map(|i| join_on_dependencies(plan, i))
                .collect(),
            ..Default::default()
        };
        for segment in &segments {
            if let JoinSearchSegment::Fixed(ordinal) = segment
                && let Some(bound) = &plan.phys.rel_inl_bounds[*ordinal]
            {
                memo.fixed_inl.insert(*ordinal, bound.clone());
            }
        }
        let mut state = None;
        for segment in segments {
            state = match segment {
                JoinSearchSegment::Island(island) => {
                    self.search_nway_island(plan, scope, memo, state, &island)
                }
                JoinSearchSegment::Fixed(ordinal) => Some(self.append_fixed_nway_relation(
                    plan,
                    scope,
                    memo,
                    state,
                    ordinal,
                    legacy_access[ordinal].clone(),
                )),
            };
            if state.is_none() {
                if !request.is_empty() {
                    return Err(unavailable_plan_step(memo.matched));
                }
                return Ok(());
            }
        }
        let Some(winner) = state else { return Ok(()) };
        self.install_nway_state(plan, scope, memo, &winner);
        plan.phys.join_pk_ordered =
            winner.satisfies_query_order && self.join_pk_ordered_for_candidate(plan, scope);
        Ok(())
    }

    fn search_nway_island(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        memo: &mut NwayInventoryMemo<'_>,
        prefix: Option<JoinSearchState>,
        island: &[usize],
    ) -> Option<JoinSearchState> {
        if island.len() <= JOIN_DP_LIMIT {
            self.search_nway_dp(plan, scope, memo, prefix, island)
        } else {
            self.search_nway_greedy(plan, scope, memo, prefix, island)
        }
    }

    fn initial_nway_state(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        memo: &mut NwayInventoryMemo<'_>,
        ordinal: usize,
        identity: ScanCandidateIdentity,
    ) -> JoinSearchState {
        let mut state = JoinSearchState {
            order: vec![ordinal],
            access: vec![JoinSearchAccess::Ordinary(identity)],
            steps: Vec::new(),
            estimate: crate::estimator::PlanEstimate::empty(0),
            satisfies_query_order: false,
        };
        self.refresh_nway_state(plan, scope, memo, &mut state);
        state.satisfies_query_order = self.nway_driver_satisfies_order(plan, scope, ordinal);
        state
    }

    fn search_nway_dp(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        memo: &mut NwayInventoryMemo<'_>,
        prefix: Option<JoinSearchState>,
        island: &[usize],
    ) -> Option<JoinSearchState> {
        let bucket_count = (1usize << island.len()) * 2;
        let mut frontiers: Vec<Vec<JoinSearchState>> = vec![Vec::new(); bucket_count];
        let first_size = if let Some(state) = prefix {
            let index = frontier_index(0, state.satisfies_query_order);
            insert_nway_frontier(&mut frontiers[index], &state);
            0
        } else {
            for &ordinal in island {
                let identities = memo.scan(plan, scope, ordinal);
                for (identity, _) in identities.iter().cloned() {
                    if !memo.driver_allowed(ordinal, &identity) {
                        continue;
                    }
                    let state = self.initial_nway_state(plan, scope, memo, ordinal, identity);
                    let index = frontier_index(
                        nway_island_mask(&state, island),
                        state.satisfies_query_order,
                    );
                    insert_nway_frontier(&mut frontiers[index], &state);
                }
            }
            1
        };

        let mut ordinal_bits = vec![0; plan.rels.len()];
        for (i, &ordinal) in island.iter().enumerate() {
            ordinal_bits[ordinal] = 1usize << i;
        }
        for size in first_size..island.len() {
            for mask in 0usize..(1usize << island.len()) {
                if mask.count_ones() as usize != size {
                    continue;
                }
                for ordered in [false, true] {
                    let states = std::mem::take(&mut frontiers[frontier_index(mask, ordered)]);
                    for mut state in states {
                        self.expand_nway_state(
                            plan,
                            scope,
                            memo,
                            &mut state,
                            island,
                            &mut |candidate| {
                                let next_mask =
                                    mask | ordinal_bits[*candidate.order.last().unwrap()];
                                let index =
                                    frontier_index(next_mask, candidate.satisfies_query_order);
                                insert_nway_frontier(&mut frontiers[index], candidate);
                            },
                        );
                    }
                }
            }
        }

        let full_mask = (1usize << island.len()) - 1;
        let mut completed = Vec::new();
        for ordered in [false, true] {
            completed.extend(frontiers[frontier_index(full_mask, ordered)].clone());
        }
        if completed.len() <= 1 {
            return completed.pop();
        }
        completed.sort_by(compare_nway_state);
        completed
            .into_iter()
            .min_by_key(|state| self.nway_completion_cost(plan, scope, memo, state))
    }

    /// Both searches compare final plans with ORDER BY, LIMIT and the rest
    /// of the SELECT pipeline. A fence ends the island at its prefix cost.
    fn nway_completion_cost(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        memo: &mut NwayInventoryMemo<'_>,
        state: &JoinSearchState,
    ) -> i64 {
        if state.order.len() != plan.rels.len() {
            return state.estimate.cost();
        }
        self.install_nway_state(plan, scope, memo, state);
        plan.phys.join_pk_ordered =
            state.satisfies_query_order && self.join_pk_ordered_for_candidate(plan, scope);
        self.estimate_select_plan_cost(plan)
    }

    fn search_nway_greedy(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        memo: &mut NwayInventoryMemo<'_>,
        prefix: Option<JoinSearchState>,
        island: &[usize],
    ) -> Option<JoinSearchState> {
        let prefix_len = prefix.as_ref().map_or(0, |state| state.order.len());
        let mut starts = Vec::with_capacity(2);
        if let Some(state) = prefix {
            starts.push(state);
        } else {
            // One cheapest access per source. The second walk can reach a
            // selective driver whose own scan is relatively expensive.
            let mut drivers = Vec::with_capacity(island.len());
            for &ordinal in island {
                let scans = memo.scan(plan, scope, ordinal);
                if let Some(driver) = scans
                    .iter()
                    .filter_map(|(id, _)| {
                        memo.driver_allowed(ordinal, id).then(|| {
                            self.initial_nway_state(plan, scope, memo, ordinal, id.clone())
                        })
                    })
                    .min_by(compare_nway_cost)
                {
                    drivers.push(driver);
                }
            }
            drivers.sort_by(compare_nway_cost);
            let mut drivers = drivers.into_iter();
            let first = drivers.next()?;
            let rows = first.estimate.rows;
            starts.push(first);
            // The cost and structural ordering above resolves equal row counts.
            if let Some(second) = drivers
                .filter(|d| d.estimate.rows < rows || plan.pushed_filter(d.order[0]).is_some())
                .min_by_key(|d| d.estimate.rows)
            {
                starts.push(second);
            }
        }
        // Try the selective start first. Without LIMIT, remaining steps
        // and the final SELECT pipeline only add cost (§10.3).
        let mut winner: Option<(i64, JoinSearchState)> = None;
        let mut alternate = None;
        'walk: loop {
            // Retain the first selective alternative from each original walk.
            // After comparing the starts, finish only the winner's alternative.
            let original = !starts.is_empty();
            let Some(mut state) = starts.pop().or_else(|| alternate.take()) else {
                break;
            };
            let mut branch = None;
            while state.order.len() < prefix_len + island.len() {
                if plan.limit.is_none()
                    && winner
                        .as_ref()
                        .is_some_and(|(cost, _)| state.estimate.cost() > *cost)
                {
                    continue 'walk;
                }
                // The greedy continuation comparison needs all candidates in tie order.
                let mut next = Vec::new();
                self.expand_nway_state(plan, scope, memo, &mut state, island, &mut |c| {
                    next.push(c.clone())
                });
                next.sort_by(compare_nway_state);
                let (index, best) = next
                    .iter()
                    .enumerate()
                    .min_by_key(|(_, candidate)| candidate.estimate.cost())?;
                if original && branch.is_none() {
                    branch = selective_nway_extension(plan, &state, best, &next);
                }
                state = next.swap_remove(index);
            }
            if starts.is_empty() && winner.is_none() && branch.is_none() {
                return Some(state);
            }
            let cost = self.nway_completion_cost(plan, scope, memo, &state);
            if winner.as_ref().is_none_or(|(prior, best)| {
                cost < *prior || cost == *prior && compare_nway_state(&state, best).is_lt()
            }) {
                winner = Some((cost, state));
                alternate = branch;
            }
        }
        winner.map(|(_, state)| state)
    }

    fn append_fixed_nway_relation(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        memo: &mut NwayInventoryMemo<'_>,
        state: Option<JoinSearchState>,
        ordinal: usize,
        access: JoinSearchAccess,
    ) -> JoinSearchState {
        let mut alternatives = Vec::new();
        if let Some(prefix) = &state
            && matches!(access, JoinSearchAccess::Inl { .. })
        {
            // Keep the staged probe with its joint ON/WHERE proof. The other
            // candidates share the prefix and the authored edge, even for LEFT.
            let on_indices = vec![ordinal - 1];
            let has_hash = self
                .hash_join_plan_for_ons(plan, scope, &prefix.order, ordinal, &on_indices)
                .is_some();
            for (identity, _) in memo.scan(plan, scope, ordinal).iter() {
                for algorithm in [JoinSearchAlgorithm::Hash, JoinSearchAlgorithm::Nested] {
                    if algorithm == JoinSearchAlgorithm::Hash && !has_hash {
                        continue;
                    }
                    let mut candidate = prefix.clone();
                    candidate.order.push(ordinal);
                    candidate
                        .access
                        .push(JoinSearchAccess::Ordinary(identity.clone()));
                    candidate.steps.push(JoinSearchStep {
                        algorithm,
                        on_indices: on_indices.clone(),
                    });
                    candidate.satisfies_query_order = false;
                    self.refresh_nway_state(plan, scope, memo, &mut candidate);
                    alternatives.push(candidate);
                }
            }
        }
        let mut next = if let Some(mut state) = state {
            state.order.push(ordinal);
            state.access.push(access.clone());
            state.steps.push(JoinSearchStep {
                algorithm: if matches!(access, JoinSearchAccess::Inl { .. }) {
                    JoinSearchAlgorithm::Inl
                } else {
                    JoinSearchAlgorithm::Nested
                },
                on_indices: vec![ordinal - 1],
            });
            state
        } else {
            JoinSearchState {
                order: vec![ordinal],
                access: vec![access],
                steps: Vec::new(),
                estimate: crate::estimator::PlanEstimate::empty(0),
                satisfies_query_order: false,
            }
        };
        next.satisfies_query_order = false;
        self.refresh_nway_state(plan, scope, memo, &mut next);
        alternatives.into_iter().fold(next, |winner, candidate| {
            if compare_nway_cost(&candidate, &winner).is_lt() {
                candidate
            } else {
                winner
            }
        })
    }

    fn expand_nway_state(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        memo: &mut NwayInventoryMemo<'_>,
        state: &mut JoinSearchState,
        allowed: &[usize],
        offer: &mut dyn FnMut(&JoinSearchState),
    ) {
        let n = plan.rels.len();
        let mut present = vec![false; n];
        for &ordinal in &state.order {
            present[ordinal] = true;
        }
        let ready = ready_join_ons(&memo.dependencies, &present);
        let mut extensions = Vec::new();
        let mut connected = false;
        // A constrained source is the only extension to consider for this
        // position. This also admits deliberately disconnected products.
        let requested = memo.request.get(state.order.len());
        for &inner in allowed {
            if present[inner] || requested.is_some_and(|step| step.ordinal != inner) {
                continue;
            }
            let on_indices = &ready[inner];
            let mut inl_choices = Vec::new();
            for &on_index in on_indices {
                for (identity, _) in memo
                    .inl(plan, scope, inner, Some(on_index), &state.order)
                    .iter()
                {
                    inl_choices.push((identity.clone(), Some(on_index)));
                }
            }
            for (identity, _) in memo.inl(plan, scope, inner, None, &state.order).iter() {
                inl_choices.push((identity.clone(), None));
            }
            let has_hash = self
                .hash_join_plan_for_ons(plan, scope, &state.order, inner, on_indices)
                .is_some();
            connected |= has_hash || !inl_choices.is_empty();
            extensions.push((inner, inl_choices, has_hash));
        }

        // Restrict the next relation, never the algorithms for it (§10.2).
        let mut matched = false;
        // The frontier can reject a dominated extension without copying the
        // prefix. Restore the borrowed slots before pricing its sibling.
        let mut append = |plan: &mut SelectPlan,
                          memo: &mut NwayInventoryMemo<'_>,
                          inner: usize,
                          access: JoinSearchAccess,
                          algorithm: JoinSearchAlgorithm,
                          on_indices: &[usize]| {
            let estimate = state.estimate.clone();
            state.order.push(inner);
            state.access.push(access);
            state.steps.push(JoinSearchStep {
                algorithm,
                on_indices: on_indices.to_vec(),
            });
            self.refresh_nway_state(plan, scope, memo, state);
            matched = true;
            offer(state);
            state.steps.pop();
            state.access.pop();
            state.order.pop();
            state.estimate = estimate;
        };
        for (inner, mut inl_choices, has_hash) in extensions {
            if connected && !has_hash && inl_choices.is_empty() {
                continue;
            }
            let on_indices = &ready[inner];
            inl_choices.sort_by(|a, b| a.0.cmp(&b.0).then_with(|| a.1.cmp(&b.1)));
            inl_choices.dedup_by(|a, b| a.0 == b.0 && a.1 == b.1);
            for (identity, on_index) in inl_choices {
                if requested.is_some_and(|step| {
                    !step.accepts(inner, PlanMethod::Probe(on_index), &identity)
                }) {
                    continue;
                }
                append(
                    plan,
                    memo,
                    inner,
                    JoinSearchAccess::Inl { identity, on_index },
                    JoinSearchAlgorithm::Inl,
                    on_indices,
                );
            }

            let identities = memo.scan(plan, scope, inner);
            for (identity, _) in identities.iter().cloned() {
                if has_hash
                    && requested
                        .as_ref()
                        .is_none_or(|step| step.accepts(inner, PlanMethod::Hash, &identity))
                {
                    append(
                        plan,
                        memo,
                        inner,
                        JoinSearchAccess::Ordinary(identity.clone()),
                        JoinSearchAlgorithm::Hash,
                        on_indices,
                    );
                }
                if requested
                    .as_ref()
                    .is_some_and(|step| !step.accepts(inner, PlanMethod::Nested, &identity))
                {
                    continue;
                }
                append(
                    plan,
                    memo,
                    inner,
                    JoinSearchAccess::Ordinary(identity),
                    JoinSearchAlgorithm::Nested,
                    on_indices,
                );
            }
        }
        if requested.is_some() && matched {
            memo.matched = state.order.len() + 1;
        }
    }

    /// Each candidate already carries its prefix estimate. Install only the
    /// appended access and pass its order and step directly to the estimator.
    /// Reconstruct the complete physical tree only for final scoring or use.
    fn refresh_nway_state(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        memo: &mut NwayInventoryMemo<'_>,
        state: &mut JoinSearchState,
    ) {
        let last = state.order.len() - 1;
        self.install_nway_access(plan, scope, memo, state, last);
        plan.phys.join_pk_ordered = false;
        plan.phys.index_order = None;
        state.estimate = if last == 0 {
            self.estimate_join_search_relation(plan, state.order[0])
                .root
        } else {
            let step = self.nway_physical_step(plan, scope, state, last - 1);
            let access = state.access[last].clone();
            let siblings = match access {
                JoinSearchAccess::Ordinary(_) => ProbeSiblings::Mask(0),
                JoinSearchAccess::Inl { on_index, .. } => {
                    memo.probe_siblings(state.order[last], on_index, &state.order[..last])
                }
            };
            let inner = memo
                .relation
                .entry((state.order[last], access, siblings))
                .or_insert_with(|| {
                    Rc::new(self.estimate_join_search_relation(plan, state.order[last]))
                });
            self.estimate_join_search_step(plan, &state.order, &step, &state.estimate, inner)
        };
    }

    fn install_nway_access(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        memo: &mut NwayInventoryMemo<'_>,
        state: &JoinSearchState,
        position: usize,
    ) {
        let ordinal = state.order[position];
        match &state.access[position] {
            JoinSearchAccess::Ordinary(identity) => {
                plan.phys.rel_inl_bounds[ordinal] = None;
                plan.phys.rel_bounds[ordinal] = memo
                    .scan(plan, scope, ordinal)
                    .iter()
                    .find(|(candidate, _)| candidate == identity)
                    .and_then(|(_, bound)| bound.clone());
            }
            JoinSearchAccess::Inl { identity, on_index } => {
                plan.phys.rel_bounds[ordinal] = None;
                plan.phys.rel_inl_bounds[ordinal] =
                    if let Some(bound) = memo.fixed_inl.get(&ordinal) {
                        Some(bound.clone())
                    } else {
                        memo.inl(plan, scope, ordinal, *on_index, &state.order[..position])
                            .iter()
                            .find(|(candidate, _)| candidate == identity)
                            .and_then(|(_, bound)| bound.clone())
                    };
            }
        }
    }

    fn nway_physical_step(
        &self,
        plan: &SelectPlan,
        scope: &Scope<'_>,
        state: &JoinSearchState,
        position: usize,
    ) -> PhysicalJoinStep {
        let step = &state.steps[position];
        let hash_join = (step.algorithm == JoinSearchAlgorithm::Hash)
            .then(|| {
                self.hash_join_plan_for_ons(
                    plan,
                    scope,
                    &state.order[..position + 1],
                    state.order[position + 1],
                    &step.on_indices,
                )
            })
            .flatten();
        PhysicalJoinStep {
            inl_on: match &state.access[position + 1] {
                JoinSearchAccess::Inl { on_index, .. } => *on_index,
                JoinSearchAccess::Ordinary(_) => None,
            },
            on_indices: step.on_indices.clone(),
            hash_join,
        }
    }

    fn install_nway_state(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        memo: &mut NwayInventoryMemo<'_>,
        state: &JoinSearchState,
    ) {
        debug_assert_eq!(state.order.len(), plan.rels.len());
        plan.phys.relation_order.clone_from(&state.order);
        for position in 0..state.order.len() {
            self.install_nway_access(plan, scope, memo, state, position);
        }
        plan.phys.hash_join = None;
        plan.phys.join_steps = (0..state.steps.len())
            .map(|position| self.nway_physical_step(plan, scope, state, position))
            .collect();
        plan.phys.pk_ordered = false;
        plan.phys.pk_reverse = false;
        plan.phys.index_order = None;
        plan.phys.top_k = None;
    }

    fn nway_driver_satisfies_order(
        &self,
        plan: &SelectPlan,
        scope: &Scope<'_>,
        driver: usize,
    ) -> bool {
        !plan.is_agg
            && !plan.has_window
            && !plan.distinct
            && !plan.order.is_empty()
            && plan.order_exprs.is_empty()
            && plan.limit.is_some()
            && matches!(plan.phys.rel_bounds[driver], None | Some(ScanBound::Pk(_)))
            && order_satisfied_by_pk(
                scope.rels[driver].table,
                plan.rels[driver].offset,
                &plan.order,
                self,
            ) == Some(false)
    }

    fn hash_join_plan_for_ons(
        &self,
        plan: &SelectPlan,
        scope: &Scope<'_>,
        outer_relations: &[usize],
        inner: usize,
        on_indices: &[usize],
    ) -> Option<HashJoinPlan> {
        build_hash_join_plan_for_ons(plan, scope, outer_relations, inner, on_indices, true)
    }

    fn join_pk_ordered_for_candidate(&self, plan: &SelectPlan, scope: &Scope<'_>) -> bool {
        if plan.rels.len() < 2
            || scope.rels.len() != plan.rels.len()
            || plan.joins.len() + 1 != plan.rels.len()
        {
            return false;
        }
        let outer = physical_rel_ordinal(plan, 0);
        let inner = physical_rel_ordinal(plan, plan.rels.len() - 1);
        !plan.is_agg
            && !plan.has_window
            && !plan.distinct
            && !plan.order.is_empty()
            && plan.order_exprs.is_empty()
            && plan.limit.is_some()
            && plan
                .joins
                .iter()
                .all(|join| matches!(join.kind, JoinKind::Inner | JoinKind::Cross))
            && plan
                .rels
                .iter()
                .all(|r| !r.lateral && r.srf.is_none() && r.cte.is_none() && r.derived.is_none())
            && !matches!(
                plan.phys.rel_bounds[outer],
                Some(ScanBound::Index(_))
                    | Some(ScanBound::Gin(_))
                    | Some(ScanBound::Gist(_))
                    | Some(ScanBound::PkSet(_))
                    | Some(ScanBound::IndexSet(_))
            )
            && plan.phys.rel_inl_bounds[outer].is_none()
            && matches!(
                plan.phys.rel_inl_bounds[inner],
                None | Some(ScanBound::Pk(_))
                    | Some(ScanBound::Index(_))
                    | Some(ScanBound::Gin(_))
                    | Some(ScanBound::Gist(_))
            )
            && plan.order.len() <= scope.rels[outer].table.pk_indices().len()
            && order_satisfied_by_pk(
                scope.rels[outer].table,
                plan.rels[outer].offset,
                &plan.order,
                self,
            ) == Some(false)
    }
}

fn selective_nway_extension(
    plan: &SelectPlan,
    parent: &JoinSearchState,
    best: &JoinSearchState,
    next: &[JoinSearchState],
) -> Option<JoinSearchState> {
    let position = parent.order.len();
    let rows = parent.estimate.rows;
    if best.estimate.rows < rows
        || plan.pushed_filter(best.order[position]).is_some()
        || !next.iter().any(|candidate| candidate.estimate.rows < rows)
    {
        return None;
    }
    // Source ordinal is the first tie breaker among extensions of a prefix.
    // A cheaper access to the same source can disqualify a low-row access.
    next.chunk_by(|a, b| a.order[position] == b.order[position])
        .filter_map(|group| {
            group
                .iter()
                .min_by_key(|candidate| candidate.estimate.cost())
        })
        .filter(|candidate| candidate.estimate.rows < rows)
        .min_by_key(|candidate| (candidate.estimate.rows, candidate.estimate.cost()))
        .cloned()
}

fn compare_nway_cost(a: &JoinSearchState, b: &JoinSearchState) -> std::cmp::Ordering {
    a.estimate
        .cost()
        .cmp(&b.estimate.cost())
        .then_with(|| compare_nway_state(a, b))
}

fn compare_nway_state(a: &JoinSearchState, b: &JoinSearchState) -> std::cmp::Ordering {
    a.order
        .cmp(&b.order)
        .then_with(|| {
            a.access
                .iter()
                .zip(&b.access)
                .find_map(|(left, right)| {
                    let identity = left.identity().cmp(right.identity());
                    if identity != std::cmp::Ordering::Equal {
                        return Some(identity);
                    }
                    match (left, right) {
                        (
                            JoinSearchAccess::Inl { on_index: a, .. },
                            JoinSearchAccess::Inl { on_index: b, .. },
                        ) if a != b => Some(a.cmp(b)),
                        _ => None,
                    }
                })
                .unwrap_or(std::cmp::Ordering::Equal)
        })
        .then_with(|| {
            a.steps
                .iter()
                .zip(&b.steps)
                .find_map(|(left, right)| {
                    let algorithm = left.algorithm.cmp(&right.algorithm);
                    if algorithm != std::cmp::Ordering::Equal {
                        Some(algorithm)
                    } else if left.on_indices != right.on_indices {
                        Some(left.on_indices.cmp(&right.on_indices))
                    } else {
                        None
                    }
                })
                .unwrap_or(std::cmp::Ordering::Equal)
        })
}

fn nway_island_mask(state: &JoinSearchState, island: &[usize]) -> usize {
    island
        .iter()
        .enumerate()
        .fold(0usize, |mask, (position, ordinal)| {
            if state.order.contains(ordinal) {
                mask | (1usize << position)
            } else {
                mask
            }
        })
}

pub(super) fn scan_bound_identity(bound: Option<&ScanBound>) -> ScanCandidateIdentity {
    let (kind, index_name) = match bound {
        None => (ScanCandidateKind::Full, String::new()),
        Some(ScanBound::Pk(_)) => (ScanCandidateKind::Pk, String::new()),
        Some(ScanBound::Index(bound)) => (ScanCandidateKind::Btree, bound.name_key.clone()),
        Some(ScanBound::Gin(bound)) => (ScanCandidateKind::Gin, bound.name_key.clone()),
        Some(ScanBound::Gist(bound)) => (ScanCandidateKind::Gist, bound.name_key.clone()),
        Some(ScanBound::PkSet(_)) => (ScanCandidateKind::PkInterval, String::new()),
        Some(ScanBound::IndexSet(bound)) => {
            (ScanCandidateKind::IndexInterval, bound.name_key.clone())
        }
    };
    ScanCandidateIdentity { kind, index_name }
}

fn join_search_segments(plan: &SelectPlan) -> Vec<JoinSearchSegment> {
    let is_base = |ordinal: usize| {
        let rel = &plan.rels[ordinal];
        !rel.lateral && rel.srf.is_none() && rel.cte.is_none() && rel.derived.is_none()
    };
    let movable_edge = |right: usize| {
        matches!(
            plan.joins[right - 1].kind,
            JoinKind::Inner | JoinKind::Cross
        )
    };
    let mut segments = Vec::new();
    let mut ordinal = 0;
    while ordinal < plan.rels.len() {
        let can_start = is_base(ordinal) && (ordinal == 0 || movable_edge(ordinal));
        if !can_start {
            segments.push(JoinSearchSegment::Fixed(ordinal));
            ordinal += 1;
            continue;
        }
        let mut island = vec![ordinal];
        ordinal += 1;
        while ordinal < plan.rels.len() && is_base(ordinal) && movable_edge(ordinal) {
            island.push(ordinal);
            ordinal += 1;
        }
        if island.len() >= 2 {
            segments.push(JoinSearchSegment::Island(island));
        } else {
            segments.push(JoinSearchSegment::Fixed(island[0]));
        }
    }
    segments
}

fn frontier_index(mask: usize, ordered: bool) -> usize {
    mask * 2 + usize::from(ordered)
}

fn insert_nway_frontier(frontier: &mut Vec<JoinSearchState>, candidate: &JoinSearchState) {
    let candidate_cost = candidate.estimate.cost();
    let candidate_rows = candidate.estimate.rows;
    let candidate_logical = candidate.estimate.logical_rows;
    if frontier.iter().any(|prior| {
        let prior_cost = prior.estimate.cost();
        let weak = prior_cost <= candidate_cost
            && prior.estimate.rows <= candidate_rows
            && prior.estimate.logical_rows <= candidate_logical;
        let strict = prior_cost < candidate_cost
            || prior.estimate.rows < candidate_rows
            || prior.estimate.logical_rows < candidate_logical;
        (weak && strict)
            || (prior_cost == candidate_cost
                && prior.estimate.rows == candidate_rows
                && prior.estimate.logical_rows == candidate_logical
                && compare_nway_state(prior, candidate) != std::cmp::Ordering::Greater)
    }) {
        return;
    }
    // An exact tie reaching this pass already won the structural comparison.
    frontier.retain(|prior| {
        !(candidate_cost <= prior.estimate.cost()
            && candidate_rows <= prior.estimate.rows
            && candidate_logical <= prior.estimate.logical_rows)
    });
    frontier.push(candidate.clone());
    frontier.sort_by(compare_nway_state);
}

/// Mark every relation whose columns `expr` reads, including those a nested subquery reads through
/// an outer reference: the touched set ([`collect_touched`]) by relation.
fn expression_relation_dependencies(plan: &SelectPlan, expr: &RExpr, present: &mut [bool]) {
    let mut touched = vec![false; plan.rels.last().map_or(0, |r| r.offset + r.col_count)];
    collect_touched(expr, 0, &mut touched);
    for (rel, present) in plan.rels.iter().zip(present) {
        *present |= touched[rel.offset..rel.offset + rel.col_count].contains(&true);
    }
}

fn join_on_dependencies(plan: &SelectPlan, join_index: usize) -> Vec<usize> {
    let Some(on) = &plan.joins[join_index].on else {
        return Vec::new();
    };
    let mut dependencies = vec![false; plan.rels.len()];
    dependencies[join_index + 1] = true; // the authored owner is always required
    expression_relation_dependencies(plan, on, &mut dependencies);
    dependencies
        .into_iter()
        .enumerate()
        .filter_map(|(i, needed)| needed.then_some(i))
        .collect()
}

/// An intact ON becomes ready when we append its sole missing dependency. One that reads only the
/// driver has none missing at any step, so it is ready at the first one whichever relation that
/// appends (estimator.md §10.1).
fn ready_join_ons(dependencies: &[Vec<usize>], present: &[bool]) -> Vec<Vec<usize>> {
    let mut ready = vec![Vec::new(); present.len()];
    let first_step = present.iter().filter(|&&joined| joined).count() == 1;
    for (index, deps) in dependencies.iter().enumerate() {
        let mut missing = deps.iter().copied().filter(|&i| !present[i]);
        match (missing.next(), missing.next()) {
            (Some(inner), None) => ready[inner].push(index),
            (None, _) if first_step && !deps.is_empty() => {
                for (inner, ons) in ready.iter_mut().enumerate() {
                    if !present[inner] {
                        ons.push(index);
                    }
                }
            }
            _ => {}
        }
    }
    ready
}

/// A costed two-input hash candidate (planner.md §5.3): the residual gate is the wide one.
fn build_hash_join_plan(
    plan: &SelectPlan,
    scope: &Scope<'_>,
    outer: usize,
    inner: usize,
) -> Option<HashJoinPlan> {
    build_hash_join_plan_for_ons(plan, scope, &[outer], inner, &[0], true)
}

/// The hash keys of the newly-ready ON trees `on_indices` between `outer_relations` and `inner`.
/// `costed` selects the residual gate: a candidate the cost search weighs against the nested loop
/// takes the safe-conjunct gate (planner.md §3.5); the staged fixed choice (rule 3), which takes the
/// hash form whenever it applies, keeps the leaf `=`/`<>` gate.
fn build_hash_join_plan_for_ons(
    plan: &SelectPlan,
    scope: &Scope<'_>,
    outer_relations: &[usize],
    inner: usize,
    on_indices: &[usize],
    costed: bool,
) -> Option<HashJoinPlan> {
    if on_indices.is_empty() {
        return None;
    }
    let mut conjuncts = Vec::new();
    for &on_index in on_indices {
        flatten_hash_join_conjuncts(plan.joins[on_index].on.as_ref()?, &mut conjuncts);
    }
    let inner_columns = relation_columns(plan, inner);
    let is_outer_column = |index: usize| {
        outer_relations.iter().any(|ordinal| {
            let (start, end) = relation_columns(plan, *ordinal);
            index >= start && index < end
        })
    };
    let mut keys = Vec::new();
    for expr in conjuncts {
        let admitted = if costed {
            hash_join_safe_conjunct(expr)
        } else {
            hash_join_leaf_conjunct(expr)
        };
        if !admitted {
            return None;
        }
        let RExpr::Compare {
            op: CmpOp::Eq,
            lhs,
            rhs,
            ..
        } = expr
        else {
            continue;
        };
        let (RExpr::Column(left), RExpr::Column(right)) = (&**lhs, &**rhs) else {
            continue;
        };
        let (mut left, mut right) = (*left, *right);
        if left >= inner_columns.0 && left < inner_columns.1 && is_outer_column(right) {
            std::mem::swap(&mut left, &mut right);
        }
        if !is_outer_column(left) || right < inner_columns.0 || right >= inner_columns.1 {
            continue;
        }
        let Some(left_ty) = hash_join_column_type(&scope.rels, left) else {
            continue;
        };
        let Some(right_ty) = hash_join_column_type(&scope.rels, right) else {
            continue;
        };
        if left_ty != right_ty || !hash_join_keyable_type(left_ty) {
            continue;
        }
        keys.push(HashJoinKey {
            left,
            right,
            ty: left_ty.clone(),
        });
    }
    if !keys.is_empty() {
        Some(HashJoinPlan { keys })
    } else {
        None
    }
}

impl Engine {
    /// Scan-bound pushdown, per base relation: detect WHERE conjuncts that bound that relation's
    /// scan — a PK range, else a secondary-index equality — so it seeks/ranges instead of walking
    /// the whole B-tree (cost.md §3 "bounded scan" / "index-bounded scan"; indexes.md §5). The
    /// filter is resolved against the full FROM scope, so a relation's column is the GLOBAL index
    /// `rel.offset + local`; `const_source` only accepts a literal/param/outer const (never a
    /// sibling column), so a JOIN base table is bounded only by a CONSTANT predicate on its own
    /// columns — `b.pk = a.x` (the index-nested-loop case) is `rule_index_nested_loop`'s. Sound
    /// for outer joins too: a non-NULL conjunct in WHERE eliminates that relation's NULL-extended
    /// rows, so bounding it cannot drop a surviving row.
    /// A set-returning relation is a computed row source with no PK/index — it never bounds
    /// (functions.md §10), so skip detection for it (the synthetic table would return None
    /// anyway, but gate it explicitly). A CTE relation needs no skip — `detect_scan_bound`
    /// returns None for it.
    ///
    /// Returns a single base relation's complete inventory, owned, for
    /// [`Self::rule_costed_single_relation_pipeline`] to choose from without building it again.
    fn rule_scan_bounds(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
    ) -> Option<SingleInventory> {
        let mut single_inventory = None;
        plan.phys.rel_bounds = Vec::with_capacity(scope.rels.len());
        plan.phys.rel_estimates = Vec::with_capacity(scope.rels.len());
        for (i, rel) in scope.rels.iter().enumerate() {
            if plan.rels[i].srf.is_some()
                || plan.rels[i].derived.is_some()
                || plan.rels[i].cte.is_some()
            {
                plan.phys.rel_bounds.push(None);
                plan.phys.rel_estimates.push(Vec::new());
                continue;
            }
            let candidates = if plan.rels.len() == 1 {
                inventory_single_relation_candidates(plan.filter.access(), rel, scope.catalog)
            } else {
                inventory_join_scan_candidates(plan, rel, scope.catalog)
            };
            let estimates = estimate_scan_inventory(
                &candidates,
                rel,
                scope.catalog,
                plan.rels.len() == 1
                    && !plan.is_agg
                    && !plan.distinct
                    && plan.limit.is_none()
                    && plan.offset.is_none()
                    && !plan.has_window,
            );
            let bound = if plan.rels.len() == 1 {
                if scope.rels.len() == 1 {
                    single_inventory = Some(SingleInventory {
                        access: candidates
                            .iter()
                            .map(|candidate| OwnedPipelineAccess {
                                identity: candidate.identity.clone(),
                                bound: candidate.bound.clone(),
                                scan_order: candidate.scan_order.clone(),
                            })
                            .collect(),
                        population: estimates.population,
                        filter: estimates.filter,
                    });
                }
                select_costed_scan_candidate(candidates, &estimates.paths)
            } else {
                select_legacy_scan_candidate(candidates)
            };
            plan.phys.rel_estimates.push(estimates.paths);
            plan.phys.rel_bounds.push(bound);
        }
        single_inventory
    }

    /// Compose every legal access path with its natural ordering, add missing order-only B-tree
    /// top-N walks, and choose the minimum cumulative scheduled estimate through LIMIT/OFFSET.
    /// Candidates are sorted by canonical access-kind/name identity, so the first exact-cost
    /// winner is the P0 tie-break.
    fn rule_costed_single_relation_pipeline(
        &self,
        plan: &mut SelectPlan,
        scope: &Scope<'_>,
        inventory: Option<SingleInventory>,
        request: Option<&PlanStep>,
    ) {
        // rule_scan_bounds supplies this only for a single base relation.
        let Some(SingleInventory {
            access,
            population,
            filter,
        }) = inventory
        else {
            return;
        };
        let rel = &scope.rels[0];
        if !rel.is_attachment()
            && let Some(bound) = extremum_bound(plan, rel, self)
        {
            plan.phys.rel_bounds[0] = Some(ScanBound::Index(bound));
            return;
        }
        if access.is_empty() {
            return;
        }

        // A split WHERE or an inventory-wide empty shortcut needs ordinary
        // estimation, including the parameter observations made there.
        let reuse_scan = plan.pushdown.is_none() && filter.is_some();
        let filter = filter.as_ref().filter(|_| {
            plan.pushdown.is_none()
                && plan.filter.get().is_some_and(|expr| {
                    estimate_plan::estimate_expression_owner(plan, expr) == Ok(Some(0))
                })
        });

        let pk_dir = if !plan.is_agg && !plan.order.is_empty() && plan.order_exprs.is_empty() {
            order_satisfied_by_pk(rel.table, plan.rels[0].offset, &plan.order, self)
        } else {
            None
        };
        let forward_pk_suffix =
            pk_dir == Some(false) && !plan.has_window && !plan.distinct && plan.distinct_on == 0;
        let index_orders = if !rel.is_attachment()
            && !plan.is_agg
            && !plan.has_window
            && !plan.distinct
            && !plan.order.is_empty()
            && plan.order_exprs.is_empty()
            && pk_dir.is_none()
        {
            order_satisfied_by_indexes(
                rel.table,
                plan.rels[0].offset,
                &plan.order,
                plan.filter.access(),
                self,
                Some(rel),
            )
        } else {
            Vec::new()
        };

        struct PipelineCandidate {
            identity: ScanCandidateIdentity,
            bound: Option<ScanBound>,
            /// Original inventory position, independent of pipeline sorting.
            scan: Option<usize>,
            /// The access predicate structurally selects no row (`candidate_provably_empty`).
            empty: bool,
            pk_ordered: bool,
            pk_reverse: bool,
            index_order: Option<IndexOrder>,
        }

        let mut pipelines = Vec::with_capacity(access.len() + index_orders.len());
        let mut full_scan = None;
        for (i, mut candidate) in access.into_iter().enumerate() {
            // Interval sets retain the selected scan's structural fallback
            // when the statistics estimate is All.
            let mut scan = (reuse_scan
                && !matches!(
                    candidate.bound,
                    Some(ScanBound::PkSet(_) | ScanBound::IndexSet(_))
                ))
            .then_some(i);
            if candidate.identity.kind == ScanCandidateKind::Full {
                full_scan = scan;
            }
            if !rel.is_attachment()
                && let Some(ScanBound::Index(b)) = &mut candidate.bound
                && let Some(exact) = exact_aggregate_bound(plan, rel, &b.name_key, self)
            {
                // The complete pipeline prices the scan's actual consumer.
                // Only a different predicate needs new selectivity work.
                if !plan
                    .filter
                    .get()
                    .zip(plan.filter.access())
                    .is_some_and(|(filter, access)| std::ptr::eq(filter, access))
                {
                    scan = None;
                }
                *b = exact;
            }
            let (pk_ordered, pk_reverse, index_order) = match &candidate.scan_order {
                ScanOrderCapability::StorageKey { .. } => {
                    (pk_dir.is_some(), pk_dir == Some(true), None)
                }
                ScanOrderCapability::IndexKey { index_name, .. } => {
                    // With every index element fixed, only the ascending storage key
                    // varies. The bounded walk knows where that key starts (indexes.md §11).
                    let order = if forward_pk_suffix
                        && let Some(ScanBound::Index(b)) = &candidate.bound
                        && !b.eq_cols.is_empty()
                        && b.range.is_none()
                        && b.suffix.is_empty()
                    {
                        Some(IndexOrder {
                            name_key: index_name.clone(),
                            pk_width: 0,
                            reverse: false,
                        })
                    } else {
                        index_orders
                            .iter()
                            .find(|order| order.name_key == *index_name)
                            .cloned()
                    };
                    (false, false, order)
                }
            };
            let empty = if scan.is_some() {
                plan.phys.rel_estimates[0][i].empty
            } else {
                candidate_provably_empty(candidate.bound.as_ref(), &candidate.identity, rel)
            };
            pipelines.push(PipelineCandidate {
                identity: candidate.identity,
                bound: candidate.bound,
                scan,
                empty,
                pk_ordered,
                pk_reverse,
                index_order,
            });
        }
        for order in index_orders {
            if plan.limit.is_none() {
                break; // the established order-only eligibility gate requires LIMIT
            }
            let identity = ScanCandidateIdentity {
                kind: ScanCandidateKind::Btree,
                index_name: order.name_key.clone(),
            };
            if pipelines
                .iter()
                .any(|candidate| candidate.identity == identity)
            {
                continue;
            }
            pipelines.push(PipelineCandidate {
                identity,
                bound: None,
                scan: full_scan,
                empty: false,
                pk_ordered: false,
                pk_reverse: false,
                index_order: Some(order),
            });
        }
        pipelines.sort_by(|a, b| a.identity.cmp(&b.identity));

        let allowed = |candidate: &PipelineCandidate| {
            request.is_none_or(|step| {
                let method = PlanMethod::scan(candidate.pk_reverse, candidate.index_order.as_ref());
                step.accepts(0, method, &candidate.identity)
            })
        };
        let full_allowed = request.is_none()
            || pipelines.iter().any(|candidate| {
                candidate.identity.kind == ScanCandidateKind::Full && allowed(candidate)
            });
        let mut winner: Option<(i64, PipelineCandidate)> = None;
        for mut candidate in pipelines {
            if !allowed(&candidate) {
                continue;
            }
            // A lone @> '{}' has no posting to read and falls back to the
            // full table. Keep the fallback available for explicit replay.
            if full_allowed
                && let Some(ScanBound::Gin(gb)) = &candidate.bound
                && gb.opclass == GinOpclass::Array
                && gb.strategy == GinStrategy::Contains
                && gb.and_cols.is_empty()
                && gb.or_arms.is_empty()
                && let Some(filter @ RExpr::ArrayFunc { .. }) = plan.filter.get()
                && gin_bound_query(filter, gb).is_some_and(estimator_empty_array)
            {
                continue;
            }
            plan.phys.rel_bounds[0] = candidate.bound.take();
            plan.phys.pk_ordered = candidate.pk_ordered;
            plan.phys.pk_reverse = candidate.pk_reverse;
            plan.phys.index_order = candidate.index_order.take();
            plan.phys.join_pk_ordered = false;
            plan.phys.top_k = None;
            let scan = candidate
                .scan
                .map(|i| (&plan.phys.rel_estimates[0][i], population));
            let cost = self
                .estimate_select_plan_with_scan(plan, None, scan, filter)
                .root
                .cost();
            candidate.bound = plan.phys.rel_bounds[0].take();
            candidate.index_order = plan.phys.index_order.take();
            // An exact tie goes to a provably empty access path, which reads nothing (estimator.md
            // §9.1).
            if winner.as_ref().is_none_or(|(prior, prior_candidate)| {
                cost < *prior || (cost == *prior && candidate.empty && !prior_candidate.empty)
            }) {
                winner = Some((cost, candidate));
            }
        }
        if let Some((_, winner)) = winner {
            plan.phys.rel_bounds[0] = winner.bound;
            plan.phys.pk_ordered = winner.pk_ordered;
            plan.phys.pk_reverse = winner.pk_reverse;
            plan.phys.index_order = winner.index_order;
        }
    }

    /// Index-nested-loop pushdown (cost.md §3 "JOIN"): a join inner relation whose primary key /
    /// indexed column is compared to a SIBLING column of an earlier relation (`a JOIN b ON b.pk =
    /// a.x`) is re-materialized per outer row, seeking instead of full-scanning — O(N·M) →
    /// O(N·log M). Detected from the join's ON and the WHERE. Gated to a base table (a
    /// set-returning function / derived table / CTE / lateral item has no store to seek) that is
    /// the RIGHT/nullable side of an INNER/CROSS/LEFT join (a RIGHT/FULL preserved side cannot be
    /// bounded per outer row). rels[0] has no earlier relation; relation i's join is
    /// `plan.joins[i - 1]`. A `Some` entry takes precedence over the once-materialized
    /// `rel_bounds` for that relation.
    fn rule_index_nested_loop(&self, plan: &mut SelectPlan, scope: &Scope<'_>) {
        plan.phys.rel_inl_bounds = scope
            .rels
            .iter()
            .enumerate()
            .map(|(i, rel)| {
                if i == 0
                    || plan.rels[i].srf.is_some()
                    || plan.rels[i].derived.is_some()
                    || plan.rels[i].cte.is_some()
                    || plan.rels[i].lateral
                    || !matches!(
                        plan.joins[i - 1].kind,
                        JoinKind::Inner | JoinKind::Cross | JoinKind::Left
                    )
                {
                    return None;
                }
                detect_inl_bound(plan, i - 1, rel, scope.catalog)
            })
            .collect();
    }

    /// ORDER BY satisfied by primary-key scan order (spec/design/cost.md §3): a single base
    /// table, non-aggregate SELECT whose ORDER BY keys are a prefix of the relation's PRIMARY KEY
    /// columns — collation-matching the column's stored key form, all in one direction (ASC ⇒
    /// forward scan, DESC ⇒ a reverse scan over the full PK) — needs no sort, since the table
    /// scan already yields rows in that order. The streaming scan then elides the sort (and, with
    /// a LIMIT, short-circuits a top-N).
    /// (DISTINCT is allowed: when the scan already yields ORDER BY order, the dedup runs
    /// streaming — keeping first occurrence in scan order — and the sort is elided, cost.md §3
    /// "DISTINCT".)
    fn rule_order_by_pk_scan(&self, plan: &mut SelectPlan, scope: &Scope<'_>) {
        let pk_dir = if !plan.is_agg
            && !plan.order.is_empty()
            && plan.order_exprs.is_empty() // a materialized expression key always takes the blocking sort
            && plan.rels.len() == 1
            && plan.rels[0].srf.is_none()
            && plan.rels[0].cte.is_none()
            && plan.rels[0].derived.is_none()
            && scan_bound_has_storage_order(plan.phys.rel_bounds[0].as_ref())
        {
            order_satisfied_by_pk(scope.rels[0].table, plan.rels[0].offset, &plan.order, self)
        } else {
            None
        };
        plan.phys.pk_ordered = pk_dir.is_some();
        plan.phys.pk_reverse = pk_dir == Some(true);
    }

    /// ORDER BY satisfied by SECONDARY-INDEX scan order (cost.md §3 "secondary-index order"):
    /// when the PK scan does NOT satisfy the order but a B-tree index's columns do, and there is
    /// a LIMIT, walk that index in key order and point-look-up each row — a top-N that avoids the
    /// blocking sort (and, for a collated index, the collate units). Gated to a LIMIT because
    /// without one the index walk + N point lookups costs more than a full scan + sort. A WHERE
    /// pushdown bound may combine only when it walks that same index in the same order. Mutually
    /// exclusive with `pk_ordered`.
    fn rule_order_by_index_scan(&self, plan: &mut SelectPlan, scope: &Scope<'_>) {
        plan.phys.index_order = if !plan.is_agg
            && !plan.has_window
            && !plan.distinct
            && !plan.phys.pk_ordered
            && plan.limit.is_some()
            && !plan.order.is_empty()
            && plan.order_exprs.is_empty()
            && plan.rels.len() == 1
            && plan.rels[0].srf.is_none()
            && plan.rels[0].cte.is_none()
            && plan.rels[0].derived.is_none()
            // A host-attached relation full-scans this slice (attached-databases.md §8): the
            // index-order exec resolves its index store UNSCOPED, so gate it off (perf follow-on).
            && !scope.rels[0].is_attachment()
        {
            order_satisfied_by_index(
                scope.rels[0].table,
                plan.rels[0].offset,
                &plan.order,
                plan.filter.access(),
                self,
            )
            .filter(|io| index_order_compatible_bound(io, plan.phys.rel_bounds[0].as_ref()))
        } else {
            None
        };
    }

    /// ORDER BY satisfied by the OUTER relation's PK scan order in a two-table INNER/CROSS join
    /// (cost.md §3 "JOIN"): the join drives/probes the outer (rels[0]) in PK order, so the join
    /// output is already in `(outer PK, inner key)` order — the sort is elided, and with a LIMIT
    /// the loop short-circuits a top-N. Gated to exactly two non-lateral base relations, an
    /// INNER/CROSS join, a LIMIT, and a FORWARD outer-PK order (the eager stable sort ties in
    /// input order, which a reverse outer scan would invert — reverse join is a follow-on). The
    /// outer must carry no non-PK bound (a PK bound / no bound keeps it in PK order).
    fn rule_join_pk_ordered(&self, plan: &mut SelectPlan, scope: &Scope<'_>) {
        plan.phys.join_pk_ordered = self.join_pk_ordered_for_candidate(plan, scope);
    }

    /// Bounded selection for a BLOCKING `ORDER BY` with a constant LIMIT. Plain SELECT pre-sort
    /// rows have one deterministic input sequence across base scans, joins, SRFs, CTEs, and derived
    /// relations. DISTINCT, aggregate/group, and window plans have different blocking-stage order
    /// and remain excluded. Earlier sort-elision rules win. LIMIT 0 records K=0 regardless of
    /// OFFSET; otherwise checked addition makes overflow fall back to the full sort.
    fn rule_order_by_limit_top_k(&self, plan: &mut SelectPlan) {
        if plan.is_agg
            || plan.has_window
            || plan.distinct
            || plan.distinct_on > 0
            || plan.order.is_empty()
            || plan.phys.pk_ordered
            || plan.phys.index_order.is_some()
            || plan.phys.join_pk_ordered
        {
            return;
        }
        let Some(limit) = plan.limit else {
            return;
        };
        plan.phys.top_k = if limit == 0 {
            Some(0)
        } else {
            plan.offset.unwrap_or(0).checked_add(limit)
        };
    }
}

pub(crate) fn flatten_hash_join_conjuncts<'a>(expr: &'a RExpr, out: &mut Vec<&'a RExpr>) {
    if let RExpr::And(lhs, rhs, _) = expr {
        flatten_hash_join_conjuncts(lhs, out);
        flatten_hash_join_conjuncts(rhs, out);
    } else {
        out.push(expr);
    }
}

/// The hash join's residual gate (planner.md §4 rule 3, cost.md §3 "hash JOIN"): the hash form
/// evaluates the ON only on exact-key candidates, so every newly-ready conjunct must be one the
/// safe-conjunct gate (planner.md §3.5) admits — unable to trap, reading only the pair.
pub(crate) fn hash_join_safe_conjunct(expr: &RExpr) -> bool {
    super::rewrite::pushdown_safe(expr)
}

fn hash_join_leaf(expr: &RExpr) -> bool {
    matches!(
        expr,
        RExpr::Column(_)
            | RExpr::ConstInt(..)
            | RExpr::ConstBool(_)
            | RExpr::ConstText(_)
            | RExpr::ConstBpchar(_)
            | RExpr::ConstDecimal(_)
            | RExpr::ConstFloat32(_)
            | RExpr::ConstFloat64(_)
            | RExpr::ConstEnum(_)
            | RExpr::ConstHost(_)
            | RExpr::ConstTimestamp(_)
            | RExpr::ConstTimestamptz(_)
            | RExpr::ConstDate(_)
            | RExpr::ConstInterval(_)
            | RExpr::ConstJson(_)
            | RExpr::ConstJsonb(_)
            | RExpr::ConstJsonPath(_)
            | RExpr::ConstNull
            | RExpr::ConstArray(_)
            | RExpr::ConstRange(_)
    )
}

/// The staged hash join's leaf gate: an `=` or `<>` between columns or literals.
fn hash_join_leaf_conjunct(expr: &RExpr) -> bool {
    matches!(
        expr,
        RExpr::Compare {
            op: CmpOp::Eq | CmpOp::Ne,
            lhs,
            rhs,
            ..
        } if hash_join_leaf(lhs) && hash_join_leaf(rhs)
    )
}

pub(crate) fn hash_join_column_type<'a>(
    rels: &'a [ScopeRel<'_>],
    index: usize,
) -> Option<&'a Type> {
    rels.iter().find_map(|rel| {
        index
            .checked_sub(rel.offset)
            .and_then(|local| rel.table.columns.get(local))
            .map(|column| &column.ty)
    })
}

pub(crate) fn hash_join_keyable_type(ty: &Type) -> bool {
    match ty {
        Type::Scalar(s) => hash_join_keyable_scalar(*s),
        // A bytea element keys as before it was a preloaded type (layout-classes.md §13.7); a
        // uuid or other host element stays on the nested loop.
        Type::Array(elem) => {
            matches!(&**elem, Type::Scalar(s) if hash_join_keyable_scalar(*s)) || elem.is_bytea()
        }
        // Every range element has an equality, so its range keys a hash join.
        Type::Range(elem) => crate::range::RangeElem::of_type(elem).is_some(),
        // An enum join key stays on the nested loop, like a composite (spec/design/enum.md §5).
        Type::Composite(_) | Type::Record(_) | Type::Enum(_) => false,
        // A host key hashes its body (host-types.md §8); not the jsonb class, which has an
        // equality and no hash form yet — kept by name of the class (layout-classes.md §13.7 7j
        // item 3).
        Type::Host(h) => h.layout.class() != crate::layout_gen::LayoutClass::Jsonb,
    }
}

/// A scalar a hash join may key on: one with an equality (layout-classes.md §13.3 item 4: `json`
/// and `jsonpath` have none). A host type (jsonb's entry among them) is keyed by its class.
fn hash_join_keyable_scalar(ty: ScalarType) -> bool {
    ty.has_equality()
}
