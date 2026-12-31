package jed

// A correlated EXISTS selected as a semi-join (planner.md §3.3.2–3.3.3).
// Its surrounding NOT, if present, still performs the negation. Keep the
// original subplan for scope, parameter binding and touched-column walks.
type existenceJoin struct {
	anti         bool
	local        *rExpr
	candidate    *rExpr // correlated comparisons after exact-key lookup
	inner, outer []int
	parts        []hashJoinPart
	work         planEstimate // one hash build, or one indexed invocation
	probeWork    int64
	index        *indexBoundPlan
	target       *pkBoundPlan

	// Hash builds alone own execution state. Indexed joins may be shared
	// by concurrent cursors on one prepared statement.
	keys    *stateMap
	buckets *spillHashTable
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
	var residual *rExpr
	for _, term := range terms {
		if term.kind == reCompare {
			a, b := term.lhs, term.rhs
			if a.kind == reOuterColumn {
				a, b = b, a
			}
			if a.kind == reColumn && b.kind == reOuterColumn && b.level == 1 {
				if a.index >= len(inner.table.Columns) {
					return nil
				}
				if term.op != opEq {
					if len(body.rels) != 1 || term.collation != nil {
						return nil
					}
					join.candidate = andConjunct(join.candidate, term)
					residual = andConjunct(residual, term)
					continue
				}
				ty := inner.table.Columns[a.index].Type
				if !hashJoinKeyPair(ty, outer.table.Columns[b.index].Type) {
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
		residual = andConjunct(residual, term)
	}
	if len(join.inner) == 0 {
		return nil
	}
	indexed := db.indexExistenceCandidate(join, body, inner, residual)
	if len(body.rels) == 1 && calls >= 8 {
		var frame int64
		for _, column := range join.inner {
			ty := inner.table.Columns[column].Type
			join.parts = append(join.parts, hashJoinPart{ty: ty, fixed: ty.peelWidth()})
			width := db.estimateHashWidth(body, column, ty)
			frame = satEstimateAdd(frame, satEstimateAdd(4, width))
			join.probeWork = satEstimateAdd(join.probeWork, hashJoinWork(width))
		}
		join.work = db.estimateSelectedScan(inner, nil, nil)
		n := join.work.rows
		passing, supported := db.existenceBuildRows(join.local, inner, n)
		addPlanUnit(&join.work, estimatorUnitOperatorEval, satEstimateMul(n, estimatorOperatorNodes(join.local)))
		addPlanUnit(&join.work, estimatorUnitHashBuild, satEstimateMul(passing, join.probeWork))
		if join.candidate != nil {
			join.probeWork = satEstimateAdd(join.probeWork, hashJoinWork(frame))
		}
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

func (j *existenceJoin) estimate(calls int64) planEstimate {
	if calls == 0 {
		return planEstimate{}
	}
	if j.index != nil {
		return repeatPlanEstimate(j.work, calls)
	}
	e := j.work
	addPlanUnit(&e, estimatorUnitHashProbe, satEstimateMul(calls, j.probeWork))
	if j.candidate != nil {
		addPlanUnit(&e, estimatorUnitOperatorEval, satEstimateMul(calls, estimatorOperatorNodes(j.candidate)))
	}
	return e
}

func (p *selectPlan) closeExistenceJoins() {
	for _, j := range p.phys.existence {
		if j.index != nil {
			continue
		}
		j.keys.close()
		j.buckets.close()
		j.keys, j.buckets, j.scratch = nil, nil, nil
	}
}

func (j *existenceJoin) probe(body *selectPlan, row storedRow, env *evalEnv, m *costMeter) (Value, error) {
	if j.index != nil {
		return j.probeIndex(body, row, env, m)
	}
	return j.probeHash(body, row, env, m)
}

func (j *existenceJoin) probeHash(body *selectPlan, row storedRow, env *evalEnv, m *costMeter) (Value, error) {
	if j.keys == nil && j.buckets == nil {
		if j.candidate == nil {
			j.keys = newStateMapCharged(env.exec, m.stateCharge())
			j.scratch = make([]Value, len(j.inner))
		} else {
			types := make([]dataType, len(j.parts))
			for i, part := range j.parts {
				types[i] = part.ty
			}
			j.buckets = &spillHashTable{db: env.exec, entries: newHashRows(env.exec), leftIndices: j.outer, types: types}
		}
		if err := j.scan(body, env, m); err != nil {
			return Value{}, err
		}
	}
	if j.buckets != nil {
		local := *env
		local.outer, local.hostBatch = []storedRow{row}, nil
		err := j.buckets.eachMatch(row, m, func(candidate storedRow) error {
			keep, err := j.candidate.evalFilter(candidate, &local, m)
			if err != nil || !keep {
				return err
			}
			return errStopWalk
		})
		if err == errStopWalk {
			return BoolValue(true), nil
		}
		return BoolValue(false), err
	}
	present, err := j.key(row, j.outer, costs.HashProbe, m)
	if err != nil || !present {
		return BoolValue(false), err
	}
	_, found, err := j.keys.get(j.scratch)
	return BoolValue(found), err
}

// Build directly from the statement snapshot. A key-only probe can
// discard duplicates. Candidate predicates need the masked build rows.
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
		var err error
		row, err = store.readMasked(leaf, slot, mask, row)
		if err != nil {
			return err
		}
		if j.local != nil {
			keep, err := j.local.evalFilter(row, &local, m)
			if err != nil || !keep {
				return err
			}
		}
		if j.buckets != nil {
			err := j.buckets.add(row, j.inner, m)
			row = nil
			return m.costFirst(err)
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

// The set stores values. Charge the ordinary hash join's component widths
// without building a second framed tuple.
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
		if v.IsNull() {
			m.Charge(unit)
			present = false
			continue
		}
		width, err := j.parts[i].width(v)
		if err != nil {
			return false, err
		}
		m.Charge(unit * hashJoinWork(int64(width)))
	}
	return present, nil
}
