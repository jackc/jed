package jed

import (
	"bytes"
	"math/bits"
	"unicode/utf8"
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
	committed denseVector[Value] // grouped winner or count, indexed by ordinal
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

func (t *pendingReductions) reads(column int) bool {
	if t != nil {
		for _, in := range t.source.inputs {
			if in.column == column {
				return true
			}
		}
	}
	return false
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
func (op *pendingReduction) step(input *batchColumn, row, slot int, winner Value) (cost, delta int64) {
	if input.missing(row) {
		return 0, 0
	}
	if op.plan == planCount {
		op.pending[slot]++
		return 0, 0
	}
	if input.class == layoutDecimal {
		return 0, op.decimalStep(input, row, slot, winner)
	}
	v := input.text[row]
	var cur []byte
	if pos := op.pending[slot]; pos != 0 {
		cur = input.text[pos-1]
	} else if !winner.IsNull() {
		cur = []byte(winner.str())
	}
	if cur != nil {
		width := min(utf8.RuneCount(cur), utf8.RuneCount(v))
		cost = int64(max(0, width-1)) * costs.VarlenCompare
		order := bytes.Compare(v, cur)
		if op.plan == planMin && order >= 0 || op.plan == planMax && order <= 0 {
			return cost, 0
		}
	}
	op.pending[slot] = uint16(row + 1)
	return cost, int64(len(v) - len(cur))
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
		var winner Value
		if a := accs[op.spec]; a.hasCur {
			winner = a.cur
		}
		for j, w := range active {
			for live := bits.Reverse64(w); live != 0; live &= live - 1 {
				cost, _ := op.step(input, j*64+bits.TrailingZeros64(live), 0, winner)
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
				var cost, delta int64
				switch p := op.decimal; {
				case p.paired():
					// Each side already includes its logical copies.
					delta = p.stepPair(input, row, slot, id, d.n)
					k++
				case p != nil:
					delta = p.stepSingle(input, row, slot, id, d.n) * (1 + op.extra)
				default:
					var winner Value
					if id < d.n {
						winner = *op.committed.at(id)
					}
					cost, delta = op.step(input, row, slot, winner)
					if op.extra != 0 {
						cost += op.extra * cost
						delta += op.extra * delta
					}
				}
				t.cost += cost
				t.delta += delta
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
		op.committed = op.committed.grow(d.n)
		for slot, pos := range op.pending[:t.n] {
			if pos == 0 {
				continue
			}
			dst := op.committed.at(t.ids[slot])
			if op.plan == planCount {
				*dst = IntValue(dst.num + int64(pos))
			} else {
				*dst = input.value(int(pos - 1))
			}
			op.pending[slot] = 0
		}
	}
}
