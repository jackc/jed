package jed

import (
	"math/bits"
	"slices"
)

// Only a single owned input. The primary-key prefix shortcut runs first,
// and bounded DISTINCT, joins and grouped windows keep their spool owners.
func directRowNumber(p *selectPlan) bool {
	if p.isAgg || p.distinct || len(p.windowKeys) != 0 ||
		len(p.windowSpecs) != 1 || p.windowSpecs[0].plan != planRowNumber {
		return false
	}
	for _, key := range p.windowSpecs[0].order {
		if key.collation != nil {
			return false
		}
	}
	return true
}

func rowNumberTypes(types []colType) []colType {
	return append(slices.Clip(types), colType{Scalar: scalarInt64})
}

// A CTE can have other readers. Share the input payloads and keep the
// result column private, in source order even when WHERE leaves holes.
func (src *typedRelation) withRowNumbers() *typedRelation {
	out := &typedRelation{n: src.n, types: rowNumberTypes(src.types), blocks: slices.Clone(src.blocks)}
	for k, b := range src.blocks {
		col := batchColumn{class: layoutInt64, i64: make([]int64, typedBatchRows)}
		out.blocks[k].columns = append(slices.Clip(b.columns), col)
	}
	return out
}

// The grouping tuple encoding includes NULL markers, canonical float
// words and byte-equal text. Walk partitions in first-seen order.
func (r *typedReader) windowPartitions(keys []int, charge *stateCharge, m *costMeter) ([][]int, error) {
	var partitions [][]int
	var tuple tupleKey
	var index map[string]int
	if len(keys) == 0 {
		if r.count > 0 {
			if err := charge.reserve(m, memEntryBytes(nil)); err != nil {
				return nil, err
			}
		}
		partitions = [][]int{make([]int, 0, r.count)}
	} else {
		tuple.parts = make([]tuplePart, len(keys))
		index = make(map[string]int)
	}
	for k, sel := range r.selected {
		b := &r.source.blocks[k]
		for j, key := range keys {
			tuple.parts[j].loadColumn(&b.columns[key], b.rows)
		}
		for j, w := range sel {
			for live := bits.Reverse64(w); live != 0; live &= live - 1 {
				i := j*64 + bits.TrailingZeros64(live)
				part := 0
				if index != nil {
					payload := tuple.encodeBatch(i)
					m.Charge(costs.HashKey * payload)
					var ok bool
					part, ok = index[string(tuple.scratch)]
					if !ok {
						if err := charge.reserve(m, memoryEntry+int64(len(keys))*memoryValue+payload); err != nil {
							return nil, err
						}
						part = len(partitions)
						index[string(tuple.scratch)] = part
						partitions = append(partitions, nil)
					}
				}
				partitions[part] = append(partitions[part], k*typedBatchRows+i)
			}
		}
	}
	return partitions, nil
}

func (r *typedReader) rowNumber(m *costMeter) (emitter, error) {
	paths := &r.env.exec.laneTools().typed
	paths.rowNumber++
	spec := r.plan.windowSpecs[0]
	charge := m.stateCharge()
	defer charge.releaseAll()
	parts, err := r.windowPartitions(spec.partition, charge, m)
	if err != nil {
		return emitter{}, err
	}
	// Batch payload charges only without ceilings. The same positions
	// contribute again if the final ORDER BY reuses the permutation.
	var keyCost int64
	for _, key := range spec.order {
		keyCost += costs.SortKey * r.columnPayload(key.idx)
	}
	m.Charge(keyCost)
	// WHERE and partitioning see the original input width. A second
	// reader of the CTE must never see this private result column.
	r.source = r.source.withRowNumbers()
	compare := r.source.positionCompare(spec.order)
	result := len(r.source.types) - 1
	for _, part := range parts {
		if len(spec.order) > 0 {
			r.source.sortPositions(part, spec.order, compare)
		}
		for i, pos := range part {
			if err := m.Step(); err != nil {
				return emitter{}, err
			}
			m.Charge(costs.WindowResult)
			c, j := r.source.slot(pos, result)
			c.i64[j] = int64(i) + 1
		}
	}
	// As in applyWindowStage, admit results after computing every row,
	// with the partition table still live. Replay only on rejection to
	// preserve the high-water mark at the last successful admission.
	growth := int64(r.count) * memoryValue
	if !m.query.tryReserve(growth) {
		for range r.count {
			if err := m.reserveQuery(memoryValue); err != nil {
				return emitter{}, err
			}
		}
	}
	r.retained += growth
	charge.releaseAll()
	if len(r.plan.order) == 0 {
		return r.project(), nil
	}
	if len(spec.partition) == 0 && slices.Equal(spec.order, r.plan.order) {
		paths.reusedWindowOrder++
		m.Charge(keyCost)
		return r.positionWindow(parts[0]), nil
	}
	return r.ordered(m)
}
