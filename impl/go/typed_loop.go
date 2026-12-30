package jed

import "slices"

// A loop sees the same candidate windows as a hash join. Static inputs
// own packed columns. A dynamic probe reuses one block of inner slots.
type typedLoop struct {
	*typedMatches
	plan          *selectPlan
	env           *evalEnv
	driver, inner int
	eager         bool
	out           *rowSpool
	index         *indexBoundPlan
	pk            *pkBoundPlan
	slots         []int
	key           storedRow
	dst           indexColumns
	hits          typedReader
}

func (db *engine) bindLoop(p *selectPlan, env *evalEnv, m *costMeter, out *rowSpool, project, eager bool) *typedLoop {
	if len(p.rels) != 2 || len(p.joins) != 1 || p.phys.hashJoin != nil || p.phys.joinPkOrdered ||
		!p.isAgg && !project || !typedConsumerShape(p, env, m) || db.laneTools().relationsOff ||
		!m.canBatchCosts() && db.laneTools().ceilingOff || p.whereContradiction() {
		return nil
	}
	driver, inner := physicalRelOrdinal(p, 0), physicalRelOrdinal(p, 1)
	on := p.joinOn(0)
	if p.joins[0].kind != joinInner && !(p.joins[0].kind == joinLeft && driver == 0) ||
		on == nil || !pushdownSafe(on) || logicalJoinRowWidth(p) > maxTypedSlots {
		return nil
	}
	sb := p.phys.relINLBounds[inner]
	types := make([]colType, 0, logicalJoinRowWidth(p))
	for ri, rel := range p.rels {
		if rel.derived != nil || rel.srf != nil || rel.cte != nil || rel.lateral || p.phys.relBounds[ri].needsEagerScan() {
			return nil
		}
		store := db.lkpStoreScoped(rel.db, rel.tableName)
		if store == nil || len(store.colTypes) != rel.colCount || len(p.relMasks[ri]) != rel.colCount {
			return nil
		}
		for j, used := range p.relMasks[ri] {
			t := &store.colTypes[j]
			if _, ok := typedValueLayout(t); used && !ok {
				return nil
			}
			switch {
			case !used:
				types = append(types, colType{Scalar: scalarNone})
			case leafIntegerLayout(t), leafFloatType(t), leafBool(t):
				if ri == inner && sb != nil && sb.index != nil && !leafIntegerLayout(t) {
					return nil // the covering/fetch reader writes integer slots
				}
				types = append(types, *t)
			default:
				return nil
			}
		}
	}
	reader := bindTypedReader(p, env, types)
	if reader == nil {
		return nil
	}
	matches := bindMatches(p, env, types, on)
	if matches == nil {
		return nil
	}
	x := &typedLoop{typedMatches: matches, plan: p, env: env, driver: driver, inner: inner, eager: eager, out: out}
	if sb != nil {
		if _, pushed := p.pushedFilter(inner); pushed != nil || !x.bindSeek(sb) {
			return nil
		}
		r := p.rels[inner]
		x.hits.source = &typedRelation{types: types[r.offset : r.offset+r.colCount]}
		probe := newRowSpool(db)
		x.dst = indexColumns{spool: probe, width: x.hits.source.rowBytes(), first: make([]batchColumn, r.colCount)}
		if eager {
			probe.spill = nil
			x.dst.eager = probe.charge
		}
		if !initBlockColumns(x.dst.first, x.hits.source.types, true, nil) {
			return nil
		}
	}
	out.startTyped(reader, types)
	return x
}

// Bind only sibling key references into a dense seek tuple. The cached
// bound remains immutable. Constants, parameters and outer refs keep
// their ordinary binding and the same range/equality encoders.
func (x *typedLoop) bindSeek(sb *scanBound) bool {
	source := func(e *rExpr) *rExpr {
		if e.kind != reColumn {
			return e
		}
		n := len(x.slots)
		x.slots = append(x.slots, e.index-x.plan.rels[x.driver].offset)
		bound := *e
		bound.index = n
		return &bound
	}
	sources := func(src []*rExpr) []*rExpr {
		out := slices.Clone(src)
		for i, e := range out {
			out[i] = source(e)
		}
		return out
	}
	terms := func(src []boundTerm) []boundTerm {
		out := slices.Clone(src)
		for i, t := range out {
			out[i].src = source(t.src)
		}
		return out
	}
	switch {
	case sb.index != nil && sb.index.endpoint == nil:
		idx := *sb.index
		idx.eqCols = slices.Clone(idx.eqCols)
		for i, c := range idx.eqCols {
			idx.eqCols[i].srcs = sources(c.srcs)
		}
		idx.rangeTerms = terms(idx.rangeTerms)
		x.index = &idx
	case sb.pk != nil && len(sb.pk.eqCols) == sb.pk.memberCount && len(sb.pk.rangeTerms) == 0:
		pk := *sb.pk
		pk.eqCols = slices.Clone(pk.eqCols)
		for i, c := range pk.eqCols {
			if c.colType.IsFloat() {
				return false // a failed float encoding may widen a point to a range
			}
			pk.eqCols[i].srcs = sources(c.srcs)
			pk.eqCols[i].ranges = terms(c.ranges)
		}
		x.pk = &pk
	default:
		return false
	}
	for _, slot := range x.slots {
		if uint(slot) >= uint(x.plan.rels[x.driver].colCount) || !x.plan.relMasks[x.driver][slot] {
			return false
		}
	}
	x.key = make(storedRow, len(x.slots))
	return true
}

// Point probes charge the eager scan before transferring the sole hit
// into a bounded spool. A spill materializes only that fallback row.
func (x *typedLoop) point(m *costMeter) error {
	db, env := x.env.exec, x.env
	rel := x.plan.rels[x.inner]
	store := db.lkpStoreScoped(rel.db, rel.tableName)
	key, _, empty := db.buildCompletePKPoint(x.pk, env.params, env.outer, x.key)
	if empty {
		return m.Guard()
	}
	node, slot, pages, err := store.rows.pointSlot(key, store.leafSrc())
	if err != nil {
		return err
	}
	m.Charge(int64(store.descentFetches()) * costs.IndexFetch)
	if err := m.Guard(); err != nil {
		return err
	}
	m.Charge(int64(pages) * costs.PageRead)
	if slot < 0 {
		return nil
	}
	m.Charge(costs.StorageRowRead)
	dst := &x.dst
	if err := dst.spool.charge.reserve(m, dst.width); err != nil {
		return err
	}
	if err := m.Guard(); err != nil {
		return err
	}
	if !x.eager {
		dst.spool.release()
	}
	mask := x.plan.relMasks[x.inner]
	if ok, err := dst.spool.admitTyped(dst.width); err != nil {
		return err
	} else if !ok {
		row, err := node.maskedRowAt(slot, mask)
		if err != nil {
			return err
		}
		db.paths.add("scan/row", 1, 1, -1)
		return dst.spool.push(row)
	}
	cols, at := dst.appendSlot()
	for j, used := range mask {
		if used {
			v, err := node.colAtResolved(slot, j)
			if err != nil {
				return err
			}
			cols[j].put(at, v)
		}
	}
	db.paths.add("scan/column", 1, 0, -1)
	return nil
}

func (x *typedLoop) seek(left *typedBlock, at int, m *costMeter) error {
	for j, slot := range x.slots {
		x.key[j] = left.columns[slot].value(at)
	}
	db := x.env.exec
	s := x.dst.spool
	s.native = &x.hits
	s.count, s.bytes, s.writer = 0, 0, nil
	x.hits.count, x.hits.retained = 0, 0
	clear(x.hits.source.blocks)
	x.hits.source.n, x.hits.source.blocks = 0, x.hits.source.blocks[:0]
	var err error
	if x.index != nil {
		err = db.gatherIndex(x.plan, x.inner, x.index, x.key, x.env, m, nil, s.push, &x.dst)
	} else {
		err = x.point(m)
	}
	if err == nil {
		db.explainActual.scan(x.inner, s.count, s.count)
	}
	return err
}

// Each driver position is repeated over one bounded run of right slots.
// Populate only the columns read by ON or by the downstream consumer.
func (x *typedLoop) fillLeft(b *typedBlock, at, rows int) {
	x.input.rows = rows
	for j := range b.columns {
		dst := x.plan.rels[x.driver].offset + j
		if x.touched[dst] {
			c := &x.input.columns[dst]
			clear(c.nulls[:])
			for i := range rows {
				c.copySlot(i, &b.columns[j], at)
			}
		}
	}
}

func (x *typedLoop) window(m *costMeter) (bool, error) {
	indexed := x.dst.spool != nil
	unit := costs.NestedPair
	if indexed {
		unit = 0
	}
	n := x.input.rows
	// A preflight decline leaves every candidate in this window
	// untouched. An eager admission may fail before the next ON.
	ordered := m.pendingTrips(int64(n)*(unit+x.bound)) ||
		x.eager && m.queryMemoryActive() && m.query.limit-*m.query.used < int64(n)*x.out.native.source.rowBytes()
	var keep [4]uint64
	if !ordered {
		valid, cost, ok := x.selection()
		if ok {
			if err := m.pollBatch(n); err != nil {
				return false, err
			}
			m.Charge(cost + int64(n)*unit)
			keep = valid
		} else {
			ordered = true
		}
	}
	if ordered {
		x.env.exec.paths.add("fallback/join", int64(n), int64(n), -1)
	}
	matched := false
	for i := range n {
		if ordered {
			if err := m.joinCandidate(!indexed); err != nil {
				return false, err
			}
			passed, err := x.plan.joinOn(0).evalFilter(x.input.row(i), x.env, m)
			if err != nil {
				return false, err
			}
			if !passed {
				continue
			}
		} else if keep[i/64]&(uint64(1)<<(63-i%64)) == 0 {
			continue
		}
		matched = true
		if err := x.retain(x.out, i, m, x.eager); err != nil {
			return false, err
		}
	}
	return matched, nil
}

func (x *typedLoop) probe(left *typedBlock, at int, right *rowSpool, m *costMeter) error {
	rel := x.plan.rels[x.inner]
	cols := x.input.columns[rel.offset : rel.offset+rel.colCount]
	matched := false
	if right.native != nil {
		for _, b := range right.native.source.blocks {
			x.fillLeft(left, at, b.rows)
			for j := range cols {
				if x.touched[rel.offset+j] {
					clear(cols[j].nulls[:])
					for k := range b.rows {
						cols[j].copySlot(k, &b.columns[j], k)
					}
				}
			}
			ok, err := x.window(m)
			if err != nil {
				return err
			}
			matched = matched || ok
		}
	} else {
		// A dynamic probe spilled. Read the scratch run once, retaining
		// its original position and the same left-extension decision.
		x.env.exec.paths.add("fallback/join", right.count, right.count, -1)
		if err := right.each(func(row storedRow) error {
			x.fillLeft(left, at, 1)
			for j := range cols {
				if x.touched[rel.offset+j] {
					clear(cols[j].nulls[:])
					cols[j].put(0, row[j])
				}
			}
			ok, err := x.window(m)
			matched = matched || ok
			return err
		}); err != nil {
			return err
		}
	}
	if !matched && x.plan.joins[0].kind == joinLeft {
		x.fillLeft(left, at, 1)
		for j := range cols {
			cols[j].put(0, NullValue())
		}
		return x.retain(x.out, 0, m, x.eager)
	}
	return nil
}

func (x *typedLoop) run(inputs []*rowSpool, work []int64, m *costMeter) error {
	db, p := x.env.exec, x.plan
	left, right := inputs[x.driver], inputs[x.inner]
	if x.dst.spool != nil {
		right = x.dst.spool
		defer right.close()
	}
	for k := range left.native.source.blocks {
		b := &left.native.source.blocks[k]
		if err := m.Poll(); err != nil {
			return err
		}
		for i := range b.rows {
			if x.dst.spool != nil {
				start := m.Accrued
				if err := x.seek(b, i, m); err != nil {
					return err
				}
				work[x.inner] += m.Accrued - start
			}
			if err := x.probe(b, i, right, m); err != nil {
				return err
			}
			if x.dst.spool != nil {
				right.close()
			}
		}
	}
	db.paths.join(false, x.dst.spool != nil, left.count)
	if x.out.native != nil {
		db.paths.add("join/typed", x.out.count, 0, -1)
	}
	db.explainActual.joinStep(p, 0, false, x.out.count, m.Accrued, work)
	left.close()
	right.close()
	return nil
}
