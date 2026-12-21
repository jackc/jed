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
			} else if s.operandScalar != nil {
				t.Scalar = *s.operandScalar
			} else {
				return nil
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
	return typedLayout(t)
}

func typedGroupOutput(p *selectPlan, input []colType, n int, env *evalEnv, m *costMeter, bounded bool) groupOutput {
	// Amortize block allocation and binding over at least half a block.
	if n < typedBatchRows/2 || p.hasWindow || p.distinct || p.distinctOn != 0 ||
		!m.canBatchCosts() || m.queryMemoryActive() ||
		env.exec.explainActual != nil || env.exec.laneTools().relationsOff {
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
		if bounded && (class == layoutVarbytes || class == layoutDecimal) {
			computed.boundedPayload = true
		}
		computed.exprs = append(computed.exprs, e)
		computed.types = append(computed.types, t)
	}
	src := &typedRelation{types: types}
	if bounded {
		fixed := src.rowBytes() + memoryValue*int64(len(order)+len(p.orderExprs))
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
	src.blocks = make([]typedBlock, 0, (n+typedBatchRows-1)/typedBatchRows)
	return groupOutput{reader: r, order: order, computed: computed}
}

// blockingOrder retains the row, appended expressions and a further
// copy of each sort key in its run. Include repeated variable payloads.
// Check known sizes before HAVING. Charge the unknown payloads
// against the remainder as the expressions run.
func (out *groupOutput) fits(budget int) bool {
	r := out.reader
	size := r.source.measure(nil, nil)
	size += int64(r.count) * memoryValue * int64(len(r.plan.orderExprs)+len(out.order))
	for _, e := range r.plan.orderExprs {
		if e.kind == reColumn {
			size += r.columnPayload(e.index)
		}
	}
	for _, k := range out.order {
		if k.idx < len(r.source.types) {
			size += r.columnPayload(k.idx)
		}
	}
	if out.computed != nil && out.computed.boundedPayload {
		out.computed.remaining = int64(budget) - size
	}
	return size <= int64(budget)
}

// Reuse committed key vectors when their layout matches the result.
// A widened expression slot can require conversion to its declared width.
func (d *denseGroups) installKeys(dst *typedRelation) bool {
	if d.n == 0 || d.blocks[0].values != nil || d.blocks[0].tuples != nil {
		return false
	}
	class, ok := typedLayout(&dst.types[0])
	if !ok || class != d.blocks[0].key.class {
		return false
	}
	dst.n = d.n
	dst.blocks = make([]typedBlock, len(d.blocks))
	for j, block := range d.blocks {
		b := &dst.blocks[j]
		b.rows = min(d.n-j*typedBatchRows, typedBatchRows)
		b.columns = make([]batchColumn, len(dst.types))
		b.columns[0] = block.key
		initTypedColumns(b.columns[1:], dst.types[1:])
	}
	return true
}

func finishGroups(p *selectPlan, input []colType, groups []laneGroup, fold *groupFold, env *evalEnv, m *costMeter, bounded bool) (groupOutput, error) {
	n := len(groups)
	var dense *denseGroups
	if fold != nil && fold.dense != nil {
		dense = fold.dense
		n = dense.n
	}
	out := typedGroupOutput(p, input, n, env, m, bounded)
	installed := false
	if out.reader == nil {
		out.rows = make([]storedRow, n)
	} else if dense != nil {
		installed = dense.installKeys(out.reader.source)
	}
	zone := env.exec.session.timeZone
	var labels textBuffer
	var digits decimalDigits
	for i := range n {
		var group laneGroup
		g := &group
		if dense == nil || i < dense.prefix {
			g = &groups[i]
		} else if !installed {
			group = dense.groupAt(i)
		}
		var cols []batchColumn
		var at int
		if out.reader != nil {
			if installed {
				cols, at = out.reader.source.blocks[i/typedBatchRows].columns, i%typedBatchRows
			} else {
				cols, at = out.reader.source.appendSlot()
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
					return groupOutput{}, err
				}
				continue
			}
		}
		accs := g.accs
		var err error
		if dense != nil {
			accs, err = fold.finalAccs(i, g, zone, m)
			if err != nil {
				return groupOutput{}, err
			}
		}
		if out.reader == nil {
			out.rows[i], err = finalizeGroup(g.keys(), accs)
			if err != nil {
				return groupOutput{}, err
			}
			continue
		}
		for j, a := range accs {
			v, err := a.finalize(nil)
			if err != nil {
				return groupOutput{}, err
			}
			cols[j].put(at, v)
		}
	}
	if out.reader != nil && bounded && !out.fits(env.exec.session.workMem) {
		out.rows = relationBuffer{native: out.reader.source}.expand()
		out.reader = nil
	}
	return out, nil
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
			v := *op.committed.at(i)
			if op.plan == planCount {
				cols[op.spec].i64[at] = v.num
			} else {
				cols[op.spec].put(at, v)
			}
		}
	}
	// Finalization can overflow. Preserve aggregate order even when
	// an earlier COUNT bound the second column first.
	for j, result := range d.liveResults {
		plan := p.specs[j].plan
		if op := result.decimal; op != nil {
			total := op.stats.at(i)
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
		s := c.floats.stats.at(i)
		switch plan {
		case planCount:
			cols[j].i64[at] = s.total.count
		case planMin, planMax:
			cols[j].put(at, s.extremum(plan, c.width))
		default:
			v, err := s.total.finalize(plan)
			if err != nil {
				return err
			}
			cols[j].put(at, v)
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
			case plan == planCount:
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

func (out *groupOutput) project(m *costMeter, bounded bool) (emitter, error) {
	r := out.reader
	tools := &r.env.exec.laneTools().typed
	tools.groupResults++
	if r.plan.having != nil || len(out.order) == 0 {
		if err := r.filterBlocks(m, r.plan.having, r.plan.having != nil); err != nil {
			return emitter{}, m.costFirst(err)
		}
	}
	if len(out.order) == 0 || r.count == 0 {
		return r.project(), nil
	}
	src := r.source
	if out.computed != nil {
		var err error
		var last int
		src, last, err = out.computed.decorate(r, m, bounded)
		if err != nil {
			return emitter{}, m.costFirst(err)
		}
		if last >= 0 {
			return resumeGroupOrder(r, src, last, m)
		}
	} else if bounded && m.cancel != nil {
		for range r.count {
			if err := m.PollStep(); err != nil {
				return emitter{}, err
			}
		}
	}
	start, end := r.plan.windowBounds(int64(r.count))
	positions, err := src.orderPrefix(out.order, r.selected, r.count, start, end, m)
	if err != nil {
		return emitter{}, m.costFirst(err)
	}
	tools.ordered++
	return r.positionWindow(positions), nil
}

func (out *groupOutput) emit(p *selectPlan, env *evalEnv, m *costMeter, own *blockingOwner, escaped **rowSpool) (emitter, error) {
	db := env.exec
	bounded := len(p.groupKeys) > 0 && db.boundedBlockingEligible(p)
	if out.reader != nil {
		return out.project(m, bounded)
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
