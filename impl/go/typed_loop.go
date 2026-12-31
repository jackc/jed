package jed

import "slices"

// A loop sees the same candidate windows as a hash join. Static inputs
// own packed columns. A dynamic probe reuses one block of inner slots.
type typedLoop struct {
	*typedMatches
	plan         *selectPlan
	env          *evalEnv
	base, inner  int
	onIndices    []int
	emitLeft     bool
	eager        bool
	out          *rowSpool
	index        *indexBoundPlan
	pk           *pkBoundPlan
	pointTable   *tableStore
	pointSource  leafSource
	pointFetches int
	columnPoint  bool
	slots        []int
	key          storedRow
	dst          indexColumns
	hits         typedReader

	// A streaming index chain forwards a successful candidate to its
	// child immediately. Keep the interleaved counters local to the edge.
	child                          *typedLoop
	probes, kept, scanCost, onCost int64
}

// An unused slot retains its ordinal and needs no payload reader.
// A touched slot only needs a representation here. Consumers check
// their own comparison and arithmetic requirements separately.
func bindJoinSlots(dst, src []colType, mask []bool) bool {
	if len(src) != len(dst) || len(mask) != len(dst) {
		return false
	}
	for j, used := range mask {
		if !used {
			dst[j].Scalar = scalarNone
		} else if _, ok := typedValueLayout(&src[j]); !ok {
			return false
		} else {
			dst[j] = src[j]
		}
	}
	return true
}

// Bind the logical slots once, independently of physical order.
func (db *engine) loopTypes(p *selectPlan, env *evalEnv, eager bool) []colType {
	types := make([]colType, logicalJoinRowWidth(p))
	for ri, rel := range p.rels {
		bound := p.phys.relBounds[ri]
		if rel.srf != nil || rel.lateral || bound.needsEagerScan() && (eager || bound.index == nil || bound.index.endpoint != nil) {
			return nil
		}
		var input []colType
		if rel.derived != nil || rel.cte != nil {
			if eager || p.phys.relINLBounds[ri] != nil {
				return nil
			}
			input, _, _ = db.typedSource(&rel, &env.ctes)
		} else if store := db.lkpStoreScoped(rel.db, rel.tableName); store != nil {
			input = store.colTypes
		}
		if !bindJoinSlots(types[rel.offset:rel.offset+rel.colCount], input, p.relMasks[ri]) {
			return nil
		}
	}
	return types
}

func (db *engine) bindLoopStep(p *selectPlan, env *evalEnv, types []colType, base, inner int, onIndices []int, eager bool) *typedLoop {
	matches := bindMatchPredicate(p, env, types, onIndices)
	if matches == nil {
		return nil
	}
	emitLeft, _ := blockingStepKinds(p, onIndices)
	x := &typedLoop{typedMatches: matches, plan: p, env: env, base: base, inner: inner, eager: eager, onIndices: onIndices, emitLeft: emitLeft}
	sb := p.phys.relINLBounds[inner]
	if sb != nil {
		if !x.bindSeek(sb, types) {
			return nil
		}
		r := p.rels[inner]
		if x.pk != nil {
			x.pointTable = db.lkpStoreScoped(r.db, r.tableName)
			x.pointSource = x.pointTable.leafSrc()
			x.pointFetches = x.pointTable.descentFetches()
		}
		probe := newRowSpool(db)
		if !x.dst.bind(p, inner, env, types[r.offset:r.offset+r.colCount], probe, &x.hits) {
			return nil
		}
		if eager {
			probe.spill = nil
			x.dst.eager = probe.charge
		}
	}
	return x
}

// A column-only point can read the original slots. Otherwise bind
// sibling references into a dense seek tuple without changing the
// cached bound, constants, parameters or outer references.
func (x *typedLoop) bindSeek(sb *scanBound, types []colType) bool {
	source := func(e *rExpr) *rExpr {
		if e.kind != reColumn {
			return e
		}
		n := len(x.slots)
		x.slots = append(x.slots, e.index-x.base)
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
		if x.bindColumnPoint(sb.pk, types) {
			return true
		}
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
		if slot < 0 || slot+x.base >= len(x.touched) || !x.touched[slot+x.base] {
			return false
		}
	}
	x.key = make(storedRow, len(x.slots))
	return true
}

// Each component must come from one sibling slot with the ordinary
// class key. Keep the general encoder for duplicate constraints,
// conversions, collations, and keys with their own comparison rules.
func (x *typedLoop) bindColumnPoint(pk *pkBoundPlan, types []colType) bool {
	for i := range pk.eqCols {
		e := &pk.eqCols[i]
		if len(e.srcs) != 1 || e.srcs[0].kind != reColumn || len(e.ranges) != 0 || e.coll != nil {
			return false
		}
		j := e.srcs[0].index
		if j < x.base || j >= len(types) || !x.touched[j] {
			return false
		}
		src := &types[j]
		integer := e.colType.IsInteger() && leafIntegerLayout(src)
		span := (e.colType.IsText() || e.colType.isVarbytesCarrier()) && e.host == nil &&
			src.Scalar.isClass(layoutVarbytes) && leafSpanKey(src)
		if !integer && !span {
			return false
		}
	}
	x.pk, x.columnPoint = pk, true
	buf := &x.dst.gather.seek
	buf.prefix = buf.word[:0]
	return true
}

// A nil key is a proven miss. Every present component, including
// empty text, has a nonempty encoding.
func (x *typedLoop) pointKey(left *typedBlock, at int) []byte {
	buf := &x.dst.gather.seek
	if !x.columnPoint {
		env := x.env
		key, _, _, empty := env.exec.buildPKEqualityPrefix(x.pk, env.params, env.outer, x.key, buf)
		if empty {
			return nil
		}
		return key
	}
	key := buf.prefix[:0]
	for i := range x.pk.eqCols {
		e := &x.pk.eqCols[i]
		c := &left.columns[e.srcs[0].index-x.base]
		if c.missing(at) {
			return nil
		}
		if c.class == layoutVarbytes {
			key = appendTerminated(key, c.textAt(at))
			continue
		}
		v := c.integer(at)
		if !e.colType.InRange(v) {
			return nil
		}
		n, w := len(key), e.colType.WidthBytes()
		key = slices.Grow(key, w)[:n+w]
		putIntKey(key[n:], v)
	}
	buf.prefix = key
	return key
}

// Point probes charge the scan before admitting the sole hit to the
// match window. A spill materializes only that fallback row.
func (x *typedLoop) point(left *typedBlock, at int, m *costMeter) error {
	db := x.env.exec
	store := x.pointTable
	key := x.pointKey(left, at)
	if key == nil {
		return m.Guard()
	}
	node, slot, pages, err := x.dst.gather.window.point(&store.rows, x.pointSource, key)
	if err != nil {
		return err
	}
	mask := x.plan.relMasks[x.inner]
	var slabs int
	if slot >= 0 && len(x.dst.payload) != 0 {
		external, compressed := node.recordScanUnits(slot, store.colTypes, store.cap, mask)
		pages += external
		slabs = compressed
	}
	m.Charge(int64(x.pointFetches)*costs.IndexFetch + int64(slabs)*costs.ValueDecompress)
	if err := m.Guard(); err != nil {
		return err
	}
	m.Charge(int64(pages) * costs.PageRead)
	if slot < 0 {
		return nil
	}
	m.Charge(costs.StorageRowRead)
	dst := &x.dst
	extra, err := dst.stagePayload(node, slot)
	if err != nil {
		return err
	}
	if dst.filter != nil {
		keep, err := dst.testHit(node, slot, nil, nil, m)
		if err != nil {
			return err
		}
		if !keep {
			db.paths.add("scan/column", 1, 0, -1)
			db.explainActual.rejected(x.inner, 1)
			return nil
		}
	}
	size := dst.width + extra
	if err := dst.spool.charge.reserve(m, size); err != nil {
		return err
	}
	if err := m.Guard(); err != nil {
		return err
	}
	// The only hit already has a reservation. Carry it through the
	// match when the spool would retain it, including child probes.
	s := dst.spool
	bounded := s.spill != nil && s.budget > 0
	if !x.eager && !bounded {
		s.release()
	}
	if bounded && size > int64(s.budget) {
		s.release()
		s.native = nil
		row := make(storedRow, len(mask))
		if err := node.fetchedRow(slot, mask, row, dst.payload); err != nil {
			return err
		}
		db.paths.add("scan/row", 1, 1, -1)
		return s.push(row)
	}
	s.count = 1
	// Point edges place their only candidate directly in the shared
	// match window. No block list or reader cursor is needed.
	cols := dst.first
	for j, want := range mask {
		if want {
			cols[j].nulls[0] = 0
		}
	}
	dst.storePayload(cols, 0)
	if err := node.gatherFixed(slot, key, mask, cols, 0); err != nil {
		return err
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
	var err error
	if x.pk != nil {
		err = x.point(left, at, m)
	} else {
		err = x.rangeHits(m)
	}
	// A nonmatching outer value can be far larger than a stored key.
	// Do not retain its encoding through the rest of the execution.
	buf := &x.dst.gather.seek
	if cap(buf.prefix) > maxPageSize {
		buf.prefix = nil
	}
	if cap(buf.upper) > maxPageSize {
		buf.upper = nil
	}
	if err == nil {
		db.explainActual.scan(x.inner, s.count, s.count)
	}
	return err
}

func (x *typedLoop) rangeHits(m *costMeter) error {
	x.hits.count, x.hits.retained = 0, 0
	for _, p := range x.dst.payload {
		if text := x.dst.first[p.column].text; text != nil {
			clear(text[:min(x.hits.source.n, typedBatchRows)])
		}
	}
	clear(x.hits.source.blocks)
	x.hits.source.n, x.hits.source.blocks = 0, x.hits.source.blocks[:0]
	return x.env.exec.gatherIndex(x.plan, x.inner, x.index, x.key, x.env, m, nil, x.dst.spool.push, &x.dst)
}

// Each driver position is repeated over one bounded run of right slots.
// Populate only the columns read by ON or by the downstream consumer.
func (x *typedLoop) fillLeft(b *typedBlock, at, rows int, onOnly bool) {
	x.input.rows = rows
	// A full-width prefix has placeholders for this edge. Its hit
	// columns may already be in the window, including their NULLs.
	r := &x.plan.rels[x.inner]
	end := r.offset + r.colCount
	// In a depth-first index chain the parent already placed the
	// prefix at slot zero. Only the terminal edge can widen it.
	if len(b.columns) > 0 && &b.columns[0] == &x.input.columns[0] {
		if rows > 1 {
			for j := range b.columns {
				if x.touched[j] && (j < r.offset || j >= end) {
					c := &b.columns[j]
					c.nulls[0] &= 0x80
					clear(c.nulls[1:])
					for i := 1; i < rows; i++ {
						c.copySlot(i, c, 0)
					}
				}
			}
		}
		return
	}
	for j := range b.columns {
		dst := x.base + j
		if x.touched[dst] && (!onOnly || x.onInputs[dst]) && (dst < r.offset || dst >= end) {
			c := &x.input.columns[dst]
			clear(c.nulls[:])
			for i := range rows {
				c.copySlot(i, &b.columns[j], at)
			}
		}
	}
}

// A static nested loop may reject a whole block. Borrow the right
// columns and broadcast only ON inputs. Complete surviving positions
// from the original left slot, including values owed to a possible spill.
func (x *typedLoop) completeLeft(left *typedBlock, at, i int) {
	r := &x.plan.rels[x.inner]
	for j := range left.columns {
		dst := x.base + j
		if x.touched[dst] && !x.onInputs[dst] && (dst < r.offset || dst >= r.offset+r.colCount) {
			col := &x.input.columns[dst]
			col.nulls[i/8] &^= 0x80 >> (i % 8)
			col.copySlot(i, &left.columns[j], at)
		}
	}
}

func (x *typedLoop) window(m *costMeter, deferred *typedBlock, at int) (bool, error) {
	before := m.Accrued
	indexed := x.dst.spool != nil
	unit := costs.NestedPair
	if indexed {
		unit = 0
	}
	n := x.input.rows
	// A preflight decline leaves every candidate in this window
	// untouched. An eager admission may fail before the next ON.
	ordered := x.windowTrips(m, unit)
	if x.eager && m.queryMemoryActive() {
		size := int64(n) * x.out.native.source.rowBytes()
		for _, j := range x.payload {
			size += x.input.columns[j].selectedPayload(n, nil)
		}
		ordered = ordered || m.query.limit-*m.query.used < size
	}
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
			passed, err := x.plan.testJoinStep(x.onIndices, x.input.row(i), x.env, m)
			if err != nil {
				return false, err
			}
			if !passed {
				continue
			}
		} else if keep[i/64]&(uint64(1)<<(63-i%64)) == 0 {
			continue
		}
		if deferred != nil {
			x.completeLeft(deferred, at, i)
		}
		matched = true
		x.kept++
		if x.child != nil {
			x.onCost += m.Accrued - before
			if err := x.child.descend(&x.input, i, m); err != nil {
				return false, err
			}
			before = m.Accrued
			continue
		}
		if err := x.retain(x.out, i, m, x.eager); err != nil {
			return false, err
		}
	}
	x.onCost += m.Accrued - before
	return matched, nil
}

func (x *typedLoop) probe(left *typedBlock, at int, right *rowSpool, m *costMeter) error {
	rel := &x.plan.rels[x.inner]
	cols := x.input.columns[rel.offset : rel.offset+rel.colCount]
	matched := false
	if x.pk != nil && right.native != nil {
		if right.count != 0 {
			x.fillLeft(left, at, 1, false)
			var err error
			matched, err = x.window(m, nil, at)
			if err != nil {
				return err
			}
		}
	} else if right.native != nil {
		for _, b := range right.native.source.blocks {
			window := b.rows
			placed := len(cols) != 0 && &cols[0] == &b.columns[0]
			if x.child != nil {
				window = 1 // the following seek precedes the next ON
			}
			for first := 0; first < b.rows; first += window {
				var deferred *typedBlock
				if x.dst.spool == nil && !x.eager && window > 1 {
					deferred = left
				}
				x.fillLeft(left, at, window, deferred != nil)
				if x.dst.spool == nil {
					copy(cols, b.columns)
				} else if !placed {
					for j := range cols {
						if x.touched[rel.offset+j] {
							clear(cols[j].nulls[:])
							for k := range window {
								cols[j].copySlot(k, &b.columns[j], first+k)
							}
						}
					}
				}
				ok, err := x.window(m, deferred, at)
				if err != nil {
					return err
				}
				matched = matched || ok
			}
		}
	} else {
		// A dynamic probe spilled. Read the scratch run once, retaining
		// its original position and the same left-extension decision.
		x.env.exec.paths.add("fallback/join", right.count, right.count, -1)
		if err := right.each(func(row storedRow) error {
			x.fillLeft(left, at, 1, false)
			for j := range cols {
				if x.touched[rel.offset+j] {
					clear(cols[j].nulls[:])
					cols[j].put(0, row[j])
				}
			}
			ok, err := x.window(m, nil, 0)
			matched = matched || ok
			return err
		}); err != nil {
			return err
		}
	}
	if !matched && x.emitLeft {
		x.fillLeft(left, at, 1, false)
		for j := range cols {
			if x.dst.spool == nil {
				cols[j] = missingJoinColumn
			} else {
				cols[j].put(0, NullValue())
			}
		}
		return x.retain(x.out, 0, m, x.eager)
	}
	return nil
}

func (x *typedLoop) runStep(pos int, left, right *rowSpool, work []int64, m *costMeter) error {
	db, p := x.env.exec, x.plan
	if x.dst.spool != nil {
		right = x.dst.spool
		defer right.close()
	} else {
		// Inner headers can point into the input only for this step.
		// Other edges own the original shared match scratch.
		rel := &p.rels[x.inner]
		cols := x.input.columns[rel.offset : rel.offset+rel.colCount]
		original := slices.Clone(cols)
		defer func() { copy(cols, original) }()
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
	db.explainActual.joinStep(p, pos, false, x.out.count, m.Accrued, work)
	if x.eager && pos > 0 {
		m.releaseQuery(left.native.retained)
	}
	left.close()
	if !x.eager {
		right.close()
	}
	return nil
}
