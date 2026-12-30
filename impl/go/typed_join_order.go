package jed

import (
	"cmp"
	"slices"
)

// Match ordinals stay in probe/bucket order until all spill decisions
// and residual checks are complete. The pair itself is in FROM order.
type joinPositions struct {
	inputs    [2]*typedRelation
	driver    int
	pairs     [][2]int
	aggregate *typedReader
	order     []int
	project   []*rExpr // direct column projections can return the final row

	remaining, fixed, keyWidth int64
	keyBytes                   int64
	payload                    []int // variable columns
	keys                       []int
}

func newJoinPositions(inputs []*rowSpool, driver int, types []colType, order []orderSlot, budget int) *joinPositions {
	r := &joinPositions{
		inputs:    [2]*typedRelation{inputs[0].native.source, inputs[1].native.source},
		driver:    driver,
		remaining: int64(budget),
		fixed:     memoryRow + int64(len(types))*memoryValue,
		keyWidth:  int64(len(order)) * memoryValue,
	}
	for j, t := range types {
		if t.DecSlot != 0 || t.Scalar.IsText() || retainedBinary(&t) {
			r.payload = append(r.payload, j)
		}
	}
	for _, k := range order {
		t := &types[k.idx]
		if t.DecSlot != 0 || t.Scalar.isClass(layoutVarbytes) {
			r.keys = append(r.keys, k.idx)
		}
	}
	return r
}

// A direct integer reduction can omit the columns used solely by ON.
// Other reductions keep the complete row for their later passes.
func (r *typedReader) aggregatePositions(types []colType) bool {
	if len(r.plan.groupKeys) != 0 || r.plan.postJoinFilter() != nil || r.countKey != nil {
		return false
	}
	for _, in := range r.inputs {
		if !types[in.column].Scalar.IsInteger() {
			return false
		}
	}
	return true
}

// Once both logical spools fit, the ungrouped reduction only reads its
// bound input columns. Preserve the full charge and every match ordinal,
// but never copy the join keys or unused payloads into the result blocks.
func (s *rowSpool) gatherAggregate(m *costMeter) error {
	pairs := s.pairs
	r := pairs.aggregate
	r.count = len(pairs.pairs)
	r.retained = int64(s.budget) - pairs.remaining
	r.source.n = r.count
	for rest := pairs.pairs; len(rest) > 0; {
		if err := m.Poll(); err != nil {
			return err
		}
		n := min(typedBatchRows, len(rest))
		b := typedBlock{rows: n, columns: make([]batchColumn, len(r.source.types))}
		// The ordinary fold may read a row after a group-state spill.
		// Absent slots must still be well-formed NULLs on that path.
		for j := range b.columns {
			for i := range b.columns[j].nulls {
				b.columns[j].nulls[i] = 0xff
			}
		}
		for _, in := range r.inputs {
			j := in.column
			col := &b.columns[j]
			col.init(r.batch.columns[in.expr.slot].class)
			col.host = r.source.types[j].Host
			clear(col.nulls[:])
			for i, pair := range rest[:n] {
				src, pos := pairs.slot(pair, j)
				if src == nil {
					col.put(i, NullValue())
				} else {
					col.copySlot(i, src, pos)
				}
			}
		}
		r.source.blocks = append(r.source.blocks, b)
		rest = rest[n:]
	}
	s.pairs, s.native = nil, r
	s.count, s.bytes = int64(r.count), int(r.retained)
	return nil
}

func (r *joinPositions) slot(pair [2]int, j int) (*batchColumn, int) {
	width := len(r.inputs[0].types)
	if j < width {
		return r.inputs[0].slot(pair[0], j)
	}
	if pair[1] < 0 {
		return nil, 0 // LEFT JOIN padding
	}
	return r.inputs[1].slot(pair[1], j-width)
}

func (r *joinPositions) value(pair [2]int, j int) Value {
	c, i := r.slot(pair, j)
	if c == nil {
		return NullValue()
	}
	return c.value(i)
}

func (r *joinPositions) row(pair [2]int) storedRow {
	left, right := r.inputs[0], r.inputs[1]
	row := make(storedRow, len(left.types)+len(right.types))
	left.readInto(pair[0], row)
	if pair[1] >= 0 {
		right.readInto(pair[1], row[len(left.types):])
	} else {
		for j := range right.types {
			row[len(left.types)+j] = NullValue()
		}
	}
	return row
}

func (r *joinPositions) size(pair [2]int) (row, decorated int64) {
	row = r.fixed
	for _, j := range r.payload {
		if c, i := r.slot(pair, j); c != nil {
			row += c.payloadBytes(i)
		}
	}
	decorated = row + r.keyWidth
	for _, j := range r.keys {
		if c, i := r.slot(pair, j); c != nil {
			decorated += c.payloadBytes(i)
		}
	}
	return row, decorated
}

// Budget the widest phase, including sort keys for ordered joins. On overflow
// restore the ordinary joined spool, whose own (smaller) admission size
// determines the exact row that spills. No predicate is run twice.
func (s *rowSpool) pushPair(probe, build int) error {
	r := s.pairs
	var pair [2]int
	pair[r.driver], pair[1-r.driver] = probe, build
	row, decorated := r.fixed, r.fixed+r.keyWidth
	if len(r.payload) != 0 {
		row, decorated = r.size(pair)
	}
	r.remaining -= decorated
	if r.remaining >= 0 && (!s.charge.active() || s.charge.tryReserveDirect(row)) {
		r.keyBytes += decorated - row - r.keyWidth
		r.pairs = append(r.pairs, pair)
		return nil
	}
	if err := s.expandPairs(); err != nil {
		return err
	}
	return s.push(r.row(pair))
}

func (s *rowSpool) expandPairs() error {
	r := s.pairs
	s.pairs = nil
	s.release()
	for _, old := range r.pairs {
		if err := s.push(r.row(old)); err != nil {
			return err
		}
	}
	return nil
}

// The full decorated run and its sorted copy dominate every overlap.
// Decide before WHERE so even a failing predicate runs exactly once.
func (s *rowSpool) pairsFit(f *rExpr, m *costMeter) bool {
	if !m.queryMemoryActive() {
		return true
	}
	free := m.query.limit - *m.query.used + s.charge.held
	return int64(s.budget)-s.pairs.remaining <= free/2 && !observesGroupAccount(f)
}

func (r *joinPositions) compare(order []orderSlot) func(int, int) int {
	return func(i, j int) int {
		for _, k := range order {
			a, x := r.slot(r.pairs[i], k.idx)
			b, y := r.slot(r.pairs[j], k.idx)
			if c := compareOrderCells(a, x, b, y, k); c != 0 {
				return c
			}
		}
		return cmp.Compare(i, j)
	}
}

func (r *joinPositions) filter(f *rExpr, env *evalEnv, m *costMeter, filtered *stateCharge) error {
	// Finish ON before WHERE. Compact survivors in place without changing
	// the relative order of equal keys. Only read the predicate's inputs.
	if f == nil && m.cancel == nil {
		return nil
	}
	var scratch *typedRowScratch
	if f != nil {
		scratch = filterScratch(f, len(r.inputs[0].types)+len(r.inputs[1].types))
	}
	kept := r.pairs[:0]
	for _, pair := range r.pairs {
		if err := m.PollStep(); err != nil {
			return err
		}
		if f != nil {
			for _, j := range scratch.inputs {
				scratch.row[j] = r.value(pair, j)
			}
			ok, err := f.evalFilter(scratch.row, env, m)
			if err != nil {
				return err
			}
			if filtered.active() || !ok && len(r.keys) > 0 {
				row, decorated := r.size(pair)
				if ok {
					if err := filtered.reserveDirect(row); err != nil {
						return err
					}
				} else {
					r.remaining += decorated
					r.keyBytes -= decorated - row - r.keyWidth
				}
			}
			if !ok {
				continue
			}
		}
		kept = append(kept, pair)
	}
	r.pairs = kept
	return nil
}

// Direct sort keys were measured as the matches arrived. If their
// aggregate charge could reach a ceiling, walk in source and key order.
// The sorter admits each decorated row only after all its keys pass.
func (r *joinPositions) chargeOrder(m *costMeter, sorted *stateCharge) error {
	units := r.keyBytes * costs.SortKey
	if units == 0 {
		return nil
	}
	if !m.pendingTrips(units) {
		m.Charge(units)
		return nil
	}
	for _, pair := range r.pairs {
		for _, j := range r.keys {
			if c, i := r.slot(pair, j); c != nil {
				if err := m.chargeKey(costs.SortKey * c.payloadBytes(i)); err != nil {
					return err
				}
			}
		}
		if sorted.active() {
			_, decorated := r.size(pair)
			if err := sorted.reserveDirect(decorated); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *rowSpool) orderedPairs(p *selectPlan, env *evalEnv, m *costMeter) (emitter, error) {
	r := s.pairs
	f := p.postJoinFilter()
	var original int64
	if s.charge.active() {
		original = s.charge.held
	}
	if err := r.filter(f, env, m, s.charge); err != nil {
		return emitter{}, err
	}
	if f != nil {
		env.exec.explainActual.output("Filter", int64(len(r.pairs)))
	}
	if f != nil && selectActualRootNode(p) != "Filter" {
		env.exec.explainActual.recordParent("Filter", m.Accrued)
	}
	if m.queryMemoryActive() {
		// The filtered copy coexists with the original. Without a
		// predicate the two have exactly the same measure.
		if f == nil {
			if err := s.charge.reserveDirect(s.charge.held); err != nil {
				return emitter{}, err
			}
		}
		s.charge.release(original)
	}
	// Match blockingOrder's decoration pass before charging the keys.
	if m.cancel != nil {
		for range r.pairs {
			if err := m.PollStep(); err != nil {
				return emitter{}, err
			}
		}
	}
	chargeOrderInput(m, p, int64(len(r.pairs)))
	if err := r.chargeOrder(m, s.charge); err != nil {
		return emitter{}, err
	}
	if s.charge.active() {
		// The full sorted copy dominates the overlap with the filtered rows.
		s.release()
		sorted := int64(s.budget) - r.remaining
		if err := s.charge.reserveDirect(2 * sorted); err != nil {
			return emitter{}, err
		}
		s.charge.release(sorted)
	}
	if len(p.order) > 0 && selectActualRootNode(p) != "Sort" {
		env.exec.explainActual.recordParent("Sort", m.Accrued)
	}
	count := len(r.pairs)
	keep := count
	if p.phys.topK != nil {
		keep = int(min(int64(count), *p.phys.topK))
	}
	h := positionHeap{items: make([]int, 0, keep), compare: r.compare(p.order)}
	for pos := range r.pairs {
		h.offer(pos, count)
	}
	slices.SortFunc(h.items, h.compare)
	start, end := p.windowBounds(int64(len(h.items)))
	r.order = h.items[start:end]
	if projectsOnlyColumns(p) {
		r.project = p.projections
	}
	env.exec.laneTools().typed.ordered++
	charge := s.charge
	s.charge = nil // the cursor owns the complete sorted spool
	return emitter{mode: emitSorted, sorted: &sortedRows{stream: r, charge: charge}, identity: r.project != nil, end: end - start}, nil
}

func (r *joinPositions) next() (storedRow, bool, error) {
	if len(r.order) == 0 {
		return nil, false, nil
	}
	pair := r.pairs[r.order[0]]
	r.order = r.order[1:]
	if r.project == nil {
		return r.row(pair), true, nil
	}
	row := make(storedRow, len(r.project))
	for j, e := range r.project {
		row[j] = r.value(pair, e.index)
	}
	return row, true, nil
}

func (r *joinPositions) close() { *r = joinPositions{} }
