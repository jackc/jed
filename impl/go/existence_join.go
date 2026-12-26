package jed

import "strings"

// A correlated EXISTS selected as a hash semi-join (planner.md §3.3.2).
// Its surrounding NOT, if present, still performs the negation. Keep the
// original subplan for scope, parameter binding and touched-column walks.
type existenceJoin struct {
	anti         bool
	local        *rExpr
	inner, outer []int
	widths       []int
	build        planEstimate
	probeWork    int64

	// As with initPlan, planSubquery excludes these plans from reuse. A new
	// execution of the enclosing SELECT, even nested, starts with no set.
	keys    *stateMap
	scratch []Value
}

func (db *engine) ruleExistenceJoins(plan *selectPlan, rels []scopeRel) {
	if len(rels) != 1 || plan.limit != nil || plan.offset != nil || plan.whereContradiction() {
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
	var calls int64
	for _, term := range flattenConjuncts(filter) {
		anti := term.kind == reNot
		if anti {
			term = term.operand
		}
		if term.kind != reSubquery || term.subKind != sqExists || term.subPlan.sel == nil {
			continue
		}
		if calls == 0 {
			calls = db.estimateSelectedScan(rels[0], plan.phys.relBounds[0], plan.filter).rows
			if calls < 8 {
				return
			}
		}
		join := db.existenceCandidate(term.subPlan.sel, rels[0])
		if join == nil {
			continue
		}
		correlated := db.estimateQueryPlan(*term.subPlan, nil).root
		if join.estimate(calls).cost() < satEstimateMul(calls, correlated.cost()) {
			join.anti = anti
			term.existence = join
			plan.phys.existence = append(plan.phys.existence, join)
		}
	}
}

func (db *engine) existenceCandidate(body *selectPlan, outer scopeRel) *existenceJoin {
	if len(body.rels) != 1 || body.rels[0].lateral || body.filter == nil || body.whereContradiction() ||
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
				ty := inner.table.Columns[a.index].Type
				if !(ty.IsInteger() || ty.IsText()) || !hashJoinTypesEqual(ty, outer.table.Columns[b.index].Type) {
					return nil
				}
				join.inner = append(join.inner, a.index)
				join.outer = append(join.outer, b.index)
				join.widths = append(join.widths, ty.peelWidth())
				width := db.estimateHashWidth(body, a.index, ty)
				join.probeWork = satEstimateAdd(join.probeWork, hashJoinWork(width))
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
	join.build = db.estimateSelectedScan(inner, nil, nil)
	n := join.build.rows
	addPlanUnit(&join.build, estimatorUnitOperatorEval, satEstimateMul(n, estimatorOperatorNodes(join.local)))
	addPlanUnit(&join.build, estimatorUnitHashBuild, satEstimateMul(n, join.probeWork))
	return join
}

func (j *existenceJoin) estimate(calls int64) planEstimate {
	if calls == 0 {
		return planEstimate{}
	}
	e := j.build
	addPlanUnit(&e, estimatorUnitHashProbe, satEstimateMul(calls, j.probeWork))
	return e
}

func (p *selectPlan) closeExistenceJoins() {
	for _, j := range p.phys.existence {
		j.keys.close()
		j.keys, j.scratch = nil, nil
	}
}

func (j *existenceJoin) probe(body *selectPlan, row storedRow, env *evalEnv, m *costMeter) (Value, error) {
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
	scan := store.storeScan(b, false)
	local := *env
	local.outer, local.hostBatch = nil, nil
	for {
		row, err := nextProbeDriver(scan, mask, m)
		if err != nil || row == nil {
			return err
		}
		if j.local != nil {
			keep, err := j.local.evalFilter(row, &local, m)
			if err != nil {
				return err
			}
			if !keep {
				continue
			}
		}
		present, err := j.key(row, j.inner, costs.HashBuild, m)
		if err != nil {
			return err
		}
		if present {
			if _, err := j.keys.insert(j.scratch); err != nil {
				return m.costFirst(err)
			}
		}
	}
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
