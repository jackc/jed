package jed

import "encoding/binary"

// Composed expressions use physical row positions for checked arithmetic.
// A direct grouped operand stays in its compact callback lane.
type hostFoldWindow struct {
	typedExpressions
	calls    []hostFoldColumn
	roots    []*typedExpr // nil for direct grouped operands
	group    *hostWindowGroups
	floatRun bool // ungrouped, with no ordering dependencies between accumulators
}

type hostFoldColumn struct {
	src *hostBatchSlot
	dst int
}

func (b *hostBatch) bindWindow(keys []int, types []colType, specs []aggSpec, env *evalEnv) *hostFoldWindow {
	if len(keys) > 1 || len(keys) == 1 && !foldIntegerType(&types[keys[0]]) {
		return nil
	}
	for i := range b.slots {
		f := b.slots[i].typed
		if f == nil || !(layoutClasses[f.laneResult.class].integer || f.laneResult.class == layoutFloat32 || f.laneResult.class == layoutFloat64) {
			return nil
		}
	}
	w := &hostFoldWindow{roots: make([]*typedExpr, len(b.outputs)), floatRun: len(keys) == 0}
	var key *typedExpr
	if len(keys) != 0 {
		c := keys[0]
		class, ok := typedValueLayout(&types[c])
		if !ok {
			return nil
		}
		key = w.input(c, class)
		w.batch.columns[key.slot].host = types[c].Host
	}
	compact := 0
	for i := range b.outputs {
		out := &b.outputs[i]
		if key != nil && out.direct != nil {
			compact++
			continue
		} else if out.direct != nil {
			w.roots[i] = w.result(out.direct)
		} else {
			w.roots[i] = w.expression(out.root, types, env)
		}
		if w.roots[i] == nil {
			return nil
		}
		c := w.batch.columns[w.roots[i].slot].class
		w.floatRun = w.floatRun && (c == layoutFloat32 || c == layoutFloat64)
	}
	if compact+len(w.batch.columns) > maxTypedSlots {
		return nil
	}
	if key != nil {
		// Bind column pointers only after the final scratch slot is added.
		w.group = &hostWindowGroups{key: &w.batch.columns[key.slot]}
		w.group.bind(w, b.outputs, specs, env.exec.session.timeZone)
	}
	return w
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

// The checked expressions are speculative until every operand succeeds.
// On failure the visitor owns every prefetched answer and resolves the
// first error in row and operand order. On spill it owns only the suffix.
func (w *hostFoldWindow) fold(b *hostBatch, n *pnode, first, end int, whole []*acc, env *evalEnv, m *costMeter, run *hostFoldRun) (read, kept int, err error) {
	if n.packed == nil || !w.accepts(n.packed.dirs) {
		return 0, 0, nil
	}
	selected, filterCost, ok := b.prepareWindow(n, first, end, env, m, run.bound)
	if !ok {
		return 0, 0, nil
	}
	rows := end - first
	if selected == 0 {
		run.filter = filterCost
		return rows, 0, nil
	}
	w.load(n.packed.dirs, first, rows)
	if b.filter == nil {
		selectionWords(&w.batch.selected, nil, rows, false)
	} else {
		w.batch.selected = b.filter.batch.selected
	}
	for _, col := range w.calls {
		col.src.windowResult().expandNumeric(&w.batch.columns[col.dst])
	}
	for _, root := range w.roots {
		if root != nil && root.eval(&w.batch, &w.batch.selected) == nil {
			b.detachResults()
			return 0, 0, nil
		}
	}
	if err := m.Poll(); err != nil {
		return 0, 0, err
	}
	if w.group != nil {
		read, kept, err = w.group.fold(&w.batch, rows, selected, b.filter, filterCost, run)
		if read < rows && err == nil {
			b.detachResults()
		}
		return read, kept, err
	}
	if w.floatRun {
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
	return rows, kept, nil
}
