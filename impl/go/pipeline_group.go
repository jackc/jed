package jed

import "math/bits"

// The table lives across pulls. The native fold may be retired at any
// batch boundary, leaving ordinary accumulators for the remaining rows.
type pipelineGroups struct {
	*inlinePipeline
	own            *blockingOwner
	charge         *stateCharge
	bounded        bool
	base, resident int64
	table          []laneGroup
	index          laneGroupIndex
	keys           []Value
	spill          *laneGroupSpill
	fold           *groupFold
	keyExprs       []*typedExpr
}

func (p *inlinePipeline) grouped() (emitter, error) {
	db, m := p.env.exec, p.child.meter
	g := pipelineGroups{
		inlinePipeline: p, own: &blockingOwner{db: db}, charge: m.stateCharge(),
		keys: make([]Value, len(p.plan.groupKeys)), index: newLaneGroupIndex(), bounded: db.boundedBlockingEligible(p.plan),
	}
	var escaped *rowSpool
	defer func() { g.own.closeAll(escaped) }()
	defer g.charge.releaseAll()
	g.base = memEntryBytes(g.keys)
	if g.bounded {
		g.base = laneGroupBaseBytes(p.plan.aggSpecs, db.session.timeZone) + int64(len(g.keys)-1)*memoryValue
	}
	if err := p.foldBatches(nil, &g); err != nil {
		return emitter{}, err
	}
	if !p.child.done {
		if err := g.resumeRows(); err != nil {
			return emitter{}, err
		}
	}
	p.record(db.explainActual)
	if g.spill != nil {
		out, err := db.laneGroupFinish(g.spill, p.plan.aggSpecs, g.own)
		if err != nil {
			return emitter{}, err
		}
		return db.emitGroupSpool(p.plan, out, p.env, m, g.own, &escaped)
	}
	rows := make([]storedRow, len(g.table))
	for i := range g.table {
		group := &g.table[i]
		var err error
		if g.fold != nil {
			rows[i], err = g.fold.finalizeDense(i, group, db.session.timeZone, m)
		} else {
			rows[i], err = finalizeGroup(group.keys(), group.accs)
		}
		if err != nil {
			return emitter{}, err
		}
	}
	g.charge.releaseAll()
	if g.bounded {
		out := g.own.spool()
		for _, row := range rows {
			if err := out.push(row); err != nil {
				return emitter{}, err
			}
		}
		return db.emitGroupSpool(p.plan, out, p.env, m, g.own, &escaped)
	}
	if err := admitAggRows(rows, m); err != nil {
		return emitter{}, err
	}
	return orderAggSyntheticRows(p.plan, rows, p.env, m)
}

func (g *pipelineGroups) resumeRows() error {
	m := g.child.meter
	if g.fold != nil {
		// A declined probe can leave provisional ordinals in either index.
		// Only committed keys are published to the row reader.
		g.index = newLaneGroupIndex()
		for i := range g.table {
			g.index.insert(g.table[i].keys(), i)
		}
		register := func(i int) { g.table[i].accs = newAccsForSpecs(g.plan.aggSpecs, g.env.exec.session.timeZone) }
		if err := g.fold.materializeDense(g.table, register, m); err != nil {
			return err
		}
		g.fold = nil
	}
	for {
		ok, err := g.nextInput()
		if err != nil || !ok {
			return err
		}
		if err := m.Step(); err != nil {
			return err
		}
		for j, col := range g.plan.groupKeys {
			if col < len(g.input) {
				g.keys[j] = g.input[col]
			} else {
				v, err := g.plan.groupExprs[col-len(g.input)].eval(g.input, g.env, m)
				if err != nil {
					return err
				}
				g.keys[j] = v
			}
		}
		if err := chargeHashKeys(m, g.keys); err != nil {
			return err
		}
		if err := g.foldRow(); err != nil {
			return err
		}
	}
}

func (g *pipelineGroups) foldRow() error {
	db, m := g.env.exec, g.child.meter
	zone := db.session.timeZone
	var state storedRow
	var accs []*acc
	rejected := false
	if g.spill != nil {
		var err error
		state, err = g.spill.state(g.keys, g.plan.aggSpecs, zone)
		if err != nil {
			return err
		}
	} else {
		i, ok := g.index.lookup(g.keys)
		if !ok {
			size := g.base + keyPayload(g.keys)
			if g.bounded {
				rejected = !g.charge.tryReserveDirect(size)
				g.resident += size
			} else if err := g.charge.reserve(m, memEntryBytes(g.keys)); err != nil {
				return err
			}
			i = len(g.table)
			group := newLaneGroup(g.keys)
			group.accs = newAccsForSpecs(g.plan.aggSpecs, zone)
			g.index.insert(group.keys(), i)
			g.table = append(g.table, group)
		}
		accs = g.table[i].accs
	}
	for j, spec := range g.plan.aggSpecs {
		m.Charge(costs.AggregateAccumulate)
		v := NullValue()
		if spec.operand != nil {
			var err error
			v, err = spec.operand.eval(g.input, g.env, m)
			if err != nil {
				return err
			}
		}
		if state != nil {
			if err := laneGroupSpillFold(state, j, spec, v, zone, m); err != nil {
				return err
			}
			continue
		}
		a := accs[j]
		before := accVariableBytes(a)
		if err := a.fold(v, m); err != nil {
			return err
		}
		if g.bounded {
			delta := accVariableBytes(a) - before
			g.resident += delta
			if delta > 0 && !g.charge.tryReserveDirect(delta) {
				rejected = true
			}
			if delta < 0 {
				g.charge.release(-delta)
			}
		}
	}
	if state != nil {
		return g.spill.groups.put(g.keys, state)
	}
	if g.bounded && (rejected || g.resident > int64(db.session.workMem)) {
		g.charge.releaseAll()
		spill, err := db.laneGroupHandover(g.table, g.own)
		if err != nil {
			return err
		}
		g.table, g.index, g.spill = nil, laneGroupIndex{}, spill
	}
	return nil
}

// Bind keys last, before taking pointers to any of the reader's slots.
// Multiple reductions of the same slot share a scatter over the ordinals.
func (g *pipelineGroups) bind(r *typedReader, types []colType) bool {
	for _, col := range g.plan.groupKeys {
		var expr *rExpr
		if col < len(types) {
			expr = &rExpr{kind: reColumn, index: col}
		} else {
			expr = g.plan.groupExprs[col-len(types)]
		}
		x := r.bindProjection(expr, types, g.env)
		if x == nil {
			return false
		}
		g.keyExprs = append(g.keyExprs, x)
		r.cost += x.cost
	}
	d := &denseGroups{null: -1}
	f := &groupFold{dense: d, specs: g.plan.aggSpecs, types: r.operands}
	if len(g.keys) > 1 {
		f.tuple = newTupleGroups(g.plan.groupKeys, types)
	} else if r.batch.columns[g.keyExprs[0].slot].class == layoutVarbytes {
		f.text = &textGroups{index: make(map[string]int)}
	}
	bySlot := make(map[int]int)
	for i, x := range r.roots {
		if x == nil {
			d.stars = append(d.stars, groupCount{spec: i, slot: -1})
			continue
		}
		plan := r.plan.aggSpecs[i].plan
		if plan != planCount && r.batch.columns[x.slot].class == layoutVarbytes {
			d.liveAccs = true
			continue
		}
		if plan == planAvg || plan == planSumDecimal {
			// Decimal prefixes change the resident measure after every fold.
			// With a finite account retain the exact sequence of reservations.
			if g.bounded && g.charge.active() {
				return false
			}
			// The ordered decimal scatter consumes full-width input words,
			// including when AVG widens a narrow integer.
			d.columns = append(d.columns, denseColumn{native: &r.batch.columns[x.slot], index: i, width: 8, values: true, decimals: []int{i}})
			f.decimalSums++
			d.liveAccs = true
			continue
		}
		k, ok := bySlot[x.slot]
		if !ok {
			k = len(d.columns)
			bySlot[x.slot] = k
			col := &r.batch.columns[x.slot]
			width := r.operands[i].Scalar.classBodyWidth()
			if col.class == layoutInt64 {
				width = 8
			}
			d.columns = append(d.columns, denseColumn{native: col, index: i, width: width, floating: leafFloatType(&r.operands[i])})
		}
		c := &d.columns[k]
		c.specs = append(c.specs, i)
		c.values = c.values || plan != planCount
		d.liveAccs = d.liveAccs || c.floating && c.values
	}
	g.fold = f
	return true
}

func (g *pipelineGroups) evaluateKeys(r *typedReader, active *[4]uint64) bool {
	for _, key := range g.keyExprs {
		if key.eval(&r.batch, active) == nil {
			return false
		}
	}
	return true
}

// Probe before committing the scan. On a decline, discard the provisional
// index and repeat this window in order, including its first failed reserve.
func (g *pipelineGroups) prepare(r *typedReader, active [4]uint64, kept int) bool {
	f := g.fold
	d := f.dense
	d.selected = active
	n := r.batch.rows
	start := len(g.table)
	f.added, f.keyBytes, f.hashCharge = 0, 0, 0
	if len(g.keys) == 1 {
		key := &r.batch.columns[g.keyExprs[0].slot]
		if f.text != nil {
			for j, w := range active {
				for mask := bits.Reverse64(w); mask != 0; mask &= mask - 1 {
					i := j*64 + bits.TrailingZeros64(mask)
					group := f.internText(key.text[i], start)
					d.ids[i] = group.id - 1
					f.hashCharge += int64(group.size) * costs.HashKey
				}
			}
		} else {
			var words [typedBatchRows]uint64
			key.groupWords(n, &words)
			keyAt := func(i int, _ uint64) (Value, error) { return key.value(i), nil }
			if !assignGroupOrdinals(f, key.nulls[:], 0, 8, g.table, words[:n], keyAt) {
				return false
			}
		}
		for _, key := range d.pending[:f.added] {
			g.table = append(g.table, laneGroup{key: key})
		}
	} else {
		t := f.tuple
		for k, x := range g.keyExprs {
			if col := &r.batch.columns[x.slot]; col.class != layoutVarbytes {
				col.groupWords(n, &t.parts[k].words)
			}
		}
		for j, w := range active {
			for mask := bits.Reverse64(w); mask != 0; mask &= mask - 1 {
				i := j*64 + bits.TrailingZeros64(mask)
				t.scratch = t.scratch[:0]
				var size int64
				for k, x := range g.keyExprs {
					col := &r.batch.columns[x.slot]
					if col.class == layoutVarbytes {
						size += t.text(col.text[i])
					} else if col.nulls[i/8]&(0x80>>(i%8)) != 0 {
						t.scratch = append(t.scratch, 0)
					} else {
						t.word(t.parts[k].words[i])
					}
				}
				f.hashCharge += size * costs.HashKey
				id, ok := t.index[string(t.scratch)]
				if !ok {
					f.keyBytes += size
					id = len(g.table)
					t.index[string(t.scratch)] = id
					for k, x := range g.keyExprs {
						g.keys[k] = r.batch.columns[x.slot].value(i)
					}
					g.table = append(g.table, newLaneGroup(g.keys))
				}
				d.ids[i] = id
			}
		}
	}
	bytes := int64(len(g.table)-start)*g.base + f.keyBytes
	// At most ten four-digit groups per addition for any integer prefix.
	growth := int64(kept*f.decimalSums) * 10 * memoryDecimalGroup
	remaining := int64(g.env.exec.session.workMem) - g.resident - growth
	if t := r.extrema; t != nil {
		for j := start; j < len(g.table); j++ {
			t.entries[j-start] = g.base + g.table[j].payload()
		}
		t.prepare(active, nil, d, g.table[:start])
	}
	delta, ok := reserveGroupBatch(r.extrema, g.charge, g.bounded, bytes, remaining)
	if !ok {
		g.table = g.table[:start]
		return false
	}
	g.resident += delta
	if d.liveAccs {
		for i := start; i < len(g.table); i++ {
			g.table[i].accs = newAccsForSpecs(f.specs, g.env.exec.session.timeZone)
		}
	}
	return true
}

func (g *pipelineGroups) accumulate(r *typedReader, kept int) error {
	m := g.child.meter
	for range kept {
		if err := m.PollStep(); err != nil {
			return err
		}
	}
	m.Charge(int64(kept)*r.cost + g.fold.hashCharge)
	if r.extrema != nil {
		r.extrema.commit(nil, g.table, m)
	}
	d := g.fold.dense
	if err := d.accumulate(nil, 0, r.batch.rows, g.table, m); err != nil {
		return err
	}
	g.resident += d.growth
	return nil
}

func (c *batchColumn) groupWords(n int, words *[typedBatchRows]uint64) {
	if c.class == layoutFloat32 || c.class == layoutFloat64 {
		var buf [typedBatchRows]float64
		floatOrderWords(c.floats(buf[:n]), words)
	} else {
		c.order64(words[:n])
	}
}
