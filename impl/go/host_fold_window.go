package jed

import "encoding/binary"

// Composed expressions use physical row positions for checked arithmetic.
// A direct grouped operand stays in its compact callback lane.
type hostFoldWindow struct {
	*typedExpressions
	calls    []hostFoldColumn
	roots    []*typedExpr // nil for direct grouped operands and COUNT(*)
	group    *hostWindowGroups
	floatRun bool // ungrouped, with no ordering dependencies between accumulators
}

// A filtered operand needs one bitmap. Its decoded inputs and
// variable cost scratch are common to every expression in the window.
type aggregateSelection struct {
	filter   *leafPredicate
	selected [4]uint64
}

type hostFoldColumn struct {
	src *hostBatchSlot
	dst int
}

func (b *hostBatch) bindWindow(keys []int, types []colType, specs []aggSpec, env *evalEnv) *hostFoldWindow {
	if len(specs) > maxTypedSlots || len(keys) > maxTypedSlots {
		return nil
	}
	w := &hostFoldWindow{typedExpressions: &typedExpressions{}, roots: make([]*typedExpr, len(b.outputs)), floatRun: len(keys) == 0}
	// Stored keys share their input slots with FILTER and operands. The
	// scan still owns the key tuple, lookup, memory admission and spill.
	slots := make([]int, len(keys))
	for j, c := range keys {
		x := w.bindColumn(c, types)
		if x == nil {
			return nil
		}
		slots[j] = x.slot
	}
	if !w.bindOperands(b, types, specs, env, len(keys) != 0) {
		return nil
	}
	if len(keys) != 0 {
		w.group = &hostWindowGroups{slots: slots}
		if len(keys) == 1 && layoutClasses[w.batch.columns[slots[0]].class].integer {
			w.group.key = &w.batch.columns[slots[0]]
		}
		w.group.bind(w, b.outputs, specs, env.exec.session.timeZone)
		for i := range b.selections {
			if b.selections[i].filter != nil {
				w.group.ops[i].selected = &b.selections[i].selected
			}
		}
	}
	return w
}

// Bind the consumer independently of the source. A packed grouped fold
// can consume compact results directly. Other reductions need a typed
// result at the same physical position as its input and group key.
func (w *hostFoldWindow) bindOperands(b *hostBatch, types []colType, specs []aggSpec, env *evalEnv, compactCalls bool) bool {
	for i := range b.slots {
		f := b.slots[i].typed
		if f == nil || !(layoutClasses[f.laneResult.class].integer || f.laneResult.class == layoutFloat32 || f.laneResult.class == layoutFloat64) {
			return false
		}
	}
	compact := 0
	for i := range b.outputs {
		out := &b.outputs[i]
		spec := &specs[i]
		if spec.filter != nil {
			if b.selections == nil {
				b.selections = make([]aggregateSelection, len(specs))
			}
			// FILTER is a Boolean value, so UNKNOWN on the left
			// of AND still reaches the right operand.
			predicate := w.nativePredicate(spec.filter, types, env)
			if predicate == nil {
				return false
			}
			b.selections[i].filter = predicate
			w.floatRun = false
		}
		if spec.plan == planCountStar {
			b.windowOnly, out.fixed, w.floatRun = true, true, false
			continue
		}
		if compactCalls && out.direct != nil {
			compact++
			continue
		} else if out.direct != nil {
			w.roots[i] = w.result(out.direct)
		} else if out.root != nil {
			w.roots[i] = w.expression(out.root, types, env)
		} else {
			// Store ordinary SQL operands in the same bounded slots,
			// reusing key and predicate inputs by column ordinal.
			t, ok := spec.expressionType()
			if spec.operand.kind == reColumn {
				t, ok = types[spec.operand.index], true
			}
			if !ok || !batchReduction(spec, &t) {
				return false
			}
			// COUNT reads only validity. A projected reader also has
			// exact coefficient transitions, unlike the packed window's
			// integer-only SUM/AVG accumulator.
			direct := spec.operand.kind == reColumn
			exact := w.borrowInputs && fixedDecimalColumn(&t) && (spec.plan == planSumDecimal || spec.plan == planAvg)
			if !(leafIntegerLayout(&t) || leafFloatType(&t) || leafBool(&t) || direct && (spec.plan == planCount || exact)) {
				return false
			}
			x := w.bindProjection(spec.operand, types, env)
			if x == nil {
				return false
			}
			w.roots[i], out.units, out.fixed = x, x.cost, true
			b.windowOnly = true
		}
		if w.roots[i] == nil {
			return false
		}
		c := w.batch.columns[w.roots[i].slot].class
		w.floatRun = w.floatRun && (c == layoutFloat32 || c == layoutFloat64)
	}
	if compact+len(w.batch.columns) > maxTypedSlots {
		return false
	}
	if w.branchBound > 0 {
		w.batch.perRow = new([typedBatchRows]int64)
	}
	b.branchBound = w.branchBound
	if b.selections != nil {
		// A constant predicate and bare aggregate have no operator
		// costs. Include the transition bound even in that case.
		b.branchBound = satAddInt64(b.branchBound, costs.AggregateAccumulate*int64(len(specs)))
	}
	return true
}

func (w *hostFoldWindow) result(s *hostBatchSlot) *typedExpr {
	x := w.add(s.typed.laneResult.class)
	if x != nil {
		w.calls = append(w.calls, hostFoldColumn{s, x.slot})
		w.batch.columns[x.slot].host = s.typed.result.host
	}
	return x
}

// bindHostFoldOutput already established the exact operation, width
// and fixed charges. Only the storage of intermediate results changes.
func (w *hostFoldWindow) expression(x *hostFoldExpr, types []colType, env *evalEnv) *typedExpr {
	if x.call != nil {
		return w.result(x.call)
	}
	if x.left == nil {
		return w.bindValue(x.node, types, env)
	}
	layout, _ := x.node.result.layout()
	e := w.add(layout.class)
	if e == nil {
		return nil
	}
	e.op, e.result = x.node.op, x.node.result
	w.batch.columns[e.slot].host = x.host
	e.left = w.expression(x.left, types, env)
	if e.left == nil {
		return nil
	}
	if x.node.kind == reCast {
		e.branch = &typedBranch{kind: reCast, target: x.node.result, args: []*typedExpr{e.left}}
		return e
	}
	if x.right != nil {
		e.right = w.expression(x.right, types, env)
		if e.right == nil {
			return nil
		}
		w.bindFixedInteger(e, layout.class)
	}
	return e
}

func (s *hostBatchSlot) expandNumeric(c *batchColumn) {
	clear(c.nulls[:])
	if s.answered == len(s.member) {
		copy(c.i16, s.lanes.out.Int16)
		copy(c.i32, s.lanes.out.Int32)
		copy(c.i64, s.lanes.out.Int64)
		copy(c.f32, s.lanes.out.Float32)
		copy(c.f64, s.lanes.out.Float64)
		return
	}
	for i, pos := range s.member {
		if pos < 0 {
			c.nulls[i/8] |= 0x80 >> (i % 8)
			continue
		}
		switch c.class {
		case layoutInt16:
			c.i16[i] = s.lanes.out.Int16[pos]
		case layoutInt32:
			c.i32[i] = s.lanes.out.Int32[pos]
		case layoutInt64:
			c.i64[i] = s.lanes.out.Int64[pos]
		case layoutFloat32:
			c.f32[i] = s.lanes.out.Float32[pos]
		case layoutFloat64:
			c.f64[i] = s.lanes.out.Float64[pos]
		}
	}
}

// Decode once and prepare every independent selection before any
// callbacks receive their arguments. A failed mask leaves the visitor
// responsible for evaluating that condition at its ordinary position.
func (w *hostFoldWindow) prepareInputs(b *hostBatch, l *paxLeaf, first, rows, kept int) bool {
	w.load(l, first, rows)
	if b.filter == nil {
		clear(w.batch.selected[:]) // a short tail may leave entire words unused
		selectionWords(&w.batch.selected, nil, rows, false)
	} else {
		w.batch.selected = b.filter.batch.selected
	}
	if w.batch.perRow != nil {
		clear(w.batch.perRow[:rows])
	}
	p := predicateBatch{regions: l.regions, first: first, rows: rows, native: &w.batch, perRow: w.batch.perRow}
	return w.selectInputs(b, p, kept)
}

func (w *hostFoldWindow) selectInputs(b *hostBatch, p predicateBatch, kept int) bool {
	for i := range b.selections {
		s := &b.selections[i]
		if s.filter != nil {
			s.selected = s.filter.eval(&p, &w.batch.selected, kept).yes
			if p.failed {
				return false
			}
		}
	}
	w.batch.extra += p.charge
	return true
}

// Group admission can stop anywhere inside the window. Count just
// the committed prefix, including selected rows with NULL operands.
func (w *hostFoldWindow) chargeInputs(b *hostBatch, read, kept int, run *hostFoldRun) {
	run.fold += w.batch.extra
	if read < w.batch.rows && w.batch.perRow != nil {
		for _, units := range w.batch.perRow[read:w.batch.rows] {
			run.fold -= units
		}
	}
	for i := range b.selections {
		if b.selections[i].filter == nil {
			continue
		}
		active := b.selections[i].selected
		if read < w.batch.rows {
			var prefix [4]uint64
			selectionWords(&prefix, nil, read, false)
			for j := range active {
				active[j] &= prefix[j]
			}
		}
		skipped := int64(kept - selectedCount(&active))
		run.skipped += skipped
		run.fold -= skipped * b.outputs[i].units
	}
}

func (w *hostFoldWindow) evaluateInputs(b *hostBatch) bool {
	for _, col := range w.calls {
		col.src.windowResult().expandNumeric(&w.batch.columns[col.dst])
	}
	for i, root := range w.roots {
		active := &w.batch.selected
		if b.selections != nil && b.selections[i].filter != nil {
			active = &b.selections[i].selected
		}
		if root != nil && root.eval(&w.batch, active) == nil {
			b.detachResults()
			return false
		}
	}
	return true
}

// The checked expressions are speculative until every operand succeeds.
// On failure the visitor owns every prefetched answer and resolves the
// first error in row and operand order. On spill it owns only the suffix.
func (w *hostFoldWindow) fold(b *hostBatch, n *pnode, first, end int, whole []*acc, env *evalEnv, m *costMeter, run *hostFoldRun) (read, kept int, err error) {
	if n.packed == nil || !w.accepts(n.packed.dirs) {
		return 0, 0, nil
	}
	selected, filterCost, ok := b.prepareWindow(n, first, end, env, m, run.bound, w)
	if !ok {
		return 0, 0, nil
	}
	rows := end - first
	if selected == 0 {
		run.filter = filterCost
		return rows, 0, nil
	}
	if !w.evaluateInputs(b) {
		return 0, 0, nil
	}
	if err := m.Poll(); err != nil {
		return 0, 0, err
	}
	if w.group != nil {
		read, kept, err = w.group.fold(&w.batch, rows, selected, b.filter, filterCost, run)
		if err == nil {
			w.chargeInputs(b, read, kept, run)
			if read < rows {
				b.detachResults()
			}
		}
		return read, kept, err
	}
	if w.floatRun {
		run.fold += w.batch.extra
		// All fallible arithmetic is complete. Each independent
		// accumulator can now fold a column in its own scan order.
		var mask [32]byte
		var active *[32]byte
		if selected != rows {
			for i, word := range w.batch.selected {
				binary.BigEndian.PutUint64(mask[8*i:], word)
			}
			active = &mask
		}
		run.filter = filterCost
		for i, root := range w.roots {
			run.fold += int64(selected) * b.outputs[i].units
			a := whole[i]
			c := multiColumn{accs: whole[i : i+1], sum: a.floatSum != nil, extrema: a.plan == planMin || a.plan == planMax}
			if err := c.foldBatch(&w.batch.columns[root.slot], rows, active, m); err != nil {
				return rows, selected, err
			}
		}
		return rows, selected, nil
	}
	for i := range rows {
		if f := b.filter; f != nil {
			run.filter += f.charges[i]
			if !f.selectedAt(first + i) {
				continue
			}
		}
		kept++
		for j, root := range w.roots {
			run.fold += b.outputs[j].units
			if b.selections != nil && b.selections[j].filter != nil && b.selections[j].selected[i/64]&(1<<(63-i%64)) == 0 {
				continue
			}
			if root == nil {
				whole[j].count++
				continue
			}
			c := &w.batch.columns[root.slot]
			if c.missing(i) {
				continue
			}
			a := whole[j]
			switch a.plan {
			case planCount:
				a.count++
			case planSumInt:
				if err := a.addInt(c.integer(i)); err != nil {
					return i + 1, kept, err
				}
			case planSumDecimal, planAvg:
				work, _ := a.sumDec.addInteger(c.integer(i))
				a.markDecimal()
				run.fold += costs.DecimalWork * work
			case planSumFloat32, planSumFloat64, planAvgFloat32, planAvgFloat64:
				a.floatSum.addNumber(c.number(i))
			case planMin, planMax:
				if c.class == layoutFloat32 || c.class == layoutFloat64 {
					a.mergeFloatExtremum(layoutClasses[c.class].bodyWidth, c.number(i))
					continue
				}
				x := c.integer(i)
				if !a.hasCur || a.plan == planMin && x < a.cur.num || a.plan == planMax && x > a.cur.num {
					a.cur, a.hasCur = c.value(i), true
				}
			}
		}
	}
	w.chargeInputs(b, rows, kept, run)
	return rows, kept, nil
}
