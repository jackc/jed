package jed

// A composed or grouped fold needs the original row positions. Expand
// each compact result into the same typed scratch as the stored inputs,
// so all expressions share the usual checked column arithmetic.
type hostFoldWindow struct {
	typedExpressions
	calls []int // scratch slot for each hostBatch slot, in call order
	roots []*typedExpr
	group *hostWindowGroups
}

// The cache stores ordinals, never pointers into the growing group slice.
// A collision consults the regular group table, as does the first lookup
// after a leaf that ran through the record visitor. NULL has its own slot.
type hostWindowGroups struct {
	key    *typedExpr
	groups *[]laneGroup
	lookup func(Value) (int, error)
	resize func(int64) bool // false when the completed row must hand over to spill
	cache  [typedBatchRows + 1]int
}

func (b *hostBatch) bindWindow(keys []int, types []colType, env *evalEnv) *hostFoldWindow {
	if len(keys) > 1 || len(keys) == 1 && !foldIntegerType(&types[keys[0]]) {
		return nil
	}
	for i := range b.slots {
		f := b.slots[i].typed
		if f == nil || !layoutClasses[f.laneResult.class].integer {
			return nil
		}
	}
	w := &hostFoldWindow{roots: make([]*typedExpr, len(b.outputs))}
	if len(keys) != 0 {
		c := keys[0]
		class, ok := typedValueLayout(&types[c])
		if !ok {
			return nil
		}
		key := w.input(c, class)
		w.batch.columns[key.slot].host = types[c].Host
		w.group = &hostWindowGroups{key: key}
	}
	for i := range b.outputs {
		out := &b.outputs[i]
		if out.direct != nil {
			w.roots[i] = w.result(out.direct)
		} else {
			w.roots[i] = w.expression(out.root, types, env)
		}
		if w.roots[i] == nil {
			return nil
		}
	}
	return w
}

func (w *hostFoldWindow) result(s *hostBatchSlot) *typedExpr {
	x := w.add(s.typed.laneResult.class)
	if x != nil {
		w.calls = append(w.calls, x.slot)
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
	if x.right != nil {
		e.right = w.expression(x.right, types, env)
		if e.right == nil {
			return nil
		}
		w.bindFixedInteger(e, layout.class)
	}
	return e
}

func (s *hostBatchSlot) expandIntegers(c *batchColumn) {
	clear(c.nulls[:])
	if s.answered == len(s.member) {
		copy(c.i16, s.lanes.out.Int16)
		copy(c.i32, s.lanes.out.Int32)
		copy(c.i64, s.lanes.out.Int64)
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
		}
	}
}

func (g *hostWindowGroups) find(key *batchColumn, i int) ([]*acc, bool, error) {
	groups := *g.groups
	slot := typedBatchRows
	if !key.missing(i) {
		x := key.integer(i)
		slot = int(uint64(x) & (typedBatchRows - 1))
		if id := g.cache[slot] - 1; id >= 0 && groups[id].key.num == x {
			return groups[id].accs, false, nil
		}
	} else if id := g.cache[slot] - 1; id >= 0 {
		return groups[id].accs, false, nil
	}
	id, err := g.lookup(key.value(i))
	if err != nil {
		return nil, false, err
	}
	g.cache[slot] = id + 1
	return (*g.groups)[id].accs, id == len(groups), nil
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
	for i, dst := range w.calls {
		b.slots[i].expandIntegers(&w.batch.columns[dst])
	}
	for _, root := range w.roots {
		if root.eval(&w.batch, &w.batch.selected) == nil {
			return 0, 0, nil
		}
	}
	if err := m.Poll(); err != nil {
		return 0, 0, err
	}
	g := w.group
	for i := range rows {
		if f := b.filter; f != nil {
			run.filter += f.charges[i]
			if !f.selectedAt(first + i) {
				continue
			}
		}
		kept++
		accs := whole
		resident := true
		if g != nil {
			var added bool
			accs, added, err = g.find(&w.batch.columns[g.key.slot], i)
			if err != nil {
				return i + 1, kept, err
			}
			if added && g.resize != nil {
				resident = g.resize(0)
			}
		}
		for j, root := range w.roots {
			run.fold += b.outputs[j].units
			c := &w.batch.columns[root.slot]
			if c.missing(i) {
				continue
			}
			a := accs[j]
			x := c.integer(i)
			switch a.plan {
			case planCount:
				a.count++
			case planSumInt:
				if err := a.addInt(x); err != nil {
					return i + 1, kept, err
				}
			case planSumDecimal, planAvg:
				work, before := a.sumDec.addInteger(x)
				a.markDecimal()
				run.fold += costs.DecimalWork * work
				// The integer transition already computed the old size.
				// Preserve the exact growth and shrink order within a row.
				if g != nil && g.resize != nil {
					if delta := integerSumGroups(a.sumDec.mag) - before; delta != 0 {
						resident = g.resize(memoryDecimalGroup * delta)
					}
				}
			case planMin, planMax:
				if !a.hasCur || a.plan == planMin && x < a.cur.num || a.plan == planMax && x > a.cur.num {
					a.cur, a.hasCur = c.value(i), true
				}
			}
		}
		if !resident {
			return i + 1, kept, nil
		}
	}
	return rows, kept, nil
}
