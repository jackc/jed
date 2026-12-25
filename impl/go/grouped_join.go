package jed

// Only pure operands can move into the probe loop.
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

// The streaming plan owns the result, including any cost failure.
func (db *engine) tryGroupedJoin(p *selectPlan, env *evalEnv, m *costMeter) (*rowSpool, error) {
	steps := db.groupProbes(p)
	if steps == nil {
		return nil, nil
	}
	own := &blockingOwner{db: db}
	if err := m.Guard(); err != nil {
		return nil, err
	}
	out, err := db.groupedJoin(p, steps, env, m, own)
	own.closeAll(out)
	return out, err
}

type countPair struct {
	keys  [2]int64
	nulls uint8
}

// Conditional sums share one selector and one measure. Slot numbers
// stay aligned with the packed aggregate state, including COUNT(*) gaps.
type conditionalSums struct {
	flag, amount int
	cost         int64
	arms         []sumArm
}

type sumArm struct {
	slot  int
	match int64
	zero  bool
}

func (db *engine) conditionalSums(p *selectPlan, r planRel, cols []int, size int64) *conditionalSums {
	if len(p.aggSpecs) > 8 {
		return nil
	}
	for _, key := range p.groupSets[0].keyCols {
		if key >= r.offset && key < r.offset+r.colCount && key-r.offset != cols[0] && (len(cols) == 1 || key-r.offset != cols[1]) {
			return nil
		}
	}
	var sums conditionalSums
	for i, s := range p.aggSpecs {
		if s.plan == planCountStar {
			continue
		}
		if s.plan != planSumDecimal && (s.plan != planSumInt || size > 1<<32-1) {
			return nil
		}
		e := s.operand
		if e == nil || e.kind != reCase || e.caseDecimal || len(e.caseArms) != 1 ||
			!(e.caseEls.kind == reConstNull || e.caseEls.kind == reConstInt && e.caseEls.cInt == 0) {
			return nil
		}
		a := e.caseArms[0]
		c := a.cond
		if c.kind != reCompare || c.op != opEq || c.lhs.kind != reColumn || c.rhs.kind != reConstInt || a.result.kind != reColumn {
			return nil
		}
		flag, amount := c.lhs.index-r.offset, a.result.index-r.offset
		if len(sums.arms) == 0 {
			scope, ok := db.planRelScope(r)
			if !ok || flag < 0 || amount < 0 || flag >= r.colCount || amount >= r.colCount ||
				!scope.table.Columns[flag].Type.IsInteger() || !scope.table.Columns[amount].Type.IsInteger() {
				return nil
			}
			sums.flag, sums.amount = flag, amount
		} else if flag != sums.flag || amount != sums.amount {
			return nil
		}
		sums.arms = append(sums.arms, sumArm{i, c.rhs.cInt, e.caseEls.kind == reConstInt})
	}
	if len(sums.arms) == 0 {
		return nil
	}
	sums.cost = int64(len(sums.arms)) * (costs.OperatorEval + operatorCost(opEq.catalogName()) + costs.AggregateAccumulate)
	return &sums
}

type conditionalTotal struct {
	mag       u128
	neg, seen bool
}

func (s *conditionalSums) add(totals []conditionalTotal, n *pnode, ri int) error {
	flag, err := n.colAtResolved(ri, s.flag)
	if err != nil {
		return err
	}
	var amount Value
	loaded := false
	for _, arm := range s.arms {
		t := &totals[arm.slot]
		if flag.IsNull() || flag.num != arm.match {
			if arm.zero {
				t.seen = true
			}
			continue
		}
		if !loaded {
			amount, err = n.colAtResolved(ri, s.amount)
			if err != nil {
				return err
			}
			loaded = true
		}
		if !amount.IsNull() {
			v := amount.num
			mag := uint64(v)
			if v < 0 {
				mag = -mag
			}
			// At most 4096 signed 64-bit inputs fit comfortably in 128 bits.
			t.mag, t.neg, _ = addSigned128(t.mag, t.neg, u128{lo: mag}, v < 0)
			t.seen = true
		}
	}
	return nil
}

func (t conditionalTotal) merge(state storedRow, i int, plan aggPlan) {
	if !t.seen {
		return
	}
	prev := (*state[i+1].composite())[0]
	var value Value
	if plan == planSumInt {
		v := int64(t.mag.lo)
		if t.neg {
			v = -v
		}
		value = IntValue(prev.num + v)
	} else {
		value = DecimalValue(prev.decimal().addUncapped(decimalFromWide(t.neg, t.mag, 0)))
	}
	state[i+1] = CompositeValue(storedRow{value, BoolValue(true)})
}

// Use the same operator and accounting with or without a scratch host.
func (db *engine) residentConditionalJoin(p *selectPlan) bool {
	if !p.isAgg || len(p.rels) < 2 {
		return false
	}
	steps := db.groupProbes(p)
	if steps == nil {
		return false
	}
	r := p.rels[physicalRelOrdinal(p, 0)]
	var cols [2]int
	for i, s := range steps {
		cols[i] = s.hash.keys[0].left - r.offset
	}
	size, _ := db.lkpStoreScoped(r.db, r.tableName).Count()
	return db.conditionalSums(p, r, cols[:len(steps)], size) != nil
}

// Stream a compact driver projection through the probes into the final
// groups. The ordered partials are bounded independently of input size.
func (db *engine) groupedJoin(p *selectPlan, steps []groupProbe, env *evalEnv, m *costMeter, own *blockingOwner) (*rowSpool, error) {
	driver := physicalRelOrdinal(p, 0)
	r := p.rels[driver]
	mask := p.relMasks[driver]
	store := db.lkpStoreScoped(r.db, r.tableName)
	size, _ := store.Count()

	var scanWork [3]int64
	start := m.Accrued
	var joinWork, joinRows [2]int64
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
	sums := db.conditionalSums(p, r, cols[:len(steps)], size)
	entryBytes, maxEntries := 256, 32768
	rowCost := costs.StorageRowRead
	if sums != nil {
		entryBytes += 32 * len(p.aggSpecs)
		maxEntries = 4096
		rowCost += sums.cost
	} else {
		for c, touched := range mask {
			if touched && c != cols[0] && (len(steps) == 1 || c != cols[1]) {
				maxEntries = 0
			}
		}
		for _, spec := range p.aggSpecs {
			if spec.plan != planCountStar {
				maxEntries = 0
			}
		}
	}
	capacity := int(min(size, int64(maxEntries), int64(db.session.workMem/entryBytes)))
	charge := m.stateCharge()
	defer charge.releaseAll()
	for capacity > 0 && !charge.tryReserveDirect(int64(capacity*entryBytes)) {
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
	probe := func(weight int64, totals []conditionalTotal) error {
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
					joinRows[i] += weight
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
			joinRows[i] += weight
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
			if totals != nil && spec.plan != planCountStar {
				totals[i].merge(state, i, spec.plan)
				continue
			}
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
	var totals []conditionalTotal
	slots := 0
	if sums != nil {
		slots = len(p.aggSpecs)
		totals = make([]conditionalTotal, max(1, capacity)*slots)
	}
	flush := func() error {
		for j, part := range batch {
			for i, s := range steps {
				v := IntValue(part.pair.keys[i])
				if part.pair.nulls&(1<<i) != 0 {
					v = NullValue()
				}
				row[s.hash.keys[0].left] = v
			}
			if err := probe(part.weight, totals[j*slots:(j+1)*slots]); err != nil {
				return err
			}
		}
		clear(totals[:len(batch)*slots])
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
	pending := 0
	_, _, err = store.rows.foldScanWithLeaf(bound, store.scanSrc(), nil, func(n *pnode, ri int) error {
		if err := m.Step(); err != nil {
			return err
		}
		m.Charge(rowCost)
		if capacity == 0 && sums != nil {
			clear(totals)
			for i, c := range cols[:len(steps)] {
				v, err := n.colAtResolved(ri, c)
				if err != nil {
					return err
				}
				row[steps[i].hash.keys[0].left] = v
			}
			if err := sums.add(totals, n, ri); err != nil {
				return err
			}
			return probe(1, totals)
		}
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
			return probe(1, nil)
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
		pos, ok := positions[pair]
		if !ok {
			pos = len(batch)
			positions[pair] = pos
			batch = append(batch, partial{pair: pair})
		}
		batch[pos].weight++
		if sums != nil {
			if err := sums.add(totals[pos*slots:(pos+1)*slots], n, ri); err != nil {
				return err
			}
			pending++
		}
		if len(batch) == capacity || pending == 4096 {
			pending = 0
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
		}
		db.explainActual.scan(driver, size, size)
		start = saturatingCostAdd(start, scanWork[driver])
		for i, s := range steps {
			start = saturatingCostAdd(start, scanWork[s.inner])
			start = saturatingCostAdd(start, joinWork[i])
			db.explainActual.join(true, joinRows[i])
			db.explainActual.recordMeter("Hash Join", start)
		}
	}
	for _, s := range steps {
		s.table.close()
	}
	out := own.spool()
	err = order.each(func(key storedRow) error {
		m.Charge(costs.StateEntry)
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
