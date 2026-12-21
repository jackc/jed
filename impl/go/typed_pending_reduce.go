package jed

import (
	"bytes"
	"encoding/binary"
	"math/bits"
)

// Pending text and decimal winners share a scan-order fold across packed
// leaves and pipeline readers. Slot numbers remain valid when grouping
// keys add inputs to the reader.
type pendingReductions struct {
	source                     *typedExpressions
	ops                        []pendingReduction
	ids                        [typedBatchRows]int
	entries                    [typedBatchRows]int64 // sizes of new groups in creation order
	n                          int
	cost, delta, peak, rowPeak int64
}

type pendingReduction struct {
	spec, slot int
	extra      int64
	plan       aggPlan
	computed   *batchColumn
	decimal    *decimalExtrema
	// One slot per group touched in this batch. For extrema, zero keeps
	// the previous winner and i+1 borrows input i. COUNT stores a count.
	pending   [typedBatchRows]uint16
	text      denseVector[textWinner]
	committed denseVector[Value] // COUNT or decimals imported from a row prefix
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
	if input.class == layoutVarbytes && op.plan != planCount {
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

func (t *pendingReductions) add(spec, slot int, plan aggPlan) {
	t.ops = append(t.ops, pendingReduction{spec: spec, slot: slot, plan: plan})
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

// Inputs are validated UTF-8. A continuation byte has high bits 10.
// Count those bits a word at a time without decoding or copying.
func textCodePoints(v []byte) int {
	n := len(v)
	for len(v) >= 8 {
		w := binary.LittleEndian.Uint64(v)
		n -= bits.OnesCount64((w &^ (w << 1)) & 0x8080808080808080)
		v = v[8:]
	}
	if len(v) >= 4 {
		w := binary.LittleEndian.Uint32(v)
		n -= bits.OnesCount32((w &^ (w << 1)) & 0x80808080)
		v = v[4:]
	}
	for _, b := range v {
		if b&0xc0 == 0x80 {
			n--
		}
	}
	return n
}

// A whole-table probe caches its current winner's exact count.
// Groups use no cache. Count the shorter byte span first in that case.
// A span of at least 4*n bytes must contain at least n characters.
func textCompareWidth(cur, v []byte, cached *int) int {
	if cached == nil && len(v) < len(cur) {
		cur, v = v, cur
	}
	if len(v) <= len(cur)/4 {
		return textCodePoints(v)
	}
	var n int
	if cached != nil && *cached >= 0 {
		n = *cached
	} else {
		n = textCodePoints(cur)
		if cached != nil {
			*cached = n
		}
	}
	if n <= len(v)/4 {
		return n
	}
	return min(n, textCodePoints(v))
}

// Compare with the running winner, including one from a previous leaf.
// Text comparisons charge code points. Payload reservations use bytes.
func (op *pendingReduction) step(input *batchColumn, row, slot int, cur []byte, cached *int) (cost, delta int64) {
	if input.missing(row) {
		return 0, 0
	}
	if op.plan == planCount {
		op.pending[slot]++
		return 0, 0
	}
	v := input.textAt(row)
	if pos := op.pending[slot]; pos != 0 {
		cur = input.textAt(int(pos) - 1)
	}
	if cur != nil {
		width := textCompareWidth(cur, v, cached)
		cost = int64(max(0, width-1)) * costs.VarlenCompare
		order := bytes.Compare(v, cur)
		if op.plan == planMin && order >= 0 || op.plan == planMax && order <= 0 {
			return cost, 0
		}
	}
	if cached != nil {
		*cached = -1
	}
	op.pending[slot] = uint16(row + 1)
	return cost, int64(len(v) - len(cur))
}

func (op *pendingReduction) stepGroup(input *batchColumn, row, slot, id, n int) (cost, delta int64) {
	if input.class == layoutDecimal && op.plan != planCount {
		// A row prefix can have a winner wider than a slot.
		if input.missing(row) {
			return 0, 0
		}
		var winner Value
		if id < n {
			winner = *op.committed.at(id)
		}
		return 0, op.decimalStep(input, row, slot, winner)
	}
	var winner []byte
	if id < n && op.text != nil && op.pending[slot] == 0 {
		winner = op.text.at(id).span()
	}
	return op.step(input, row, slot, winner, nil)
}

// A whole-table fold has no per-row group admission. Visit one input
// at a time and compare decimal candidates to the prefix at commit.
func (t *pendingReductions) prepareWhole(active [4]uint64, accs []*acc) {
	t.n = 1
	for k := 0; k < len(t.ops); k++ {
		op := &t.ops[k]
		input := op.input(t)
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
				cost, _ := op.step(input, j*64+bits.TrailingZeros64(live), 0, winner, &width)
				t.cost += cost
			}
		}
	}
}

// No accumulator or account is changed during the probe. Dense ordinals
// can be arbitrarily large, but at most one per input needs scratch.
// Only committed ordinals have live accumulators.
func (t *pendingReductions) prepare(active [4]uint64, accs []*acc, d *denseGroups) {
	// A row prefix can contain computed winners beyond 128 bits.
	if t.n == 0 && (d == nil || d.n == 0) {
		t.bindDecimalExtrema(d != nil)
	}
	t.cost, t.delta, t.peak, t.rowPeak = 0, 0, 0, 0
	if d == nil {
		t.prepareWhole(active, accs)
		return
	}
	t.n = 0
	// One index entry per distinct ordinal, at most half full.
	// Store slot+1 so zero marks an empty entry.
	var slots [2 * typedBatchRows]uint16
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
					t.delta += t.entries[id-d.n]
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
					cost, delta := op.stepGroup(input, row, slot, id, d.n)
					t.cost += cost * (1 + op.extra)
					t.delta += delta * (1 + op.extra)
				}
				t.peak = max(t.peak, t.delta)
			}
			// Work memory observes the total after the entire row.
			t.rowPeak = max(t.rowPeak, t.delta)
		}
	}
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
	for k := 0; k < len(t.ops); k++ {
		op := &t.ops[k]
		input := op.input(t)
		if d == nil {
			// Only the final decimal candidate needs to meet the ordinary
			// prefix, which can include a wide result from row replay.
			a, pos := accs[op.spec], op.pending[0]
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
