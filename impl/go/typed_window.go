package jed

import (
	"math/bits"
	"slices"
)

// Only a single owned input. The primary-key prefix shortcut runs first,
// and bounded DISTINCT, joins and grouped windows keep their spool owners.
func directRowNumber(p *selectPlan, m *costMeter) bool {
	if p.isAgg || p.distinct || m.queryMemoryActive() || len(p.windowKeys) != 0 ||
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
func (r *typedReader) windowPartitions(keys []int, m *costMeter) [][]int {
	var partitions [][]int
	var tuple tupleKey
	var index map[string]int
	if len(keys) == 0 {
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
					m.Charge(costs.HashKey * tuple.encodeBatch(i))
					var ok bool
					part, ok = index[string(tuple.scratch)]
					if !ok {
						part = len(partitions)
						index[string(tuple.scratch)] = part
						partitions = append(partitions, nil)
					}
				}
				partitions[part] = append(partitions[part], k*typedBatchRows+i)
			}
		}
	}
	return partitions
}

func (r *typedReader) rowNumber(m *costMeter) (emitter, error) {
	paths := &r.env.exec.laneTools().typed
	paths.rowNumber++
	spec := r.plan.windowSpecs[0]
	parts := r.windowPartitions(spec.partition, m)
	// Batch payload charges only without ceilings. The same positions
	// contribute again if the final ORDER BY reuses the permutation.
	var keyCost int64
	for _, key := range spec.order {
		keyCost += costs.SortKey * r.columnPayload(key.idx)
	}
	m.Charge(keyCost)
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
