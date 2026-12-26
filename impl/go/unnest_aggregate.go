package jed

// Keep the cross product virtual. Only direct element references can
// consume a batch without reconstructing the enclosing SQL row.
func (db *engine) unnestAggregateColumn(p *selectPlan) (int, bool) {
	if !p.isAgg || len(p.rels) != 2 || len(p.joins) != 1 || p.joins[0].kind != joinCross ||
		p.joinOn(0) != nil || p.filter != nil || p.hasWindow || p.distinct || p.distinctOn != 0 ||
		len(p.groupSets) != 1 || len(p.groupKeys) != 0 || len(p.groupingSpecs) != 0 ||
		len(p.aggSpecs) == 0 || physicalRelOrdinal(p, 0) != 0 {
		return 0, false
	}
	r, u := p.rels[0], p.rels[1]
	if r.cte != nil || r.derived != nil || r.srf != nil || r.lateral ||
		!u.lateral || u.srf == nil || u.srf.kind != srfUnnest {
		return 0, false
	}
	for i := range p.rels {
		if _, f := p.pushedFilter(i); f != nil || p.phys.relBounds[i] != nil || p.phys.relINLBounds[i] != nil {
			return 0, false
		}
	}
	arg := u.srf.args[0]
	if arg.kind != reOuterColumn || arg.level != 1 || arg.index >= r.colCount {
		return 0, false
	}
	scope, ok := db.planRelScope(r)
	if !ok {
		return 0, false
	}
	elem := scope.table.Columns[arg.index].Type.Array
	if elem == nil || !elem.IsInteger() {
		return 0, false
	}
	for _, s := range p.aggSpecs {
		if s.distinct || s.filter != nil || s.order != nil {
			return 0, false
		}
		switch s.plan {
		case planCountStar:
		case planCount, planMin, planMax, planSumInt, planSumDecimal, planAvg:
			if s.operand == nil || s.operand.kind != reColumn || s.operand.index != u.offset {
				return 0, false
			}
		default:
			return 0, false
		}
	}
	return arg.index, true
}

// A borrowed slice is valid only during the fold. There is no element
// buffer and only the caller's accumulator state survives a batch.
func foldElementBatches(elements []Value, accs []*acc, m *costMeter) error {
	for len(elements) > 0 {
		if err := m.Step(); err != nil {
			return err
		}
		n := min(64, len(elements))
		m.Charge(int64(n) * (costs.GeneratedRow + costs.NestedPair + int64(len(accs))*costs.AggregateAccumulate))
		for _, v := range elements[:n] {
			for _, a := range accs {
				if err := a.fold(v, m); err != nil {
					return err
				}
			}
		}
		elements = elements[n:]
	}
	return nil
}

func (db *engine) aggregateUnnest(p *selectPlan, col int, env *evalEnv, m *costMeter) (emitter, error) {
	r := p.rels[0]
	store := db.lkpStoreScoped(r.db, r.tableName)
	bound := unboundedBound()
	mask := p.relMasks[0]
	unitCols := spillUnitCols(store.colTypes, mask)
	start := m.Accrued
	scan := int64(store.NodeCount()) * costs.PageRead
	m.Charge(scan)
	state := m.stateCharge()
	defer state.releaseAll()
	if err := state.reserve(m, memEntryBytes(nil)); err != nil {
		return emitter{}, err
	}
	accs := newAccsForSpecs(p.aggSpecs, db.session.timeZone)
	var produced int64
	visited, _, err := store.rows.foldScanWithLeaf(bound, store.scanSrc(), nil, func(n *pnode, i int) error {
		if err := m.Step(); err != nil {
			return err
		}
		m.Charge(costs.StorageRowRead)
		// Read the stored tags here to avoid an unguarded walk of every leaf.
		pages, slabs := n.recordScanUnitsCols(i, unitCols, store.colTypes, store.cap, mask)
		if pages != 0 || slabs != 0 {
			work := int64(pages)*costs.PageRead + int64(slabs)*costs.ValueDecompress
			scan += work
			m.Charge(work)
			if err := m.Guard(); err != nil {
				return err
			}
		}
		v, err := n.colAtResolved(i, col)
		if err != nil {
			return err
		}
		var elems []Value
		if !v.IsNull() {
			elems = v.arrayVal().Elements
		}
		count := int64(len(elems))
		produced += count
		db.explainActual.scan(1, count, count)
		return foldElementBatches(elems, accs, m)
	})
	if err != nil {
		return emitter{}, err
	}
	if profile := db.explainActual; profile != nil {
		scan += int64(visited) * costs.StorageRowRead
		profile.scan(0, int64(visited), int64(visited))
		profile.record(selectActualRelNode(r), scan)
		profile.record(selectActualRelNode(p.rels[1]), produced*costs.GeneratedRow)
		profile.join(false, produced)
		profile.recordMeter("Nested Loop", start+scan+produced*(costs.GeneratedRow+costs.NestedPair))
	}
	row, err := finalizeGroup(nil, accs)
	if err != nil {
		return emitter{}, err
	}
	state.releaseAll()
	if err := m.admitRow(row); err != nil {
		return emitter{}, err
	}
	return orderAggSyntheticRows(p, []storedRow{row}, env, m)
}
