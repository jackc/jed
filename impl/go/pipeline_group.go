package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// The table lives across pulls. The native fold may be retired at any
// batch boundary, leaving ordinary accumulators for the remaining rows.
type pipelineGroups struct {
	pipeline       *inlinePipeline
	plan           *selectPlan
	env            *evalEnv
	meter          *costMeter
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
	inputTypes     []colType
}

func newBatchGroups(plan *selectPlan, env *evalEnv, m *costMeter, bounded bool) pipelineGroups {
	g := pipelineGroups{plan: plan, env: env, meter: m, charge: m.stateCharge(), keys: make([]Value, len(plan.groupKeys)), bounded: bounded}
	g.base = memEntryBytes(g.keys)
	if g.bounded {
		g.base = laneGroupBaseBytes(plan.aggSpecs, env.exec.session.timeZone) + int64(len(g.keys)-1)*memoryValue
	}
	return g
}

func (p *inlinePipeline) grouped() (emitter, error) {
	db, m := p.env.exec, p.child.meter
	g := newBatchGroups(p.plan, p.env, m, db.boundedBlockingEligible(p.plan))
	g.pipeline = p
	g.own = &blockingOwner{db: db}
	g.index = newLaneGroupIndex()
	var escaped *rowSpool
	defer func() { g.own.closeAll(escaped) }()
	defer g.charge.releaseAll()
	if err := p.runBatches(nil, &g, nil); err != nil {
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
	out, err := g.finish()
	if err != nil {
		return emitter{}, err
	}
	g.charge.releaseAll()
	return out.emit(p.plan, p.env, m, g.own, &escaped)
}

func (g *pipelineGroups) resumeRows() error {
	// A replay can exceed the decimal widths inferred for the batch chain.
	g.inputTypes = nil
	m := g.meter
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
		ok, err := g.pipeline.nextInput()
		if err != nil || !ok {
			return err
		}
		if err := m.Step(); err != nil {
			return err
		}
		for j, col := range g.plan.groupKeys {
			if col < len(g.pipeline.input) {
				g.keys[j] = g.pipeline.input[col]
			} else {
				v, err := g.plan.groupExprs[col-len(g.pipeline.input)].eval(g.pipeline.input, g.env, m)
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
	db, m := g.env.exec, g.meter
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
			v, err = spec.operand.eval(g.pipeline.input, g.env, m)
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
	g.inputTypes = types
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
	if len(g.keys) > 1 || r.batch.columns[g.keyExprs[0].slot].class == layoutDecimal {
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
		if r.extrema != nil && r.extrema.handles(i) {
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
			t := &r.operands[i]
			d.columns = append(d.columns, denseColumn{
				native: &r.batch.columns[x.slot], index: i, width: 8, values: true,
				fixed: fixedDecimalColumn(t), scale: t.DecScale, decimals: []int{i},
			})
			f.decimalGrowth += decimalPrefixBytes(&r.operands[i])
			d.liveAccs = true
			continue
		}
		k, ok := bySlot[x.slot]
		if !ok {
			k = len(d.columns)
			bySlot[x.slot] = k
			col := &r.batch.columns[x.slot]
			width := r.operands[i].Scalar.classBodyWidth()
			if col.class == layoutInt64 || col.class == layoutDecimal {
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
	if f.tuple == nil {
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
			t.parts[k].loadColumn(&r.batch.columns[x.slot], n)
		}
		for j, w := range active {
			for mask := bits.Reverse64(w); mask != 0; mask &= mask - 1 {
				i := j*64 + bits.TrailingZeros64(mask)
				size := t.encodeBatch(i)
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
	growth := int64(kept) * f.decimalGrowth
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
	m := g.meter
	for range kept {
		if err := m.PollStep(); err != nil {
			return err
		}
	}
	m.Charge(int64(kept)*r.cost + r.batch.extra + g.fold.hashCharge)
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

// GROUP BY and resident DISTINCT probe the same typed tuple encoding.
// Normalize each fixed-width column once per block.
func (part *tuplePart) loadColumn(c *batchColumn, n int) {
	part.column = c
	if c.class != layoutVarbytes && c.class != layoutDecimal {
		c.groupWords(n, &part.words)
	}
}

// Return the logical payload bytes charged to this candidate. Framing
// bytes are private to the map and never affect the logical charge.
func (t *tupleKey) encodeBatch(i int) int64 {
	t.scratch = t.scratch[:0]
	var size int64
	for j := range t.parts {
		part := &t.parts[j]
		c := part.column
		if c.class == layoutVarbytes {
			size += t.text(c.text[i])
		} else if c.missing(i) {
			t.scratch = append(t.scratch, 0)
		} else if c.class == layoutDecimal {
			// A position has one scale and width for the entire input.
			t.word(uint64(c.i64[i]))
			if len(c.i64) > typedBatchRows {
				t.scratch = binary.LittleEndian.AppendUint64(t.scratch, uint64(c.i64[typedBatchRows+i]))
			}
			size += c.decimalBytes(i)
		} else {
			t.word(part.words[i])
		}
	}
	return size
}

func (c *batchColumn) groupWords(n int, words *[typedBatchRows]uint64) {
	if c.class == layoutBool {
		for i := range n {
			words[i] = c.bit(i)
		}
	} else if c.class == layoutFloat32 || c.class == layoutFloat64 {
		var buf [typedBatchRows]float64
		floatOrderWords(c.floats(buf[:n]), words)
	} else {
		c.order64(words[:n])
	}
}

func (g *pipelineGroups) finish() (groupOutput, error) {
	return finishGroups(g.plan, g.inputTypes, g.table, g.fold, g.env, g.meter, g.bounded)
}

// Decimal GROUP BY uses the ordinary scan and filter schedule. Only
// the resident input representation changes (memory.md §5.4).
func residentDecimalGroup(p *selectPlan, types []colType, m *costMeter) bool {
	if !p.isAgg || len(p.groupKeys) == 0 || len(p.rels) != 1 || p.distinct || p.hasWindow || !typedConsumerShape(p, m) {
		return false
	}
	for _, k := range p.groupKeys {
		if k < len(types) && fixedDecimalColumn(&types[k]) {
			return true
		}
	}
	return false
}

// The sealed input can be traversed again. A speculative trap or a
// group table that would spill returns to the original blocking fold,
// before any group or aggregate has been published.
func (r *typedReader) groupRows(m *costMeter, bounded bool) (groupOutput, bool, error) {
	if int64(r.count) > math.MaxUint32 {
		return groupOutput{}, false, nil
	}
	// blockingAggregate first spools the filtered input with one
	// additional fixed-width slot per computed key. Preserve its spill
	// boundary even when the group table itself would fit.
	if bounded && len(r.plan.groupExprs) != 0 &&
		int64(r.count)*memoryValue*int64(len(r.plan.groupExprs)) > int64(r.env.exec.session.workMem)-r.retained {
		return groupOutput{}, false, nil
	}
	g := newBatchGroups(r.plan, r.env, m, bounded)
	defer g.charge.releaseAll()
	tools := &r.env.exec.laneTools().typed
	if !g.bind(r, r.source.types) {
		tools.declinedExpression++
		return groupOutput{}, false, nil
	}
	mark := m.mark()
	for k := range r.source.blocks {
		active := &r.selected[k]
		n := selectedCount(active)
		if n == 0 {
			continue
		}
		r.loadBlock(&r.source.blocks[k])
		if !g.evaluateKeys(r, active) || !r.evaluate(active) {
			tools.replayed++
			m.rewind(mark)
			return groupOutput{}, false, nil
		}
		if !g.prepare(r, *active, n) {
			tools.declinedBudget++
			m.rewind(mark)
			return groupOutput{}, false, nil
		}
		if err := g.accumulate(r, n); err != nil {
			return groupOutput{}, false, err
		}
	}
	tools.grouped++
	rows, err := g.finish()
	return rows, true, err
}
