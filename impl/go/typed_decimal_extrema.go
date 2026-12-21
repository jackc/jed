package jed

import (
	"encoding/binary"
	"math/bits"
)

// A single extremum keeps one coefficient per group. A pair shares
// the presence flag and keeps the two coefficients together.
type decimalExtrema struct {
	first, second *pendingReduction // MIN then MAX for a pair
	scale         int16
	singles       denseVector[decimalWinner]
	pairs         denseVector[decimalBounds]
}

type decimalWinner struct {
	word u128
	seen bool
}

type decimalBounds struct {
	lo, hi u128
	seen   bool
}

// Bind after duplicate removal and after the reader has finished adding
// columns. Preserve the order of any intervening reservation checks.
func (t *pendingReductions) bindDecimalExtrema(grouped bool) {
	for k := 0; k < len(t.ops); k++ {
		a := &t.ops[k]
		if a.plan != planMin && a.plan != planMax {
			continue
		}
		input := a.input(t)
		if input.class != layoutDecimal || input.decimals != nil {
			continue
		}
		if k+1 < len(t.ops) {
			b := &t.ops[k+1]
			if a.plan != b.plan && (b.plan == planMin || b.plan == planMax) && input == b.input(t) {
				if a.plan == planMax {
					a, b = b, a
				}
				p := &decimalExtrema{first: a, second: b, scale: input.decScale}
				a.decimal, b.decimal = p, p
				k++
				continue
			}
		}
		// A whole-table single needs only its pending position.
		if grouped {
			a.decimal = &decimalExtrema{first: a, scale: input.decScale}
		}
	}
}

func (p *decimalExtrema) paired() bool {
	return p != nil && p.second != nil
}

// No intermediate candidate escapes this batch. Keep the coefficients
// in locals and retain only the positions needed by the final merge.
func (op *pendingReduction) reduceDecimal(input *batchColumn, active [4]uint64) {
	wantLow, wantHigh := op.plan == planMin || op.decimal.paired(), op.plan == planMax || op.decimal.paired()
	var low, high u128
	var lo, hi uint16
	for j, w := range active {
		present := w &^ binary.BigEndian.Uint64(input.nulls[j*8:])
		for live := bits.Reverse64(present); live != 0; live &= live - 1 {
			row := j*64 + bits.TrailingZeros64(live)
			v := input.words(row)
			if lo == 0 {
				low, high = v, v
				lo, hi = uint16(row+1), uint16(row+1)
				continue
			}
			if wantLow {
				order := compareSlotWords(v, low)
				if order < 0 {
					low, lo = v, uint16(row+1)
				}
				if order <= 0 {
					continue
				}
			}
			if wantHigh && compareSlotWords(v, high) > 0 {
				high, hi = v, uint16(row+1)
			}
		}
	}
	if op.decimal.paired() {
		op.decimal.first.pending[0], op.decimal.second.pending[0] = lo, hi
	} else if wantLow {
		op.pending[0] = lo
	} else {
		op.pending[0] = hi
	}
}

func (p *decimalExtrema) stepSingle(input *batchColumn, row, slot, id, n int) int64 {
	if input.missing(row) {
		return 0
	}
	op := p.first
	v := input.words(row)
	if pos := op.pending[slot]; pos != 0 {
		return op.compareDecimal(v, input.words(int(pos-1)), p.scale, row, slot)
	}
	if id < n {
		if old := p.singles.at(id); old.seen {
			return op.compareDecimal(v, old.word, p.scale, row, slot)
		}
	}
	op.pending[slot] = uint16(row + 1)
	return decimalWordBytes(v, p.scale)
}

// The first non-NULL row grows both winners. After that only one
// can change, so the combined delta preserves the reservation peak.
func (p *decimalExtrema) stepPair(input *batchColumn, row, slot, id, n int) int64 {
	if input.missing(row) {
		return 0
	}
	v := input.words(row)
	var prior *decimalBounds
	if id < n {
		prior = p.pairs.at(id)
	}
	var low u128
	if pos := p.first.pending[slot]; pos != 0 {
		low = input.words(int(pos - 1))
	} else if prior != nil && prior.seen {
		low = prior.lo
	} else {
		p.first.pending[slot], p.second.pending[slot] = uint16(row+1), uint16(row+1)
		return decimalWordBytes(v, p.scale) * (2 + p.first.extra + p.second.extra)
	}
	op := p.first
	old := low
	switch compareSlotWords(v, low) {
	case 0:
		return 0
	case 1:
		op = p.second
		if pos := op.pending[slot]; pos != 0 {
			old = input.words(int(pos - 1))
		} else {
			old = prior.hi
		}
		if compareSlotWords(v, old) <= 0 {
			return 0
		}
	}
	op.pending[slot] = uint16(row + 1)
	return (decimalWordBytes(v, p.scale) - decimalWordBytes(old, p.scale)) * (1 + op.extra)
}

func (p *decimalExtrema) commit(input *batchColumn, ids []int, n int) {
	if !p.paired() {
		p.singles = p.singles.grow(n)
		for slot, pos := range p.first.pending[:len(ids)] {
			if pos != 0 {
				*p.singles.at(ids[slot]) = decimalWinner{word: input.words(int(pos - 1)), seen: true}
				p.first.pending[slot] = 0
			}
		}
		return
	}
	p.pairs = p.pairs.grow(n)
	for slot, id := range ids {
		lo, hi := p.first.pending[slot], p.second.pending[slot]
		if lo == 0 && hi == 0 {
			continue
		}
		dst := p.pairs.at(id)
		if lo != 0 {
			dst.lo = input.words(int(lo - 1))
		}
		if hi != 0 {
			dst.hi = input.words(int(hi - 1))
		}
		dst.seen = true
		p.first.pending[slot], p.second.pending[slot] = 0, 0
	}
}

func (p *decimalExtrema) winner(i int, plan aggPlan) (u128, bool) {
	if !p.paired() {
		w := p.singles.at(i)
		return w.word, w.seen
	}
	b := p.pairs.at(i)
	if plan == planMin {
		return b.lo, b.seen
	}
	return b.hi, b.seen
}

func (p *decimalExtrema) write(dst *batchColumn, at, i int, plan aggPlan, digits *decimalDigits) {
	v, seen := p.winner(i, plan)
	if !seen {
		dst.put(at, NullValue())
		return
	}
	if dst.decimals == nil {
		dst.putWords(at, v)
	} else {
		neg, mag := v.signedMagnitude()
		if p.scale < 0 {
			dst.decimals[at] = decimalFromWide(neg, mag, int32(p.scale))
		} else {
			dst.decimals[at] = digits.coefficient(neg, uint32(p.scale), mag)
		}
	}
}

// Row execution resumes with independent values, including at spill.
func (op *pendingReduction) groupValue(i int) Value {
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
