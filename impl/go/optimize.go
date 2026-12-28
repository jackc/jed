package jed

import (
	"bytes"
	"math/bits"
	"slices"
	"sort"
)

func physicalRelOrdinal(plan *selectPlan, position int) int {
	if len(plan.phys.relationOrder) == len(plan.rels) {
		return plan.phys.relationOrder[position]
	}
	return position
}

func relationColumnRange(plan *selectPlan, ordinal int) columnRanges {
	rel := plan.rels[ordinal]
	return columnRanges{{start: rel.offset, end: rel.offset + rel.colCount}}
}

// Physical / access-path selection — Stage 3 of the planner (spec/design/planner.md §4). The
// optimizeSelect pass runs after the resolve half has built the logical plan (planSelect,
// planner.go) and applies each optimization as a DISCRETE RULE: one function owning its gate (the
// structural pattern it requires) and its action (the plan.phys fields it sets). A rule that does
// not fire leaves its fields zero-valued — the executor then takes the always-correct unoptimized
// path (full scan, eager sort). The pattern-matching MECHANISMS the rules call (detectScanBound,
// detectINLBound, orderSatisfiedByPK, orderSatisfiedByIndex) live in access_path.go — they also
// serve UPDATE/DELETE planning and exec-time eligibility, so they are machinery, not rules.

// optimizeSelect applies the physical rules to a freshly resolved logical plan, in a FIXED order
// that is part of the cross-core contract (spec/design/planner.md §4): later rules read earlier
// rules' output — ruleOrderByIndexScan reads relBounds[0] (ruleScanBounds) and pkOrdered
// (ruleOrderByPkScan); ruleJoinPkOrdered reads relBounds[0] and relINLBounds. rels is the resolve
// scope's relation list — the rules need the *catTable pointers the owned plan deliberately drops
// (planRel carries only names, so the plan outlives the scope).
func (db *engine) optimizeSelect(plan *selectPlan, rels []scopeRel, replay *planReplay) {
	// Single-table order selection can price the prefix through DISTINCT ON.
	// Other shapes still sort and deduplicate the complete result (planner.md §4).
	if plan.distinctOn > 0 && (len(plan.rels) != 1 || plan.isAgg || plan.hasWindow) {
		order, limit, offset, distinctOn := plan.order, plan.limit, plan.offset, plan.distinctOn
		plan.order, plan.limit, plan.offset, plan.distinctOn = nil, nil, nil, 0
		db.optimizeSelectRules(plan, rels, replay)
		plan.order, plan.limit, plan.offset, plan.distinctOn = order, limit, offset, distinctOn
	} else {
		db.optimizeSelectRules(plan, rels, replay)
	}
	db.ruleExistenceJoins(plan, rels)
}

func (db *engine) optimizeSelectRules(plan *selectPlan, rels []scopeRel, replay *planReplay) {
	access := db.ruleScanBounds(plan, rels)
	db.ruleIndexNestedLoop(plan, rels)
	db.ruleHashJoin(plan, rels)
	db.ruleOrderByPkScan(plan, rels)
	db.ruleOrderByIndexScan(plan, rels)
	db.ruleCostedSingleRelationPipeline(plan, rels, replay, access)
	db.ruleCostedTwoRelationJoin(plan, rels, replay)
	db.ruleCostedNWayJoin(plan, rels, replay)
	db.ruleJoinPkOrdered(plan, rels)
	db.ruleOrderByLimitTopK(plan, rels)
	db.ruleGistNearest(plan, rels)
}

// ruleHashJoin selects the deterministic two-input in-memory hash operator after INL has had first
// refusal. The ON tree must be an AND-chain of leaf equality/inequality comparisons,
// with at least one same-type bare-column equality crossing from the left input to the right. Every
// crossing equality becomes a key, in source order. The full ON remains authoritative at execution.
func (db *engine) ruleHashJoin(plan *selectPlan, rels []scopeRel) {
	if len(rels) != 2 || len(plan.joins) != 1 || plan.rels[0].lateral || plan.rels[1].lateral ||
		plan.phys.relINLBounds[1] != nil ||
		(plan.joins[0].kind != joinInner && plan.joins[0].kind != joinLeft) || plan.joins[0].on == nil {
		return
	}
	plan.phys.hashJoin = buildHashJoinPlanForOns(plan, rels, []int{0}, 1, []int{0}, false)
}

// buildHashJoinPlan builds a costed two-input hash candidate (planner.md §5.3): its residual gate is
// the wide one.
func buildHashJoinPlan(plan *selectPlan, rels []scopeRel, outer, inner int) *hashJoinPlan {
	return buildHashJoinPlanForOns(plan, rels, []int{outer}, inner, []int{0}, true)
}

// buildHashJoinPlanForOns finds the hash keys of the newly-ready ON trees onIndices between outers
// and inner. costed selects the residual gate: a candidate the cost search weighs against the nested
// loop takes the safe-conjunct gate (planner.md §3.5); the staged fixed choice (rule 3), which takes
// the hash form whenever it applies, keeps the leaf =/<> gate.
func buildHashJoinPlanForOns(plan *selectPlan, rels []scopeRel, outers []int, inner int, onIndices []int, costed bool) *hashJoinPlan {
	if len(onIndices) == 0 {
		return nil
	}
	var conjuncts []*rExpr
	for _, onIndex := range onIndices {
		if plan.joins[onIndex].on == nil {
			return nil
		}
		flattenHashJoinConjuncts(plan.joins[onIndex].on, &conjuncts)
	}
	keys := make([]hashJoinKey, 0)
	innerRange := columnRange{start: rels[inner].offset, end: rels[inner].offset + len(rels[inner].table.Columns)}
	isOuter := func(index int) bool {
		for _, ordinal := range outers {
			span := columnRange{start: rels[ordinal].offset, end: rels[ordinal].offset + len(rels[ordinal].table.Columns)}
			if span.contains(index) {
				return true
			}
		}
		return false
	}
	for _, expr := range conjuncts {
		admitted := hashJoinLeafConjunct(expr)
		if costed {
			admitted = hashJoinSafeConjunct(expr)
		}
		if !admitted {
			return nil
		}
		if expr.kind != reCompare || expr.op != opEq || expr.lhs.kind != reColumn || expr.rhs.kind != reColumn {
			continue
		}
		left, right := expr.lhs.index, expr.rhs.index
		if innerRange.contains(left) && isOuter(right) {
			left, right = right, left
		}
		if !isOuter(left) || !innerRange.contains(right) {
			continue
		}
		lt, lok := hashJoinColumnType(rels, left)
		rt, rok := hashJoinColumnType(rels, right)
		if !lok || !rok || !hashJoinTypesEqual(lt, rt) || !hashJoinKeyableType(lt) {
			continue
		}
		keys = append(keys, hashJoinKey{left: left, right: right, ty: lt})
	}
	if len(keys) > 0 {
		return &hashJoinPlan{keys: keys}
	}
	return nil
}

func flattenHashJoinConjuncts(expr *rExpr, out *[]*rExpr) {
	if expr.kind == reAnd {
		flattenHashJoinConjuncts(expr.lhs, out)
		flattenHashJoinConjuncts(expr.rhs, out)
		return
	}
	*out = append(*out, expr)
}

// hashJoinSafeConjunct is the hash join's residual gate (planner.md §4 rule 3, cost.md §3 "hash
// JOIN"): the hash form evaluates the ON only on exact-key candidates, so every newly-ready conjunct
// must be one the safe-conjunct gate (planner.md §3.5) admits — unable to trap, reading only the pair.
func hashJoinSafeConjunct(expr *rExpr) bool {
	return pushdownSafe(expr)
}

// hashJoinLeafConjunct is the staged hash join's leaf gate: an = or <> between columns or literals.
func hashJoinLeafConjunct(expr *rExpr) bool {
	return expr.kind == reCompare && (expr.op == opEq || expr.op == opNe) &&
		hashJoinLeaf(expr.lhs) && hashJoinLeaf(expr.rhs)
}

func hashJoinLeaf(expr *rExpr) bool {
	switch expr.kind {
	case reColumn, reConstInt, reConstBool, reConstText, reConstDecimal,
		reConstTimestamp, reConstTimestamptz, reConstDate, reConstInterval,
		reConstFloat32, reConstFloat64, reConstJson, reConstJsonb, reConstJsonPath, reConstNull,
		reConstArray, reConstRange, reConstEnum, reConstHost, reConstBpchar:
		return true
	default:
		return false
	}
}

func hashJoinColumnType(rels []scopeRel, index int) (dataType, bool) {
	for _, rel := range rels {
		local := index - rel.offset
		if local >= 0 && local < len(rel.table.Columns) {
			return rel.table.Columns[local].Type, true
		}
	}
	return dataType{}, false
}

func hashJoinTypesEqual(a, b dataType) bool {
	if (a.Comp != nil) != (b.Comp != nil) || (a.Array != nil) != (b.Array != nil) ||
		(a.Range != nil) != (b.Range != nil) || (a.Record != nil) != (b.Record != nil) {
		return false
	}
	if a.Comp != nil || a.Record != nil || a.Enum != nil || b.Enum != nil {
		return false
	}
	if a.Array != nil {
		return hashJoinTypesEqual(*a.Array, *b.Array)
	}
	if a.Range != nil {
		return hashJoinTypesEqual(*a.Range, *b.Range)
	}
	return a.Scalar == b.Scalar
}

func hashJoinKeyableType(ty dataType) bool {
	// An enum join key stays on the nested loop, like a composite (spec/design/enum.md §5).
	if ty.Comp != nil || ty.Record != nil || ty.Enum != nil {
		return false
	}
	if ty.Array != nil {
		// A bytea element keeps the hash join it had as a scalar element before bytea was a
		// preloaded type (layout-classes.md §13.7 item 7); an array of another host type (uuid[]
		// included) stays on the nested loop.
		return ty.Array.IsBytea() || ty.Array.isScalar() && hashJoinKeyableScalar(ty.Array.Scalar)
	}
	if ty.Range != nil {
		// Every range element has an equality, so its range keys a hash join.
		_, ok := rangeElemOfType(*ty.Range)
		return ok
	}
	if ty.hostPath() {
		// A host type keys by its class: not the jsonb class, which has an equality and no hash form
		// yet — kept by name of the class (layout-classes.md §13.7 7j item 3).
		return hostClassOfCode[ty.Host.ClassCode] != layoutJsonb
	}
	return hashJoinKeyableScalar(ty.Scalar)
}

// hashJoinKeyableScalar reports a scalar a hash join may key on: one with an equality
// (layout-classes.md §13.3 item 4: json and jsonpath have none). scalarNone (a host type) is keyed
// by its class.
func hashJoinKeyableScalar(ty scalarType) bool {
	return !ty.equalityNone()
}

// ruleOrderByLimitTopK — bounded selection for a BLOCKING ORDER BY with a constant LIMIT. Plain
// SELECT pre-sort rows have one deterministic input sequence regardless of whether they come from a
// base scan, join, SRF, CTE, or derived relation, so the rule is generic over those sources. DISTINCT,
// aggregate/group, and window plans have different blocking-stage order and remain excluded. Sorts
// already elided by PK/index/join order win first. LIMIT 0 deliberately records K=0 regardless of
// OFFSET; otherwise OFFSET+LIMIT is checked in i64 and overflow falls back to the full sort.
func (db *engine) ruleOrderByLimitTopK(plan *selectPlan, _ []scopeRel) {
	if plan.isAgg || plan.hasWindow || plan.distinct || plan.distinctOn > 0 || len(plan.order) == 0 || plan.limit == nil ||
		plan.phys.pkOrdered || plan.phys.indexOrder != nil || plan.phys.joinPkOrdered {
		return
	}
	k := int64(0)
	if *plan.limit != 0 {
		offset := int64(0)
		if plan.offset != nil {
			offset = *plan.offset
		}
		if offset > int64(^uint64(0)>>1)-*plan.limit {
			return
		}
		k = offset + *plan.limit
	}
	plan.phys.topK = &k
}

func (plan *selectPlan) joinMayTrap() bool {
	return slices.ContainsFunc(plan.joins, func(j planJoin) bool { return j.on != nil && !pushdownSafe(j.on) })
}

// A host GiST probe from WHERE can skip rows before ON runs. Apply the
// error gate to every inventory used by the legacy and costed join rules.
func inventoryJoinScanCandidates(plan *selectPlan, rel scopeRel, db *engine) []scanCandidate {
	candidates := inventoryScanCandidates(plan.accessPredicate(), rel, db)
	return slices.DeleteFunc(candidates, func(c scanCandidate) bool {
		// A WHERE that admits a NULL-extended row cannot justify hiding a
		// real match. Keep partial-index proofs separate from ON (indexes.md §9.3).
		if rel.nullable && plan.filter != nil && c.identity.indexName != "" {
			for _, idx := range rel.table.Indexes {
				if idx.Name != c.identity.indexName {
					continue
				}
				if idx.Keys[0].Expr != nil {
					return true
				}
				if idx.Predicate != nil {
					ri := slices.IndexFunc(plan.rels, func(r planRel) bool { return r.offset == rel.offset && r.colCount > 0 })
					on, _ := plan.pushedFilter(ri)
					if on != nil && !db.partialIndexImplied(on, rel.table, rel.offset, idx) {
						return true
					}
				}
				break
			}
		}
		return c.bound != nil && c.bound.gist != nil &&
			slices.ContainsFunc(c.bound.gist.comps, func(comp gistComp) bool { return comp.host != nil }) &&
			plan.joinMayTrap()
	})
}

// ruleScanBounds — scan-bound pushdown, per base relation: detect WHERE conjuncts that bound that
// relation's scan — a PK range, else a secondary-index equality — so it seeks/ranges instead of
// walking the whole B-tree (cost.md §3 "bounded scan" / "index-bounded scan"; indexes.md §5). The
// filter is resolved against the full FROM scope, so a relation's column is the GLOBAL index
// rel.offset+local; isConstSource only accepts a literal/param/outer const (never a sibling
// column), so a JOIN base table is bounded only by a CONSTANT predicate on its own columns —
// `b.pk = a.x` (index-nested-loop) is ruleIndexNestedLoop's case. Sound for outer joins too:
// a non-NULL conjunct in WHERE eliminates that relation's NULL-extended rows, so bounding it
// cannot drop a surviving row. relBounds is allocated even with no WHERE (the executor indexes
// it per relation); a CTE relation needs no skip here — detectScanBound returns nil for it.
// A single-relation pipeline ranks the same legal paths with ordering
// and LIMIT. Pass the inventory along within this binding only.
func (db *engine) ruleScanBounds(plan *selectPlan, rels []scopeRel) scanInventory {
	plan.phys.relBounds = make([]*scanBound, len(rels))
	plan.phys.relEstimates = make([][]candidateEstimate, len(rels))
	for i, rel := range rels {
		// A set-returning relation or a derived/CTE source has no base store to estimate.
		if plan.rels[i].srf != nil || plan.rels[i].derived != nil || plan.rels[i].cte != nil {
			continue
		}
		var candidates []scanCandidate
		if len(plan.rels) == 1 {
			candidates = inventorySingleRelationCandidates(plan.accessPredicate(), rel, db)
		} else {
			candidates = inventoryJoinScanCandidates(plan, rel, db)
		}
		producesRows := len(rels) == 1 && !plan.isAgg && !plan.distinct && plan.limit == nil && plan.offset == nil && !plan.hasWindow
		inventory := db.estimateScanInventory(candidates, rel, producesRows)
		plan.phys.relEstimates[i] = inventory.estimates
		legacy := selectLegacyScanCandidate(candidates)
		if len(rels) == 1 {
			plan.phys.relBounds[i] = selectCostedScanCandidate(candidates, inventory.estimates, legacy)
			// Only a predicate owned by this base relation uses the same
			// statistics rule in the inventory and the complete pipeline.
			if _, state := estimateExpressionOwner(plan, inventory.filter); state != 1 {
				inventory.filter = nil
			}
			return inventory
		}
		plan.phys.relBounds[i] = legacy
	}
	return scanInventory{}
}

// singleRelationPipelineCandidate is P6b's complete physical choice for one base relation. Its
// identity is the canonical access-kind/name tie key. An order-only B-tree has a nil bound but a
// B-tree identity plus indexOrder; every ordinary access candidate retains its executor ScanBound.
type singleRelationPipelineCandidate struct {
	access     *candidateEstimate // Original inventory entry, even after sorting pipelines.
	identity   scanCandidateIdentity
	bound      *scanBound
	empty      bool // the access predicate structurally selects no row (candidateProvablyEmpty)
	pkOrdered  bool
	pkReverse  bool
	indexOrder *indexOrderPlan
}

// ruleCostedSingleRelationPipeline composes every legal access path with its natural ordering,
// adds missing order-only B-tree top-N walks, and selects the minimum cumulative scheduled estimate
// through LIMIT/OFFSET. An incompatible order retains the blocking Sort and its scheduled charges.
// Exact ties retain canonical access-kind/name order.
func (db *engine) ruleCostedSingleRelationPipeline(plan *selectPlan, rels []scopeRel, replay *planReplay, inventory scanInventory) {
	access := inventory.candidates
	if len(rels) != 1 || len(plan.rels) != 1 || plan.rels[0].srf != nil || plan.rels[0].cte != nil ||
		plan.rels[0].derived != nil {
		return
	}
	rel := rels[0]
	if !rel.isAttachment() {
		if endpoint := db.extremumBound(plan, rel); endpoint != nil {
			plan.phys.relBounds[0] = &scanBound{index: endpoint}
			return
		}
	}
	if len(access) == 0 {
		return
	}

	pkOrdered, pkReverse := false, false
	if !plan.isAgg && len(plan.order) > 0 && len(plan.orderExprs) == 0 {
		pkOrdered, pkReverse = db.orderSatisfiedByPK(rel.table, plan.rels[0].offset, plan.order)
	}
	canOrderByIndex := !rel.isAttachment() && !plan.isAgg && !plan.hasWindow && !plan.distinct &&
		len(plan.order) > 0 && len(plan.orderExprs) == 0
	var indexOrders []indexOrderPlan
	if canOrderByIndex && !pkOrdered {
		indexOrders = db.orderSatisfiedByIndexes(rel.table, plan.rels[0].offset, plan.order, plan.accessPredicate(), &rel)
	}

	pipelines := make([]singleRelationPipelineCandidate, 0, len(access)+len(indexOrders))
	seen := make(map[string]struct{}, len(access)+len(indexOrders))
	var full *candidateEstimate
	for i, candidate := range access {
		pipeline := singleRelationPipelineCandidate{identity: candidate.identity, bound: candidate.bound}
		if i < len(inventory.estimates) {
			pipeline.access = &inventory.estimates[i]
			pipeline.empty = pipeline.access.empty
			if candidate.bound == nil {
				full = pipeline.access
			}
		} else {
			pipeline.empty = candidateProvablyEmpty(candidate, candidateAccessSelectivity(candidate, rel))
		}
		if candidate.bound != nil && candidate.bound.index != nil && !rel.isAttachment() {
			if b := db.exactAggregateBound(plan, rel, candidate.bound.index.nameKey); b != nil {
				pipeline.bound = &scanBound{index: b}
				// The pipeline prices the consumer using the original
				// access pages and rows only for the same predicate.
				if candidate.residual != plan.filter {
					pipeline.access = nil
				}
			}
		}
		switch candidate.scanOrder.kind {
		case scanOrderStorageKey:
			if pkOrdered {
				pipeline.pkOrdered, pipeline.pkReverse = true, pkReverse
			}
		case scanOrderIndexKey:
			// Within one fully fixed index key, entries already follow the
			// table's forward PK order. The bound locates the PK suffix, so
			// this walk doesn't need the fixed width of an order-only scan.
			if canOrderByIndex && pkOrdered && !pkReverse && plan.distinctOn == 0 {
				if b := pipeline.bound.index; b != nil && len(b.eqCols) > 0 && len(b.rangeTerms) == 0 && len(b.suffix) == 0 {
					pipeline.indexOrder = &indexOrderPlan{nameKey: b.nameKey}
				}
				break
			}
			for i := range indexOrders {
				if indexOrders[i].nameKey == candidate.scanOrder.indexName {
					io := indexOrders[i]
					pipeline.indexOrder = &io
					break
				}
			}
		}
		pipelines = append(pipelines, pipeline)
		seen[candidate.identity.String()] = struct{}{}
	}
	for i := range indexOrders {
		if plan.limit == nil {
			break // the established order-only eligibility gate requires LIMIT
		}
		identity := scanCandidateIdentity{kind: scanCandidateBtree, indexName: indexOrders[i].nameKey}
		if _, ok := seen[identity.String()]; ok {
			continue
		}
		io := indexOrders[i]
		pipelines = append(pipelines, singleRelationPipelineCandidate{
			identity: identity, indexOrder: &io, access: full,
		})
	}
	sort.SliceStable(pipelines, func(i, j int) bool {
		a, b := pipelines[i].identity, pipelines[j].identity
		if a.kind != b.kind {
			return a.kind < b.kind
		}
		return bytes.Compare([]byte(a.indexName), []byte(b.indexName)) < 0
	})

	fullAllowed := replay == nil || len(replay.request) == 0 ||
		replay.request[0].matches(planDecision{0, planScanMethod(pkReverse, nil), "full"})
	winner, winnerCost := -1, int64(0)
	for i, pipe := range pipelines {
		if replay != nil && !replay.accept(0, 0, planScanMethod(pipe.pkReverse, pipe.indexOrder), pipe.identity) {
			continue
		}
		// Empty containment cannot enumerate its matches from postings.
		// Prefer the direct scan over gathering the entire table as a
		// fallback, unless a replay request specifically needs the bound.
		if fullAllowed && pipe.bound != nil && pipe.bound.gin != nil && pipe.bound.gin.emptyContainment(plan.filter) {
			continue
		}
		trial := *plan
		trial.phys = plan.phys
		trial.phys.relBounds = append([]*scanBound(nil), plan.phys.relBounds...)
		trial.phys.relBounds[0] = pipelines[i].bound
		trial.phys.pkOrdered = pipelines[i].pkOrdered
		trial.phys.pkReverse = pipelines[i].pkReverse
		trial.phys.indexOrder = pipelines[i].indexOrder
		trial.phys.joinPkOrdered = false
		trial.phys.topK = nil
		cost := db.estimateSelectPipeline(&trial, nil, &inventory, pipe.access).root.cost()
		// An exact tie goes to a provably empty access path, which reads nothing (estimator.md §9.1).
		if winner == -1 || cost < winnerCost || (cost == winnerCost && pipelines[i].empty && !pipelines[winner].empty) {
			winner, winnerCost = i, cost
		}
	}
	if winner < 0 {
		return
	}
	plan.phys.relBounds[0] = pipelines[winner].bound
	plan.phys.pkOrdered = pipelines[winner].pkOrdered
	plan.phys.pkReverse = pipelines[winner].pkReverse
	plan.phys.indexOrder = pipelines[winner].indexOrder
}

type joinAlgorithm int

const (
	joinAlgorithmINL joinAlgorithm = iota
	joinAlgorithmHash
	joinAlgorithmNested
)

type joinSearchAccess struct {
	identity scanCandidateIdentity
	bound    *scanBound
	inl      bool
	onIndex  int // -1 means WHERE-derived rather than one authored ON tree
}

type joinSearchStep struct {
	hash      *hashJoinPlan
	algorithm joinAlgorithm
	onIndices []int
}

type joinSearchState struct {
	order               []int
	access              []joinSearchAccess
	steps               []joinSearchStep
	estimate            planEstimate
	satisfiesQueryOrder bool
}

type twoRelationCandidate struct {
	order                  [2]int
	outerIdentity          scanCandidateIdentity
	innerIdentity          scanCandidateIdentity
	algorithm              joinAlgorithm
	outerBound, innerBound *scanBound
	innerINL               *scanBound
	hash                   *hashJoinPlan
}

func compareScanIdentity(a, b scanCandidateIdentity) int {
	if a.kind < b.kind {
		return -1
	}
	if a.kind > b.kind {
		return 1
	}
	return bytes.Compare([]byte(a.indexName), []byte(b.indexName))
}

// A LEFT edge or a non-base driver fixes the orientation, but its staged probe still
// competes with building the inner once. Only two base INNER/CROSS inputs may swap.
func (db *engine) ruleCostedTwoRelationJoin(plan *selectPlan, rels []scopeRel, replay *planReplay) {
	if len(rels) != 2 || len(plan.rels) != 2 || len(plan.joins) != 1 {
		return
	}
	base := func(r planRel) bool {
		return !r.lateral && r.srf == nil && r.cte == nil && r.derived == nil
	}
	orders := [][2]int{{0, 1}}
	if base(plan.rels[0]) && base(plan.rels[1]) && (plan.joins[0].kind == joinInner || plan.joins[0].kind == joinCross) {
		orders = append(orders, [2]int{1, 0})
	} else if plan.phys.relINLBounds[1] == nil || plan.rels[0].lateral {
		return
	}
	var ordinary [2][]scanCandidate
	for i, rel := range plan.rels {
		if base(rel) {
			ordinary[i] = inventoryJoinScanCandidates(plan, rels[i], db)
		} else {
			ordinary[i] = []scanCandidate{scanCandidateForBound(nil, nil)}
		}
	}
	var candidates []twoRelationCandidate
	for _, order := range orders {
		outer, inner := order[0], order[1]
		hash := buildHashJoinPlan(plan, rels, outer, inner)
		for _, oc := range ordinary[outer] {
			if replay != nil && !replay.accept(0, outer, "scan", oc.identity) {
				continue
			}
			for _, ic := range ordinary[inner] {
				base := twoRelationCandidate{
					order: order, outerIdentity: oc.identity, innerIdentity: ic.identity,
					outerBound: oc.bound, innerBound: ic.bound,
				}
				if hash != nil {
					hc := base
					hc.algorithm, hc.hash = joinAlgorithmHash, hash
					candidates = append(candidates, hc)
				}
				base.algorithm = joinAlgorithmNested
				candidates = append(candidates, base)
			}
			inl := plan.inventoryINLCandidates(0, plan.filter, rels[inner], relationColumnRange(plan, outer), db)
			for _, ic := range inl {
				candidates = append(candidates, twoRelationCandidate{
					order: order, outerIdentity: oc.identity, innerIdentity: ic.identity,
					algorithm: joinAlgorithmINL, outerBound: oc.bound, innerINL: ic.bound,
				})
			}
		}
	}
	if len(candidates) == 0 {
		return
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.order != b.order {
			if a.order[0] != b.order[0] {
				return a.order[0] < b.order[0]
			}
			return a.order[1] < b.order[1]
		}
		if c := compareScanIdentity(a.outerIdentity, b.outerIdentity); c != 0 {
			return c < 0
		}
		if c := compareScanIdentity(a.innerIdentity, b.innerIdentity); c != 0 {
			return c < 0
		}
		return a.algorithm < b.algorithm
	})

	winner, winnerCost := -1, int64(0)
	for i, candidate := range candidates {
		if replay != nil && !replay.accept(1, candidate.order[1], planJoinMethod(candidate.algorithm, false, 0), candidate.innerIdentity) {
			continue
		}
		trial := *plan
		trial.phys = plan.phys
		// An explicit two-input permutation selects the INNER-only executor.
		// Fixed joins keep the authored executor, including LEFT null extension.
		if len(orders) == 2 {
			trial.phys.relationOrder = candidate.order[:]
		}
		trial.phys.relBounds = make([]*scanBound, 2)
		trial.phys.relINLBounds = make([]*scanBound, 2)
		trial.phys.relBounds[candidate.order[0]] = candidate.outerBound
		trial.phys.relBounds[candidate.order[1]] = candidate.innerBound
		trial.phys.relINLBounds[candidate.order[1]] = candidate.innerINL
		trial.phys.hashJoin = candidate.hash
		trial.phys.pkOrdered, trial.phys.pkReverse = false, false
		trial.phys.indexOrder = nil
		trial.phys.joinPkOrdered = db.joinPKOrderedForCandidate(&trial, rels)
		trial.phys.topK = nil
		cost := db.estimateSelectPlan(&trial, nil).root.cost()
		if winner == -1 || cost < winnerCost {
			winner, winnerCost = i, cost
		}
	}
	if winner < 0 {
		return
	}
	selected := candidates[winner]
	if len(orders) == 2 {
		plan.phys.relationOrder = selected.order[:]
	}
	plan.phys.relBounds = make([]*scanBound, 2)
	plan.phys.relINLBounds = make([]*scanBound, 2)
	plan.phys.relBounds[selected.order[0]] = selected.outerBound
	plan.phys.relBounds[selected.order[1]] = selected.innerBound
	plan.phys.relINLBounds[selected.order[1]] = selected.innerINL
	plan.phys.hashJoin = selected.hash
}

func cloneJoinSearchState(state joinSearchState) joinSearchState {
	clone := state
	clone.order = append(make([]int, 0, len(state.order)+1), state.order...)
	clone.access = append(make([]joinSearchAccess, 0, len(state.access)+1), state.access...)
	clone.steps = append(make([]joinSearchStep, 0, len(state.steps)+1), state.steps...)
	return clone
}

func compareJoinSearchState(a, b joinSearchState) int {
	for i := 0; i < len(a.order) && i < len(b.order); i++ {
		if a.order[i] < b.order[i] {
			return -1
		}
		if a.order[i] > b.order[i] {
			return 1
		}
	}
	if len(a.order) < len(b.order) {
		return -1
	}
	if len(a.order) > len(b.order) {
		return 1
	}
	for i := range a.access {
		if c := compareScanIdentity(a.access[i].identity, b.access[i].identity); c != 0 {
			return c
		}
		if a.access[i].inl && b.access[i].inl && a.access[i].onIndex != b.access[i].onIndex {
			if a.access[i].onIndex < b.access[i].onIndex {
				return -1
			}
			return 1
		}
	}
	for i := range a.steps {
		if a.steps[i].algorithm < b.steps[i].algorithm {
			return -1
		}
		if a.steps[i].algorithm > b.steps[i].algorithm {
			return 1
		}
		for j := 0; j < len(a.steps[i].onIndices) && j < len(b.steps[i].onIndices); j++ {
			if a.steps[i].onIndices[j] < b.steps[i].onIndices[j] {
				return -1
			}
			if a.steps[i].onIndices[j] > b.steps[i].onIndices[j] {
				return 1
			}
		}
	}
	return 0
}

func joinIslandMask(state joinSearchState, island []int) int {
	mask := 0
	for position, ordinal := range island {
		for _, present := range state.order {
			if present == ordinal {
				mask |= 1 << position
				break
			}
		}
	}
	return mask
}

func joinFrontierIndex(mask int, ordered bool) int {
	if ordered {
		return mask*2 + 1
	}
	return mask * 2
}

func insertJoinFrontier(frontier *[]joinSearchState, candidate joinSearchState) {
	cost, rows, logical := candidate.estimate.cost(), candidate.estimate.rows, candidate.estimate.logicalRows
	for _, prior := range *frontier {
		pcost := prior.estimate.cost()
		weak := pcost <= cost && prior.estimate.rows <= rows && prior.estimate.logicalRows <= logical
		strict := pcost < cost || prior.estimate.rows < rows || prior.estimate.logicalRows < logical
		if (weak && strict) || (pcost == cost && prior.estimate.rows == rows && prior.estimate.logicalRows == logical && compareJoinSearchState(prior, candidate) <= 0) {
			return
		}
	}
	out := (*frontier)[:0]
	for _, prior := range *frontier {
		pcost := prior.estimate.cost()
		// An exact tie reaching this pass already won the structural comparison.
		dominated := cost <= pcost && rows <= prior.estimate.rows && logical <= prior.estimate.logicalRows
		if !dominated {
			out = append(out, prior)
		}
	}
	// The caller reuses its extension slots. Only a surviving state
	// needs to keep a private prefix for the next level.
	pos := len(out)
	for pos > 0 && compareJoinSearchState(out[pos-1], candidate) > 0 {
		pos--
	}
	out = slices.Insert(out, pos, cloneJoinSearchState(candidate))
	*frontier = out
}

// expressionRelationDependencies marks every relation whose columns expr reads, including those a
// nested subquery reads through an outer reference: the touched set (collectTouched) by relation.
func expressionRelationDependencies(plan *selectPlan, expr *rExpr, deps []bool) {
	last := plan.rels[len(plan.rels)-1]
	touched := make([]bool, last.offset+last.colCount)
	collectTouched(expr, 0, touched)
	for ordinal, rel := range plan.rels {
		if slices.Contains(touched[rel.offset:rel.offset+rel.colCount], true) {
			deps[ordinal] = true
		}
	}
}

// An intact ON can be scheduled by this extension exactly when its sole
// missing dependency is the relation being appended (estimator.md §10.1).
func joinDependencies(plan *selectPlan) [][]int {
	deps := make([][]int, len(plan.joins))
	for i, join := range plan.joins {
		if join.on == nil {
			continue
		}
		needed := make([]bool, len(plan.rels))
		needed[i+1] = true
		expressionRelationDependencies(plan, join.on, needed)
		for ordinal, yes := range needed {
			if yes {
				deps[i] = append(deps[i], ordinal)
			}
		}
	}
	return deps
}

// readyJoinOns lists, for each absent relation, the ONs that appending it makes ready. An ON that
// reads only the driver has no missing dependency at any step, so it is ready at the first one
// whichever relation that appends (estimator.md §10.1).
func readyJoinOns(deps [][]int, present []bool) [][]int {
	ready := make([][]int, len(present))
	joined := 0
	for _, yes := range present {
		if yes {
			joined++
		}
	}
nextOn:
	for i, ordinals := range deps {
		missing := -1
		for _, ordinal := range ordinals {
			if !present[ordinal] {
				if missing >= 0 {
					continue nextOn
				}
				missing = ordinal
			}
		}
		if missing >= 0 {
			ready[missing] = append(ready[missing], i)
		} else if joined == 1 && len(ordinals) > 0 {
			for inner, yes := range present {
				if !yes {
					ready[inner] = append(ready[inner], i)
				}
			}
		}
	}
	return ready
}

func (db *engine) installJoinSearchState(plan *selectPlan, state joinSearchState) {
	n := len(plan.rels)
	plan.phys.relationOrder = append([]int(nil), state.order...)
	present := make([]bool, n)
	for _, ordinal := range state.order {
		present[ordinal] = true
	}
	for ordinal := 0; ordinal < n; ordinal++ {
		if !present[ordinal] {
			plan.phys.relationOrder = append(plan.phys.relationOrder, ordinal)
		}
	}
	plan.phys.relBounds = make([]*scanBound, n)
	plan.phys.relINLBounds = make([]*scanBound, n)
	plan.phys.hashJoin = nil
	for position, access := range state.access {
		ordinal := state.order[position]
		if access.inl {
			plan.phys.relINLBounds[ordinal] = access.bound
		} else {
			plan.phys.relBounds[ordinal] = access.bound
		}
	}
	plan.phys.joinSteps = make([]physicalJoinStep, len(state.steps))
	for position, step := range state.steps {
		plan.phys.joinSteps[position] = physicalJoinStep{probeOn: state.access[position+1].onIndex, onIndices: step.onIndices, hashJoin: step.hash}
	}
	plan.phys.pkOrdered, plan.phys.pkReverse, plan.phys.joinPkOrdered = false, false, false
	plan.phys.indexOrder, plan.phys.topK = nil, nil
}

// Different orders of a subset have the same available probe sources.
// Keep only facts local to one small-island search (§10.2).
type joinProbeKey struct{ inner, onIndex, siblings int }

type joinLeafKey struct {
	ordinal int
	bound   *scanBound
}

type joinAccessMemo struct {
	neighbors []int
	probes    map[joinProbeKey][]scanCandidate
	leaves    map[joinLeafKey]planEstimate
}

func newJoinAccessMemo(plan *selectPlan, rels []scopeRel) *joinAccessMemo {
	if len(plan.rels) > joinDPLimit {
		return nil
	}
	memo := &joinAccessMemo{
		neighbors: make([]int, len(plan.rels)),
		probes:    make(map[joinProbeKey][]scanCandidate),
		leaves:    make(map[joinLeafKey]planEstimate),
	}
	if plan.filter == nil {
		return memo
	}
	for i, rel := range rels {
		// An expression key can match without a bare inner column.
		if rel.table != nil && slices.ContainsFunc(rel.table.Indexes, func(idx indexDef) bool { return !idx.allColumns() }) {
			memo.neighbors[i] = -1
		}
	}
	// Only a conjunct touching both the inner and a sibling can bind
	// the inner to that sibling. Keep entire disjunctions together.
	deps := make([]bool, len(plan.rels))
	for _, term := range flattenConjuncts(plan.filter) {
		clear(deps)
		expressionRelationDependencies(plan, term, deps)
		mask := 0
		for i, used := range deps {
			if used {
				mask |= 1 << i
			}
		}
		for i, used := range deps {
			if used {
				memo.neighbors[i] |= mask
			}
		}
	}
	return memo
}

// The prefix is already costed. Reuse scratch slots for the latest
// access and step. Only a complete comparison or the final winner needs
// every physical step installed together.
func (db *engine) refreshJoinSearchState(plan *selectPlan, state *joinSearchState, memo *joinAccessMemo) {
	n := len(state.order)
	inner, access := state.order[n-1], state.access[n-1]
	plan.phys.relBounds[inner], plan.phys.relINLBounds[inner] = nil, nil
	if access.inl {
		plan.phys.relINLBounds[inner] = access.bound
	} else {
		plan.phys.relBounds[inner] = access.bound
	}
	if n == 1 {
		state.estimate = db.estimateRelation(plan, inner, nil).root
		return
	}
	copy(plan.phys.relationOrder, state.order)
	step := state.steps[n-2]
	plan.phys.joinSteps[n-2] = physicalJoinStep{onIndices: step.onIndices, hashJoin: step.hash}
	plan.phys.joinPkOrdered = false
	var leaf planEstimate
	if memo == nil {
		leaf = db.estimateRelation(plan, inner, nil).root
	} else {
		// The same bound object is retained in the scan or probe inventory.
		key := joinLeafKey{inner, access.bound}
		var ok bool
		if leaf, ok = memo.leaves[key]; !ok {
			leaf = db.estimateRelation(plan, inner, nil).root
			memo.leaves[key] = leaf
		}
	}
	state.estimate = db.estimateNWayJoinStep(plan, n, nil, estimatedPlan{root: state.estimate}, estimatedPlan{root: leaf}).root
}

func (db *engine) nwayDriverSatisfiesOrder(plan *selectPlan, rels []scopeRel, driver int) bool {
	if plan.isAgg || plan.hasWindow || plan.distinct || len(plan.order) == 0 || len(plan.orderExprs) != 0 || plan.limit == nil {
		return false
	}
	bound := plan.phys.relBounds[driver]
	if bound != nil && bound.pk == nil {
		return false
	}
	ok, reverse := db.orderSatisfiedByPK(rels[driver].table, plan.rels[driver].offset, plan.order)
	return ok && !reverse
}

func (db *engine) expandJoinSearchState(plan *selectPlan, rels []scopeRel, state joinSearchState, allowed []int, deps [][]int, scans [][]scanCandidate, replay *planReplay, memo *joinAccessMemo, offer func(joinSearchState)) []joinSearchState {
	position := len(state.order)
	if replay != nil && position < len(replay.request) {
		// Limit the inventory before the connected-extension heuristic.
		ordinal := replay.request[position].ordinal
		if ordinal >= len(plan.rels) {
			return nil
		}
		allowed = []int{ordinal}
	}
	n := len(plan.rels)
	present := make([]bool, n)
	var siblingColumns columnRanges
	mask := 0
	for _, ordinal := range state.order {
		present[ordinal] = true
		mask |= 1 << ordinal
		rel := plan.rels[ordinal]
		siblingColumns = append(siblingColumns, columnRange{start: rel.offset, end: rel.offset + rel.colCount})
	}
	inventory := func(inner, onIndex int, where *rExpr) []scanCandidate {
		if memo == nil {
			return plan.inventoryINLCandidates(onIndex, where, rels[inner], siblingColumns, db)
		}
		// A ready ON already has all its other sources in the prefix.
		key := joinProbeKey{inner: inner, onIndex: onIndex}
		if onIndex < 0 {
			key.siblings = mask & memo.neighbors[inner]
			if key.siblings == 0 {
				return nil
			}
		}
		if cached, ok := memo.probes[key]; ok {
			return cached
		}
		probes := plan.inventoryINLCandidates(onIndex, where, rels[inner], siblingColumns, db)
		memo.probes[key] = probes
		return probes
	}
	type inlChoice struct {
		candidate scanCandidate
		onIndex   int
	}
	type extension struct {
		inner int
		inl   []inlChoice
		hash  *hashJoinPlan
	}
	ready := readyJoinOns(deps, present)
	var extensions []extension
	connected := false
	for _, inner := range allowed {
		if present[inner] {
			continue
		}
		onIndices := ready[inner]
		var inl []inlChoice
		for _, onIndex := range onIndices {
			for _, candidate := range inventory(inner, onIndex, nil) {
				inl = append(inl, inlChoice{candidate, onIndex})
			}
		}
		for _, candidate := range inventory(inner, -1, plan.filter) {
			inl = append(inl, inlChoice{candidate, -1})
		}
		hash := buildHashJoinPlanForOns(plan, rels, state.order, inner, onIndices, true)
		connected = connected || hash != nil || len(inl) > 0
		extensions = append(extensions, extension{inner, inl, hash})
	}

	// Restrict the next relation, never the algorithms for it (§10.2).
	var out []joinSearchState
	// Every DP prefix has room for one more step. A greedy walk
	// instead keeps its candidates for the continuation comparison.
	appendStep := func(inner int, access joinSearchAccess, step joinSearchStep) {
		candidate := state
		if offer == nil {
			candidate = cloneJoinSearchState(state)
		}
		candidate.order = append(candidate.order, inner)
		candidate.access = append(candidate.access, access)
		candidate.steps = append(candidate.steps, step)
		db.refreshJoinSearchState(plan, &candidate, memo)
		if offer != nil {
			offer(candidate)
		} else {
			out = append(out, candidate)
		}
	}
	for _, ext := range extensions {
		inner, inl := ext.inner, ext.inl
		if connected && ext.hash == nil && len(inl) == 0 {
			continue
		}
		onIndices := ready[inner]
		sort.SliceStable(inl, func(i, j int) bool {
			if c := compareScanIdentity(inl[i].candidate.identity, inl[j].candidate.identity); c != 0 {
				return c < 0
			}
			return inl[i].onIndex < inl[j].onIndex
		})
		for _, choice := range inl {
			if replay != nil && !replay.accept(position, inner, planJoinMethod(joinAlgorithmINL, true, choice.onIndex), choice.candidate.identity) {
				continue
			}
			appendStep(inner, joinSearchAccess{identity: choice.candidate.identity, bound: choice.candidate.bound, inl: true, onIndex: choice.onIndex}, joinSearchStep{algorithm: joinAlgorithmINL, onIndices: onIndices})
		}
		for _, access := range scans[inner] {
			if ext.hash != nil && (replay == nil || replay.accept(position, inner, "hash", access.identity)) {
				appendStep(inner, joinSearchAccess{identity: access.identity, bound: access.bound, onIndex: -1}, joinSearchStep{algorithm: joinAlgorithmHash, hash: ext.hash, onIndices: onIndices})
			}
			if replay != nil && !replay.accept(position, inner, "nested", access.identity) {
				continue
			}
			appendStep(inner, joinSearchAccess{identity: access.identity, bound: access.bound, onIndex: -1}, joinSearchStep{algorithm: joinAlgorithmNested, onIndices: onIndices})
		}
	}
	return out
}

type joinSearchSegment struct {
	island  []int
	fixed   int
	isFixed bool
}

func joinSearchSegments(plan *selectPlan) []joinSearchSegment {
	isBase := func(ordinal int) bool {
		rel := plan.rels[ordinal]
		return !rel.lateral && rel.srf == nil && rel.cte == nil && rel.derived == nil
	}
	movableEdge := func(right int) bool {
		kind := plan.joins[right-1].kind
		return kind == joinInner || kind == joinCross
	}
	var segments []joinSearchSegment
	for ordinal := 0; ordinal < len(plan.rels); {
		canStart := isBase(ordinal) && (ordinal == 0 || movableEdge(ordinal))
		if !canStart {
			segments = append(segments, joinSearchSegment{fixed: ordinal, isFixed: true})
			ordinal++
			continue
		}
		island := []int{ordinal}
		ordinal++
		for ordinal < len(plan.rels) && isBase(ordinal) && movableEdge(ordinal) {
			island = append(island, ordinal)
			ordinal++
		}
		if len(island) >= 2 {
			segments = append(segments, joinSearchSegment{island: island})
		} else {
			segments = append(segments, joinSearchSegment{fixed: island[0], isFixed: true})
		}
	}
	return segments
}

func (db *engine) initialJoinSearchState(plan *selectPlan, rels []scopeRel, ordinal int, access scanCandidate) joinSearchState {
	state := joinSearchState{order: []int{ordinal}, access: []joinSearchAccess{{identity: access.identity, bound: access.bound, onIndex: -1}}}
	db.refreshJoinSearchState(plan, &state, nil)
	state.satisfiesQueryOrder = db.nwayDriverSatisfiesOrder(plan, rels, ordinal)
	return state
}

func cheaperJoinState(a, b *joinSearchState) bool {
	if ac, bc := a.estimate.cost(), b.estimate.cost(); ac != bc {
		return ac < bc
	}
	return compareJoinSearchState(*a, *b) < 0
}

// Keep the cheapest access per source. A second start can pay more to
// filter early, reducing work at every later join (estimator.md §10.3).
func (db *engine) greedyJoinStarts(plan *selectPlan, rels []scopeRel, island []int, scans [][]scanCandidate) []joinSearchState {
	drivers := make([]joinSearchState, 0, len(island))
	first := 0
	for _, ordinal := range island {
		var best joinSearchState
		for i, access := range scans[ordinal] {
			state := db.initialJoinSearchState(plan, rels, ordinal, access)
			if i == 0 || cheaperJoinState(&state, &best) {
				best = state
			}
		}
		drivers = append(drivers, best)
		if cheaperJoinState(&best, &drivers[first]) {
			first = len(drivers) - 1
		}
	}
	second := -1
	for i := range drivers {
		rows := drivers[i].estimate.rows
		pushed, _ := plan.pushedFilter(island[i])
		if i == first || (pushed == nil && rows >= drivers[first].estimate.rows) {
			continue
		}
		if second < 0 || rows < drivers[second].estimate.rows || rows == drivers[second].estimate.rows && cheaperJoinState(&drivers[i], &drivers[second]) {
			second = i
		}
	}
	starts := []joinSearchState{drivers[first]}
	if second >= 0 {
		starts = append(starts, drivers[second])
	}
	return starts
}

// Expansions for the same source are contiguous. Compare row counts only
// across each source's cheapest access, never between competing algorithms
// for the same join (estimator.md §10.3).
func greedyJoinStep(plan *selectPlan, next []joinSearchState, rows int64, allowAlternative bool) (*joinSearchState, *joinSearchState) {
	var best, smaller *joinSearchState
	position := len(next[0].order) - 1
	for len(next) > 0 {
		source := &next[0]
		next = next[1:]
		for len(next) > 0 && next[0].order[position] == source.order[position] {
			if cheaperJoinState(&next[0], source) {
				source = &next[0]
			}
			next = next[1:]
		}
		if best == nil || cheaperJoinState(source, best) {
			best = source
		}
		if allowAlternative && source.estimate.rows < rows && (smaller == nil ||
			source.estimate.rows < smaller.estimate.rows ||
			source.estimate.rows == smaller.estimate.rows && cheaperJoinState(source, smaller)) {
			smaller = source
		}
	}
	if smaller != nil && best.estimate.rows >= rows {
		if pushed, _ := plan.pushedFilter(best.order[position]); pushed == nil {
			// Keep only this prefix alive, not the entire expansion slice.
			branch := *smaller
			return best, &branch
		}
	}
	return best, nil
}

func (db *engine) searchJoinIsland(plan *selectPlan, rels []scopeRel, prefix *joinSearchState, island []int, replay *planReplay) (joinSearchState, bool) {
	deps := joinDependencies(plan)
	// Ordinary access depends on the relation and query, never the prefix.
	scans := make([][]scanCandidate, len(rels))
	for _, ordinal := range island {
		scans[ordinal] = inventoryJoinScanCandidates(plan, rels[ordinal], db)
	}
	drivers := island
	if replay != nil {
		ordinal := replay.request[0].ordinal
		if ordinal >= len(rels) {
			return joinSearchState{}, false
		}
		scans[ordinal] = slices.DeleteFunc(scans[ordinal], func(c scanCandidate) bool {
			return !replay.accept(0, ordinal, "scan", c.identity)
		})
		if len(scans[ordinal]) == 0 {
			return joinSearchState{}, false
		}
		drivers = []int{ordinal}
	}
	var winner joinSearchState
	var winnerCost int64
	haveWinner := false
	consider := func(state joinSearchState, competing bool) bool {
		cost := state.estimate.cost()
		if competing && len(state.order) == len(plan.rels) {
			db.installJoinSearchState(plan, state)
			plan.phys.joinPkOrdered = state.satisfiesQueryOrder && db.joinPKOrderedForCandidate(plan, rels)
			cost = db.estimateSelectPlan(plan, nil).root.cost()
		}
		if !haveWinner || cost < winnerCost || cost == winnerCost && compareJoinSearchState(state, winner) < 0 {
			winner, winnerCost, haveWinner = state, cost, true
			return true
		}
		return false
	}
	if len(island) <= joinDPLimit {
		memo := newJoinAccessMemo(plan, rels)
		frontiers := make([][]joinSearchState, (1<<len(island))*2)
		firstSize := 1
		if prefix != nil {
			firstSize = 0
			insertJoinFrontier(&frontiers[joinFrontierIndex(0, prefix.satisfiesQueryOrder)], *prefix)
		} else {
			for _, ordinal := range drivers {
				for _, access := range scans[ordinal] {
					state := db.initialJoinSearchState(plan, rels, ordinal, access)
					idx := joinFrontierIndex(joinIslandMask(state, island), state.satisfiesQueryOrder)
					insertJoinFrontier(&frontiers[idx], state)
				}
			}
		}
		bitsByOrdinal := make([]int, len(rels))
		for i, ordinal := range island {
			bitsByOrdinal[ordinal] = 1 << i
		}
		for size := firstSize; size < len(island); size++ {
			for mask := 0; mask < 1<<len(island); mask++ {
				if bits.OnesCount(uint(mask)) != size {
					continue
				}
				for _, ordered := range []bool{false, true} {
					idx := joinFrontierIndex(mask, ordered)
					for _, state := range frontiers[idx] {
						db.expandJoinSearchState(plan, rels, state, island, deps, scans, replay, memo, func(c joinSearchState) {
							next := mask | bitsByOrdinal[c.order[len(c.order)-1]]
							insertJoinFrontier(&frontiers[joinFrontierIndex(next, c.satisfiesQueryOrder)], c)
						})
					}
					frontiers[idx] = nil
				}
			}
		}
		full := (1 << len(island)) - 1
		unordered, ordered := frontiers[joinFrontierIndex(full, false)], frontiers[joinFrontierIndex(full, true)]
		for _, states := range [][]joinSearchState{unordered, ordered} {
			for _, state := range states {
				consider(state, len(unordered)+len(ordered) > 1)
			}
		}
	} else {
		var starts []joinSearchState
		target := len(island)
		if prefix != nil {
			starts = []joinSearchState{*prefix}
			target += len(prefix.order)
		} else {
			starts = db.greedyJoinStarts(plan, rels, drivers, scans)
		}
		var alternate *joinSearchState
		walk := func(state joinSearchState, initial bool) bool {
			var branch *joinSearchState
			for len(state.order) < target {
				// Prune only this walk. The winner may have another continuation.
				if haveWinner && plan.limit == nil && state.estimate.cost() > winnerCost {
					return true
				}
				next := db.expandJoinSearchState(plan, rels, state, island, deps, scans, replay, nil, nil)
				if len(next) == 0 {
					return false
				}
				best, smaller := greedyJoinStep(plan, next, state.estimate.rows, initial && branch == nil)
				state = *best
				if smaller != nil {
					branch = smaller
				}
			}
			if consider(state, len(starts) > 1 || branch != nil || !initial) {
				alternate = branch
			}
			return true
		}
		// Try the selective driver first, then revisit only the winner.
		for i := len(starts) - 1; i >= 0; i-- {
			if !walk(starts[i], true) {
				return joinSearchState{}, false
			}
		}
		if alternate != nil && !walk(*alternate, false) {
			return joinSearchState{}, false
		}
	}
	return winner, haveWinner
}

func (db *engine) appendFixedJoinRelation(plan *selectPlan, rels []scopeRel, prefix *joinSearchState, ordinal int, access joinSearchAccess) joinSearchState {
	var state joinSearchState
	if prefix == nil {
		state = joinSearchState{order: []int{ordinal}, access: []joinSearchAccess{access}}
	} else {
		state = cloneJoinSearchState(*prefix)
		state.order = append(state.order, ordinal)
		state.access = append(state.access, access)
		algorithm := joinAlgorithmNested
		if access.inl {
			algorithm = joinAlgorithmINL
		}
		state.steps = append(state.steps, joinSearchStep{algorithm: algorithm, onIndices: []int{ordinal - 1}})
	}
	state.satisfiesQueryOrder = false
	db.refreshJoinSearchState(plan, &state, nil)
	if access.inl {
		// Preserve the original probe, including partial-index proofs using both ON
		// and WHERE. Every alternative appends the same relation and authored edge.
		hash := buildHashJoinPlanForOns(plan, rels, prefix.order, ordinal, []int{ordinal - 1}, true)
		for _, scan := range inventoryJoinScanCandidates(plan, rels[ordinal], db) {
			for _, algorithm := range []joinAlgorithm{joinAlgorithmHash, joinAlgorithmNested} {
				if algorithm == joinAlgorithmHash && hash == nil {
					continue
				}
				candidate := cloneJoinSearchState(*prefix)
				candidate.order = append(candidate.order, ordinal)
				candidate.access = append(candidate.access, joinSearchAccess{identity: scan.identity, bound: scan.bound})
				candidate.steps = append(candidate.steps, joinSearchStep{algorithm: algorithm, onIndices: []int{ordinal - 1}})
				if algorithm == joinAlgorithmHash {
					candidate.steps[len(candidate.steps)-1].hash = hash
				}
				candidate.satisfiesQueryOrder = false
				db.refreshJoinSearchState(plan, &candidate, nil)
				if candidate.estimate.cost() < state.estimate.cost() ||
					candidate.estimate.cost() == state.estimate.cost() && compareJoinSearchState(candidate, state) < 0 {
					state = candidate
				}
			}
		}
	}
	return state
}

func (db *engine) ruleCostedNWayJoin(plan *selectPlan, rels []scopeRel, replay *planReplay) {
	n := len(plan.rels)
	if n < 3 || len(rels) != n || len(plan.joins)+1 != n {
		return
	}
	segments := joinSearchSegments(plan)
	hasIsland := false
	for _, segment := range segments {
		if !segment.isFixed {
			hasIsland = true
			break
		}
	}
	if !hasIsland && !slices.ContainsFunc(plan.phys.relINLBounds, func(b *scanBound) bool { return b != nil }) {
		return
	}
	legacy := make([]joinSearchAccess, n)
	for ordinal := 0; ordinal < n; ordinal++ {
		bound, inl := plan.phys.relBounds[ordinal], false
		if plan.phys.relINLBounds[ordinal] != nil {
			bound, inl = plan.phys.relINLBounds[ordinal], true
		}
		legacy[ordinal] = joinSearchAccess{identity: scanCandidateForBound(bound, nil).identity, bound: bound, inl: inl, onIndex: ordinal - 1}
	}
	plan.phys = physicalPlan{
		relationOrder: make([]int, n), joinSteps: make([]physicalJoinStep, n-1),
		relBounds: make([]*scanBound, n), relINLBounds: make([]*scanBound, n),
	}
	var state joinSearchState
	haveState := false
	for _, segment := range segments {
		var prefix *joinSearchState
		if haveState {
			prefix = &state
		}
		if segment.isFixed {
			state = db.appendFixedJoinRelation(plan, rels, prefix, segment.fixed, legacy[segment.fixed])
			haveState = true
		} else {
			var ok bool
			state, ok = db.searchJoinIsland(plan, rels, prefix, segment.island, replay)
			if !ok {
				return
			}
			haveState = true
		}
	}
	if !haveState {
		return
	}
	db.installJoinSearchState(plan, state)
	plan.phys.joinPkOrdered = state.satisfiesQueryOrder && db.joinPKOrderedForCandidate(plan, rels)
}

// ruleIndexNestedLoop — index-nested-loop pushdown (cost.md §3 "JOIN"): a join inner relation
// whose primary key / indexed column is compared to a SIBLING column of an earlier relation
// (`a JOIN b ON b.pk = a.x`) is re-materialized per outer row, seeking instead of full-scanning —
// O(N·M) → O(N·log M). Detected from the join's ON and the WHERE. Gated to a base table (an SRF /
// derived table / CTE / lateral item has no store to seek) that is the RIGHT/nullable side of an
// INNER/CROSS/LEFT join (a RIGHT/FULL preserved side cannot be bounded per outer row). rels[0] has
// no earlier relation; relation i's join is plan.joins[i-1]. A non-nil entry takes precedence over
// the once-materialized relBounds.
func (db *engine) ruleIndexNestedLoop(plan *selectPlan, rels []scopeRel) {
	plan.phys.relINLBounds = make([]*scanBound, len(rels))
	for i, rel := range rels {
		if i == 0 || plan.rels[i].srf != nil || plan.rels[i].derived != nil || plan.rels[i].cte != nil || plan.rels[i].lateral {
			continue
		}
		if k := plan.joins[i-1].kind; k != joinInner && k != joinCross && k != joinLeft {
			continue
		}
		plan.phys.relINLBounds[i] = plan.detectINLBound(i-1, rel, db)
	}
}

// ruleOrderByPkScan — ORDER BY satisfied by primary-key scan order (spec/design/cost.md §3): a
// single base table, non-aggregate SELECT whose ORDER BY keys are a prefix of the relation's
// PRIMARY KEY columns — collation-matching the column's stored key form, all in one direction
// (ASC ⇒ forward scan, DESC ⇒ a reverse scan over the full PK) — needs no sort, since the table
// scan already yields rows in that order. The streaming scan then elides the sort (and, with a
// LIMIT, short-circuits a top-N).
// (DISTINCT is allowed: when the scan already yields ORDER BY order, the dedup runs streaming —
// keeping first occurrence in scan order — and the sort is elided, cost.md §3 "DISTINCT".)
func (db *engine) ruleOrderByPkScan(plan *selectPlan, rels []scopeRel) {
	if !plan.isAgg && len(plan.order) > 0 && len(plan.orderExprs) == 0 && len(plan.rels) == 1 &&
		plan.rels[0].srf == nil && plan.rels[0].cte == nil && plan.rels[0].derived == nil &&
		scanBoundHasStorageOrder(plan.phys.relBounds[0]) {
		plan.phys.pkOrdered, plan.phys.pkReverse = db.orderSatisfiedByPK(rels[0].table, plan.rels[0].offset, plan.order)
	}
}

// ruleOrderByIndexScan — ORDER BY satisfied by SECONDARY-INDEX scan order (cost.md §3): when the
// PK scan does NOT satisfy the order but a B-tree index's columns do, and there is a LIMIT, walk
// that index and point-look-up each row — a top-N that avoids the blocking sort. Gated to a LIMIT
// and, when a WHERE bound exists, only when that bound walks the same index in the same order;
// mutually exclusive with pkOrdered.
func (db *engine) ruleOrderByIndexScan(plan *selectPlan, rels []scopeRel) {
	if !plan.isAgg && !plan.hasWindow && !plan.distinct && !plan.phys.pkOrdered && plan.limit != nil &&
		len(plan.order) > 0 && len(plan.orderExprs) == 0 && len(plan.rels) == 1 && plan.rels[0].srf == nil &&
		plan.rels[0].cte == nil && plan.rels[0].derived == nil {
		io := db.orderSatisfiedByIndex(rels[0].table, plan.rels[0].offset, plan.order, plan.accessPredicate())
		if io != nil && indexOrderCompatibleBound(io, plan.phys.relBounds[0]) {
			plan.phys.indexOrder = io
		}
	}
}

func indexOrderCompatibleBound(io *indexOrderPlan, sb *scanBound) bool {
	if sb == nil {
		return true
	}
	return (sb.index != nil && sb.index.nameKey == io.nameKey) ||
		(sb.indexSet != nil && sb.indexSet.nameKey == io.nameKey)
}

// ruleJoinPkOrdered — ORDER BY satisfied by the OUTER relation's PK scan order in a two-table
// INNER/CROSS join (cost.md §3 "JOIN"): the join drives/probes the outer (rels[0]) in PK order, so
// the join output is already in (outer PK, inner key) order — the sort is elided, and with a LIMIT
// the loop short-circuits a top-N. Gated to exactly two non-lateral base relations, an INNER/CROSS
// join, a LIMIT, and a FORWARD outer-PK order with NO key beyond the outer PK (an extra key is a
// real tie-break the outer scan order does not satisfy — the outer PK is not unique over the join
// output). The outer must carry no non-PK bound (a PK bound / no bound keeps it in PK order); the
// optional inner INL must be PK/B-tree so its per-outer materialization preserves eager key order.
func (db *engine) ruleJoinPkOrdered(plan *selectPlan, rels []scopeRel) {
	plan.phys.joinPkOrdered = db.joinPKOrderedForCandidate(plan, rels)
}

func (db *engine) joinPKOrderedForCandidate(plan *selectPlan, rels []scopeRel) bool {
	if len(plan.rels) < 2 || len(rels) != len(plan.rels) || len(plan.joins)+1 != len(plan.rels) {
		return false
	}
	outer := physicalRelOrdinal(plan, 0)
	inner := physicalRelOrdinal(plan, len(plan.rels)-1)
	allInner := true
	for _, join := range plan.joins {
		allInner = allInner && (join.kind == joinInner || join.kind == joinCross)
	}
	allBase := true
	for _, rel := range plan.rels {
		allBase = allBase && !rel.lateral && rel.srf == nil && rel.cte == nil && rel.derived == nil
	}
	if !plan.isAgg && !plan.hasWindow && !plan.distinct && len(plan.order) > 0 && len(plan.orderExprs) == 0 &&
		plan.limit != nil &&
		allInner && allBase &&
		!plan.phys.relBounds[outer].needsEagerScan() &&
		plan.phys.relINLBounds[outer] == nil && joinTopNINLCompatible(plan.phys.relINLBounds[inner]) &&
		len(plan.order) <= len(rels[outer].table.PKIndices()) {
		ok, reverse := db.orderSatisfiedByPK(rels[outer].table, plan.rels[outer].offset, plan.order)
		return ok && !reverse
	}
	return false
}

// joinTopNINLCompatible reports whether the two-table streaming join can open the inner bound once
// per outer row without changing nested-loop order. PK and ordered-B-tree INL materialization emits
// the same key order as the eager INL path. GIN/GiST candidates are explicitly sorted by storage
// key, so the opclass sibling bounds preserve it too.
func joinTopNINLCompatible(sb *scanBound) bool {
	return sb == nil || sb.pk != nil || sb.index != nil || sb.gin != nil || sb.gist != nil
}
