package jed

import "strings"

// A correlated EXISTS selected as a semi-join (planner.md §3.3.2–3.3.3).
// Its surrounding NOT, if present, still performs the negation. Keep the
// original subplan for scope, parameter binding and touched-column walks.
type existenceJoin struct {
	anti         bool
	local        *rExpr
	inner, outer []int
	widths       []int
	work         planEstimate // one hash build, or one indexed invocation
	probeWork    int64
	index        *indexBoundPlan
	target       *pkBoundPlan

	// Hash builds alone own execution state. Indexed joins may be shared
	// by concurrent cursors on one prepared statement.
	keys    *stateMap
	scratch []Value
}

func (db *engine) ruleExistenceJoins(plan *selectPlan, rels []scopeRel) {
	if len(rels) != 1 || plan.whereContradiction() {
		return
	}
	r := plan.rels[0]
	if r.srf != nil || r.derived != nil || r.cte != nil || r.lateral {
		return
	}
	filter := plan.postJoinFilter()
	if filter == nil || filter.kind != reAnd && filter.kind != reNot && filter.kind != reSubquery {
		return
	}
	var calls int64 = -1
	for _, term := range flattenConjuncts(filter) {
		anti := term.kind == reNot
		if anti {
			term = term.operand
		}
		if term.kind != reSubquery || term.subKind != sqExists || term.subPlan.sel == nil {
			continue
		}
		if calls < 0 && plan.limit == nil && plan.offset == nil && len(term.subPlan.sel.rels) == 1 {
			calls = db.estimateSelectedScan(rels[0], plan.phys.relBounds[0], plan.filter).rows
		}
		if join := db.existenceCandidate(term.subPlan, rels[0], calls); join != nil {
			join.anti = anti
			term.existence = join
			plan.phys.existence = append(plan.phys.existence, join)
		}
	}
}

func (db *engine) existenceCandidate(sub *queryPlan, outer scopeRel, calls int64) *existenceJoin {
	body := sub.sel
	if len(body.rels) < 1 || len(body.rels) > 2 || body.rels[0].lateral || body.filter == nil || body.whereContradiction() ||
		body.limit != nil || body.offset != nil || body.isAgg || body.having != nil || body.hasWindow ||
		body.distinct || body.distinctOn != 0 || len(body.order) != 0 {
		return nil
	}
	inner, ok := db.planRelScope(body.rels[0])
	if !ok {
		return nil
	}
	for _, expr := range body.projections {
		if expr.kind != reColumn && (expr.kind == reParam || !estimatorLiteral(expr)) {
			return nil
		}
	}
	terms := flattenConjuncts(body.filter)
	if len(terms) > 64 {
		return nil
	}
	join := &existenceJoin{}
	for _, term := range terms {
		if term.kind == reCompare && term.op == opEq {
			a, b := term.lhs, term.rhs
			if a.kind == reOuterColumn {
				a, b = b, a
			}
			if a.kind == reColumn && b.kind == reOuterColumn && b.level == 1 {
				if a.index >= len(inner.table.Columns) {
					return nil
				}
				ty := inner.table.Columns[a.index].Type
				if !existenceKeyTypes(ty, outer.table.Columns[b.index].Type) {
					return nil
				}
				join.inner = append(join.inner, a.index)
				join.outer = append(join.outer, b.index)
				continue
			}
		}
		// No other outer references, subqueries or possibly trapping terms.
		if !pushdownSafe(term) {
			return nil
		}
		join.local = andConjunct(join.local, term)
	}
	if len(join.inner) == 0 {
		return nil
	}
	indexed := db.indexExistenceCandidate(join, body, inner)
	if len(body.rels) == 1 && calls >= 8 {
		for _, column := range join.inner {
			ty := inner.table.Columns[column].Type
			join.widths = append(join.widths, ty.peelWidth())
			width := db.estimateHashWidth(body, column, ty)
			join.probeWork = satEstimateAdd(join.probeWork, hashJoinWork(width))
		}
		join.work = db.estimateSelectedScan(inner, nil, nil)
		n := join.work.rows
		passing, supported := db.existenceBuildRows(join.local, inner, n)
		addPlanUnit(&join.work, estimatorUnitOperatorEval, satEstimateMul(n, estimatorOperatorNodes(join.local)))
		addPlanUnit(&join.work, estimatorUnitHashBuild, satEstimateMul(passing, join.probeWork))
		var probe planEstimate
		if indexed != nil && supported {
			// A repeated tree search has a cost even for a key-only miss.
			// Apply the ranking floor to a copy, leaving EXPLAIN unchanged.
			probe = indexed.work
			probe.units[estimatorUnitIndexFetch] = max(1, probe.units[estimatorUnitIndexFetch])
		} else {
			probe = db.estimateQueryPlan(*sub, nil).root
		}
		if join.estimate(calls).cost() < satEstimateMul(calls, probe.cost()) {
			return join
		}
	}
	return indexed
}

// Structural defaults cannot distinguish a common early match from a rare
// late one. Require direct statistics on every residual term to discount
// the hash build and compare it with a shortened index walk.
func (db *engine) existenceBuildRows(filter *rExpr, rel scopeRel, rows int64) (int64, bool) {
	if filter == nil {
		return rows, true
	}
	if filter.kind != reAnd {
		leaf, ok := db.statisticsLeafSelectivity(filter, rel)
		if !ok {
			return rows, false
		}
		return estimateSelectivity(leaf, rows), true
	}
	for _, term := range flattenConjuncts(filter) {
		if _, ok := db.statisticsLeafSelectivity(term, rel); !ok {
			return rows, false
		}
	}
	// Price the conjunction together so paired bounds use the range estimate.
	return estimateSelectivity(db.predicateSelectivityWithStatistics(filter, rel), rows), true
}

func existenceKeyTypes(a, b dataType) bool {
	return (a.IsInteger() || a.IsText()) && hashJoinTypesEqual(a, b)
}

func (j *existenceJoin) estimate(calls int64) planEstimate {
	if calls == 0 {
		return planEstimate{}
	}
	if j.index != nil {
		return repeatPlanEstimate(j.work, calls)
	}
	e := j.work
	addPlanUnit(&e, estimatorUnitHashProbe, satEstimateMul(calls, j.probeWork))
	return e
}

func (p *selectPlan) closeExistenceJoins() {
	for _, j := range p.phys.existence {
		if j.index != nil {
			continue
		}
		j.keys.close()
		j.keys, j.scratch = nil, nil
	}
}

func (j *existenceJoin) probe(body *selectPlan, row storedRow, env *evalEnv, m *costMeter) (Value, error) {
	if j.index != nil {
		return j.probeIndex(body, row, env, m)
	}
	if j.keys == nil {
		j.keys = newStateMapCharged(env.exec, m.stateCharge())
		j.scratch = make([]Value, len(j.inner))
		if err := j.scan(body, env, m); err != nil {
			return Value{}, err
		}
	}
	present, err := j.key(row, j.outer, costs.HashProbe, m)
	if err != nil || !present {
		return BoolValue(false), err
	}
	_, found, err := j.keys.get(j.scratch)
	return BoolValue(found), err
}

// Build directly from the statement snapshot. The only retained data is
// the ordinary spillable DISTINCT set. A hit needs no second comparison.
func (j *existenceJoin) scan(body *selectPlan, env *evalEnv, m *costMeter) error {
	rel, mask := body.rels[0], body.relMasks[0]
	store := env.exec.lkpStoreScoped(rel.db, rel.tableName)
	b := unboundedBound()
	pages, slabs, err := store.OverlapScanUnits(b, mask)
	if err != nil {
		return err
	}
	m.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs))
	local := *env
	local.outer, local.hostBatch = nil, nil
	// A membership insertion retains its own key. Reuse a single touched
	// row for the build and leave the storage keys in the leaf.
	row := make(storedRow, len(store.colTypes))
	_, _, err = store.rows.foldScan(b, store.leafSrc(), func(leaf *pnode, slot int) error {
		if err := m.Step(); err != nil {
			return err
		}
		m.Charge(costs.StorageRowRead)
		if _, err := store.readMasked(leaf, slot, mask, row); err != nil {
			return err
		}
		if j.local != nil {
			keep, err := j.local.evalFilter(row, &local, m)
			if err != nil || !keep {
				return err
			}
		}
		present, err := j.key(row, j.inner, costs.HashBuild, m)
		if err != nil || !present {
			return err
		}
		if _, err := j.keys.insert(j.scratch); err != nil {
			return m.costFirst(err)
		}
		return nil
	})
	return err
}

// The set stores values, so charge hashJoinRowKey's component widths
// without allocating a second framed encoding. Text has a two-byte
// terminator and an escape byte per NUL (encoding.md §2.4).
func (j *existenceJoin) key(row storedRow, slots []int, unit int64, m *costMeter) (bool, error) {
	present := true
	for i, slot := range slots {
		if err := m.Step(); err != nil {
			return false, err
		}
		v, err := residentValue(row[slot])
		if err != nil {
			return false, err
		}
		j.scratch[i] = v
		width := j.widths[i]
		if v.IsNull() {
			width = 0
			present = false
		} else if width == 0 {
			text := v.str()
			width = len(text) + 2 + strings.Count(text, "\x00")
		}
		m.Charge(unit * hashJoinWork(int64(width)))
	}
	return present, nil
}
