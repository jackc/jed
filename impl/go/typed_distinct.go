package jed

import (
	"math/bits"
	"slices"
)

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

// A single COUNT can consume the reader's selection in place. Mixed
// aggregates need the original selection for the other accumulators.
func directCountDistinct(p *selectPlan) bool {
	if !p.isAgg || len(p.aggSpecs) != 1 || len(p.rels) != 1 || p.rels[0].lateral ||
		len(p.groupKeys) != 0 || len(p.groupSets) != 1 || len(p.groupingSpecs) != 0 ||
		p.distinct || p.distinctOn != 0 || p.hasWindow || len(p.order) != 0 {
		return false
	}
	s := &p.aggSpecs[0]
	return s.distinct && s.plan == planCount && s.filter == nil && s.order == nil &&
		s.operand != nil && s.operand.kind == reColumn && s.operand.kreg == nil && s.operand.collation == nil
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
	if memoryEntry > memoryRow {
		return false
	}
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

// Probe with a borrowed span or tuple scratch. Only the first occurrence
// needs an owned string. The full bytes distinguish even hash collisions.
func insertDistinctBytes(seen map[string]struct{}, key []byte) bool {
	if _, exists := seen[string(key)]; exists {
		return false
	}
	seen[string(key)] = struct{}{}
	return true
}

// Only admitted resident readers reach this point. No query or cost
// ceiling is active. The caller bounded the set if spill is possible.
// Preserve the first source position, never the normalized lookup key.
func (r *typedReader) deduplicate(m *costMeter) error {
	keys := r.plan.projections
	// COUNT excludes NULL altogether. Mark it seen before the first
	// probe so the same bitmap pass drops even its first occurrence.
	nullSeen := r.countKey != nil
	if r.countKey != nil {
		keys = []*rExpr{r.countKey}
	}
	words := make(map[uint64]struct{})
	spans := make(map[string]struct{})
	var tuple tupleKey
	if len(keys) > 1 {
		tuple.parts = make([]tuplePart, len(keys))
	}
	for k, sel := range r.selected {
		if sel == [4]uint64{} {
			continue
		}
		if r.countKey != nil {
			// Charge the input before removing NULLs and duplicates.
			m.Charge(int64(selectedCount(&sel)) * costs.AggregateAccumulate)
		}
		block := &r.source.blocks[k]
		first := &block.columns[keys[0].index]
		var fixed [typedBatchRows]uint64
		if len(keys) > 1 {
			for j, e := range keys {
				tuple.parts[j].loadColumn(&block.columns[e.index], block.rows)
			}
		} else if first.class != layoutVarbytes {
			first.groupWords(block.rows, &fixed)
		}
		for j, w := range sel {
			for live := bits.Reverse64(w); live != 0; live &= live - 1 {
				if err := m.PollStep(); err != nil {
					return err
				}
				i := j*64 + bits.TrailingZeros64(live)
				var inserted bool
				switch {
				case len(keys) > 1:
					size := tuple.encodeBatch(i)
					m.Charge(size * costs.HashKey)
					inserted = insertDistinctBytes(spans, tuple.scratch)
				case first.missing(i):
					inserted = !nullSeen
					nullSeen = true
				case first.class == layoutVarbytes:
					key := first.text[i]
					m.Charge(int64(len(key)) * costs.HashKey)
					inserted = insertDistinctBytes(spans, key)
				default:
					// A word assignment needs only one map probe, even on a miss.
					before := len(words)
					words[fixed[i]] = struct{}{}
					inserted = len(words) != before
				}
				if !inserted {
					r.selected[k][j] &^= uint64(1) << (63 - i%64)
					r.count--
				}
			}
		}
	}
	return nil
}
