package jed

import (
	"errors"
	"hash/maphash"
	"math"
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

// The eager lane admits each key before its row. The blocking lane
// can discard the attempt up to the first spill. No expression observes
// its account between insertions, so publish its peak at the end of the pass.
type distinctMemory struct {
	keyBase, rowBase int64
	keys, rows       int64
	work, free       int64
}

var errDistinctSpill = errors.New("distinct needs the spill executor")

func (d *distinctMemory) admit(m *costMeter, payload int64) error {
	key := d.keyBase + payload
	d.keys += key
	if d.work == 0 {
		if err := m.reserveQuery(key); err != nil {
			return err
		}
	}
	if d.rowBase != 0 {
		row := d.rowBase + payload
		d.rows += row
		if d.work == 0 {
			return m.reserveQuery(row)
		}
	}
	if d.work != 0 && (d.keys > d.work || d.rows > d.work || d.keys+d.rows > d.free) {
		return errDistinctSpill
	}
	return nil
}

func (r *typedReader) distinctPass(m *costMeter, bounded bool) (distinctMemory, error) {
	var d distinctMemory
	if !bounded && !m.queryMemoryActive() {
		return d, r.deduplicate(m, nil)
	}
	if r.countKey != nil {
		d.keyBase = memoryEntry + memoryValue
		if bounded {
			d.keyBase += 2 * memoryValue // group ordinal and aggregate index
		}
	} else {
		width := int64(len(r.plan.projections)) * memoryValue
		d.keyBase, d.rowBase = memoryEntry+width, memoryRow+width
	}
	if !bounded {
		err := r.deduplicate(m, &d)
		return d, err
	}
	mark := m.mark()
	d.work = int64(r.env.exec.session.workMem)
	d.free = math.MaxInt64
	if m.queryMemoryActive() {
		d.free = m.query.limit - mark.queryUsed
	}
	count, selected := r.count, r.selected
	r.selected = slices.Clone(selected)
	err := r.deduplicate(m, &d)
	if err == errDistinctSpill {
		r.count, r.selected = count, selected
		m.rewind(mark)
		r.env.exec.laneTools().typed.declinedBudget++
	} else if err != nil {
		// The prefix only grows and every insertion fit. Publish its
		// peak even when a cost guard stops us before the next probe.
		if e := m.reserveQuery(d.keys + d.rows); e != nil {
			return d, e
		}
		m.releaseQuery(d.keys + d.rows)
	}
	return d, err
}

func (r *typedReader) distinct(m *costMeter, bounded bool) (emitter, error) {
	d, err := r.distinctPass(m, bounded)
	if err != nil {
		return emitter{}, err
	}
	if m.queryMemoryActive() {
		if bounded {
			// ENTRY and ROW cost the same. The input plus these two
			// copies also covers the sorter and output spool overlap.
			if err := m.reserveQuery(d.keys + d.rows); err != nil {
				return emitter{}, err
			}
		} else {
			m.releaseQuery(r.retained)
		}
		m.releaseQuery(d.keys)
		r.retained = d.rows
	}
	r.env.exec.explainActual.output("Distinct", int64(r.count))
	if selectActualRootNode(r.plan) != "Distinct" {
		r.env.exec.explainActual.recordParent("Distinct", m.Accrued)
	}
	r.env.exec.laneTools().typed.distinct++
	var em emitter
	if len(r.plan.order) == 0 {
		em = r.project()
	} else {
		if bounded && m.cancel != nil {
			// Match blockingDistinctOrder's poll per surviving tuple.
			for range r.count {
				if err := m.PollStep(); err != nil {
					return emitter{}, err
				}
			}
		}
		em, err = r.ordered(m)
	}
	// Eager DISTINCT transfers the projected rows. A blocking spool
	// retains its charge while the consumer collects a separate result.
	em.identity = !bounded && m.queryMemoryActive()
	return em, err
}

func (r *typedReader) foldDistinct(a *acc, seen *stateMap, m *costMeter) error {
	d, err := r.distinctPass(m, seen != nil)
	if err != nil {
		return err
	}
	if m.queryMemoryActive() {
		if seen != nil {
			if err := seen.charge.reserveDirect(d.keys); err != nil {
				return err
			}
			seen.bytes += d.keys
		} else {
			// The sole eager group finalizes immediately after COUNT.
			m.releaseQuery(d.keys)
		}
	}
	a.count = int64(r.count)
	r.env.exec.laneTools().typed.countDistinct++
	return nil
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

// Preserve the first source position, never the normalized lookup key.
func (r *typedReader) deduplicate(m *costMeter, mem *distinctMemory) error {
	keys := r.plan.projections
	// COUNT excludes NULL altogether. Mark it seen before the first
	// probe so the same bitmap pass drops even its first occurrence.
	nullSeen := r.countKey != nil
	if r.countKey != nil {
		keys = []*rExpr{r.countKey}
	}
	// The first projection or fold checks the cost left by the scan.
	if r.count > 0 {
		if err := m.Guard(); err != nil {
			return err
		}
	}
	words := make(map[uint64]struct{})
	decimals := make(map[u128]struct{})
	spans := make(map[string]struct{})
	var long *textGroups
	var longCount int
	var tuple tupleKey
	if len(keys) > 1 {
		tuple.parts = make([]tuplePart, len(keys))
	}
	for k, sel := range r.selected {
		if sel == [4]uint64{} {
			continue
		}
		block := &r.source.blocks[k]
		first := &block.columns[keys[0].index]
		// Batch fixed charges unless an intervening payload, admission
		// or cancellation can stop COUNT before the end of this block.
		chargeEach := false
		if r.countKey != nil {
			units := int64(selectedCount(&sel)) * costs.AggregateAccumulate
			chargeEach = m.cancel != nil || mem != nil && mem.work == 0 ||
				!m.canBatchCosts() && (first.class == layoutVarbytes || first.class == layoutDecimal || m.pendingTrips(units))
			if !chargeEach {
				m.Charge(units)
			}
		}
		var fixed [typedBatchRows]uint64
		if len(keys) > 1 {
			for j, e := range keys {
				tuple.parts[j].loadColumn(&block.columns[e.index], block.rows)
			}
		} else if first.class != layoutVarbytes && first.class != layoutDecimal {
			first.groupWords(block.rows, &fixed)
		}
		for j, w := range sel {
			for live := bits.Reverse64(w); live != 0; live &= live - 1 {
				if err := m.PollStep(); err != nil {
					return err
				}
				i := j*64 + bits.TrailingZeros64(live)
				if chargeEach {
					m.Charge(costs.AggregateAccumulate)
					if err := m.Guard(); err != nil {
						return err
					}
				}
				var payload int64
				var inserted bool
				switch {
				case len(keys) > 1:
					payload = tuple.encodeBatch(i)
					if err := m.chargeKey(costs.HashKey * tuple.hashUnits); err != nil {
						return err
					}
					inserted = insertDistinctBytes(spans, tuple.scratch)
				case first.missing(i):
					inserted = !nullSeen
					nullSeen = true
				case first.class == layoutVarbytes:
					key := first.textAt(i)
					payload = int64(len(key))
					if err := m.chargeKey(hashWork(payload) * costs.HashKey); err != nil {
						return err
					}
					// Small maps can compare a repeated string without hashing.
					// Borrow only bodies above the typed column's buffer cutoff.
					if len(key) <= maxBufferedText {
						inserted = insertDistinctBytes(spans, key)
					} else {
						// The source blocks outlive this set. Keep their immutable
						// spans and cache the full hash across table growth.
						if long == nil {
							long = newTextGroups()
						}
						inserted = long.probe(key, maphash.Bytes(long.seed, key), longCount) == longCount
						if inserted {
							long.appendKey(longCount, key)
							longCount++
						}
					}
				case first.class == layoutDecimal:
					payload = first.decimalBytes(i)
					if err := m.chargeKey(hashWork(payload) * costs.HashKey); err != nil {
						return err
					}
					before := len(decimals)
					decimals[first.words(i)] = struct{}{}
					inserted = len(decimals) != before
				default:
					// A word assignment needs only one map probe, even on a miss.
					before := len(words)
					words[fixed[i]] = struct{}{}
					inserted = len(words) != before
				}
				if !inserted {
					r.selected[k][j] &^= uint64(1) << (63 - i%64)
					r.count--
				} else if mem != nil {
					if err := mem.admit(m, payload); err != nil {
						return err
					}
				}
				if inserted {
					m.Charge(costs.StateEntry)
				}
			}
		}
	}
	return nil
}
