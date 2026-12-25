package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// A direct integer fold may skip decoding only when the class defines the
// comparison and the codec has no per-value validation.
func leafIntegerType(t *colType) bool {
	return t.keyAt == 0 && leafIntegerLayout(t)
}

func leafIntegerLayout(t *colType) bool {
	if t.Composite || t.Elem != nil || t.RangeElem != nil || t.Enum != nil || t.DecSlot != 0 {
		return false
	}
	layout, ok := t.Scalar.layout()
	if !ok || !t.Scalar.classInteger() || layout.order != ruleClass {
		return false
	}
	h := t.Host
	return h == nil || h.comparable() && !h.customKey() && h.storedValid == nil
}

// Keep the number of rows passing WHERE separate from the number of
// non-NULL values. Only the former determines the aggregate charges.
func (c crossLeaf32) foldMinMax(f rangeFold32, run *leafRun32, nulls []byte, first int, ty *colType, accs []*acc, m *costMeter) (int, bool, error) {
	if !f.canFold(run.n, accs, m) {
		return 0, false, nil
	}
	kept := run.n
	var lo, hi uint32
	var ok bool
	if f.filtered {
		m.Charge(int64(run.n) * f.charge)
	}
	switch {
	case f.mode == leafMixed:
		var stats leafStats32
		kept, stats = c.mixedStats(run, nulls, first, f)
		addCountsAndSum(accs, kept, stats.count, stats.sum)
		lo, hi, ok = stats.lo, stats.hi, stats.count != 0
	case !f.filtered:
		lo, hi, ok = run.minMax(nulls, first)
	default:
		if c.plain && run.width == 4 {
			body := c.filter.body[first*4 : (first+run.n)*4]
			lo, hi, kept = leafFilteredMinMax32(body, run.body, f)
			ok = kept != 0
		} else {
			var match [32]byte
			var count int
			kept, count = c.selectRows(first, run.n, f, nulls, &match)
			lo, hi, ok = run.selectedMinMax(&match, count)
		}
	}
	if !ok {
		return kept, true, nil
	}
	err := mergeExtrema32(ty, accs, lo, hi, m)
	return kept, err == nil, err
}

func mergeExtrema32(ty *colType, accs []*acc, lo, hi uint32, m *costMeter) error {
	return mergeIntegerExtrema(ty, accs, 4, uint64(lo), uint64(hi), m)
}

func mergeIntegerExtrema(ty *colType, accs []*acc, width int, lo, hi uint64, m *costMeter) error {
	// Restore the column type only for the winners. Integer comparisons
	// charge no size-dependent work.
	for _, a := range accs {
		if a.plan != planMin && a.plan != planMax {
			continue
		}
		u := lo
		if a.plan == planMax {
			u = hi
		}
		// A built-in integer already has its comparison order in the
		// signed slot. Only replace the accumulator on a new winner.
		if ty.Host == nil && ty.DecSlot == 0 && ty.Scalar.IsInteger() {
			x := int64(u - uint64(1)<<(8*width-1))
			if !a.hasCur || a.plan == planMin && x < a.cur.num || a.plan == planMax && x > a.cur.num {
				a.cur, a.hasCur = IntValue(x), true
			}
			continue
		}
		v, err := forValue(ty, width, u)
		if err != nil {
			return err
		}
		if err := a.fold(v, m); err != nil {
			return err
		}
	}
	return nil
}

func (r *leafRun32) minMax(nulls []byte, first int) (uint32, uint32, bool) {
	if nulls == nil {
		lo, hi := r.denseMinMax()
		return lo, hi, true
	}
	var present [32]byte
	count := r.presentBitmap(nulls, first, &present)
	return r.selectedMinMax(&present, count)
}

func (r *leafRun32) selectedMinMax(match *[32]byte, count int) (uint32, uint32, bool) {
	if count == 0 {
		return 0, 0, false
	}
	if count == r.n || r.width == 0 {
		lo, hi := r.denseMinMax()
		return lo, hi, true
	}
	var lo, hi uint32
	if count*8 <= r.n {
		lo, hi = scalarPresentMinMax(r, match, 0)
	} else {
		lo, hi = leafPresentMinMax(r, match)
	}
	// Plain words have an implicit base of zero.
	return r.base + lo, r.base + hi, true
}

func (r *leafRun32) denseMinMax() (uint32, uint32) {
	if r.width == 4 {
		return leafMinMax32(r.body)
	}
	return r.offsetMinMax()
}

// Reduce raw slots at or after first. An empty tail leaves both vector
// accumulators unchanged. Choose the slot width once per bitmap word.
func scalarPresentMinMax(r *leafRun32, present *[32]byte, first int) (uint32, uint32) {
	lo, hi := uint32(math.MaxUint32), uint32(0)
	body := r.body
	for j := first &^ 63; j < r.n; j += 64 {
		b := binary.BigEndian.Uint64(present[j/8:])
		if j < first {
			b &= math.MaxUint64 >> (first - j)
		}
		switch r.width {
		case 1:
			for ; b != 0; b &= b - 1 {
				i := j + 63 - bits.TrailingZeros64(b)
				x := uint32(body[i])
				lo, hi = min(lo, x), max(hi, x)
			}
		case 2:
			for ; b != 0; b &= b - 1 {
				i := j + 63 - bits.TrailingZeros64(b)
				x := uint32(binary.BigEndian.Uint16(body[2*i:]))
				lo, hi = min(lo, x), max(hi, x)
			}
		case 4:
			for ; b != 0; b &= b - 1 {
				i := j + 63 - bits.TrailingZeros64(b)
				x := binary.BigEndian.Uint32(body[4*i:])
				lo, hi = min(lo, x), max(hi, x)
			}
		}
	}
	return lo, hi
}

// scalarMinMax32 consumes a nonempty run of whole, non-NULL slots.
func scalarMinMax32(body []byte) (uint32, uint32) {
	lo := binary.BigEndian.Uint32(body)
	hi := lo
	for body = body[4:]; len(body) >= 4; body = body[4:] {
		x := binary.BigEndian.Uint32(body)
		lo = min(lo, x)
		hi = max(hi, x)
	}
	return lo, hi
}
