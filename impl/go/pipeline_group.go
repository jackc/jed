package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
	"slices"
)

// The table lives across pulls. The native fold may be retired at any
// batch boundary, leaving ordinary accumulators for the remaining rows.
type pipelineGroups struct {
	pipeline       *inlinePipeline
	buffered       *bufferedGroupMemory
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
	keyExprs       typedGroupKeys
	decorated      [][]batchColumn
	inputTypes     []colType
	distinct       []distinctGroupCount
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
	defer func() { g.fold.releaseDense() }()
	if err := p.runBatches(nil, &g, nil); err != nil {
		return emitter{}, err
	}
	if !p.child.done {
		batched := p.consumerPassed
		if err := g.resumeRows(); err != nil {
			return emitter{}, err
		}
		p.recordRowFold(batched)
	}
	p.record(db.explainActual)
	if g.spill != nil {
		out, err := db.laneGroupFinish(g.spill, p.plan.aggSpecs, g.own, m)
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

func (g *pipelineGroups) restoreGroups() error {
	// A replay can exceed the decimal widths inferred for the batch chain.
	g.inputTypes = nil
	m := g.meter
	if g.fold != nil {
		// A declined probe can leave provisional ordinals in either index.
		// Only committed keys are published to the row reader.
		g.index = newLaneGroupIndex()
		register := func(i int) {
			g.index.insert(g.table[i].keys(), i)
			if g.table[i].accs == nil {
				g.table[i].accs = newAccsForSpecs(g.plan.aggSpecs, g.env.exec.session.timeZone)
			}
		}
		if err := g.fold.materializeDense(&g.table, register, m); err != nil {
			return err
		}
		g.fold.releaseDense()
		g.fold = nil
	}
	return nil
}

func (g *pipelineGroups) resumeRows() error {
	if err := g.restoreGroups(); err != nil {
		return err
	}
	m := g.meter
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
		if err := g.foldRow(g.pipeline.input); err != nil {
			return err
		}
	}
}

func (g *pipelineGroups) foldRow(row storedRow) error {
	db, m := g.env.exec, g.meter
	zone := db.session.timeZone
	var state storedRow
	var accs []*acc
	var change int64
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
			if b := g.buffered; b != nil {
				// The blocking reader appends the key before evaluating
				// operands, but commits the state only after the entire row.
				// The eager reader reserves just its index entry up front.
				if g.bounded {
					b.keys += b.keyWidth + size - g.base
					change = size
				} else {
					g.resident += size
				}
			} else if g.bounded {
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
		v, keep, err := pipelineOperand(&spec, row, g.env, m)
		if err != nil {
			return err
		}
		if !keep {
			continue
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
			if g.buffered != nil {
				change += delta
				continue
			}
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
	if b := g.buffered; b != nil {
		g.resident += change
		b.peak = max(b.peak, g.resident+b.keys)
		return nil
	}
	if g.bounded && (rejected || g.resident > int64(db.session.workMem)) {
		g.charge.releaseAll()
		spill, err := db.laneGroupHandover(g.table, nil, g.own)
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
	if r.distinctCounts != 0 && !g.bindDistinctCounts(r) {
		return false
	}
	if !g.keyExprs.bind(&r.typedExpressions, g.plan, types, g.env) {
		return false
	}
	r.cost += g.keyExprs.cost
	f := &groupFold{specs: g.plan.aggSpecs, types: r.operands, extrema: r.extrema}
	f.reuse = sharedAggregates(f.specs, r.roots, g.meter, true)
	var d *denseGroups
	if len(g.keys) == 0 {
		// A materialized whole-table fold has just ordinal zero.
		d = denseGroupPool.Get().(*denseGroups)
		f.dense = d
	} else {
		f.initBatchIndex(&g.keyExprs, &r.batch, g.plan.groupKeys)
		d = f.initDense()
	}
	bySlot := make(map[int]int)
	for i, x := range r.roots {
		if f.reuse.skipFold(i) {
			continue
		}
		if x == nil {
			d.stars = append(d.stars, groupCount{spec: i, slot: -1})
			continue
		}
		plan := r.plan.aggSpecs[i].plan
		if r.extrema != nil && r.extrema.handles(i) {
			continue
		}
		if plan == planAvg || plan == planSumDecimal {
			// Decimal prefixes change the resident measure after every fold.
			// Keep the exact sequence of reservations. Both streamed and
			// sealed input poll in accumulate before committing this block.
			if g.bounded && g.charge.active() || r.source == nil && !g.meter.canBatchCosts() {
				if r.extrema == nil {
					r.extrema = &pendingReductions{source: &r.typedExpressions}
					f.extrema = r.extrema
				}
				r.extrema.add(i, x.slot, plan)
				continue
			}
			// The ordered decimal scatter consumes full-width input words,
			// including when AVG widens a narrow integer.
			t := &r.operands[i]
			d.columns = append(d.columns, denseColumn{
				native: &r.batch.columns[x.slot], index: i, width: 8, values: true,
				slots: fixedDecimalColumn(t), scale: t.DecScale, decimals: []denseDecimal{{spec: i}},
			})
			// The spill bound counts every logical prefix.
			f.decimalGrowth += decimalPrefixBytes(t) * (1 + f.reuse.extra(i))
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
		c.values = c.values || plan != planCount && plan != planCountStar
	}
	f.bindLive(nil)
	g.fold = f
	return true
}

func (g *pipelineGroups) evaluateKeys(r *typedReader, active *[4]uint64) bool {
	return g.fold.evaluateBatchKeys(&g.keyExprs, &r.batch, *active)
}

// Probe before committing the scan. On a decline, discard the provisional
// index and repeat this window in order, including its first failed reserve.
func (g *pipelineGroups) prepare(r *typedReader, active [4]uint64, kept int, left int64) bool {
	f := g.fold
	d := f.dense
	if f.hashCharge >= left {
		return false
	}
	bytes := int64(f.added)*g.base + f.keyBytes
	growth := int64(kept) * f.decimalGrowth
	remaining := int64(g.env.exec.session.workMem) - g.resident - growth
	if t := r.extrema; t != nil {
		for j := range f.added {
			group := f.pendingGroup(j)
			t.entries[j] = g.base + f.entryPayload(d.n+j, &group)
		}
		if g.buffered != nil && g.bounded {
			t.keyOverhead = g.base - g.buffered.keyWidth
		}
		if !t.probeWindow(active, d, kept, f.added, left-f.hashCharge) {
			return false
		}
	}
	if g.buffered != nil {
		if !g.admitBufferedBatch(bytes, remaining) {
			return false
		}
		f.commitGroups()
		return true
	}
	delta, ok := reserveGroupBatch(r.extrema, g.charge, g.bounded, bytes, remaining)
	if !ok {
		return false
	}
	g.resident += delta
	f.commitGroups()
	return true
}

func (g *pipelineGroups) accumulate(r *typedReader, kept int) error {
	m := g.meter
	if err := m.pollBatch(kept); err != nil {
		return err
	}
	m.Charge(r.expressionCost(kept) + g.fold.hashCharge)
	if r.extrema != nil {
		r.extrema.commit(nil, g.fold.dense, m)
	}
	d := g.fold.dense
	if err := d.accumulate(nil, 0, r.batch.rows, m); err != nil {
		return err
	}
	if g.bounded {
		// Eager readers account only for the index entry. Decimal
		// accumulator growth belongs to the blocking state map.
		g.resident += d.growth
	}
	return m.Guard()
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
	t.hashUnits = 0
	for j := range t.parts {
		part := &t.parts[j]
		c := part.column
		if c.class == layoutVarbytes {
			n := t.text(c.textAt(i))
			size += n
			t.hashUnits += hashWork(n)
		} else if c.missing(i) {
			t.scratch = append(t.scratch, 0)
		} else if c.class == layoutDecimal {
			// A position has one scale and width for the entire input.
			t.word(uint64(c.i64[i]))
			if len(c.i64) > typedBatchRows {
				t.scratch = binary.LittleEndian.AppendUint64(t.scratch, uint64(c.i64[typedBatchRows+i]))
			}
			n := c.decimalBytes(i)
			size += n
			t.hashUnits += hashWork(n)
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
	return finishGroups(g.plan, g.inputTypes, g.table, g.fold, nil, g.env, g.meter, g.bounded)
}

// Decimal GROUP BY uses the ordinary scan and filter schedule. Only
// the resident input representation changes (memory.md §5.4).
func residentDecimalGroup(p *selectPlan, types []colType, env *evalEnv, m *costMeter) bool {
	if !p.isAgg || len(p.groupKeys) == 0 || len(p.rels) != 1 || p.distinct || p.hasWindow || !typedConsumerShape(p, env, m) {
		return false
	}
	for _, k := range p.groupKeys {
		if k < len(types) && fixedDecimalColumn(&types[k]) {
			return true
		}
	}
	return false
}

// Measure changes without publishing any charges until the entire
// materialized fold is known to fit. The input is already charged.
type bufferedGroupMemory struct {
	free, decoration     int64
	keyWidth, keys, peak int64
	seen                 int64
}

func (g *pipelineGroups) admitBufferedBatch(entries, remaining int64) bool {
	b := g.buffered
	b.decoration += g.keyExprs.payload
	if !g.bounded {
		// Eager groups hold only their keys until finalization.
		g.resident += entries
		return g.resident <= b.free-b.decoration
	}
	// The key spool grows monotonically and is always smaller than
	// the map. The map changes size only after a complete row.
	f := g.fold
	keys := int64(f.added)*b.keyWidth + f.keyBytes
	delta, mapPeak, combined := entries, entries, entries+keys
	if t := f.extrema; t != nil {
		delta, mapPeak, combined = t.delta, t.rowPeak, t.spoolPeak
	}
	b.peak = max(b.peak, g.resident+b.keys+b.seen+combined)
	b.keys += keys
	g.resident += delta
	return mapPeak <= remaining && b.peak <= b.free-b.decoration
}

func (g *pipelineGroups) admitBufferedOutput(r *typedReader, out *groupOutput) bool {
	b := g.buffered
	var size int64
	if out.reader != nil {
		size = out.reader.source.measure(nil, nil)
	} else {
		size = measureRows(g.meter.query, out.rows)
	}
	// Eager entries are replaced one by one. Each result includes
	// the key and has at least the size of its entry.
	peak := b.decoration + size
	if g.bounded {
		// The map, first-seen key spool and input survive output
		// creation. The decorated input replaces its source earlier.
		if size > int64(g.env.exec.session.workMem) {
			return false
		}
		peak = b.decoration + max(b.peak, g.resident+b.keys+b.seen+size)
		if len(r.plan.groupExprs) > 0 {
			peak = max(peak, r.retained+b.decoration)
		}
	}
	// Release the probe before the caller transfers the result into
	// the ordinary group output path. No expression runs in between.
	return g.charge.tryReserveDirect(peak)
}

// A checked callback or finalization failure returns in place. Settle
// the reached prefix just as the ordinary reader would. Eager output
// replaces its entries, while blocking output coexists with the map
// and the first-seen key spool. The caller releases this reservation.
func (g *pipelineGroups) failedGroupFold(out groupOutput, cause error) error {
	b := g.buffered
	if b == nil {
		return cause
	}
	n := len(out.rows)
	size := measureRows(g.meter.query, out.rows)
	if out.reader != nil {
		n = out.reader.source.n
		size = out.reader.source.measure(nil, nil)
	}
	if !g.bounded {
		size -= int64(n) * g.base
	}
	peak := b.decoration + max(b.peak, g.resident+b.keys+size)
	if err := g.charge.reserve(g.meter, peak); err != nil {
		return err
	}
	return cause
}

// The set belongs to one aggregate index. Its remaining key is the
// group ordinal and the exact signed word. Neither carries a payload.
type distinctGroupCount struct {
	source, target int
	seen           map[[2]int64]struct{}
}

// Require a sealed input and prove the membership table fits even
// when every argument is new. On a decline the original input can
// still pass to the ordinary spillable set before any transition.
func (g *pipelineGroups) bindDistinctCounts(r *typedReader) bool {
	m := g.meter
	size := int64(r.count) * int64(r.distinctCounts) * (memoryEntry + 3*memoryValue)
	if r.source == nil || !g.bounded || size > int64(g.env.exec.session.workMem) ||
		m.queryMemoryActive() && size > m.query.limit-m.mark().queryUsed {
		return false
	}
	g.distinct = make([]distinctGroupCount, 0, r.distinctCounts)
	for i, spec := range g.plan.aggSpecs {
		if !spec.distinct {
			continue
		}
		// FILTER already produces an independent view. A plain COUNT
		// needs its own before masking duplicates on a shared slot.
		src := r.roots[i].slot
		if spec.filter == nil {
			x := r.addSlot(r.batch.columns[src].class, true)
			if x == nil {
				return false
			}
			r.roots[i] = x
		}
		g.distinct = append(g.distinct, distinctGroupCount{source: src, target: r.roots[i].slot, seen: make(map[[2]int64]struct{})})
	}
	return true
}

// Use the same first-seen ordinals and transition kernel as a plain
// count. Only validity is private. One logical membership entry remains
// live through output, alongside the bounded group map and key spool.
func (g *pipelineGroups) selectDistinctCounts(r *typedReader, active *[4]uint64) {
	for j := range g.distinct {
		c := &g.distinct[j]
		dst := &r.batch.columns[c.target]
		*dst = r.batch.columns[c.source]
		for w, selected := range active {
			present := selected &^ binary.BigEndian.Uint64(dst.nulls[8*w:])
			for mask := bits.Reverse64(present); mask != 0; mask &= mask - 1 {
				i := w*64 + bits.TrailingZeros64(mask)
				key := [2]int64{int64(g.fold.dense.ids[i]), dst.integer(i)}
				if _, duplicate := c.seen[key]; duplicate {
					dst.nulls[i/8] |= 0x80 >> (i % 8)
					continue
				}
				c.seen[key] = struct{}{}
				g.fold.hashCharge += costs.StateEntry
				if g.buffered != nil {
					g.buffered.seen += memoryEntry + 3*memoryValue
				}
			}
		}
	}
}

// The sealed input can be traversed again. A speculative trap or a
// group table that would spill returns to the original blocking fold,
// before any group or aggregate has been published.
func (r *typedReader) groupRows(m *costMeter, bounded bool) (groupOutput, bool, error) {
	if int64(r.count) > math.MaxUint32 {
		return groupOutput{}, false, nil
	}
	// The ordinary decoration spool retains one extra slot for each
	// expression and the actual payload of every computed text key.
	remaining := int64(r.env.exec.session.workMem) - r.retained
	if bounded && len(r.plan.groupExprs) != 0 {
		remaining -= int64(r.count) * memoryValue * int64(len(r.plan.groupExprs))
		if remaining < 0 {
			return groupOutput{}, false, nil
		}
	}
	g := newBatchGroups(r.plan, r.env, m, bounded)
	defer g.charge.releaseAll()
	tools := &r.env.exec.laneTools().typed
	if !g.bind(r, r.source.types) {
		tools.declinedExpression++
		return groupOutput{}, false, nil
	}
	defer g.fold.releaseDense()
	mark := m.mark()
	if m.queryMemoryActive() {
		g.buffered = &bufferedGroupMemory{
			free:       m.query.limit - mark.queryUsed,
			decoration: int64(r.count) * memoryValue * int64(len(r.plan.groupExprs)),
			keyWidth:   memoryRow + int64(len(g.keys))*memoryValue,
		}
	}
	if r.hasCallbacks() && !r.callbackGroupsFit(&g) {
		tools.declinedBudget++
		return groupOutput{}, false, nil
	}
	if r.hasCallbacks() && len(r.plan.groupExprs) > 0 && !g.decorateKeys(r) {
		m.rewind(mark)
		return groupOutput{}, false, nil
	}
	for k := range r.source.blocks {
		active := &r.selected[k]
		n := selectedCount(active)
		if n == 0 {
			continue
		}
		r.loadBlock(&r.source.blocks[k])
		if g.decorated != nil {
			for i, col := range g.plan.groupKeys {
				if col >= len(r.source.types) {
					r.batch.columns[g.keyExprs.roots[i].slot] = g.decorated[k][col-len(r.source.types)]
				}
			}
		}
		keysOK := g.evaluateKeys(r, active)
		if !keysOK || !r.evaluateBlock(active, m) {
			if r.hasCallbacks() {
				if !keysOK {
					// No call was submitted for this block.
					r.consumer.host.reset()
				}
				if err := g.resumeReader(r, k); err != nil {
					return groupOutput{}, false, g.failedGroupFold(groupOutput{}, err)
				}
				break
			}
			tools.replayed++
			m.rewind(mark)
			return groupOutput{}, false, nil
		}
		if bounded && g.keyExprs.payload != 0 {
			remaining -= g.keyExprs.payload
			if remaining < 0 {
				tools.declinedBudget++
				m.rewind(mark)
				return groupOutput{}, false, nil
			}
		}
		if len(g.distinct) != 0 {
			g.selectDistinctCounts(r, active)
		}
		if !g.prepare(r, *active, n, math.MaxInt64) {
			tools.declinedBudget++
			m.rewind(mark)
			return groupOutput{}, false, nil
		}
		if err := g.accumulate(r, n); err != nil {
			return groupOutput{}, false, r.replayFold(m, mark, err)
		}
	}
	rows, err := g.finish()
	if err != nil && r.hasCallbacks() {
		return groupOutput{}, false, g.failedGroupFold(rows, err)
	}
	if err != nil && !m.canBatchCosts() {
		return groupOutput{}, false, r.replayFold(m, mark, err)
	}
	if g.buffered != nil && (err != nil || !g.admitBufferedOutput(r, &rows)) {
		// Ordinary finalization can spill before a later error.
		tools.replayed++
		m.rewind(mark)
		return groupOutput{}, false, nil
	}
	tools.grouped++
	return rows, true, err
}

// The ordinary sealed reader decorates every row before the first
// callback can fail. Retain just those additional fixed-width slots,
// preserving the input's positions, after callbackGroupsFit has
// checked both the decoration spool and the group/output owners.
func (g *pipelineGroups) decorateKeys(r *typedReader) bool {
	g.decorated = make([][]batchColumn, len(r.source.blocks))
	width := len(r.source.types)
	for k := range r.source.blocks {
		active := &r.selected[k]
		n := selectedCount(active)
		if n == 0 {
			continue
		}
		r.loadBlock(&r.source.blocks[k])
		if !g.keyExprs.evaluate(&r.batch, active) {
			return false
		}
		charge := int64(n)*g.keyExprs.cost + r.batch.extra
		if g.meter.pendingTrips(charge) {
			return false
		}
		g.meter.Charge(charge)
		g.decorated[k] = make([]batchColumn, len(g.plan.groupExprs))
		for j, col := range g.plan.groupKeys {
			if col >= width {
				v := r.batch.columns[g.keyExprs.roots[j].slot]
				v.i16, v.i32, v.i64 = slices.Clone(v.i16), slices.Clone(v.i32), slices.Clone(v.i64)
				g.decorated[k][col-width] = v
			}
		}
	}
	for j, col := range g.plan.groupKeys {
		if col >= width {
			g.keyExprs.roots[j] = &typedExpr{slot: g.keyExprs.roots[j].slot}
		}
	}
	r.cost -= g.keyExprs.cost
	return true
}

// A sealed reader with callbacks has already passed callbackGroupsFit.
// Its keys are input slots, so the suffix can continue in
// place even if a callback requests ordered execution or raises a trap.
// Keep the buffered reader's deferred memory and state-entry accounting.
func (g *pipelineGroups) resumeReader(r *typedReader, block int) (err error) {
	if err = g.restoreGroups(); err != nil {
		return err
	}
	saved := g.env.hostBatch
	defer func() {
		g.env.hostBatch = saved
		if err != nil {
			// Success settles these in finishGroups.
			g.meter.Charge(int64(len(g.table)) * costs.StateEntry)
		}
	}()
	batch := r.consumer.host
	batch.detachResults()
	g.env.hostBatch = batch
	for k := block; k < len(r.source.blocks); k++ {
		src := &r.source.blocks[k]
		for i := range src.rows {
			if r.selected[k][i/64]&(uint64(1)<<(63-i%64)) == 0 {
				continue
			}
			if err = g.meter.Step(); err != nil {
				return err
			}
			batch.row = i
			row := src.row(i)
			for j, col := range g.plan.groupKeys {
				if col < len(row) {
					g.keys[j] = row[col]
				} else {
					g.keys[j] = g.decorated[k][col-len(row)].value(i)
				}
			}
			if err = chargeHashKeys(g.meter, g.keys); err != nil {
				return err
			}
			if err = g.foldRow(row); err != nil {
				return err
			}
			r.consumer.ordered++
		}
		g.env.hostBatch = nil
	}
	return nil
}

func (r *typedReader) recordGroupPaths(n int64) {
	paths := r.env.exec.paths
	if r.consumer != nil && r.consumer.ordered != 0 {
		if n > r.consumer.ordered {
			paths.fallback(true)
		}
		paths.rowAggregate(true, r.consumer.ordered)
		n -= r.consumer.ordered
		if n == 0 {
			return
		}
	}
	paths.add("group/typed", n, 0, -1)
}
