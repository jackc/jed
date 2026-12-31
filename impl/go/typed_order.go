package jed

import (
	"cmp"
	"container/heap"
	"math/bits"
	"slices"
)

func (r *typedReader) releaseRejected(m *costMeter) {
	if r.count != r.source.n {
		mask := r.plan.relMasks[0]
		if len(r.plan.rels) > 1 {
			mask = nil
		}
		kept := r.source.measure(mask, r.selected)
		m.releaseQuery(r.retained - kept)
		r.retained = kept
	}
}

// A direct DISTINCT finishes before its parent reads any rows. Filters
// and projections over a materialized CTE also have a completed input,
// even through multiple derived tables. An inline base scan might stream.
func (rel *planRel) sealedInput(ctes *cteCtx) bool {
	for !rel.lateral {
		body, native := rel.typedProducer(ctes)
		if native != nil {
			return true
		}
		if body == nil || body.sel == nil {
			return false
		}
		p := body.sel
		if directDistinct(p) || joinProjection(p) {
			return true
		}
		if p.isAgg || !pipelineBlock(p) {
			return false
		}
		rel = &p.rels[0]
	}
	return false
}

// These readers can replay a sealed input if WHERE, grouping or the
// output spool fails admission under a live account.
func meteredAggregateInput(p *selectPlan, ctes *cteCtx) bool {
	return len(p.rels) == 1 && (p.rels[0].cte != nil || p.rels[0].sealedInput(ctes) || p.aggregateRange() != nil || membershipInput(p) != nil) ||
		len(p.rels) >= 2
}

func typedConsumerShape(p *selectPlan, env *evalEnv, m *costMeter) bool {
	if p.isAgg {
		if len(p.groupKeys) == 0 {
			return len(p.order) == 0
		}
		if m.queryMemoryActive() && !meteredAggregateInput(p, &env.ctes) {
			return false
		}
		if len(p.groupSets) != 1 || len(p.groupingSpecs) != 0 {
			return false
		}
		for i, e := range p.groupExprs {
			// A separate key pass has its own cancellation checkpoints.
			t, ok := batchExpressionType(p.groupExprTypes[i])
			if !ok || m.cancel != nil || !discardSafe(e) {
				return false
			}
			if class, ok := typedValueLayout(&t); !ok || class == layoutVarbytes && !computedText(e) {
				return false
			}
		}
		gs := p.groupSets[0]
		if !slices.Equal(gs.keyCols, p.groupKeys) || len(gs.slotSrc) != len(p.groupKeys) {
			return false
		}
		for i, col := range gs.slotSrc {
			if i != col {
				return false
			}
		}
		return true
	}
	return directOrder(p)
}

func directOrder(p *selectPlan) bool {
	if len(p.orderExprs) > 0 {
		return false
	}
	for _, key := range p.order {
		if key.collation != nil {
			return false
		}
	}
	return true
}

func nativeOrderSlots(order []orderSlot, types []colType) bool {
	for _, key := range order {
		if uint(key.idx) >= uint(len(types)) || needsHostKey(&types[key.idx]) {
			return false
		}
	}
	return true
}

// The heap root is the worst retained position. The input ordinal
// breaks ties exactly as in the ordinary stable row sorter.
type positionHeap struct {
	items   []int
	compare func(int, int) int
}

func (h positionHeap) Len() int           { return len(h.items) }
func (h positionHeap) Less(i, j int) bool { return h.compare(h.items[i], h.items[j]) > 0 }
func (h positionHeap) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *positionHeap) Push(x any)        { h.items = append(h.items, x.(int)) }
func (h *positionHeap) Pop() any {
	n := len(h.items) - 1
	x := h.items[n]
	h.items = h.items[:n]
	return x
}

// The capacity is the requested prefix, clamped to the input size.
// A full sort only appends, without maintaining a heap.
func (h *positionHeap) offer(pos, count int) {
	keep := cap(h.items)
	if len(h.items) < keep {
		h.items = append(h.items, pos)
		if len(h.items) == keep && keep < count {
			heap.Init(h)
		}
	} else if keep > 0 && h.compare(pos, h.items[0]) < 0 {
		h.items[0] = pos
		heap.Fix(h, 0)
	}
}

// A nil column represents the absent side of an outer join. NULL
// placement is independent of direction for both kinds of positions.
func compareOrderCells(a *batchColumn, x int, b *batchColumn, y int, key orderSlot) int {
	an, bn := a == nil || a.missing(x), b == nil || b.missing(y)
	if an || bn {
		if an == bn {
			return 0
		}
		if an == key.nullsFirst {
			return -1
		}
		return 1
	}
	c := a.compare(x, b, y)
	if key.descending {
		return -c
	}
	return c
}

// Input position supplies the stable tie break for both query and window orders.
func (src *typedRelation) positionCompare(order []orderSlot) func(int, int) int {
	return func(i, j int) int {
		for _, key := range order {
			a, x := src.slot(i, key.idx)
			b, y := src.slot(j, key.idx)
			if c := compareOrderCells(a, x, b, y, key); c != 0 {
				return c
			}
		}
		return cmp.Compare(i, j)
	}
}

func (r *typedReader) orderPositions(m *costMeter) ([]int, error) {
	keep := r.count
	if r.plan.phys.topK != nil {
		keep = int(min(*r.plan.phys.topK, int64(keep)))
	}
	positions, err := r.source.orderPositions(r.plan.order, r.selected, r.count, keep, m)
	if err == nil {
		r.env.exec.laneTools().typed.ordered++
	}
	return positions, err
}

// For a large prefix, preserving source order lets the packed sorter
// use radix passes. The extra positions are bounded by the size of
// the prefix we would otherwise heapify. Even empty windows owe key charges.
func (src *typedRelation) orderPrefix(order []orderSlot, selected [][4]uint64, count int, start, end int64, m *costMeter) ([]int, error) {
	keep := int(end)
	if start == end {
		keep = 0
	} else if keep > count/2 {
		keep = count
	}
	return src.orderPositions(order, selected, count, keep, m)
}

func (src *typedRelation) chargedOrder(order []orderSlot) []orderSlot {
	// Only span and decimal keys can owe a payload charge. Skip the
	// per-row walk entirely for fixed-size keys and omit trailing
	// tie breakers without changing the charge order of earlier keys.
	charged := order[:0]
	for j, key := range order {
		t := &src.types[key.idx]
		if t.Scalar.isClass(layoutVarbytes) || t.Scalar.IsDecimal() {
			charged = order[:j+1]
		}
	}
	return charged
}

// An absent selection means the entire dense relation, as at a set
// operation. The heap and full sort share the same stable comparator.
func (src *typedRelation) orderPositions(order []orderSlot, selected [][4]uint64, count, keep int, m *costMeter) ([]int, error) {
	compare := src.positionCompare(order)
	charged := src.chargedOrder(order)
	if keep == 0 && len(charged) == 0 {
		return nil, nil
	}
	h := positionHeap{items: make([]int, 0, keep), compare: compare}
	for k := range src.blocks {
		var sel [4]uint64
		if selected == nil {
			selectionWords(&sel, nil, src.blocks[k].rows, false)
		} else {
			sel = selected[k]
		}
		for j, w := range sel {
			for live := bits.Reverse64(w); live != 0; live &= live - 1 {
				pos := k*typedBatchRows + j*64 + bits.TrailingZeros64(live)
				for _, key := range charged {
					c, i := src.slot(pos, key.idx)
					if err := m.chargeKey(costs.SortKey * c.payloadBytes(i)); err != nil {
						return nil, err
					}
				}
				if keep == count {
					h.items = append(h.items, pos)
				} else {
					h.offer(pos, count)
				}
			}
		}
	}
	positions := h.items
	src.sortPositions(positions, order, compare)
	return positions, nil
}

func (r *typedReader) ordered(m *costMeter) (emitter, error) {
	chargeOrderInput(m, r.plan, int64(r.count))
	positions, err := r.orderPositions(m)
	if err != nil {
		return emitter{}, err
	}
	if len(positions) < r.count {
		m.releaseQuery(r.retained)
		r.retained = 0
		for _, pos := range positions {
			n := r.source.sizeAt(pos, r.plan.relMasks[0])
			if err := m.reserveQuery(n); err != nil {
				return emitter{}, err
			}
			r.retained += n
		}
	}
	if selectActualRootNode(r.plan) != "Sort" {
		r.env.exec.explainActual.recordParent("Sort", m.Accrued)
	}
	return r.positionWindow(positions), nil
}

func (r *typedReader) positionWindow(positions []int) emitter {
	// Keep the reservation for all retained positions through emission,
	// but gather only rows in the output window, even with a large OFFSET.
	start, end := r.plan.windowBounds(int64(len(positions)))
	positions = positions[start:end]
	r.count = len(positions)
	r.selected = make([][4]uint64, (r.count+typedBatchRows-1)/typedBatchRows)
	for k := range r.selected {
		selectionWords(&r.selected[k], nil, min(typedBatchRows, r.count-k*typedBatchRows), false)
	}
	return emitter{mode: emitTyped, typed: &typedProjection{typedReader: r, order: positions}, end: end - start}
}

// An indirect reader gathers at most one block, borrowing immutable
// payloads. A failed projection replays against this same logical order.
func (p *typedProjection) inputBlock() *typedBlock {
	if p.order == nil {
		return &p.source.blocks[p.block]
	}
	b := &p.gather
	if p.at != 0 {
		return b
	}
	if b.columns == nil {
		*b, _ = newTypedBlock(p.source.types)
	}
	start := p.block * typedBatchRows
	b.rows = min(typedBatchRows, len(p.order)-start)
	p.source.gather(b.columns, p.order[start:start+b.rows])
	return b
}

// Both sorting and joins read an indirect slice of an immutable source.
func (r *typedRelation) gather(dst []batchColumn, positions []int) {
	for j := range r.types {
		r.gatherColumn(&dst[j], j, positions)
	}
}

func (r *typedRelation) gatherColumn(c *batchColumn, j int, positions []int) {
	clear(c.nulls[:])
	for i, pos := range positions {
		src, k := r.slot(pos, j)
		c.copySlot(i, src, k)
	}
}
