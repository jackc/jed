package jed

// Only pure operands can be replayed after a ceiling crossing.
func joinFoldOperand(e *rExpr) bool {
	switch e.kind {
	case reColumn, reConstInt, reConstNull:
		return true
	case reCompare:
		return joinFoldOperand(e.lhs) && joinFoldOperand(e.rhs)
	case reCase:
		for _, arm := range e.caseArms {
			if !joinFoldOperand(arm.cond) || !joinFoldOperand(arm.result) {
				return false
			}
		}
		return joinFoldOperand(e.caseEls)
	}
	return false
}

// A complete PK makes each probe zero-or-one. Only the driver keys can
// influence the matched row, so equal key tuples can share a probe.
type groupProbe struct {
	inner, on int
	hash      *hashJoinPlan
	table     *spillHashTable
}

func (db *engine) groupProbes(p *selectPlan) []groupProbe {
	n := len(p.rels)
	if n < 2 || n > 3 || !p.isAgg || len(p.groupSets) != 1 ||
		len(p.groupSets[0].keyCols) == 0 || len(p.groupExprs) != 0 || len(p.aggSpecs) == 0 || p.filter != nil {
		return nil
	}
	for _, s := range p.aggSpecs {
		if s.plan != planCountStar && s.plan != planCount && s.plan != planSumInt && s.plan != planSumDecimal {
			return nil
		}
		if s.operand != nil && !joinFoldOperand(s.operand) || s.filter != nil || s.distinct || s.order != nil {
			return nil
		}
	}
	for i, r := range p.rels {
		if _, f := p.pushedFilter(i); f != nil || r.srf != nil || r.cte != nil || r.derived != nil || r.lateral || p.phys.relBounds[i] != nil || p.phys.relINLBounds[i] != nil {
			return nil
		}
	}
	driver := p.rels[physicalRelOrdinal(p, 0)]
	steps := make([]groupProbe, n-1)
	for i := range steps {
		inner := physicalRelOrdinal(p, i+1)
		on, h := 0, p.phys.hashJoin
		if n > 2 {
			s := p.phys.joinSteps[i]
			if len(s.onIndices) != 1 {
				return nil
			}
			on, h = s.onIndices[0], s.hashJoin
		}
		if p.joins[on].kind != joinInner || h == nil || len(h.keys) != 1 || p.joinOn(on) == nil || p.joinOn(on).kind != reCompare {
			return nil
		}
		k := h.keys[0]
		if !k.ty.IsInteger() || k.left < driver.offset || k.left >= driver.offset+driver.colCount {
			return nil
		}
		r := p.rels[inner]
		scope, ok := db.planRelScope(r)
		if !ok {
			return nil
		}
		pk := scope.table.PKIndices()
		if len(pk) != 1 || pk[0]+r.offset != k.right {
			return nil
		}
		steps[i] = groupProbe{inner: inner, on: on, hash: h}
	}
	return steps
}

// A failed cost guard replays only the pure input prefix, so the ordinary
// schedule decides the exact abort. Successful limited queries keep the groups.
func (db *engine) tryGroupedJoin(p *selectPlan, env *evalEnv, m *costMeter) (*rowSpool, error) {
	steps := db.groupProbes(p)
	if steps == nil || m.Guard() != nil {
		return nil, nil
	}
	own := &blockingOwner{db: db}
	mark := m.mark()
	out, err := db.groupedJoin(p, steps, env, m, own)
	if err == nil {
		own.closeAll(out)
		return out, nil
	}
	own.closeAll(nil)
	if e, ok := err.(*EngineError); ok && e.State == QueryCanceled || m.canBatchCosts() {
		return nil, err
	}
	m.rewind(mark)
	return nil, nil
}

type countPair struct {
	keys  [2]int64
	nulls uint8
}

// Stream a compact driver projection through the probes into the final
// groups. The ordered partial counts are bounded independently of input size.
func (db *engine) groupedJoin(p *selectPlan, steps []groupProbe, env *evalEnv, m *costMeter, own *blockingOwner) (*rowSpool, error) {
	driver := physicalRelOrdinal(p, 0)
	r := p.rels[driver]
	mask := p.relMasks[driver]
	store := db.lkpStoreScoped(r.db, r.tableName)
	size, _ := store.Count()
	capacity := int(min(size, 32768, int64(db.session.workMem/256)))
	var scanWork [3]int64
	start := m.Accrued
	var joinWork [2]int64
	var cols [2]int
	for i, s := range steps {
		cols[i] = s.hash.keys[0].left - r.offset
		before := m.Accrued
		input, err := db.scanBlockingRel(p, s.inner, env, m, own)
		if err != nil {
			return nil, err
		}
		scanWork[s.inner] = m.Accrued - before
		before = m.Accrued
		steps[i].table, err = db.buildSpillHashTable(s.hash, p.rels[s.inner].offset, 0, input, m, own)
		if err != nil {
			return nil, err
		}
		joinWork[i] = m.Accrued - before
		input.close()
	}
	for c, touched := range mask {
		if touched && c != cols[0] && (len(steps) == 1 || c != cols[1]) {
			capacity = 0
		}
	}
	for _, spec := range p.aggSpecs {
		if spec.plan != planCountStar {
			capacity = 0
		}
	}
	charge := m.stateCharge()
	defer charge.releaseAll()
	for capacity > 0 && !charge.tryReserveDirect(int64(capacity)*256) {
		capacity /= 2
	}
	gs := p.groupSets[0]
	groups, order := own.stateMap(), own.spool()
	spill := laneGroupSpill{groups: groups, keys: order}
	zone := db.session.timeZone
	type lookup struct {
		right storedRow
		cost  int64
	}
	var cache [2]map[int64]lookup
	free := int64(min(1<<20, db.session.workMem))
	if capacity == 0 {
		for i := range steps {
			cache[i] = make(map[int64]lookup)
		}
	}
	row := make(storedRow, logicalJoinRowWidth(p))
	probe := func(weight int64) error {
		if err := m.Step(); err != nil {
			return err
		}
		before := m.Accrued
		for i, s := range steps {
			stepStart := m.Accrued
			v := row[s.hash.keys[0].left]
			if capacity == 0 && !v.IsNull() {
				if entry, ok := cache[i][v.num]; ok {
					m.Charge(entry.cost)
					joinWork[i] = saturatingCostAdd(joinWork[i], entry.cost)
					copy(row[p.rels[s.inner].offset:], entry.right)
					continue
				}
			}
			matches, err := s.table.probe(row, m)
			if err != nil {
				return err
			}
			hit := false
			err = matches.each(func(right storedRow) error {
				copy(row[p.rels[s.inner].offset:], right)
				var e error
				hit, e = p.joinOn(s.on).evalFilter(row, env, m)
				return e
			})
			matches.close()
			if err != nil {
				return err
			}
			if hit && capacity == 0 && free >= 128 {
				rel := p.rels[s.inner]
				right := row[rel.offset : rel.offset+rel.colCount]
				size := 128 + memRowBytes(right)
				if size <= free && charge.tryReserveDirect(size) {
					cache[i][v.num] = lookup{append(storedRow(nil), right...), m.Accrued - stepStart}
					free -= size
				}
			}
			joinWork[i] = saturatingCostAdd(joinWork[i], saturatingCostMul(m.Accrued-stepStart, weight))
			if !hit {
				m.Charge(saturatingCostMul(m.Accrued-before, weight-1))
				return nil
			}
		}
		key := make(storedRow, len(gs.keyCols))
		for i, c := range gs.keyCols {
			key[i] = row[c]
		}

		if err := chargeHashKeys(m, key); err != nil {
			return err
		}
		state, err := spill.state(key, p.aggSpecs, zone)
		if err != nil {
			return err
		}
		for i, spec := range p.aggSpecs {
			m.Charge(costs.AggregateAccumulate)
			if spec.plan == planCountStar {
				n := (*state[i+1].composite())[0].num
				state[i+1] = CompositeValue(storedRow{IntValue(n + weight)})
				continue
			}
			v, err := spec.operand.eval(row, env, m)
			if err != nil {
				return err
			}
			if err := laneGroupSpillFold(state, i, spec, v, zone, m); err != nil {
				return err
			}
		}
		m.Charge(saturatingCostMul(m.Accrued-before, weight-1))
		return groups.put(key, state)
	}
	type partial struct {
		pair   countPair
		weight int64
	}
	positions := make(map[countPair]int)
	var batch []partial
	flush := func() error {
		for _, part := range batch {
			for i, s := range steps {
				v := IntValue(part.pair.keys[i])
				if part.pair.nulls&(1<<i) != 0 {
					v = NullValue()
				}
				row[s.hash.keys[0].left] = v
			}
			if err := probe(part.weight); err != nil {
				return err
			}
		}
		clear(positions)
		batch = batch[:0]
		return nil
	}
	bound := unboundedBound()
	pages, slabs, err := store.OverlapScanUnits(bound, mask)
	if err != nil {
		return nil, err
	}
	scanWork[driver] = costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs)
	m.Charge(scanWork[driver])
	scanWork[driver] += costs.StorageRowRead * size
	_, _, err = store.rows.foldScanWithLeaf(bound, store.leafSrc(), nil, func(n *pnode, ri int) error {
		if err := m.Step(); err != nil {
			return err
		}
		m.Charge(costs.StorageRowRead)
		if capacity == 0 {
			for c, touched := range mask {
				if touched {
					v, err := n.colAtResolved(ri, c)
					if err != nil {
						return err
					}
					row[r.offset+c] = v
				}
			}
			return probe(1)
		}
		var pair countPair
		for i := range steps {
			v, err := n.colAtResolved(ri, cols[i])
			if err != nil {
				return err
			}
			if v.IsNull() {
				pair.nulls |= 1 << i
			} else {
				pair.keys[i] = v.num
			}
		}
		if pos, ok := positions[pair]; ok {
			batch[pos].weight++
			return nil
		}
		positions[pair] = len(batch)
		batch = append(batch, partial{pair, 1})
		if len(batch) == capacity {
			return flush()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if err := m.Guard(); err != nil {
		return nil, err
	}
	charge.releaseAll()
	if db.explainActual != nil {
		for i := range p.rels {
			ri := physicalRelOrdinal(p, i)
			db.explainActual.record(selectActualRelNode(p.rels[ri]), scanWork[ri])
			start = saturatingCostAdd(start, scanWork[ri])
		}
		for i := range steps {
			start = saturatingCostAdd(start, joinWork[i])
			db.explainActual.recordParent("Hash Join", start)
		}
	}
	for _, s := range steps {
		s.table.close()
	}
	out := own.spool()
	err = order.each(func(key storedRow) error {
		if err := m.PollStep(); err != nil {
			return err
		}
		state, _, err := groups.get(key)
		if err != nil {
			return err
		}
		values := make(storedRow, len(gs.slotSrc))
		for i, src := range gs.slotSrc {
			if src >= 0 {
				values[i] = key[src]
			} else {
				values[i] = NullValue()
			}
		}
		for i, spec := range p.aggSpecs {
			v, err := blockingAccFromRow(spec, *state[i+1].composite(), zone).finalize(m)
			if err != nil {
				return err
			}
			values = append(values, v)
		}
		for _, positions := range p.groupingSpecs {
			values = append(values, IntValue(groupingValue(positions, gs.mask)))
		}
		return out.push(values)
	})
	groups.close()
	order.close()
	return out, err
}
