package jed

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
	// blockingOrder appends the sort keys to every surviving source
	// row, and the sorted spool keeps those same decorated rows.
	sortBytes := r.retained
	for _, k := range r.plan.order {
		sortBytes += r.columnBytes(k.idx)
		if sortBytes > budget {
			return false
		}
	}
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
	var order []int
	if len(r.plan.order) > 0 {
		if bounded {
			// blockingOrder polls during decoration, before key charging.
			for range r.count {
				if err := m.PollStep(); err != nil {
					return emitter{}, err
				}
			}
		}
		var err error
		order, err = r.orderPositions(m)
		if err != nil {
			return emitter{}, err
		}
	}
	kept, err := r.distinctPositions(m, order)
	if err != nil {
		return emitter{}, err
	}
	r.env.exec.laneTools().typed.distinct++
	return r.positionWindow(kept), nil
}

// Keep source positions in first-occurrence order. The membership set
// owns its encoding, so a single scratch key serves the entire scan.
// In the ordered case the survivors compact the order vector in place.
func (r *typedReader) distinctPositions(m *costMeter, order []int) ([]int, error) {
	seen := newStateMap(r.env.exec)
	defer seen.close()
	key := make(storedRow, len(r.plan.projections))
	kept := order[:0]
	n := r.source.n
	if order != nil {
		n = len(order)
	}
	for i := range n {
		pos := i
		if order != nil {
			pos = order[i]
		} else if !r.selectedAt(pos) {
			continue
		}
		if err := m.PollStep(); err != nil {
			return nil, err
		}
		for j, e := range r.plan.projections {
			c, at := r.source.slot(pos, e.index)
			key[j] = c.value(at)
		}
		if err := chargeHashKeys(m, key); err != nil {
			return nil, err
		}
		inserted, err := seen.insert(key)
		if err != nil {
			return nil, err
		}
		if inserted {
			kept = append(kept, pos)
		}
	}
	return kept, nil
}
