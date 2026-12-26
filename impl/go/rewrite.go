package jed

// Logical rewrite rules — Stage 2 of the planner (spec/design/planner.md §3). The stage runs after
// resolve has built the logical plan and before optimizeSelect chooses access paths. Its rules are
// pure plan→plan transforms: they never execute anything and never read a parameter value.
//
// The predicate rewrite fills eligible CROSS edges from WHERE equality keys (§3.3.1) and records
// three decisions in plan.pushdown. The original filter remains available to access-path proofs.
//
//   - contradiction: the WHERE's top-level AND-chain is provably never TRUE from plan-time
//     literals alone, so no relation is read and the FROM produces no rows (planner.md §3.1);
//   - WHERE pushdown: each structurally safe single-relation conjunct of a relation no outer join
//     NULL-extends moves into a derived table's body, or runs as that relation's rows are read, and
//     only the remaining conjuncts are re-applied to the joined rows (planner.md §3.2);
//   - ON pushdown: the same for a join's ON conjunct over the join's NULL-extended side, or either
//     side of an INNER join (planner.md §3.3).
//
// A body pushdown is the one decision that changes a predicate: planSelect plans the derived body
// again with the moved conjuncts appended to its WHERE — to each SELECT of a set operation, and
// below a grouped SELECT's grouping (bodyPushes).

import "slices"

// The resolver makes every PK-dependent column groupable. For simple grouped
// outputs we can discard unused dependent keys before choosing scan columns.
// Only grouped-row slots move. Aggregate inputs remain in source coordinates.
func pruneDependentGroupKeys(p *selectPlan, explicit int) {
	width := len(p.groupKeys)
	if explicit == width || len(p.groupSets) != 1 || !slices.Equal(p.groupSets[0].keyCols, p.groupKeys) ||
		len(p.groupExprs) != 0 || len(p.groupingSpecs) != 0 || p.hasWindow || p.having != nil {
		return
	}
	for _, a := range p.aggSpecs {
		if a.plan == planMode || a.osaFrac != nil || a.hypo != nil || a.host != nil {
			return
		}
	}
	used := make([]bool, width)
	mark := func(i int) {
		if i < width {
			used[i] = true
		}
	}
	outputs := [][]*rExpr{p.projections, p.orderExprs}
	for _, exprs := range outputs {
		for _, e := range exprs {
			if e.kind != reColumn {
				return
			}
			mark(e.index)
		}
	}
	for _, key := range p.order {
		mark(key.idx)
	}
	position := make([]int, width)
	keys := p.groupKeys[:0]
	for i, col := range p.groupKeys {
		if i < explicit || used[i] {
			position[i] = len(keys)
			keys = append(keys, col)
		}
	}
	if len(keys) == width {
		return
	}
	rebase := func(i int) int {
		if i < width {
			return position[i]
		}
		return i - (width - len(keys))
	}
	for _, exprs := range outputs {
		for i, e := range exprs {
			if idx := rebase(e.index); idx != e.index {
				// ORDER BY and the projection may share a resolved expression.
				col := *e
				col.index = idx
				exprs[i] = &col
			}
		}
	}
	for i := range p.order {
		p.order[i].idx = rebase(p.order[i].idx)
	}
	p.groupKeys = keys
	p.groupSets[0].keyCols = keys
	p.groupSets[0].slotSrc = p.groupSets[0].slotSrc[:len(keys)]
}

// wherePushdown is the stage-2 predicate split. relFilters / relLocal hold one entry per relation
// (nil: nothing scan-pushed); residual is the post-join WHERE when whereSplit (nil when every
// conjunct moved); onResidual[k] is join k's remaining ON when onSplit[k].
type wherePushdown struct {
	contradiction bool
	// relFilters are the scan-pushed filters in the plan's global slot numbering (EXPLAIN, estimator).
	relFilters []*rExpr
	// relLocal are the same filters rebased to the relation's own row (execution).
	relLocal []*rExpr
	// whereSplit reports that at least one WHERE conjunct moved, so residual replaces filter.
	whereSplit bool
	residual   *rExpr
	// onSplit[k] reports that join k's ON lost at least one conjunct; onResidual[k] then replaces it
	// at execution (nil: the join has no ON predicate left).
	onSplit    []bool
	onResidual []*rExpr
	// bodyPushes[i] is the conjuncts moved into derived relation i's body, rebased to the body's
	// output columns, in source order. planSelect consumes it by planning the body again.
	bodyPushes [][]*rExpr
	// access is the stage-3 access predicate when an ON conjunct was scan-pushed: the complete WHERE
	// AND each scan-pushed ON conjunct in source order (nil: the access predicate is the WHERE).
	access *rExpr
}

// postJoinFilter is the WHERE that remains to be evaluated over the joined rows: the residual after
// a WHERE pushdown, otherwise the complete WHERE. A contradiction never reaches it (no row is
// produced).
func (sp *selectPlan) postJoinFilter() *rExpr {
	if sp.pushdown != nil && !sp.pushdown.contradiction && sp.pushdown.whereSplit {
		return sp.pushdown.residual
	}
	return sp.filter
}

// joinOn is the ON that join k evaluates over its candidate pairs: the residual after an ON
// pushdown (nil when nothing remains), otherwise the complete ON (planner.md §3.3).
func (sp *selectPlan) joinOn(k int) *rExpr {
	if pd := sp.pushdown; pd != nil && !pd.contradiction && pd.onSplit != nil && pd.onSplit[k] {
		return pd.onResidual[k]
	}
	return sp.joins[k].on
}

// accessPredicate is the predicate stage 3 reads for single-relation access paths: the complete
// WHERE, AND every ON conjunct scan-pushed to a relation — for its relation such a conjunct is a
// WHERE conjunct, so it may bound that relation's scan (planner.md §3.3).
func (sp *selectPlan) accessPredicate() *rExpr {
	if pd := sp.pushdown; pd != nil && !pd.contradiction && pd.access != nil {
		return pd.access
	}
	return sp.filter
}

// whereContradiction reports that stage 2 proved the WHERE never TRUE.
func (sp *selectPlan) whereContradiction() bool {
	return sp.pushdown != nil && sp.pushdown.contradiction
}

// pushedFilter returns relation ri's scan-pushed filter, global (glob) and rebased (local), or nils.
func (sp *selectPlan) pushedFilter(ri int) (glob, local *rExpr) {
	if sp.pushdown == nil || sp.pushdown.contradiction || sp.pushdown.relFilters == nil {
		return nil, nil
	}
	return sp.pushdown.relFilters[ri], sp.pushdown.relLocal[ri]
}

// pushedConjunct is one conjunct moved by stage 2, in source order: to relation ri's body (body,
// rebased to the body's output columns) or to its scan.
type pushedConjunct struct {
	expr *rExpr
	ri   int
	body bool
	on   bool
}

// rewriteWhere is the stage-2 driver: contradiction detection first (it subsumes pushdown), then
// ON pushdown (join order) and WHERE pushdown, whose moved conjuncts are collected in that source
// order. A plan without a WHERE or an ON is untouched.
func rewriteWhere(plan *selectPlan, rels []scopeRel) {
	var conjuncts []*rExpr
	if plan.filter != nil {
		flattenEstimatorBoolean(plan.filter, reAnd, &conjuncts)
		if whereConjunctsContradict(conjuncts) {
			plan.pushdown = &wherePushdown{contradiction: true}
			return
		}
	}
	// Keep the complete filter for access proofs, including an inl@where replay.
	remaining := whereJoinEdges(plan, rels, conjuncts)
	whereSplit := len(remaining) != len(conjuncts)
	bodies := make([]*queryPlan, len(plan.rels))
	for i, rel := range plan.rels {
		bodies[i] = bodyPushable(rel)
	}
	// target decides the form a pushdown-safe single-relation conjunct takes (planner.md §3.2):
	// into a body-pushable derived body when every referenced output is a bare body column, else
	// a scan pushdown when the SELECT has another relation to join, else nothing.
	target := func(c *rExpr, ri int) (pushedConjunct, bool) {
		if !pushdownSafe(c) {
			return pushedConjunct{}, false
		}
		// A conjunct that may separate equal values moves only into a body that matches no rows
		// (planner.md §3.2).
		if body := bodies[ri]; body != nil && (!conjunctLossy(c) || nonMatchingBody(body)) {
			if moved, ok := bodyConjunct(c, plan.rels[ri].offset, body); ok {
				return pushedConjunct{expr: moved, ri: ri, body: true}, true
			}
		}
		// A dependent join reruns the body for each left row. It has no separate scan filter.
		if plan.rels[ri].lateral || len(plan.rels) < 2 {
			return pushedConjunct{}, false
		}
		return pushedConjunct{expr: c, ri: ri}, true
	}

	var pushes []pushedConjunct
	onSplit := make([]bool, len(plan.joins))
	onResidual := make([]*rExpr, len(plan.joins))
	// prefixNullable[i] marks a relation NULL-extended by an earlier join (joins[0..k-1]).
	prefixNullable := make([]bool, len(plan.rels))
	for k, j := range plan.joins {
		if j.on != nil {
			var onConjuncts []*rExpr
			flattenEstimatorBoolean(j.on, reAnd, &onConjuncts)
			var residual []*rExpr
			for _, c := range onConjuncts {
				ri, ok := conjunctSingleRelation(plan, c)
				if ok && onPushdownSide(j.kind, k, ri, prefixNullable) {
					if p, ok := target(c, ri); ok {
						p.on = true
						pushes = append(pushes, p)
						onSplit[k] = true
						continue
					}
				}
				residual = append(residual, c)
			}
			for _, c := range residual {
				onResidual[k] = andConjunct(onResidual[k], c)
			}
		}
		markJoinNullable(prefixNullable, j.kind, k)
	}

	var residual *rExpr
	nullable := prefixNullable // after the loop: every relation an outer join NULL-extends
	for _, c := range remaining {
		if ri, ok := conjunctSingleRelation(plan, c); ok && !nullable[ri] {
			if p, ok := target(c, ri); ok {
				pushes = append(pushes, p)
				whereSplit = true
				continue
			}
		}
		if c.kind == reOr {
			pushes = appendNecessaryFilters(plan, c, pushes)
		}
		residual = andConjunct(residual, c)
	}
	if !whereSplit && len(pushes) == 0 {
		return
	}
	pd := &wherePushdown{
		relFilters: make([]*rExpr, len(plan.rels)), relLocal: make([]*rExpr, len(plan.rels)),
		whereSplit: whereSplit, residual: residual,
		onSplit: onSplit, onResidual: onResidual,
		bodyPushes: make([][]*rExpr, len(plan.rels)),
	}
	access := plan.filter
	for _, p := range pushes {
		if p.body {
			pd.bodyPushes[p.ri] = append(pd.bodyPushes[p.ri], p.expr)
			continue
		}
		pd.relFilters[p.ri] = andConjunct(pd.relFilters[p.ri], p.expr)
		if p.on {
			access = andConjunct(access, p.expr)
			pd.access = access
		}
	}
	for ri, f := range pd.relFilters {
		if f != nil {
			// A relation's pushed ON and WHERE conjuncts form one filter, cost-ordered together
			// (planner.md §3.0).
			f = orderFilterConjuncts(f)
			pd.relFilters[ri] = f
			pd.relLocal[ri] = rebaseColumns(f, plan.rels[ri].offset)
		}
	}
	plan.pushdown = pd
}

// whereJoinEdges moves a pair's safe equalities onto the edge introducing
// its later relation. One partner per edge keeps the whole ON ready as soon
// as those inputs meet, including in a cyclic join graph (planner.md §3.3.1).
func whereJoinEdges(plan *selectPlan, rels []scopeRel, terms []*rExpr) []*rExpr {
	if len(terms) == 0 || len(terms) > 64 || !slices.ContainsFunc(plan.joins, func(j planJoin) bool { return j.kind == joinCross }) ||
		!safeInnerChain(plan) {
		return terms
	}
	// One-based partner ordinal, zero for an unfilled edge.
	partners := make([]int, len(plan.joins))
	remaining := terms[:0]
	for _, c := range terms {
		if c.kind != reCompare || c.op != opEq || c.lhs.kind != reColumn || c.rhs.kind != reColumn {
			remaining = append(remaining, c)
			continue
		}
		a, b := relationOfSlot(plan, c.lhs.index), relationOfSlot(plan, c.rhs.index)
		l, r := min(a, b), max(a, b)
		lt, lok := hashJoinColumnType(rels, c.lhs.index)
		rt, rok := hashJoinColumnType(rels, c.rhs.index)
		if l < 0 || l == r || !lok || !rok || !hashJoinTypesEqual(lt, rt) || !hashJoinKeyableType(lt) {
			remaining = append(remaining, c)
			continue
		}
		j := &plan.joins[r-1]
		if partners[r-1] != l+1 && (j.kind != joinCross || j.on != nil) {
			remaining = append(remaining, c)
			continue
		}
		partners[r-1] = l + 1
		j.kind, j.on = joinInner, andConjunct(j.on, c)
	}
	return remaining
}

func safeInnerChain(plan *selectPlan) bool {
	for _, r := range plan.rels {
		if r.lateral || r.srf != nil || r.derived != nil || r.cte != nil {
			return false
		}
	}
	for _, j := range plan.joins {
		if j.kind != joinCross && j.kind != joinInner {
			return false
		}
	}
	return !plan.joinMayTrap() && (plan.filter == nil || pushdownSafe(plan.filter))
}

// onPushdownSide reports whether join k's kind lets an ON conjunct over relation ri move to that
// relation (planner.md §3.3): either input of INNER, the NULL-extended input of LEFT/RIGHT, never
// FULL. A left input must not already be NULL-extended by an earlier join.
func onPushdownSide(kind joinKind, k, ri int, prefixNullable []bool) bool {
	right := ri == k+1
	switch kind {
	case joinInner:
		return right || ri <= k && !prefixNullable[ri]
	case joinLeft:
		return right
	case joinRight:
		return ri <= k && !prefixNullable[ri]
	default:
		return false
	}
}

// markJoinNullable records the relations join k NULL-extends in the left-deep FROM: joins[k]
// attaches rels[k+1] to the accumulated rels[0..k].
func markJoinNullable(nullable []bool, kind joinKind, k int) {
	if kind == joinLeft || kind == joinFull {
		nullable[k+1] = true
	}
	if kind == joinRight || kind == joinFull {
		for i := 0; i <= k; i++ {
			nullable[i] = true
		}
	}
}

// bodyPushable returns a derived relation's body when conjuncts may move into it (planner.md §3.2):
// a body-pushable SELECT or a set operation of them. nil otherwise (any
// other relation, or a VALUES / nested WITH body).
func bodyPushable(rel planRel) *queryPlan {
	if rel.derived == nil || !queryBodyPushable(rel.derived) {
		return nil
	}
	return rel.derived
}

// queryBodyPushable is the structural half of body-pushability (planner.md §3.2): a SELECT with no
// LIMIT or OFFSET that is either ungrouped or grouped by exactly one grouping set with at least one
// key (window functions admitted — bodyInputColumn then requires every window to partition by the
// column; DISTINCT ON admitted — it then requires the column to be an ON key); or a set operation
// without LIMIT/OFFSET whose two arms are body-pushable.
func queryBodyPushable(q *queryPlan) bool {
	switch {
	case q.sel != nil:
		b := q.sel
		if b.limit != nil || b.offset != nil {
			return false
		}
		return !b.isAgg || len(b.groupSets) == 1 && len(b.groupKeys) > 0
	case q.setop != nil:
		so := q.setop
		return so.limit == nil && so.offset == nil && queryBodyPushable(&so.lhs) && queryBodyPushable(&so.rhs)
	default:
		return false
	}
}

// bodyInputColumn returns the FROM slot a body-pushable SELECT's output column j reads, false when
// the select-list item is not a bare column. In a grouped body the item must be a grouping column:
// a plain input column of the master grouping list (an expression key's synthetic slot is not).
// Below a window the item's slot must also be a bare PARTITION BY key of every window function, so a
// conjunct over it keeps or drops whole partitions. Under DISTINCT ON the slot must be a bare ON key,
// so a conjunct over it keeps or drops whole key classes and never changes which row of a class
// survives (grammar.md §11.1).
func bodyInputColumn(b *selectPlan, j int) (int, bool) {
	if j < 0 || j >= len(b.projections) || b.projections[j].kind != reColumn {
		return 0, false
	}
	idx := b.projections[j].index
	if b.hasWindow {
		for k := range b.windowSpecs {
			if !slices.Contains(b.windowSpecs[k].partition, idx) {
				return 0, false
			}
		}
	}
	if b.distinctOn > 0 && !slices.ContainsFunc(b.order[:b.distinctOn], func(k orderSlot) bool { return k.idx == idx }) {
		return 0, false
	}
	if !b.isAgg {
		return idx, true
	}
	if idx >= len(b.groupKeys) {
		return 0, false
	}
	width := 0
	for _, rel := range b.rels {
		width += rel.colCount
	}
	if gk := b.groupKeys[idx]; gk < width {
		return gk, true
	}
	return 0, false
}

// bodyOutputPushable reports whether output column j of a body-pushable plan reads a bare body
// column in every SELECT it combines, each of a type the set operations widen to want without a
// value change or through a widening cast (armWidening, planner.md §3.6).
func bodyOutputPushable(q *queryPlan, j int, want resolvedType) bool {
	if q.sel != nil {
		_, ok := bodyInputColumn(q.sel, j)
		_, widens := armWidening(q.sel.columnTypes[j], want)
		return ok && widens
	}
	so := q.setop
	return bodyOutputPushable(&so.lhs, j, want) && bodyOutputPushable(&so.rhs, j, want)
}

// bodyConjunct returns a pushdown-safe conjunct over a derived relation (whose columns start at
// offset) rebased to the body's output-column numbering, false when a referenced output column is
// not body-pushable (bodyOutputPushable). replanPushedBodies later substitutes each output column
// with the body column it reads, separately in each set-operation arm.
func bodyConjunct(c *rExpr, offset int, body *queryPlan) (*rExpr, bool) {
	types := body.columnTypes()
	ok := true
	var walk func(e *rExpr)
	walk = func(e *rExpr) {
		if e == nil || !ok {
			return
		}
		if e.kind == reColumn {
			j := e.index - offset
			ok = j >= 0 && j < len(types) && bodyOutputPushable(body, j, types[j])
			return
		}
		for _, child := range rexprChildren(e) {
			walk(child)
		}
	}
	walk(c)
	if !ok {
		return nil, false
	}
	return rebaseColumns(c, offset), true
}

// substituteBodyColumns clones a conjunct in a body's output-column numbering with every column
// replaced by the FROM slot that SELECT body's output reads. want is the outermost body's output
// types, which the conjunct was resolved against: an output the set operations widen with a value
// change is read through the widening cast (planner.md §3.6). bodyConjunct already proved each
// reference maps.
func substituteBodyColumns(e *rExpr, body *selectPlan, want []resolvedType) *rExpr {
	return mapPushedColumns(e, func(col *rExpr) *rExpr {
		j := col.index
		c := *col
		c.index, _ = bodyInputColumn(body, j)
		if target, _ := armWidening(body.columnTypes[j], want[j]); target != nil {
			return &rExpr{kind: reCast, operand: &c, result: *target, trap: trapNone}
		}
		return &c
	})
}

// mapPushedColumns clones a pushdown-safe tree with every column node replaced by column(node).
// Only the pushdownSafe node kinds reach it; their children live in lhs / rhs / operand / sargs.
func mapPushedColumns(e *rExpr, column func(*rExpr) *rExpr) *rExpr {
	if e == nil {
		return nil
	}
	if e.kind == reColumn {
		return column(e)
	}
	c := *e
	c.lhs = mapPushedColumns(e.lhs, column)
	c.rhs = mapPushedColumns(e.rhs, column)
	c.operand = mapPushedColumns(e.operand, column)
	if e.sargs != nil {
		c.sargs = make([]*rExpr, len(e.sargs))
		for i, a := range e.sargs {
			c.sargs[i] = mapPushedColumns(a, column)
		}
	}
	return &c
}

// whereContradicts flattens a WHERE's top-level AND-chain and applies the plan-time contradiction
// proof. UPDATE/DELETE call it on their resolved, unfolded WHERE (planner.md §3.1), so the proof never
// depends on an uncorrelated subquery's folded value. nil (no WHERE) never contradicts.
func whereContradicts(filter *rExpr) bool {
	if filter == nil {
		return false
	}
	var conjuncts []*rExpr
	flattenEstimatorBoolean(filter, reAnd, &conjuncts)
	return whereConjunctsContradict(conjuncts)
}

// whereConjunctsContradict is the plan-time contradiction proof (planner.md §3.1): a literal FALSE
// or NULL conjunct, a comparison between two literals that is never TRUE, or the estimator's
// same-operand literal contradiction inventory (`x op NULL`, conflicting equalities, an empty range)
// restricted to comparisons whose operand is a bare column — a column has one value per row, while
// a structurally equal volatile expression (`random() > 0.9 AND random() < 0.1`) does not. A missed
// proof only forgoes the optimization; a false proof would drop rows, so every rule is sound under
// three-valued logic.
func whereConjunctsContradict(conjuncts []*rExpr) bool {
	var columnComparisons []*rExpr
	for _, c := range conjuncts {
		switch c.kind {
		case reConstNull:
			return true
		case reConstBool:
			if !c.cBool {
				return true
			}
		case reParam:
			if estimatorIsNull(c) {
				return true
			}
			if v := estimatorValue(c); v != nil && v.kind == reConstBool && !v.cBool {
				return true
			}
		case reCompare:
			if literalComparisonFalse(c) {
				return true
			}
			if comparison, ok := estimatorComparisonParts(c); ok && comparison.operand.kind == reColumn {
				columnComparisons = append(columnComparisons, c)
			}
		}
	}
	return estimatorConjunctionContradictory(columnComparisons)
}

// literalComparisonFalse proves a comparison between two plan-time literals never TRUE. Text keeps
// the estimator's byte-identity restriction to equality (ordering may use a collation).
func literalComparisonFalse(c *rExpr) bool {
	if c.op != opEq && c.op != opLt && c.op != opLe && c.op != opGt && c.op != opGe {
		return false
	}
	if !estimatorLiteral(c.lhs) || !estimatorLiteral(c.rhs) {
		return false
	}
	if estimatorIsNull(c.lhs) || estimatorIsNull(c.rhs) {
		return true
	}
	lhs, rhs := estimatorValue(c.lhs), estimatorValue(c.rhs)
	if lhs == nil || rhs == nil {
		return false
	}
	if (lhs.kind == reConstText || rhs.kind == reConstText) && c.op != opEq {
		return false
	}
	order, ok := estimatorLiteralCmp(lhs, rhs)
	return ok && !estimatorComparisonSatisfied(order, c.op)
}

// Once physical order is fixed, the exact disjunction can reject crossed
// pairs at the first step with both inputs, before probing any later tables.
func placePairFilter(plan *selectPlan) {
	n := len(plan.rels)
	pd, order := plan.pushdown, plan.phys.relationOrder
	if n < 3 || pd == nil || pd.contradiction || len(order) != n || len(plan.phys.joinSteps) != n-1 {
		return
	}
	c := plan.postJoinFilter()
	if c == nil || c.kind != reOr || !pushdownSafe(plan.filter) {
		return
	}
	pair := appendNecessaryFilters(plan, c, nil)
	if len(pair) != 2 {
		return
	}
	pos := max(slices.Index(order, pair[0].ri), slices.Index(order, pair[1].ri))
	if pos <= 0 || pos == n-1 {
		return
	}
	indices := plan.phys.joinSteps[pos-1].onIndices
	if len(indices) == 0 {
		return
	}
	k := indices[len(indices)-1]
	if on := plan.joinOn(k); on != nil {
		pd.onResidual[k] = andConjunct(on, c)
		pd.onSplit[k] = true
		pd.residual, pd.whereSplit = nil, true
	}
}

// For (A1 AND B1) OR (A2 AND B2) each input must pass its own OR.
// Keep the original test above the join to reject crossed pairs.
func appendNecessaryFilters(plan *selectPlan, c *rExpr, pushes []pushedConjunct) []pushedConjunct {
	if c.lhs.kind != reAnd || c.rhs.kind != reAnd || !pushdownSafe(c) {
		return pushes
	}
	for _, j := range plan.joins {
		if j.kind != joinInner && j.kind != joinCross || j.on != nil && !pushdownSafe(j.on) {
			return pushes
		}
	}
	for _, r := range plan.rels {
		if r.lateral || r.derived != nil || r.cte != nil || r.srf != nil {
			return pushes
		}
	}
	a, b, x, y := c.lhs.lhs, c.lhs.rhs, c.rhs.lhs, c.rhs.rhs
	for _, e := range []*rExpr{a, b, x, y} {
		if e.kind != reCompare || e.op != opEq || e.lhs.kind != reColumn || !estimatorLiteral(e.rhs) {
			return pushes
		}
	}
	if a.lhs.index != x.lhs.index {
		x, y = y, x
	}
	if a.lhs.index != x.lhs.index || b.lhs.index != y.lhs.index {
		return pushes
	}
	i, j := relationOfSlot(plan, a.lhs.index), relationOfSlot(plan, b.lhs.index)
	if i < 0 || j < 0 || i == j {
		return pushes
	}
	return append(pushes,
		pushedConjunct{ri: i, expr: &rExpr{kind: reOr, lhs: a, rhs: x}},
		pushedConjunct{ri: j, expr: &rExpr{kind: reOr, lhs: b, rhs: y}},
	)
}

// conjunctSingleRelation returns the one relation whose columns c references, false when it
// references none or several.
func conjunctSingleRelation(plan *selectPlan, c *rExpr) (int, bool) {
	owner := -1
	ok := true
	var walk func(e *rExpr)
	walk = func(e *rExpr) {
		if e == nil || !ok {
			return
		}
		if e.kind == reColumn {
			ri := relationOfSlot(plan, e.index)
			if ri < 0 || owner >= 0 && owner != ri {
				ok = false
				return
			}
			owner = ri
			return
		}
		for _, child := range rexprChildren(e) {
			walk(child)
		}
	}
	walk(c)
	return owner, ok && owner >= 0
}

func relationOfSlot(plan *selectPlan, slot int) int {
	for i, rel := range plan.rels {
		if slot >= rel.offset && slot < rel.offset+rel.colCount {
			return i
		}
	}
	return -1
}

// pushdownSafe is the safe-conjunct gate (planner.md §3.5): the conjunct must be unable to trap and
// must read nothing but the row, constants and parameters — so evaluating it on a row the join would
// never have produced can raise no error a non-pushed plan would not, and its value is the same
// wherever it runs. The admitted shapes are boolean combinations (AND/OR/NOT) of comparisons, IS
// [NOT] NULL, IS [NOT] DISTINCT FROM, and LIKE / ILIKE with a proven pattern, over non-trapping
// value expressions (nonTrapping: columns, literals, parameters, and the classified casts and
// functions), plus a boolean-valued non-trapping expression. A collated ordering comparison is
// excluded (its sort-key kernel can fail on unloaded data); every other node kind — arithmetic,
// trapping casts and functions, subqueries, outer references — stays in the residual.
func pushdownSafe(e *rExpr) bool {
	switch e.kind {
	case reAnd, reOr:
		return pushdownSafe(e.lhs) && pushdownSafe(e.rhs)
	case reInList:
		for _, operand := range e.sargs {
			if !pushdownSafe(operand) {
				return false
			}
		}
		return true
	case reNot:
		return pushdownSafe(e.operand)
	case reCompare:
		if e.collation != nil && e.op != opEq && e.op != opNe {
			return false
		}
		return nonTrapping(e.lhs) && nonTrapping(e.rhs)
	case reDistinct:
		return nonTrapping(e.lhs) && nonTrapping(e.rhs)
	case reIsNull:
		return nonTrapping(e.operand)
	case reLike:
		return nonTrapping(e.lhs) && likePatternProven(e.rhs)
	case reRegex:
		return nonTrapping(e.lhs) &&
			regexPatternProven(e.rxProgram != nil, e.rhs, e.insensitive, e.rxSimilar)
	default:
		return nonTrapping(e)
	}
}

// andConjunct appends c to a left-deep AND chain (source order is preserved by the caller).
func andConjunct(acc, c *rExpr) *rExpr {
	if acc == nil {
		return c
	}
	return &rExpr{kind: reAnd, lhs: acc, rhs: c}
}

// rebaseColumns clones a pushdown-safe tree with every column slot shifted down by offset, so it
// evaluates against the relation's own row. Only the pushdownSafe node kinds reach it.
func rebaseColumns(e *rExpr, offset int) *rExpr {
	return mapPushedColumns(e, func(col *rExpr) *rExpr {
		c := *col
		c.index -= offset
		return &c
	})
}
