package jed

import "slices"

// A resident fold publishes synthetic slots in first-appearance order.
// Keep that complete result until the last possible spill decision.
type groupOutput struct {
	spool    *rowSpool
	rows     []storedRow
	reader   *typedReader
	order    []orderSlot
	computed *groupSortKeys
}

func groupExpressionType(t resolvedType) (colType, bool) {
	if t.kind == rtHost && t.host.isIntClass() {
		return colType{Scalar: t.host.carrier(), Host: t.host}, true
	}
	st, ok := resolvedToScalar(t)
	return colType{Scalar: st}, ok && t.kind != rtHost
}

func groupResultTypes(p *selectPlan, input []colType) []colType {
	width := len(p.groupKeys) + len(p.aggSpecs)
	if len(input) == 0 || width > maxTypedSlots {
		return nil
	}
	types := make([]colType, 0, width)
	for _, j := range p.groupKeys {
		if j < len(input) {
			types = append(types, input[j])
			continue
		}
		// Expressions follow the physical input, but their result slots
		// are interleaved with stored keys in master grouping order.
		expr := j - len(input)
		if expr >= len(p.groupExprTypes) {
			return nil
		}
		t, ok := groupExpressionType(p.groupExprTypes[expr])
		if !ok {
			return nil
		}
		types = append(types, t)
	}
	for i := range p.aggSpecs {
		s := &p.aggSpecs[i]
		var t colType
		switch s.plan {
		case planCount, planCountStar, planSumInt:
			t.Scalar = scalarInt64
		case planSumDecimal, planAvg:
			t.Scalar = scalarDecimal
		case planSumFloat32, planAvgFloat32:
			t.Scalar = scalarFloat32
		case planSumFloat64, planAvgFloat64:
			t.Scalar = scalarFloat64
		case planMin, planMax:
			if s.operand.kind == reColumn {
				t = input[s.operand.index]
			} else {
				var ok bool
				if t, ok = s.expressionType(); !ok {
					return nil
				}
			}
		default:
			return nil
		}
		types = append(types, t)
	}
	for i := range types {
		if _, ok := groupLayout(&types[i]); !ok {
			return nil
		}
	}
	return types
}

// Final results have no fixed-width arithmetic requirement.
func groupLayout(t *colType) (layoutClass, bool) {
	if variableDecimal(t) {
		return layoutDecimal, true
	}
	return typedValueLayout(t)
}

// A resident output probe can replay HAVING and ORDER BY against the
// finalized group rows. No nested execution may observe its reservations.
func residentGroupExpressions(p *selectPlan) bool {
	if !discardSafe(p.having) || observesGroupAccount(p.having) {
		return false
	}
	for _, e := range p.orderExprs {
		if !discardSafe(e) || observesGroupAccount(e) {
			return false
		}
	}
	return true
}

func observesGroupAccount(e *rExpr) bool {
	if e == nil {
		return false
	}
	if e.kind == reInitPlan || e.kind == reSubquery || e.kind == reHostFunc {
		return true
	}
	for child := range e.children {
		if observesGroupAccount(child) {
			return true
		}
	}
	return false
}

func typedGroupOutput(p *selectPlan, input []colType, n int, env *evalEnv, m *costMeter, bounded bool) groupOutput {
	// Amortize block allocation and binding over at least half a block.
	if n < typedBatchRows/2 || p.hasWindow || p.distinct || p.distinctOn != 0 ||
		(m.queryMemoryActive() || meteredRelationGroups(p, m)) && !residentGroupExpressions(p) ||
		env.exec.laneTools().relationsOff {
		return groupOutput{}
	}
	types := groupResultTypes(p, input)
	if types == nil {
		return groupOutput{}
	}
	// An ORDER BY aggregate can resolve to a bare synthetic slot.
	// Only computed expressions need additional physical columns.
	var computed *groupSortKeys
	order := slices.Clone(p.order)
	for i := range order {
		k := &order[i]
		if k.collation != nil {
			return groupOutput{}
		}
		if k.idx < len(types) {
			continue
		}
		e := p.orderExprs[k.idx-len(types)]
		if e.kind == reColumn {
			if e.index >= len(types) {
				return groupOutput{}
			}
			k.idx = e.index
			continue
		}
		t := colType{Scalar: k.exprScalar}
		class, ok := groupLayout(&t)
		if !ok {
			return groupOutput{}
		}
		if computed == nil {
			computed = &groupSortKeys{}
		}
		k.idx = len(types) + len(computed.exprs)
		if k.idx >= maxTypedSlots {
			return groupOutput{}
		}
		if class == layoutVarbytes || class == layoutDecimal {
			if bounded {
				computed.payloadCopies = 2
			} else if m.queryMemoryActive() {
				computed.payloadCopies = 1
			}
		}
		computed.exprs = append(computed.exprs, e)
		computed.types = append(computed.types, t)
	}
	src := &typedRelation{types: types}
	if bounded {
		fixed := src.rowBytes()
		if p.having == nil || !m.queryMemoryActive() {
			fixed += memoryValue * int64(len(order)+len(p.orderExprs))
		}
		if int64(n) > int64(env.exec.session.workMem)/fixed {
			return groupOutput{}
		}
	}
	r := &typedReader{source: src, plan: p, count: n, env: env}
	r.nativeInputs = true
	if p.having != nil {
		mask := make([]bool, len(types))
		for j := range mask {
			mask[j] = true
		}
		if !r.bindFilter(p.having, types, mask) {
			return groupOutput{}
		}
	}
	if !r.bindOutputs(types) {
		return groupOutput{}
	}
	return groupOutput{reader: r, order: order, computed: computed}
}

// blockingOrder retains the row, appended expressions and a further
// copy of each sort key in its run. Include repeated variable payloads.
// Charge unknown payloads against the remainder as expressions run.
func (out *groupOutput) orderBytes(size int64, bounded bool) int64 {
	r := out.reader
	size += int64(r.count) * memoryValue * int64(len(r.plan.orderExprs))
	for _, e := range r.plan.orderExprs {
		if e.kind == reColumn {
			size += r.columnPayload(e.index)
		}
	}
	if !bounded {
		return size
	}
	size += int64(r.count) * memoryValue * int64(len(out.order))
	for _, k := range out.order {
		if k.idx < len(r.source.types) {
			size += r.columnPayload(k.idx)
		}
	}
	return size
}

// A committed key vector can supply the first column directly. Leave
// repeated reductions empty until their source columns are complete.
func (dst *typedRelation) initGroupBlocks(d *denseGroups, n, keys int, reuse aggregateReuse) bool {
	installed := false
	if d != nil && n != 0 && d.blocks[0].values == nil && d.blocks[0].tuples == nil && d.blocks[0].spans == nil {
		class, ok := typedValueLayout(&dst.types[0])
		installed = ok && class == d.blocks[0].key.class && dst.types[0].Host == d.blocks[0].key.host
	}
	dst.n = n
	dst.blocks = make([]typedBlock, (n+typedBatchRows-1)/typedBatchRows)
	for j := range dst.blocks {
		b := &dst.blocks[j]
		b.rows = min(n-j*typedBatchRows, typedBatchRows)
		b.columns = make([]batchColumn, len(dst.types))
		first := 0
		if installed {
			b.columns[0] = d.blocks[j].key
			first = 1
		}
		for slot, source := range reuse {
			if source.result != 0 {
				end := keys + slot
				initTypedColumns(b.columns[first:end], dst.types[first:end])
				first = end + 1
			}
		}
		initTypedColumns(b.columns[first:], dst.types[first:])
	}
	return installed
}

func finishGroups(p *selectPlan, input []colType, groups []laneGroup, fold *groupFold, host *hostWindowGroups, env *evalEnv, m *costMeter, bounded bool) (groupOutput, error) {
	n := len(groups)
	var dense *denseGroups
	var reuse aggregateReuse
	if fold != nil && fold.dense != nil {
		reuse = fold.reuse
		dense = fold.dense
		n = dense.n
	}
	m.Charge(int64(n) * costs.StateEntry)
	// A scalar group already owns its immutable key Values. On a direct
	// projection keep those strings through emission instead of copying
	// each one into a typed byte column and back out to a string.
	shareKeys := false
	if dense == nil && p.having == nil && len(p.order) == 0 && projectsOnlyColumns(p) {
		for _, j := range p.groupKeys {
			if j < len(input) && leafTextKey(&input[j]) {
				shareKeys = true
				break
			}
		}
	}
	var out groupOutput
	if !shareKeys {
		out = typedGroupOutput(p, input, n, env, m, bounded)
	}
	installed := false
	if out.reader == nil {
		out.rows = make([]storedRow, n)
	} else {
		// The packed fold has just settled its pending scan and reduction costs.
		if err := m.Guard(); err != nil {
			return groupOutput{}, err
		}
		installed = out.reader.source.initGroupBlocks(dense, n, len(p.groupKeys), reuse)
	}
	zone := env.exec.session.timeZone
	var labels textBuffer
	var digits decimalDigits
	var group laneGroup
	for i := range n {
		g := &group
		if dense == nil || i < dense.prefix {
			g = &groups[i]
		} else if !installed {
			group = dense.groupAt(i)
		}
		var cols []batchColumn
		var at int
		if out.reader != nil {
			cols, at = out.reader.source.blocks[i/typedBatchRows].columns, i%typedBatchRows
			if !installed {
				for j, v := range g.keys() {
					// Pack retained UTF-8 keys together. The incoming strings
					// belong to the group table, which can now be released.
					if cols[j].class == layoutVarbytes && n >= typedBatchRows && !v.IsNull() {
						cols[j].text[at] = labels.store(v.str())
					} else {
						cols[j].put(at, v)
					}
				}
			}
			cols = cols[len(p.groupKeys):]
			if g.accs == nil && dense != nil {
				if err := fold.writeDense(i, g, cols, at, &digits); err != nil {
					return out.prefix(i), err
				}
				continue
			}
		}
		accs := g.accs
		if host != nil {
			accs = host.restore(i)
		}
		var err error
		if dense != nil {
			accs, err = fold.finalAccs(i, g, zone, m)
			if err != nil {
				return out.prefix(i), err
			}
		}
		if out.reader == nil {
			out.rows[i], err = reuse.finalizeRow(g.keys(), accs)
			if err != nil {
				return out.prefix(i), err
			}
			continue
		}
		for j, a := range accs {
			if reuse.duplicate(j) {
				continue
			}
			v, err := a.finalize(nil)
			if err != nil {
				return out.prefix(i), err
			}
			cols[j].put(at, v)
		}
	}
	if out.reader != nil {
		reuse.publish(out.reader.source, len(p.groupKeys))
	}
	// A finite account measures the actual survivors after HAVING once
	// the group table has returned its charge.
	if out.reader != nil && bounded && !m.queryMemoryActive() {
		remaining := int64(env.exec.session.workMem) - out.orderBytes(out.reader.source.measure(nil, nil), true)
		if remaining < 0 {
			out.rows = relationBuffer{native: out.reader.source}.expand()
			out.reader = nil
		} else if out.computed != nil {
			out.computed.remaining = remaining
		}
	}
	return out, nil
}

// Keep only completed synthetic rows for memory accounting when
// finalization fails. No part of an errored result is emitted.
func (out groupOutput) prefix(n int) groupOutput {
	if out.reader == nil {
		out.rows = out.rows[:n]
	} else {
		src := out.reader.source
		src.n = n
		src.blocks = src.blocks[:(n+typedBatchRows-1)/typedBatchRows]
		if tail := n % typedBatchRows; tail != 0 {
			src.blocks[n/typedBatchRows].rows = tail
		}
	}
	return out
}

// Write compact states directly into the result columns.
func (p *groupFold) writeDense(i int, g *laneGroup, cols []batchColumn, at int, digits *decimalDigits) error {
	d := p.dense
	for _, j := range d.stars {
		if p.countsKey(i, g, j.slot) {
			cols[j.spec].i64[at] = *d.counts.at(i)
		}
	}
	if t := p.extrema; t != nil {
		for k := range t.ops {
			op := &t.ops[k]
			if op.total != nil {
				continue // finalized in aggregate order below
			}
			if op.decimal != nil {
				op.decimal.write(&cols[op.spec], at, i, op.plan, digits)
				continue
			}
			dst := &cols[op.spec]
			switch {
			case op.text != nil:
				// The fold is complete. Publish the immutable owned span.
				if span := op.text.at(i).span(); span != nil {
					dst.text[at] = span
				} else {
					dst.put(at, NullValue())
				}
			case op.plan == planCount:
				dst.i64[at] = op.committed.at(i).num
			default:
				dst.put(at, *op.committed.at(i))
			}
		}
	}
	// Finalization can overflow. Preserve aggregate order even when
	// an earlier COUNT bound the second column first.
	for j, result := range d.liveResults {
		plan := p.specs[j].plan
		if op := result.decimal; op != nil {
			total := op.stats.at(i)
			if plan == planCount {
				cols[j].i64[at] = total.count
				continue
			}
			if total.count == 0 {
				cols[j].put(at, NullValue())
				continue
			}
			v, err := total.sum.finalize(plan, total.count, digits)
			if err != nil {
				return err
			}
			cols[j].decimals[at] = v
			continue
		}
		c := result.floating
		if c == nil {
			continue
		}
		if err := c.floats.stats.at(i).write(&cols[j], at, plan); err != nil {
			return err
		}
	}
	for k := range d.columns {
		c := &d.columns[k]
		if c.floats != nil || len(c.specs) == 0 {
			continue
		}
		s := c.statsAt(i)
		for _, j := range c.specs {
			dst := &cols[j]
			plan := p.specs[j].plan
			switch {
			case plan == planCount || plan == planCountStar:
				dst.i64[at] = int64(s.count)
			case s.count == 0:
				dst.put(at, NullValue())
			case plan == planSumInt:
				dst.i64[at] = s.sum
			default:
				word := s.lo
				if plan == planMax {
					word = s.hi
				}
				v, err := forValue(&p.types[c.index], c.width, word)
				if err != nil {
					return err
				}
				dst.put(at, v)
			}
		}
	}
	return nil
}

// A bounded HAVING builds a second spool alongside the original.
// The unbounded executor instead releases rejected rows in place.
func (r *typedReader) admitHaving(m *costMeter, bounded bool) bool {
	kept := r.retained
	if r.count != r.source.n {
		kept = r.source.measure(nil, r.selected)
	}
	if bounded {
		if !m.query.tryReserve(kept) {
			return false
		}
		m.releaseQuery(r.retained)
	} else {
		m.releaseQuery(r.retained - kept)
	}
	r.retained = kept
	return true
}

// A zero emitter with no error declines the resident probe. The caller
// restores the meter before the ordinary spools see the first group.
func (out *groupOutput) project(m *costMeter, bounded bool) (emitter, error) {
	r := out.reader
	tools := &r.env.exec.laneTools().typed
	live := m.queryMemoryActive()
	if live {
		all := r.source.measure(nil, nil)
		if bounded && all > int64(r.env.exec.session.workMem) || !m.query.tryReserve(all) {
			return emitter{}, nil
		}
		r.retained = all
	}
	tools.groupResults++
	if r.plan.having != nil || len(out.order) == 0 {
		if err := r.filterBlocks(m, r.plan.having, r.plan.having != nil); err != nil {
			return emitter{}, m.costFirst(err)
		}
	}
	if live && r.plan.having != nil && !r.admitHaving(m, bounded) {
		return emitter{}, nil
	}
	aggregate := m.Accrued
	if len(out.order) > 0 {
		chargeOrderInput(m, r.plan, int64(r.count))
	}
	record := func() {
		if r.env.exec.explainActual != nil {
			r.env.exec.explainActual.output("Aggregate", int64(r.count))
			root := selectActualRootNode(r.plan)
			if root != "Aggregate" {
				r.env.exec.explainActual.recordParent("Aggregate", aggregate)
			}
			if len(out.order) > 0 && root != "Sort" {
				r.env.exec.explainActual.recordParent("Sort", m.Accrued)
			}
		}
	}
	if len(out.order) == 0 || r.count == 0 {
		record()
		return r.project(), nil
	}
	var size int64
	if live {
		// The run and sorted spool coexist. This pair dominates both
		// earlier overlaps, even for a top-K or empty output window.
		budget := m.query.limit - *m.query.used + r.retained
		if bounded {
			budget = min(budget/2, int64(r.env.exec.session.workMem))
		}
		size = out.orderBytes(r.retained, bounded)
		if size > budget {
			return emitter{}, nil
		}
		if out.computed != nil {
			out.computed.remaining = budget - size
		}
	}
	src := r.source
	if out.computed != nil {
		before := out.computed.remaining
		var err error
		var last int
		src, last, err = out.computed.decorate(r, m, bounded)
		if err != nil {
			return emitter{}, m.costFirst(err)
		}
		if last >= 0 {
			if live || meteredRelationGroups(r.plan, m) {
				return emitter{}, nil
			}
			return resumeGroupOrder(r, src, last, m)
		}
		size += before - out.computed.remaining
	} else if bounded && m.cancel != nil {
		for range r.count {
			if err := m.PollStep(); err != nil {
				return emitter{}, err
			}
		}
	}
	if live {
		peak := size
		if bounded {
			peak += size
		}
		if !m.query.tryReserve(peak - r.retained) {
			return emitter{}, nil
		}
		m.releaseQuery(peak - size)
		r.retained = size
	}
	start, end := r.plan.windowBounds(int64(r.count))
	positions, err := src.orderPrefix(out.order, r.selected, r.count, start, end, m)
	if err != nil {
		return emitter{}, m.costFirst(err)
	}
	tools.ordered++
	record()
	return r.positionWindow(positions), nil
}

// Neither a sealed relation nor a completed inline producer can rewind
// its input when a later HAVING or ORDER BY crosses a cost ceiling.
func meteredRelationGroups(p *selectPlan, m *costMeter) bool {
	return !m.canBatchCosts() && (p.rels[0].cte != nil || p.rels[0].derived != nil)
}

func (out *groupOutput) emit(p *selectPlan, env *evalEnv, m *costMeter, own *blockingOwner, escaped **rowSpool) (emitter, error) {
	db := env.exec
	bounded := len(p.groupKeys) > 0 && db.boundedBlockingEligible(p)
	if out.reader != nil {
		// A sealed reader has no enclosing scan attempt. On failure,
		// replay just HAVING and ordering from the complete group output.
		localReplay := meteredRelationGroups(p, m)
		if !m.queryMemoryActive() && !localReplay {
			return out.project(m, bounded)
		}
		mark := m.mark()
		em, err := out.project(m, bounded)
		if em.typed != nil {
			return em, nil
		}
		if executionStopped(err) {
			m.releaseQuery(out.reader.retained)
			return emitter{}, err
		}
		// A spill or expression error needs the exact row-by-row
		// reservation prefix. Group finalization itself never repeats.
		m.rewind(mark)
		out.rows = relationBuffer{native: out.reader.source}.expand()
		out.reader = nil
	}
	if out.spool != nil {
		return db.emitGroupSpool(p, out.spool, env, m, own, escaped)
	}
	if bounded {
		spool, err := out.toSpool(own)
		if err != nil {
			return emitter{}, err
		}
		return db.emitGroupSpool(p, spool, env, m, own, escaped)
	}
	if err := admitAggRows(out.rows, m); err != nil {
		return emitter{}, err
	}
	return orderAggSyntheticRows(p, out.rows, env, m)
}

func (out *groupOutput) toSpool(own *blockingOwner) (*rowSpool, error) {
	spool := own.spool()
	for _, row := range out.rows {
		if err := spool.push(row); err != nil {
			return nil, err
		}
	}
	return spool, nil
}
