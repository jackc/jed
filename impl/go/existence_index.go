package jed

// The selected prefix must prove the equality. Evaluate all other
// terms in authored order at each candidate, stopping on the first hit.
func (db *engine) indexExistenceCandidate(j *existenceJoin, body *selectPlan, driver scopeRel, residual *rExpr) *existenceJoin {
	bound := body.phys.relBounds[0]
	if len(j.inner) != 1 || bound == nil || bound.index == nil {
		return nil
	}
	ib := bound.index
	if len(ib.eqCols) != 1 || len(ib.eqCols[0].srcs) != 1 || len(ib.rangeTerms) != 0 {
		return nil
	}
	src := ib.eqCols[0].srcs[0]
	if src.kind != reOuterColumn || src.level != 1 || src.index != j.outer[0] {
		return nil
	}
	indexed := &existenceJoin{inner: j.inner, outer: j.outer, local: residual, candidate: j.candidate, index: ib}
	if len(body.rels) == 2 {
		indexed.target = db.existenceTarget(body, driver)
		if indexed.target == nil {
			return nil
		}
	}
	indexed.work = db.estimateIndexExistence(indexed, body, driver)
	return indexed
}

// A single sibling equality must resolve to a point on the target's
// entire primary key. Preserve the selected physical order.
func (db *engine) existenceTarget(body *selectPlan, driver scopeRel) *pkBoundPlan {
	if physicalRelOrdinal(body, 0) != 0 || body.rels[1].lateral || body.joins[0].kind != joinInner {
		return nil
	}
	bound, on := body.phys.relINLBounds[1], body.joins[0].on
	if bound == nil || bound.pk == nil || on == nil || on.kind != reCompare || on.op != opEq ||
		on.lhs.kind != reColumn || on.rhs.kind != reColumn {
		return nil
	}
	pk := bound.pk
	if pk.memberCount != 1 || len(pk.eqCols) != 1 || len(pk.rangeTerms) != 0 ||
		len(pk.eqCols[0].srcs) != 1 || len(pk.eqCols[0].ranges) != 0 {
		return nil
	}
	target, ok := db.planRelScope(body.rels[1])
	if !ok || len(target.table.PK) != 1 {
		return nil
	}
	a, b := on.lhs.index, on.rhs.index
	if a >= target.offset {
		a, b = b, a
	}
	src := pk.eqCols[0].srcs[0]
	if a >= target.offset || b != target.offset+target.table.PK[0] || src.kind != reColumn || src.index != a ||
		!hashJoinKeyPair(driver.table.Columns[a].Type, target.table.Columns[b-target.offset].Type) {
		return nil
	}
	return pk
}

func (j *existenceJoin) indexOnly() bool {
	return j.target == nil && j.local == nil
}

func (db *engine) estimateIndexExistence(j *existenceJoin, body *selectPlan, driver scopeRel) planEstimate {
	snap := db.relationSnap(driver.db, driver.table.Name)
	n := db.estimateSelectedScan(driver, body.phys.relBounds[0], body.filter).rows
	var work planEstimate
	addPlanUnit(&work, estimatorUnitPageRead, int64(snap.indexStore(j.index.nameKey).Height()))
	if j.indexOnly() {
		addPlanUnit(&work, estimatorUnitStorageRowRead, min(n, 1))
		return work
	}
	probes, hits, target := db.estimateExistenceTargets(j, body, driver, n)
	// The correlation is already included in n. Treat the first surviving
	// candidate like LIMIT 1, spreading the qualifying hits over n entries.
	residual := db.estimatePredicateSelectivityWithStatistics(body, j.local)
	visited := requiredEstimateInput(residual, 1, n, hits)
	addPlanUnit(&work, estimatorUnitStorageRowRead, satEstimateMul(visited, 2))
	addPlanUnit(&work, estimatorUnitPageRead, satEstimateMul(visited, int64(snap.store(driver.table.Name).Height())))
	addPlanUnit(&work, estimatorUnitIndexFetch, visited)
	if target != nil {
		probes = ceilEstimateMulDiv(probes, visited, n)
		hits = ceilEstimateMulDiv(hits, visited, n)
		addPlanUnit(&work, estimatorUnitPageRead, satEstimateMul(probes, int64(target.Height())))
		addPlanUnit(&work, estimatorUnitIndexFetch, satEstimateMul(probes, int64(target.descentFetches())))
		addPlanUnit(&work, estimatorUnitStorageRowRead, hits)
		addPlanUnit(&work, estimatorUnitOperatorEval, satEstimateMul(hits, estimatorOperatorNodes(body.joins[0].on)))
	} else {
		hits = visited
	}
	addPlanUnit(&work, estimatorUnitOperatorEval, satEstimateMul(hits, estimatorOperatorNodes(j.local)))
	return work
}

// NULL sibling keys skip the PK lookup. A small target domain can
// further reduce the number of hits available to the local WHERE.
func (db *engine) estimateExistenceTargets(j *existenceJoin, body *selectPlan, driver scopeRel, n int64) (probes, hits int64, target *tableStore) {
	if j.target == nil {
		return n, n, nil
	}
	r := body.rels[1]
	target = db.lkpStoreScoped(r.db, r.tableName)
	source, _ := db.currentColumnPopulation(driver, j.target.eqCols[0].srcs[0].index)
	probes = n
	if source.rows > 0 {
		probes = ceilEstimateMulDiv(n, source.nonnullRows, source.rows)
	}
	hits = probes
	if rows, known := target.Count(); known {
		if rows == 0 {
			hits = 0
		} else if source.ndv != nil && *source.ndv > rows {
			hits = ceilEstimateMulDiv(probes, rows, *source.ndv)
		}
	}
	return probes, hits, target
}

// Stop the secondary cursor on the first passing row. Never gather the
// prefix or run the inner projection, including for an instrumented call.
func (j *existenceJoin) probeIndex(body *selectPlan, row storedRow, env *evalEnv, m *costMeter) (Value, error) {
	db := env.exec
	// A late-fetched key may still be an external reference. Resolve
	// just that column without mutating the enclosing scan's borrowed row.
	if slot := j.outer[0]; row[slot].kind == valUnfetched {
		value, err := residentValue(row[slot])
		if err != nil {
			return Value{}, err
		}
		row = append(storedRow(nil), row...)
		row[slot] = value
	}
	b, prefix, empty := db.buildIndexBound(j.index, env.params, []storedRow{row}, nil)
	if empty {
		return BoolValue(false), nil
	}
	r := body.rels[0]
	snap := db.relationSnap(r.db, r.tableName)
	index := snap.indexStore(j.index.nameKey)
	m.Charge(int64(index.Height()) * costs.PageRead)
	var driver, target *tableStore
	if !j.indexOnly() {
		driver = snap.store(r.tableName)
	}
	if j.target != nil {
		t := body.rels[1]
		target = db.lkpStoreScoped(t.db, t.tableName)
	}
	local := *env
	local.outer, local.hostBatch = nil, nil
	if j.candidate != nil {
		local.outer = []storedRow{row}
	}
	_, _, err := index.rows.foldScan(b, index.leafSrc(), func(leaf *pnode, i int) error {
		if err := m.Step(); err != nil {
			return err
		}
		m.Charge(costs.StorageRowRead)
		if driver == nil {
			return errStopWalk
		}
		width := driver.shape.keyLen
		rowKey := j.index.packedRowKey(leaf, i, prefix, width)
		if rowKey == nil {
			rowKey = j.index.gatherKey(leaf.keyAt(i), prefix, width)
		}
		candidate, err := driver.existenceRow(rowKey, body.relMasks[0], 1, m)
		if err != nil {
			return err
		}
		if candidate == nil {
			return newError(DataCorrupted, "an index entry references a stored row")
		}
		if target != nil {
			point, empty := db.buildKeyBound(j.target, env.params, nil, candidate)
			if empty {
				return nil
			}
			other, err := target.existenceRow(point.lo, body.relMasks[1], target.descentFetches(), m)
			if err != nil || other == nil {
				return err
			}
			candidate = combinePhysicalRelationRows(body, 0, candidate, 1, other)
			if keep, err := body.joins[0].on.evalFilter(candidate, &local, m); err != nil || !keep {
				return err
			}
		}
		if j.local != nil {
			if keep, err := j.local.evalFilter(candidate, &local, m); err != nil || !keep {
				return err
			}
		}
		return errStopWalk
	})
	if err == errStopWalk {
		return BoolValue(true), nil
	}
	return BoolValue(false), err
}

// A single point descent, reconstructing only touched columns. The caller
// consumes each row before the next secondary entry.
func (s *tableStore) existenceRow(key []byte, mask []bool, fetches int, m *costMeter) (storedRow, error) {
	node, slot, pages, err := s.rows.pointSlot(key, s.leafSrc())
	if err != nil {
		return nil, err
	}
	m.Charge(int64(pages)*costs.PageRead + int64(fetches)*costs.IndexFetch)
	if slot < 0 {
		return nil, nil
	}
	m.Charge(costs.StorageRowRead)
	if s.anySpillableTouched(mask) {
		external, slabs := node.recordScanUnits(slot, s.colTypes, s.cap, mask)
		m.Charge(int64(external)*costs.PageRead + int64(slabs)*costs.ValueDecompress)
	}
	row, err := node.maskedRowAt(slot, mask)
	if err != nil {
		return nil, err
	}
	return s.resolveColumns(row, mask)
}
