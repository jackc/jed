package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// minMaxColumn runs after vectorizedAggEligible and the operand bounds checks.
// Only one column with class order may feed the whole fold. In particular a
// stored-value validator must see every input, even one between the extrema.
func minMaxColumn(plan *selectPlan, types []colType) (int, bool) {
	if plan.filter != nil {
		return 0, false
	}
	col := -1
	for i := range plan.aggSpecs {
		s := &plan.aggSpecs[i]
		if (s.plan != planMin && s.plan != planMax) || s.operand == nil || s.operand.kind != reColumn {
			return 0, false
		}
		if col >= 0 && s.operand.index != col {
			return 0, false
		}
		col = s.operand.index
	}
	return col, col >= 0 && leafInt32Type(&types[col])
}

// A direct int32 fold may skip decoding only when the class defines the
// comparison and the codec has no per-value validation.
func leafInt32Type(t *colType) bool {
	if t.Composite || t.Elem != nil || t.RangeElem != nil || t.Enum != nil || t.DecSlot != 0 || t.keyAt != 0 {
		return false
	}
	layout, ok := t.Scalar.layout()
	if !ok || layout.class != layoutInt32 || layout.order != ruleClass {
		return false
	}
	h := t.Host
	return h == nil || h.comparable() && !h.customKey() && h.storedValid == nil
}

// foldMinMax32 reads the same sign-flipped unsigned words as the base-plus-
// offsets codec. Restore the type only for the winners. Integer comparisons
// charge no size-dependent work, and aggColumnar charges every input row.
func foldMinMax32(run *leafRun32, nulls []byte, first int, ty *colType, accs []*acc, m *costMeter) error {
	lo, hi, ok := run.minMax(nulls, first)
	if !ok {
		return nil
	}
	for _, a := range accs {
		u := lo
		if a.plan == planMax {
			u = hi
		}
		v, err := forValue(ty, 4, uint64(u))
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
	if nulls != nil {
		var present [32]byte
		count := r.presentBitmap(nulls, first, &present)
		if count == 0 {
			return 0, 0, false
		}
		if count != r.n && r.width != 0 {
			var lo, hi uint32
			if count*8 <= r.n {
				lo, hi = scalarPresentMinMax(r, &present, 0)
			} else {
				lo, hi = leafPresentMinMax(r, &present)
			}
			// Plain words have an implicit base of zero.
			return r.base + lo, r.base + hi, true
		}
	}
	lo, hi := r.denseMinMax()
	return lo, hi, true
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
