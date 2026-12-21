package jed

import (
	"encoding/binary"
	"math/bits"
)

// Both pending positions refer to the same column. The committed
// coefficients own no references into the input or comparison scratch.
type decimalPair struct {
	lo, hi *pendingReduction
	scale  int16
	groups denseVector[decimalBounds]
}

type decimalBounds struct {
	lo, hi u128
	seen   bool
}

// Bind after duplicate removal and after the reader has finished adding
// columns. Preserve the order of any intervening reservation checks.
func (t *pendingReductions) bindDecimalPairs() {
	for k := 0; k+1 < len(t.ops); k++ {
		a, b := &t.ops[k], &t.ops[k+1]
		if a.plan == planMax {
			a, b = b, a
		}
		if a.plan != planMin || b.plan != planMax {
			continue
		}
		input := a.input(t)
		if input.class != layoutDecimal || input.decimals != nil || input != b.input(t) {
			continue
		}
		p := &decimalPair{lo: a, hi: b, scale: input.decScale}
		a.pair, b.pair = p, p
		k++
	}
}

// No intermediate candidate escapes this batch. Keep the coefficients
// in locals and retain only the positions needed by the final merge.
func (op *pendingReduction) reduceDecimal(input *batchColumn, active [4]uint64) {
	wantLow, wantHigh := op.plan == planMin || op.pair != nil, op.plan == planMax || op.pair != nil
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
	if op.pair != nil {
		op.pair.lo.pending[0], op.pair.hi.pending[0] = lo, hi
	} else if wantLow {
		op.pending[0] = lo
	} else {
		op.pending[0] = hi
	}
}

// The first non-NULL row grows both winners. After that only one
// can change, so the combined delta preserves the reservation peak.
func (p *decimalPair) step(input *batchColumn, row, slot, id, n int) int64 {
	if input.missing(row) {
		return 0
	}
	v := input.words(row)
	var prior *decimalBounds
	if id < n {
		prior = p.groups.at(id)
	}
	var low u128
	if pos := p.lo.pending[slot]; pos != 0 {
		low = input.words(int(pos - 1))
	} else if prior != nil && prior.seen {
		low = prior.lo
	} else {
		p.lo.pending[slot], p.hi.pending[slot] = uint16(row+1), uint16(row+1)
		return decimalWordBytes(v, p.scale) * (2 + p.lo.extra + p.hi.extra)
	}
	op := p.lo
	old := low
	switch compareSlotWords(v, low) {
	case 0:
		return 0
	case 1:
		op = p.hi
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

func (p *decimalPair) commit(input *batchColumn, ids []int, n int) {
	p.groups = p.groups.grow(n)
	for slot, id := range ids {
		lo, hi := p.lo.pending[slot], p.hi.pending[slot]
		if lo == 0 && hi == 0 {
			continue
		}
		dst := p.groups.at(id)
		if lo != 0 {
			dst.lo = input.words(int(lo - 1))
		}
		if hi != 0 {
			dst.hi = input.words(int(hi - 1))
		}
		dst.seen = true
		p.lo.pending[slot], p.hi.pending[slot] = 0, 0
	}
}

func (p *decimalPair) winner(i int, plan aggPlan) (u128, bool) {
	b := p.groups.at(i)
	if plan == planMin {
		return b.lo, b.seen
	}
	return b.hi, b.seen
}

func (p *decimalPair) write(dst *batchColumn, at, i int, plan aggPlan, digits *decimalDigits) {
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
	if op.pair == nil {
		return *op.committed.at(i)
	}
	v, seen := op.pair.winner(i, op.plan)
	if !seen {
		return NullValue()
	}
	if v == signedWords(int64(v.lo)) {
		return decimalValueSlot(int64(v.lo), op.pair.scale)
	}
	neg, mag := v.signedMagnitude()
	return DecimalValue(decimalFromWide(neg, mag, int32(op.pair.scale)))
}
