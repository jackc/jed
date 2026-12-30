package jed

import (
	"bytes"
	"math"
	"math/bits"
	"slices"
)

// Pending winners and exact totals share a scan-order fold across packed
// leaves and pipeline readers. Slot numbers remain valid when grouping
// keys add inputs to the reader.
type pendingReductions struct {
	source                     *typedExpressions
	ops                        []pendingReduction
	ids                        [typedBatchRows]int
	entries                    [typedBatchRows]int64 // sizes of new groups in creation order
	n                          int
	denseTotals                bool // scratch indexed by existing group ordinal
	cost, delta, peak, rowPeak int64
	// A blocking aggregate writes a separate key row on first sight.
	// Its map entry exceeds that row by a fixed number of bytes.
	keyOverhead, spoolPeak int64
}

type pendingReduction struct {
	spec, slot int
	extra      int64
	plan       aggPlan
	computed   *batchColumn
	decimal    *decimalExtrema
	total      *pendingTotal
	whole      *acc // one provisional exact total for a whole-table pipeline
	// One slot per group touched in this batch. For extrema, zero keeps
	// the previous winner and i+1 borrows input i. COUNT stores a count.
	// For a staged total, one marks the scratch prefix as initialized.
	pending   [typedBatchRows]uint16
	text      denseVector[textWinner]
	committed denseVector[Value] // COUNT or decimals imported from a row prefix
}

// Groups stage totals for cost or memory admission. Wide decimal
// digits are immutable, so a shallow copy preserves the replay prefix.
type pendingTotal struct {
	scratch []decimalTotal
	denseDecimal
}

// Allocate on the first present input. A sparse batch may already have
// provisional prefixes when the first high ordinal appears.
func (a *pendingTotal) growScratch(n int) {
	size := shortGroupBlock
	if n > size {
		size = typedBatchRows
	}
	rows := make([]decimalTotal, size)
	copy(rows, a.scratch)
	a.scratch = rows
}

// A committed winner owns its bytes. The inline length is stored plus
// one so that empty text is present and the zero value represents NULL.
type textWinner struct {
	large []byte
	short [15]byte
	size  uint8
}

func (w *textWinner) store(v []byte) {
	n := len(v)
	if n <= len(w.short) {
		w.large = nil
		copy(w.short[:], v)
		w.size = uint8(n + 1)
		return
	}
	// Release a much larger old winner even if the new one would fit.
	if cap(w.large) < n || cap(w.large)-n > n {
		w.large = make([]byte, n)
	}
	w.large = w.large[:n]
	copy(w.large, v)
	w.size = 0
}

func (w *textWinner) span() []byte {
	if w.size != 0 {
		n := w.size - 1
		return w.short[:n:n]
	}
	return w.large[:len(w.large):len(w.large)]
}

func (op *pendingReduction) grow(input *batchColumn, n int) {
	if op.total != nil {
		op.total.stats = op.total.stats.grow(n)
	} else if input.class == layoutVarbytes && op.plan != planCount {
		op.text = op.text.grow(n)
	} else {
		op.committed = op.committed.grow(n)
	}
}

func textAggregate(s *aggSpec, typ *colType) bool {
	if !leafTextKey(typ) {
		return false
	}
	layout, _ := typ.Scalar.layout()
	return s.plan == planCount || (s.plan == planMin || s.plan == planMax) &&
		s.collation == nil && layout.order == ruleClass
}

func (t *pendingReductions) add(spec, slot int, plan aggPlan) *pendingReduction {
	// Pipeline totals bind after extrema. Restore call order so a
	// shrinking prefix cannot conceal a prior reservation on the row.
	i := len(t.ops)
	for i > 0 && spec < t.ops[i-1].spec {
		i--
	}
	op := pendingReduction{spec: spec, slot: slot, plan: plan}
	if plan == planSumDecimal || plan == planAvg {
		op.total = &pendingTotal{denseDecimal: denseDecimal{spec: spec}}
	}
	t.ops = slices.Insert(t.ops, i, op)
	return &t.ops[i]
}

func (op *pendingReduction) input(t *pendingReductions) *batchColumn {
	if op.computed != nil {
		return op.computed
	}
	return &t.source.batch.columns[op.slot]
}

func (t *pendingReductions) handles(spec int) bool {
	for i := range t.ops {
		if t.ops[i].spec == spec {
			return true
		}
	}
	return false
}

// Discard redundant operations before the first probe. With no pending
// operations there is no need to load a second copy of the input or
// map dense group ordinals to batch-local positions.
func (t *pendingReductions) compact(reuse aggregateReuse) *pendingReductions {
	if t == nil || reuse == nil {
		return t
	}
	n := 0
	for i := range t.ops {
		spec := t.ops[i].spec
		if reuse.skipFold(spec) {
			continue
		}
		t.ops[n] = t.ops[i]
		t.ops[n].extra = reuse.extra(spec)
		n++
	}
	if n == 0 {
		return nil
	}
	t.ops = t.ops[:n]
	return t
}

// Compare with the running winner, including one from a previous leaf.
// Text comparisons charge code points. Payload reservations use bytes.
func (op *pendingReduction) step(input *batchColumn, row, slot int, cur []byte, cached *int, left *int64) (delta int64, ok bool) {
	if input.missing(row) {
		return 0, true
	}
	if op.plan == planCount {
		op.pending[slot]++
		return 0, true
	}
	v := input.textAt(row)
	if pos := op.pending[slot]; pos != 0 {
		cur = input.textAt(int(pos) - 1)
	}
	if cur != nil {
		width := textCompareWidth(cur, v, cached)
		*left -= int64(max(0, width-1)) * costs.VarlenCompare * (1 + op.extra)
		if *left <= 0 {
			return 0, false
		}
		order := bytes.Compare(v, cur)
		if op.plan == planMin && order >= 0 || op.plan == planMax && order <= 0 {
			return 0, true
		}
	}
	if cached != nil {
		*cached = -1
	}
	op.pending[slot] = uint16(row + 1)
	return int64(len(v) - len(cur)), true
}

func (op *pendingReduction) stepGroup(input *batchColumn, row, slot, id, n int, left *int64) (delta int64, ok bool) {
	if a := op.total; a != nil {
		if input.missing(row) {
			return 0, true
		}
		if op.pending[slot] == 0 {
			if slot >= len(a.scratch) {
				a.growScratch(slot + 1)
			}
			if id < n {
				a.scratch[slot] = *a.stats.at(id)
			}
			op.pending[slot] = 1
		}
		dst := &a.scratch[slot]
		if input.class != layoutDecimal {
			work, before := dst.sum.addInteger(input.integer(row))
			*left -= decimalWorkCost(op.extra) * work
			if *left <= 0 {
				return 0, false
			}
			dst.count++
			return memoryDecimalGroup * (integerSumGroups(dst.sum.mag) - before), true
		}
		before := dst.sum.groupBytes()
		// Use the same pre-addition guard as the ordinary fold without
		// advancing the statement or lifetime meter on a rejected probe.
		m := costMeter{Limit: *left}
		if dst.sum.addSlot(input.words(row), input.decScale, decimalWorkCost(op.extra), &m) != nil {
			return 0, false
		}
		*left -= m.Accrued
		dst.count++
		return dst.sum.groupBytes() - before, true
	}
	if input.class == layoutDecimal && op.plan != planCount {
		// A row prefix can have a winner wider than a slot.
		if input.missing(row) {
			return 0, true
		}
		var winner Value
		if id < n {
			winner = *op.committed.at(id)
		}
		return op.decimalStep(input, row, slot, winner), true
	}
	var winner []byte
	if id < n && op.text != nil && op.pending[slot] == 0 {
		winner = op.text.at(id).span()
	}
	return op.step(input, row, slot, winner, nil, left)
}

// A whole-table fold has no per-row group admission. Visit one input
// at a time and compare decimal candidates to the prefix at commit.
func (t *pendingReductions) prepareWhole(active [4]uint64, accs []*acc, left *int64) bool {
	t.n = 1
	for k := 0; k < len(t.ops); k++ {
		op := &t.ops[k]
		input := op.input(t)
		if op.whole != nil {
			*op.whole = *accs[op.spec]
			m := costMeter{Limit: *left}
			if op.whole.addSlots(input, &active, costs.DecimalWork, &m) != nil {
				return false
			}
			*left -= m.Accrued
			continue
		}
		if input.class == layoutDecimal && op.plan != planCount {
			op.reduceDecimal(input, active)
			if op.decimal.paired() {
				k++
			}
			continue
		}
		var winner []byte
		if a := accs[op.spec]; a.hasCur {
			winner = []byte(a.cur.str())
		}
		width := -1
		for j, w := range active {
			for live := bits.Reverse64(w); live != 0; live &= live - 1 {
				if _, ok := op.step(input, j*64+bits.TrailingZeros64(live), 0, winner, &width, left); !ok {
					return false
				}
			}
		}
	}
	return true
}

// An enclosing attempt can also check costs after the fold.
func (t *pendingReductions) prepare(active [4]uint64, accs []*acc, d *denseGroups) {
	t.probe(active, accs, d, math.MaxInt64)
}

// When groups start empty and a small dictionary is stable, its
// ordinals already index the scratch block. Avoid a second hash lookup
// and a per-row reservation probe for every SUM and AVG of the same
// integer input. The logical prefixes grow and shrink together, so their
// joint peak always occurs at a row boundary.
func (t *pendingReductions) probeWindow(active [4]uint64, d *denseGroups, kept, added int, left int64) bool {
	if added != 0 || d.prefix != 0 || d.n == 0 || d.n > kept || len(t.ops) == 0 {
		return t.probe(active, nil, d, left)
	}
	first := &t.ops[0]
	input := first.input(t)
	var copies int64
	for k := range t.ops {
		op := &t.ops[k]
		if op.total == nil || op.input(t) != input {
			return t.probe(active, nil, d, left)
		}
		copies += 1 + op.extra
	}
	if !layoutClasses[input.class].integer {
		return t.probe(active, nil, d, left)
	}
	if d.n > len(first.total.scratch) {
		first.total.growScratch(d.n)
	}
	rows := first.total.scratch[:d.n]
	copy(rows, first.total.stats[0])
	var units, growth, peak int64
	for j, w := range active {
		present := w &^ leafBitmapWord(input.nulls[:], j*64)
		for live := bits.Reverse64(present); live != 0; live &= live - 1 {
			i := j*64 + bits.TrailingZeros64(live)
			dst := &rows[d.ids[i]]
			work, before := dst.sum.addInteger(input.integer(i))
			dst.count++
			units += work
			growth += integerSumGroups(dst.sum.mag) - before
			peak = max(peak, growth)
		}
	}
	t.cost = units * costs.DecimalWork * copies
	t.delta = growth * memoryDecimalGroup * copies
	t.peak = peak * memoryDecimalGroup * copies
	t.rowPeak, t.spoolPeak = t.peak, t.peak
	t.denseTotals = true
	return t.cost < left
}

// Keep the probe provisional until commit, except for an exhausted
// budget. Settle that debit immediately, without publishing winners.
func (t *pendingReductions) preparePacked(active [4]uint64, accs []*acc, groups *groupFold, m *costMeter, pending int64) error {
	left, limited := m.headroom()
	if !limited {
		left = math.MaxInt64
	}
	ok := left > pending
	if ok {
		if groups == nil {
			ok = t.probe(active, accs, nil, left-pending)
		} else {
			ok = t.probeWindow(active, groups.dense, groups.kept, groups.added, left-pending)
		}
	}
	if !ok {
		m.Charge(left)
		return m.Guard()
	}
	return nil
}

// No accumulator or account is changed during the probe.
func (t *pendingReductions) probe(active [4]uint64, accs []*acc, d *denseGroups, left int64) bool {
	// A row prefix can contain computed winners beyond 128 bits.
	if t.n == 0 && (d == nil || d.n == 0) {
		t.bindDecimalExtrema(d != nil)
	}
	t.delta, t.peak, t.rowPeak = 0, 0, 0
	start := left
	var ok bool
	if d == nil {
		ok = t.prepareWhole(active, accs, &left)
	} else {
		ok = t.prepareGroups(active, d, &left)
	}
	t.cost = start - left
	return ok
}

// Dense ordinals can be arbitrarily large, but at most one per input
// needs scratch. Only committed ordinals have live accumulators.
func (t *pendingReductions) prepareGroups(active [4]uint64, d *denseGroups, left *int64) bool {
	t.n = 0
	// One index entry per distinct ordinal, at most half full.
	// Store slot+1 so zero marks an empty entry.
	var slots [2 * typedBatchRows]uint16
	var keyRows int64
	t.spoolPeak = 0
	const mask = len(slots) - 1
	for j, w := range active {
		for live := bits.Reverse64(w); live != 0; live &= live - 1 {
			row := j*64 + bits.TrailingZeros64(live)
			id := d.ids[row]
			// Consecutive ordinals land directly. On a collision, the
			// high product bits spread strides even for identical low
			// bits. An odd stride visits every entry before repeating.
			at := id & mask
			for slots[at] != 0 && t.ids[slots[at]-1] != id {
				stride := int(uint64(id)*0x9e3779b97f4a7c15>>32) | 1
				at = (at + stride) & mask
			}
			slot := int(slots[at]) - 1
			if slot < 0 {
				slot = t.n
				t.n++
				t.ids[slot] = id
				slots[at] = uint16(slot + 1)
				if id >= d.n {
					entry := t.entries[id-d.n]
					t.delta += entry
					keyRows += entry - t.keyOverhead
					t.peak = max(t.peak, t.delta)
				}
			}
			for k := 0; k < len(t.ops); k++ {
				op := &t.ops[k]
				input := op.input(t)
				if p := op.decimal; p != nil {
					if p.paired() {
						// Each side already includes its logical copies.
						t.delta += p.stepPair(input, row, slot, id, d.n)
						k++
					} else {
						t.delta += p.stepSingle(input, row, slot, id, d.n) * (1 + op.extra)
					}
				} else {
					delta, ok := op.stepGroup(input, row, slot, id, d.n, left)
					if !ok {
						return false
					}
					t.delta += delta * (1 + op.extra)
				}
				t.peak = max(t.peak, t.delta)
			}
			// Work memory observes the total after the entire row.
			t.rowPeak = max(t.rowPeak, t.delta)
			if t.keyOverhead != 0 {
				t.spoolPeak = max(t.spoolPeak, t.delta+keyRows)
			}
		}
	}
	return true
}

// A query reservation can fail between two aggregate updates. Work memory
// is checked only after all updates on the row, including any shrinkage.
// Without a bounded table only the new group entries are charged.
func reserveGroupBatch(t *pendingReductions, charge *stateCharge, bounded bool, entries, remaining int64) (int64, bool) {
	if t == nil || !bounded {
		if bounded && entries > remaining || entries != 0 && !charge.tryReserveDirect(entries) {
			return 0, false
		}
		return entries, true
	}
	if t.rowPeak > remaining || !charge.tryReserveDirect(t.peak) {
		return 0, false
	}
	charge.release(t.peak - t.delta)
	return t.delta, true
}

func (t *pendingReductions) commit(accs []*acc, d *denseGroups, m *costMeter) {
	m.Charge(t.cost)
	if t.denseTotals {
		rows := t.ops[0].total.scratch[:d.n]
		for k := range t.ops {
			copy(t.ops[k].total.stats[0], rows)
		}
		// A later batch can introduce new keys, which use empty scratch.
		clear(rows)
		t.denseTotals = false
		return
	}
	for k := 0; k < len(t.ops); k++ {
		op := &t.ops[k]
		input := op.input(t)
		if d == nil {
			// Only the final decimal candidate needs to meet the ordinary
			// prefix, which can include a wide result from row replay.
			a, pos := accs[op.spec], op.pending[0]
			if op.whole != nil {
				*a = *op.whole
				continue
			}
			if pos == 0 {
				continue
			}
			if op.plan == planCount {
				a.count += int64(pos)
			} else {
				if input.class == layoutDecimal && a.hasCur {
					op.pending[0] = 0
					op.decimalStep(input, int(pos-1), 0, a.cur)
					if op.pending[0] == 0 {
						continue
					}
				}
				a.cur, a.hasCur = input.value(int(pos-1)), true
			}
			op.pending[0] = 0
			continue
		}
		if op.decimal != nil {
			op.decimal.commit(input, t.ids[:t.n], d.n)
			if op.decimal.paired() {
				k++
			}
			continue
		}
		op.grow(input, d.n)
		for slot, pos := range op.pending[:t.n] {
			if pos == 0 {
				continue
			}
			id := t.ids[slot]
			switch {
			case op.total != nil:
				*op.total.stats.at(id) = op.total.scratch[slot]
				op.total.scratch[slot] = decimalTotal{}
			case op.text != nil:
				op.text.at(id).store(input.textAt(int(pos) - 1))
			case op.plan == planCount:
				dst := op.committed.at(id)
				*dst = IntValue(dst.num + int64(pos))
			default:
				*op.committed.at(id) = input.value(int(pos - 1))
			}
			op.pending[slot] = 0
		}
	}
}

// Row execution resumes with independent values, including at spill.
func (op *pendingReduction) groupValue(i int) Value {
	if op.text != nil {
		if span := op.text.at(i).span(); span != nil {
			return TextValue(string(span))
		}
		return NullValue()
	}
	if op.decimal == nil {
		return *op.committed.at(i)
	}
	v, seen := op.decimal.winner(i, op.plan)
	if !seen {
		return NullValue()
	}
	if v == signedWords(int64(v.lo)) {
		return decimalValueSlot(int64(v.lo), op.decimal.scale)
	}
	neg, mag := v.signedMagnitude()
	return DecimalValue(decimalFromWide(neg, mag, int32(op.decimal.scale)))
}
