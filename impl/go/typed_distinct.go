package jed

import "slices"

// The shared rule (grammar.md §11) is independent of Go batch eligibility.
// Map the source order to the first matching slot in the projected tuple.
func (p *selectPlan) projectedDistinctOrder() []orderSlot {
	if !p.distinct || p.distinctOn != 0 || p.isAgg || p.hasWindow ||
		len(p.order) == 0 || !directOrder(p) || !projectsOnlyColumns(p) {
		return nil
	}
	slots := make(map[int]int, len(p.projections))
	for i, e := range p.projections {
		if _, ok := slots[e.index]; !ok {
			slots[e.index] = i
		}
	}
	order := slices.Clone(p.order)
	for i, k := range order {
		col, ok := slots[k.idx]
		if !ok {
			return nil
		}
		order[i].idx = col
	}
	return order
}

// DISTINCT ON, grouping and ordered scans have their own consumption
// rules. A bare projection is a zero-cost read of the original key.
func directDistinct(p *selectPlan) bool {
	if !p.distinct || p.distinctOn != 0 || p.isAgg || p.hasWindow || p.phys.topK != nil ||
		len(p.rels) != 1 || p.rels[0].lateral || len(p.projections) == 0 ||
		len(p.projections) > maxTypedSlots || !projectsOnlyColumns(p) || !directOrder(p) {
		return false
	}
	for _, e := range p.projections {
		if e.kreg != nil || e.collation != nil {
			return false
		}
	}
	return true
}

// Measure logical slots, including each occurrence of a repeated text
// column. The original masked spool already accounts for the row header.
func (r *typedReader) columnBytes(j int) int64 {
	n := int64(r.count) * memoryValue
	if r.source.types[j].Scalar.IsText() {
		for i := range r.source.n {
			if r.selectedAt(i) {
				col, at := r.source.slot(i, j)
				n += int64(len(col.text[at]))
			}
		}
	}
	return n
}

func (r *typedReader) distinctFits(budget int64) bool {
	// The set, sorter and final spool now all use projected tuples.
	// Even if every key is unique the output fits unless the projection
	// repeats a column. Bound repeats before any key charge or set insert.
	var used uint64
	for _, e := range r.plan.projections {
		bit := uint64(1) << e.index
		if used&bit != 0 {
			n := int64(r.count) * memoryRow
			for _, e := range r.plan.projections {
				n += r.columnBytes(e.index)
			}
			return n <= budget
		}
		used |= bit
	}
	return true
}

func (r *typedReader) distinct(m *costMeter, bounded bool) (emitter, error) {
	if err := r.deduplicate(m); err != nil {
		return emitter{}, err
	}
	r.env.exec.laneTools().typed.distinct++
	if len(r.plan.order) == 0 {
		return r.project(), nil
	}
	if bounded && m.cancel != nil {
		// Match blockingDistinctOrder's poll per surviving tuple.
		for range r.count {
			if err := m.PollStep(); err != nil {
				return emitter{}, err
			}
		}
	}
	return r.ordered(m)
}

// The membership set owns its encoding, so a single scratch key serves
// the entire scan. Never enumerate the set to recover first occurrences.
// Clear duplicates in this reader's private selection. The ordinary sort
// can then allocate exactly one position per survivor.
func (r *typedReader) deduplicate(m *costMeter) error {
	seen := newStateMap(r.env.exec)
	defer seen.close()
	key := make(storedRow, len(r.plan.projections))
	for pos := range r.source.n {
		if !r.selectedAt(pos) {
			continue
		}
		if err := m.PollStep(); err != nil {
			return err
		}
		for j, e := range r.plan.projections {
			c, at := r.source.slot(pos, e.index)
			key[j] = c.value(at)
		}
		if err := chargeHashKeys(m, key); err != nil {
			return err
		}
		inserted, err := seen.insert(key)
		if err != nil {
			return err
		}
		if !inserted {
			i := pos % typedBatchRows
			r.selected[pos/typedBatchRows][i/64] &^= uint64(1) << (63 - i%64)
			r.count--
		}
	}
	return nil
}
