package jed

import (
	"encoding/binary"
	"math/bits"
	"slices"
)

// A blocking sort consumes the whole scan in input order. A heap keeps
// only competitive rows, a sorter takes ownership on every push, and a
// collated sort collects all survivors before decorating any of them.
type sortInput struct {
	store             *tableStore
	plan              *selectPlan
	env               *evalEnv
	meter             *costMeter
	orderPrice        int64
	heap              *topKKeeper
	rowLimit          int64
	unitCols          []int
	sorter            *sorter
	buffer            []storedRow
	charge            *stateCharge
	scratch           storedRow
	total, filterWork int64
	read              int
}

func (s *sortInput) offer(row storedRow) error {
	// Transfer ownership unless a full heap rejects the candidate.
	s.scratch = nil
	switch {
	case s.heap != nil && (s.rowLimit == 0 || memRowBytes(row) <= s.rowLimit || !s.heap.competitive(row)):
		kept, err := s.heap.offer(row)
		if !kept {
			s.scratch = row
		}
		return s.meter.costFirst(err)
	case s.sorter != nil:
		if s.heap != nil {
			// Earlier losers already have K predecessors. Transfer the prefix
			// in stable order without charging its keys again (spill.md §4.1).
			prefix := s.heap.finish()
			s.heap.charge.releaseAll()
			for _, kept := range prefix {
				if err := s.sorter.push(kept); err != nil {
					return err
				}
			}
			s.heap = nil
		}
		if err := chargeSortKeys(s.meter, row, s.plan.order); err != nil {
			return err
		}
		return s.meter.costFirst(s.sorter.push(row))
	default:
		if s.charge.active() {
			if err := s.charge.reserve(s.meter, memRowBytes(row)); err != nil {
				return err
			}
		}
		s.buffer = append(s.buffer, row)
		return nil
	}
}

// The record walk also handles guard boundaries inside packed leaves.
func (s *sortInput) visit(n *pnode, i int) error {
	m := s.meter
	if err := m.Step(); err != nil {
		return err
	}
	m.Charge(costs.StorageRowRead)
	// The bitmap path binds only inline columns, with zero such units.
	if len(s.unitCols) > 0 {
		pages, slabs := n.recordScanUnitsCols(i, s.unitCols, s.store.colTypes, s.store.cap, s.plan.relMasks[0])
		if pages != 0 || slabs != 0 {
			m.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs))
			if err := m.Guard(); err != nil {
				return err
			}
		}
	}
	row, err := s.store.readMasked(n, i, s.plan.relMasks[0], s.scratch)
	if err != nil {
		return err
	}
	if s.plan.filter != nil {
		before := m.Accrued
		keep, err := s.plan.filter.evalFilter(row, s.env, m)
		s.filterWork += m.Accrued - before
		if !keep || err != nil {
			s.scratch = row
			return err
		}
	}
	s.total++
	s.meter.Charge(s.orderPrice)
	return s.offer(row)
}

func (s *sortInput) scan(b keyBound) error {
	var err error
	s.read, _, err = s.store.rows.foldScanWithLeaf(b, s.store.scanSrc(), s.bitmapFold(), s.visit)
	return err
}

func (s *sortInput) bitmapFold() leafFold {
	types := s.store.colTypes
	if s.store.paging == nil || s.plan.filter == nil && s.heap == nil {
		return nil
	}
	// A variable key can charge and trip a guard between any two
	// survivors. Under a ceiling leave that schedule to the row walk.
	zeroCostKeys := true
	for _, k := range s.plan.order {
		t := types[k.idx]
		if _, fixed := fixedValueWidth(t); !fixed || t.DecSlot != 0 || t.Enum != nil || k.collation != nil {
			zeroCostKeys = false
			break
		}
	}
	if !zeroCostKeys && !s.meter.canBatchCosts() {
		return nil
	}
	key := s.plan.order[0]
	prune := s.heap != nil && zeroCostKeys && (leafIntegerType(&types[key.idx]) || leafFloatType(&types[key.idx]))
	if !prune && s.plan.filter == nil {
		return nil
	}
	filter, ok := compileLeafFilter(s.plan, types, s.env)
	if !ok {
		return nil
	}
	p := filter.withInlineChecks(spillUnitCols(types, s.plan.relMasks[0]))
	return func(n *pnode, first, last int) (int, error) {
		if !p.bind(n.packed) {
			return 0, nil
		}
		var rank *paxRegion
		if prune {
			r := &n.packed.dirs.regions[key.idx]
			if r.canFoldInteger() {
				rank = r
			}
		}
		for i := first; i < last; {
			rows := s.meter.stepsBeforeCheckpoint(min(256, last-i), costs.StorageRowRead+p.selection.charge+s.orderPrice)
			if rows == 0 {
				if err := s.visit(n, i); err != nil {
					return i - first + 1, err
				}
				i++
				continue
			}
			done, err := s.batch(p, n, rank, i, rows)
			i += done
			if err != nil || done == 0 {
				return i - first, err
			}
		}
		return last - first, nil
	}
}

func (s *sortInput) batch(p *leafProjection, n *pnode, rank *paxRegion, first, rows int) (int, error) {
	l := n.packed.dirs
	var match [4]uint64
	kept, charge, ok := p.selectWords(l, first, rows, &match)
	if !ok {
		return 0, nil
	}
	narrowed := kept != 0 && rank != nil && s.heap != nil && int64(s.heap.selection.Len()) == s.heap.k
	if narrowed {
		s.heap.narrowByFirstKey(rank, first, rows, &match)
	}
	for j, word := range match {
		for word != 0 {
			k := bits.LeadingZeros64(word)
			word &^= uint64(1) << 63 >> k
			at := 64*j + k
			row, err := s.store.readMasked(n, first+at, s.plan.relMasks[0], s.scratch)
			filtered := at
			if err == nil {
				filtered++
				err = s.offer(row)
			}
			if err != nil || (narrowed && s.heap == nil) {
				// After a handoff the sorter needs the entire suffix.
				// Return the consumed prefix so the next batch skips pruning.
				// Decoding precedes WHERE. An admission or spill error
				// follows it. Neither failure visits the batch suffix.
				kept, charge = 0, 0
				if filtered > 0 {
					kept, charge, _ = p.selectRows(l, first, filtered, &[32]byte{})
				}
				s.total += int64(kept)
				s.chargeBatch(at+1, charge, int64(kept))
				return at + 1, err
			}
		}
	}
	s.total += int64(kept)
	if rank != nil && s.heap != nil {
		// Offers use increasing positions within this batch. Account
		// for pruned positions before the next batch or record walk.
		s.heap.nextPos = uint64(s.total)
	}
	s.chargeBatch(rows, charge, int64(kept))
	return rows, nil
}

func (s *sortInput) chargeBatch(rows int, filter, kept int64) {
	s.filterWork += filter
	s.meter.chargeStepsBeforeCheckpoint(rows, int64(rows)*costs.StorageRowRead+filter+kept*s.orderPrice)
}

// The worst retained first key can only improve during this batch.
// Keep equal keys for secondary comparisons and the stable tie-break.
func (t *topKKeeper) narrowByFirstKey(r *paxRegion, first, rows int, match *[4]uint64) {
	if t.k == 0 {
		*match = [4]uint64{}
		return
	}
	key := t.selection.order[0]
	root := t.selection.items[0].row[key.idx]
	var better [32]byte
	if !root.IsNull() {
		op := opLe
		if key.descending {
			op = opGe
		}
		if root.isFloat() {
			f, _ := floatPredicate(op, root.asF64())
			r.matchFloat(first, rows, f, &better)
		} else {
			f, _ := integerPredicate(op, root.num, r.width)
			r.matchInteger(first, rows, f, &better)
		}
	} else if !key.nullsFirst {
		return
	}
	for j, word := range match {
		if word == 0 {
			continue
		}
		missing := leafBitmapWord(r.bitmap, first+64*j)
		keep := binary.BigEndian.Uint64(better[8*j:]) &^ missing
		if key.nullsFirst {
			keep |= missing
		}
		match[j] = word & keep
	}
}

func orderUnits(p *selectPlan) int64 {
	if len(p.order) == 0 {
		return 0
	}
	if len(p.windowSpecs) == 1 {
		w := p.windowSpecs[0]
		if w.plan == planRowNumber && len(w.partition) == 0 && slices.EqualFunc(w.order, p.order, func(a, b orderSlot) bool {
			return a.collation == nil && b.collation == nil && a.idx == b.idx && a.descending == b.descending && a.nullsFirst == b.nullsFirst
		}) {
			return 0
		}
	}
	if k := p.phys.topK; k != nil {
		if *k <= 32 {
			return 2
		}
		return 4
	}
	return 8
}

func chargeOrderInput(m *costMeter, p *selectPlan, n int64) {
	m.Charge(n * orderUnits(p) * costs.OrderWork)
}
